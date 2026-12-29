package invoices_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/amp"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/clock"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
)

// errStoreDown is the store error of an update that was not committed.
var errStoreDown = errors.New("store unavailable")

// expiryInvoice returns an invoice with a payment request. The expiry watcher
// then does not take it for a keysend invoice, which it cancels by time even
// when the invoice is accepted.
func expiryInvoice(t *testing.T, hodl bool) *invpkg.Invoice {
	t.Helper()

	invoice := newInvoice(t, hodl, false)
	invoice.PaymentRequest = []byte{1, 2, 3}

	return invoice
}

// mineBlock hands a block to the expiry watcher and returns when the watcher
// has taken it.
func mineBlock(ctx *testContext, height uint32) {
	ctx.notifier.blockChan <- &chainntnfs.BlockEpoch{
		Height: int32(height),
	}
}

// waitCanceled moves the clock on by the given step until the invoice is
// canceled in the store.
func waitCanceled(t *testing.T, ctx *testContext, step time.Duration) {
	t.Helper()

	require.Eventually(t, func() bool {
		ctx.clock.SetTime(ctx.clock.Now().Add(step))

		stored, err := ctx.registry.LookupInvoice(
			t.Context(), testInvoicePaymentHash,
		)

		return err == nil && stored.State == invpkg.ContractCanceled
	}, testTimeout, 10*time.Millisecond)
}

// testAcceptLostAckExpires verifies that an accepted hold invoice is canceled
// before its HTLC expires when the store committed the accept but returned an
// error. The link replays the HTLC after such an error.
func testAcceptLostAckExpires(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	ctx, faultDB := newFaultTestContext(t, nil, makeDB)
	_, err := ctx.registry.AddInvoice(
		t.Context(), expiryInvoice(t, true), testInvoicePaymentHash,
	)
	require.NoError(t, err)

	htlc := &heldHtlc{
		key:      getCircuitKey(0),
		hodlChan: make(chan interface{}, 1),
	}
	notify := func() (invpkg.HtlcResolution, error) {
		return ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount,
			testHtlcExpiry, testCurrentHeight, htlc.key,
			htlc.hodlChan, nil, testPayload,
		)
	}

	loseNextUpdateAck(faultDB)
	_, err = notify()
	require.ErrorIs(t, err, errLostAck)
	requireStoredState(
		t, ctx, []*heldHtlc{htlc}, invpkg.ContractAccepted,
		invpkg.HtlcStateAccepted,
	)

	// The registry holds the replayed HTLC.
	resolution, err := notify()
	require.NoError(t, err)
	require.Nil(t, resolution)

	// The watcher takes the second block after a round of its loop with the
	// height of the first one.
	mineBlock(ctx, testHtlcExpiry-1)
	mineBlock(ctx, testHtlcExpiry-1)
	htlc.requireNoResolution(t)

	mineBlock(ctx, testHtlcExpiry)
	checkFailResolution(
		t, receiveResolution(t, htlc.hodlChan), invpkg.ResultCanceled,
	)
}

// testAcceptLostAckExpiresSibling verifies that a held HTLC of an accepted hold
// invoice is failed before it expires when the store committed the accept of
// the last HTLC but returned an error, and no link replays its HTLC.
func testAcceptLostAckExpiresSibling(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	ctx, faultDB := newFaultTestContext(t, nil, makeDB)
	_, err := ctx.registry.AddInvoice(
		t.Context(), expiryInvoice(t, true), testInvoicePaymentHash,
	)
	require.NoError(t, err)

	htlcs := make([]*heldHtlc, 2)
	notify := func(i int) error {
		htlcs[i] = &heldHtlc{
			key:      getCircuitKey(uint64(i)),
			hodlChan: make(chan interface{}, 1),
		}
		_, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount/2,
			testHtlcExpiry, testCurrentHeight, htlcs[i].key,
			htlcs[i].hodlChan, nil, &mockPayload{
				mpp: record.NewMPP(
					testInvoiceAmount, [32]byte{},
				),
			},
		)

		return err
	}

	require.NoError(t, notify(0))
	loseNextUpdateAck(faultDB)
	require.ErrorIs(t, notify(1), errLostAck)
	requireStoredState(
		t, ctx, htlcs, invpkg.ContractAccepted,
		invpkg.HtlcStateAccepted,
	)

	mineBlock(ctx, testHtlcExpiry)
	checkFailResolution(
		t, receiveResolution(t, htlcs[0].hodlChan),
		invpkg.ResultCanceled,
	)
}

// testDuplicateHtlcExpires verifies that an accepted hold invoice is canceled
// at the expiry height of a further HTLC that expires before the one that
// completed the payment. A payment without an MPP record can add such an HTLC.
func testDuplicateHtlcExpires(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	ctx := newTestContext(t, nil, makeDB)
	_, err := ctx.registry.AddInvoice(
		t.Context(), expiryInvoice(t, true), testInvoicePaymentHash,
	)
	require.NoError(t, err)

	// The second HTLC reaches the invoice when it is already accepted.
	expiries := []uint32{testHtlcExpiry + 10, testHtlcExpiry}
	htlcs := make([]*heldHtlc, len(expiries))
	for i, expiry := range expiries {
		htlcs[i] = &heldHtlc{
			key:      getCircuitKey(uint64(i)),
			hodlChan: make(chan interface{}, 1),
		}
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount, expiry,
			testCurrentHeight, htlcs[i].key, htlcs[i].hodlChan, nil,
			testPayload,
		)
		require.NoError(t, err)
		require.Nil(t, resolution)
		requireStoredState(
			t, ctx, htlcs[:i+1], invpkg.ContractAccepted,
			invpkg.HtlcStateAccepted,
		)
	}

	// The watcher takes the second block after a round of its loop with the
	// height of the first one.
	mineBlock(ctx, testHtlcExpiry-1)
	mineBlock(ctx, testHtlcExpiry-1)
	for _, htlc := range htlcs {
		htlc.requireNoResolution(t)
	}

	// The invoice is canceled as a whole at the earlier expiry.
	mineBlock(ctx, testHtlcExpiry)
	for _, htlc := range htlcs {
		checkFailResolution(
			t, receiveResolution(t, htlc.hodlChan),
			invpkg.ResultCanceled,
		)
	}
}

// testExpiryRetriesFailedCancel verifies that the expiry watcher cancels an
// expired invoice when the store recovers from an error, whether or not the
// store committed the first cancel.
func testExpiryRetriesFailedCancel(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	// failUpdate makes the next update fail, with or without its commit.
	// The returned channel is closed when it failed.
	failUpdate := func(db *invoiceDBFaultInjector,
		commit bool) chan struct{} {

		failed := make(chan struct{})
		var done bool
		db.updateFn = func(ctx context.Context, ref invpkg.InvoiceRef,
			setID *invpkg.SetID,
			callback invpkg.InvoiceUpdateCallback) (*invpkg.Invoice,
			error) {

			if !done && !commit {
				done = true
				close(failed)

				return nil, errStoreDown
			}

			invoice, err := db.InvoiceDB.UpdateInvoice(
				ctx, ref, setID, callback,
			)
			if !done {
				done = true
				close(failed)

				return nil, errors.Join(errLostAck, err)
			}

			return invoice, err
		}

		return failed
	}
	waitFailed := func(t *testing.T, failed chan struct{}) {
		t.Helper()

		select {
		case <-failed:
		case <-time.After(testTimeout):
			t.Fatal("expired invoice not canceled")
		}
	}

	for _, commit := range []bool{false, true} {
		name := "update not committed"
		if commit {
			name = "commit ack lost"
		}

		t.Run(name+" at expiry height", func(t *testing.T) {
			ctx, faultDB := newFaultTestContext(t, nil, makeDB)
			_, err := ctx.registry.AddInvoice(
				t.Context(), expiryInvoice(t, true),
				testInvoicePaymentHash,
			)
			require.NoError(t, err)

			htlc := &heldHtlc{
				key:      getCircuitKey(0),
				hodlChan: make(chan interface{}, 1),
			}
			resolution, err := ctx.registry.NotifyExitHopHtlc(
				testInvoicePaymentHash, testInvoiceAmount,
				testHtlcExpiry, testCurrentHeight, htlc.key,
				htlc.hodlChan, nil, testPayload,
			)
			require.NoError(t, err)
			require.Nil(t, resolution)

			failed := failUpdate(faultDB, commit)
			mineBlock(ctx, testHtlcExpiry)
			waitFailed(t, failed)
			htlc.requireNoResolution(t)

			// The retry tells the link, without a further block.
			require.Eventually(t, func() bool {
				ctx.clock.SetTime(
					ctx.clock.Now().Add(time.Second),
				)

				return len(htlc.hodlChan) == 1
			}, testTimeout, 10*time.Millisecond)
			checkFailResolution(
				t, htlc.requireResolution(t),
				invpkg.ResultCanceled,
			)
			requireStoredState(
				t, ctx, []*heldHtlc{htlc},
				invpkg.ContractCanceled,
				invpkg.HtlcStateCanceled,
			)
		})
	}

	t.Run("update not committed at expiry time", func(t *testing.T) {
		ctx, faultDB := newFaultTestContext(t, nil, makeDB)
		invoice := expiryInvoice(t, false)
		_, err := ctx.registry.AddInvoice(
			t.Context(), invoice, testInvoicePaymentHash,
		)
		require.NoError(t, err)

		failed := failUpdate(faultDB, false)
		ctx.clock.SetTime(testTime.Add(invoice.Terms.Expiry + 1))
		waitFailed(t, failed)
		waitCanceled(t, ctx, time.Second)
	})
}

// testAddInvoiceLostAckExpires verifies that an invoice expires when the store
// committed it but returned an error. An add that fails because the hash is
// taken must not change the expiry of the stored invoice.
func testAddInvoiceLostAckExpires(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	t.Run("commit ack lost", func(t *testing.T) {
		ctx := newTestContext(
			t, nil, func(t *testing.T) (invpkg.InvoiceDB,
				*clock.TestClock) {

				db, testClock := makeDB(t)

				return &lostAckDB{InvoiceDB: db}, testClock
			},
		)

		invoice := expiryInvoice(t, true)
		_, err := ctx.registry.AddInvoice(
			t.Context(), invoice, testInvoicePaymentHash,
		)
		require.ErrorIs(t, err, errAddInvoice)
		requireStoredState(
			t, ctx, nil, invpkg.ContractOpen,
			invpkg.HtlcStateAccepted,
		)

		ctx.clock.SetTime(testTime.Add(invoice.Terms.Expiry + 1))
		waitCanceled(t, ctx, time.Second)
	})

	t.Run("duplicate keeps stored expiry", func(t *testing.T) {
		ctx := newTestContext(t, nil, makeDB)
		_, err := ctx.registry.AddInvoice(
			t.Context(), expiryInvoice(t, true),
			testInvoicePaymentHash,
		)
		require.NoError(t, err)

		duplicate := expiryInvoice(t, true)
		duplicate.Terms.Expiry = time.Minute
		_, err = ctx.registry.AddInvoice(
			t.Context(), duplicate, testInvoicePaymentHash,
		)
		require.ErrorIs(t, err, invpkg.ErrDuplicateInvoice)

		// The watcher handles a tick that is due within a few rounds of
		// its loop, and each block is a round.
		ctx.clock.SetTime(testTime.Add(2 * time.Minute))
		for range 20 {
			mineBlock(ctx, uint32(testCurrentHeight))
		}
		requireStoredState(
			t, ctx, nil, invpkg.ContractOpen,
			invpkg.HtlcStateAccepted,
		)
	})
}

// testPaidAMPInvoiceExpiryNoRetry verifies that the expiry watcher tries only
// once to cancel an AMP invoice with a settled HTLC. The invoice stays open
// after the payment, and its cancel always fails.
func testPaidAMPInvoiceExpiryNoRetry(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	cfg := defaultRegistryConfig()
	cfg.AcceptAMP = true
	ctx, faultDB := newFaultTestContext(t, &cfg, makeDB)

	sharer, err := amp.NewSeedSharer()
	require.NoError(t, err)
	child := sharer.Child(0)
	resolution, err := ctx.registry.NotifyExitHopHtlc(
		child.Hash, testInvoiceAmount, testHtlcExpiry,
		testCurrentHeight, getCircuitKey(0), nil, nil, &mockPayload{
			mpp: record.NewMPP(testInvoiceAmount, [32]byte{1}),
			amp: record.NewAMP(
				child.Share, [32]byte{2}, child.Index,
			),
		},
	)
	require.NoError(t, err)
	checkSettleResolution(t, resolution, child.Preimage)

	cancelErrs := make(chan error, 100)
	faultDB.updateFn = func(ctx context.Context, ref invpkg.InvoiceRef,
		setID *invpkg.SetID, callback invpkg.InvoiceUpdateCallback) (
		*invpkg.Invoice, error) {

		invoice, err := faultDB.InvoiceDB.UpdateInvoice(
			ctx, ref, setID, callback,
		)
		cancelErrs <- err

		return invoice, err
	}

	// The invoice expires, and the watcher fails to cancel it.
	ctx.clock.SetTime(testTime.Add(24 * time.Hour))
	select {
	case err := <-cancelErrs:
		require.ErrorIs(t, err, invpkg.ErrHTLCAlreadySettled)
	case <-time.After(testTimeout):
		t.Fatal("expired invoice not canceled")
	}

	// There is no further try.
	for range 20 {
		mineBlock(ctx, uint32(testCurrentHeight))
		ctx.clock.SetTime(ctx.clock.Now().Add(time.Hour))
	}
	require.Empty(t, cancelErrs)
}
