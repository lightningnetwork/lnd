package invoices_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lightningnetwork/lnd/clock"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
)

// errLostAck is the store error of an update that was committed.
var errLostAck = errors.New("commit ack lost")

// loseNextUpdateAck makes the next successful invoice update return errLostAck
// after its commit. Later updates run normally.
func loseNextUpdateAck(db *invoiceDBFaultInjector) {
	var lost bool
	db.updateFn = func(ctx context.Context, ref invpkg.InvoiceRef,
		setID *invpkg.SetID, callback invpkg.InvoiceUpdateCallback) (
		*invpkg.Invoice, error) {

		invoice, err := db.InvoiceDB.UpdateInvoice(
			ctx, ref, setID, callback,
		)
		if err == nil && !lost {
			lost = true

			return nil, errLostAck
		}

		return invoice, err
	}
}

// heldHtlc is an HTLC that the registry holds, with the channel on which its
// link waits for the resolution.
type heldHtlc struct {
	key      invpkg.CircuitKey
	hodlChan chan interface{}
}

// requireNoResolution asserts that the link of the HTLC has no resolution. The
// registry sends resolutions before its calls return, so there is no wait.
func (h *heldHtlc) requireNoResolution(t *testing.T) {
	t.Helper()

	select {
	case res := <-h.hodlChan:
		t.Fatalf("unexpected resolution for %v: %v", h.key, res)
	default:
	}
}

// requireResolution asserts that the link of the HTLC has a resolution and
// returns it.
func (h *heldHtlc) requireResolution(t *testing.T) invpkg.HtlcResolution {
	t.Helper()

	select {
	case msg := <-h.hodlChan:
		res, ok := msg.(invpkg.HtlcResolution)
		require.True(t, ok)
		require.Equal(t, h.key, res.CircuitKey())

		return res

	default:
		t.Fatalf("link was not told the outcome of %v", h.key)

		return nil
	}
}

// newAcceptedHoldSet returns a registry with an accepted hold invoice that is
// paid by two HTLCs.
func newAcceptedHoldSet(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) (
	*testContext, *invoiceDBFaultInjector, []*heldHtlc) {

	t.Helper()

	ctx, faultDB := newFaultTestContext(t, nil, makeDB)
	_, err := ctx.registry.AddInvoice(
		t.Context(), newInvoice(t, true, false), testInvoicePaymentHash,
	)
	require.NoError(t, err)

	htlcs := make([]*heldHtlc, 2)
	for i := range htlcs {
		htlcs[i] = &heldHtlc{
			key:      getCircuitKey(uint64(i)),
			hodlChan: make(chan interface{}, 1),
		}
		resolution, err := ctx.registry.NotifyExitHopHtlc(
			testInvoicePaymentHash, testInvoiceAmount/2,
			testHtlcExpiry, testCurrentHeight, htlcs[i].key,
			htlcs[i].hodlChan, nil, &mockPayload{
				mpp: record.NewMPP(
					testInvoiceAmount, [32]byte{},
				),
			},
		)
		require.NoError(t, err)
		require.Nil(t, resolution)
	}
	requireStoredState(
		t, ctx, htlcs, invpkg.ContractAccepted,
		invpkg.HtlcStateAccepted,
	)

	return ctx, faultDB, htlcs
}

// requireStoredState asserts the stored state of the invoice and its HTLCs.
func requireStoredState(t *testing.T, ctx *testContext, htlcs []*heldHtlc,
	state invpkg.ContractState, htlcState invpkg.HtlcState) {

	t.Helper()

	stored, err := ctx.registry.LookupInvoice(
		t.Context(), testInvoicePaymentHash,
	)
	require.NoError(t, err)
	require.Equal(t, state, stored.State)
	require.Len(t, stored.Htlcs, len(htlcs))
	for _, htlc := range htlcs {
		require.Equal(t, htlcState, stored.Htlcs[htlc.key].State)
	}
}

// testSettleHodlInvoiceLostAck verifies that a repeated SettleHodlInvoice call
// settles the held HTLCs with the links when the first call was committed but
// returned an error. The HTLCs must also be tracked until their final outcome.
func testSettleHodlInvoiceLostAck(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	ctx, faultDB, htlcs := newAcceptedHoldSet(t, makeDB)
	settle := func() error {
		return ctx.registry.SettleHodlInvoice(
			t.Context(), testInvoicePreimage,
		)
	}

	// The store releases the preimage, but the links don't know yet.
	loseNextUpdateAck(faultDB)
	require.ErrorIs(t, settle(), errLostAck)
	requireStoredState(
		t, ctx, htlcs, invpkg.ContractPendingSettle,
		invpkg.HtlcStatePendingSettle,
	)
	for _, htlc := range htlcs {
		htlc.requireNoResolution(t)
	}

	// The retry keeps its return value and tells the links.
	require.ErrorIs(t, settle(), invpkg.ErrInvoiceAlreadySettled)
	for _, htlc := range htlcs {
		res := checkSettleResolution(
			t, htlc.requireResolution(t), testInvoicePreimage,
		)
		require.Equal(t, testCurrentHeight, res.AcceptHeight)
		require.Equal(t, invpkg.ResultSettled, res.Outcome)
	}

	// The links learn the outcome only once.
	require.ErrorIs(t, settle(), invpkg.ErrInvoiceAlreadySettled)
	for _, htlc := range htlcs {
		htlc.requireNoResolution(t)
	}

	// The registry waits for the final outcomes, so the invoice settles.
	ref := invpkg.InvoiceRefByHash(testInvoicePaymentHash)
	for _, htlc := range htlcs {
		ctx.finalizeHtlc(ref, htlc.key, true)
	}
	requireStoredState(
		t, ctx, htlcs, invpkg.ContractSettled, invpkg.HtlcStateSettled,
	)
}

// testCancelInvoiceLostAck verifies that a repeated CancelInvoice call fails
// the held HTLCs with the links when the first call was committed but returned
// an error.
func testCancelInvoiceLostAck(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	ctx, faultDB, htlcs := newAcceptedHoldSet(t, makeDB)
	cancel := func() error {
		return ctx.registry.CancelInvoice(
			t.Context(), testInvoicePaymentHash,
		)
	}

	// The store has the HTLCs canceled, but the links don't know yet.
	loseNextUpdateAck(faultDB)
	require.ErrorIs(t, cancel(), errLostAck)
	requireStoredState(
		t, ctx, htlcs, invpkg.ContractCanceled,
		invpkg.HtlcStateCanceled,
	)
	for _, htlc := range htlcs {
		htlc.requireNoResolution(t)
	}

	// The retry succeeds as before and tells the links.
	require.NoError(t, cancel())
	for _, htlc := range htlcs {
		res := checkFailResolution(
			t, htlc.requireResolution(t), invpkg.ResultCanceled,
		)
		require.Equal(t, testCurrentHeight, res.AcceptHeight)
	}

	// The links learn the outcome only once.
	require.NoError(t, cancel())
	for _, htlc := range htlcs {
		htlc.requireNoResolution(t)
	}
}

// testResolveExitHopHtlcAtExpiryLostAck verifies that a repeated expiry
// resolution fails all HTLCs of an accepted hold invoice with the links when
// the first call was committed but returned an error. The repeated call comes
// from the resolver of the same HTLC, or from the one of a sibling HTLC.
func testResolveExitHopHtlcAtExpiryLostAck(t *testing.T,
	makeDB func(t *testing.T) (invpkg.InvoiceDB, *clock.TestClock)) {

	t.Parallel()

	for retryIndex, name := range []string{"same htlc", "sibling htlc"} {
		t.Run(name, func(t *testing.T) {
			ctx, faultDB, htlcs := newAcceptedHoldSet(t, makeDB)
			expire := func(key invpkg.CircuitKey) (lntypes.Preimage,
				bool, error) {

				return ctx.registry.ResolveExitHopHtlcAtExpiry(
					t.Context(), testInvoicePaymentHash,
					nil, key,
				)
			}

			// The store has the HTLCs canceled, but the links don't
			// know yet.
			loseNextUpdateAck(faultDB)
			_, _, err := expire(htlcs[0].key)
			require.ErrorIs(t, err, errLostAck)
			requireStoredState(
				t, ctx, htlcs, invpkg.ContractCanceled,
				invpkg.HtlcStateCanceled,
			)
			for _, htlc := range htlcs {
				htlc.requireNoResolution(t)
			}

			// The retry tells the links of all HTLCs.
			_, found, err := expire(htlcs[retryIndex].key)
			require.NoError(t, err)
			require.False(t, found)
			for _, htlc := range htlcs {
				res := checkFailResolution(
					t, htlc.requireResolution(t),
					invpkg.ResultExpiryTooSoon,
				)
				require.Equal(
					t, testCurrentHeight, res.AcceptHeight,
				)
			}
		})
	}
}
