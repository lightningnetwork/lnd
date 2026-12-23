package invoices_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/clock"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// branchDB wraps an invoice store with two switches that make the rarely
// taken branches of the BOLT 12 set update reachable. The first hides the
// rows that a lookup by hash and payment address would find, so that the
// registry's first lookup misses and only the lookup by hash inside the set
// update sees the row. The second makes AddInvoice fail with a fixed error
// without writing.
type branchDB struct {
	invpkg.InvoiceDB

	hideAddrLookups atomic.Bool
	addErr          atomic.Pointer[error]
}

// LookupInvoice misses for references with a payment address while
// hideAddrLookups is set.
func (b *branchDB) LookupInvoice(ctx context.Context,
	ref invpkg.InvoiceRef) (invpkg.Invoice, error) {

	if b.hideAddrLookups.Load() && ref.PayAddr() != nil {
		return invpkg.Invoice{}, invpkg.ErrInvoiceNotFound
	}

	return b.InvoiceDB.LookupInvoice(ctx, ref)
}

// AddInvoice returns the configured error, when set, and writes nothing.
func (b *branchDB) AddInvoice(ctx context.Context, invoice *invpkg.Invoice,
	hash lntypes.Hash) (uint64, error) {

	if err := b.addErr.Load(); err != nil {
		return 0, *err
	}

	return b.InvoiceDB.AddInvoice(ctx, invoice, hash)
}

// newBranchContext returns a registry over a branchDB.
func newBranchContext(t *testing.T) (*testContext, *branchDB, lntypes.Preimage,
	chainhash.Hash) {

	t.Helper()

	base, reconstructor, preimage, pathID := newBolt12RegistryContext(t)
	cfg := defaultRegistryConfig()
	cfg.Bolt12Reconstructor = reconstructor
	db := &branchDB{InvoiceDB: base.idb}
	ctx := newTestContext(
		t, &cfg, func(*testing.T) (invpkg.InvoiceDB, *clock.TestClock) {
			return db, base.clock
		},
	)

	return ctx, db, preimage, pathID
}

// TestBolt12SetRowOfOtherInvoiceInUpdate verifies the branch of the set update
// that finds a row of another invoice under the hash of an open set, when the
// earlier lookup of the registry missed. The set goes, the held part fails with
// the invoice-not-found result, the arriving part fails the same way without a
// link error, and the foreign row is not changed.
func TestBolt12SetRowOfOtherInvoiceInUpdate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string

		// sameAddr gives the row of the other invoice the payment
		// address of the set, so that only the BOLT 12 flag tells it
		// from the row of the set.
		sameAddr bool
	}{
		{name: "other address"},
		{name: "same address", sameAddr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx, db, preimage, pathID := newBranchContext(t)
			hash := preimage.Hash()

			resolution, hodlChan := notifyBolt12Shard(
				t, ctx, preimage, pathID, 1,
			)
			require.Nil(t, resolution)
			require.True(t, ctx.registry.HasBolt12Set(hash))

			foreign := newInvoice(t, true, false)
			foreign.Terms.PaymentPreimage = nil
			foreign.Terms.PaymentAddr = [32]byte{0xdd}
			if test.sameAddr {
				foreign.Terms.PaymentAddr = pathID
			}
			_, err := ctx.idb.AddInvoice(t.Context(), foreign, hash)
			require.NoError(t, err)
			db.hideAddrLookups.Store(true)

			// Part 2 fails without an error for the link.
			resolution, _ = notifyBolt12Shard(
				t, ctx, preimage, pathID, 2,
			)
			checkFailResolution(
				t, resolution, invpkg.ResultInvoiceNotFound,
			)

			// The held part fails too, and the set is gone.
			checkFailResolution(
				t, receiveResolution(t, hodlChan),
				invpkg.ResultInvoiceNotFound,
			)
			require.False(t, ctx.registry.HasBolt12Set(hash))

			// The row of the other invoice has no HTLC.
			db.hideAddrLookups.Store(false)
			row, err := ctx.idb.LookupInvoice(
				t.Context(), invpkg.InvoiceRefByHash(hash),
			)
			require.NoError(t, err)
			require.False(t, row.IsBolt12)
			require.Empty(t, row.Htlcs)
		})
	}
}

// TestBolt12SetWriteRefusedByStore verifies the branch of the set update where
// the write of the complete set fails because another invoice holds the hash
// or the payment address. The set goes, both parts fail with the
// invoice-not-found result, and the link gets no error.
func TestBolt12SetWriteRefusedByStore(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  error
	}{
		{name: "duplicate hash", err: invpkg.ErrDuplicateInvoice},
		{name: "duplicate address", err: invpkg.ErrDuplicatePayAddr},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx, db, preimage, pathID := newBranchContext(t)
			hash := preimage.Hash()

			resolution, hodlChan := notifyBolt12Shard(
				t, ctx, preimage, pathID, 1,
			)
			require.Nil(t, resolution)

			err := test.err
			db.addErr.Store(&err)

			// Part 2 completes the set, and the write is refused.
			resolution, _ = notifyBolt12Shard(
				t, ctx, preimage, pathID, 2,
			)
			checkFailResolution(
				t, resolution, invpkg.ResultInvoiceNotFound,
			)
			checkFailResolution(
				t, receiveResolution(t, hodlChan),
				invpkg.ResultInvoiceNotFound,
			)
			require.False(t, ctx.registry.HasBolt12Set(hash))
			requireNoInvoice(t, ctx, hash)
		})
	}
}

// TestBolt12SetWriteOtherErrorKeepsSet verifies that an error of the store
// that is not a refusal reaches the link and leaves the set in place with its
// held part.
func TestBolt12SetWriteOtherErrorKeepsSet(t *testing.T) {
	t.Parallel()

	ctx, db, preimage, pathID := newBranchContext(t)
	hash := preimage.Hash()

	resolution, hodlChan := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	err := errors.New("store down")
	db.addErr.Store(&err)

	_, notifyErr := ctx.registry.NotifyExitHopHtlc(
		hash, testInvoiceAmount/2, testHtlcExpiry, testCurrentHeight,
		getCircuitKey(2), nil, nil,
		bolt12Payload(pathID, testInvoiceAmount),
	)
	require.ErrorContains(t, notifyErr, "store down")
	require.True(t, ctx.registry.HasBolt12Set(hash))
	requireHeld(t, hodlChan)
}

// TestBolt12SetGoneAfterRowWrite verifies that the memory set goes once the
// completing part wrote the row.
func TestBolt12SetGoneAfterRowWrite(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)
	hash := preimage.Hash()

	resolution, _ := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)
	require.True(t, ctx.registry.HasBolt12Set(hash))
	require.Equal(t, 1, ctx.registry.Bolt12SetCount())

	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkSettleResolution(t, resolution, preimage)
	require.False(t, ctx.registry.HasBolt12Set(hash))
	require.Zero(t, ctx.registry.Bolt12SetCount())
}

// TestBolt12SetGoneAfterForeignRow verifies that the registry drops the memory
// set once it sees a row of another invoice under the hash.
func TestBolt12SetGoneAfterForeignRow(t *testing.T) {
	t.Parallel()

	ctx, _, preimage, pathID := newBolt12RegistryContext(t)
	hash := preimage.Hash()

	resolution, _ := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	foreign := newInvoice(t, true, false)
	foreign.Terms.PaymentPreimage = nil
	foreign.Terms.PaymentAddr = [32]byte{0xdd}
	_, err := ctx.idb.AddInvoice(t.Context(), foreign, hash)
	require.NoError(t, err)

	resolution, _ = notifyBolt12Shard(t, ctx, preimage, pathID, 2)
	checkFailResolution(t, resolution, invpkg.ResultInvoiceNotFound)
	require.False(t, ctx.registry.HasBolt12Set(hash))
}

// TestBolt12SetGoneAfterLostAckRow verifies that after a lost commit ack the
// next update that finds the row of the set drops the memory set.
func TestBolt12SetGoneAfterLostAckRow(t *testing.T) {
	t.Parallel()

	base, reconstructor, preimage, pathID := newBolt12RegistryContext(t)
	cfg := defaultRegistryConfig()
	cfg.Bolt12Reconstructor = reconstructor
	ctx := newTestContext(
		t, &cfg, func(*testing.T) (invpkg.InvoiceDB, *clock.TestClock) {
			return &lostAckDB{InvoiceDB: base.idb}, base.clock
		},
	)
	hash := preimage.Hash()

	resolution, _ := notifyBolt12Shard(t, ctx, preimage, pathID, 1)
	require.Nil(t, resolution)

	// Part 2 writes the row and loses the ack, so the set stays.
	payload := bolt12Payload(pathID, testInvoiceAmount)
	_, err := ctx.registry.NotifyExitHopHtlc(
		hash, testInvoiceAmount/2, testHtlcExpiry, testCurrentHeight,
		getCircuitKey(2), nil, nil, payload,
	)
	require.ErrorIs(t, err, errAddInvoice)
	require.True(t, ctx.registry.HasBolt12Set(hash))

	// The MPP timer of part 1 runs an update for the hash. It finds the
	// row of the set and drops the memory set.
	ref := invpkg.InvoiceRefByHashAndAddr(hash, pathID)
	require.NoError(t, ctx.registry.CancelSingleHtlc(
		ref, getCircuitKey(1), invpkg.ResultMppTimeout,
	))
	require.False(t, ctx.registry.HasBolt12Set(hash))
}

// TestBolt12SetHeldFailsCarryAcceptHeight verifies that the fail resolution of
// a held part of a memory set that goes carries the height at which the part
// was accepted, and not the height of the part that made the set go. The link
// passes the accept height on with the fail.
func TestBolt12SetHeldFailsCarryAcceptHeight(t *testing.T) {
	t.Parallel()

	const (
		acceptHeight = int32(100)
		laterHeight  = int32(150)
		expiry       = uint32(1000)
	)

	tests := []struct {
		name string

		// prepare makes the update of part 2 drop the set.
		prepare func(t *testing.T, ctx *testContext, db *branchDB,
			hash lntypes.Hash)

		result invpkg.FailResolutionResult
	}{
		{
			name: "write refused",
			prepare: func(_ *testing.T, _ *testContext,
				db *branchDB, _ lntypes.Hash) {

				err := invpkg.ErrDuplicateInvoice
				db.addErr.Store(&err)
			},
			result: invpkg.ResultInvoiceNotFound,
		},
		{
			name: "row of other invoice",
			prepare: func(t *testing.T, ctx *testContext,
				_ *branchDB, hash lntypes.Hash) {

				foreign := newInvoice(t, true, false)
				foreign.Terms.PaymentPreimage = nil
				foreign.Terms.PaymentAddr = [32]byte{0xdd}
				_, err := ctx.idb.AddInvoice(
					t.Context(), foreign, hash,
				)
				require.NoError(t, err)
			},
			result: invpkg.ResultInvoiceNotFound,
		},
		{
			name: "row of other invoice in update",
			prepare: func(t *testing.T, ctx *testContext,
				db *branchDB, hash lntypes.Hash) {

				foreign := newInvoice(t, true, false)
				foreign.Terms.PaymentPreimage = nil
				foreign.Terms.PaymentAddr = [32]byte{0xdd}
				_, err := ctx.idb.AddInvoice(
					t.Context(), foreign, hash,
				)
				require.NoError(t, err)
				db.hideAddrLookups.Store(true)
			},
			result: invpkg.ResultInvoiceNotFound,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			ctx, db, preimage, pathID := newBranchContext(t)
			hash := preimage.Hash()
			payload := bolt12Payload(pathID, testInvoiceAmount)

			hodlChan := make(chan interface{}, 1)
			resolution, err := ctx.registry.NotifyExitHopHtlc(
				hash, testInvoiceAmount/2, expiry,
				acceptHeight, getCircuitKey(1), hodlChan, nil,
				payload,
			)
			require.NoError(t, err)
			require.Nil(t, resolution)

			test.prepare(t, ctx, db, hash)

			// Part 2 arrives at a later height and makes the set
			// go.
			resolution, err = ctx.registry.NotifyExitHopHtlc(
				hash, testInvoiceAmount/2, expiry, laterHeight,
				getCircuitKey(2), nil, nil, payload,
			)
			require.NoError(t, err)
			checkFailResolution(t, resolution, test.result)

			// The held part fails with the height at which it was
			// accepted.
			held := checkFailResolution(
				t, receiveResolution(t, hodlChan), test.result,
			)
			require.Equal(t, getCircuitKey(1), held.CircuitKey())
			require.Equal(t, acceptHeight, held.AcceptHeight)
			require.False(t, ctx.registry.HasBolt12Set(hash))
		})
	}
}
