package invoices_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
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
	"github.com/lightningnetwork/lnd/sqldb"
	"github.com/lightningnetwork/lnd/sqldb/sqlc"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// The swarm drives the real InvoiceRegistry over a real SQLite invoice store
// inside a synctest bubble. Only the world around the registry is simulated:
// the links that deliver HTLCs and read their hodl channels, the BOLT 12
// reconstructor, the final HTLC outcome source, the chain notifier, the clock
// and faults at the invoice store boundary.
//
// Deviations of the fakes from production (each finding is checked against
// this list):
//
//  1. swarmReconstructor checks the path id, the preimage hash and the
//     expiry like bolt12handler.Reconstructor, but has no offer store, no
//     disabled offers and no price check.
//  2. A link that got a final fail resolution never replays that HTLC: the
//     fail leaves at once, and a replay could only happen for an add whose
//     fail was not committed, which production allows and the swarm does
//     not model. Settled HTLCs are replayed until their final outcome is
//     reported, as a link that crashed before it committed the fulfill.
//  3. A link replay uses the link's current hodl channel. A restart replays
//     every HTLC that is held, settled and not finalized, or whose last
//     notify returned an error, on new hodl channels.
//  4. The final HTLC source reports only settled outcomes, and only when the
//     swarm draws a finalize step.
//  5. Store faults are one-shot per step: AddInvoice fails before commit,
//     AddInvoice commits and returns an error (lost ack), or UpdateInvoice
//     fails before commit. They also hit calls of the registry goroutines
//     (HTLC timer, expiry watcher) in that step.
//  6. Steps are serialized: each step runs to quiescence (synctest.Wait)
//     before the next, so races between the HTLC timer and a notify are not
//     explored.

// Environment knobs for campaigns.
var (
	// swarmTranscriptDir, when set, gets one transcript file per run.
	swarmTranscriptDir = os.Getenv("BOLT12_SWARM_TRANSCRIPTS")

	// swarmNoExcuse turns every excuse off, for blind recall.
	swarmNoExcuse = os.Getenv("BOLT12_SWARM_NOEXCUSE") != ""

	// swarmRace makes a link restart run its replays while the clock
	// moves past the MPP timeout. The interleaving is then up to the Go
	// scheduler, so runs in this mode are not deterministic.
	swarmRace = os.Getenv("BOLT12_SWARM_RACE") != ""

	// swarmRecordAll makes TestBolt12RegistrySwarm record violations in
	// the transcripts instead of failing, so that a campaign can count
	// the runs to the first violation of each kind.
	swarmRecordAll = os.Getenv("BOLT12_SWARM_RECORD") != ""
)

// swarmStats counts, across the runs of a process, where faults landed and
// how often an excuse was used.
var swarmStats struct {
	sync.Mutex
	counts map[string]int
}

// countStat adds one to a counter of swarmStats.
func countStat(name string) {
	swarmStats.Lock()
	defer swarmStats.Unlock()

	if swarmStats.counts == nil {
		swarmStats.counts = make(map[string]int)
	}
	swarmStats.counts[name]++
}

// logStats logs the counters of swarmStats.
func logStats(t *testing.T) {
	swarmStats.Lock()
	defer swarmStats.Unlock()

	names := make([]string, 0, len(swarmStats.counts))
	for name := range swarmStats.counts {
		names = append(names, name)
	}
	sort.Strings(names)

	for _, name := range names {
		t.Logf("stat %s=%d", name, swarmStats.counts[name])
	}
}

const (
	// swarmHoldDuration is the MPP timeout of the registry, the
	// production default.
	swarmHoldDuration = invpkg.DefaultHtlcHoldDuration

	// swarmHtlcExpiry is the CLTV expiry of every HTLC.
	swarmHtlcExpiry = uint32(200)

	// swarmHoldExpiryDelta is the number of blocks before the HTLC expiry
	// at which the expiry watcher cancels an accepted hold invoice.
	swarmHoldExpiryDelta = uint32(12)

	// swarmHealHeight is the height the heal mines to. It is past the
	// hold expiry delta of every HTLC, so accepted hold invoices cancel.
	swarmHealHeight = int32(190)

	// swarmBolt12FinalCltv is the final CLTV delta of a rebuilt BOLT 12
	// invoice.
	swarmBolt12FinalCltv = 18

	// swarmInvoiceExpiry is the relative expiry of a BOLT 12 invoice.
	swarmInvoiceExpiry = 2 * time.Hour

	// swarmLinks is the number of links that deliver HTLCs.
	swarmLinks = 3
)

// errSwarmStoreFault is the error of an injected store fault.
var errSwarmStoreFault = errors.New("injected store fault")

// swarmTemplate holds a migrated SQLite database, copied for each run.
var (
	swarmTemplateOnce  sync.Once
	swarmTemplateBytes []byte
	swarmTemplateErr   error
)

// swarmSqliteTemplate returns the bytes of a migrated SQLite database.
func swarmSqliteTemplate(t *testing.T) []byte {
	t.Helper()

	swarmTemplateOnce.Do(func() {
		dir, err := os.MkdirTemp("", "bolt12-swarm-template-*")
		if err != nil {
			swarmTemplateErr = err
			return
		}
		defer os.RemoveAll(dir)

		file := filepath.Join(dir, "template.db")
		store, err := sqldb.NewSqliteStore(&sqldb.SqliteConfig{
			PragmaOptions: []string{"synchronous=off"},
		}, file)
		if err != nil {
			swarmTemplateErr = err
			return
		}
		err = store.ApplyAllMigrations(
			context.Background(), sqldb.GetMigrations(),
		)
		if err != nil {
			_ = store.DB.Close()
			swarmTemplateErr = err

			return
		}
		if err := store.DB.Close(); err != nil {
			swarmTemplateErr = err
			return
		}

		swarmTemplateBytes, swarmTemplateErr = os.ReadFile(file)
	})
	require.NoError(t, swarmTemplateErr)

	return swarmTemplateBytes
}

// swarmFaultKind is a store fault class.
type swarmFaultKind int

const (
	faultNone swarmFaultKind = iota
	faultAddBeforeCommit
	faultAddLostAck
	faultUpdateBeforeCommit
)

// String returns the name of the fault.
func (f swarmFaultKind) String() string {
	switch f {
	case faultAddBeforeCommit:
		return "add-fail"
	case faultAddLostAck:
		return "add-lost-ack"
	case faultUpdateBeforeCommit:
		return "update-fail"
	default:
		return "none"
	}
}

// faultyInvoiceDB wraps the real invoice store and injects one armed fault.
// Every method of the interface is forwarded explicitly.
type faultyInvoiceDB struct {
	inner invpkg.InvoiceDB

	mu      sync.Mutex
	kind    swarmFaultKind
	nth     int
	adds    int
	updates int
	fired   bool
}

var _ invpkg.InvoiceDB = (*faultyInvoiceDB)(nil)

// arm sets the fault of the next step: the nth call of the faulted method
// fails.
func (f *faultyInvoiceDB) arm(kind swarmFaultKind, nth int) {
	f.mu.Lock()
	defer f.mu.Unlock()

	f.kind = kind
	f.nth = nth
	f.adds = 0
	f.updates = 0
	f.fired = false
}

// disarm turns the fault off and returns whether it fired.
func (f *faultyInvoiceDB) disarm() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	fired := f.fired
	f.kind = faultNone
	f.fired = false

	return fired
}

// firedKind returns the kind of the armed fault.
func (f *faultyInvoiceDB) firedKind() swarmFaultKind {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.kind
}

// hasFired returns whether the armed fault fired.
func (f *faultyInvoiceDB) hasFired() bool {
	f.mu.Lock()
	defer f.mu.Unlock()

	return f.fired
}

// fire returns the fault to inject into a call of the method, if any.
func (f *faultyInvoiceDB) fire(add bool) swarmFaultKind {
	f.mu.Lock()
	defer f.mu.Unlock()

	var n int
	if add {
		n = f.adds
		f.adds++
	} else {
		n = f.updates
		f.updates++
	}

	if f.fired || n != f.nth {
		return faultNone
	}

	switch {
	case add && (f.kind == faultAddBeforeCommit ||
		f.kind == faultAddLostAck):

	case !add && f.kind == faultUpdateBeforeCommit:

	default:
		return faultNone
	}

	f.fired = true
	countStat("fault." + f.kind.String())

	return f.kind
}

// AddInvoice forwards to the store, or injects the armed fault.
func (f *faultyInvoiceDB) AddInvoice(ctx context.Context,
	invoice *invpkg.Invoice, hash lntypes.Hash) (uint64, error) {

	switch f.fire(true) {
	case faultAddBeforeCommit:
		return 0, errSwarmStoreFault

	case faultAddLostAck:
		_, err := f.inner.AddInvoice(ctx, invoice, hash)
		if err != nil {
			return 0, err
		}

		return 0, errSwarmStoreFault
	}

	return f.inner.AddInvoice(ctx, invoice, hash)
}

// InvoicesAddedSince forwards to the store.
func (f *faultyInvoiceDB) InvoicesAddedSince(ctx context.Context,
	idx uint64) ([]invpkg.Invoice, error) {

	return f.inner.InvoicesAddedSince(ctx, idx)
}

// LookupInvoice forwards to the store.
func (f *faultyInvoiceDB) LookupInvoice(ctx context.Context,
	ref invpkg.InvoiceRef) (invpkg.Invoice, error) {

	return f.inner.LookupInvoice(ctx, ref)
}

// FetchPendingInvoices forwards to the store.
func (f *faultyInvoiceDB) FetchPendingInvoices(ctx context.Context) (
	map[lntypes.Hash]invpkg.Invoice, error) {

	return f.inner.FetchPendingInvoices(ctx)
}

// FetchPendingSettleInvoices forwards to the store.
func (f *faultyInvoiceDB) FetchPendingSettleInvoices(ctx context.Context) (
	map[lntypes.Hash]invpkg.Invoice, error) {

	return f.inner.FetchPendingSettleInvoices(ctx)
}

// QueryInvoices forwards to the store.
func (f *faultyInvoiceDB) QueryInvoices(ctx context.Context,
	q invpkg.InvoiceQuery) (invpkg.InvoiceSlice, error) {

	return f.inner.QueryInvoices(ctx, q)
}

// UpdateInvoice forwards to the store, or fails before the commit.
func (f *faultyInvoiceDB) UpdateInvoice(ctx context.Context,
	ref invpkg.InvoiceRef, setID *invpkg.SetID,
	callback invpkg.InvoiceUpdateCallback) (*invpkg.Invoice, error) {

	if f.fire(false) == faultUpdateBeforeCommit {
		return nil, errSwarmStoreFault
	}

	return f.inner.UpdateInvoice(ctx, ref, setID, callback)
}

// InvoicesSettledSince forwards to the store.
func (f *faultyInvoiceDB) InvoicesSettledSince(ctx context.Context,
	idx uint64) ([]invpkg.Invoice, error) {

	return f.inner.InvoicesSettledSince(ctx, idx)
}

// DeleteInvoice forwards to the store.
func (f *faultyInvoiceDB) DeleteInvoice(ctx context.Context,
	refs []invpkg.InvoiceDeleteRef) error {

	return f.inner.DeleteInvoice(ctx, refs)
}

// DeleteCanceledInvoices forwards to the store.
func (f *faultyInvoiceDB) DeleteCanceledInvoices(ctx context.Context) error {
	return f.inner.DeleteCanceledInvoices(ctx)
}

// swarmReconstructor rebuilds the issued BOLT 12 invoices by path id. Like
// the production reconstructor, it refuses a path id it did not issue, a
// payment hash that is not the hash of the preimage of the path id, and an
// expired invoice.
type swarmReconstructor struct {
	invoices map[chainhash.Hash]*invpkg.Invoice
	clock    clock.Clock
}

// ReconstructInvoice returns a copy of the issued invoice of the path id.
func (r *swarmReconstructor) ReconstructInvoice(_ context.Context, _ []byte,
	pathID chainhash.Hash, hash lntypes.Hash) (*invpkg.Invoice, error) {

	issued, ok := r.invoices[pathID]
	if !ok {
		return nil, errors.New("foreign path id")
	}
	if issued.Terms.PaymentPreimage.Hash() != hash {
		return nil, errors.New("preimage hash mismatch")
	}

	expiry := issued.CreationDate.Add(issued.Terms.Expiry)
	if r.clock.Now().Unix() > expiry.Unix() {
		return nil, errors.New("envelope expired")
	}

	invoice := *issued

	return &invoice, nil
}

// swarmFinalSource is the final HTLC outcome source. The swarm sends settled
// outcomes on its channel.
type swarmFinalSource struct {
	outcomes chan invpkg.FinalHtlcOutcome
}

var _ invpkg.FinalHtlcSource = (*swarmFinalSource)(nil)

// SubscribeFinalHtlcs returns the outcome channel.
func (s *swarmFinalSource) SubscribeFinalHtlcs() (
	<-chan invpkg.FinalHtlcOutcome, func(), error) {

	return s.outcomes, func() {}, nil
}

// LookupFinalHtlcs reports no recorded outcome.
func (s *swarmFinalSource) LookupFinalHtlcs([]invpkg.CircuitKey) (
	map[invpkg.CircuitKey]invpkg.FinalHtlcOutcome, error) {

	return nil, nil
}

// InferFinalHtlcs reports no inferred outcome.
func (s *swarmFinalSource) InferFinalHtlcs([]invpkg.CircuitKey) (
	map[invpkg.CircuitKey]invpkg.FinalHtlcOutcome, error) {

	return nil, nil
}

// swarmFinal is the final resolution a link saw for an HTLC.
type swarmFinal int

const (
	finalNone swarmFinal = iota
	finalSettle
	finalFail
)

// swarmHtlc is an HTLC that a link delivered to the registry.
type swarmHtlc struct {
	key      invpkg.CircuitKey
	link     int
	hash     lntypes.Hash
	amt      lnwire.MilliSatoshi
	payload  *mockPayload
	kind     string
	notified int

	// held is true when the last notify held the HTLC and no final
	// resolution arrived since.
	held bool

	// errored is true when the last notify returned an error, so the
	// link failed and replays the HTLC when it comes back.
	errored bool

	final     swarmFinal
	preimage  lntypes.Preimage
	finalized bool

	// timerFaulted is true when a store fault fired in a registry
	// goroutine (HTLC timer, expiry watcher) while the HTLC was held.
	timerFaulted bool

	// cancelAckLost is true when the commit ack of a cancel of the
	// invoice of the HTLC was lost while the HTLC was held.
	cancelAckLost bool
}

// swarmLink is a link with its current hodl channel.
type swarmLink struct {
	hodl   chan interface{}
	nextID uint64
}

// swarmBolt12 is an issued BOLT 12 invoice.
type swarmBolt12 struct {
	preimage lntypes.Preimage
	pathID   chainhash.Hash
	released bool
}

// swarmMode says what the swarm does with a violation.
type swarmMode int

const (
	// swarmFail fails the rapid test on the first violation.
	swarmFail swarmMode = iota

	// swarmRecord records violations in the transcript.
	swarmRecord
)

// swarmWorld is one run of the swarm.
type swarmWorld struct {
	t    *rapid.T
	mode swarmMode

	base     *sqldb.BaseDB
	raw      invpkg.InvoiceDB
	store    *faultyInvoiceDB
	clock    *clock.TestClock
	blocks   chan *chainntnfs.BlockEpoch
	finals   *swarmFinalSource
	recon    *swarmReconstructor
	registry *invpkg.InvoiceRegistry
	height   int32

	bolt12 []*swarmBolt12
	links  [swarmLinks]*swarmLink
	htlcs  map[invpkg.CircuitKey]*swarmHtlc
	order  []invpkg.CircuitKey

	// hashes is every payment hash the swarm used, in order of first
	// use. holdPreimages maps hold invoice hashes to their preimages.
	hashes        []lntypes.Hash
	seenHash      map[lntypes.Hash]bool
	holdPreimages map[lntypes.Hash]lntypes.Preimage

	fresh int
	step  int

	transcript []string
	violations []string
}

// swarmPreimage derives a preimage from a label and an ordinal, so that
// fresh values are keyed by identity, not by draw order.
func swarmPreimage(label string, n int) lntypes.Preimage {
	var buf [8]byte
	binary.BigEndian.PutUint64(buf[:], uint64(n))

	return lntypes.Preimage(sha256.Sum256(append([]byte(label), buf[:]...)))
}

// newSwarmWorld creates the store, the issued BOLT 12 invoices and a started
// registry.
func newSwarmWorld(rt *rapid.T, template []byte, mode swarmMode) *swarmWorld {
	dir, err := os.MkdirTemp("", "bolt12-swarm-*")
	if err != nil {
		rt.Fatalf("temp dir: %v", err)
	}
	rt.Cleanup(func() { _ = os.RemoveAll(dir) })

	file := filepath.Join(dir, "swarm.db")
	if err := os.WriteFile(file, template, 0600); err != nil {
		rt.Fatalf("write db: %v", err)
	}
	store, err := sqldb.NewSqliteStore(&sqldb.SqliteConfig{
		SkipMigrations: true,
		PragmaOptions:  []string{"synchronous=off"},
	}, file)
	if err != nil {
		rt.Fatalf("open db: %v", err)
	}
	rt.Cleanup(func() { _ = store.DB.Close() })

	w := &swarmWorld{
		t:             rt,
		mode:          mode,
		base:          store.BaseDB,
		clock:         clock.NewTestClock(testTime),
		blocks:        make(chan *chainntnfs.BlockEpoch),
		height:        testCurrentHeight,
		htlcs:         make(map[invpkg.CircuitKey]*swarmHtlc),
		seenHash:      make(map[lntypes.Hash]bool),
		holdPreimages: make(map[lntypes.Hash]lntypes.Preimage),
		finals: &swarmFinalSource{
			outcomes: make(chan invpkg.FinalHtlcOutcome),
		},
	}
	w.raw = w.newSQLStore()
	w.store = &faultyInvoiceDB{inner: w.raw}

	offerHash := [32]byte{0xaa}
	offerID, err := w.base.Queries.InsertOffer(
		context.Background(), sqlc.InsertOfferParams{
			Hash:      offerHash[:],
			Encoded:   "lno1test",
			CreatedAt: testTime,
		},
	)
	if err != nil {
		rt.Fatalf("insert offer: %v", err)
	}

	w.recon = &swarmReconstructor{
		invoices: make(map[chainhash.Hash]*invpkg.Invoice),
		clock:    w.clock,
	}
	numInvoices := rapid.IntRange(1, 3).Draw(rt, "invoices")
	for n := range numInvoices {
		preimage := swarmPreimage("bolt12", n)
		pathID := chainhash.Hash(swarmPreimage("path", n))

		payerID := make([]byte, 33)
		payerID[0] = 0x02
		payerID[1] = byte(n)
		data := testRegistryEnvelope(payerID)
		data.OfferHash = fn.Some(offerHash)
		encoded, err := envelope.Encode(data)
		if err != nil {
			rt.Fatalf("envelope: %v", err)
		}

		w.recon.invoices[pathID] = &invpkg.Invoice{
			CreationDate: testTime,
			Terms: invpkg.ContractTerm{
				Expiry:          swarmInvoiceExpiry,
				FinalCltvDelta:  swarmBolt12FinalCltv,
				PaymentPreimage: &preimage,
				PaymentAddr:     pathID,
				Value:           testInvoiceAmount,
				Features:        bolt12Features,
			},
			IsBolt12:       true,
			Bolt12Envelope: encoded,
			OfferID:        fn.Some(offerID),
			OfferHash:      offerHash[:],
			InvreqPayerID:  payerID,
		}
		w.bolt12 = append(w.bolt12, &swarmBolt12{
			preimage: preimage,
			pathID:   pathID,
		})
		w.useHash(preimage.Hash())
	}

	for l := range w.links {
		w.links[l] = &swarmLink{hodl: make(chan interface{}, 4096)}
	}

	w.startRegistry()
	rt.Cleanup(func() {
		if w.registry != nil {
			_ = w.registry.Stop()
		}
	})

	w.logf("init invoices=%d", numInvoices)

	return w
}

// newSQLStore returns a SQL invoice store over the database of the run.
func (w *swarmWorld) newSQLStore() invpkg.InvoiceDB {
	db := w.base
	executor := sqldb.NewTransactionExecutor(
		db, func(tx *sql.Tx) invpkg.SQLInvoiceQueries {
			return db.WithTx(tx)
		},
	)

	return invpkg.NewSQLStore(executor, w.clock)
}

// startRegistry starts a registry over the faulty store.
func (w *swarmWorld) startRegistry() {
	notifier := &mockChainNotifier{blockChan: w.blocks}
	watcher := invpkg.NewInvoiceExpiryWatcher(
		w.clock, swarmHoldExpiryDelta, uint32(w.height), nil, notifier,
	)

	cfg := invpkg.RegistryConfig{
		FinalCltvRejectDelta: testFinalCltvRejectDelta,
		HtlcHoldDuration:     swarmHoldDuration,
		HtlcInterceptor:      &invpkg.MockHtlcModifier{},
		AcceptAMP:            true,
		AcceptKeySend:        true,
		Clock:                w.clock,
		FinalHtlcSource:      w.finals,
		Bolt12Reconstructor:  w.recon,
	}

	w.registry = invpkg.NewRegistry(w.store, watcher, &cfg)
	if err := w.registry.Start(); err != nil {
		w.t.Fatalf("start registry: %v", err)
	}
}

// useHash records a payment hash in the order of first use.
func (w *swarmWorld) useHash(hash lntypes.Hash) {
	if w.seenHash[hash] {
		return
	}
	w.seenHash[hash] = true
	w.hashes = append(w.hashes, hash)
}

// nextFresh returns a fresh ordinal.
func (w *swarmWorld) nextFresh() int {
	w.fresh++
	return w.fresh
}

// logf appends a line to the transcript.
func (w *swarmWorld) logf(format string, args ...any) {
	line := fmt.Sprintf("s%03d ", w.step) + fmt.Sprintf(format, args...)
	w.transcript = append(w.transcript, line)
}

// violate records a violated invariant.
func (w *swarmWorld) violate(format string, args ...any) {
	msg := fmt.Sprintf("s%03d ", w.step) + fmt.Sprintf(format, args...)
	w.violations = append(w.violations, msg)
	w.transcript = append(w.transcript, "VIOLATION "+msg)
}

// settle waits until every goroutine of the registry is idle, then reads
// the hodl channels of all links. The registry notifies the HTLCs of a set
// in map order, so the resolutions of a link are read in circuit key order.
// Resolutions of one key keep their order.
func (w *swarmWorld) settle() {
	synctest.Wait()

	for l, link := range w.links {
		var drained []invpkg.HtlcResolution
		for len(link.hodl) > 0 {
			item := <-link.hodl
			res, ok := item.(invpkg.HtlcResolution)
			if !ok {
				w.violate("link %d: hodl item %T", l, item)
				continue
			}
			drained = append(drained, res)
		}

		sort.SliceStable(drained, func(a, b int) bool {
			return drained[a].CircuitKey().HtlcID <
				drained[b].CircuitKey().HtlcID
		})
		for _, res := range drained {
			w.observe(res, fmt.Sprintf("hodl%d", l))
		}
	}
}

// observe checks a resolution that a link got and records it.
func (w *swarmWorld) observe(res invpkg.HtlcResolution, via string) {
	if res == nil {
		return
	}

	key := res.CircuitKey()
	htlc, ok := w.htlcs[key]
	if !ok {
		w.violate("resolution for unknown htlc %v via %s", key, via)
		return
	}

	switch r := res.(type) {
	case *invpkg.HtlcSettleResolution:
		w.logf("res %v settle via %s", key, via)
		w.checkSettleBacked(htlc, r.Preimage)

		if htlc.final == finalFail {
			w.violate("I4 htlc %v (%s) settled after fail via %s",
				key, htlc.kind, via)
		}
		if htlc.final == finalSettle && htlc.preimage != r.Preimage {
			w.violate("I4 htlc %v settled with two preimages", key)
		}
		htlc.final = finalSettle
		htlc.preimage = r.Preimage
		htlc.held = false

		for _, inv := range w.bolt12 {
			if inv.preimage == r.Preimage {
				inv.released = true
			}
		}

	case *invpkg.HtlcFailResolution:
		w.logf("res %v fail %v via %s", key, r.Outcome, via)

		if htlc.final == finalSettle {
			w.violate("I4 htlc %v (%s) failed (%v) after settle "+
				"via %s", key, htlc.kind, r.Outcome, via)
		}
		if htlc.final == finalNone {
			htlc.final = finalFail
		}
		htlc.held = false

	default:
		w.violate("htlc %v: resolution %T via %s", key, res, via)
	}
}

// checkSettleBacked checks I3: a settle with preimage P of hash H is only
// given out when the store has the row of the HTLC (by H, or by set id for
// AMP) that holds the HTLC with its preimage released.
func (w *swarmWorld) checkSettleBacked(htlc *swarmHtlc,
	preimage lntypes.Preimage) {

	if preimage.Hash() != htlc.hash {
		w.violate("I3 htlc %v settled with preimage of another hash",
			htlc.key)

		return
	}

	// An AMP HTLC pays the invoice of its set id, whose row can be keyed
	// by the hash of another HTLC of the invoice.
	ref := invpkg.InvoiceRefByHash(htlc.hash)
	if ampRec := htlc.payload.AMPRecord(); ampRec != nil {
		ref = invpkg.InvoiceRefBySetID(ampRec.SetID())
	}

	inv, err := w.raw.LookupInvoice(context.Background(), ref)
	if err != nil {
		w.violate("I3 htlc %v settled without a row: %v", htlc.key,
			err)

		return
	}

	stored, ok := inv.Htlcs[htlc.key]
	if !ok {
		w.violate("I3 htlc %v settled, row %v has no such htlc",
			htlc.key, inv.State)

		return
	}
	if stored.State != invpkg.HtlcStatePendingSettle &&
		stored.State != invpkg.HtlcStateSettled {

		w.violate("I3 htlc %v settled, row htlc state %v", htlc.key,
			stored.State)
	}
}

// notify delivers an HTLC to the registry on its link and checks the
// result. It returns the error of the registry.
func (w *swarmWorld) notify(htlc *swarmHtlc, what string) error {
	htlc.notified++
	hodl := w.links[htlc.link].hodl

	res, err := w.registry.NotifyExitHopHtlc(
		htlc.hash, htlc.amt, swarmHtlcExpiry, w.height, htlc.key,
		hodl, nil, htlc.payload,
	)
	if err != nil {
		w.logf("%s %v (%s) error", what, htlc.key, htlc.kind)
		w.checkError("NotifyExitHopHtlc", err, nil)
		htlc.errored = true

		return err
	}
	htlc.errored = false

	if res == nil {
		w.logf("%s %v (%s) held", what, htlc.key, htlc.kind)

		if htlc.final != finalNone {
			w.violate("I4 htlc %v (%s) held again after a final "+
				"resolution", htlc.key, htlc.kind)
		}
		htlc.held = true

		return nil
	}

	w.observe(res, what)

	return nil
}

// checkError checks I1: the registry returns an error to a link or to the
// cancel caller only when a store fault fired in this step. The allowed
// errors are the refusals of the API.
func (w *swarmWorld) checkError(call string, err error, allowed []error) {
	if w.store.hasFired() {
		return
	}
	for _, a := range allowed {
		if errors.Is(err, a) {
			return
		}
	}

	w.violate("I1 %s returned an error without a store fault: %v",
		call, err)
}

// newHtlc registers a new HTLC on a link.
func (w *swarmWorld) newHtlc(link int, hash lntypes.Hash,
	amt lnwire.MilliSatoshi, payload *mockPayload, kind string) *swarmHtlc {

	l := w.links[link]
	key := invpkg.CircuitKey{
		ChanID: lnwire.NewShortChanIDFromInt(uint64(link + 1)),
		HtlcID: l.nextID,
	}
	l.nextID++

	htlc := &swarmHtlc{
		key:     key,
		link:    link,
		hash:    hash,
		amt:     amt,
		payload: payload,
		kind:    kind,
	}
	w.htlcs[key] = htlc
	w.order = append(w.order, key)
	w.useHash(hash)

	return htlc
}

// swarmActions are the step kinds, repeated by weight. About 80% of the
// steps deliver or replay HTLCs or move time.
var swarmActions = []string{
	"bolt12", "bolt12", "bolt12", "bolt12", "bolt12", "bolt12",
	"bolt12", "bolt12",
	"replay", "replay",
	"amp", "amp",
	"keysend",
	"advance", "advance",
	"hold",
	"cancel",
	"restart",
	"linkrestart",
	"finalize",
}

// run executes the steps and the heal, and checks the invariants.
func (w *swarmWorld) run() {
	steps := rapid.IntRange(1, 60).Draw(w.t, "steps")
	for w.step = 0; w.step < steps; w.step++ {
		w.armFault()
		action := rapid.SampledFrom(swarmActions).Draw(w.t, "action")
		w.act(action)
		w.settle()

		if w.store.disarm() {
			w.logf("fault fired")

			// Only the registry goroutines call the store while
			// time moves.
			if action == "advance" {
				w.markTimerFaulted()
			}
		}
		w.failOnViolations()
	}

	w.heal()
	w.failOnViolations()
}

// failOnViolations fails the rapid test in fail mode.
func (w *swarmWorld) failOnViolations() {
	if w.mode != swarmFail || len(w.violations) == 0 {
		return
	}

	w.t.Fatalf("violations:\n%s\ntranscript:\n%s",
		strings.Join(w.violations, "\n"),
		strings.Join(w.transcript, "\n"))
}

// armFault draws the store fault of the step.
func (w *swarmWorld) armFault() {
	if rapid.IntRange(0, 9).Draw(w.t, "fault") >= 2 {
		return
	}

	kind := swarmFaultKind(rapid.IntRange(
		int(faultAddBeforeCommit), int(faultUpdateBeforeCommit),
	).Draw(w.t, "faultKind"))
	nth := rapid.IntRange(0, 2).Draw(w.t, "faultNth")

	w.store.arm(kind, nth)
	w.logf("arm %v nth=%d", kind, nth)
}

// act runs one step.
func (w *swarmWorld) act(action string) {
	switch action {
	case "bolt12":
		w.actBolt12()

	case "replay":
		w.actReplay()

	case "amp":
		w.actAMP()

	case "keysend":
		w.actKeysend()

	case "advance":
		d := rapid.SampledFrom([]time.Duration{
			10 * time.Second, 60 * time.Second,
			swarmHoldDuration + 5*time.Second,
		}).Draw(w.t, "advance")
		w.logf("advance %v", d)
		w.clock.SetTime(w.clock.Now().Add(d))

	case "hold":
		w.actHold()

	case "cancel":
		w.actCancel()

	case "restart":
		w.restart()

	case "linkrestart":
		w.linkRestart()

	case "finalize":
		w.actFinalize()
	}
}

// actBolt12 delivers a part of an issued BOLT 12 invoice.
func (w *swarmWorld) actBolt12() {
	n := rapid.IntRange(0, len(w.bolt12)-1).Draw(w.t, "invoice")
	link := rapid.IntRange(0, swarmLinks-1).Draw(w.t, "link")
	amt := rapid.SampledFrom([]lnwire.MilliSatoshi{
		testInvoiceAmount / 2, testInvoiceAmount / 2,
		testInvoiceAmount / 4, testInvoiceAmount,
	}).Draw(w.t, "amt")

	inv := w.bolt12[n]
	htlc := w.newHtlc(
		link, inv.preimage.Hash(), amt,
		bolt12Payload(inv.pathID, testInvoiceAmount),
		fmt.Sprintf("bolt12#%d", n),
	)
	_ = w.notify(htlc, "bolt12")
}

// actReplay replays an earlier HTLC on its link, as a link that reconnects
// does for an add that it has not yet resolved.
func (w *swarmWorld) actReplay() {
	if len(w.order) == 0 {
		w.logf("replay none")
		return
	}

	idx := rapid.IntRange(0, len(w.order)-1).Draw(w.t, "replay")
	htlc := w.htlcs[w.order[idx]]

	// See deviation 2.
	if htlc.final == finalFail || htlc.finalized {
		w.logf("replay %v skipped", htlc.key)
		return
	}

	_ = w.notify(htlc, "replay")
}

// pickBolt12OrFresh draws the hash of an issued BOLT 12 invoice and its
// index, or -1 for a fresh hash that the caller picks.
func (w *swarmWorld) pickBolt12OrFresh(label string) (lntypes.Hash, int) {
	choice := rapid.IntRange(-1, len(w.bolt12)-1).Draw(w.t, label)
	if choice < 0 {
		return lntypes.Hash{}, -1
	}

	return w.bolt12[choice].preimage.Hash(), choice
}

// actAMP delivers a spontaneous AMP HTLC. Its hash is the hash of its child
// preimage, or the hash of an issued BOLT 12 invoice.
func (w *swarmWorld) actAMP() {
	hash, target := w.pickBolt12OrFresh("ampHash")
	link := rapid.IntRange(0, swarmLinks-1).Draw(w.t, "link")
	full := rapid.Bool().Draw(w.t, "ampFull")
	group := rapid.IntRange(0, 1).Draw(w.t, "ampGroup")

	root := amp.Share(swarmPreimage("amproot", w.nextFresh()))
	child := amp.SeedSharerFromRoot(&root).Child(0)
	if target < 0 {
		hash = child.Hash
	}

	amt := testInvoiceAmount / 2
	if full {
		amt = testInvoiceAmount
	}
	payAddr := [32]byte(swarmPreimage("amppayaddr", group))
	setID := [32]byte(swarmPreimage("ampsetid", group))

	htlc := w.newHtlc(link, hash, amt, &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, payAddr),
		amp: record.NewAMP(child.Share, setID, child.Index),
	}, fmt.Sprintf("amp->%d", target))
	_ = w.notify(htlc, "amp")
}

// actKeysend delivers a keysend HTLC. Its preimage is fresh, the preimage of
// a hold invoice, or, for the hash of a BOLT 12 invoice, the preimage when a
// settle released it and a wrong one otherwise.
func (w *swarmWorld) actKeysend() {
	hash, target := w.pickBolt12OrFresh("keysendHash")
	link := rapid.IntRange(0, swarmLinks-1).Draw(w.t, "link")

	var preimage lntypes.Preimage
	switch {
	case target >= 0 && w.bolt12[target].released:
		preimage = w.bolt12[target].preimage

	case target >= 0:
		preimage = swarmPreimage("wrong", w.nextFresh())

	default:
		holds := w.holdHashes()
		pick := rapid.IntRange(-1, len(holds)-1).Draw(
			w.t, "keysendHold",
		)
		if pick >= 0 {
			hash = holds[pick]
			preimage = w.holdPreimages[hash]
		} else {
			preimage = swarmPreimage("keysend", w.nextFresh())
			hash = preimage.Hash()
		}
	}

	htlc := w.newHtlc(link, hash, testInvoiceAmount, &mockPayload{
		customRecords: record.CustomSet{
			record.KeySendType: preimage[:],
		},
	}, fmt.Sprintf("keysend->%d", target))
	_ = w.notify(htlc, "keysend")
}

// holdHashes returns the hashes of the hold invoices in order of use.
func (w *swarmWorld) holdHashes() []lntypes.Hash {
	var holds []lntypes.Hash
	for _, hash := range w.hashes {
		if _, ok := w.holdPreimages[hash]; ok {
			holds = append(holds, hash)
		}
	}

	return holds
}

// actHold adds a hold invoice, as an operator or an app does, with the hash
// of an issued BOLT 12 invoice or a fresh hash.
func (w *swarmWorld) actHold() {
	hash, target := w.pickBolt12OrFresh("holdHash")
	if target < 0 {
		preimage := swarmPreimage("hold", w.nextFresh())
		hash = preimage.Hash()
		w.holdPreimages[hash] = preimage
	}
	w.useHash(hash)

	invoice := &invpkg.Invoice{
		CreationDate: w.clock.Now(),
		HodlInvoice:  true,
		Terms: invpkg.ContractTerm{
			Value:          testInvoiceAmount,
			Expiry:         time.Hour,
			FinalCltvDelta: testFinalCltvRejectDelta,
			Features:       testFeatures.Clone(),
		},
	}

	_, err := w.registry.AddInvoice(context.Background(), invoice, hash)
	w.logf("hold %v->%d err=%v", hash, target, err != nil)
}

// actCancel cancels the invoice of a hash the swarm used, or of an unknown
// hash.
func (w *swarmWorld) actCancel() {
	idx := rapid.IntRange(-1, len(w.hashes)-1).Draw(w.t, "cancel")

	hash := lntypes.Hash(swarmPreimage("unknown", 0))
	if idx >= 0 {
		hash = w.hashes[idx]
	}

	// The state before the cancel, for excuse E2.
	hadSet := w.registry.HasBolt12Set(hash)
	row, rowErr := w.raw.LookupInvoice(
		context.Background(), invpkg.InvoiceRefByHash(hash),
	)
	foreignRow := rowErr == nil && !row.IsBolt12

	err := w.registry.CancelInvoice(context.Background(), hash)
	w.logf("cancel %d err=%v", idx, err)

	if err != nil && w.store.hasFired() &&
		w.store.firedKind() == faultAddLostAck {

		for _, key := range w.order {
			htlc := w.htlcs[key]
			if htlc.held && htlc.hash == hash {
				htlc.cancelAckLost = true
			}
		}
	}

	// Excuse E2: a memory set and the row of another invoice
	// share the hash, as when an operator adds a hold invoice with the
	// hash of a BOLT 12 set. The cancel drops the set and refuses with
	// ErrInvRefEquivocation.
	if errors.Is(err, invpkg.ErrInvRefEquivocation) && hadSet &&
		foreignRow && !w.store.hasFired() && !swarmNoExcuse {

		countStat("excuse.E2")
		w.logf("excuse E2 cancel %d", idx)

		return
	}

	if err != nil {
		w.checkError("CancelInvoice", err, []error{
			invpkg.ErrInvoiceNotFound,
			invpkg.ErrNoInvoicesCreated,
			invpkg.ErrInvoiceAlreadySettled,

			// A settled AMP invoice stays open and refuses the
			// cancel of its settled HTLCs.
			invpkg.ErrHTLCAlreadySettled,
		})
	}
}

// actFinalize reports the settled final outcome of a settled HTLC.
func (w *swarmWorld) actFinalize() {
	var pending []*swarmHtlc
	for _, key := range w.order {
		htlc := w.htlcs[key]
		if htlc.final == finalSettle && !htlc.finalized {
			pending = append(pending, htlc)
		}
	}
	if len(pending) == 0 {
		w.logf("finalize none")
		return
	}

	pick := rapid.IntRange(0, len(pending)-1).Draw(w.t, "finalize")
	htlc := pending[pick]
	htlc.finalized = true

	w.logf("finalize %v", htlc.key)
	w.finals.outcomes <- invpkg.FinalHtlcOutcome{
		Key:      htlc.key,
		Settled:  true,
		Offchain: true,
	}
}

// replayable returns the HTLCs a link replays when it comes back.
func (w *swarmWorld) replayable() []*swarmHtlc {
	var out []*swarmHtlc
	for _, key := range w.order {
		htlc := w.htlcs[key]
		switch {
		case htlc.held, htlc.errored:
			out = append(out, htlc)

		case htlc.final == finalSettle && !htlc.finalized:
			out = append(out, htlc)
		}
	}

	return out
}

// linkRestart restarts one link, as a peer reconnect does: the old link
// unsubscribes its hodl channel, and the new link replays its unresolved
// HTLCs on a new one. In race mode the replays run while the clock moves past
// the MPP timeout.
func (w *swarmWorld) linkRestart() {
	l := rapid.IntRange(0, swarmLinks-1).Draw(w.t, "link")
	w.logf("linkrestart %d", l)

	w.registry.HodlUnsubscribeAll(w.links[l].hodl)
	w.settle()
	w.links[l].hodl = make(chan interface{}, 4096)

	var replays []*swarmHtlc
	for _, htlc := range w.replayable() {
		if htlc.link == l {
			replays = append(replays, htlc)
		}
	}

	if !swarmRace {
		for _, htlc := range replays {
			_ = w.notify(htlc, "link-replay")
		}

		return
	}

	// A store fault in this step could hit a timer as well as a replay,
	// and the two cannot be told apart, so the race step has none.
	if w.store.disarm() {
		w.logf("fault fired")
	}

	// The notify results are read after the clock moved, in order.
	type result struct {
		res invpkg.HtlcResolution
		err error
	}
	results := make([]result, len(replays))
	done := make(chan struct{})
	go func() {
		defer close(done)

		for n, htlc := range replays {
			res, err := w.registry.NotifyExitHopHtlc(
				htlc.hash, htlc.amt, swarmHtlcExpiry,
				w.height, htlc.key, w.links[l].hodl, nil,
				htlc.payload,
			)
			results[n] = result{res: res, err: err}
		}
	}()
	w.clock.SetTime(w.clock.Now().Add(swarmHoldDuration + time.Second))
	<-done

	for n, htlc := range replays {
		htlc.notified++
		r := results[n]
		switch {
		case r.err != nil:
			w.checkError("NotifyExitHopHtlc", r.err, nil)
			htlc.errored = true

		case r.res == nil:
			htlc.errored = false
			htlc.held = true

		default:
			htlc.errored = false
			w.observe(r.res, "race-replay")
		}
	}
}

// restart stops the registry, starts a new one over the same store, and
// lets every link replay its unresolved HTLCs on a new hodl channel.
func (w *swarmWorld) restart() {
	w.logf("restart")

	if err := w.registry.Stop(); err != nil {
		w.t.Fatalf("stop registry: %v", err)
	}
	w.settle()

	w.raw = w.newSQLStore()
	w.store.inner = w.raw
	w.startRegistry()

	for l := range w.links {
		w.links[l].hodl = make(chan interface{}, 4096)
	}
	for _, htlc := range w.replayable() {
		_ = w.notify(htlc, "restart-replay")
	}
}

// heal turns the faults off and lets time pass, then checks liveness. Stage
// 1 does only what production does without a link restart: links that got an
// error replay, time passes the MPP timeout and blocks pass the hold expiry.
// Stage 2 restarts every link. The checks are additive.
func (w *swarmWorld) heal() {
	w.step = 1000
	w.store.disarm()

	for _, htlc := range w.replayable() {
		if htlc.errored {
			_ = w.notify(htlc, "heal-replay")
		}
	}
	w.settle()

	w.passTime()
	w.checkLiveness("I2a")
	if n := w.registry.Bolt12SetCount(); n != 0 {
		w.violate("I5a registry holds %d memory sets after heal", n)
	}

	w.step = 2000
	for l := range w.links {
		w.links[l].hodl = make(chan interface{}, 4096)
	}
	for _, htlc := range w.replayable() {
		if htlc.final == finalNone {
			_ = w.notify(htlc, "heal-restart")
		}
	}
	w.settle()

	w.passTime()
	w.checkLiveness("I2b")
	if n := w.registry.Bolt12SetCount(); n != 0 {
		w.violate("I5b registry holds %d memory sets after heal", n)
	}
}

// passTime moves the clock past the MPP timeout and mines past the hold
// expiry delta.
func (w *swarmWorld) passTime() {
	w.clock.SetTime(w.clock.Now().Add(swarmHoldDuration + time.Second))
	w.settle()

	if w.height < swarmHealHeight {
		w.height = swarmHealHeight
		w.blocks <- &chainntnfs.BlockEpoch{Height: w.height}
		w.settle()
	}
}

// markTimerFaulted marks the held HTLCs after a store fault in a registry
// goroutine.
func (w *swarmWorld) markTimerFaulted() {
	for _, key := range w.order {
		htlc := w.htlcs[key]
		if htlc.held {
			htlc.timerFaulted = true
		}
	}
}

// checkLiveness checks I2: every HTLC has a final resolution.
//
// Excuse E1 (stage 1 only): the HTLC was held when a store fault hit a
// registry goroutine. The HTLC timer and the expiry watcher log a failed
// write and do not retry, so such an HTLC waits for a link restart. This is
// known behaviour of all MPP sets, not only of BOLT 12. Stage 2 still judges
// it.
//
// Excuse E3 (stage 1 only): the HTLC was held when the commit ack of a cancel
// of its invoice was lost. The canceled row exists, but the cancel returned
// before it told the links, and a later cancel finds the row canceled and
// tells no one. Stage 2 still judges it.
func (w *swarmWorld) checkLiveness(name string) {
	for _, key := range w.order {
		htlc := w.htlcs[key]
		if htlc.final != finalNone {
			continue
		}

		if name == "I2a" && htlc.timerFaulted && !swarmNoExcuse {
			countStat("excuse.E1")
			w.logf("excuse E1 %v (%s)", key, htlc.kind)

			continue
		}

		if name == "I2a" && htlc.cancelAckLost && !swarmNoExcuse {
			countStat("excuse.E3")
			w.logf("excuse E3 %v (%s)", key, htlc.kind)

			continue
		}

		w.violate("%s htlc %v (%s) has no final resolution "+
			"(held=%v errored=%v notified=%d)", name, key,
			htlc.kind, htlc.held, htlc.errored, htlc.notified)
	}
}

// swarmCheck runs the swarm property.
func swarmCheck(t *testing.T, mode swarmMode,
	onRun func(w *swarmWorld)) {

	template := swarmSqliteTemplate(t)

	var runs atomic.Int64
	rapid.Check(t, func(rt *rapid.T) {
		rapid.SyncTest(rt, func(rt *rapid.T) {
			w := newSwarmWorld(rt, template, mode)
			w.run()
			countStat("runs")

			n := runs.Add(1)
			if swarmTranscriptDir != "" {
				file := filepath.Join(swarmTranscriptDir,
					fmt.Sprintf("run-%06d.txt", n))
				_ = os.WriteFile(file, []byte(
					strings.Join(w.transcript, "\n")), 0600)
			}
			if onRun != nil {
				onRun(w)
			}
		})
	})
}

// TestBolt12RegistrySwarm drives the registry with generic BOLT 12, AMP,
// keysend, hold invoice, cancel, clock, restart and store fault steps, and
// checks the invariants after every step and after the heal.
func TestBolt12RegistrySwarm(t *testing.T) {
	t.Cleanup(func() { logStats(t) })

	mode := swarmFail
	if swarmRecordAll {
		mode = swarmRecord
	}

	swarmCheck(t, mode, func(w *swarmWorld) {
		if len(w.violations) > 0 {
			countStat("runs.violating")
		}
	})
}

// TestBolt12RegistrySwarmDeterminism runs the same seeds twice and compares
// the transcripts, including the decisions of the swarm, the outcomes and
// the violations.
func TestBolt12RegistrySwarmDeterminism(t *testing.T) {
	seedFlag := flag.Lookup("rapid.seed")
	checksFlag := flag.Lookup("rapid.checks")
	require.NotNil(t, seedFlag)
	require.NotNil(t, checksFlag)

	oldSeed := seedFlag.Value.String()
	oldChecks := checksFlag.Value.String()
	t.Cleanup(func() {
		_ = seedFlag.Value.Set(oldSeed)
		_ = checksFlag.Value.Set(oldChecks)
	})
	require.NoError(t, checksFlag.Value.Set("25"))

	collect := func(seed int) []string {
		require.NoError(t, seedFlag.Value.Set(fmt.Sprint(seed)))

		var all []string
		swarmCheck(t, swarmRecord, func(w *swarmWorld) {
			all = append(all, fmt.Sprintf("run lines=%d",
				len(w.transcript)))
			all = append(all, w.transcript...)
		})

		return all
	}

	for _, seed := range []int{1, 2, 3} {
		first := collect(seed)
		second := collect(seed)
		require.NotEmpty(t, first)
		require.Equal(t, first, second, "seed %d diverged", seed)
	}
}
