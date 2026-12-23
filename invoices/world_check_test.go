package invoices_test

import (
	"context"
	"math"
	"slices"
	"sync"
	"time"

	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
)

// The oracle checks a run against the numbered properties of
// docs/invoice_registry_requirements.md. It only knows what the outside knows:
// what the links and clients got, what the callers asked for, and the rows of
// the store, which it reads past the faults.
//
// A property that has to hold at any time is checked after each step. One that
// says that something happens is checked after each step as well, but only if
// the last store fault is longer ago than the longest retry delay. So nothing
// is excused for good.

// storedHtlc is the record of an HTLC, with its invoice.
type storedHtlc struct {
	*invpkg.InvoiceHTLC
	invoice *invpkg.Invoice
}

// clientView is what the oracle knows about a client.
type clientView struct {
	// knownAdds is the highest add index at the time when the client came.
	// What ran at the same time counts as earlier.
	knownAdds uint64

	// fromAdd and fromSettle are the indexes after which the client has to
	// hear of everything.
	fromAdd, fromSettle uint64

	// adds and settles are the indexes that it got.
	adds    map[uint64]int
	settles map[uint64]int

	// sets counts the settle events of each AMP invoice.
	sets map[uint64]int

	// lastAdd and lastSettle are the last indexes that it got.
	lastAdd, lastSettle uint64

	// last is the last state that a client of one invoice got.
	last *invpkg.Invoice

	// troubled is true if there was a store fault since it came.
	troubled bool
}

// oracle checks a run.
type oracle struct {
	w *world

	// mu guards the next two, which the store sets.
	mu      sync.Mutex
	quietAt time.Time
	faulted bool

	// rows are the invoices after the last step, by add index.
	rows map[uint64]*invpkg.Invoice

	// height is the height at the start of the step.
	height uint32

	// allowed are the operations of the step, by the hash that they name.
	allowed map[lntypes.Hash]map[opKind]bool

	// touched are the HTLCs that were handed in during the step.
	touched map[invpkg.CircuitKey]bool

	// maxAdd and maxSettle are the highest indexes that we saw.
	maxAdd, maxSettle uint64

	clients map[int]*clientView

	// crashed is true if the node ever stopped between two store calls.
	crashed bool
}

// newOracle returns the oracle of a world.
func newOracle(w *world) *oracle {
	return &oracle{
		w:       w,
		rows:    make(map[uint64]*invpkg.Invoice),
		clients: make(map[int]*clientView),
	}
}

// trouble records a store fault.
func (o *oracle) trouble() {
	o.mu.Lock()
	defer o.mu.Unlock()

	o.quietAt = time.Now().Add(worldRetry)
	o.faulted = true
	for _, client := range o.clients {
		client.troubled = true
	}
}

// calm returns true if the registry had the time to get over the last fault.
func (o *oracle) calm() bool {
	o.mu.Lock()
	defer o.mu.Unlock()

	return !o.faulted && !time.Now().Before(o.quietAt)
}

// alone returns true if only one call to the registry ran in the step. A link
// that restarts makes one for each of its HTLCs, before it reads any answer.
func (o *oracle) alone() bool {
	return !o.w.now.chaos.isOverlap() &&
		o.w.now.op.kind != opLinkRestart
}

// down returns true if the node stopped in this step.
func (o *oracle) down() bool {
	return o.w.stopped || o.w.store.isDead()
}

// before runs before each step.
func (o *oracle) before() {
	o.mu.Lock()
	o.faulted = false
	o.mu.Unlock()

	o.height = o.w.height
	o.allowed = make(map[lntypes.Hash]map[opKind]bool)
	o.touched = make(map[invpkg.CircuitKey]bool)
}

// allow records that a caller asked for something.
func (o *oracle) allow(kind opKind, hash lntypes.Hash) {
	if o.allowed[hash] == nil {
		o.allowed[hash] = make(map[opKind]bool)
	}
	o.allowed[hash][kind] = true
}

// read returns all rows of the store, by add index.
func (o *oracle) read() map[uint64]*invpkg.Invoice {
	resp, err := o.w.raw.QueryInvoices(
		context.Background(),
		invpkg.InvoiceQuery{NumMaxInvoices: math.MaxInt32},
	)
	if err != nil {
		panic(err)
	}

	rows := make(map[uint64]*invpkg.Invoice, len(resp.Invoices))
	for _, inv := range resp.Invoices {
		rows[inv.AddIndex] = &inv
	}

	return rows
}

// indexes returns the highest add and settle index.
func (o *oracle) indexes() [2]uint64 {
	return [2]uint64{o.maxAdd, o.maxSettle}
}

// record returns the record of an HTLC, or nil.
func (o *oracle) record(htlc *worldHtlc) *storedHtlc {
	if !o.w.cfg.check {
		return nil
	}

	return findHtlc(o.read(), htlc.key)
}

// findHtlc returns the record of an HTLC, or nil.
func findHtlc(rows map[uint64]*invpkg.Invoice,
	key invpkg.CircuitKey) *storedHtlc {

	for _, inv := range rows {
		if htlc, ok := inv.Htlcs[key]; ok {
			return &storedHtlc{InvoiceHTLC: htlc, invoice: inv}
		}
	}

	return nil
}

// rowByHash returns the row of a hash, or nil.
func (o *oracle) rowByHash(hash lntypes.Hash) *invpkg.Invoice {
	inv, err := o.w.raw.LookupInvoice(
		context.Background(), invpkg.InvoiceRefByHash(hash),
	)
	if err != nil {
		return nil
	}

	return &inv
}

// hashOf returns the hash of a row.
func (o *oracle) hashOf(inv *invpkg.Invoice) lntypes.Hash {
	if inv.IsAMP() {
		return invpkg.AMPRowKey(inv.Terms.PaymentAddr)
	}
	if inv.Terms.PaymentPreimage != nil {
		return inv.Terms.PaymentPreimage.Hash()
	}
	for n, slot := range o.w.slots {
		foreign := [32]byte(swarmPreimage("foreign", n))
		if inv.Terms.PaymentAddr == slot.addr ||
			inv.Terms.PaymentAddr == foreign {

			return slot.hash
		}
	}

	return lntypes.Hash{}
}

// released returns true if the preimage of a record was given out.
func released(state invpkg.HtlcState) bool {
	return state.PreimageReleased() || state == invpkg.HtlcStateFailed
}

// rank orders the states of an invoice.
func rank(state invpkg.ContractState) int {
	switch state {
	case invpkg.ContractOpen:
		return 0
	case invpkg.ContractAccepted:
		return 1
	case invpkg.ContractPendingSettle:
		return 2
	default:
		return 3
	}
}

// callDone checks the error of a call.
func (o *oracle) callDone(kind opKind, err error) {
	if !o.w.cfg.check || err == nil {
		return
	}

	// A caller can ask for something that is refused. But an error that a
	// link gets fails its channel.
	if kind != opPay && describeError(err) != "error" {
		return
	}

	// The node that a call waits for can stop.
	stops := o.w.now.op.kind == opNodeRestart ||
		o.w.now.second.kind == opNodeRestart && !o.alone()
	if o.calm() && !stops && !o.down() {
		o.w.failf("S-OUT-5", "%v returned %v without a fault", kind,
			err)
	}
}

// added checks the result of an AddInvoice call.
func (o *oracle) added(index uint64, err error) {
	if !o.w.cfg.check || err != nil || o.w.cfg.collect {
		return
	}
	if o.read()[index] == nil {
		o.w.failf("L-CLI-1", "added invoice %d is not there", index)
	}
}

// settled checks the result of a settle.
func (o *oracle) settled(slot *worldSlot, err error) {
	if !o.w.cfg.check || err != nil {
		return
	}
	row := o.rowByHash(slot.hash)
	if row == nil || rank(row.State) < 2 {
		o.w.failf("S-PRE-3", "settle of %x is not stored", slot.hash)
	}
}

// canceled checks the result of a cancel.
func (o *oracle) canceled(hash lntypes.Hash, err error) {
	if !o.w.cfg.check || err != nil || !o.alone() {
		return
	}
	row := o.rowByHash(hash)
	if row != nil && row.State != invpkg.ContractCanceled {
		o.w.failf("S-INV-3", "cancel of %x left it %v", hash, row.State)
	}
}

// expired checks the result of an on-chain expiry.
func (o *oracle) expired(htlc *worldHtlc, preimage lntypes.Preimage,
	found bool, err error) {

	if err != nil {
		return
	}
	if !found && o.alone() {
		htlc.done = true
		htlc.expired = true
	}
	if !o.w.cfg.check {
		return
	}

	stored := o.record(htlc)
	switch {
	case found && !preimage.Matches(htlc.hash):
		o.w.failf("S-PRE-4", "expiry of %v got a wrong preimage",
			htlc.key)

	case found && !o.childReleased(htlc) &&
		(stored == nil || !released(stored.State)):

		o.w.failf("S-PRE-1", "expiry of %v got a preimage that is not "+
			"released", htlc.key)

	case !found && o.alone() && stored != nil &&
		(stored.State == invpkg.HtlcStateAccepted ||
			stored.State.PreimageReleased()):

		o.w.failf("S-INV-7", "expired htlc %v is still %v", htlc.key,
			stored.State)
	}

	// The preimage can come from another HTLC with the same AMP child. This
	// one is claimed on chain then, and nobody asks for it again.
	own := stored != nil && released(stored.State)
	if found {
		htlc.everSettled = own
		htlc.done = htlc.done || !own
	}
}

// childReleased returns true if an AMP HTLC of the same set with the same hash
// was released. The payer can send a child again.
func (o *oracle) childReleased(htlc *worldHtlc) bool {
	if htlc.setID == nil {
		return false
	}
	for _, inv := range o.read() {
		for _, stored := range inv.Htlcs {
			if stored.AMP != nil && released(stored.State) &&
				stored.AMP.Record.SetID() == *htlc.setID &&
				stored.AMP.Hash == htlc.hash {

				return true
			}
		}
	}

	return false
}

// lost returns true if an HTLC was released, and then lost on chain.
func lost(stored *storedHtlc) bool {
	return stored != nil && stored.State == invpkg.HtlcStateFailed
}

// handedIn checks the answer to an HTLC.
func (o *oracle) handedIn(htlc *worldHtlc, before *storedHtlc, asked int,
	res invpkg.HtlcResolution, err error) {

	o.touched[htlc.key] = true
	if !o.w.cfg.check || err != nil {
		return
	}
	_, settled := res.(*invpkg.HtlcSettleResolution)
	_, failed := res.(*invpkg.HtlcFailResolution)

	// The other operation can cancel the invoice, and then it is removed.
	// The HTLC is new after that.
	removed := o.w.cfg.collect && !o.alone() && asked != 0

	switch {
	case before != nil && removed:

	case before != nil && asked != 0:
		o.w.failf("S-OUT-4", "replay of %v reached the interceptor",
			htlc.key)

	// It can be lost on chain in the meantime.
	case before != nil && before.State.PreimageReleased() && failed &&
		lost(o.record(htlc)):

	case before != nil && before.State.PreimageReleased() && !settled:
		o.w.failf("S-OUT-1", "released htlc %v got %v", htlc.key, res)

	case before != nil && before.State == invpkg.HtlcStateCanceled &&
		!failed:

		o.w.failf("S-OUT-1", "canceled htlc %v got %v", htlc.key, res)

	case before == nil && !failed && asked == 0 &&
		o.w.slots[htlc.slot].kind != "bolt12":

		o.w.failf("S-INT-1", "htlc %v never saw the interceptor",
			htlc.key)

	case asked != 0 && htlc.plan >= 2 && !failed:
		o.w.failf("S-INT-2", "htlc %v passed the interceptor",
			htlc.key)
	}
}

// resolution checks a resolution that a link got.
func (o *oracle) resolution(htlc *worldHtlc, waiter *worldWaiter,
	res invpkg.HtlcResolution, async bool) {

	if !o.w.cfg.check {
		return
	}
	if async && waiter.budget <= 0 {
		o.w.failf("S-SUB-1", "htlc %v got more resolutions than it "+
			"waited for", htlc.key)
	}

	stored := o.record(htlc)
	switch r := res.(type) {
	case *invpkg.HtlcSettleResolution:
		if !r.Preimage.Matches(htlc.hash) {
			o.w.failf("S-PRE-4", "htlc %v got a wrong preimage",
				htlc.key)
		}
		if stored == nil || !released(stored.State) {
			o.w.failf("S-PRE-1", "htlc %v settled, but it is not "+
				"released", htlc.key)
		}

	case *invpkg.HtlcFailResolution:
		// Once an HTLC is lost for good, there is nothing to settle.
		// Two channels have no order. So if the other waiter got its
		// settle in the same step, then this can be the older answer.
		unordered := async && !o.alone() &&
			slices.ContainsFunc(
				htlc.waiters(), func(w *worldWaiter) bool {
					return w != waiter && w.res != nil &&
						w.resStep == o.w.step
				},
			)
		if htlc.everSettled && !lost(stored) && !unordered {
			o.w.failf("S-OUT-1", "htlc %v failed after it settled",
				htlc.key)
		}
		if stored != nil && o.alone() &&
			(stored.State == invpkg.HtlcStateAccepted ||
				stored.State.PreimageReleased()) {

			o.w.failf("S-OUT-2", "htlc %v got a fail, but it is "+
				"%v", htlc.key, stored.State)
		}
		if stored != nil && o.alone() &&
			r.AcceptHeight != int32(stored.AcceptHeight) {

			o.w.failf("S-OUT-6", "htlc %v failed with height %d, "+
				"not %d", htlc.key, r.AcceptHeight,
				stored.AcceptHeight)
		}
	}
}

// restarted runs after the node came back.
func (o *oracle) restarted() {
	o.crashed = true

	rows := o.read()
	for _, htlc := range o.w.order {
		htlc.unread = false
		for _, inv := range rows {
			rec, ok := inv.Htlcs[htlc.key]
			if ok && rec.State == invpkg.HtlcStateAccepted {
				htlc.unread = true
			}
		}
	}
}

// clientCame adds a client.
func (o *oracle) clientCame(client *worldClient) {
	// A client that passed no index hears of what comes after its call. If
	// something overlapped with the call, it can be on either side.
	fromAdd, fromSettle := client.adds, client.settles
	var knownAdds uint64
	for index, inv := range o.read() {
		knownAdds = max(knownAdds, index)
		if client.adds == 0 {
			fromAdd = max(fromAdd, index)
		}
		for _, settle := range setIndexes(inv) {
			if client.settles == 0 {
				fromSettle = max(fromSettle, settle)
			}
		}
	}

	o.clients[client.id] = &clientView{
		knownAdds: knownAdds,
		fromAdd:   fromAdd, fromSettle: fromSettle,
		adds: make(map[uint64]int), settles: make(map[uint64]int),
		sets:    make(map[uint64]int),
		lastAdd: client.adds, lastSettle: client.settles,
		troubled: !o.calm(),
	}
}

// setIndexes returns the settle indexes in an invoice.
func setIndexes(inv *invpkg.Invoice) []uint64 {
	var indexes []uint64
	if inv.SettleIndex != 0 {
		indexes = append(indexes, inv.SettleIndex)
	}
	for _, state := range inv.AMPState {
		if state.SettleIndex != 0 {
			indexes = append(indexes, state.SettleIndex)
		}
	}

	return indexes
}

// event checks an event that a client got.
func (o *oracle) event(client *worldClient, ev worldEvent) {
	view, ok := o.clients[client.id]
	if !o.w.cfg.check || !ok {
		return
	}
	inv := ev.invoice

	// The row can be gone by now, if it was canceled.
	row := o.read()[inv.AddIndex]
	if row != nil && rank(inv.State) > rank(row.State) {
		o.w.failf("S-CLI-1", "client %d got %v for a row that is %v",
			client.id, inv.State, row.State)
	}

	if client.slot >= 0 {
		last := view.last
		if last != nil && last.AddIndex == inv.AddIndex &&
			rank(inv.State) < rank(last.State) {

			o.w.failf("S-CLI-3", "client %d got %v after %v",
				client.id, inv.State, last.State)
		}
		view.last = inv

		return
	}

	if !ev.settled {
		view.adds[inv.AddIndex]++
		if view.adds[inv.AddIndex] > 1 {
			o.w.failf("S-CLI-2", "client %d got new invoice %d "+
				"again", client.id, inv.AddIndex)
		}
		if client.adds != 0 && inv.AddIndex <= view.lastAdd {
			o.w.failf("S-CLI-2", "client %d got new invoice %d "+
				"after %d", client.id, inv.AddIndex,
				view.lastAdd)
		}
		view.lastAdd = inv.AddIndex

		return
	}

	for _, index := range setIndexes(inv) {
		view.settles[index]++
	}
	if inv.IsAMP() {
		// There is one event for each set that settled.
		view.sets[inv.AddIndex]++
		if row == nil {
			row = inv
		}
		var sets int
		for _, index := range setIndexes(row) {
			if index > client.settles {
				sets++
			}
		}
		if view.sets[inv.AddIndex] > sets {
			o.w.failf("S-CLI-2", "client %d got %d events for %d "+
				"sets of invoice %d", client.id,
				view.sets[inv.AddIndex], sets, inv.AddIndex)
		}

		return
	}
	if view.settles[inv.SettleIndex] > 1 {
		o.w.failf("S-CLI-2", "client %d got settle %d again", client.id,
			inv.SettleIndex)
	}
	if client.settles != 0 && inv.SettleIndex <= view.lastSettle {
		o.w.failf("S-CLI-2", "client %d got settle %d after %d",
			client.id, inv.SettleIndex, view.lastSettle)
	}
	view.lastSettle = inv.SettleIndex
}

// after runs after each step.
func (o *oracle) after() {
	if !o.w.cfg.check {
		return
	}

	// The rest would only follow from what is broken already.
	if len(o.w.failures) > 0 {
		return
	}

	if err := o.w.registry.CheckIndexes(); err != nil {
		o.w.failf("INDEX", "%v", err)
	}

	rows := o.read()
	for index, inv := range rows {
		o.maxAdd = max(o.maxAdd, index)
		for _, settle := range setIndexes(inv) {
			o.maxSettle = max(o.maxSettle, settle)
		}
	}
	for index, old := range o.rows {
		if inv, ok := rows[index]; ok {
			o.checkMove(old, inv)
		} else {
			o.checkGone(old)
		}
	}
	for index, inv := range rows {
		if o.rows[index] == nil {
			o.checkNew(inv)
		}
		o.checkRow(inv)
	}
	o.rows = rows

	for _, htlc := range o.w.order {
		o.checkHtlc(htlc, findHtlc(rows, htlc.key))
	}
	if o.calm() {
		for _, client := range o.w.clients {
			if client.live && !client.stuck {
				o.checkClient(client, rows)
			}
		}
	}
}

// checkGone checks that a row could be deleted.
func (o *oracle) checkGone(old *invpkg.Invoice) {
	for key, htlc := range old.Htlcs {
		if released(htlc.State) {
			o.w.failf("L-GC-1", "row %d is gone, but htlc %v is "+
				"%v", old.AddIndex, key, htlc.State)
		}
	}
	if old.IsBolt12 {
		o.w.failf("S-B12-3", "BOLT 12 row %d is gone", old.AddIndex)
	}

	// Only a spontaneous row without an HTLC can go without the cleanup.
	spontaneous := len(old.PaymentRequest) == 0 && len(old.Htlcs) == 0
	if !o.w.cfg.collect && !spontaneous {
		o.w.failf("L-GC-1", "row %d is gone", old.AddIndex)
	}
}

// checkNew checks a row that wasn't there before the step.
func (o *oracle) checkNew(inv *invpkg.Invoice) {
	if inv.IsBolt12 && rank(inv.State) < 2 {
		o.w.failf("S-B12-2", "BOLT 12 row %d is %v", inv.AddIndex,
			inv.State)
	}

	// A step can add a row and do more with it.
	o.checkMove(&invpkg.Invoice{
		AddIndex: inv.AddIndex, Terms: inv.Terms,
		HodlInvoice: inv.HodlInvoice, CreationDate: inv.CreationDate,
	}, inv)
}

// checkMove checks what changed in a row.
func (o *oracle) checkMove(old, inv *invpkg.Invoice) {
	index := inv.AddIndex
	if inv.State != old.State && rank(inv.State) <= rank(old.State) {
		o.w.failf("S-INV-1", "row %d went from %v to %v", index,
			old.State, inv.State)
	}

	hash := o.hashOf(inv)
	asked := o.allowed[hash]
	now := time.Now()
	past := !now.Before(expiryOf(inv))
	keysend := isKeysend(inv)

	// near is true if an HTLC of the invoice gets too close to its expiry.
	near := false
	for _, htlc := range inv.Htlcs {
		if htlc.Expiry <= o.w.height+worldHoldDelta {
			near = true
		}
	}

	if inv.State == invpkg.ContractCanceled && old.State != inv.State &&
		!asked[opCancel] && !asked[opExpire] {

		switch {
		case old.State == invpkg.ContractPendingSettle:

		case old.State == invpkg.ContractOpen && past && !inv.IsBolt12:

		case !past && !near && !inv.IsBolt12, past && !keysend && !near:
			o.w.failf("S-INV-4", "row %d was canceled from %v "+
				"for no reason", index, old.State)
		}
	}

	var (
		paid   = make(map[[32]byte]lnwire.MilliSatoshi)
		totals = make(map[[32]byte]lnwire.MilliSatoshi)
	)
	for key, was := range old.Htlcs {
		if _, ok := inv.Htlcs[key]; !ok {
			o.w.failf("S-OUT-1", "row %d lost htlc %v", index, key)
		}

		_ = was
	}
	for key, htlc := range inv.Htlcs {
		state := invpkg.HtlcStateAccepted
		was, known := old.Htlcs[key]
		if known {
			state = was.State
		}
		if state == htlc.State {
			continue
		}

		switch {
		// The final states.
		case state == invpkg.HtlcStateCanceled,
			state == invpkg.HtlcStateSettled,
			state == invpkg.HtlcStateFailed,
			state == invpkg.HtlcStatePendingSettle &&
				htlc.State == invpkg.HtlcStateCanceled:

			o.w.failf("S-OUT-1", "htlc %v went from %v to %v", key,
				state, htlc.State)

		case htlc.State == invpkg.HtlcStateCanceled:
			o.checkCancel(inv, key, htlc, hash)
		}

		if state == invpkg.HtlcStateAccepted && released(htlc.State) {
			var set [32]byte
			if htlc.AMP != nil {
				set = htlc.AMP.Record.SetID()
			}
			paid[set] += htlc.Amt
			totals[set] = max(totals[set], htlc.MppTotalAmt)

			held := inv.HodlInvoice && !inv.IsBolt12
			if !held && htlc.Expiry < o.height+worldRejectDelta {
				o.w.failf("S-PRE-2", "htlc %v was released "+
					"too close to its expiry", key)
			}
		}

		// The final outcome has to be known.
		if htlc.AMP == nil && (htlc.State == invpkg.HtlcStateSettled ||
			htlc.State == invpkg.HtlcStateFailed) {

			out, ok := o.w.finals.recorded[key]
			settled := htlc.State == invpkg.HtlcStateSettled
			if !ok || out.settled != settled {
				o.w.failf("S-FIN-1", "htlc %v is %v without "+
					"an outcome", key, htlc.State)
			}
		}
	}

	for set, amt := range paid {
		first := !old.State.PreimageReleased()
		if amt < totals[set] || first && amt < inv.Terms.Value {
			o.w.failf("S-PRE-2", "row %d released a set that paid "+
				"%v of %v", index, amt, totals[set])
		}
		if inv.HodlInvoice && first && !asked[opSettle] {
			o.w.failf("S-PRE-3", "hold invoice %d was released "+
				"for no reason", index)
		}
	}
}

// checkCancel checks that an HTLC was canceled for a reason.
func (o *oracle) checkCancel(inv *invpkg.Invoice, key invpkg.CircuitKey,
	htlc *invpkg.InvoiceHTLC, hash lntypes.Hash) {

	if inv.State == invpkg.ContractCanceled {
		return
	}

	// An expiry names the HTLC.
	if world, ok := o.w.htlcs[key]; ok &&
		o.allowed[world.hash][opExpire] {

		return
	}

	// Another HTLC of the set can end it, also one that isn't recorded.
	for other := range o.touched {
		arrived := o.w.htlcs[other]
		sameSet := htlc.AMP == nil || arrived.setID != nil &&
			*arrived.setID == htlc.AMP.Record.SetID()
		if sameSet && o.sameInvoice(arrived, inv, hash) {
			return
		}
	}

	if inv.State != invpkg.ContractOpen ||
		htlc.ResolveTime.Sub(htlc.AcceptTime) < worldHold-time.Second {

		o.w.failf("S-INV-6", "htlc %v was canceled for no reason", key)
	}
}

// sameInvoice returns true if an HTLC pays an invoice.
func (o *oracle) sameInvoice(htlc *worldHtlc, inv *invpkg.Invoice,
	hash lntypes.Hash) bool {

	if htlc.payload.mpp != nil && inv.IsAMP() {
		return htlc.payload.mpp.PaymentAddr() == inv.Terms.PaymentAddr
	}

	return htlc.hash == hash
}

// expiryOf returns the time at which an invoice expires.
func expiryOf(inv *invpkg.Invoice) time.Time {
	expiry := inv.Terms.Expiry
	if expiry == 0 {
		expiry = time.Hour
	}

	return inv.CreationDate.Add(expiry)
}

// isKeysend returns true if the invoice came from a keysend payment.
func isKeysend(inv *invpkg.Invoice) bool {
	for _, htlc := range inv.Htlcs {
		if _, ok := htlc.CustomRecords[record.KeySendType]; ok &&
			inv.Terms.PaymentAddr == invpkg.BlankPayAddr {

			return true
		}
	}

	return false
}

// checkRow checks a row by itself.
func (o *oracle) checkRow(inv *invpkg.Invoice) {
	var (
		index    = inv.AddIndex
		accepted = make(map[[32]byte]bool)
		paid     = make(map[[32]byte]bool)
		lowest   = uint32(math.MaxUint32)
		held     bool
	)
	for key, htlc := range inv.Htlcs {
		var set [32]byte
		if htlc.AMP != nil {
			set = htlc.AMP.Record.SetID()
		}
		switch {
		case htlc.State == invpkg.HtlcStateAccepted:
			accepted[set] = true
			lowest = min(lowest, htlc.Expiry)

		case released(htlc.State):
			paid[set] = true
			held = true
		}

		// The timer runs since the HTLC was handed in, which is not
		// before the start of the node. A call that failed counts too,
		// unless the HTLC was accepted before the start. Then the read
		// may have failed, and the registry doesn't know the HTLC.
		world, ok := o.w.htlcs[key]
		late := time.Since(htlc.AcceptTime) >= worldHold
		if ok && !world.done && !world.unread && late && o.calm() &&
			htlc.State == invpkg.HtlcStateAccepted &&
			inv.State == invpkg.ContractOpen {

			o.w.failf("L-MPP-1", "htlc %v is accepted since %v",
				key, time.Since(htlc.AcceptTime))
		}
	}
	for set := range accepted {
		if paid[set] && !inv.State.PreimageReleased() ||
			paid[set] && inv.IsAMP() {

			o.w.failf("S-SET-1", "row %d has a set that is part "+
				"released", index)
		}
	}
	if inv.State == invpkg.ContractCanceled && len(accepted) > 0 {
		o.w.failf("S-INV-3", "canceled row %d has accepted htlcs",
			index)
	}

	if !o.calm() {
		return
	}

	past := !time.Now().Before(expiryOf(inv))
	if inv.State == invpkg.ContractOpen && past && !(inv.IsAMP() && held) {
		o.w.failf("L-EXP-1", "row %d is open past its expiry", index)
	}
	if inv.State != invpkg.ContractAccepted {
		return
	}
	if lowest <= o.w.height+worldHoldDelta {
		o.w.failf("L-EXP-2", "row %d is accepted, %d blocks before %d",
			index, lowest-o.w.height, lowest)
	}
	if past && isKeysend(inv) {
		o.w.failf("L-EXP-1", "keysend %d is held past its expiry",
			index)
	}
}

// checkHtlc checks what the link of an HTLC knows against its record.
func (o *oracle) checkHtlc(htlc *worldHtlc, stored *storedHtlc) {
	if htlc.failed() != nil && stored != nil &&
		(stored.State == invpkg.HtlcStateAccepted ||
			stored.State.PreimageReleased()) {

		o.w.failf("S-OUT-2", "htlc %v was failed, but it is %v",
			htlc.key, stored.State)
	}
	if htlc.expired && stored != nil && stored.State.PreimageReleased() {
		o.w.failf("S-INV-7", "expired htlc %v was released",
			htlc.key)
	}
	if !o.calm() {
		return
	}
	for _, waiter := range htlc.waiters() {
		if waiter.held {
			o.checkWaiter(htlc, waiter, stored)
		}
	}
}

// checkWaiter checks that someone who waits has a reason to.
func (o *oracle) checkWaiter(htlc *worldHtlc, waiter *worldWaiter,
	stored *storedHtlc) {

	switch {
	case stored != nil && stored.State == invpkg.HtlcStateAccepted:

	case stored != nil:
		o.w.failf("L-RES-1", "htlc %v waits, but it is %v", htlc.key,
			stored.State)

	case !o.w.registry.HasBolt12Set(htlc.hash):
		o.w.failf("L-RES-1", "htlc %v waits, but nobody has it",
			htlc.key)

	case time.Since(waiter.heldAt) >= worldHold:
		o.w.failf("L-MPP-1", "htlc %v waits in a memory set since %v",
			htlc.key, time.Since(waiter.heldAt))
	}
}

// checkClient checks that a client knows of all rows.
func (o *oracle) checkClient(client *worldClient,
	rows map[uint64]*invpkg.Invoice) {

	view, ok := o.clients[client.id]
	if !ok {
		return
	}

	if client.slot >= 0 {
		hash := o.w.pickHash(worldOp{a: uint8(client.slot)})
		row := o.rowByHash(hash)
		switch {
		case row == nil:

		case view.last == nil || view.last.AddIndex != row.AddIndex:
			o.w.failf("L-CLI-1", "client %d never saw row %d",
				client.id, row.AddIndex)

		case view.last.State != row.State:
			o.w.failf("L-CLI-1", "client %d saw row %d as %v, "+
				"but it is %v", client.id, row.AddIndex,
				view.last.State, row.State)
		}

		return
	}

	for index, inv := range rows {
		for _, settle := range setIndexes(inv) {
			if settle > view.fromSettle &&
				view.settles[settle] == 0 {

				o.w.failf("L-CLI-1", "client %d missed settle "+
					"%d", client.id, settle)
			}
		}
		if index <= view.fromAdd || view.adds[index] != 0 {
			continue
		}

		// A backlog leaves out what is neither open nor settled, and an
		// event that comes late is dropped if the invoice is done.
		if index <= view.knownAdds && rank(inv.State) != 0 ||
			view.troubled && rank(inv.State) == 3 {

			continue
		}
		o.w.failf("L-CLI-1", "client %d missed new invoice %d",
			client.id, index)
	}
}

// heal ends the faults, lets everything come due, and checks that nothing is
// left. No link restarts, so nothing covers up for a resolution that got lost.
func (w *world) heal() {
	quiet := func(d time.Duration) {
		w.now = worldStep{}
		w.run(worldStep{op: worldOp{kind: numOps}})
		time.Sleep(d)
		w.settle()
		w.oracle.after()
	}
	w.store.mu.Lock()
	w.store.outage = 0
	w.store.mu.Unlock()

	// A link that got an error starts over.
	w.step, w.now = w.step+1, worldStep{}
	w.oracle.before()
	for _, htlc := range w.order {
		for _, waiter := range htlc.waiters() {
			if waiter.errored && !htlc.done {
				w.handIn(htlc, waiter)()()
				w.settle()
			}
		}
	}
	w.settle()
	w.oracle.after()
	quiet(3 * worldRetry)
	quiet(worldHold)

	// All final outcomes are recorded, and nobody tells.
	w.finals.mu.Lock()
	for _, htlc := range w.order {
		_, ok := w.finals.recorded[htlc.key]
		if htlc.everSettled && !ok {
			w.finals.recorded[htlc.key] = outcome{settled: true}
		}
	}
	w.finals.mu.Unlock()
	quiet(2 * worldReconcile)

	w.run(worldStep{op: worldOp{kind: opBlocks, a: 3}})
	w.run(worldStep{op: worldOp{kind: opBlocks, a: 3}})
	w.run(worldStep{op: worldOp{kind: opBlocks, a: 3}})
	w.run(worldStep{op: worldOp{kind: opBlocks, a: 3}})
	quiet(2 * time.Hour)

	for _, htlc := range w.order {
		if htlc.held() {
			w.failf("L-RES-1", "htlc %v waits after the heal",
				htlc.key)
		}
	}
	for index, inv := range w.oracle.rows {
		for key, htlc := range inv.Htlcs {
			if htlc.State == invpkg.HtlcStatePendingSettle {
				w.failf("L-FIN-1", "htlc %v waits for its "+
					"outcome after the heal", key)
			}
		}
		spontaneous := inv.IsAMP() &&
			inv.Terms.PaymentAddr == w.slots[slotSpontaneous].addr
		if spontaneous && len(inv.Htlcs) == 0 && !w.oracle.crashed {
			w.failf("S-SPO-1", "row %d has no htlc", index)
		}
	}
	if n := w.registry.Bolt12SetCount(); n != 0 {
		w.failf("L-MPP-1", "%d memory sets after the heal", n)
	}
}
