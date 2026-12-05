//go:build test_db_postgres || test_db_sqlite || test_native_sql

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

		store := invpkg.NewSQLStore(
			executor, testClock, invpkg.WithBolt12(),
		)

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
// a BOLT 12 invoice: the next Open event is the one of a BOLT 11 invoice that
// the test adds now.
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
// channel.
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

// requirePendingSettleRow checks that the store has the invoice of the hash
// in PendingSettle with the given HTLCs in PendingSettle.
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

	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)
	requireNoInvoice(t, ctx, preimage.Hash())

	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkSettleResolution(t, resolution, preimage)
	checkSettleResolution(t, receiveResolution(t, hodlChan), preimage)

	requirePendingSettleRow(t, ctx, preimage.Hash(), 1, 2)
}

// TestBolt12RefusesShardAfterOfferDisabled verifies that a later part is
// refused when the offer is disabled after the first part arrived. No part
// settles, so the payment of the disabled offer never completes.
func TestBolt12RefusesShardAfterOfferDisabled(t *testing.T) {
	t.Parallel()

	ctx, reconstructor, preimage, pathID := newBolt12RegistryContext(t)

	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	reconstructor.disabled.Store(true)

	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)

	requireHeld(t, hodlChan)
	requireNoInvoice(t, ctx, preimage.Hash())
}

// TestBolt12SettlesInvoiceWithoutOffer verifies that an invoice that answers
// an invoice request without an offer settles from its row. Such an invoice is
// stored when it is created, so it never goes through the reconstructor.
func TestBolt12SettlesInvoiceWithoutOffer(t *testing.T) {
	t.Parallel()

	ctx, reconstructor, preimage, pathID := newBolt12RegistryContext(t)

	// The reconstructor refuses every invoice, so a settled payment
	// proves that the rebuild did not run.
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

	resolution, _ := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	select {
	case invoice := <-subscription.NewInvoices:
		t.Fatalf("unexpected Open event: %v", invoice)

	default:
	}

	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkSettleResolution(t, resolution, preimage)

	stored, err := ctx.registry.LookupInvoice(
		t.Context(), preimage.Hash(),
	)
	require.NoError(t, err)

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

	settled := receiveEvent(t, subscription.SettledInvoices)
	require.True(t, settled.IsBolt12)
	require.Equal(t, invpkg.ContractSettled, settled.State)
	require.Equal(t, stored.AddIndex, settled.AddIndex)
	require.NotZero(t, settled.SettleIndex)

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

	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	ctx.clock.SetTime(testTime.Add(30 * time.Second))
	checkFailResolution(
		t, receiveResolution(t, hodlChan), invpkg.ResultMppTimeout,
	)

	requireNoInvoice(t, ctx, preimage.Hash())
	requireNoBolt12OpenEvent(t, ctx, subscription)

	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	require.Nil(t, resolution)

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

	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	interceptor.On("Intercept", mock.Anything, mock.Anything).Return(
		nil, invpkg.HtlcModifyResponse{CancelSet: true},
	)

	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkFailResolution(t, resolution, invpkg.ExternalValidationFailed)
	checkFailResolution(
		t, receiveResolution(t, hodlChan),
		invpkg.ExternalValidationFailed,
	)

	requireNoInvoice(t, ctx, preimage.Hash())
}

// TestBolt12InterceptorSeesMemorySet verifies that the HTLC interceptor gets
// the held HTLCs of a memory set with a later part.
func TestBolt12InterceptorSeesMemorySet(t *testing.T) {
	t.Parallel()

	interceptor := &invpkg.MockHtlcModifier{}
	ctx, _, preimage, pathID := newBolt12RegistryContext(
		t, func(cfg *invpkg.RegistryConfig) {
			cfg.HtlcInterceptor = interceptor
		},
	)

	var requests []invpkg.HtlcModifyRequest
	interceptor.On("Intercept", mock.Anything, mock.Anything).Run(
		func(args mock.Arguments) {
			req := args.Get(0).(invpkg.HtlcModifyRequest)
			requests = append(requests, req)
		},
	).Return(nil, invpkg.HtlcModifyResponse{})

	resolution, _ := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkSettleResolution(t, resolution, preimage)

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

	base, reconstructor, preimage, pathID := newBolt12RegistryContext(t)
	cfg := defaultRegistryConfig()
	cfg.Bolt12Reconstructor = reconstructor
	ctx := newTestContext(
		t, &cfg, func(*testing.T) (invpkg.InvoiceDB, *clock.TestClock) {
			return &failingAddDB{InvoiceDB: base.idb}, base.clock
		},
	)

	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	_, err := ctx.registry.NotifyExitHopHtlc(
		preimage.Hash(), testInvoiceAmount/2, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(2), nil, nil,
		bolt12Payload(pathID, testInvoiceAmount),
	)
	require.ErrorIs(t, err, errAddInvoice)

	requireHeld(t, hodlChan)
	requireNoInvoice(t, ctx, preimage.Hash())
}

// TestBolt12RefusesHtlcWithoutPathID verifies that a memory set refuses a
// plain HTLC that does not pay through its blinded path, even when the HTLC
// pays the whole amount.
func TestBolt12RefusesHtlcWithoutPathID(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)

	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	resolution, err := ctx.registry.NotifyExitHopHtlc(
		preimage.Hash(), testInvoiceAmount, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(2), nil, nil, &mockPayload{},
	)
	require.NoError(t, err)
	checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)

	requireHeld(t, hodlChan)
	requireNoInvoice(t, ctx, preimage.Hash())
}

// TestBolt12RestartDuringAccumulation verifies that a restart loses the
// memory set, and that the replay of the held part rebuilds it. The replay
// gets a hodl channel, and the next part settles both.
func TestBolt12RestartDuringAccumulation(t *testing.T) {
	t.Parallel()

	ctx, reconstructor, preimage, pathID := newBolt12RegistryContext(t)

	resolution, _ := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	ctx = restartBolt12Registry(t, ctx, reconstructor)

	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)
	requireNoInvoice(t, ctx, preimage.Hash())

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

	resolution, _ := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkSettleResolution(t, resolution, preimage)

	// The reconstructor refuses every invoice, so a settle proves that
	// the replay used the row.
	reconstructor.disabled.Store(true)
	ctx = restartBolt12Registry(t, ctx, reconstructor)

	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	settle := checkSettleResolution(t, resolution, preimage)
	require.Equal(t, invpkg.ResultReplayToSettled, settle.Outcome)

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
			change: func(_ *testContext, r *fakeReconstructor) {
				r.disabled.Store(true)
			},
		},
		{
			name: "expired invoice",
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

			resolution, _ := notifyBolt12Shard(
				t, ctx, preimage, pathID, 1,
			)
			require.Nil(t, resolution)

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

			resolution, hodlChan := notifyBolt12Shard(
				t, ctx, preimage, pathID, 1,
			)
			require.Nil(t, resolution)

			test.refuse(ctx, reconstructor)

			resolution, replayChan := notifyBolt12Shard(
				t, ctx, preimage, pathID, 1,
			)
			require.Nil(t, resolution)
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

	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	require.NoError(t, ctx.registry.CancelInvoice(t.Context(), hash))
	checkFailResolution(
		t, receiveResolution(t, hodlChan), invpkg.ResultCanceled,
	)

	stored, err := ctx.registry.LookupInvoice(t.Context(), hash)
	require.NoError(t, err)
	require.True(t, stored.IsBolt12)
	require.Equal(t, invpkg.ContractCanceled, stored.State)
	require.Len(t, stored.Htlcs, 1)
	htlc := stored.Htlcs[getCircuitKey(1)]
	require.NotNil(t, htlc)
	require.Equal(t, invpkg.HtlcStateCanceled, htlc.State)

	opened := receiveEvent(t, subscription.NewInvoices)
	require.True(t, opened.IsBolt12)
	require.Equal(t, stored.AddIndex, opened.AddIndex)

	singleOpen := receiveEvent(t, single.Updates)
	require.Equal(t, invpkg.ContractOpen, singleOpen.State)
	require.Equal(t, stored.AddIndex, singleOpen.AddIndex)

	canceled := receiveEvent(t, single.Updates)
	require.Equal(t, invpkg.ContractCanceled, canceled.State)
	require.Equal(t, stored.AddIndex, canceled.AddIndex)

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
