package invoices_test

import (
	"testing"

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

// TestBolt12ReplayAfterSetGoneSkipsOldFail verifies that a replay of an HTLC
// whose memory set went holds the HTLC in the new set, when the fail of the
// MPP timer that canceled it in the old set comes during the replay. The
// timer's update deleted the old set before the replay read the hash, so
// that fail is for an acceptance the replay did not see. The link must not
// learn it: the new set counts the HTLC and settles it with the next part.
func TestBolt12ReplayAfterSetGoneSkipsOldFail(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)
	hash := preimage.Hash()
	key := getCircuitKey(1)

	resolution, oldChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	// The link restarts, and the MPP timer cancels the only part, which
	// deletes the set. Its fail is sent later, during the replay below.
	ctx.registry.HodlUnsubscribeAll(oldChan)
	ref := invpkg.InvoiceRefByHashAndAddr(hash, pathID)
	require.NoError(t, ctx.registry.CancelSingleHtlc(
		ref, key, invpkg.ResultMppTimeout,
	))
	require.False(t, ctx.registry.HasBolt12Set(hash))

	var fired bool
	ctx.registry.SetBeforeHodlSubscribe(func(k invpkg.CircuitKey) {
		if fired || k != key {
			return
		}
		fired = true

		ctx.registry.NotifyHodlSubscribers(invpkg.NewFailResolution(
			key, testCurrentHeight, invpkg.ResultMppTimeout,
		))
	})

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
