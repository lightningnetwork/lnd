package invoices

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/lightningnetwork/lnd/actor"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/invoices/invfsm"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/protofsm"
)

// v2Turn is one request on one invoice: what the caller asks for, and what came
// out of it. The caller must not touch it until the actor is done with it.
type v2Turn struct {
	actor.BaseMessage

	// ctx is the context of the store calls.
	ctx context.Context //nolint:containedctx

	// req is the request for the states.
	req invfsm.Request

	// hash is the hash of the invoice. It is not set for an HTLC, which has
	// pay, or for a final outcome, which finds its invoice by circuit.
	hash lntypes.Hash

	// pay is the HTLC of OpLook and OpPay.
	pay *invoiceUpdateCtx

	// cancelSet is true if the interceptor wants the set canceled.
	cancelSet bool

	// sub waits for the resolution if the HTLC is held. It can be nil.
	sub chan<- interface{}

	// brought is the invoice of OpAdd, or the one that the HTLC of OpPay
	// brings.
	brought *Invoice

	// setID is the AMP set of OpExpire.
	setID *SetID

	// preimage is the preimage of OpSettle. OpExpire sets it if it finds
	// the preimage of an AMP HTLC.
	preimage *lntypes.Preimage

	// answer is the reply of the states.
	answer invfsm.Reply

	// row is the invoice as the last store call left it.
	row *Invoice

	// next is the memory set after the rules ran on it.
	next *Invoice

	// memory is true if row is a memory set.
	memory bool

	// again is true if the HTLC pays an invoice that was paid before.
	again bool

	// equivocal is true if the hash and the payment address of the HTLC
	// belong to different invoices.
	equivocal bool

	// err is the error of the last store call that failed.
	err error

	// fault is an error that is not an answer of the store. The request
	// failed, whatever the reply says.
	fault error
}

// refusal returns the error for a request that the state of the invoice does
// not allow.
func (t *v2Turn) refusal() error {
	if t.answer.Kind != invfsm.ReplyRefused {
		return nil
	}

	switch t.answer.Why {
	case invfsm.ReasonStillOpen:
		return ErrInvoiceStillOpen

	case invfsm.ReasonWasCanceled:
		return ErrInvoiceAlreadyCanceled

	case invfsm.ReasonSettled:
		return ErrInvoiceAlreadySettled
	}

	if t.err != nil {
		return t.err
	}

	return ErrInvoiceNotFound
}

// decide runs the rules of a request on an invoice.
func (t *v2Turn) decide(req invfsm.Request, inv *Invoice,
	hold time.Duration) (*InvoiceUpdateDesc, invfsm.Decision, error) {

	if req.Op == invfsm.OpPay {
		d := invfsm.DecidePay(
			viewRow(inv, t.pay.setID(), hold),
			viewPayment(t.pay, inv, t.cancelSet),
		)

		return describePay(t.pay, inv, d)
	}

	var (
		row = viewRow(inv, nil, hold)
		d   invfsm.Decision
	)
	switch req.Op {
	case invfsm.OpSettle:
		d = invfsm.DecideSettle(row)

	case invfsm.OpCancel:
		d = invfsm.DecideCancel(row, req.Force)

	case invfsm.OpExpire:
		d = invfsm.DecideExpire(row, req.Key)

	case invfsm.OpTimeout:
		d = invfsm.DecideTimeout(row, req.Key)

	case invfsm.OpFinalize:
		d = invfsm.DecideOutcome(row, req.Key)

	default:
		return nil, d, fmt.Errorf("no rules for request %d", req.Op)
	}

	desc, err := describe(d, req, t)

	return desc, d, err
}

// Receive handles a message to the registry. It returns once the message and
// everything that became due through it is done.
func (r *registryV2) Receive(_ context.Context, msg v2Msg) fn.Result[struct{}] {
	switch m := msg.(type) {
	case *v2Turn:
		r.serve(m)

	case *v2Unsubscribe:
		r.unsubscribe(m.sub)

	case *v2Wakeup:
		r.wakeup()

	case *v2Block:
		r.height = m.height
		for _, hash := range sortedHashes(r.heights) {
			e, ok := r.heights[hash]
			if !ok {
				continue
			}
			r.finish(e)
		}

	case *v2Restore:
		m.err = r.restoreAll()

	case *v2Call:
		m.call()
	}

	r.publishWake()

	return fn.Ok(struct{}{})
}

// serve runs a request of a caller.
func (r *registryV2) serve(t *v2Turn) {
	switch t.req.Op {
	case invfsm.OpFinalize:
		hash, ok := r.pending[circuitKey(t.req.Key)]
		if !ok {
			return
		}
		t.hash = hash

	case invfsm.OpLook, invfsm.OpPay:
		if t.hash, t.fault = r.rowHash(t.pay); t.fault != nil {
			return
		}
		t.req.Sub = r.subID(t.sub)

	case invfsm.OpExpire:
		if t.setID != nil && !r.findSet(t) {
			return
		}
	}

	e, ok := r.entries[t.hash]
	if !ok {
		e = &v2Entry{hash: t.hash, state: &invfsm.Idle{}}
	}

	r.begin(e, t, t.req)
	r.finish(e)
}

// rowHash returns the hash of the row that an HTLC pays to. For AMP that is
// what the payment address leads to, and otherwise the row that a spontaneous
// payment would add.
func (r *registryV2) rowHash(ctx *invoiceUpdateCtx) (lntypes.Hash, error) {
	if ctx.pathID != nil || ctx.amp == nil || ctx.mpp == nil {
		return ctx.hash, nil
	}

	return r.hashOf(ctx.mpp.PaymentAddr())
}

// hashOf returns the hash of the row that has or would have an address.
func (r *registryV2) hashOf(addr [32]byte) (lntypes.Hash, error) {
	// An entry that may have added the row has to find out first.
	for _, hash := range sortedHashes(r.claims) {
		e := r.claims[hash]
		if _, ok := r.addrs[addr]; ok || e.claim != addr {
			continue
		}

		t := &v2Turn{ctx: r.ctx}
		r.begin(e, t, invfsm.Request{Op: invfsm.OpRefresh})
		r.finish(e)
		if _, ok := r.claims[hash]; ok {
			return hash, t.err
		}
	}
	if hash, ok := r.addrs[addr]; ok {
		return hash, nil
	}

	return AMPRowKey(addr), nil
}

// findSet finds the row of the AMP set that an expired HTLC belongs to. It
// returns false if the request is done: the set is not there, or it released
// the preimage already.
func (r *registryV2) findSet(t *v2Turn) bool {
	preimage, found, err := r.reg.LookupAMPHtlcPreimage(
		t.ctx, *t.setID, t.hash,
	)
	if err != nil {
		t.fault = err
		return false
	}
	if found {
		t.preimage = &preimage
		return false
	}

	invoice, err := r.reg.idb.LookupInvoice(
		t.ctx, InvoiceRefBySetIDFiltered(*t.setID),
	)
	if isNoInvoiceRow(err) {
		return false
	}
	if err != nil {
		t.fault = err
		return false
	}

	t.hash, t.fault = r.hashOf(invoice.Terms.PaymentAddr)

	return t.fault == nil
}

// restoreAll creates the entries of the rows that still need something.
func (r *registryV2) restoreAll() error {
	open, err := r.reg.idb.FetchPendingInvoices(r.ctx)
	if err != nil {
		return err
	}

	// The state of the invoice misses a second payment of a settled invoice
	// that still waits for its final outcome.
	settling, err := r.reg.idb.FetchPendingSettleInvoices(r.ctx)
	if err != nil {
		return err
	}
	for _, rows := range []map[lntypes.Hash]Invoice{open, settling} {
		for _, hash := range sortedHashes(rows) {
			invoice := rows[hash]
			r.restore(hash, &invoice)
		}
	}

	return nil
}

// restore brings the entry of a row that was there before the start in line
// with it. A request that came before the start can have made the entry. If its
// read failed, then the entry knows nothing of the row yet.
func (r *registryV2) restore(hash lntypes.Hash, invoice *Invoice) {
	e, ok := r.entries[hash]
	if !ok {
		e = &v2Entry{hash: hash, state: &invfsm.Idle{}}
	}

	// Between two messages, each entry is idle.
	idle, ok := e.state.(*invfsm.Idle)
	if !ok {
		return
	}
	e.state = &invfsm.Loading{
		Inv: idle.Inv, Req: invfsm.Request{Op: invfsm.OpRefresh},
	}
	t := &v2Turn{ctx: r.ctx}
	r.run(e, t, r.loaded(e, t, invoice, nil))

	// The wake loop runs what is due already.
	r.index(e)
}

// unsubscribe drops the waiters of a channel.
func (r *registryV2) unsubscribe(sub chan<- interface{}) {
	id, ok := r.subIDs[sub]
	if !ok {
		return
	}
	delete(r.subIDs, sub)
	delete(r.subs, id)

	for _, hash := range sortedHashes(r.waiting) {
		e, ok := r.waiting[hash]
		if !ok {
			continue
		}
		r.run(
			e, &v2Turn{ctx: r.ctx}, invfsm.Unsubscribe{Sub: id},
		)
		r.index(e)
	}
}

// sortedHashes returns the keys of a map in order, so that the same requests
// always lead to the same writes.
func sortedHashes[V any](m map[lntypes.Hash]V) []lntypes.Hash {
	return slices.SortedFunc(maps.Keys(m), func(a, b lntypes.Hash) int {
		return bytes.Compare(a[:], b[:])
	})
}

// compareKeys orders HTLCs by their channel, and then by their index.
func compareKeys(a, b CircuitKey) int {
	return cmp.Or(
		cmp.Compare(a.ChanID.ToUint64(), b.ChanID.ToUint64()),
		cmp.Compare(a.HtlcID, b.HtlcID),
	)
}

// subID returns the number of a channel, or zero for no channel.
func (r *registryV2) subID(sub chan<- interface{}) uint64 {
	if sub == nil {
		return 0
	}
	if id, ok := r.subIDs[sub]; ok {
		return id
	}

	r.lastID++
	r.subs[r.lastID] = sub
	r.subIDs[sub] = r.lastID

	return r.lastID
}

// wakeup runs the entries whose time has come.
func (r *registryV2) wakeup() {
	now := r.now()
	for !r.queue.Empty() {
		top, ok := r.queue.Top().(*v2Wake)
		if !ok || top.at > now {
			return
		}
		r.queue.Pop()

		e, ok := r.entries[top.hash]
		if !ok || e.wake != top.at {
			continue
		}
		e.wake = 0
		r.finish(e)
	}
}

// publishWake tells the wake loop when the next entry is due.
func (r *registryV2) publishWake() {
	var at uint64
	if !r.queue.Empty() {
		if top, ok := r.queue.Top().(*v2Wake); ok {
			at = top.at
		}
	}

	// Only the actor sends, so there is room after the old value is gone.
	select {
	case <-r.wakes:
	default:
	}
	r.wakes <- at
}

// finish runs what is due on an entry, and brings the indexes in line with it.
func (r *registryV2) finish(e *v2Entry) {
	for {
		tick := invfsm.Tick{
			Now: r.now(),
			Height: uint64(r.height) +
				uint64(r.reg.expiryWatcher.blockExpiryDelta),
		}
		if !r.run(e, &v2Turn{ctx: r.ctx}, tick) {
			break
		}
	}

	r.index(e)
}

// index brings the indexes in line with an entry, or drops the entry if it has
// nothing left to do.
func (r *registryV2) index(e *v2Entry) {
	var inv invfsm.Entry
	if idle, ok := e.state.(*invfsm.Idle); ok {
		inv = idle.Inv
	}

	for _, key := range e.pending {
		delete(r.pending, circuitKey(key))
	}
	delete(r.waiting, e.hash)
	delete(r.heights, e.hash)

	if inv.Idle() {
		if r.addrs[e.addr] == e.hash {
			delete(r.addrs, e.addr)
		}
		delete(r.entries, e.hash)

		return
	}

	r.entries[e.hash] = e
	if e.addr != BlankPayAddr {
		r.addrs[e.addr] = e.hash
	}
	e.pending = inv.Pending
	for _, key := range e.pending {
		r.pending[circuitKey(key)] = e.hash
	}
	if len(inv.Waiters) > 0 {
		r.waiting[e.hash] = e
	}
	if inv.HeightBound() {
		r.heights[e.hash] = e
	}
	// An item that comes too early does no harm, so we only add one if the
	// entry is due before the item that it has.
	at := inv.NextWake()
	if at != 0 && (e.wake == 0 || at < e.wake) {
		e.wake = at
		r.queue.Push(&v2Wake{at: at, hash: e.hash})
	}
}

// begin starts a request on an entry.
func (r *registryV2) begin(e *v2Entry, t *v2Turn, req invfsm.Request) {
	r.run(e, t, invfsm.Start{Req: req})
}

// run applies an event to an entry, and carries out the effects until the entry
// is idle again. It returns false if the event had no effect.
func (r *registryV2) run(e *v2Entry, t *v2Turn, ev invfsm.Event) bool {
	var active bool
	for ev != nil {
		state, effects, _, err := protofsm.ApplyEvents(
			e.state, ev, r.env, nil,
		)
		if err != nil {
			// The states accept every answer to their own queries.
			log.Errorf("Invoice %v: event %T in state %v: %v",
				e.hash, ev, e.state, err)
			t.fault = err

			return false
		}
		e.state = state

		// Only the last effect can be a query.
		ev = nil
		for _, effect := range effects {
			active = true
			ev = r.execute(e, t, effect)
		}
	}

	return active
}

// execute carries out an effect. For a query, it returns the answer.
func (r *registryV2) execute(e *v2Entry, t *v2Turn,
	effect invfsm.Effect) invfsm.Event {

	switch f := effect.(type) {
	case invfsm.Load:
		return r.load(e, t)

	case invfsm.Evaluate:
		return r.evaluate(e, t, f.Req)

	case invfsm.AddRow:
		return r.addRow(e, t, f.Req)

	case invfsm.Write:
		return r.write(e, t, f.Req)

	case invfsm.Remove:
		return r.remove(e, t)

	case invfsm.KeepSet:
		e.set = t.next

	case invfsm.DropSet:
		e.set = nil

	case invfsm.SettleHtlc:
		r.settleHtlc(t, f)

	case invfsm.FailHtlc:
		r.resolve(f.Sub, NewFailResolution(
			circuitKey(f.Key), int32(f.AcceptHeight),
			failResult(f.Why),
		))

	case invfsm.TellAdded:
		r.tell(&v2Event{
			kind: eventAdded, hash: e.hash,
			invoice: openView(t.row), index: t.row.AddIndex,
		})

	case invfsm.TellState:
		r.tell(&v2Event{
			kind: eventState, hash: e.hash, invoice: t.row,
			index: t.row.SettleIndex,
		})

	case invfsm.TellSets:
		r.tellSets(e, t, f.After)

	case invfsm.CollectRow:
		r.collect(e, t)

	case invfsm.Reply:
		t.answer = f
	}

	return nil
}

// now returns the time for the states.
func (r *registryV2) now() uint64 {
	return fsmTime(r.reg.cfg.Clock.Now())
}

// view returns what the states see of an invoice after a call with the set id.
func (r *registryV2) view(inv *Invoice, setID *SetID) *invfsm.Row {
	row := viewRow(inv, (*[32]byte)(setID), r.reg.cfg.HtlcHoldDuration)
	row.Partial = row.Amp && setID != nil

	return row
}

// load reads the row of an entry.
func (r *registryV2) load(e *v2Entry, t *v2Turn) invfsm.Event {
	ref := InvoiceRefByHash(e.hash)
	if t.pay != nil {
		ref = t.pay.invoiceRef()
	}
	invoice, err := r.reg.idb.LookupInvoice(t.ctx, ref)

	// The HTLC has the hash of this invoice and the address of another one.
	// That says something about the HTLC, but not about the invoice, which
	// may hold the HTLCs of someone else.
	if errors.Is(err, ErrInvRefEquivocation) {
		t.equivocal = true
		invoice, err = r.reg.idb.LookupInvoice(
			t.ctx, InvoiceRefByHash(e.hash),
		)
	}

	return r.loaded(e, t, &invoice, err)
}

// loaded returns the answer to a read.
func (r *registryV2) loaded(e *v2Entry, t *v2Turn, invoice *Invoice,
	err error) invfsm.Event {

	// This says whether we added the row.
	if err == nil || isInvoiceNotFound(err) {
		delete(r.claims, e.hash)
	}

	ans := invfsm.Loaded{Now: r.now()}
	switch {
	case err == nil:
		t.row = invoice
		e.addr = invoice.Terms.PaymentAddr
		ans.Invoice = r.view(invoice, nil)

	case !isInvoiceNotFound(err):
		t.err = err
		ans.Res = invfsm.ResultUnknown

	case e.set != nil:
		t.row = e.set
		t.memory = true
		ans.Res = invfsm.ResultMissing
		ans.Invoice = r.view(e.set, nil)

	default:
		t.err = err
		ans.Res = invfsm.ResultMissing
	}

	return ans
}

// evaluate runs the rules of a request on a memory set, or on the rebuilt
// invoice that starts one.
func (r *registryV2) evaluate(e *v2Entry, t *v2Turn,
	req invfsm.Request) invfsm.Event {

	base := e.set
	if base == nil {
		base = t.brought
	}

	var done invfsm.Decision
	next, err := CopyInvoice(base)
	if err == nil {
		next, err = UpdateInvoice(
			&e.hash, next, r.reg.cfg.Clock.Now(),
			func(inv *Invoice) (*InvoiceUpdateDesc, error) {
				desc, d, err := t.decide(
					req, inv, r.reg.cfg.HtlcHoldDuration,
				)
				done = d

				return desc, err
			}, memoryInvoiceUpdater{},
		)
	}

	// The set stays as it was.
	if err != nil {
		log.Errorf("Unable to update BOLT 12 set %v: %v", e.hash, err)
		t.fault = err
		next = base
	}
	t.next = next

	return invfsm.Evaluated{Invoice: r.view(next, nil), Why: done.Why}
}

// addRow inserts the invoice of a request.
func (r *registryV2) addRow(e *v2Entry, t *v2Turn,
	req invfsm.Request) invfsm.Event {

	// A memory set is written as the rules left it.
	invoice := t.next
	switch {
	case req.Op == invfsm.OpAdd:
		invoice = t.brought

	case req.Source == invfsm.SourceSpontaneous:
		added := *t.brought
		invoice = &added

		taken, err := r.ampTaken(t)
		if err != nil {
			t.err = err
			return invfsm.Added{
				Res: invfsm.ResultUnknown, Now: r.now(),
			}
		}
		if taken {
			return invfsm.Added{
				Res: invfsm.ResultRefused, Now: r.now(),
			}
		}
	}

	ans := invfsm.Added{Now: r.now()}
	_, err := r.reg.idb.AddInvoice(t.ctx, invoice, e.hash)
	switch {
	case errors.Is(err, ErrDuplicateInvoice),
		errors.Is(err, ErrDuplicatePayAddr):

		t.err = err
		ans.Res = invfsm.ResultRefused

		return ans

	case err != nil:
		t.err = err
		ans.Res = invfsm.ResultUnknown

		// If the row is there after all, then an AMP HTLC has to find
		// it.
		if invoice.Terms.PaymentAddr != BlankPayAddr {
			e.claim = invoice.Terms.PaymentAddr
			r.claims[e.hash] = e
		}

		return ans
	}

	t.row = invoice
	e.addr = invoice.Terms.PaymentAddr
	ans.Invoice = r.view(invoice, nil)

	return ans
}

// ampTaken returns true if the child hash or the set id of a spontaneous AMP
// HTLC belongs to another invoice. The insert doesn't notice, since the row has
// a hash of its own.
func (r *registryV2) ampTaken(t *v2Turn) (bool, error) {
	if t.pay.amp == nil {
		return false, nil
	}
	if e, ok := r.entries[t.pay.hash]; ok && e.set != nil {
		return true, nil
	}

	for _, ref := range []InvoiceRef{
		InvoiceRefByHash(t.pay.hash),
		InvoiceRefBySetIDFiltered(*t.pay.setID()),
	} {
		_, err := r.reg.idb.LookupInvoice(t.ctx, ref)
		if err == nil {
			return true, nil
		}
		if !isNoInvoiceRow(err) {
			return false, err
		}
	}

	return false, nil
}

// write runs the rules of a request on the row, and writes what they decide.
func (r *registryV2) write(e *v2Entry, t *v2Turn,
	req invfsm.Request) invfsm.Event {

	var (
		ref   = InvoiceRefByHash(e.hash)
		setID = t.setID
	)
	if req.Op == invfsm.OpPay {
		ref = t.pay.invoiceRef()
		setID = (*SetID)(t.pay.setID())
	}

	// The store can run the callback more than once. Only the last run
	// counts.
	var done invfsm.Decision
	invoice, err := r.reg.idb.UpdateInvoice(
		t.ctx, ref, setID,
		func(inv *Invoice) (*InvoiceUpdateDesc, error) {
			t.again = inv.State.PreimageReleased()

			desc, d, err := t.decide(
				req, inv, r.reg.cfg.HtlcHoldDuration,
			)
			done = d

			return desc, err
		},
	)

	ans := invfsm.Wrote{Done: done, Now: r.now()}
	switch {
	case err == nil:
		t.row = invoice
		e.addr = invoice.Terms.PaymentAddr
		ans.Invoice = r.view(invoice, setID)

		return ans

	case isInvoiceUpdateNotFoundErr(err), isNoInvoiceRow(err):
		ans.Res = invfsm.ResultMissing

	default:
		ans.Res = invfsm.ResultUnknown
	}
	t.err = err
	log.Debugf("Invoice %v: request %d failed: %v", e.hash, req.Op, err)

	return ans
}

// remove deletes the row that was added for a spontaneous HTLC.
func (r *registryV2) remove(e *v2Entry, t *v2Turn) invfsm.Event {
	err := r.reg.deleteSpontaneousInvoice(e.hash, t.row)
	if err == nil {
		return invfsm.Removed{Now: r.now()}
	}

	log.Errorf("Unable to remove spontaneous invoice %v: %v", e.hash, err)
	t.err = errors.Join(t.err, fmt.Errorf("unable to remove rejected "+
		"spontaneous invoice: %w", err))

	return invfsm.Removed{Res: invfsm.ResultUnknown, Now: r.now()}
}

// settleHtlc settles a held HTLC to a waiter.
func (r *registryV2) settleHtlc(t *v2Turn, f invfsm.SettleHtlc) {
	key := circuitKey(f.Key)
	preimage, err := releasedPreimage(t.row, key)
	if err != nil {
		log.Errorf("Unable to settle htlc %v: %v", key, err)
		return
	}

	r.resolve(f.Sub, NewSettleResolution(
		preimage, key, int32(t.row.Htlcs[key].AcceptHeight),
		ResultSettled,
	))
}

// resolve sends a resolution to a waiter.
func (r *registryV2) resolve(sub uint64, res HtlcResolution) {
	ch, ok := r.subs[sub]
	if !ok {
		return
	}

	select {
	case ch <- res:
	case <-r.reg.quit:
	}
}

// collect deletes the row of a canceled invoice. This is best effort.
func (r *registryV2) collect(e *v2Entry, t *v2Turn) {
	if CheckCanceledDelete(t.row) != nil {
		return
	}

	ref := InvoiceDeleteRef{
		PayHash:     e.hash,
		AddIndex:    t.row.AddIndex,
		SettleIndex: t.row.SettleIndex,
	}
	if t.row.Terms.PaymentAddr != BlankPayAddr {
		ref.PayAddr = &t.row.Terms.PaymentAddr
	}
	err := r.reg.idb.DeleteInvoice(t.ctx, []InvoiceDeleteRef{ref})
	if err != nil {
		log.Warnf("Invoice %v could not be deleted: %v", e.hash, err)
	}
}

// describe turns the decision on any request but a payment into an update of
// the invoice.
func describe(d invfsm.Decision, req invfsm.Request,
	t *v2Turn) (*InvoiceUpdateDesc, error) {

	key := circuitKey(req.Key)

	switch d.Act {
	case invfsm.ActNone:
		return nil, nil

	case invfsm.ActCancelHtlc:
		return &InvoiceUpdateDesc{
			UpdateType:  CancelHTLCsUpdate,
			CancelHtlcs: map[CircuitKey]struct{}{key: {}},
		}, nil

	case invfsm.ActCancelInvoice:
		return &InvoiceUpdateDesc{
			UpdateType: CancelInvoiceUpdate,
			State: &InvoiceStateUpdateDesc{
				NewState: ContractCanceled,
			},
		}, nil

	case invfsm.ActSettle:
		return &InvoiceUpdateDesc{
			UpdateType: SettleHodlInvoiceUpdate,
			State: &InvoiceStateUpdateDesc{
				NewState: ContractPendingSettle,
				Preimage: t.preimage,
			},
		}, nil

	case invfsm.ActFinalize:
		return &InvoiceUpdateDesc{
			UpdateType:    FinalizeHTLCsUpdate,
			FinalizeHtlcs: map[CircuitKey]bool{key: req.Paid},
		}, nil

	default:
		return nil, fmt.Errorf("unexpected act %d", d.Act)
	}
}
