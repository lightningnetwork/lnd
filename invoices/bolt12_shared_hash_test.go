package invoices_test

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/amp"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
)

// addSpontaneousAMPRow sends a spontaneous AMP HTLC that uses the payment hash of
// the BOLT 12 invoice and another payment address. The HTLC pays only part of
// its set, so the registry holds it and writes an AMP row under the hash.
func addSpontaneousAMPRow(t *testing.T, ctx *testContext, hash lntypes.Hash,
	htlcID uint64) {

	t.Helper()

	sharer, err := amp.NewSeedSharer()
	require.NoError(t, err)
	child := sharer.Child(0)

	payload := &mockPayload{
		mpp: record.NewMPP(testInvoiceAmount, [32]byte{0xee}),
		amp: record.NewAMP(child.Share, [32]byte{0xef}, 0),
	}
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		hash, testInvoiceAmount/2, testHtlcExpiry, testCurrentHeight,
		getCircuitKey(htlcID), make(chan interface{}, 1), nil, payload,
	)
	require.NoError(t, err)
	require.Nil(t, resolution)

	// A row under the BOLT 12 hash now exists, with the payer's address.
	inv, err := ctx.idb.LookupInvoice(
		t.Context(), invpkg.InvoiceRefByHash(hash),
	)
	require.NoError(t, err)
	require.False(t, inv.IsBolt12)
}

// notifyBolt12ShardErr sends one BOLT 12 shard and returns the resolution and
// the error of the registry, without checking the error.
func notifyBolt12ShardErr(t *testing.T, ctx *testContext,
	preimage lntypes.Preimage, pathID chainhash.Hash,
	htlcID uint64) (invpkg.HtlcResolution, chan interface{}, error) {

	t.Helper()

	hodlChan := make(chan interface{}, 1)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		preimage.Hash(), testInvoiceAmount/2, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(htlcID), hodlChan, nil,
		bolt12Payload(pathID, testInvoiceAmount),
	)

	return resolution, hodlChan, err
}

// TestBolt12SharedHashBeforeSet verifies that a row of another invoice under
// the BOLT 12 payment hash fails the BOLT 12 HTLCs.
func TestBolt12SharedHashBeforeSet(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(
		t, func(cfg *invpkg.RegistryConfig) {
			cfg.AcceptAMP = true
		},
	)

	addSpontaneousAMPRow(t, ctx, preimage.Hash(), 100)

	// Each BOLT 12 shard fails with a resolution.
	resolution, _, err := notifyBolt12ShardErr(t, ctx, preimage, pathID, 1)
	require.NoError(t, err)
	checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)

	resolution, _, err = notifyBolt12ShardErr(t, ctx, preimage, pathID, 2)
	require.NoError(t, err)
	checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)
}

// TestBolt12SpontaneousAMPDuringSet verifies that a spontaneous AMP HTLC under the
// payment hash of an open BOLT 12 memory set fails, and that the set then
// completes.
func TestBolt12SpontaneousAMPDuringSet(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(
		t, func(cfg *invpkg.RegistryConfig) {
			cfg.AcceptAMP = true
		},
	)

	// Part 1 is held in a memory set.
	resolution, hodlChan, err := notifyBolt12ShardErr(
		t, ctx, preimage, pathID, 1,
	)
	require.NoError(t, err)
	require.Nil(t, resolution)

	// A spontaneous AMP HTLC under the same hash fails and writes no row.
	sharer, err := amp.NewSeedSharer()
	require.NoError(t, err)
	child := sharer.Child(0)
	resolution, err = ctx.registry.NotifyExitHopHtlc(
		preimage.Hash(), testInvoiceAmount/2, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(100),
		make(chan interface{}, 1), nil, &mockPayload{
			mpp: record.NewMPP(
				testInvoiceAmount, [32]byte{0xee},
			),
			amp: record.NewAMP(child.Share, [32]byte{0xef}, 0),
		},
	)
	require.NoError(t, err)
	checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)
	requireNoInvoice(t, ctx, preimage.Hash())

	// Part 2 completes the set, and both parts settle.
	resolution, _, err = notifyBolt12ShardErr(t, ctx, preimage, pathID, 2)
	require.NoError(t, err)
	checkSettleResolution(t, resolution, preimage)
	checkSettleResolution(t, receiveResolution(t, hodlChan), preimage)
	requirePendingSettleRow(t, ctx, preimage.Hash(), 1, 2)
}

// TestBolt12ForeignRowDuringSetFailsHeldParts verifies that a memory set whose
// hash a row of another invoice takes fails its held parts at once, when the
// next part of the set arrives. The registry refuses spontaneous AMP under the
// hash of a memory set, so the test writes the row to the store directly, as
// a hold invoice added over RPC with the same hash would.
func TestBolt12ForeignRowDuringSetFailsHeldParts(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)

	resolution, hodlChan, err := notifyBolt12ShardErr(
		t, ctx, preimage, pathID, 1,
	)
	require.NoError(t, err)
	require.Nil(t, resolution)

	foreign := newInvoice(t, true, false)
	foreign.Terms.PaymentPreimage = nil
	foreign.Terms.PaymentAddr = [32]byte{0xdd}
	_, err = ctx.idb.AddInvoice(t.Context(), foreign, preimage.Hash())
	require.NoError(t, err)

	// Part 2 fails, and so does the held part 1.
	resolution, _, err = notifyBolt12ShardErr(t, ctx, preimage, pathID, 2)
	require.NoError(t, err)
	checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)
	checkFailResolution(
		t, receiveResolution(t, hodlChan),
		invpkg.ResultInvoiceNotFound,
	)

	// The MPP timer of part 1 fires later and finds nothing to do.
	ctx.clock.SetTime(testTime.Add(30 * time.Second))
	ref := invpkg.InvoiceRefByHashAndAddr(preimage.Hash(), pathID)
	require.NoError(t, ctx.registry.CancelSingleHtlc(
		ref, getCircuitKey(1), invpkg.ResultMppTimeout,
	))
}

// TestBolt12SharedHashSingleHtlc verifies that a single HTLC that pays the whole
// BOLT 12 invoice fails when a row of another invoice holds its payment hash,
// on the first try and on a replay.
func TestBolt12SharedHashSingleHtlc(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(
		t, func(cfg *invpkg.RegistryConfig) {
			cfg.AcceptAMP = true
		},
	)

	addSpontaneousAMPRow(t, ctx, preimage.Hash(), 100)

	for i := 0; i < 2; i++ {
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			preimage.Hash(), testInvoiceAmount, testHtlcExpiry,
			testCurrentHeight, getCircuitKey(1),
			make(chan interface{}, 1), nil,
			bolt12Payload(pathID, testInvoiceAmount),
		)
		require.NoError(t, err)
		checkFailResolution(
			t, resolution, invpkg.ResultInvoiceNotFound,
		)
	}
}

// TestBolt12AddInvoiceRefusesHashOfSet verifies that the registry refuses to
// add an invoice under the payment hash of an open memory set, so the set
// keeps its parts and completes. A cancel by that hash then still reaches the
// set.
func TestBolt12AddInvoiceRefusesHashOfSet(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)
	hash := preimage.Hash()

	resolution, hodlChan, err := notifyBolt12ShardErr(
		t, ctx, preimage, pathID, 1,
	)
	require.NoError(t, err)
	require.Nil(t, resolution)

	// A hold invoice under the hash of the set is refused.
	hold := newInvoice(t, true, false)
	hold.Terms.PaymentPreimage = nil
	hold.Terms.PaymentAddr = [32]byte{0xdd}
	_, err = ctx.registry.AddInvoice(t.Context(), hold, hash)
	require.ErrorIs(t, err, invpkg.ErrDuplicateInvoice)
	requireHeld(t, hodlChan)

	// Part 2 completes the set, and both parts settle.
	resolution, _, err = notifyBolt12ShardErr(t, ctx, preimage, pathID, 2)
	require.NoError(t, err)
	checkSettleResolution(t, resolution, preimage)
	checkSettleResolution(t, receiveResolution(t, hodlChan), preimage)
	requirePendingSettleRow(t, ctx, hash, 1, 2)
}

// TestBolt12CancelOfSetWithRefusedAdd verifies that after the registry
// refused an invoice under the hash of an open memory set, a cancel by that
// hash cancels the set and fails its held part.
func TestBolt12CancelOfSetWithRefusedAdd(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)
	hash := preimage.Hash()

	resolution, hodlChan, err := notifyBolt12ShardErr(
		t, ctx, preimage, pathID, 1,
	)
	require.NoError(t, err)
	require.Nil(t, resolution)

	hold := newInvoice(t, true, false)
	hold.Terms.PaymentPreimage = nil
	hold.Terms.PaymentAddr = [32]byte{0xdd}
	_, err = ctx.registry.AddInvoice(t.Context(), hold, hash)
	require.ErrorIs(t, err, invpkg.ErrDuplicateInvoice)

	require.NoError(t, ctx.registry.CancelInvoice(t.Context(), hash))
	checkFailResolution(
		t, receiveResolution(t, hodlChan), invpkg.ResultCanceled,
	)
}
