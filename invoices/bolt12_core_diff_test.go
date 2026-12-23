package invoices_test

import (
	"context"
	"errors"
	"maps"
	"math/rand"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/amp"
	"github.com/lightningnetwork/lnd/clock"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	fsm "github.com/lightningnetwork/lnd/invoices/bolt12fsm"
	"github.com/lightningnetwork/lnd/invoices/bolt12fsm/fsmworld"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
)

// This file runs the same traces through the registry, over a SQLite store
// with the world's faults injected, and through the pure core driven by
// fsmworld, in lockstep, and compares what each link, the store row of the
// hash, the spontaneous AMP invoices under their row keys, the memory set and
// the callers of cancels and timers observe after every action.

var (
	errDiffLookup = errors.New("injected lookup fault")
	errDiffWrite  = errors.New("injected write fault")
	errDiffAck    = errors.New("injected lost write acknowledgement")
)

// forgedEnvelope marks an envelope that the differential reconstructor
// refuses, as a payment path id that does not authenticate it.
var forgedEnvelope = []byte{0xff}

// diffReconstructor rebuilds the invoice of the base reconstructor, unless
// the envelope is forged or the offer is disabled.
type diffReconstructor struct {
	base     *fakeReconstructor
	disabled atomic.Bool
}

// ReconstructInvoice rebuilds the invoice or refuses it.
func (d *diffReconstructor) ReconstructInvoice(ctx context.Context,
	env []byte, pathID chainhash.Hash,
	hash lntypes.Hash) (*invpkg.Invoice, error) {

	if len(env) == 1 && env[0] == forgedEnvelope[0] {
		return nil, errors.New("path id does not match")
	}
	if d.disabled.Load() {
		return nil, errTestOfferDisabled
	}

	return d.base.ReconstructInvoice(ctx, env, pathID, hash)
}

// faultDB injects the world's store faults into a store. Lookup faults hit
// the next LookupInvoice; write faults and races hit the next write of a
// BOLT 12 row, in the world's order: race, fault, then the write and its
// acknowledgement.
type faultDB struct {
	invpkg.InvoiceDB

	mu          sync.Mutex
	lookupFault bool
	writeFault  bool
	lostAck     bool
	writeRace   bool

	// foreign writes a row of another invoice under the hash.
	foreign func() error
}

// take consumes an armed flag.
func (f *faultDB) take(flag *bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	armed := *flag
	*flag = false

	return armed
}

// arm sets a flag.
func (f *faultDB) arm(flag *bool) {
	f.mu.Lock()
	defer f.mu.Unlock()

	*flag = true
}

// LookupInvoice fails once when a lookup fault is armed.
func (f *faultDB) LookupInvoice(ctx context.Context,
	ref invpkg.InvoiceRef) (invpkg.Invoice, error) {

	if f.take(&f.lookupFault) {
		return invpkg.Invoice{}, errDiffLookup
	}

	return f.InvoiceDB.LookupInvoice(ctx, ref)
}

// AddInvoice applies the armed race and faults to the write of a BOLT 12
// row.
func (f *faultDB) AddInvoice(ctx context.Context, inv *invpkg.Invoice,
	hash lntypes.Hash) (uint64, error) {

	if !inv.IsBolt12 {
		return f.InvoiceDB.AddInvoice(ctx, inv, hash)
	}

	if f.take(&f.writeRace) {
		if err := f.foreign(); err != nil {
			return 0, err
		}
	}
	if f.take(&f.writeFault) {
		return 0, errDiffWrite
	}

	idx, err := f.InvoiceDB.AddInvoice(ctx, inv, hash)
	if err != nil {
		return idx, err
	}
	if f.take(&f.lostAck) {
		return 0, errDiffAck
	}

	return idx, nil
}

// regLink is the registry side's view of one HTLC's link.
type regLink struct {
	kind   fsmworld.HtlcKind
	amt    int
	status fsmworld.LinkStatus
	code   string
	timer  bool
	chans  []chan interface{}
}

// regSide drives the registry with world actions.
type regSide struct {
	t        *testing.T
	ctx      *testContext
	db       *faultDB
	recon    *diffReconstructor
	preimage lntypes.Preimage
	pathID   chainhash.Hash

	links      map[fsm.HtlcKey]*regLink
	keys       []fsm.HtlcKey
	cancelErrs int
	timerErrs  int
}

// newRegSide returns a registry over a fresh SQLite store with the fault
// injector and the differential reconstructor.
func newRegSide(t *testing.T) *regSide {
	base, recon, preimage, pathID := newBolt12RegistryContext(t)

	r := &regSide{
		t:        t,
		recon:    &diffReconstructor{base: recon},
		preimage: preimage,
		pathID:   pathID,
		links:    make(map[fsm.HtlcKey]*regLink),
	}
	r.db = &faultDB{InvoiceDB: base.idb, foreign: func() error {
		return r.addForeignRow(base.idb)
	}}
	r.ctx = r.newRegistry(base)

	return r
}

// newRegistry starts a registry on the store of base.
func (r *regSide) newRegistry(base *testContext) *testContext {
	cfg := defaultRegistryConfig()
	cfg.Bolt12Reconstructor = r.recon
	cfg.AcceptAMP = true

	return newTestContext(r.t, &cfg, func(*testing.T) (invpkg.InvoiceDB,
		*clock.TestClock) {

		return r.db, base.clock
	})
}

// addForeignRow writes a hold invoice of another invoice under the hash, as
// an operator would, unless a row already holds the hash.
func (r *regSide) addForeignRow(db invpkg.InvoiceDB) error {
	hash := r.preimage.Hash()
	_, err := db.LookupInvoice(
		context.Background(), invpkg.InvoiceRefByHash(hash),
	)
	if err == nil {
		return nil
	}

	foreign := newInvoice(r.t, true, false)
	foreign.Terms.PaymentPreimage = nil
	foreign.Terms.PaymentAddr = [32]byte{0xdd}
	_, err = db.AddInvoice(context.Background(), foreign, hash)

	return err
}

// addThroughRegistry adds a hold invoice of another payer under the hash
// through the registry. A refusal as a duplicate is an answer, not an error.
func (r *regSide) addThroughRegistry() error {
	foreign := newInvoice(r.t, true, false)
	foreign.Terms.PaymentPreimage = nil
	foreign.Terms.PaymentAddr = [32]byte{0xdd}

	_, err := r.ctx.registry.AddInvoice(
		context.Background(), foreign, r.preimage.Hash(),
	)
	if errors.Is(err, invpkg.ErrDuplicateInvoice) ||
		errors.Is(err, invpkg.ErrDuplicatePayAddr) {

		return nil
	}

	return err
}

// unit is the amount of one world amount unit.
var unit = testInvoiceAmount / fsmworld.InvoiceAmt

// payload returns the payload of an HTLC of the given kind.
func (r *regSide) payload(key fsm.HtlcKey, l *regLink) *mockPayload {
	switch l.kind {
	case fsmworld.KindBolt12:
		return bolt12Payload(r.pathID, testInvoiceAmount)

	case fsmworld.KindForged:
		p := bolt12Payload(r.pathID, testInvoiceAmount)
		p.envelope = forgedEnvelope

		return p

	case fsmworld.KindPlain:
		return &mockPayload{}

	default:
		sharer, err := amp.NewSeedSharer()
		require.NoError(r.t, err)

		return &mockPayload{
			mpp: record.NewMPP(testInvoiceAmount, ampAddr(key)),
			amp: record.NewAMP(
				sharer.Child(0).Share,
				[32]byte{0xf0, byte(key)}, 0,
			),
		}
	}
}

// ampAddr is the payment address of the spontaneous AMP HTLC key.
func ampAddr(key fsm.HtlcKey) [32]byte {
	return [32]byte{0xe0, byte(key)}
}

// ampRows counts the spontaneous AMP invoices of the AMP HTLCs, each looked up
// under AMPRowKey of its payment address.
func (r *regSide) ampRows() int {
	var n int
	for _, key := range r.keys {
		if r.links[key].kind != fsmworld.KindAMP {
			continue
		}

		addr := ampAddr(key)
		inv, err := r.db.InvoiceDB.LookupInvoice(
			context.Background(),
			invpkg.InvoiceRefByHash(invpkg.AMPRowKey(addr)),
		)
		switch {
		case errors.Is(err, invpkg.ErrInvoiceNotFound),
			errors.Is(err, invpkg.ErrNoInvoicesCreated):

			continue

		case err != nil:
			r.t.Fatalf("AMP row lookup: %v", err)
		}

		require.True(r.t, inv.IsAMP())
		require.Equal(r.t, addr, inv.Terms.PaymentAddr)
		n++
	}

	return n
}

// send hands the HTLC to the registry, as an arrival or a replay.
func (r *regSide) send(key fsm.HtlcKey) {
	l := r.links[key]
	hodl := make(chan interface{}, 8)

	// A spontaneous AMP HTLC pays half its set, so its set never
	// completes; the world does not model AMP sets.
	amt := lnwire.MilliSatoshi(l.amt) * unit
	if l.kind == fsmworld.KindAMP {
		amt = unit
	}

	res, err := r.ctx.registry.NotifyExitHopHtlc(
		r.preimage.Hash(), amt,
		testHtlcExpiry, testCurrentHeight, getCircuitKey(uint64(key)),
		hodl, nil, r.payload(key, l),
	)

	switch {
	case err != nil:
		r.unsubscribe(l)
		l.status = fsmworld.LinkErrored

	case res == nil && l.kind == fsmworld.KindAMP:
		l.status = fsmworld.LinkOutside

	case res == nil:
		l.status = fsmworld.LinkHeld
		l.timer = true
		l.chans = append(l.chans, hodl)

	default:
		r.unsubscribe(l)
		r.settle(l, res)
	}
}

// settle records a resolution at the link.
func (r *regSide) settle(l *regLink, res invpkg.HtlcResolution) {
	l.timer = false

	switch res := res.(type) {
	case *invpkg.HtlcSettleResolution:
		l.status = fsmworld.LinkSettled

	case *invpkg.HtlcFailResolution:
		l.status = fsmworld.LinkFailed
		l.code = diffCode(res.Outcome)

	default:
		r.t.Fatalf("unexpected resolution %T", res)
	}
}

// unsubscribe drops the hodl subscriptions of a link that went down or got
// its outcome.
func (r *regSide) unsubscribe(l *regLink) {
	for _, c := range l.chans {
		r.ctx.registry.HodlUnsubscribeAll(c)
	}
	l.chans = nil
}

// diffCode names a fail result as the world does.
func diffCode(res invpkg.FailResolutionResult) string {
	switch res {
	case invpkg.ResultInvoiceNotFound:
		return "NotFound"

	case invpkg.ResultReplayToCanceled:
		return "ReplayToCanceled"

	case invpkg.ResultCanceled:
		return "Canceled"

	case invpkg.ResultMppTimeout:
		return "MppTimeout"

	case invpkg.ResultInvoiceNotOpen:
		return "NotOpen"
	}

	return res.String()
}

// deliver reads the hodl deliveries of every held link.
func (r *regSide) deliver() {
	for _, key := range r.keys {
		l := r.links[key]
		for _, c := range l.chans {
			select {
			case msg := <-c:
				res, ok := msg.(invpkg.HtlcResolution)
				require.True(r.t, ok)
				if l.status == fsmworld.LinkHeld {
					r.settle(l, res)
				}

			default:
			}
		}
		if l.status != fsmworld.LinkHeld {
			r.unsubscribe(l)
		}
	}
}

// apply runs one world action on the registry.
func (r *regSide) apply(a fsmworld.Action) {
	switch a.Kind {
	case fsmworld.ActArrive:
		r.links[a.Key] = &regLink{kind: a.Htlc, amt: a.Amt}
		r.keys = append(r.keys, a.Key)
		r.send(a.Key)

	case fsmworld.ActReplay:
		l := r.links[a.Key]
		if l != nil && (l.status == fsmworld.LinkHeld ||
			l.status == fsmworld.LinkErrored) {

			r.send(a.Key)
		}

	case fsmworld.ActTimer:
		l := r.links[a.Key]
		if l == nil || !l.timer {
			break
		}
		l.timer = false
		r.fireTimer(a.Key)

	// The link restarts and drops its subscriptions, then replays the
	// HTLC. Its MPP timer fires right before the replay subscribes.
	case fsmworld.ActTimerInReplay:
		l := r.links[a.Key]
		if l == nil || l.status != fsmworld.LinkHeld || !l.timer {
			break
		}
		r.unsubscribe(l)

		fired := false
		r.ctx.registry.SetBeforeHodlSubscribe(
			func(key invpkg.CircuitKey) {
				own := getCircuitKey(uint64(a.Key))
				if fired || key != own {
					return
				}
				fired = true
				l.timer = false
				r.fireTimer(a.Key)
			},
		)
		r.send(a.Key)
		r.ctx.registry.SetBeforeHodlSubscribe(nil)

	case fsmworld.ActCancel:
		err := r.ctx.registry.CancelInvoice(
			context.Background(), r.preimage.Hash(),
		)
		if err != nil {
			r.cancelErrs++
		}

	case fsmworld.ActForeignRow:
		require.NoError(r.t, r.addForeignRow(r.db.InvoiceDB))

	case fsmworld.ActAddInvoice:
		require.NoError(r.t, r.addThroughRegistry())

	case fsmworld.ActRestart:
		for _, key := range r.keys {
			l := r.links[key]
			l.timer = false
			l.chans = nil
			if l.status == fsmworld.LinkHeld {
				l.status = fsmworld.LinkErrored
			}
		}
		r.ctx = r.newRegistry(r.ctx)

	case fsmworld.ActFaultLookup:
		r.db.arm(&r.db.lookupFault)

	case fsmworld.ActFaultWrite:
		r.db.arm(&r.db.writeFault)

	case fsmworld.ActLostAck:
		r.db.arm(&r.db.lostAck)

	case fsmworld.ActWriteRace:
		r.db.arm(&r.db.writeRace)

	case fsmworld.ActDisableOffer:
		r.recon.disabled.Store(true)

	case fsmworld.ActDisarm:
		for _, flag := range []*bool{
			&r.db.lookupFault, &r.db.writeFault, &r.db.lostAck,
			&r.db.writeRace,
		} {
			r.db.take(flag)
		}
	}

	r.deliver()
}

// fireTimer runs the MPP timer of the HTLC, as the event loop does. The event
// loop arms a timer that returned an error again.
func (r *regSide) fireTimer(key fsm.HtlcKey) {
	ref := invpkg.InvoiceRefByHashAndAddr(r.preimage.Hash(), r.pathID)
	err := r.ctx.registry.CancelSingleHtlc(
		ref, getCircuitKey(uint64(key)), invpkg.ResultMppTimeout,
	)
	if err != nil {
		r.timerErrs++
		r.links[key].timer = true
	}
}

// observe returns the registry side's observation in the world's terms.
func (r *regSide) observe() fsmworld.Observation {
	obs := fsmworld.Observation{
		Links:      make(map[fsm.HtlcKey]fsmworld.LinkObs),
		SetHeld:    r.ctx.registry.HasBolt12Set(r.preimage.Hash()),
		AMPRows:    r.ampRows(),
		CancelErrs: r.cancelErrs,
		TimerErrs:  r.timerErrs,
	}
	for _, key := range r.keys {
		l := r.links[key]
		obs.Links[key] = fsmworld.LinkObs{
			Status: l.status, Code: l.code,
		}
	}

	row, err := r.db.InvoiceDB.LookupInvoice(
		context.Background(),
		invpkg.InvoiceRefByHash(r.preimage.Hash()),
	)
	switch {
	case errors.Is(err, invpkg.ErrInvoiceNotFound),
		errors.Is(err, invpkg.ErrNoInvoicesCreated):

		obs.Row = fsmworld.RowNone

	case err != nil:
		r.t.Fatalf("row lookup: %v", err)

	case row.IsBolt12 && row.Terms.PaymentAddr == r.pathID:
		obs.Row = fsmworld.RowOwn
		switch {
		case row.State == invpkg.ContractCanceled:
			obs.RowContract = fsm.ContractCanceled

		case row.State.PreimageReleased():
			obs.RowContract = fsm.ContractReleased
		}

	default:
		obs.Row = fsmworld.RowForeign
	}

	return obs
}

// runDiff runs one trace in lockstep and returns the first divergence, or an
// empty string.
func runDiff(t *testing.T, trace []fsmworld.Action) string {
	return runDiffWith(t, trace, nil)
}

// runDiffWith is runDiff with each effect of the world's states rewritten
// before the world executes it, so that the world's core decides differently.
func runDiffWith(t *testing.T, trace []fsmworld.Action,
	rewrite func(fsm.Effect) fsm.Effect) string {

	// The second implementation reads the row at other times than the
	// world, so a fault of the next read would hit another action.
	if testRegistryV2 {
		trace = slices.DeleteFunc(
			slices.Clone(trace), func(a fsmworld.Action) bool {
				return a.Kind == fsmworld.ActFaultLookup
			},
		)
	}

	r := newRegSide(t)
	w := fsmworld.NewWorld()
	w.SetEffectRewriter(rewrite)

	// prev is the observation of the world before the action.
	prev := w.Observe()

	var (
		diverged string
		ahead    bool
	)
	w.OnAction = func(a fsmworld.Action) {
		if diverged != "" || ahead {
			return
		}

		// An HTLC that another invoice holds is the business of the
		// generic invoice logic, which the world does not model. Its
		// replays and timers are not sent to the registry either: a
		// replay there would use a store fault armed for the BOLT 12
		// path. The status before the action decides: a replay can
		// make an HTLC outside.
		outside := prev.Links[a.Key].Status == fsmworld.LinkOutside
		if !(outside && (a.Kind == fsmworld.ActReplay ||
			a.Kind == fsmworld.ActTimer ||
			a.Kind == fsmworld.ActTimerInReplay)) {

			r.apply(a)
		}

		// Another process wrote a row under the hash of an open set.
		// The world ends the set and refuses the call. The second
		// implementation ends the set and serves the call from the
		// row, as it does if there was no set.
		usurped := prev.SetHeld && prev.Row == fsmworld.RowForeign

		want, got := w.Observe(), r.observe()
		prev = want
		if msg := diffObs(want, got, r.kindOf); msg != "" {
			// The rest of the trace has no counterpart once the
			// registry is ahead of the world.
			ahead = testRegistryV2 &&
				(usurped || caughtUp(want, got))
			if !ahead {
				diverged = a.String() + ": " + msg
			}
		}
	}
	w.Run(trace)

	if diverged != "" {
		return diverged + "\n" + w.Report()
	}

	return ""
}

// caughtUp returns true if the registry differs from the world only in that it
// followed the row sooner: the memory set is gone, and the HTLCs that the world
// still holds are resolved as the row says. The second implementation does this
// whenever it reads a row, while the world waits for a replay or a timer of
// each HTLC.
func caughtUp(want, got fsmworld.Observation) bool {
	if got.Row == fsmworld.RowNone || got.SetHeld {
		return false
	}

	code := "Canceled"
	if got.Row == fsmworld.RowForeign {
		code = "NotFound"
	}
	resolved := fsmworld.LinkObs{Status: fsmworld.LinkFailed, Code: code}
	if got.Row == fsmworld.RowOwn &&
		got.RowContract == fsm.ContractReleased {

		resolved = fsmworld.LinkObs{Status: fsmworld.LinkSettled}
	}

	links := maps.Clone(want.Links)
	for key, l := range links {
		if l.Status == fsmworld.LinkHeld && got.Links[key] == resolved {
			links[key] = resolved
		}
	}
	want.Links = links
	want.SetHeld = false

	return diffObs(
		want, got, func(fsm.HtlcKey) string { return "" },
	) == ""
}

// kindOf names the kind of an HTLC.
func (r *regSide) kindOf(key fsm.HtlcKey) string {
	if l := r.links[key]; l != nil {
		return l.kind.String()
	}

	return "?"
}

// diffObs describes the first difference between two observations.
func diffObs(want, got fsmworld.Observation,
	kindOf func(fsm.HtlcKey) string) string {

	for key, wl := range want.Links {
		// The world hands a link to another invoice; the registry's
		// outcome for it is that invoice's business.
		if wl.Status == fsmworld.LinkOutside {
			continue
		}

		gl := got.Links[key]
		if wl != gl {
			return "HTLC " + strconv.Itoa(int(key)) + ": " +
				kindOf(key) + ": core " +
				wl.Status.String() + "/" + wl.Code +
				", registry " + gl.Status.String() + "/" +
				gl.Code
		}
	}

	switch {
	case want.Row != got.Row || want.RowContract != got.RowContract:
		return "row: core " + strconv.Itoa(int(want.Row)) + "/" +
			strconv.Itoa(int(want.RowContract)) + ", registry " +
			strconv.Itoa(int(got.Row)) + "/" +
			strconv.Itoa(int(got.RowContract))

	case want.SetHeld != got.SetHeld:
		return "memory set: core " + strconv.FormatBool(want.SetHeld) +
			", registry " + strconv.FormatBool(got.SetHeld)

	case want.AMPRows != got.AMPRows:
		return "AMP rows: core " + strconv.Itoa(want.AMPRows) +
			", registry " + strconv.Itoa(got.AMPRows)

	case want.CancelErrs != got.CancelErrs:
		return "cancel errors: core " +
			strconv.Itoa(want.CancelErrs) + ", registry " +
			strconv.Itoa(got.CancelErrs)

	case want.TimerErrs != got.TimerErrs:
		return "timer errors: core " + strconv.Itoa(want.TimerErrs) +
			", registry " + strconv.Itoa(got.TimerErrs)
	}

	return ""
}

// diffTracesEnv raises the trace budget of TestBolt12CoreDifferential.
const diffTracesEnv = "BOLT12_DIFF_TRACES"

// TestBolt12CoreDifferential runs seeded random traces through the registry
// and through the pure core and requires the same observation after every
// action, including the fair drain at the end of each trace.
func TestBolt12CoreDifferential(t *testing.T) {
	t.Parallel()

	traces := 60
	if v := os.Getenv(diffTracesEnv); v != "" {
		n, err := strconv.Atoi(v)
		require.NoError(t, err)
		traces = n
	}

	// BOLT12_DIFF_ALL=1 runs every trace and summarizes the divergences
	// by signature, with the first trace of each, instead of stopping at
	// the first.
	all := os.Getenv("BOLT12_DIFF_ALL") != ""
	first := make(map[string]int)
	count := make(map[string]int)

	rng := rand.New(rand.NewSource(7))
	for i := range traces {
		trace := fsmworld.RandomTrace(rng)
		msg := runDiff(t, trace)
		if msg == "" {
			continue
		}
		if !all {
			t.Fatalf("trace %d diverged at %s", i, msg)
		}

		sig := divergenceSignature(msg)
		if _, ok := first[sig]; !ok {
			first[sig] = i
			t.Logf("trace %d: new divergence %q:\n%s", i, sig, msg)
		}
		count[sig]++
	}

	for sig, n := range count {
		t.Logf("divergence %q: %d traces, first at trace %d", sig, n,
			first[sig])
	}
	if len(count) > 0 {
		t.Fatalf("%d divergence signatures", len(count))
	}
}

// divergenceSignature reduces a divergence to the action kind and the
// differing observation, without HTLC keys and amounts.
func divergenceSignature(msg string) string {
	line := msg
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}

	action, rest, _ := strings.Cut(line, ": ")
	if i := strings.IndexByte(action, '('); i >= 0 {
		action = action[:i]
	}
	if strings.HasPrefix(rest, "HTLC ") {
		if _, after, ok := strings.Cut(rest, ": "); ok {
			rest = "HTLC " + after
		}
	}

	return action + ": " + rest
}

// TestBolt12CoreDifferentialCatches shows that the differential fails when the
// core and the registry disagree: each wrong core below changes one decision
// and must diverge on a short trace, while the real core must not.
func TestBolt12CoreDifferentialCatches(t *testing.T) {
	t.Parallel()

	trace := []fsmworld.Action{
		{Kind: fsmworld.ActArrive, Key: 1, Htlc: fsmworld.KindBolt12,
			Amt: 1},
		{Kind: fsmworld.ActTimer, Key: 1},
	}

	wrong := []struct {
		name    string
		rewrite func(fsm.Effect) fsm.Effect
	}{{
		name:    "hold answered with a fail",
		rewrite: holdAsFail,
	}, {
		name:    "timeout failed with another code",
		rewrite: timeoutAsCancel,
	}}

	require.Empty(t, runDiff(t, trace))
	for _, m := range wrong {
		msg := runDiffWith(t, trace, m.rewrite)
		require.NotEmpty(t, msg, m.name)
		t.Logf("%s: %s", m.name, divergenceSignature(msg))
	}
}

// holdAsFail is an effect of a wrong core: it fails each HTLC that the states
// hold.
func holdAsFail(e fsm.Effect) fsm.Effect {
	if hold, ok := e.(fsm.HoldHtlc); ok {
		return fsm.FailHtlc{
			Key: hold.Key, Code: fsm.CodeInvoiceNotFound,
		}
	}

	return e
}

// timeoutAsCancel is an effect of a wrong core: it fails an HTLC whose MPP
// timer ran out as canceled.
func timeoutAsCancel(e fsm.Effect) fsm.Effect {
	if f, ok := e.(fsm.FailHtlc); ok && f.Code == fsm.CodeMppTimeout {
		f.Code = fsm.CodeCanceled

		return f
	}

	return e
}
