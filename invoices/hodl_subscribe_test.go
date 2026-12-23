package invoices_test

import (
	"context"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/clock"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
)

// replayHeldHtlcWithTimer replays a held HTLC as a link does after a restart:
// the link drops its subscriptions and sends the HTLC again with a new
// channel. The MPP timer of the HTLC, armed by the first call, fires between
// the read of the HTLC and the subscription of the new channel. The link must
// learn the fail exactly once, either as the result of the call or on its
// channel.
func replayHeldHtlcWithTimer(t *testing.T, ctx *testContext,
	oldChan chan interface{}, ref invpkg.InvoiceRef,
	notify func(hodlChan chan interface{}) (invpkg.HtlcResolution,
		error)) {

	t.Helper()

	ctx.registry.HodlUnsubscribeAll(oldChan)

	var fired bool
	ctx.registry.SetBeforeHodlSubscribe(func(key invpkg.CircuitKey) {
		if fired {
			return
		}
		fired = true

		require.NoError(t, ctx.registry.CancelSingleHtlc(
			ref, key, invpkg.ResultMppTimeout,
		))
	})

	newChan := make(chan interface{}, 1)
	resolution, err := notify(newChan)
	require.NoError(t, err)
	require.True(t, fired)

	// The fail reaches the link once.
	if resolution == nil {
		resolution = receiveResolution(t, newChan)
	}
	requireHeld(t, newChan)
	requireHeld(t, oldChan)

	res := checkFailResolution(t, resolution, invpkg.ResultMppTimeout)
	require.Equal(t, testCurrentHeight, res.AcceptHeight)
}

// testReplayCanceledBeforeSubscribe verifies that the fail of a held HTLC of
// an invoice row reaches the link when the MPP timer cancels the HTLC while
// a replay of the HTLC is between its read and its subscription.
func testReplayCanceledBeforeSubscribe(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()
	defer timeout()()

	ctx := newTestContext(t, nil, makeDB)

	invoice := newInvoice(t, false, false)
	_, err := ctx.registry.AddInvoice(
		t.Context(), invoice, testInvoicePaymentHash,
	)
	require.NoError(t, err)

	key := getCircuitKey(10)
	payload := &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, [32]byte{}),
	}
	notify := func(hodlChan chan interface{}) (invpkg.HtlcResolution,
		error) {

		return ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, invoice.Terms.Value/2,
			testHtlcExpiry, testCurrentHeight, key, hodlChan, nil,
			payload,
		)
	}

	oldChan := make(chan interface{}, 1)
	resolution, err := notify(oldChan)
	require.NoError(t, err)
	require.Nil(t, resolution)

	ref := invpkg.InvoiceRefByHash(testInvoicePaymentHash)
	replayHeldHtlcWithTimer(t, ctx, oldChan, ref, notify)

	stored, err := ctx.registry.LookupInvoice(
		t.Context(), testInvoicePaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, invpkg.HtlcStateCanceled, stored.Htlcs[key].State)
}

// TestBolt12ReplayCanceledBeforeSubscribe verifies that the fail of an HTLC
// held in a BOLT 12 memory set reaches the link when the MPP timer cancels
// the HTLC while a replay of the HTLC is between its read and its
// subscription.
func TestBolt12ReplayCanceledBeforeSubscribe(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)
	hash := preimage.Hash()

	resolution, oldChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	notify := func(hodlChan chan interface{}) (invpkg.HtlcResolution,
		error) {

		return ctx.registry.NotifyExitHopHtlc(
			hash, testInvoiceAmount/2, testHtlcExpiry,
			testCurrentHeight, getCircuitKey(1), hodlChan, nil,
			bolt12Payload(pathID, testInvoiceAmount),
		)
	}
	replayHeldHtlcWithTimer(
		t, ctx, oldChan, invpkg.InvoiceRefByHashAndAddr(hash, pathID),
		notify,
	)

	// The canceled part was the only one, so the set went.
	require.False(t, ctx.registry.HasBolt12Set(hash))
	requireNoInvoice(t, ctx, hash)
}

// lookupHookDB runs a hook before each invoice lookup.
type lookupHookDB struct {
	invpkg.InvoiceDB

	beforeLookup func()
}

// LookupInvoice runs the hook, if one is set, and then looks up the invoice.
func (l *lookupHookDB) LookupInvoice(ctx context.Context,
	ref invpkg.InvoiceRef) (invpkg.Invoice, error) {

	if l.beforeLookup != nil {
		l.beforeLookup()
	}

	return l.InvoiceDB.LookupInvoice(ctx, ref)
}

// TestBolt12ReplayAfterSetGoneSkipsOldFail verifies that a replay of an HTLC
// holds the HTLC in a new memory set when the MPP timer cancels it, and with it
// the old set, after the replay started and before it reads the hash. The fail
// of the timer is for the old acceptance. The link must not learn it: the new
// set counts the HTLC and settles it with the next part.
func TestBolt12ReplayAfterSetGoneSkipsOldFail(t *testing.T) {
	t.Parallel()

	base, reconstructor, preimage, pathID := newBolt12RegistryContext(t)
	cfg := defaultRegistryConfig()
	cfg.Bolt12Reconstructor = reconstructor
	db := &lookupHookDB{InvoiceDB: base.idb}
	ctx := newTestContext(
		t, &cfg, func(*testing.T) (invpkg.InvoiceDB, *clock.TestClock) {
			return db, base.clock
		},
	)
	hash := preimage.Hash()
	key := getCircuitKey(1)

	resolution, oldChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	// The link restarts, and the MPP timer cancels the only part when the
	// replay below is about to read the hash.
	ctx.registry.HodlUnsubscribeAll(oldChan)

	var fired bool
	db.beforeLookup = func() {
		if fired {
			return
		}
		fired = true

		require.NoError(t, ctx.registry.CancelSingleHtlc(
			invpkg.InvoiceRefByHashAndAddr(hash, pathID), key,
			invpkg.ResultMppTimeout,
		))
		require.False(t, ctx.registry.HasBolt12Set(hash))
	}

	resolution, newChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.True(t, fired)
	require.Nil(t, resolution)
	require.True(t, ctx.registry.HasBolt12Set(hash))
	requireHeld(t, newChan)

	// The second part completes the new set, which settles both.
	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkSettleResolution(t, resolution, preimage)
	checkSettleResolution(t, receiveResolution(t, newChan), preimage)
	requireHeld(t, oldChan)
}

// TestBolt12SetGoneAfterFailSent verifies that a memory set only goes after the
// fail of its last HTLC was sent. A replay of the HTLC that found no set would
// add the HTLC to a new set. If the fail came after the replay subscribed, the
// link would fail back an HTLC that the new set counts, and the next part would
// settle the set with it.
func TestBolt12SetGoneAfterFailSent(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)
	hash := preimage.Hash()
	key := getCircuitKey(1)

	// The channel has no buffer, so the fail is only sent once the test
	// reads it.
	hodlChan := make(chan interface{})
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		hash, testInvoiceAmount/2, testHtlcExpiry, testCurrentHeight,
		key, hodlChan, nil, bolt12Payload(pathID, testInvoiceAmount),
	)
	require.NoError(t, err)
	require.Nil(t, resolution)

	// The MPP timer cancels the only part.
	canceled := make(chan error, 1)
	go func() {
		canceled <- ctx.registry.CancelSingleHtlc(
			invpkg.InvoiceRefByHashAndAddr(hash, pathID), key,
			invpkg.ResultMppTimeout,
		)
	}()

	gone := make(chan struct{})
	go func() {
		defer close(gone)

		for ctx.registry.HasBolt12Set(hash) {
			time.Sleep(time.Millisecond)
		}
	}()

	select {
	case <-gone:
		t.Error("the set went before its fail was sent")
	case <-time.After(200 * time.Millisecond):
	}

	checkFailResolution(
		t, receiveResolution(t, hodlChan), invpkg.ResultMppTimeout,
	)
	require.NoError(t, <-canceled)

	select {
	case <-gone:
	case <-time.After(testTimeout):
		t.Fatal("the set did not go")
	}
}

// TestBolt12CanceledBeforeFirstSubscribe verifies that the link learns the fail
// of an HTLC that a timer of an earlier acceptance cancels after the HTLC was
// added to a new memory set and before the link is subscribed.
func TestBolt12CanceledBeforeFirstSubscribe(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)
	hash := preimage.Hash()

	ctx.registry.SetBeforeHodlSubscribe(func(key invpkg.CircuitKey) {
		require.NoError(t, ctx.registry.CancelSingleHtlc(
			invpkg.InvoiceRefByHashAndAddr(hash, pathID), key,
			invpkg.ResultMppTimeout,
		))
	})

	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.False(t, ctx.registry.HasBolt12Set(hash))
	checkFailResolution(t, resolution, invpkg.ResultMppTimeout)
	requireHeld(t, hodlChan)
}
