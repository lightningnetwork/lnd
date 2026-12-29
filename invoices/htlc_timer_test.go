package invoices_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/clock"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
)

// errTimerStore is the store error that timerFaultDB returns.
var errTimerStore = errors.New("store unavailable")

// timerFaultDB wraps an invoice store and fails a set number of its updates
// and lookups. The HTLC timer runs on the event loop of the registry, so the
// counters are atomic. Each failed call is signaled on failed.
type timerFaultDB struct {
	invpkg.InvoiceDB

	failUpdates atomic.Int32
	failLookups atomic.Int32

	failed chan struct{}
}

// newTimerFaultDB wraps db.
func newTimerFaultDB(db invpkg.InvoiceDB) *timerFaultDB {
	return &timerFaultDB{
		InvoiceDB: db,
		failed:    make(chan struct{}, 16),
	}
}

// takeFault returns true and counts down n while n is positive.
func takeFault(n *atomic.Int32) bool {
	for {
		left := n.Load()
		if left <= 0 {
			return false
		}
		if n.CompareAndSwap(left, left-1) {
			return true
		}
	}
}

// UpdateInvoice fails while failUpdates is positive.
func (f *timerFaultDB) UpdateInvoice(ctx context.Context,
	ref invpkg.InvoiceRef, setID *invpkg.SetID,
	callback invpkg.InvoiceUpdateCallback) (*invpkg.Invoice, error) {

	if takeFault(&f.failUpdates) {
		f.failed <- struct{}{}

		return nil, errTimerStore
	}

	return f.InvoiceDB.UpdateInvoice(ctx, ref, setID, callback)
}

// LookupInvoice fails while failLookups is positive.
func (f *timerFaultDB) LookupInvoice(ctx context.Context,
	ref invpkg.InvoiceRef) (invpkg.Invoice, error) {

	if takeFault(&f.failLookups) {
		f.failed <- struct{}{}

		return invpkg.Invoice{}, errTimerStore
	}

	return f.InvoiceDB.LookupInvoice(ctx, ref)
}

// waitStoreFault waits until the store failed a call.
func waitStoreFault(t *testing.T, failed chan struct{}) {
	t.Helper()

	select {
	case <-failed:
	case <-time.After(testTimeout):
		t.Fatal("the HTLC timer did not reach the store")
	}
}

// advanceUntilStoreFault moves the clock on by a minute at a time, the longest
// wait between two runs of an HTLC timer, until the store failed a call. The
// timer can schedule its next run before or after a move of the clock, so a
// single move may not be enough.
func advanceUntilStoreFault(t *testing.T, ctx *testContext,
	failed chan struct{}) {

	t.Helper()

	deadline := time.After(testTimeout)
	for {
		ctx.clock.SetTime(ctx.clock.Now().Add(time.Minute))

		select {
		case <-failed:
			return

		case <-time.After(10 * time.Millisecond):

		case <-deadline:
			t.Fatal("the HTLC timer did not run again")
		}
	}
}

// advanceUntilResolution moves the clock on by a minute at a time until the
// HTLC timer sends a resolution to the link.
func advanceUntilResolution(t *testing.T, ctx *testContext,
	hodlChan chan interface{}) invpkg.HtlcResolution {

	t.Helper()

	deadline := time.After(testTimeout)
	for {
		ctx.clock.SetTime(ctx.clock.Now().Add(time.Minute))

		select {
		case msg := <-hodlChan:
			resolution, ok := msg.(invpkg.HtlcResolution)
			require.True(t, ok)

			return resolution

		case <-time.After(10 * time.Millisecond):

		case <-deadline:
			t.Fatal("the HTLC timer did not fail the HTLC back")
		}
	}
}

// timerFaults is the number of store errors that the timer tests inject in
// a row before the store recovers.
const timerFaults = 3

// runTimerThroughFaults moves the clock to the release time of the held HTLC
// and lets its timer run into timerFaults store errors in a row. The HTLC is
// still held after the first error. Then the store recovers, and the HTLC must
// be failed back with the MPP timeout result and its accept height.
func runTimerThroughFaults(t *testing.T, ctx *testContext,
	db *timerFaultDB, failCalls *atomic.Int32, hodlChan chan interface{},
	key invpkg.CircuitKey) {

	t.Helper()

	failCalls.Store(timerFaults)
	hold := defaultRegistryConfig().HtlcHoldDuration
	ctx.clock.SetTime(testTime.Add(hold))

	// The clock has not moved since the first run failed, so nothing
	// retried yet.
	waitStoreFault(t, db.failed)
	requireHeld(t, hodlChan)

	for range timerFaults - 1 {
		advanceUntilStoreFault(t, ctx, db.failed)
		requireHeld(t, hodlChan)
	}

	// The store recovered, so the next run fails the HTLC back.
	resolution := advanceUntilResolution(t, ctx, hodlChan)
	res := checkFailResolution(t, resolution, invpkg.ResultMppTimeout)
	require.Equal(t, key, res.CircuitKey())
	require.Equal(t, testCurrentHeight, res.AcceptHeight)
}

// testMppTimerRetriesStoreError verifies that the MPP timer of a held HTLC of
// an invoice row fails the HTLC back once the store recovers from errors that
// failed the earlier runs of the timer.
func testMppTimerRetriesStoreError(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	var db *timerFaultDB
	ctx := newTestContext(
		t, nil, func(t *testing.T) (invpkg.InvoiceDB,
			*clock.TestClock) {

			base, testClock := makeDB(t)
			db = newTimerFaultDB(base)

			return db, testClock
		},
	)

	invoice := newInvoice(t, false, false)
	_, err := ctx.registry.AddInvoice(
		t.Context(), invoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	key := getCircuitKey(10)
	hodlChan := make(chan interface{}, 1)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, invoice.Terms.Value/2, testHtlcExpiry,
		testCurrentHeight, key, hodlChan, nil,
		&mockPayload{mpp: record.NewMPP(testInvoiceAmount, [32]byte{})},
	)
	require.NoError(t, err)
	require.Nil(t, resolution)

	runTimerThroughFaults(t, ctx, db, &db.failUpdates, hodlChan, key)

	// The store has the HTLC canceled.
	stored, err := ctx.registry.LookupInvoice(
		t.Context(), testInvoicePaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, invpkg.HtlcStateCanceled, stored.Htlcs[key].State)
}

// TestBolt12MppTimerRetriesStoreError verifies that the MPP timer of an HTLC
// held in a BOLT 12 memory set fails the HTLC back once the store recovers
// from errors that failed the earlier runs of the timer. The timer of a
// memory set looks up the row of its hash, so the lookups fail here.
func TestBolt12MppTimerRetriesStoreError(t *testing.T) {
	t.Parallel()

	base, reconstructor, preimage, pathID := newBolt12RegistryContext(t)
	cfg := defaultRegistryConfig()
	cfg.Bolt12Reconstructor = reconstructor
	db := newTimerFaultDB(base.idb)
	ctx := newTestContext(
		t, &cfg, func(*testing.T) (invpkg.InvoiceDB, *clock.TestClock) {
			return db, base.clock
		},
	)
	hash := preimage.Hash()

	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)
	require.True(t, ctx.registry.HasBolt12Set(hash))

	runTimerThroughFaults(
		t, ctx, db, &db.failLookups, hodlChan, getCircuitKey(1),
	)
	require.False(t, ctx.registry.HasBolt12Set(hash))
	requireNoInvoice(t, ctx, hash)
}

// ackLossDB commits an update and then reports a store error, as a store does
// when the commit ack is lost.
type ackLossDB struct {
	invpkg.InvoiceDB

	lose atomic.Int32
	lost chan struct{}
}

// UpdateInvoice commits, and loses the ack while lose is positive.
func (f *ackLossDB) UpdateInvoice(ctx context.Context,
	ref invpkg.InvoiceRef, setID *invpkg.SetID,
	callback invpkg.InvoiceUpdateCallback) (*invpkg.Invoice, error) {

	inv, err := f.InvoiceDB.UpdateInvoice(ctx, ref, setID, callback)
	if err == nil && takeFault(&f.lose) {
		f.lost <- struct{}{}

		return nil, errTimerStore
	}

	return inv, err
}

// testMppTimerRetriesLostAck verifies that the MPP timer of a held HTLC of an
// invoice row fails the HTLC back when the store wrote the cancel of an
// earlier run of the timer, but returned an error for it.
func testMppTimerRetriesLostAck(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	var db *ackLossDB
	ctx := newTestContext(
		t, nil, func(t *testing.T) (invpkg.InvoiceDB,
			*clock.TestClock) {

			base, testClock := makeDB(t)
			db = &ackLossDB{
				InvoiceDB: base,
				lost:      make(chan struct{}, 1),
			}

			return db, testClock
		},
	)

	invoice := newInvoice(t, false, false)
	_, err := ctx.registry.AddInvoice(
		t.Context(), invoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	key := getCircuitKey(10)
	hodlChan := make(chan interface{}, 1)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		testInvoicePaymentHash, invoice.Terms.Value/2, testHtlcExpiry,
		testCurrentHeight, key, hodlChan, nil,
		&mockPayload{mpp: record.NewMPP(testInvoiceAmount, [32]byte{})},
	)
	require.NoError(t, err)
	require.Nil(t, resolution)

	db.lose.Store(1)
	hold := defaultRegistryConfig().HtlcHoldDuration
	ctx.clock.SetTime(testTime.Add(hold))
	waitStoreFault(t, db.lost)

	// The store has the HTLC canceled, but the link does not know yet.
	stored, err := ctx.registry.LookupInvoice(
		t.Context(), testInvoicePaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, invpkg.HtlcStateCanceled, stored.Htlcs[key].State)
	requireHeld(t, hodlChan)

	// The next run of the timer finds the HTLC canceled and tells the link.
	resolution = advanceUntilResolution(t, ctx, hodlChan)
	res := checkFailResolution(t, resolution, invpkg.ResultMppTimeout)
	require.Equal(t, key, res.CircuitKey())
	require.Equal(t, testCurrentHeight, res.AcceptHeight)
}
