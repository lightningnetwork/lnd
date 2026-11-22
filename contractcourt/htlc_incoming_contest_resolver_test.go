package contractcourt

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/htlcswitch/hop"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lnmock"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

const (
	testInitialBlockHeight = 100
	testHtlcExpiry         = 150
)

var (
	testResPreimage         = lntypes.Preimage{1, 2, 3}
	testResHash             = testResPreimage.Hash()
	testResCircuitKey       = models.CircuitKey{}
	testAcceptHeight  int32 = 1234
	testHtlcAmount          = 2300
)

// TestHtlcIncomingResolverFwdPreimageKnown tests resolution of a forwarded htlc
// for which the preimage is already known initially.
func TestHtlcIncomingResolverFwdPreimageKnown(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, false)
	ctx.witnessBeacon.lookupPreimage[testResHash] = testResPreimage
	ctx.resolve()
	ctx.waitForResult(true)
}

// TestHtlcIncomingResolverFwdContestedSuccess tests resolution of a forwarded
// htlc for which the preimage becomes known after the resolver has been
// started.
func TestHtlcIncomingResolverFwdContestedSuccess(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, false)
	ctx.resolve()

	// Simulate a new block coming in. HTLC is not yet expired.
	ctx.notifyEpoch(testInitialBlockHeight + 1)

	ctx.witnessBeacon.preImageUpdates <- testResPreimage
	ctx.waitForResult(true)
}

// TestHtlcIncomingResolverFwdContestedTimeout tests resolution of a forwarded
// htlc that times out after the resolver has been started.
func TestHtlcIncomingResolverFwdContestedTimeout(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, false)

	// Replace our checkpoint with one which will push reports into a
	// channel for us to consume. We replace this function on the resolver
	// itself because it is created by the test context.
	reportChan := make(chan *channeldb.ResolverReport)
	ctx.resolver.Checkpoint = func(_ ContractResolver,
		reports ...*channeldb.ResolverReport) error {

		// Send all of our reports into the channel.
		for _, report := range reports {
			reportChan <- report
		}

		return nil
	}

	ctx.resolve()

	// Simulate a new block coming in. HTLC expires.
	ctx.notifyEpoch(testHtlcExpiry)

	// Assert that we have a failure resolution because our invoice was
	// cancelled.
	assertResolverReport(t, reportChan, &channeldb.ResolverReport{
		Amount:          lnwire.MilliSatoshi(testHtlcAmount).ToSatoshis(),
		ResolverType:    channeldb.ResolverTypeIncomingHtlc,
		ResolverOutcome: channeldb.ResolverOutcomeTimeout,
	})

	ctx.waitForResult(false)
	require.Zero(t, ctx.registry.expiryCalls.Load())
}

// TestHtlcIncomingResolverFwdTimeout tests resolution of a forwarded htlc that
// has already expired when the resolver starts.
func TestHtlcIncomingResolverFwdTimeout(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, false)
	ctx.witnessBeacon.lookupPreimage[testResHash] = testResPreimage
	ctx.resolver.htlcExpiry = 90
	ctx.resolve()
	ctx.waitForResult(false)
	require.Zero(t, ctx.registry.notifyCalls.Load())
	require.Zero(t, ctx.registry.expiryCalls.Load())
}

// TestHtlcIncomingResolverLaunchReadOnly asserts that Launch doesn't process
// an exit-hop HTLC through the invoice registry. Launch can be called once per
// block and doesn't know the current chain height, so mutating invoice state is
// left to Resolve.
func TestHtlcIncomingResolverLaunchReadOnly(t *testing.T) {
	t.Parallel()

	ctx := newIncomingResolverTestContext(t, true)

	require.NoError(t, ctx.resolver.Launch())
	require.NoError(t, ctx.resolver.Launch())
	require.Zero(t, ctx.registry.notifyCalls.Load())
	require.Zero(t, ctx.registry.expiryCalls.Load())
	require.EqualValues(
		t, lntypes.ZeroHash, ctx.resolver.htlcResolution.Preimage,
	)
}

// TestHtlcIncomingResolverLaunchReadOnly asserts that Launch doesn't process
// an exit-hop HTLC through the invoice registry. Launch can be called once per
// block and doesn't know the current chain height, so mutating invoice state is
// left to Resolve.
func TestHtlcIncomingResolverLaunchReadOnly(t *testing.T) {
	t.Parallel()

	ctx := newIncomingResolverTestContext(t, true)

	require.NoError(t, ctx.resolver.Launch())
	require.NoError(t, ctx.resolver.Launch())
	require.Zero(t, ctx.registry.notifyCalls.Load())
	require.EqualValues(
		t, lntypes.ZeroHash, ctx.resolver.htlcResolution.Preimage,
	)
}

// TestHtlcIncomingResolverExitSettle tests resolution of an exit hop htlc for
// which the invoice has already been settled when the resolver starts.
func TestHtlcIncomingResolverExitSettle(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)
	ctx.registry.notifyResolution = invoices.NewSettleResolution(
		testResPreimage, testResCircuitKey, testAcceptHeight,
		invoices.ResultReplayToSettled,
	)

	ctx.resolve()

	data := <-ctx.registry.notifyChan
	require.EqualValues(t, testHtlcExpiry, data.expiry)
	require.EqualValues(t, testInitialBlockHeight, data.currentHeight)
	require.EqualValues(t, 1, ctx.registry.notifyCalls.Load())

	ctx.waitForResult(true)

	expectedOnion := lnmock.MockOnion()
	require.Equal(t, expectedOnion[:], ctx.onionProcessor.offeredOnionBlob)
}

// TestHtlcIncomingResolverLaunchRecordedSettlement asserts that Launch eagerly
// applies the invoice preimage and launches the success resolver when—and only
// when—the specific HTLC already has a released settlement recorded on a
// non-AMP invoice, without invoking NotifyExitHopHtlc.
func TestHtlcIncomingResolverLaunchRecordedSettlement(t *testing.T) {
	t.Parallel()

	preimage := testResPreimage
	wrongPreimage := lntypes.Preimage{9, 9, 9}
	otherKey := models.CircuitKey{
		ChanID: lnwire.NewShortChanIDFromInt(42),
		HtlcID: 7,
	}
	ampFeatures := lnwire.NewFeatureVector(
		lnwire.NewRawFeatureVector(lnwire.AMPRequired),
		lnwire.Features,
	)

	makeInvoice := func(state invoices.ContractState,
		p *lntypes.Preimage, features *lnwire.FeatureVector,
		htlcs map[models.CircuitKey]*invoices.InvoiceHTLC,
	) map[lntypes.Hash]invoices.Invoice {

		return map[lntypes.Hash]invoices.Invoice{
			testResHash: {
				State: state,
				Terms: invoices.ContractTerm{
					PaymentPreimage: p,
					Features:        features,
				},
				Htlcs: htlcs,
			},
		}
	}

	makeHTLCs := func(key models.CircuitKey,
		state invoices.HtlcState,
	) map[models.CircuitKey]*invoices.InvoiceHTLC {

		return map[models.CircuitKey]*invoices.InvoiceHTLC{
			key: {
				State: state,
			},
		}
	}

	t.Run("released settlement launches eagerly", func(t *testing.T) {
		states := []struct {
			name         string
			invoiceState invoices.ContractState
			htlcState    invoices.HtlcState
		}{
			{
				name:         "pending settle",
				invoiceState: invoices.ContractPendingSettle,
				htlcState:    invoices.HtlcStatePendingSettle,
			},
			{
				name:         "settled",
				invoiceState: invoices.ContractSettled,
				htlcState:    invoices.HtlcStateSettled,
			},
		}

		for _, tc := range states {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				defer timeout()()

				ctx := newIncomingResolverTestContext(t, true)
				htlcs := makeHTLCs(
					testResCircuitKey, tc.htlcState,
				)
				ctx.registry.invoices = makeInvoice(
					tc.invoiceState, &preimage, nil, htlcs,
				)

				require.NoError(t, ctx.resolver.Launch())
				require.Zero(t, ctx.registry.notifyCalls.Load())
				require.Equal(
					t, [32]byte(preimage),
					ctx.resolver.htlcResolution.Preimage,
				)
				require.True(t, ctx.resolver.isLaunched())
				require.Len(t, ctx.sweeper.sweptInputs, 1)

				// Subsequent Resolve replays through the
				// registry and hands back the already-launched
				// success resolver without re-sweeping.
				res := invoices.NewSettleResolution(
					preimage, testResCircuitKey,
					testAcceptHeight,
					invoices.ResultReplayToSettled,
				)
				ctx.registry.notifyResolution = res
				ctx.resolve()

				data := <-ctx.registry.notifyChan
				require.EqualValues(
					t, testInitialBlockHeight,
					data.currentHeight,
				)
				ctx.waitForResult(true)
				require.IsType(
					t, &htlcSuccessResolver{},
					ctx.nextResolver,
				)
				require.NoError(t, ctx.nextResolver.Launch())
				require.Len(t, ctx.sweeper.sweptInputs, 1)
			})
		}
	})

	t.Run("non-released or mismatched htlc skipped", func(t *testing.T) {
		cases := []struct {
			name     string
			invoices map[lntypes.Hash]invoices.Invoice
		}{
			{
				name: "open invoice",
				invoices: makeInvoice(
					invoices.ContractOpen, &preimage,
					nil, nil,
				),
			},
			{
				name: "accepted hold htlc",
				invoices: makeInvoice(
					invoices.ContractAccepted, &preimage,
					nil, makeHTLCs(
						testResCircuitKey,
						invoices.HtlcStateAccepted,
					),
				),
			},
			{
				name: "canceled htlc on settled invoice",
				invoices: makeInvoice(
					invoices.ContractSettled, &preimage,
					nil, makeHTLCs(
						testResCircuitKey,
						invoices.HtlcStateCanceled,
					),
				),
			},
			{
				name: "failed htlc on settled invoice",
				invoices: makeInvoice(
					invoices.ContractSettled, &preimage,
					nil, makeHTLCs(
						testResCircuitKey,
						invoices.HtlcStateFailed,
					),
				),
			},
			{
				name: "other circuit key on settled invoice",
				invoices: makeInvoice(
					invoices.ContractSettled, &preimage,
					nil, makeHTLCs(
						otherKey,
						invoices.HtlcStateSettled,
					),
				),
			},
			{
				name: "amp invoice",
				invoices: makeInvoice(
					invoices.ContractSettled, &preimage,
					ampFeatures, makeHTLCs(
						testResCircuitKey,
						invoices.HtlcStateSettled,
					),
				),
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()

				ctx := newIncomingResolverTestContext(t, true)
				ctx.registry.invoices = tc.invoices

				require.NoError(t, ctx.resolver.Launch())
				require.Zero(t, ctx.registry.notifyCalls.Load())
				require.EqualValues(
					t, lntypes.ZeroHash,
					ctx.resolver.htlcResolution.Preimage,
				)
				require.False(t, ctx.resolver.isLaunched())
				require.Empty(t, ctx.sweeper.sweptInputs)
			})
		}
	})

	t.Run("preimage mismatch returns error", func(t *testing.T) {
		t.Parallel()

		ctx := newIncomingResolverTestContext(t, true)
		htlcs := makeHTLCs(testResCircuitKey, invoices.HtlcStateSettled)
		ctx.registry.invoices = makeInvoice(
			invoices.ContractSettled, &wrongPreimage, nil, htlcs,
		)

		require.Error(t, ctx.resolver.Launch())
		require.Zero(t, ctx.registry.notifyCalls.Load())
		require.False(t, ctx.resolver.isLaunched())
		require.Empty(t, ctx.sweeper.sweptInputs)
	})

	t.Run("lookup error returns error", func(t *testing.T) {
		t.Parallel()

		lookupErr := errors.New("invoice db read failed")
		ctx := newIncomingResolverTestContext(t, true)
		ctx.registry.lookupErr = lookupErr

		require.ErrorIs(t, ctx.resolver.Launch(), lookupErr)
		require.Zero(t, ctx.registry.notifyCalls.Load())
		require.False(t, ctx.resolver.isLaunched())
		require.Empty(t, ctx.sweeper.sweptInputs)
	})
}

// TestHtlcIncomingResolverExitSettleExpired tests that a recorded settlement
// is recovered from the invoice registry even when the resolver starts at the
// HTLC's expiry height and before the preimage reaches the witness beacon.
func TestHtlcIncomingResolverExitSettleExpired(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)
	ctx.resolver.htlcExpiry = testInitialBlockHeight
	ctx.registry.notifyResolution = invoices.NewSettleResolution(
		testResPreimage, testResCircuitKey, testAcceptHeight,
		invoices.ResultReplayToSettled,
	)

	ctx.resolve()

	data := <-ctx.registry.notifyChan
	require.Equal(t, int32(testInitialBlockHeight), data.currentHeight)
	require.EqualValues(t, 1, ctx.registry.notifyCalls.Load())

	ctx.waitForResult(true)
}

// TestHtlcIncomingResolverExitRejectExpired tests that an unseen expired HTLC
// is processed with the actual current height and that the registry's expiry
// rejection isn't reclassified as a resolver timeout.
func TestHtlcIncomingResolverExitRejectExpired(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)
	ctx.resolver.htlcExpiry = testInitialBlockHeight
	ctx.registry.notifyResolution = invoices.NewFailResolution(
		testResCircuitKey, testInitialBlockHeight,
		invoices.ResultExpiryTooSoon,
	)
	reportChan := make(chan *channeldb.ResolverReport)
	ctx.resolver.Checkpoint = func(_ ContractResolver,
		reports ...*channeldb.ResolverReport) error {

		for _, report := range reports {
			reportChan <- report
		}

		return nil
	}

	ctx.resolve()

	data := <-ctx.registry.notifyChan
	require.Equal(t, int32(testInitialBlockHeight), data.currentHeight)
	require.EqualValues(t, 1, ctx.registry.notifyCalls.Load())
	htlcAmt := lnwire.MilliSatoshi(testHtlcAmount).ToSatoshis()
	assertResolverReport(t, reportChan, &channeldb.ResolverReport{
		Amount:          htlcAmt,
		ResolverType:    channeldb.ResolverTypeIncomingHtlc,
		ResolverOutcome: channeldb.ResolverOutcomeAbandoned,
	})

	ctx.waitForResult(false)
}

// TestHtlcIncomingResolverExitSettleExpired tests that a released ordinary
// invoice preimage is recovered atomically when the resolver starts at the
// HTLC's expiry height.
func TestHtlcIncomingResolverExitSettleExpired(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)
	ctx.resolver.htlcExpiry = testInitialBlockHeight
	ctx.registry.invoices = map[lntypes.Hash]invoices.Invoice{
		testResHash: {
			Terms: invoices.ContractTerm{
				PaymentPreimage: &testResPreimage,
			},
			Htlcs: map[models.CircuitKey]*invoices.InvoiceHTLC{
				testResCircuitKey: {
					State: invoices.HtlcStatePendingSettle,
				},
			},
		},
	}

	ctx.resolve()
	ctx.waitForResult(true)
	require.EqualValues(t, 1, ctx.registry.expiryCalls.Load())
	require.Zero(t, ctx.registry.notifyCalls.Load())
}

// TestHtlcIncomingResolverExitRejectExpired tests that an unseen expired HTLC
// is abandoned only after the atomic registry operation reports that it did
// not release a preimage.
func TestHtlcIncomingResolverExitRejectExpired(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)
	ctx.resolver.htlcExpiry = testInitialBlockHeight
	reportChan := make(chan *channeldb.ResolverReport)
	ctx.resolver.Checkpoint = func(_ ContractResolver,
		reports ...*channeldb.ResolverReport) error {

		for _, report := range reports {
			reportChan <- report
		}

		return nil
	}

	ctx.resolve()
	assertResolverReport(t, reportChan, &channeldb.ResolverReport{
		Amount:          lnwire.MilliSatoshi(testHtlcAmount).ToSatoshis(),
		ResolverType:    channeldb.ResolverTypeIncomingHtlc,
		ResolverOutcome: channeldb.ResolverOutcomeTimeout,
	})

	ctx.waitForResult(false)
	require.EqualValues(t, 1, ctx.registry.expiryCalls.Load())
	require.Zero(t, ctx.registry.notifyCalls.Load())
}

// TestHtlcIncomingResolverExitExpiryResolutionError tests that an atomic
// expiry-resolution error remains retryable. Abandoning the HTLC would be
// unsafe because the registry could already have released its preimage.
func TestHtlcIncomingResolverExitExpiryResolutionError(t *testing.T) {
	t.Parallel()
	defer timeout()()

	resolveErr := errors.New("expiry resolution failed")
	ctx := newIncomingResolverTestContext(t, true)
	ctx.resolver.htlcExpiry = testInitialBlockHeight
	ctx.registry.expiryResolveErr = resolveErr

	ctx.resolve()
	require.ErrorIs(t, <-ctx.resolveErr, resolveErr)
	require.False(t, ctx.resolver.IsResolved())
	require.EqualValues(t, 1, ctx.registry.expiryCalls.Load())
	require.Zero(t, ctx.registry.notifyCalls.Load())
}

// TestHtlcIncomingResolverNotifyErrorCleansQueue verifies that a registry
// error after the hold queue starts still unregisters and stops the queue.
func TestHtlcIncomingResolverNotifyErrorCleansQueue(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)
	notifyErr := errors.New("registry lookup failed")
	ctx.registry.notifyErr = notifyErr

	ctx.resolve()
	require.ErrorIs(t, <-ctx.resolveErr, notifyErr)
	require.EqualValues(t, 1, ctx.registry.unsubscribeCalls.Load())
}

// TestHtlcIncomingResolverExitSettleAMP tests that a settled AMP HTLC is
// claimed with its child preimage from the invoice registry, even if the
// registry would reject the HTLC as a new payment at the current height.
func TestHtlcIncomingResolverExitSettleAMP(t *testing.T) {
	t.Parallel()
	defer timeout()()

	setID := [32]byte{1}

	ctx := newIncomingResolverTestContext(t, true)
	ctx.resolver.htlcExpiry = maxValidLockTimeHeight
	ctx.onionProcessor.amp = record.NewAMP([32]byte{2}, setID, 0)
	ctx.registry.ampPreimages = map[[32]byte][]lntypes.Preimage{
		setID: {testResPreimage},
	}

	// Ensure the settled lookup is applied before new-HTLC validation.
	ctx.registry.notifyResolution = invoices.NewFailResolution(
		testResCircuitKey, testAcceptHeight, invoices.ResultAmpError,
	)

	ctx.resolve()
	ctx.waitForResult(true)

	require.Zero(t, ctx.registry.notifyCalls.Load())
}

// TestHtlcIncomingResolverExitSettleAMPAtExpiry tests that a resolver starting
// at the expiry of an AMP HTLC claims it with the child preimage released for
// its set.
func TestHtlcIncomingResolverExitSettleAMPAtExpiry(t *testing.T) {
	t.Parallel()
	defer timeout()()

	setID := [32]byte{1}
	ctx := newIncomingResolverTestContext(t, true)
	ctx.resolver.htlcExpiry = testInitialBlockHeight
	ctx.onionProcessor.amp = record.NewAMP([32]byte{2}, setID, 0)
	ctx.registry.ampPreimages = map[[32]byte][]lntypes.Preimage{
		setID: {testResPreimage},
	}

	ctx.resolve()
	ctx.waitForResult(true)
	require.EqualValues(t, 1, ctx.registry.expiryCalls.Load())
	require.Zero(t, ctx.registry.notifyCalls.Load())
}

// TestHtlcIncomingResolverTimestampSettleCached asserts that a preimage
// durably cached by an older version takes precedence over the new timestamp
// admission rule.
func TestHtlcIncomingResolverTimestampSettleCached(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)
	ctx.resolver.htlcExpiry = maxValidLockTimeHeight
	ctx.witnessBeacon.lookupPreimage[testResHash] = testResPreimage

	ctx.resolve()
	ctx.waitForResult(true)
	require.Zero(t, ctx.registry.notifyCalls.Load())
}

// TestHtlcIncomingResolverTimestampSettleInvoice verifies that an ordinary
// invoice preimage is recovered only after this exact HTLC released it.
func TestHtlcIncomingResolverTimestampSettleInvoice(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)
	ctx.resolver.htlcExpiry = maxValidLockTimeHeight
	ctx.registry.invoices = map[lntypes.Hash]invoices.Invoice{
		testResHash: {
			Terms: invoices.ContractTerm{
				PaymentPreimage: &testResPreimage,
			},
			Htlcs: map[models.CircuitKey]*invoices.InvoiceHTLC{
				testResCircuitKey: {
					State: invoices.HtlcStatePendingSettle,
				},
			},
		},
	}

	ctx.resolve()
	ctx.waitForResult(true)
	require.Zero(t, ctx.registry.notifyCalls.Load())
}

// TestLookupInvoicePreimageRequiresRelease verifies that an unpublished
// invoice secret is not considered available for on-chain recovery.
func TestLookupInvoicePreimageRequiresRelease(t *testing.T) {
	t.Parallel()

	invoiceHtlc := &invoices.InvoiceHTLC{
		State: invoices.HtlcStateAccepted,
	}
	registry := &mockRegistry{
		invoices: map[lntypes.Hash]invoices.Invoice{
			testResHash: {
				Terms: invoices.ContractTerm{
					PaymentPreimage: &testResPreimage,
				},
				Htlcs: map[models.CircuitKey]*invoices.InvoiceHTLC{
					testResCircuitKey: invoiceHtlc,
				},
			},
		},
	}

	_, ok, err := lookupInvoicePreimage(
		registry, testResHash, testResCircuitKey,
	)
	require.NoError(t, err)
	require.False(t, ok)

	invoiceHtlc.State = invoices.HtlcStatePendingSettle
	preimage, ok, err := lookupInvoicePreimage(
		registry, testResHash, testResCircuitKey,
	)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, testResPreimage, preimage)
}

// TestHtlcIncomingResolverAMPSettlesAfterLaunch asserts that Resolve retries
// the side-effect-free AMP preimage lookup when Launch ran before the AMP set
// settled.
func TestHtlcIncomingResolverAMPSettlesAfterLaunch(t *testing.T) {
	t.Parallel()
	defer timeout()()

	setID := [32]byte{1}
	ctx := newIncomingResolverTestContext(t, true)
	ctx.onionProcessor.amp = record.NewAMP([32]byte{2}, setID, 0)

	// Launch cannot find the child preimage while the shard is only
	// accepted. In particular, it must leave the contest resolver active.
	err := ctx.resolver.Launch()
	require.NoError(t, err)
	require.False(t, ctx.resolver.IsResolved())

	// Complete the AMP set after Launch. Resolve must perform the lookup
	// again and claim the HTLC with the newly stored child preimage.
	ctx.registry.ampPreimages = map[[32]byte][]lntypes.Preimage{
		setID: {testResPreimage},
	}

	ctx.resolveErr = make(chan error, 1)
	go func() {
		var err error
		ctx.nextResolver, err = ctx.resolver.Resolve()
		ctx.resolveErr <- err
	}()

	ctx.notifyEpoch(testInitialBlockHeight)
	ctx.waitForResult(true)
}

// TestHtlcIncomingResolverAMPPreimageLookupError asserts that AMP invoice
// lookup errors are returned by both resolver entry points without mutating
// the invoice through NotifyExitHopHtlc.
func TestHtlcIncomingResolverAMPPreimageLookupError(t *testing.T) {
	t.Parallel()

	lookupErr := errors.New("lookup failed")
	newContext := func(t *testing.T) *incomingResolverTestContext {
		ctx := newIncomingResolverTestContext(t, true)
		ctx.onionProcessor.amp = record.NewAMP(
			[32]byte{2}, [32]byte{1}, 0,
		)
		ctx.registry.ampLookupErr = lookupErr

		return ctx
	}

	t.Run("launch", func(t *testing.T) {
		ctx := newContext(t)

		err := ctx.resolver.Launch()
		require.ErrorIs(t, err, lookupErr)
		require.Zero(t, ctx.registry.notifyCalls.Load())
	})

	t.Run("resolve", func(t *testing.T) {
		defer timeout()()

		ctx := newContext(t)
		resolveErr := make(chan error, 1)
		go func() {
			_, err := ctx.resolver.Resolve()
			resolveErr <- err
		}()

		ctx.notifyEpoch(testInitialBlockHeight)
		require.ErrorIs(t, <-resolveErr, lookupErr)
		require.Zero(t, ctx.registry.notifyCalls.Load())
		require.False(t, ctx.resolver.IsResolved())
	})
}

// TestHtlcIncomingResolverExitCancel tests resolution of an exit hop htlc for
// an invoice that is already canceled when the resolver starts.
func TestHtlcIncomingResolverExitCancel(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)
	ctx.registry.notifyResolution = invoices.NewFailResolution(
		testResCircuitKey, testAcceptHeight,
		invoices.ResultInvoiceAlreadyCanceled,
	)

	ctx.resolve()
	ctx.waitForResult(false)
}

// TestHtlcIncomingResolverExitProcessingError tests that invoice processing
// errors leave an exit hop resolver unresolved.
func TestHtlcIncomingResolverExitProcessingError(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)
	outcome := invoices.ResultInvoiceInterceptorError
	ctx.registry.notifyResolution = invoices.NewFailResolution(
		testResCircuitKey, testAcceptHeight, outcome,
	)

	ctx.resolve()
	err := <-ctx.resolveErr
	require.ErrorContains(t, err, outcome.FailureString())
	require.Nil(t, ctx.nextResolver)
	require.False(t, ctx.resolver.IsResolved())
	require.False(t, ctx.finalHtlcOutcomeStored)

	select {
	case <-ctx.checkpointChan:
		t.Fatal("unexpected resolver checkpoint")

	default:
	}
}

// TestHtlcIncomingResolverExitSettleHodl tests resolution of an exit hop htlc
// for a hodl invoice that is settled after the resolver has started.
func TestHtlcIncomingResolverExitSettleHodl(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)
	ctx.resolve()

	notifyData := <-ctx.registry.notifyChan
	notifyData.hodlChan <- invoices.NewSettleResolution(
		testResPreimage, testResCircuitKey, testAcceptHeight,
		invoices.ResultSettled,
	)

	ctx.waitForResult(true)
}

// TestHtlcIncomingResolverExitTimeoutHodl tests resolution of an exit hop htlc
// for a hodl invoice that times out.
func TestHtlcIncomingResolverExitTimeoutHodl(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)

	// Replace our checkpoint with one which will push reports into a
	// channel for us to consume. We replace this function on the resolver
	// itself because it is created by the test context.
	reportChan := make(chan *channeldb.ResolverReport)
	ctx.resolver.Checkpoint = func(_ ContractResolver,
		reports ...*channeldb.ResolverReport) error {

		// Send all of our reports into the channel.
		for _, report := range reports {
			reportChan <- report
		}

		return nil
	}

	ctx.resolve()
	ctx.notifyEpoch(testHtlcExpiry)

	// Assert that we have a failure resolution because our invoice was
	// cancelled.
	assertResolverReport(t, reportChan, &channeldb.ResolverReport{
		Amount:          lnwire.MilliSatoshi(testHtlcAmount).ToSatoshis(),
		ResolverType:    channeldb.ResolverTypeIncomingHtlc,
		ResolverOutcome: channeldb.ResolverOutcomeTimeout,
	})

	ctx.waitForResult(false)
	require.EqualValues(t, 1, ctx.registry.expiryCalls.Load())
}

// TestHtlcIncomingResolverExitHodlSettledAtExpiryEpoch tests that a running
// resolver claims a hold-invoice HTLC when the registry released its preimage
// before the expiry block, even if the block is selected before the queued
// settle resolution.
func TestHtlcIncomingResolverExitHodlSettledAtExpiryEpoch(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)
	ctx.resolve()
	<-ctx.registry.notifyChan

	ctx.registry.invoices = map[lntypes.Hash]invoices.Invoice{
		testResHash: {
			Terms: invoices.ContractTerm{
				PaymentPreimage: &testResPreimage,
			},
			Htlcs: map[models.CircuitKey]*invoices.InvoiceHTLC{
				testResCircuitKey: {
					State: invoices.HtlcStatePendingSettle,
				},
			},
		},
	}
	ctx.notifyEpoch(testHtlcExpiry)

	ctx.waitForResult(true)
	require.EqualValues(t, 1, ctx.registry.expiryCalls.Load())
	require.False(t, ctx.finalHtlcOutcomeStored)
}

// TestHtlcIncomingResolverExitExpiryEpochError tests that a running resolver
// remains unresolved when the atomic registry operation fails at expiry.
func TestHtlcIncomingResolverExitExpiryEpochError(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)
	resolveErr := errors.New("expiry resolution failed")
	ctx.registry.expiryResolveErr = resolveErr

	ctx.resolve()
	<-ctx.registry.notifyChan
	ctx.notifyEpoch(testHtlcExpiry)

	require.ErrorIs(t, <-ctx.resolveErr, resolveErr)
	require.Nil(t, ctx.nextResolver)
	require.False(t, ctx.resolver.IsResolved())
	require.False(t, ctx.finalHtlcOutcomeStored)
	require.EqualValues(t, 1, ctx.registry.expiryCalls.Load())

	select {
	case <-ctx.checkpointChan:
		t.Fatal("unexpected resolver checkpoint")

	default:
	}
}

// TestHtlcIncomingResolverExitCancelHodl tests resolution of an exit hop htlc
// for a hodl invoice that is canceled after the resolver has started.
func TestHtlcIncomingResolverExitCancelHodl(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)

	// Replace our checkpoint with one which will push reports into a
	// channel for us to consume. We replace this function on the resolver
	// itself because it is created by the test context.
	reportChan := make(chan *channeldb.ResolverReport)
	ctx.resolver.Checkpoint = func(_ ContractResolver,
		reports ...*channeldb.ResolverReport) error {

		// Send all of our reports into the channel.
		for _, report := range reports {
			reportChan <- report
		}

		return nil
	}

	ctx.resolve()
	notifyData := <-ctx.registry.notifyChan
	notifyData.hodlChan <- invoices.NewFailResolution(
		testResCircuitKey, testAcceptHeight, invoices.ResultCanceled,
	)

	// Assert that we have a failure resolution because our invoice was
	// cancelled.
	assertResolverReport(t, reportChan, &channeldb.ResolverReport{
		Amount:          lnwire.MilliSatoshi(testHtlcAmount).ToSatoshis(),
		ResolverType:    channeldb.ResolverTypeIncomingHtlc,
		ResolverOutcome: channeldb.ResolverOutcomeAbandoned,
	})

	ctx.waitForResult(false)
}

// TestHtlcIncomingResolverInvalidFinalHtlc asserts that an exit-hop HTLC with
// final-hop details outside the expected range resolves without querying the
// invoice registry for a preimage.
func TestHtlcIncomingResolverInvalidFinalHtlc(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		cachePreimage bool
		mutate        func(*incomingResolverTestContext)
	}{{
		name: "expiry too far",
		mutate: func(ctx *incomingResolverTestContext) {
			ctx.resolver.htlcExpiry = testInitialBlockHeight +
				invoices.MaxFinalCltvDelta + 1
		},
	}, {
		name:          "cached preimage expiry too far",
		cachePreimage: true,
		mutate: func(ctx *incomingResolverTestContext) {
			ctx.resolver.htlcExpiry = testInitialBlockHeight +
				invoices.MaxFinalCltvDelta + 1
		},
	}, {
		name: "amount too low",
		mutate: func(ctx *incomingResolverTestContext) {
			ctx.onionProcessor.forwardAmount = testHtlcAmount + 1
		},
	}, {
		name: "final cltv too low",
		mutate: func(ctx *incomingResolverTestContext) {
			ctx.onionProcessor.outgoingCltv = testHtlcExpiry + 1
		},
	}}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			defer timeout()()

			ctx := newIncomingResolverTestContext(t, true)
			if testCase.cachePreimage {
				ctx.witnessBeacon.lookupPreimage[testResHash] =
					testResPreimage
			}

			testCase.mutate(ctx)
			resolution := invoices.NewSettleResolution(
				testResPreimage, testResCircuitKey,
				testAcceptHeight, invoices.ResultSettled,
			)
			ctx.registry.notifyResolution = resolution

			ctx.resolve()
			ctx.waitForResult(false)

			require.EqualValues(
				t, 0, ctx.registry.notifyCalls.Load(),
			)
		})
	}
}

// TestHtlcIncomingResolverCustomHtlc asserts that a custom HTLC bypasses the
// standard final-hop amount check in contract court, matching the link flow.
func TestHtlcIncomingResolverCustomHtlc(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)
	ctx.resolver.CustomHtlcChecker = fn.Some[CustomHtlcChecker](
		mockCustomHtlcChecker{},
	)
	ctx.onionProcessor.forwardAmount = testHtlcAmount + 1
	ctx.registry.notifyResolution = invoices.NewSettleResolution(
		testResPreimage, testResCircuitKey, testAcceptHeight,
		invoices.ResultSettled,
	)

	ctx.resolve()
	ctx.waitForResult(true)

	require.NotZero(t, ctx.registry.notifyCalls.Load())
}

// TestHtlcIncomingResolverBolt12Envelope verifies that the resolver passes the
// stored blinding point of the HTLC to the onion processor, and passes the
// decoded payload, with the invoice envelope and the path id, to the registry.
// The registry rebuilds a BOLT 12 invoice without a row from them.
func TestHtlcIncomingResolverBolt12Envelope(t *testing.T) {
	t.Parallel()
	defer timeout()()

	ctx := newIncomingResolverTestContext(t, true)

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	ctx.resolver.htlc.BlindingPoint = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[lnwire.BlindingPointTlvType](
			priv.PubKey(),
		),
	)

	envelope := []byte{0x01, 0x02, 0x03}
	pathID := chainhash.Hash{0x04}
	ctx.onionProcessor.fwdInfo = hop.ForwardingInfo{
		PathID:          &pathID,
		InvoiceEnvelope: envelope,
	}
	ctx.registry.notifyResolution = invoices.NewSettleResolution(
		testResPreimage, testResCircuitKey, testAcceptHeight,
		invoices.ResultSettled,
	)

	ctx.resolve()

	data := <-ctx.registry.notifyChan
	require.Equal(t, envelope, data.envelope)
	require.Equal(t, &pathID, data.pathID)
	require.Equal(
		t, ctx.resolver.htlc.BlindingPoint,
		ctx.onionProcessor.blindingInfo.BlindingKey,
	)

	ctx.waitForResult(true)
}

type mockHopIterator struct {
	isExit        bool
	forwardAmount int
	outgoingCltv  uint32
	amp           *record.AMP
	fwdInfo       hop.ForwardingInfo
	hop.Iterator
}

func (h *mockHopIterator) HopPayload() (*hop.Payload, hop.RouteRole, error) {
	var nextAddress [8]byte
	if !h.isExit {
		nextAddress = [8]byte{0x01}
	}

	forwardAmount := h.forwardAmount
	if forwardAmount == 0 {
		forwardAmount = 100
	}

	outgoingCltv := h.outgoingCltv
	if outgoingCltv == 0 {
		outgoingCltv = 40
	}

	payload := hop.NewLegacyPayload(&sphinx.HopData{
		Realm:         [1]byte{},
		NextAddress:   nextAddress,
		ForwardAmount: uint64(forwardAmount),
		OutgoingCltv:  outgoingCltv,
		ExtraBytes:    [12]byte{},
	})
	payload.AMP = h.amp

	// The mock builds the other fields itself, so only these two come
	// from fwdInfo.
	payload.FwdInfo.PathID = h.fwdInfo.PathID
	payload.FwdInfo.InvoiceEnvelope = h.fwdInfo.InvoiceEnvelope

	return payload, hop.RouteRoleCleartext, nil
}

func (h *mockHopIterator) EncodeNextHop(w io.Writer) error {
	return nil
}

type mockOnionProcessor struct {
	isExit           bool
	forwardAmount    int
	outgoingCltv     uint32
	amp              *record.AMP
	offeredOnionBlob []byte

	// fwdInfo gives the path id and the invoice envelope of the decoded
	// final hop.
	fwdInfo hop.ForwardingInfo

	// blindingInfo is the blinding info of the last decode.
	blindingInfo hop.ReconstructBlindingInfo
}

func (o *mockOnionProcessor) ReconstructHopIterator(r io.Reader, rHash []byte,
	blindingInfo hop.ReconstructBlindingInfo) (hop.Iterator, error) {

	data, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	o.offeredOnionBlob = data
	o.blindingInfo = blindingInfo

	return &mockHopIterator{
		isExit:        o.isExit,
		forwardAmount: o.forwardAmount,
		outgoingCltv:  o.outgoingCltv,
		amp:           o.amp,
		fwdInfo:       o.fwdInfo,
	}, nil
}

type mockCustomHtlcChecker struct{}

func (m mockCustomHtlcChecker) IsCustomHTLC(lnwire.CustomRecords) bool {
	return true
}

type incomingResolverTestContext struct {
	sweeper                *mockSweeper
	registry               *mockRegistry
	witnessBeacon          *mockWitnessBeacon
	resolver               *htlcIncomingContestResolver
	notifier               *mock.ChainNotifier
	onionProcessor         *mockOnionProcessor
	resolveErr             chan error
	nextResolver           ContractResolver
	finalHtlcOutcomeStored bool
	checkpointChan         chan struct{}
	t                      *testing.T
}

func newIncomingResolverTestContext(t *testing.T, isExit bool) *incomingResolverTestContext {
	notifier := &mock.ChainNotifier{
		EpochChan: make(chan *chainntnfs.BlockEpoch),
		SpendChan: make(chan *chainntnfs.SpendDetail),
		ConfChan:  make(chan *chainntnfs.TxConfirmation),
	}
	witnessBeacon := newMockWitnessBeacon()
	registry := &mockRegistry{
		notifyChan: make(chan notifyExitHopData, 1),
	}

	onionProcessor := &mockOnionProcessor{isExit: isExit}

	checkPointChan := make(chan struct{}, 1)

	c := &incomingResolverTestContext{
		sweeper:        newMockSweeper(),
		registry:       registry,
		witnessBeacon:  witnessBeacon,
		notifier:       notifier,
		onionProcessor: onionProcessor,
		checkpointChan: checkPointChan,
		t:              t,
	}

	htlcNotifier := &mockHTLCNotifier{}

	chainCfg := ChannelArbitratorConfig{
		ChainArbitratorConfig: ChainArbitratorConfig{
			Notifier:       notifier,
			PreimageDB:     witnessBeacon,
			Registry:       registry,
			OnionProcessor: onionProcessor,
			PutFinalHtlcOutcome: func(chanId lnwire.ShortChannelID,
				htlcId uint64, settled bool) error {

				c.finalHtlcOutcomeStored = true

				return nil
			},
			HtlcNotifier: htlcNotifier,
			Budget:       *DefaultBudgetConfig(),
			QueryIncomingCircuit: func(
				circuit models.CircuitKey) *models.CircuitKey {

				return nil
			},
			Sweeper: c.sweeper,
		},
		PutResolverReport: func(_ kvdb.RwTx,
			_ *channeldb.ResolverReport) error {

			return nil
		},
	}

	cfg := ResolverConfig{
		ChannelArbitratorConfig: chainCfg,
		Checkpoint: func(_ ContractResolver,
			_ ...*channeldb.ResolverReport) error {

			checkPointChan <- struct{}{}
			return nil
		},
	}

	res := lnwallet.IncomingHtlcResolution{
		SweepSignDesc: input.SignDescriptor{
			Output: &wire.TxOut{},
		},
	}

	c.resolver = &htlcIncomingContestResolver{
		htlcSuccessResolver: &htlcSuccessResolver{
			contractResolverKit: *newContractResolverKit(cfg),
			htlcResolution:      res,
			htlc: channeldb.HTLC{
				Amt:       lnwire.MilliSatoshi(testHtlcAmount),
				RHash:     testResHash,
				OnionBlob: lnmock.MockOnion(),
			},
		},
		htlcExpiry: testHtlcExpiry,
	}
	c.resolver.initLogger("htlcIncomingContestResolver")

	return c
}

func (i *incomingResolverTestContext) resolve() {
	// Start resolver.
	i.resolveErr = make(chan error, 1)
	go func() {
		var err error

		err = i.resolver.Launch()
		require.NoError(i.t, err)

		i.nextResolver, err = i.resolver.Resolve()
		i.resolveErr <- err
	}()

	// Notify initial block height.
	i.notifyEpoch(testInitialBlockHeight)
}

func (i *incomingResolverTestContext) notifyEpoch(height int32) {
	i.notifier.EpochChan <- &chainntnfs.BlockEpoch{
		Height: height,
	}
}

func (i *incomingResolverTestContext) waitForResult(expectSuccessRes bool) {
	i.t.Helper()

	err := <-i.resolveErr
	if err != nil {
		i.t.Fatal(err)
	}

	if !expectSuccessRes {
		if i.nextResolver != nil {
			i.t.Fatal("expected no next resolver")
		}

		require.True(i.t, i.finalHtlcOutcomeStored,
			"expected final htlc outcome to be stored")

		return
	}

	successResolver, ok := i.nextResolver.(*htlcSuccessResolver)
	if !ok {
		i.t.Fatal("expected htlcSuccessResolver")
	}

	if successResolver.htlcResolution.Preimage != testResPreimage {
		i.t.Fatal("invalid preimage")
	}

	successTx := successResolver.htlcResolution.SignedSuccessTx
	if successTx != nil &&
		!bytes.Equal(successTx.TxIn[0].Witness[3], testResPreimage[:]) {

		i.t.Fatal("invalid preimage")
	}
}
