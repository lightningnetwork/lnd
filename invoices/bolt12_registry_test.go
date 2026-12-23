package invoices_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/bolt12handler/envelope"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/fn/v2"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/sqldb"
	"github.com/lightningnetwork/lnd/sqldb/sqlc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// bolt12Features are the features of a rebuilt BOLT 12 invoice.
var bolt12Features = lnwire.NewFeatureVector(
	lnwire.NewRawFeatureVector(
		lnwire.MPPOptional, lnwire.PaymentAddrRequired,
		lnwire.TLVOnionPayloadRequired,
	),
	lnwire.Features,
)

// errTestOfferDisabled stands in for the handler's disabled-offer error.
var errTestOfferDisabled = errors.New("offer is disabled")

// errTestInvoiceExpired stands in for the handler's expired-envelope error.
var errTestInvoiceExpired = errors.New("invoice expired")

// fakeReconstructor rebuilds a fixed BOLT 12 invoice, as the handler's
// reconstructor does from a valid envelope. It refuses the invoice when its
// offer is disabled or when the invoice expired.
type fakeReconstructor struct {
	invoice  *invpkg.Invoice
	disabled atomic.Bool
	clock    clock.Clock
}

// ReconstructInvoice returns a copy of the fixed invoice, or refuses it when
// the offer is disabled or the invoice expired after its last second.
func (f *fakeReconstructor) ReconstructInvoice(context.Context, []byte,
	chainhash.Hash, lntypes.Hash) (*invpkg.Invoice, error) {

	if f.disabled.Load() {
		return nil, errTestOfferDisabled
	}

	expiry := f.invoice.CreationDate.Add(f.invoice.Terms.Expiry)
	if f.clock.Now().Unix() > expiry.Unix() {
		return nil, errTestInvoiceExpired
	}

	invoice := *f.invoice

	return &invoice, nil
}

// newBolt12RegistryContext creates a registry over a BOLT 12 enabled SQLite
// store with one offer, and a reconstructor for an invoice of that offer. The
// options change the registry config.
func newBolt12RegistryContext(t *testing.T,
	opts ...func(*invpkg.RegistryConfig)) (*testContext, *fakeReconstructor,
	lntypes.Preimage, chainhash.Hash) {

	t.Helper()

	db := sqldb.NewTestSqliteDB(t).BaseDB
	testClock := clock.NewTestClock(testTime)

	offerHash := [32]byte{0xaa}
	offerID, err := db.Queries.InsertOffer(
		t.Context(), sqlc.InsertOfferParams{
			Hash:      offerHash[:],
			Encoded:   "lno1test",
			CreatedAt: testTime,
		},
	)
	require.NoError(t, err)

	preimage := lntypes.Preimage{0x01, 0x02}
	pathID := chainhash.Hash{0x03}
	payerID := make([]byte, 33)
	payerID[0] = 0x02

	data := testRegistryEnvelope(payerID)
	data.OfferHash = fn.Some(offerHash)
	encoded, err := envelope.Encode(data)
	require.NoError(t, err)

	reconstructor := &fakeReconstructor{
		invoice: &invpkg.Invoice{
			CreationDate: testTime,
			Terms: invpkg.ContractTerm{
				Expiry:          time.Hour,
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
		},
	}

	reconstructor.clock = testClock

	cfg := defaultRegistryConfig()
	cfg.Bolt12Reconstructor = reconstructor
	for _, opt := range opts {
		opt(&cfg)
	}

	makeDB := func(*testing.T) (invpkg.InvoiceDB, *clock.TestClock) {
		executor := sqldb.NewTransactionExecutor(
			db, func(tx *sql.Tx) invpkg.SQLInvoiceQueries {
				return db.WithTx(tx)
			},
		)

		store := invpkg.NewSQLStore(executor, testClock)

		return store, testClock
	}

	return newTestContext(t, &cfg, makeDB), reconstructor, preimage,
		pathID
}

// testRegistryEnvelope returns the envelope data of the test invoice, without
// an offer hash.
func testRegistryEnvelope(payerID []byte) *envelope.Data {
	return &envelope.Data{
		PayerID:   [33]byte(payerID),
		CreatedAt: uint64(testTime.Unix()),
		Amount:    uint64(testInvoiceAmount),
	}
}

// notifyBolt12Shard sends one MPP shard of half the invoice amount to the
// registry.
func notifyBolt12Shard(t *testing.T, ctx *testContext,
	preimage lntypes.Preimage, pathID chainhash.Hash,
	htlcID uint64) (invpkg.HtlcResolution, chan interface{}) {

	t.Helper()

	return notifyBolt12Payload(
		t, ctx, preimage, bolt12Payload(pathID, testInvoiceAmount),
		htlcID,
	)
}

// bolt12Payload returns the payload of a shard that pays through the BOLT 12
// blinded path, for an MPP set of the given total.
func bolt12Payload(pathID chainhash.Hash,
	total lnwire.MilliSatoshi) *mockPayload {

	return &mockPayload{
		mpp:          record.NewMPP(total, pathID),
		pathID:       &pathID,
		envelope:     []byte{0x01},
		totalAmtMsat: total,
	}
}

// notifyBolt12Payload sends one HTLC of half the invoice amount with the given
// payload to the registry.
func notifyBolt12Payload(t *testing.T, ctx *testContext,
	preimage lntypes.Preimage, payload *mockPayload,
	htlcID uint64) (invpkg.HtlcResolution, chan interface{}) {

	t.Helper()

	hodlChan := make(chan interface{}, 1)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		preimage.Hash(), testInvoiceAmount/2, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(htlcID), hodlChan, nil,
		payload,
	)
	require.NoError(t, err)

	return resolution, hodlChan
}

// requireNoInvoice checks that the registry has no invoice for the hash.
func requireNoInvoice(t *testing.T, ctx *testContext, hash lntypes.Hash) {
	t.Helper()

	_, err := ctx.registry.LookupInvoice(t.Context(), hash)
	require.ErrorIs(t, err, invpkg.ErrInvoiceNotFound)
}

// restartBolt12Registry starts a new registry on the store of ctx, as a node
// restart does. The new registry has no memory set. The old registry keeps
// running, but the test sends it nothing more.
func restartBolt12Registry(t *testing.T, ctx *testContext,
	reconstructor *fakeReconstructor) *testContext {

	t.Helper()

	cfg := defaultRegistryConfig()
	cfg.Bolt12Reconstructor = reconstructor

	return newTestContext(
		t, &cfg, func(*testing.T) (invpkg.InvoiceDB, *clock.TestClock) {
			return ctx.idb, ctx.clock
		},
	)
}

// subscribeAll returns a subscription to all invoice events of the registry.
func subscribeAll(t *testing.T,
	ctx *testContext) *invpkg.InvoiceSubscription {

	t.Helper()

	subscription, err := ctx.registry.SubscribeNotifications(
		t.Context(), 0, 0,
	)
	require.NoError(t, err)
	t.Cleanup(subscription.Cancel)

	return subscription
}

// receiveEvent waits for the next invoice event and fails the test on timeout.
func receiveEvent(t *testing.T, events chan *invpkg.Invoice) *invpkg.Invoice {
	t.Helper()

	select {
	case invoice := <-events:
		return invoice

	case <-time.After(testTimeout):
		t.Fatal("no invoice event")

		return nil
	}
}

// requireNoBolt12OpenEvent checks that the subscription got no Open event for
// a BOLT 12 invoice. It adds a BOLT 11 invoice as a marker and checks that the
// event of the marker is the next event of the subscription. A test can call
// it only once, because the marker has a fixed payment hash.
func requireNoBolt12OpenEvent(t *testing.T, ctx *testContext,
	subscription *invpkg.InvoiceSubscription) {

	t.Helper()

	_, err := ctx.registry.AddInvoice(
		t.Context(), newInvoice(t, false, false),
		testInvoicePaymentHash,
	)
	require.NoError(t, err)
	require.False(t, receiveEvent(t, subscription.NewInvoices).IsBolt12)
}

// requireHeld checks that the registry did not resolve the HTLC of the hodl
// channel yet. It does not wait, so it proves only that the calls before it
// sent no resolution.
func requireHeld(t *testing.T, hodlChan chan interface{}) {
	t.Helper()

	select {
	case <-hodlChan:
		t.Fatal("held HTLC was resolved")

	default:
	}
}

// receiveResolution waits for the next resolution on the hodl channel and
// fails the test on timeout.
func receiveResolution(t *testing.T,
	hodlChan chan interface{}) invpkg.HtlcResolution {

	t.Helper()

	select {
	case res := <-hodlChan:
		resolution, ok := res.(invpkg.HtlcResolution)
		require.True(t, ok)

		return resolution

	case <-time.After(testTimeout):
		t.Fatal("no HTLC resolution")

		return nil
	}
}

// requirePendingSettleRow checks that the store has a BOLT 12 invoice for the
// hash in PendingSettle. The invoice has the full amount paid, and its HTLCs
// are exactly the given HTLCs, all in PendingSettle.
func requirePendingSettleRow(t *testing.T, ctx *testContext,
	hash lntypes.Hash, htlcIDs ...uint64) {

	t.Helper()

	invoice, err := ctx.registry.LookupInvoice(t.Context(), hash)
	require.NoError(t, err)
	require.True(t, invoice.IsBolt12)
	require.Equal(t, invpkg.ContractPendingSettle, invoice.State)
	require.Equal(t, testInvoiceAmount, invoice.AmtPaid)
	require.Len(t, invoice.Htlcs, len(htlcIDs))
	for _, id := range htlcIDs {
		htlc, ok := invoice.Htlcs[getCircuitKey(id)]
		require.True(t, ok)
		require.Equal(t, invpkg.HtlcStatePendingSettle, htlc.State)
	}
}

// TestBolt12SettlesWhileOfferActive verifies that the rebuilt invoice settles
// when both parts of an MPP payment arrive while the offer is active. The
// first part leaves no row, and the second part writes the row with both
// HTLCs.
func TestBolt12SettlesWhileOfferActive(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)

	// The link gives part 1 to the registry. The set holds it in memory
	// and has no row.
	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)
	requireNoInvoice(t, ctx, preimage.Hash())

	// Part 2 completes the set. Both parts get the preimage, part 1 on
	// its hodl channel.
	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkSettleResolution(t, resolution, preimage)
	checkSettleResolution(t, receiveResolution(t, hodlChan), preimage)

	requirePendingSettleRow(t, ctx, preimage.Hash(), 1, 2)
}

// TestBolt12RefusesShardAfterOfferDisabled verifies that a later part is
// refused when the offer is disabled after the first part arrived. The refusal
// does not cancel the set. The first part stays held until its timer fires, so
// no part settles and the payment of the disabled offer never completes.
func TestBolt12RefusesShardAfterOfferDisabled(t *testing.T) {
	t.Parallel()

	ctx, reconstructor, preimage, pathID := newBolt12RegistryContext(t)

	// The link gives part 1 to the registry, which holds it in a memory
	// set.
	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	// The operator disables the offer. The disabled flag makes the fake
	// reconstructor refuse each rebuild, as the handler does for a
	// disabled offer.
	reconstructor.disabled.Store(true)

	// Part 2 runs the rebuild, so the registry refuses it.
	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)

	// The first part stays held. Its timer cancels it later.
	requireHeld(t, hodlChan)
	requireNoInvoice(t, ctx, preimage.Hash())
}

// TestBolt12SettlesInvoiceWithoutOffer verifies that an invoice that answers
// an invoice request without an offer settles from its row. Such an invoice is
// stored when it is created, so it never goes through the reconstructor.
func TestBolt12SettlesInvoiceWithoutOffer(t *testing.T) {
	t.Parallel()

	ctx, reconstructor, preimage, pathID := newBolt12RegistryContext(t)

	// The disabled flag makes each rebuild of the fake reconstructor
	// fail. The invoice below has a row, so the registry must not rebuild
	// it. If it did, the parts would fail, so the settle proves that no
	// rebuild ran.
	reconstructor.disabled.Store(true)

	encoded, err := envelope.Encode(
		testRegistryEnvelope(reconstructor.invoice.InvreqPayerID),
	)
	require.NoError(t, err)

	invoice := *reconstructor.invoice
	invoice.OfferID = fn.None[int64]()
	invoice.OfferHash = nil
	invoice.Bolt12Envelope = encoded
	_, err = ctx.registry.AddInvoice(t.Context(), &invoice, preimage.Hash())
	require.NoError(t, err)

	resolution, _ := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkSettleResolution(t, resolution, preimage)
}

// TestBolt12RebuildNeedsEnvelopeAndPathID verifies that an HTLC for an unknown
// hash rebuilds no invoice unless it carries both the invoice envelope and the
// payment path id. A BOLT 11 blinded path has a path id and no envelope.
func TestBolt12RebuildNeedsEnvelopeAndPathID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		noEnvelope bool
		noPathID   bool
	}{
		{
			name:       "no envelope",
			noEnvelope: true,
		},
		{
			name:     "no path id",
			noPathID: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx, _, preimage, pathID := newBolt12RegistryContext(t)

			payload := bolt12Payload(pathID, testInvoiceAmount)
			if test.noEnvelope {
				payload.envelope = nil
			}
			if test.noPathID {
				payload.pathID = nil
			}

			resolution, _ := notifyBolt12Payload(
				t, ctx, preimage, payload, 1,
			)
			checkFailResolution(
				t, resolution, invpkg.ResultInvoiceNotFound,
			)

			requireNoInvoice(t, ctx, preimage.Hash())
		})
	}
}

// TestBolt12SendsOpenAtWrite verifies that a part of a set sends no event.
// The complete set sends one Open event with the add index of the new row.
// The Settled event carries a settle index and comes when both HTLCs are
// final. A BOLT 11 invoice that is added after it gets the next add index.
func TestBolt12SendsOpenAtWrite(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)
	subscription := subscribeAll(t, ctx)

	// Part 1 is held in a memory set. The set has no row, so it sends no
	// Open event.
	resolution, _ := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	select {
	case invoice := <-subscription.NewInvoices:
		t.Fatalf("unexpected Open event: %v", invoice)

	default:
	}

	// Part 2 completes the set, and the registry writes the row.
	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkSettleResolution(t, resolution, preimage)

	stored, err := ctx.registry.LookupInvoice(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)

	// The Open event comes from the write and has the add index of the
	// row.
	opened := receiveEvent(t, subscription.NewInvoices)
	require.True(t, opened.IsBolt12)
	require.Equal(t, invpkg.ContractOpen, opened.State)
	require.NotZero(t, opened.AddIndex)
	require.Equal(t, stored.AddIndex, opened.AddIndex)

	// The settle moves the invoice to PendingSettle, which sends no
	// event. The Settled event comes when both parts have their final
	// outcome.
	ref := invpkg.InvoiceRefByHash(preimage.Hash())
	ctx.finalizeHtlc(ref, getCircuitKey(1), true)
	ctx.finalizeHtlc(ref, getCircuitKey(2), true)

	// The Settled event belongs to the same row and has a settle index.
	settled := receiveEvent(t, subscription.SettledInvoices)
	require.True(t, settled.IsBolt12)
	require.Equal(t, invpkg.ContractSettled, settled.State)
	require.Equal(t, stored.AddIndex, settled.AddIndex)
	require.NotZero(t, settled.SettleIndex)

	// The add index of the BOLT 11 invoice follows the add index of the
	// row, so the write took the next add index of the store.
	_, err = ctx.registry.AddInvoice(
		t.Context(), newInvoice(t, false, false),
		testInvoicePaymentHash,
	)
	require.NoError(t, err)

	bolt11 := receiveEvent(t, subscription.NewInvoices)
	require.False(t, bolt11.IsBolt12)
	require.Equal(t, stored.AddIndex+1, bolt11.AddIndex)
}

// TestBolt12FailedFirstShardLeavesNoRow verifies that a first HTLC that fails
// the update leaves no row and sends no event.
func TestBolt12FailedFirstShardLeavesNoRow(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)
	subscription := subscribeAll(t, ctx)

	// The MPP total is below the invoice amount, so the update refuses
	// the part.
	payload := bolt12Payload(pathID, testInvoiceAmount/2)
	resolution, _ := notifyBolt12Payload(t, ctx, preimage, payload, 1)
	checkFailResolution(t, resolution, invpkg.ResultHtlcSetTotalTooLow)

	// The refused part left no row and no Open event.
	requireNoInvoice(t, ctx, preimage.Hash())
	requireNoBolt12OpenEvent(t, ctx, subscription)
}

// TestBolt12MppTimeoutFreesSet verifies that a partial set that times out
// fails its part and leaves no row and no event, and that a later complete set
// settles.
func TestBolt12MppTimeoutFreesSet(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)
	subscription := subscribeAll(t, ctx)

	// The link gives part 1 to the registry, which holds it in a memory
	// set.
	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	// The clock reaches the hold duration of 30 seconds. The timer of
	// part 1 fails it with an MPP timeout, and the set goes.
	ctx.clock.SetTime(testTime.Add(30 * time.Second))
	checkFailResolution(
		t, receiveResolution(t, hodlChan), invpkg.ResultMppTimeout,
	)

	// The timed out set left no row and no Open event.
	requireNoInvoice(t, ctx, preimage.Hash())
	requireNoBolt12OpenEvent(t, ctx, subscription)

	// Part 2 arrives after the timeout and starts a new set.
	resolution, hodlChan = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	require.Nil(t, resolution)

	// A second timer of part 1, for example from a replay, fires on the
	// new set. The new set does not hold part 1, so the timer does
	// nothing.
	ref := invpkg.InvoiceRefByHashAndAddr(preimage.Hash(), pathID)
	require.NoError(t, ctx.registry.CancelSingleHtlc(
		ref, getCircuitKey(1), invpkg.ResultMppTimeout,
	))
	requireHeld(t, hodlChan)

	// Part 3 completes the new set. The row holds parts 2 and 3 only.
	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 3)
	checkSettleResolution(t, resolution, preimage)

	requirePendingSettleRow(t, ctx, preimage.Hash(), 2, 3)
}

// TestBolt12CancelSetFreesSet verifies that a CancelSet answer of the HTLC
// interceptor fails the parts of a memory set and leaves no row.
func TestBolt12CancelSetFreesSet(t *testing.T) {
	t.Parallel()

	interceptor := &invpkg.MockHtlcModifier{}
	ctx, _, preimage, pathID := newBolt12RegistryContext(
		t, func(cfg *invpkg.RegistryConfig) {
			cfg.HtlcInterceptor = interceptor
		},
	)

	// The mock interceptor has no expectation yet, so it lets part 1
	// pass. The registry holds part 1 in a memory set.
	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	// From now on, the interceptor answers each request with CancelSet.
	interceptor.On("Intercept", mock.Anything, mock.Anything).Return(
		nil, invpkg.HtlcModifyResponse{CancelSet: true},
	)

	// The CancelSet answer for part 2 fails both parts.
	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkFailResolution(t, resolution, invpkg.ExternalValidationFailed)
	checkFailResolution(
		t, receiveResolution(t, hodlChan),
		invpkg.ExternalValidationFailed,
	)

	requireNoInvoice(t, ctx, preimage.Hash())

	// The hold timer of part 1 fires after the set is gone, and finds
	// nothing to cancel.
	ctx.clock.SetTime(testTime.Add(30 * time.Second))
	ref := invpkg.InvoiceRefByHashAndAddr(preimage.Hash(), pathID)
	require.NoError(t, ctx.registry.CancelSingleHtlc(
		ref, getCircuitKey(1), invpkg.ResultMppTimeout,
	))
}

// completeBolt12SetAfterForceClose holds part 1, notifies it again with a new
// hodl channel as the incoming contest resolver does after a force close, and
// completes the set with part 2. It returns the new hodl channel of part 1.
func completeBolt12SetAfterForceClose(t *testing.T, ctx *testContext,
	preimage lntypes.Preimage, pathID chainhash.Hash) chan interface{} {

	t.Helper()

	// The link gives part 1 to the registry, which holds it in a memory
	// set.
	resolution, _ := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	// The channel of part 1 is force closed. The incoming contest resolver
	// gives the same HTLC to the registry again, with its own hodl
	// channel. The memory set holds the HTLC, so this is a replay, and the
	// set still has no row.
	resolution, resolverChan := notifyBolt12Shard(
		t, ctx, preimage, pathID, 1,
	)
	require.Nil(t, resolution)
	requireNoInvoice(t, ctx, preimage.Hash())

	// Part 2 arrives on another channel and completes the set. The row is
	// written with both parts.
	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkSettleResolution(t, resolution, preimage)
	requirePendingSettleRow(t, ctx, preimage.Hash(), 1, 2)

	return resolverChan
}

// TestBolt12PartSettlesOnchain verifies that a set with a part that settles
// onchain gets the same outcome as a set that settles offchain. The contest
// resolver of the part gets the preimage when the set completes.
func TestBolt12PartSettlesOnchain(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)
	resolverChan := completeBolt12SetAfterForceClose(
		t, ctx, preimage, pathID,
	)

	// The resolver of part 1 gets the preimage from the completed set, so
	// it can sweep the HTLC onchain.
	checkSettleResolution(t, receiveResolution(t, resolverChan), preimage)

	// Part 1 settles onchain and part 2 settles offchain.
	ref := invpkg.InvoiceRefByHash(preimage.Hash())
	ctx.finalizeHtlcOutcome(ref, getCircuitKey(1), true, false)
	ctx.finalizeHtlc(ref, getCircuitKey(2), true)

	// The invoice is settled with the full amount, the same as for a set
	// that settles offchain.
	invoice, err := ctx.registry.LookupInvoice(t.Context(), preimage.Hash())
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractSettled, invoice.State)
	require.Equal(t, testInvoiceAmount, invoice.AmtPaid)
	for _, id := range []uint64{1, 2} {
		htlc := invoice.Htlcs[getCircuitKey(id)]
		require.Equal(t, invpkg.HtlcStateSettled, htlc.State)
	}
}

// TestBolt12ReleasedPartLostOnchain verifies that a set with a released part
// that is lost onchain is canceled, and that the GC keeps its row.
func TestBolt12ReleasedPartLostOnchain(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)
	completeBolt12SetAfterForceClose(t, ctx, preimage, pathID)

	// The sweep of part 1 loses onchain, although the preimage was
	// released. Part 2 settles offchain.
	ref := invpkg.InvoiceRefByHash(preimage.Hash())
	ctx.finalizeHtlcOutcome(ref, getCircuitKey(1), false, false)
	ctx.finalizeHtlc(ref, getCircuitKey(2), true)

	// The invoice is canceled and not settled, because the full amount
	// was not received. Only part 2 counts as paid.
	requireLost := func() {
		t.Helper()

		invoice, err := ctx.registry.LookupInvoice(
			t.Context(), preimage.Hash(),
		)
		require.NoError(t, err)
		require.Equal(t, invpkg.ContractCanceled, invoice.State)
		require.Equal(t, testInvoiceAmount/2, invoice.AmtPaid)

		part1 := invoice.Htlcs[getCircuitKey(1)]
		require.Equal(t, invpkg.HtlcStateFailed, part1.State)
		part2 := invoice.Htlcs[getCircuitKey(2)]
		require.Equal(t, invpkg.HtlcStateSettled, part2.State)
	}
	requireLost()

	// The GC keeps the canceled row, because its HTLCs are settled or
	// failed, which shows that the preimage was released.
	require.NoError(t, ctx.idb.DeleteCanceledInvoices(t.Context()))
	requireLost()
}

// TestBolt12InterceptorSeesMemorySet verifies that the HTLC interceptor gets
// the invoice of a memory set. The request for a part carries the invoice with
// the parts that the set already holds, although the invoice has no row. The
// interceptor needs them to decide on the complete set.
func TestBolt12InterceptorSeesMemorySet(t *testing.T) {
	t.Parallel()

	interceptor := &invpkg.MockHtlcModifier{}
	ctx, _, preimage, pathID := newBolt12RegistryContext(
		t, func(cfg *invpkg.RegistryConfig) {
			cfg.HtlcInterceptor = interceptor
		},
	)

	// The interceptor records each request and changes nothing.
	var requests []invpkg.HtlcModifyRequest
	interceptor.On("Intercept", mock.Anything, mock.Anything).Run(
		func(args mock.Arguments) {
			req, ok := args.Get(0).(invpkg.HtlcModifyRequest)
			require.True(t, ok)
			requests = append(requests, req)
		},
	).Return(nil, invpkg.HtlcModifyResponse{})

	// Part 1 starts the set and is held.
	resolution, _ := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	// Part 2 completes the set.
	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkSettleResolution(t, resolution, preimage)

	// The request for part 1 has the rebuilt invoice without an HTLC. The
	// request for part 2 has the invoice of the memory set, which holds
	// part 1. A request does not list its own HTLC.
	require.Len(t, requests, 2)
	require.Empty(t, requests[0].Invoice.Htlcs)
	require.Len(t, requests[1].Invoice.Htlcs, 1)
	require.Contains(t, requests[1].Invoice.Htlcs, getCircuitKey(1))
}

// failingAddDB is an invoice store whose AddInvoice fails.
type failingAddDB struct {
	invpkg.InvoiceDB
}

// errAddInvoice is the error of failingAddDB.AddInvoice.
var errAddInvoice = errors.New("add invoice failed")

// AddInvoice fails.
func (f *failingAddDB) AddInvoice(context.Context, *invpkg.Invoice,
	lntypes.Hash) (uint64, error) {

	return 0, errAddInvoice
}

// TestBolt12WriteFailKeepsPreimage verifies that a complete set whose write
// fails settles no HTLC, so the preimage does not leave the registry.
func TestBolt12WriteFailKeepsPreimage(t *testing.T) {
	t.Parallel()

	// The registry under test uses the store of base through
	// failingAddDB, so each write of a row fails.
	base, reconstructor, preimage, pathID := newBolt12RegistryContext(t)
	cfg := defaultRegistryConfig()
	cfg.Bolt12Reconstructor = reconstructor
	ctx := newTestContext(
		t, &cfg, func(*testing.T) (invpkg.InvoiceDB, *clock.TestClock) {
			return &failingAddDB{InvoiceDB: base.idb}, base.clock
		},
	)

	// The link gives part 1 to the registry, which holds it in a memory
	// set.
	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	// Part 2 completes the set, but the write of the row fails. The
	// registry returns the error.
	_, err := ctx.registry.NotifyExitHopHtlc(
		preimage.Hash(), testInvoiceAmount/2, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(2), nil, nil,
		bolt12Payload(pathID, testInvoiceAmount),
	)
	require.ErrorIs(t, err, errAddInvoice)

	// Part 1 got no preimage, and no row exists. The memory set keeps
	// part 1, because a failed update does not change the set.
	requireHeld(t, hodlChan)
	requireNoInvoice(t, ctx, preimage.Hash())
}

// lostAckDB is an invoice store whose AddInvoice writes the row and then
// returns an error, as when the commit ack is lost.
type lostAckDB struct {
	invpkg.InvoiceDB
}

// AddInvoice writes the row and returns errAddInvoice.
func (l *lostAckDB) AddInvoice(ctx context.Context, invoice *invpkg.Invoice,
	hash lntypes.Hash) (uint64, error) {

	_, err := l.InvoiceDB.AddInvoice(ctx, invoice, hash)
	if err != nil {
		return 0, err
	}

	return 0, errAddInvoice
}

// otherPathID returns a path id that differs from pathID.
func otherPathID(pathID chainhash.Hash) chainhash.Hash {
	pathID[0] ^= 0xff

	return pathID
}

// TestBolt12LostWriteAckUsesRow verifies that the row wins over a stale memory
// set after a lost commit ack. Part 1 is held in a memory set. Part 2 completes
// the set, and i.idb.AddInvoice commits the PendingSettle row but returns an
// error. The memory set then stays next to the row. The MPP timer of part 1
// then fires before the link replays part 2. Without the row lookup, the timer
// cancels part 1 on the Open memory set, although the row says that the set
// paid.
func TestBolt12LostWriteAckUsesRow(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string

		// otherPath is true when an HTLC with another payment address
		// arrives before the timer.
		otherPath bool
	}{
		{name: "timer"},
		{name: "other path before timer", otherPath: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			testBolt12LostWriteAckUsesRow(t, test.otherPath)
		})
	}
}

// testBolt12LostWriteAckUsesRow runs one case of
// TestBolt12LostWriteAckUsesRow.
func testBolt12LostWriteAckUsesRow(t *testing.T, otherPath bool) {
	t.Helper()

	// The registry under test uses the store of base through lostAckDB,
	// so each write of a row commits and returns an error.
	base, reconstructor, preimage, pathID := newBolt12RegistryContext(t)
	cfg := defaultRegistryConfig()
	cfg.Bolt12Reconstructor = reconstructor
	ctx := newTestContext(
		t, &cfg, func(*testing.T) (invpkg.InvoiceDB, *clock.TestClock) {
			return &lostAckDB{InvoiceDB: base.idb}, base.clock
		},
	)

	// Step 1: the link gives part 1, which the registry holds in a memory
	// set.
	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	// Step 2: part 2 completes the set and the write loses its ack. The
	// PendingSettle row exists, and the memory set stays.
	payload := bolt12Payload(pathID, testInvoiceAmount)
	_, err := ctx.registry.NotifyExitHopHtlc(
		preimage.Hash(), testInvoiceAmount/2, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(2), nil, nil, payload,
	)
	require.ErrorIs(t, err, errAddInvoice)
	requirePendingSettleRow(t, ctx, preimage.Hash(), 1, 2)

	// An HTLC with the same hash and another payment address does not
	// match the row. Only that HTLC fails: the row is the set's own and
	// counts part 1 as paid.
	if otherPath {
		res, _ := notifyBolt12Shard(
			t, ctx, preimage, otherPathID(pathID), 3,
		)
		checkFailResolution(t, res, invpkg.ResultInvoiceNotFound)
		requireHeld(t, hodlChan)
	}

	// Step 3: the MPP timer of part 1 fires. cancelSingleHtlc reads the
	// PendingSettle row, and its callback changes nothing because the
	// invoice is not Open. Part 1 stays held.
	ref := invpkg.InvoiceRefByHashAndAddr(preimage.Hash(), pathID)
	require.NoError(t, ctx.registry.CancelSingleHtlc(
		ref, getCircuitKey(1), invpkg.ResultMppTimeout,
	))
	requireHeld(t, hodlChan)

	// Step 4: the link replays part 2, which settles from the row. The
	// replay also settles the held part 1 through its hodl channel.
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		preimage.Hash(), testInvoiceAmount/2, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(2), nil, nil, payload,
	)
	require.NoError(t, err)
	checkSettleResolution(t, resolution, preimage)
	checkSettleResolution(t, receiveResolution(t, hodlChan), preimage)
	requirePendingSettleRow(t, ctx, preimage.Hash(), 1, 2)
}

// TestBolt12RefusesHtlcWithoutPathID verifies that a memory set refuses a
// plain HTLC that does not pay through its blinded path, even when the HTLC
// pays the whole amount.
func TestBolt12RefusesHtlcWithoutPathID(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)

	// The link gives part 1 to the registry, which holds it in a memory
	// set.
	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	// A plain HTLC for the same hash pays the whole amount. Its payload
	// has no path id and no envelope, so it cannot join the set.
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		preimage.Hash(), testInvoiceAmount, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(2), nil, nil, &mockPayload{},
	)
	require.NoError(t, err)
	checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)

	// The refusal leaves part 1 held, and the set still has no row.
	requireHeld(t, hodlChan)
	requireNoInvoice(t, ctx, preimage.Hash())
}

// TestBolt12RestartDuringAccumulation verifies that a restart loses the
// memory set, and that the replay of the held part rebuilds it. The replay
// gets a hodl channel, and the next part settles both.
func TestBolt12RestartDuringAccumulation(t *testing.T) {
	t.Parallel()

	ctx, reconstructor, preimage, pathID := newBolt12RegistryContext(t)

	// The link gives part 1 to the registry, which holds it in a memory
	// set.
	resolution, _ := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	// The restart creates a new registry over the same store. The memory
	// set is lost.
	ctx = restartBolt12Registry(t, ctx, reconstructor)

	// The link replays part 1 from the channel state. The rebuild starts
	// a new memory set with it, and the set still has no row.
	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)
	requireNoInvoice(t, ctx, preimage.Hash())

	// Part 2 completes the set. Both parts get the preimage, and the row
	// holds both.
	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkSettleResolution(t, resolution, preimage)
	checkSettleResolution(t, receiveResolution(t, hodlChan), preimage)

	requirePendingSettleRow(t, ctx, preimage.Hash(), 1, 2)
}

// TestBolt12ReplayAfterWrite verifies that a replay of a part after the write
// and a restart finds the row and settles again, without a rebuild.
func TestBolt12ReplayAfterWrite(t *testing.T) {
	t.Parallel()

	ctx, reconstructor, preimage, pathID := newBolt12RegistryContext(t)

	// Parts 1 and 2 complete the set, and the registry writes the row.
	resolution, _ := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkSettleResolution(t, resolution, preimage)

	// The disabled flag makes each rebuild of the fake reconstructor
	// fail. The invoice has a row now, so the replay must use the row. If
	// it ran the rebuild, it would fail, so the settle proves that it
	// used the row.
	reconstructor.disabled.Store(true)
	ctx = restartBolt12Registry(t, ctx, reconstructor)

	// After the restart, the link replays part 1. The registry finds
	// the row in PendingSettle and settles the replay again.
	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	settle := checkSettleResolution(t, resolution, preimage)
	require.Equal(t, invpkg.ResultReplayToSettled, settle.Outcome)

	// The replay did not change the row.
	requirePendingSettleRow(t, ctx, preimage.Hash(), 1, 2)
}

// TestBolt12ReplayRefusedAfterRestart verifies that the replay of a held part
// after a restart fails when the offer is now disabled or the invoice expired.
func TestBolt12ReplayRefusedAfterRestart(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		change func(ctx *testContext, reconstructor *fakeReconstructor)
	}{
		{
			name: "disabled offer",
			// The operator disables the offer, so the fake
			// reconstructor refuses the rebuild.
			change: func(_ *testContext, r *fakeReconstructor) {
				r.disabled.Store(true)
			},
		},
		{
			name: "expired invoice",
			// The next rebuild has an expiry of 10 seconds, and
			// the clock is past it.
			change: func(ctx *testContext, r *fakeReconstructor) {
				r.invoice.Terms.Expiry = 10 * time.Second
				expired := testTime.Add(11 * time.Second)
				ctx.clock.SetTime(expired)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx, reconstructor, preimage, pathID :=
				newBolt12RegistryContext(t)

			// The registry holds part 1 in a memory set.
			resolution, _ := notifyBolt12Shard(
				t, ctx, preimage, pathID, 1,
			)
			require.Nil(t, resolution)

			// The restart loses the memory set. The replay of
			// part 1 then runs the rebuild again, which now
			// refuses the invoice.
			ctx = restartBolt12Registry(t, ctx, reconstructor)
			test.change(ctx, reconstructor)

			resolution, _ = notifyBolt12Shard(
				t, ctx, preimage, pathID, 1,
			)
			checkFailResolution(
				t, resolution, invpkg.ResultInvoiceNotFound,
			)

			requireNoInvoice(t, ctx, preimage.Hash())
		})
	}
}

// TestBolt12ReplayAfterExpiry verifies that a replay of a held shard keeps
// its hold after the invoice expires or its offer is disabled. The rebuild
// checks only an HTLC that joins the set, not an HTLC that the set holds.
func TestBolt12ReplayAfterExpiry(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		refuse func(*testContext, *fakeReconstructor)
	}{{
		name: "expired invoice",
		refuse: func(ctx *testContext, _ *fakeReconstructor) {
			ctx.clock.SetTime(testTime.Add(11 * time.Second))
		},
	}, {
		name: "disabled offer",
		refuse: func(_ *testContext, r *fakeReconstructor) {
			r.disabled.Store(true)
		},
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx, reconstructor, preimage, pathID :=
				newBolt12RegistryContext(t)

			// The invoice expires before the MPP timeout, so the
			// shard is still held at the replay.
			reconstructor.invoice.Terms.Expiry = 10 * time.Second

			// The registry holds part 1 in a memory set.
			resolution, hodlChan := notifyBolt12Shard(
				t, ctx, preimage, pathID, 1,
			)
			require.Nil(t, resolution)

			// A rebuild would now fail. The set still holds
			// part 1, because there is no restart.
			test.refuse(ctx, reconstructor)

			// The link replays part 1. The set holds it, so
			// the replay runs no rebuild and keeps the hold.
			resolution, replayChan := notifyBolt12Shard(
				t, ctx, preimage, pathID, 1,
			)
			require.Nil(t, resolution)

			// Neither hodl channel got a resolution, and the
			// set has no row.
			requireHeld(t, hodlChan)
			requireHeld(t, replayChan)
			requireNoInvoice(t, ctx, preimage.Hash())
		})
	}
}

// TestBolt12CancelWritesCanceledRow verifies that CancelInvoice on a memory set
// writes a canceled row with canceled HTLCs, and fails the held HTLC. A client
// gets the Open event of the row and then its Canceled event, with the same
// add index. A later HTLC fails on the canceled row. With the on-the-fly GC,
// the canceled row stays, so no later HTLC can rebuild the invoice.
func TestBolt12CancelWritesCanceledRow(t *testing.T) {
	t.Parallel()

	// With gc, the registry tries to delete the invoice when it is
	// canceled.
	for _, gc := range []bool{false, true} {
		t.Run(fmt.Sprintf("gc=%v", gc), func(t *testing.T) {
			t.Parallel()

			ctx, _, preimage, pathID := newBolt12RegistryContext(
				t, func(cfg *invpkg.RegistryConfig) {
					cfg.GcCanceledInvoicesOnTheFly = gc
				},
			)
			testBolt12CancelWritesCanceledRow(
				t, ctx, preimage, pathID,
			)
		})
	}
}

// testBolt12CancelWritesCanceledRow runs TestBolt12CancelWritesCanceledRow on
// one registry.
func testBolt12CancelWritesCanceledRow(t *testing.T, ctx *testContext,
	preimage lntypes.Preimage, pathID chainhash.Hash) {

	hash := preimage.Hash()
	subscription := subscribeAll(t, ctx)
	single, err := ctx.registry.SubscribeSingleInvoice(t.Context(), hash)
	require.NoError(t, err)
	t.Cleanup(single.Cancel)

	// The link gives part 1 to the registry, which holds it in a memory
	// set.
	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	// The operator cancels the invoice. The held part fails.
	require.NoError(t, ctx.registry.CancelInvoice(t.Context(), hash))
	checkFailResolution(
		t, receiveResolution(t, hodlChan), invpkg.ResultCanceled,
	)

	// The store has a canceled BOLT 12 row with the canceled part 1. With
	// the GC, this also proves that the GC kept the row.
	stored, err := ctx.registry.LookupInvoice(t.Context(), hash)
	require.NoError(t, err)
	require.True(t, stored.IsBolt12)
	require.Equal(t, invpkg.ContractCanceled, stored.State)
	require.Len(t, stored.Htlcs, 1)
	htlc := stored.Htlcs[getCircuitKey(1)]
	require.NotNil(t, htlc)
	require.Equal(t, invpkg.HtlcStateCanceled, htlc.State)

	// The write of the row sends the Open event. The single invoice
	// subscription then gets the Canceled event with the same add index.
	opened := receiveEvent(t, subscription.NewInvoices)
	require.True(t, opened.IsBolt12)
	require.Equal(t, stored.AddIndex, opened.AddIndex)

	singleOpen := receiveEvent(t, single.Updates)
	require.Equal(t, invpkg.ContractOpen, singleOpen.State)
	require.Equal(t, stored.AddIndex, singleOpen.AddIndex)

	canceled := receiveEvent(t, single.Updates)
	require.Equal(t, invpkg.ContractCanceled, canceled.State)
	require.Equal(t, stored.AddIndex, canceled.AddIndex)

	// Part 2 finds the canceled row and fails. A rebuild would start a
	// new memory set and hold the part.
	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkFailResolution(t, resolution, invpkg.ResultInvoiceNotOpen)
}

// TestBolt12CancelUnknownHash verifies that CancelInvoice for a hash without
// a row and without a memory set returns not found.
func TestBolt12CancelUnknownHash(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, _ := newBolt12RegistryContext(t)

	err := ctx.registry.CancelInvoice(t.Context(), preimage.Hash())
	require.ErrorIs(t, err, invpkg.ErrInvoiceNotFound)
}

// TestBolt12LostCancelAckFailsHeldParts verifies that a held part fails once
// the registry finds the canceled row of its own set. Part 1 is held in a
// memory set. The operator cancels the invoice, and i.idb.AddInvoice commits
// the canceled row but returns an error, so the memory set stays next to the
// row. A later update for the hash, here the MPP timer of part 1 or a second
// cancel, finds the canceled row of the set and drops the set. The held part
// must fail then: no later update notifies it, because the row is already
// canceled.
func TestBolt12LostCancelAckFailsHeldParts(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		after func(t *testing.T, ctx *testContext, hash lntypes.Hash,
			pathID chainhash.Hash)
	}{
		{
			name: "mpp timer",
			after: func(t *testing.T, ctx *testContext,
				hash lntypes.Hash, pathID chainhash.Hash) {

				ref := invpkg.InvoiceRefByHashAndAddr(
					hash, pathID,
				)
				err := ctx.registry.CancelSingleHtlc(
					ref, getCircuitKey(1),
					invpkg.ResultMppTimeout,
				)
				require.NoError(t, err)
			},
		},
		{
			name: "other path",
			after: func(t *testing.T, ctx *testContext,
				hash lntypes.Hash, pathID chainhash.Hash) {

				payload := bolt12Payload(
					otherPathID(pathID), testInvoiceAmount,
				)
				res, err := ctx.registry.NotifyExitHopHtlc(
					hash, testInvoiceAmount/2,
					testHtlcExpiry, testCurrentHeight,
					getCircuitKey(3), nil, nil, payload,
				)
				require.NoError(t, err)
				checkFailResolution(
					t, res, invpkg.ResultInvoiceNotFound,
				)
			},
		},
		{
			name: "second cancel",
			after: func(t *testing.T, ctx *testContext,
				hash lntypes.Hash, _ chainhash.Hash) {

				require.NoError(t, ctx.registry.CancelInvoice(
					t.Context(), hash,
				))
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			// The registry under test uses the store of base
			// through lostAckDB, so each write of a row commits
			// and returns an error.
			base, reconstructor, preimage, pathID :=
				newBolt12RegistryContext(t)
			cfg := defaultRegistryConfig()
			cfg.Bolt12Reconstructor = reconstructor
			ctx := newTestContext(
				t, &cfg, func(*testing.T) (invpkg.InvoiceDB,
					*clock.TestClock) {

					return &lostAckDB{
						InvoiceDB: base.idb,
					}, base.clock
				},
			)
			hash := preimage.Hash()

			// The link gives part 1 to the registry, which holds
			// it in a memory set.
			resolution, hodlChan := notifyBolt12Shard(
				t, ctx, preimage, pathID, 1,
			)
			require.Nil(t, resolution)

			// The operator cancels the invoice. The canceled row
			// commits, but the registry gets an error and keeps
			// the memory set.
			err := ctx.registry.CancelInvoice(t.Context(), hash)
			require.ErrorIs(t, err, errAddInvoice)
			requireHeld(t, hodlChan)

			stored, err := base.idb.LookupInvoice(
				t.Context(), invpkg.InvoiceRefByHash(hash),
			)
			require.NoError(t, err)
			require.Equal(t, invpkg.ContractCanceled, stored.State)

			// The next update for the hash finds the canceled row
			// and fails the held part.
			test.after(t, ctx, hash, pathID)
			checkFailResolution(
				t, receiveResolution(t, hodlChan),
				invpkg.ResultCanceled,
			)

			// Part 2 finds the canceled row and fails.
			resolution, _ = notifyBolt12Shard(
				t, ctx, preimage, pathID, 2,
			)
			checkFailResolution(
				t, resolution, invpkg.ResultInvoiceNotOpen,
			)
		})
	}
}

// hashLookupFaultDB fails the lookups by payment hash alone while fail is set.
type hashLookupFaultDB struct {
	invpkg.InvoiceDB

	fail atomic.Bool
}

// errHashLookup is the error of a lookup that hashLookupFaultDB fails.
var errHashLookup = errors.New("lookup by hash failed")

// LookupInvoice fails a lookup without a payment address while fail is set.
func (f *hashLookupFaultDB) LookupInvoice(ctx context.Context,
	ref invpkg.InvoiceRef) (invpkg.Invoice, error) {

	if f.fail.Load() && ref.PayAddr() == nil {
		return invpkg.Invoice{}, errHashLookup
	}

	return f.InvoiceDB.LookupInvoice(ctx, ref)
}

// TestBolt12OtherPathLookupFaultKeepsSet verifies that a memory set stays when
// an HTLC does not match the row under its hash and the registry cannot read
// whose row it is. The next update that reads the row decides.
func TestBolt12OtherPathLookupFaultKeepsSet(t *testing.T) {
	t.Parallel()

	base, reconstructor, preimage, pathID := newBolt12RegistryContext(t)
	db := &hashLookupFaultDB{InvoiceDB: &lostAckDB{InvoiceDB: base.idb}}
	cfg := defaultRegistryConfig()
	cfg.Bolt12Reconstructor = reconstructor
	ctx := newTestContext(
		t, &cfg, func(*testing.T) (invpkg.InvoiceDB, *clock.TestClock) {
			return db, base.clock
		},
	)
	hash := preimage.Hash()

	// The canceled row of the set commits, but the registry gets an error
	// and keeps the memory set.
	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)
	err := ctx.registry.CancelInvoice(t.Context(), hash)
	require.ErrorIs(t, err, errAddInvoice)

	// An HTLC with another payment address fails. The registry cannot read
	// the row by hash, so part 1 stays held.
	db.fail.Store(true)
	resolution, _ = notifyBolt12Shard(
		t, ctx, preimage, otherPathID(pathID), 2,
	)
	checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)
	requireHeld(t, hodlChan)

	// With the store back, the next such HTLC finds the canceled row of
	// the set, and part 1 fails as canceled.
	db.fail.Store(false)
	resolution, _ = notifyBolt12Shard(
		t, ctx, preimage, otherPathID(pathID), 3,
	)
	checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)
	checkFailResolution(
		t, receiveResolution(t, hodlChan), invpkg.ResultCanceled,
	)
}
