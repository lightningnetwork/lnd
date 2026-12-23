package invoices_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing/synctest"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/amp"
	"github.com/lightningnetwork/lnd/bolt12handler/envelope"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/fn/v2"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
)

// A world is the production registry with everything around it simulated: the
// links that hand in HTLCs, the invoice clients, the HTLC interceptor, the
// source of final outcomes, the chain, the clock and the faults of the store.
// It runs a trace of steps, and it has to run inside a synctest bubble. The
// same trace gives the same run.
//
// The differential test runs a trace on both registries and compares what comes
// out. The simulation runs it on the new one, with faults, and checks the
// numbered properties of docs/invoice_registry_requirements.md.
//
// What is not like in production:
//
//  1. The rebuild of a BOLT 12 invoice checks the path id, the hash and the
//     expiry, but there is no offer store and no price.
//  2. A link that gets an error from the registry doesn't fail its channel. It
//     hands in the HTLC again when it restarts. A resolver can ask for any
//     HTLC, while the link still waits.
//  3. While an HTLC arrives, no second one does. Both registries put them in
//     line with a mutex, and a goroutine that waits for a mutex stops the
//     virtual time.
//  4. The links and clients always read, except where a step says otherwise.
//  5. A chain has one outcome for an HTLC, so two outcomes never overlap.
//  6. No client subscribes while the node stops. Neither registry keeps the
//     wait group safe then, and the client is told to go in any case.

const (
	// worldValue is what the invoices ask for.
	worldValue = lnwire.MilliSatoshi(100_000)

	// worldHold is the hold duration of an MPP set.
	worldHold = 2 * time.Minute

	// worldRejectDelta is the CLTV margin for every member of a set, and
	// worldFinalDelta the one of the HTLC that completes it.
	worldRejectDelta = 4
	worldFinalDelta  = 10

	// worldHoldDelta is how many blocks before the expiry of its HTLCs an
	// accepted hold invoice is canceled.
	worldHoldDelta = 12

	// worldRetry is the longest time until the registry tries again after
	// a store error.
	worldRetry = time.Minute + time.Second

	// worldReconcile is how often the registry asks for missed outcomes.
	worldReconcile = 5 * time.Minute

	// worldLinks is the number of links.
	worldLinks = 2

	// worldLag is the virtual time that the slowest part of an injected
	// overlap takes to get in line.
	worldLag = time.Millisecond
)

// opKind is the kind of a step.
type opKind uint8

const (
	opPay opKind = iota
	opReplay
	opAdd
	opSettle
	opCancel
	opExpire
	opFinal
	opTime
	opBlocks
	opLinkRestart
	opNodeRestart
	opSubAll
	opSubOne
	opUnsub
	numOps
)

// String returns the name of the kind.
func (k opKind) String() string {
	return [...]string{
		"pay", "replay", "add", "settle", "cancel", "expire", "final",
		"time", "blocks", "linkrestart", "noderestart", "suball",
		"subone", "unsub", "none",
	}[min(k, numOps)]
}

// worldOp is what happens in a step. The meaning of the arguments depends on
// the kind.
type worldOp struct {
	kind    opKind
	a, b, c uint8
}

// chaosKind is what goes wrong at a call to the store.
type chaosKind uint8

const (
	// chaosNone is no fault.
	chaosNone chaosKind = iota

	// chaosFail fails the call before it does anything.
	chaosFail

	// chaosLostAck does the call, and then returns an error.
	chaosLostAck

	// chaosOutage fails all calls from here on, for some steps.
	chaosOutage

	// chaosCrash kills the node before the call.
	chaosCrash

	// chaosCrashAfter kills the node after the call.
	chaosCrashAfter

	// chaosOverlap runs a second operation while the call is running.
	chaosOverlap

	// chaosOverlapAfter does the same once the call is done, but before
	// the registry knows.
	chaosOverlapAfter

	// chaosIntercept runs a second operation while the interceptor thinks.
	chaosIntercept

	numChaos
)

// String returns the name of the fault.
func (k chaosKind) String() string {
	return [...]string{
		"none", "fail", "lostack", "outage", "crash", "crashafter",
		"overlap", "overlapafter", "intercept", "?",
	}[min(k, numChaos)]
}

// isOverlap returns true if the fault runs a second operation.
func (k chaosKind) isOverlap() bool {
	return k == chaosOverlap || k == chaosOverlapAfter ||
		k == chaosIntercept
}

// worldStep is one step of a trace.
type worldStep struct {
	op worldOp

	// chaos hits the call to the store with the number nth.
	chaos chaosKind
	nth   uint8

	// slow makes the faulty call take longer than the hold duration.
	slow bool

	// second is the operation of an overlap.
	second worldOp
}

// String returns the step in a short form.
func (s worldStep) String() string {
	out := fmt.Sprintf("%v(%d,%d,%d)", s.op.kind, s.op.a, s.op.b, s.op.c)
	if s.chaos != chaosNone {
		out += fmt.Sprintf(" %v@%d", s.chaos, s.nth)
	}
	if s.chaos.isOverlap() {
		out += fmt.Sprintf(" with %v(%d,%d,%d) slow=%v",
			s.second.kind, s.second.a, s.second.b, s.second.c,
			s.slow)
	}

	return out
}

// worldConfig is what stays the same in a run.
type worldConfig struct {
	// v2 selects the new registry.
	v2 bool

	// collect deletes canceled invoices on the fly.
	collect bool

	// keysendHold is how long a keysend payment is held.
	keysendHold time.Duration

	// bolt12 is true if the store knows BOLT 12 invoices.
	bolt12 bool

	// offerID is the id of the offer row in a SQL store.
	offerID int64

	// check turns the checker on.
	check bool

	// late makes the ticks of the clock come late. The current registry
	// needs this: at the very time of an expiry, it asks for ticks until
	// the time moves on.
	late bool
}

// lateClock is a clock whose ticks come as late as they can on a computer that
// has nothing else to do.
type lateClock struct {
	clock.DefaultClock
}

// TickAt sends the time once the given time is over.
func (lateClock) TickAt(t time.Time) <-chan time.Time {
	return time.After(time.Until(t) + 1)
}

// worldSlot is an invoice that the steps can use.
type worldSlot struct {
	kind     string
	preimage lntypes.Preimage
	hash     lntypes.Hash
	addr     [32]byte
	value    lnwire.MilliSatoshi

	// foreign is the address of the hold invoice that someone else adds
	// with the hash of a BOLT 12 invoice.
	foreign [32]byte
}

const (
	slotAMP         = 5
	slotBolt12      = 6
	slotKeysend     = 8
	slotSpontaneous = 9
	numSlots        = 10
)

// worldHtlc is an HTLC that a link handed in.
type worldHtlc struct {
	key     invpkg.CircuitKey
	link    int
	slot    int
	hash    lntypes.Hash
	setID   *[32]byte
	amt     lnwire.MilliSatoshi
	expiry  uint32
	payload *mockPayload

	// plan is the answer of the interceptor.
	plan uint8

	// byLink is the link as a waiter, and byResolver the resolver that asks
	// for the HTLC once its channel is on chain, or nil.
	byLink     *worldWaiter
	byResolver *worldWaiter

	// done is true once nobody asks for the HTLC anymore.
	done bool

	// everSettled is true if the preimage was given out.
	everSettled bool

	// unread is true if the HTLC was accepted before the last start, and
	// the registry could not serve it since. So it doesn't know of it.
	unread bool

	// expired is true if the chain backend was told that there is no
	// preimage, so that it gives up on the HTLC.
	expired bool
}

// waiters returns everyone who asked for the HTLC.
func (h *worldHtlc) waiters() []*worldWaiter {
	if h.byResolver == nil {
		return []*worldWaiter{h.byLink}
	}

	return []*worldWaiter{h.byLink, h.byResolver}
}

// held returns true if anyone waits for a resolution.
func (h *worldHtlc) held() bool {
	return slices.ContainsFunc(h.waiters(), func(w *worldWaiter) bool {
		return w.held
	})
}

// failed returns the waiter that got a fail, if nobody waits anymore. If the
// resolver asked again after the link got a fail, then its answer counts.
func (h *worldHtlc) failed() *worldWaiter {
	if h.held() {
		return nil
	}
	for _, waiter := range h.waiters() {
		_, settled := waiter.res.(*invpkg.HtlcSettleResolution)
		if settled || waiter.errored {
			return nil
		}
	}
	for _, waiter := range h.waiters() {
		if _, ok := waiter.res.(*invpkg.HtlcFailResolution); ok {
			return waiter
		}
	}

	return nil
}

// worldWaiter is someone who handed in an HTLC.
type worldWaiter struct {
	name string
	hodl chan interface{}

	// held is true while it waits for a resolution, and heldAt says since
	// when.
	held   bool
	heldAt time.Time

	// budget counts the calls that returned "held" on the channel, minus
	// the resolutions that came there.
	budget int

	// res is the last resolution, or nil, and resStep the step in which it
	// came.
	res     invpkg.HtlcResolution
	resStep int

	// errored is true if the last call returned an error.
	errored bool
}

// worldLink is a link and its channel for resolutions.
type worldLink struct {
	hodl   chan interface{}
	nextID uint64
}

// worldEvent is an event that a client got.
type worldEvent struct {
	settled bool
	invoice *invpkg.Invoice
}

// worldClient is an invoice client.
type worldClient struct {
	id     int
	live   bool
	cancel func()
	quit   chan struct{}

	// stuck is true if the client never reads.
	stuck bool

	// slot is the invoice of a client of one invoice, or -1.
	slot int

	// adds and settles are the indexes that the client passed in.
	adds, settles uint64

	// deaf is true once the node of the client stops.
	deaf atomic.Bool

	mu     sync.Mutex
	events []worldEvent
}

// stop ends the client.
func (c *worldClient) stop() {
	c.cancel()
	close(c.quit)
}

// take returns the events that came since the last call.
func (c *worldClient) take() []worldEvent {
	c.mu.Lock()
	defer c.mu.Unlock()

	events := c.events
	c.events = nil

	return events
}

// put records an event.
func (c *worldClient) put(ev worldEvent) {
	if c.deaf.Load() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	c.events = append(c.events, ev)
}

// world is one run.
type world struct {
	cfg   worldConfig
	raw   invpkg.InvoiceDB
	clock clock.Clock

	store    *worldStore
	blocks   chan *chainntnfs.BlockEpoch
	finals   *worldFinals
	recon    *swarmReconstructor
	gate     *worldInterceptor
	registry *invpkg.InvoiceRegistry
	stopped  bool
	height   uint32

	slots   [numSlots]*worldSlot
	links   [worldLinks]*worldLink
	htlcs   map[invpkg.CircuitKey]*worldHtlc
	order   []*worldHtlc
	clients []*worldClient

	// step is the number of the step, and now the step itself.
	step int
	now  worldStep

	// second is the prepared operation of an overlap, until it starts.
	second func()

	// secondDone is closed once the second operation is done, and
	// secondReport records what came out of it.
	secondDone   chan struct{}
	secondReport func()

	// cuts is set once a node stops in the middle of a step. It says how
	// many resolutions each channel had by then.
	cuts map[chan interface{}]int

	// overlapping is true while a store call or the interceptor waits for
	// the second operation.
	overlapping atomic.Bool

	// oracle checks the run.
	oracle *oracle

	// log has a line for everything that the outside can see.
	log []string

	// failures are the broken properties.
	failures []string
}

// newWorld starts a registry over a store.
func newWorld(cfg worldConfig, db invpkg.InvoiceDB) *world {
	w := &world{
		cfg:    cfg,
		raw:    db,
		clock:  clock.NewDefaultClock(),
		height: 100,
		htlcs:  make(map[invpkg.CircuitKey]*worldHtlc),
		finals: &worldFinals{
			recorded: make(map[invpkg.CircuitKey]outcome),
		},
	}
	if cfg.late {
		w.clock = lateClock{}
	}
	w.gate = &worldInterceptor{w: w, seen: make(map[invpkg.CircuitKey]int)}
	w.recon = &swarmReconstructor{
		invoices: make(map[chainhash.Hash]*invpkg.Invoice),
		clock:    w.clock,
	}
	w.oracle = newOracle(w)

	kinds := [numSlots]string{
		"mpp", "mpp", "any", "hold", "hold", "amp", "bolt12", "bolt12",
		"keysend", "spontaneous",
	}
	for n, kind := range kinds {
		preimage := swarmPreimage("world", n)
		slot := &worldSlot{
			kind:     kind,
			preimage: preimage,
			hash:     preimage.Hash(),
			addr:     swarmPreimage("worldaddr", n),
			value:    worldValue,
			foreign:  swarmPreimage("foreign", n),
		}
		if kind == "any" {
			slot.value = 0
		}
		w.slots[n] = slot
	}
	for n := range w.links {
		w.links[n] = &worldLink{hodl: make(chan interface{}, 1024)}
	}
	w.start()

	return w
}

// issue creates the BOLT 12 invoice of a slot, so that it can be rebuilt.
func (w *world) issue(slot *worldSlot) {
	offer := [32]byte{0xaa}
	payer := make([]byte, 33)
	payer[0] = 0x02
	payer[1] = slot.hash[0]

	data := testRegistryEnvelope(payer)
	data.OfferHash = fn.Some(offer)
	encoded, err := envelope.Encode(data)
	if err != nil {
		panic(err)
	}

	w.recon.invoices[slot.addr] = &invpkg.Invoice{
		CreationDate: w.clock.Now(),
		Terms: invpkg.ContractTerm{
			Expiry:          2 * time.Hour,
			FinalCltvDelta:  worldFinalDelta,
			PaymentPreimage: &slot.preimage,
			PaymentAddr:     slot.addr,
			Value:           slot.value,
			Features:        bolt12Features,
		},
		IsBolt12:       true,
		Bolt12Envelope: encoded,
		OfferID:        fn.Some(w.cfg.offerID),
		OfferHash:      offer[:],
		InvreqPayerID:  payer,
	}
}

// start starts a registry. It tries again if the store fails.
func (w *world) start() {
	var faulted bool
	for {
		w.blocks = make(chan *chainntnfs.BlockEpoch)
		w.finals.live = make(chan invpkg.FinalHtlcOutcome, 64)
		w.store = &worldStore{w: w, inner: w.raw}

		watcher := invpkg.NewInvoiceExpiryWatcher(
			w.clock, worldHoldDelta, w.height, nil,
			&mockChainNotifier{blockChan: w.blocks},
		)
		cfg := invpkg.RegistryConfig{
			FinalCltvRejectDelta:       worldRejectDelta,
			HtlcHoldDuration:           worldHold,
			HtlcInterceptor:            w.gate,
			AcceptAMP:                  true,
			AcceptKeySend:              true,
			KeysendHoldTime:            w.cfg.keysendHold,
			GcCanceledInvoicesOnTheFly: w.cfg.collect,
			Clock:                      w.clock,
			FinalHtlcSource:            w.finals,
			SettleReconcileInterval:    worldReconcile,
			Bolt12Reconstructor:        w.recon,
			RegistryV2:                 w.cfg.v2,
		}
		w.registry = invpkg.NewRegistry(w.store, watcher, &cfg)

		// The fault of a restart hits the first start.
		if !faulted && w.now.op.kind == opNodeRestart &&
			!w.now.chaos.isOverlap() {

			w.store.arm(w.now)
		}
		if !faulted && w.now.op.kind == opNodeRestart {
			w.resolveEarly(w.now.op)
		}
		faulted = true
		err := w.registry.Start()
		w.store.disarm()
		if err == nil && !w.store.isDead() {
			w.stopped = false
			return
		}

		// The node doesn't come up without its store.
		w.logf("start failed")
		w.store.kill()
		_ = w.registry.Stop()
		w.oracle.trouble()
		time.Sleep(time.Second)
	}
}

// resolveEarly lets a resolver ask for an expired HTLC in some of the restarts,
// before the registry starts. A node starts its resolvers first.
func (w *world) resolveEarly(op worldOp) {
	if op.b%2 == 0 {
		w.prepare(worldOp{kind: opExpire, a: op.c})()()
	}
}

// close stops everything.
func (w *world) close() {
	if !w.stopped {
		_ = w.registry.Stop()
	}
	for _, client := range w.clients {
		if client.live {
			client.stop()
		}
	}

	// A goroutine that is left after this never ends, and fails the test.
	time.Sleep(time.Second)
	synctest.Wait()
}

// logf records something that the outside can see.
func (w *world) logf(format string, args ...any) {
	w.log = append(w.log, fmt.Sprintf("%03d ", w.step)+
		fmt.Sprintf(format, args...))
}

// run runs one step to its end.
func (w *world) run(s worldStep) {
	w.step++
	w.now = s
	w.oracle.before()

	first := w.prepare(s.op)
	if s.chaos.isOverlap() {
		w.prepareSecond(s)
	}
	w.store.arm(s)

	report := first()
	synctest.Wait()

	// An overlap that started in a timer can still be running.
	if s.chaos.isOverlap() {
		time.Sleep(worldHold + 2*time.Second)
		synctest.Wait()
		if w.overlapping.Load() {
			time.Sleep(worldHold + 2*time.Second)
			synctest.Wait()
		}
	}
	w.store.disarm()
	report()
	if s.chaos.isOverlap() {
		// If it never got to overlap with anything, then it runs now.
		if second := w.second; second != nil {
			w.second = nil
			second()
		}
		<-w.secondDone
		w.secondReport()
	}

	w.settle()
	if w.store.isDead() || w.stopped {
		w.logf("node is down")
		w.restart(s.nth%2 == 0)
	}
	w.oracle.after()

	// A link needs a moment to write down a resolution. Until then, it can
	// hand in the HTLC again.
	w.commit(w.step)
}

// prepareSecond prepares the operation of an overlap.
func (w *world) prepareSecond(s worldStep) {
	// See number 3 in the list of what is not like in production.
	arrives := func(kind opKind) bool {
		return kind == opPay || kind == opReplay ||
			kind == opLinkRestart
	}
	op := s.second
	twice := s.op.kind == opFinal && op.kind == opFinal
	if twice || arrives(s.op.kind) && arrives(op.kind) {
		op.kind = opCancel
	}

	// These move the world itself.
	switch op.kind {
	case opTime, opSubAll, opSubOne, opUnsub:
		op.kind = opCancel
	}

	// See number 6.
	subscribes := s.op.kind == opSubAll || s.op.kind == opSubOne
	if subscribes && op.kind == opNodeRestart {
		op.kind = opCancel
	}

	call := w.prepare(op)

	// A node that stops in the middle is brought up by the step.
	if op.kind == opNodeRestart {
		reg := w.registry
		call = func() func() {
			w.hangUp()
			_ = reg.Stop()
			return func() { w.stopped = true }
		}
	}

	done := make(chan struct{})
	w.secondDone = done
	w.second = func() {
		defer close(done)
		w.secondReport = call()
	}
}

// hangUp makes the links and clients of a node that stops deaf. While it stops,
// the registry can send or give up, and the choice is the runtime's.
func (w *world) hangUp() {
	w.cuts = make(map[chan interface{}]int)
	for _, link := range w.links {
		w.cuts[link.hodl] = len(link.hodl)
	}
	for _, htlc := range w.order {
		if htlc.byResolver != nil {
			hodl := htlc.byResolver.hodl
			w.cuts[hodl] = len(hodl)
		}
	}
	for _, client := range w.clients {
		client.deaf.Store(true)
	}
}

// overlap starts the second operation of the step, and lets time pass until it
// waits for the registry.
func (w *world) overlap() {
	second := w.second
	if second == nil {
		return
	}
	w.second = nil

	w.overlapping.Store(true)
	defer w.overlapping.Store(false)

	go second()
	delay := worldLag
	if w.now.slow {
		delay = worldHold + time.Second
	}
	time.Sleep(delay)

	// The interceptor of one HTLC must not hold up anything else.
	if w.now.chaos != chaosIntercept {
		return
	}
	select {
	case <-w.secondDone:
	default:
		w.failf("L-SRV-1", "%v waits for the interceptor",
			w.now.second.kind)
	}
}

// settle waits until nothing happens anymore, and collects what came out.
func (w *world) settle() {
	synctest.Wait()

	read := func(hodl chan interface{},
		waiter func(*worldHtlc) *worldWaiter) {

		var got []invpkg.HtlcResolution
		for len(hodl) > 0 {
			res, ok := (<-hodl).(invpkg.HtlcResolution)
			if !ok {
				w.failf("S-SUB", "strange resolution")
				continue
			}
			got = append(got, res)
		}
		if w.cuts != nil {
			got = got[:min(len(got), w.cuts[hodl])]
		}
		order := func(a, b invpkg.HtlcResolution) int {
			return int(a.CircuitKey().HtlcID) -
				int(b.CircuitKey().HtlcID)
		}
		slices.SortStableFunc(got, order)
		for _, res := range got {
			htlc, ok := w.htlcs[res.CircuitKey()]
			if !ok {
				w.failf("S-SUB-1", "resolution for unknown "+
					"htlc %v", res.CircuitKey())

				continue
			}
			w.resolved(htlc, waiter(htlc), res, true)
		}
	}
	for _, link := range w.links {
		read(link.hodl, func(htlc *worldHtlc) *worldWaiter {
			return htlc.byLink
		})
	}
	for _, htlc := range w.order {
		if htlc.byResolver == nil {
			continue
		}
		read(htlc.byResolver.hodl, func(*worldHtlc) *worldWaiter {
			return htlc.byResolver
		})
	}

	for _, client := range w.clients {
		for _, ev := range client.take() {
			w.logf("client %d %s", client.id, describeEvent(ev))
			w.oracle.event(client, ev)
		}
	}
}

// describeEvent returns an event as text.
func describeEvent(ev worldEvent) string {
	series := "new"
	if ev.settled {
		series = "settled"
	}

	return fmt.Sprintf("%s %s", series, describeInvoice(ev.invoice))
}

// describeInvoice returns an invoice as text.
func describeInvoice(inv *invpkg.Invoice) string {
	var out strings.Builder
	fmt.Fprintf(&out, "#%d %v paid=%d settle=%d", inv.AddIndex, inv.State,
		inv.AmtPaid, inv.SettleIndex)

	keys := slices.SortedFunc(maps.Keys(inv.Htlcs), compareKeys)
	for _, key := range keys {
		htlc := inv.Htlcs[key]
		fmt.Fprintf(&out, " %v:%v/%d@%d", key, htlc.State, htlc.Amt,
			htlc.AcceptHeight)
	}
	for _, id := range sortedSets(inv.AMPState) {
		state := inv.AMPState[id]
		fmt.Fprintf(&out, " set%x:%v/%d#%d", id[:2], state.State,
			state.AmtPaid, state.SettleIndex)
	}

	return out.String()
}

// sortedSets returns the set ids in order.
func sortedSets(sets invpkg.AMPInvoiceState) []invpkg.SetID {
	return slices.SortedFunc(maps.Keys(sets), func(a, b invpkg.SetID) int {
		return slices.Compare(a[:], b[:])
	})
}

// compareKeys orders circuit keys.
func compareKeys(a, b invpkg.CircuitKey) int {
	if a.ChanID != b.ChanID {
		return int(a.ChanID.ToUint64()) - int(b.ChanID.ToUint64())
	}

	return int(a.HtlcID) - int(b.HtlcID)
}

// resolved records a resolution. It came through the channel of the waiter, or
// as the answer to its call.
func (w *world) resolved(htlc *worldHtlc, waiter *worldWaiter,
	res invpkg.HtlcResolution, async bool) {

	via := "call"
	if async {
		via = "channel"
	}
	switch r := res.(type) {
	case *invpkg.HtlcSettleResolution:
		w.logf("%v settle %v to %s via %s", htlc.key, r.Outcome,
			waiter.name, via)

	case *invpkg.HtlcFailResolution:
		w.logf("%v fail %v height=%d to %s via %s", htlc.key,
			r.Outcome, r.AcceptHeight, waiter.name, via)
	}
	w.oracle.resolution(htlc, waiter, res, async)

	if async {
		waiter.budget--
	}
	waiter.held = false
	waiter.res, waiter.resStep = res, w.step
	if _, ok := res.(*invpkg.HtlcSettleResolution); ok {
		htlc.everSettled = true
	}
}

// failf records a broken property.
func (w *world) failf(id, format string, args ...any) {
	msg := fmt.Sprintf("%s: %s", id, fmt.Sprintf(format, args...))
	w.failures = append(w.failures, fmt.Sprintf("step %d: %s", w.step, msg))
	w.logf("BROKEN %s", msg)
}

// prepare readies an operation. The function that it returns only talks to the
// registry, so it can run in another goroutine. It returns one that records
// what came out.
func (w *world) prepare(op worldOp) func() func() {
	nothing := func() {}
	ctx := context.Background()
	reg := w.registry

	// simple runs a call that returns an error or nothing.
	simple := func(call func() error, note func(error)) func() func() {
		return func() func() {
			err := call()

			return func() {
				w.logf("%v(%d) %s", op.kind, op.a,
					describeError(err))
				w.oracle.callDone(op.kind, err)
				if note != nil {
					note(err)
				}
			}
		}
	}

	switch op.kind {
	case opPay:
		htlc := w.newHtlc(op)

		return w.handIn(htlc, htlc.byLink)

	// A resolver takes over an HTLC, or it starts over.
	case opReplay:
		open := w.replayable(-1)
		if len(open) == 0 {
			break
		}
		htlc := open[int(op.a)%len(open)]
		old := htlc.byResolver
		htlc.byResolver = &worldWaiter{
			name: "resolver", hodl: make(chan interface{}, 16),
		}
		call := w.handIn(htlc, htlc.byResolver)

		return func() func() {
			if old != nil {
				reg.HodlUnsubscribeAll(old.hodl)
			}

			return call()
		}

	case opAdd:
		return w.prepareAdd(op)

	case opSettle:
		slot := w.slots[int(op.a)%slotKeysend]
		w.oracle.allow(opSettle, slot.hash)

		return simple(func() error {
			return reg.SettleHodlInvoice(ctx, slot.preimage)
		}, func(err error) {
			w.oracle.settled(slot, err)
		})

	case opCancel:
		hash := w.pickHash(op)
		w.oracle.allow(opCancel, hash)

		return simple(func() error {
			return reg.CancelInvoice(ctx, hash)
		}, func(err error) {
			w.oracle.canceled(hash, err)
		})

	case opExpire:
		if len(w.order) == 0 {
			break
		}
		htlc := w.order[len(w.order)-1-int(op.a)%len(w.order)]
		w.oracle.allow(opExpire, htlc.hash)

		return func() func() {
			preimage, found, err := reg.ResolveExitHopHtlcAtExpiry(
				ctx, htlc.hash, htlc.setID, htlc.key,
			)

			return func() {
				w.logf("expire %v found=%v %s", htlc.key, found,
					describeError(err))
				w.oracle.callDone(op.kind, err)
				w.oracle.expired(htlc, preimage, found, err)
			}
		}

	case opFinal:
		return w.prepareFinal(op)

	case opTime:
		d := []time.Duration{
			10 * time.Second, time.Minute, worldHold / 2,
			worldHold + time.Second, 20 * time.Minute, time.Hour,
		}[int(op.a)%6]

		return func() func() {
			time.Sleep(d)
			return nothing
		}

	case opBlocks:
		w.height += []uint32{1, 5, 20, 60}[int(op.a)%4]
		blocks, height := w.blocks, w.height

		return func() func() {
			select {
			case blocks <- &chainntnfs.BlockEpoch{
				Height: int32(height),
			}:

			// A node that is down hears of no blocks.
			case <-time.After(time.Hour):
			}

			return nothing
		}

	case opLinkRestart:
		n := int(op.a) % worldLinks
		link := w.links[n]
		old := link.hodl
		link.hodl = make(chan interface{}, 1024)
		again := w.replayable(n)
		calls := make([]func() func(), 0, len(again))
		for _, htlc := range again {
			htlc.byLink = &worldWaiter{
				name: htlc.byLink.name, hodl: link.hodl,
			}
			calls = append(calls, w.handIn(htlc, htlc.byLink))
		}

		return func() func() {
			reg.HodlUnsubscribeAll(old)

			// The link never reads what came before it stopped.
			sent := len(old)
			reports := make([]func(), 0, len(calls))
			for _, call := range calls {
				reports = append(reports, call())
			}

			return func() {
				if len(old) != sent {
					w.failf("S-SUB-2", "resolution after "+
						"unsubscribe")
				}
				for _, report := range reports {
					report()
				}
			}
		}

	case opNodeRestart:
		return func() func() {
			return func() {
				w.logf("node stops")
				_ = reg.Stop()
				w.stopped = true
			}
		}

	case opSubAll, opSubOne:
		return w.prepareClient(op)

	case opUnsub:
		live := slices.DeleteFunc(
			slices.Clone(w.clients), func(c *worldClient) bool {
				return !c.live
			},
		)
		if len(live) == 0 {
			break
		}
		client := live[int(op.a)%len(live)]
		client.live = false

		return func() func() {
			client.stop()
			return nothing
		}
	}

	return func() func() { return nothing }
}

// describeError returns the kind of an error. The text of a store error is not
// the same for each store.
func describeError(err error) string {
	if err == nil {
		return "ok"
	}
	for _, known := range knownErrors {
		if errors.Is(err, known) {
			return known.Error()
		}
	}

	return "error"
}

// knownErrors are the errors that a caller can tell apart.
var knownErrors = []error{
	invpkg.ErrInvoiceNotFound, invpkg.ErrNoInvoicesCreated,
	invpkg.ErrInvoiceAlreadySettled, invpkg.ErrInvoiceAlreadyCanceled,
	invpkg.ErrInvoiceStillOpen, invpkg.ErrHTLCAlreadySettled,
	invpkg.ErrDuplicateInvoice, invpkg.ErrDuplicatePayAddr,
	invpkg.ErrInvoicePreimageMismatch,
}

// pickHash returns the hash of an invoice that a cancel can name.
func (w *world) pickHash(op worldOp) lntypes.Hash {
	n := int(op.a) % numSlots
	if n == slotAMP || n == slotSpontaneous {
		if op.b%2 == 0 {
			return invpkg.AMPRowKey(w.slots[n].addr)
		}
	}

	return w.slots[n].hash
}

// prepareAdd adds the invoice of a slot. For a BOLT 12 slot, that is a hold
// invoice that someone else adds with the same hash.
func (w *world) prepareAdd(op worldOp) func() func() {
	n := int(op.a) % slotKeysend
	slot := w.slots[n]

	// An invoice without a payment request would count as a keysend one.
	invoice := &invpkg.Invoice{
		CreationDate:   w.clock.Now(),
		PaymentRequest: []byte("lnbc1"),
		Terms: invpkg.ContractTerm{
			Value:          slot.value,
			PaymentAddr:    slot.addr,
			Expiry:         time.Hour,
			FinalCltvDelta: worldFinalDelta,
			Features:       testFeatures.Clone(),
		},
	}
	switch op.b % 8 {
	case 0:
		invoice.Terms.Expiry = 5 * time.Minute

	// The invoice expired before it was added.
	case 1:
		invoice.CreationDate = w.clock.Now().Add(-2 * time.Hour)
	}
	switch slot.kind {
	case "hold":
		invoice.HodlInvoice = true

	case "amp":
		invoice.Terms.Features = ampFeatures.Clone()

	case "bolt12":
		invoice.HodlInvoice = true
		invoice.Terms.PaymentAddr = slot.foreign

	default:
		invoice.Terms.PaymentPreimage = &slot.preimage
	}
	hash := slot.hash
	if slot.kind == "amp" {
		hash = invpkg.AMPRowKey(slot.addr)
	}

	reg := w.registry

	return func() func() {
		index, err := reg.AddInvoice(
			context.Background(), invoice, hash,
		)

		return func() {
			w.logf("add(%d) %s index=%d", n, describeError(err),
				index)
			w.oracle.callDone(opAdd, err)
			w.oracle.added(index, err)
		}
	}
}

// outcome is the final outcome of an HTLC.
type outcome struct {
	settled bool

	// inferred is true if there is no record of it.
	inferred bool
}

// worldFinals is the source of final outcomes.
type worldFinals struct {
	live chan invpkg.FinalHtlcOutcome

	mu       sync.Mutex
	recorded map[invpkg.CircuitKey]outcome
}

// SubscribeFinalHtlcs returns the live outcomes.
func (f *worldFinals) SubscribeFinalHtlcs() (<-chan invpkg.FinalHtlcOutcome,
	func(), error) {

	return f.live, func() {}, nil
}

// find returns the outcomes of the given HTLCs.
func (f *worldFinals) find(keys []invpkg.CircuitKey,
	inferred bool) map[invpkg.CircuitKey]invpkg.FinalHtlcOutcome {

	f.mu.Lock()
	defer f.mu.Unlock()

	found := make(map[invpkg.CircuitKey]invpkg.FinalHtlcOutcome)
	for _, key := range keys {
		out, ok := f.recorded[key]
		if ok && out.inferred == inferred {
			found[key] = invpkg.FinalHtlcOutcome{
				Key: key, Settled: out.settled,
			}
		}
	}

	return found
}

// LookupFinalHtlcs returns the recorded outcomes.
func (f *worldFinals) LookupFinalHtlcs(keys []invpkg.CircuitKey) (
	map[invpkg.CircuitKey]invpkg.FinalHtlcOutcome, error) {

	return f.find(keys, false), nil
}

// InferFinalHtlcs returns the outcomes that have no record.
func (f *worldFinals) InferFinalHtlcs(keys []invpkg.CircuitKey) (
	map[invpkg.CircuitKey]invpkg.FinalHtlcOutcome, error) {

	return f.find(keys, true), nil
}

// prepareFinal decides the outcome of a settled HTLC.
func (w *world) prepareFinal(op worldOp) func() func() {
	var open []*worldHtlc
	for _, htlc := range w.order {
		if _, ok := w.finals.recorded[htlc.key]; ok {
			continue
		}
		if htlc.everSettled {
			open = append(open, htlc)
		}
	}
	if len(open) == 0 {
		return func() func() { return func() {} }
	}
	htlc := open[int(op.a)%len(open)]
	out := outcome{settled: op.b%4 != 0, inferred: op.c%4 == 1}
	live := w.finals.live

	return func() func() {
		w.finals.mu.Lock()
		w.finals.recorded[htlc.key] = out
		w.finals.mu.Unlock()

		// The live event can get lost.
		if op.c%4 >= 2 {
			live <- invpkg.FinalHtlcOutcome{
				Key: htlc.key, Settled: out.settled,
			}
		}

		return func() {
			htlc.done = true
			w.logf("final %v settled=%v", htlc.key, out.settled)
		}
	}
}

// prepareClient adds an invoice client.
func (w *world) prepareClient(op worldOp) func() func() {
	client := &worldClient{
		id: len(w.clients), slot: -1, live: true,
		quit:  make(chan struct{}),
		stuck: op.kind == opSubAll && op.a%16 == 15,
	}
	reg := w.registry
	ctx := context.Background()

	if op.kind == opSubOne {
		client.slot = int(op.a) % numSlots
		hash := w.pickHash(worldOp{a: op.a})

		return func() func() {
			sub, err := reg.SubscribeSingleInvoice(ctx, hash)
			if err == nil {
				client.cancel = sub.Cancel
				go client.readOne(sub)
			}

			return func() { w.clientReady(client, err) }
		}
	}

	// The client knows nothing, everything, or something in between.
	known := w.oracle.indexes()
	switch op.a % 3 {
	case 1:
		client.adds, client.settles = known[0], known[1]

	case 2:
		client.adds = uint64(op.b) % (known[0] + 1)
		client.settles = uint64(op.c) % (known[1] + 1)
	}

	return func() func() {
		sub, err := reg.SubscribeNotifications(
			ctx, client.adds, client.settles,
		)
		if err == nil {
			client.cancel = sub.Cancel
			if !client.stuck {
				go client.readAll(sub)
			}
		}

		return func() { w.clientReady(client, err) }
	}
}

// clientReady records that a client came.
func (w *world) clientReady(client *worldClient, err error) {
	w.logf("client %d slot=%d since=%d/%d %s", client.id, client.slot,
		client.adds, client.settles, describeError(err))
	w.oracle.callDone(opSubAll, err)
	if err != nil {
		return
	}
	if w.cuts != nil {
		client.deaf.Store(true)
		client.take()
	}
	w.clients = append(w.clients, client)
	w.oracle.clientCame(client)
}

// readAll reads the events of a client of all invoices.
func (c *worldClient) readAll(sub *invpkg.InvoiceSubscription) {
	for {
		select {
		case inv := <-sub.NewInvoices:
			c.put(worldEvent{invoice: inv})

		case inv := <-sub.SettledInvoices:
			c.put(worldEvent{settled: true, invoice: inv})

		case <-c.quit:
			return
		}
	}
}

// readOne reads the events of a client of one invoice.
func (c *worldClient) readOne(sub *invpkg.SingleInvoiceSubscription) {
	for {
		select {
		case inv := <-sub.Updates:
			c.put(worldEvent{invoice: inv})

		case <-c.quit:
			return
		}
	}
}

// newHtlc makes a new HTLC. The arguments pick the invoice, the shape of the
// payment, and the link with the plan of the interceptor.
func (w *world) newHtlc(op worldOp) *worldHtlc {
	n := int(op.a) % numSlots
	if !w.cfg.bolt12 && (n == slotBolt12 || n == slotBolt12+1) {
		n -= slotBolt12
	}
	slot := w.slots[n]

	link := int(op.c) % worldLinks
	key := invpkg.CircuitKey{
		ChanID: lnwire.NewShortChanIDFromInt(uint64(link + 1)),
		HtlcID: w.links[link].nextID,
	}
	w.links[link].nextID++

	htlc := &worldHtlc{
		key: key, link: link, slot: n, hash: slot.hash,
		amt:     worldValue / 2,
		expiry:  w.height + 200,
		payload: &mockPayload{},
		byLink: &worldWaiter{
			name: fmt.Sprintf("link%d", link),
			hodl: w.links[link].hodl,
		},
	}

	// Most HTLCs leave enough time.
	switch op.c / 2 % 16 {
	case 0:
		htlc.expiry = w.height + worldRejectDelta - 1

	case 1:
		htlc.expiry = w.height + worldFinalDelta - 1

	case 2:
		htlc.expiry = w.height + 30
	}

	// Most of them meet an interceptor that changes nothing.
	if plan := op.c / 32; plan >= 5 {
		htlc.plan = plan - 4
	}

	shape := op.b % 16
	total, addr := worldValue, slot.addr
	switch shape {
	case 0, 1:
		htlc.amt = worldValue

	case 2:
		htlc.amt = worldValue / 4

	case 3:
		htlc.amt = worldValue * 3 / 2

	case 4:
		total = worldValue * 2

	case 5:
		addr = w.slots[(n+1)%numSlots].addr
	}

	switch slot.kind {
	case "amp", "spontaneous":
		// Each set has two parts, and the sender can start over with
		// another set.
		id := [32]byte(swarmPreimage("set", n*4+int(op.b/32%3)))
		root := amp.Share(swarmPreimage("root", n*4+int(op.b/32%3)))
		left := amp.Share(swarmPreimage("left", n*4+int(op.b/32%3)))
		var right amp.Share
		right.Xor(&root, &left)

		desc := amp.ChildDesc{Share: left}
		if op.b/16%2 == 1 {
			desc = amp.ChildDesc{Share: right, Index: 1}
		}
		switch shape {
		case 0:
			desc = amp.ChildDesc{Share: root}

		// The shares don't add up.
		case 6:
			desc.Share[0] ^= 1
		}
		child := amp.DeriveChild(root, desc)
		htlc.hash = child.Hash
		htlc.setID = &id
		htlc.payload.mpp = record.NewMPP(total, addr)
		htlc.payload.amp = record.NewAMP(
			desc.Share, id, desc.Index,
		)

	case "keysend":
		// The sender can use the hash of another invoice too.
		preimage := slot.preimage
		if shape >= 12 {
			preimage = w.slots[op.b/16%5].preimage
			htlc.hash = preimage.Hash()
		}
		if shape == 6 {
			preimage[0] ^= 1
		}
		htlc.amt = worldValue
		htlc.payload.customRecords = record.CustomSet{
			record.KeySendType: preimage[:],
		}

	case "bolt12":
		if _, ok := w.recon.invoices[slot.addr]; !ok {
			w.issue(slot)
		}
		pathID := chainhash.Hash(addr)
		htlc.payload.mpp = record.NewMPP(total, addr)
		htlc.payload.pathID = &pathID
		htlc.payload.envelope = []byte{0x01}
		htlc.payload.totalAmtMsat = total

	default:
		if shape != 7 {
			htlc.payload.mpp = record.NewMPP(total, addr)
		}
	}

	w.htlcs[key] = htlc
	w.order = append(w.order, htlc)

	return htlc
}

// replayable returns the HTLCs that a link would hand in again, for one link or
// for all of them.
func (w *world) replayable(link int) []*worldHtlc {
	var open []*worldHtlc
	for _, htlc := range w.order {
		if !htlc.done && (link < 0 || htlc.link == link) {
			open = append(open, htlc)
		}
	}

	return open
}

// handIn hands an HTLC to the registry for a waiter.
func (w *world) handIn(htlc *worldHtlc, waiter *worldWaiter) func() func() {
	reg := w.registry
	height := int32(w.height)

	// Some HTLCs come with records of the peer.
	var wire lnwire.CustomRecords
	if htlc.key.HtlcID%2 == 1 {
		wire = lnwire.CustomRecords{
			lnwire.MinCustomRecordsTlvType: {byte(htlc.link)},
		}
	}

	return func() func() {
		seen := w.gate.count(htlc.key)
		before := w.oracle.record(htlc)
		res, err := reg.NotifyExitHopHtlc(
			htlc.hash, htlc.amt, htlc.expiry, height, htlc.key,
			waiter.hodl, wire, htlc.payload,
		)
		asked := w.gate.count(htlc.key) - seen

		return func() {
			w.oracle.handedIn(htlc, before, asked, res, err)
			w.oracle.callDone(opPay, err)
			waiter.errored = err != nil
			if err == nil {
				htlc.unread = false
			}

			switch {
			case err != nil:
				w.logf("%v slot=%d of %s %s", htlc.key,
					htlc.slot, waiter.name,
					describeError(err))

			case res == nil:
				w.logf("%v slot=%d of %s held", htlc.key,
					htlc.slot, waiter.name)
				waiter.budget++
				waiter.held = true
				waiter.heldAt = w.clock.Now()
				waiter.res = nil

			default:
				w.resolved(htlc, waiter, res, false)
			}
		}
	}
}

// commit lets everyone forget the HTLCs that failed before a step. A settled
// one stays until its final outcome.
func (w *world) commit(step int) {
	for _, htlc := range w.order {
		waiter := htlc.failed()
		if waiter != nil && waiter.resStep < step {
			htlc.done = true
		}
	}
}

// restart brings the node back up. The links hand in all HTLCs that they don't
// know to be resolved.
func (w *world) restart(saved bool) {
	if !w.stopped {
		w.store.kill()
		_ = w.registry.Stop()
		w.stopped = true
	}
	synctest.Wait()
	w.settle()

	// The links wrote down the resolutions that they got, or not.
	if saved {
		w.commit(w.step + 1)
	}
	for _, client := range w.clients {
		if client.live {
			client.live = false
			client.stop()
		}
	}
	for _, link := range w.links {
		link.hodl = make(chan interface{}, 1024)
	}

	// What is due already comes before the links are up. Otherwise the
	// scheduler would pick the order.
	w.cuts = nil
	w.start()
	synctest.Wait()
	w.oracle.restarted()
	for _, htlc := range w.order {
		htlc.byResolver = nil
		htlc.byLink = &worldWaiter{
			name: htlc.byLink.name, hodl: w.links[htlc.link].hodl,
		}
	}
	for _, htlc := range w.replayable(-1) {
		w.handIn(htlc, htlc.byLink)()()
		w.settle()
	}
}

// worldInterceptor is the client of the HTLC interceptor.
type worldInterceptor struct {
	w *world

	mu   sync.Mutex
	seen map[invpkg.CircuitKey]int
}

// count returns how often the interceptor saw an HTLC.
func (i *worldInterceptor) count(key invpkg.CircuitKey) int {
	i.mu.Lock()
	defer i.mu.Unlock()

	return i.seen[key]
}

// errIntercept is the failure of the interceptor.
var errIntercept = errors.New("no answer from the interceptor")

// Intercept answers with the plan of the HTLC.
func (i *worldInterceptor) Intercept(req invpkg.HtlcModifyRequest,
	answer func(invpkg.HtlcModifyResponse)) error {

	key := req.ExitHtlcCircuitKey
	i.mu.Lock()
	i.seen[key]++
	i.mu.Unlock()

	if i.w.now.chaos == chaosIntercept {
		i.w.overlap()
	}

	switch i.w.htlcs[key].plan {
	case 1:
		answer(invpkg.HtlcModifyResponse{AmountPaid: worldValue})

	case 2:
		answer(invpkg.HtlcModifyResponse{CancelSet: true})

	case 3:
		return errIntercept
	}

	return nil
}

// errStore is an injected fault.
var errStore = errors.New("injected store fault")

// worldStore is the store as the registry sees it.
type worldStore struct {
	w     *world
	inner invpkg.InvoiceDB

	mu     sync.Mutex
	plan   worldStep
	armed  bool
	calls  int
	dead   bool
	outage int
}

var _ invpkg.InvoiceDB = (*worldStore)(nil)

// arm sets the fault of the step.
func (s *worldStore) arm(step worldStep) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.plan, s.armed, s.calls = step, step.chaos != chaosNone, 0
	if s.outage > 0 {
		s.outage--
	}
}

// disarm removes the fault of the step.
func (s *worldStore) disarm() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.armed = false
}

// kill makes sure that a node that is gone changes nothing anymore.
func (s *worldStore) kill() {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.dead = true
}

// isDead returns true if the node of the store is gone.
func (s *worldStore) isDead() bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	return s.dead
}

// next returns what goes wrong with the next call.
func (s *worldStore) next() chaosKind {
	s.mu.Lock()
	defer s.mu.Unlock()

	switch {
	case s.dead:
		return chaosCrash

	case s.outage > 0:
		s.w.oracle.trouble()
		return chaosFail

	case !s.armed || s.plan.chaos == chaosIntercept:
		return chaosNone
	}

	s.calls++
	if s.calls-1 != int(s.plan.nth)%4 {
		return chaosNone
	}
	s.armed = false

	kind := s.plan.chaos
	if kind == chaosOutage {
		s.outage = 1 + int(s.plan.nth)/4%4
		kind = chaosFail
	}
	if !kind.isOverlap() {
		s.w.oracle.trouble()
	}
	countStat("chaos." + kind.String())

	return kind
}

// storeCall runs a call to the store with its fault.
func storeCall[T any](s *worldStore, call func() (T, error)) (T, error) {
	var none T

	kind := s.next()
	switch kind {
	case chaosFail:
		return none, errStore

	case chaosCrash:
		s.kill()
		return none, errStore

	case chaosOverlap:
		s.w.overlap()
	}

	res, err := call()

	switch kind {
	case chaosLostAck:
		if err != nil {
			return res, err
		}

		return none, errStore

	case chaosCrashAfter:
		s.kill()
		return none, errStore

	case chaosOverlapAfter:
		s.w.overlap()
	}

	return res, err
}

// void turns a call without a result into one with a result.
func void(err error) (struct{}, error) {
	return struct{}{}, err
}

// AddInvoice adds an invoice.
func (s *worldStore) AddInvoice(ctx context.Context, invoice *invpkg.Invoice,
	hash lntypes.Hash) (uint64, error) {

	return storeCall(s, func() (uint64, error) {
		return s.inner.AddInvoice(ctx, invoice, hash)
	})
}

// InvoicesAddedSince returns the invoices after an add index.
func (s *worldStore) InvoicesAddedSince(ctx context.Context,
	since uint64) ([]invpkg.Invoice, error) {

	return storeCall(s, func() ([]invpkg.Invoice, error) {
		return s.inner.InvoicesAddedSince(ctx, since)
	})
}

// LookupInvoice returns an invoice.
func (s *worldStore) LookupInvoice(ctx context.Context,
	ref invpkg.InvoiceRef) (invpkg.Invoice, error) {

	return storeCall(s, func() (invpkg.Invoice, error) {
		return s.inner.LookupInvoice(ctx, ref)
	})
}

// FetchPendingInvoices returns the open and accepted invoices.
func (s *worldStore) FetchPendingInvoices(ctx context.Context) (
	map[lntypes.Hash]invpkg.Invoice, error) {

	return storeCall(s, func() (map[lntypes.Hash]invpkg.Invoice, error) {
		return s.inner.FetchPendingInvoices(ctx)
	})
}

// FetchPendingSettleInvoices returns the invoices that wait for an outcome.
func (s *worldStore) FetchPendingSettleInvoices(ctx context.Context) (
	map[lntypes.Hash]invpkg.Invoice, error) {

	return storeCall(s, func() (map[lntypes.Hash]invpkg.Invoice, error) {
		return s.inner.FetchPendingSettleInvoices(ctx)
	})
}

// QueryInvoices returns a page of invoices.
func (s *worldStore) QueryInvoices(ctx context.Context,
	q invpkg.InvoiceQuery) (invpkg.InvoiceSlice, error) {

	return storeCall(s, func() (invpkg.InvoiceSlice, error) {
		return s.inner.QueryInvoices(ctx, q)
	})
}

// UpdateInvoice updates an invoice.
func (s *worldStore) UpdateInvoice(ctx context.Context, ref invpkg.InvoiceRef,
	setID *invpkg.SetID, callback invpkg.InvoiceUpdateCallback) (
	*invpkg.Invoice, error) {

	return storeCall(s, func() (*invpkg.Invoice, error) {
		return s.inner.UpdateInvoice(ctx, ref, setID, callback)
	})
}

// InvoicesSettledSince returns the invoices after a settle index.
func (s *worldStore) InvoicesSettledSince(ctx context.Context,
	since uint64) ([]invpkg.Invoice, error) {

	return storeCall(s, func() ([]invpkg.Invoice, error) {
		return s.inner.InvoicesSettledSince(ctx, since)
	})
}

// DeleteInvoice deletes invoices.
func (s *worldStore) DeleteInvoice(ctx context.Context,
	refs []invpkg.InvoiceDeleteRef) error {

	_, err := storeCall(s, func() (struct{}, error) {
		return void(s.inner.DeleteInvoice(ctx, refs))
	})

	return err
}

// DeleteCanceledInvoices deletes the canceled invoices.
func (s *worldStore) DeleteCanceledInvoices(ctx context.Context) error {
	_, err := storeCall(s, func() (struct{}, error) {
		return void(s.inner.DeleteCanceledInvoices(ctx))
	})

	return err
}
