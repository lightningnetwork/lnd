package htlcswitch

import (
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// newFeeExposureTestLink returns a channel link over the passed channel, with
// the max fee exposure set to the passed value in satoshis.
func newFeeExposureTestLink(t *testing.T,
	channel *lnwallet.LightningChannel,
	maxFeeExposure btcutil.Amount) *channelLink {

	t.Helper()

	link, ok := NewChannelLink(ChannelLinkConfig{
		DisallowQuiescence: true,
		MaxFeeExposure: lnwire.NewMSatFromSatoshis(
			maxFeeExposure,
		),
		OnChannelFailure: func(lnwire.ChannelID,
			lnwire.ShortChannelID, LinkFailureError) {
		},
	}, channel).(*channelLink)
	require.True(t, ok)

	return link
}

// TestProcessRemoteAddPendingFeeUpdate asserts that link admission accounts for
// an update_fee that has been received but not yet signed into either
// commitment.
func TestProcessRemoteAddPendingFeeUpdate(t *testing.T) {
	t.Parallel()

	// A max fee exposure well above the exposure at the signed feerate,
	// but below the exposure once the pending fee rate is taken into
	// account.
	const maxFeeExposure = btcutil.Amount(50_000)

	testCases := []struct {
		name       string
		pendingFee bool
		wantErr    bool
	}{
		{
			name: "signed fee rate admits HTLC",
		},
		{
			name:       "pending fee rate rejects HTLC",
			pendingFee: true,
			wantErr:    true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Alice is the initiator, so she is the only party that
			// may send update_fee. Bob's exposure cap is at risk.
			aliceChannel, bobChannel, err :=
				lnwallet.CreateTestChannels(
					t, channeldb.SingleFunderTweaklessBit,
				)
			require.NoError(t, err)

			signedFeeRate := aliceChannel.CommitFeeRate()
			bobLink := newFeeExposureTestLink(
				t, bobChannel, maxFeeExposure,
			)
			bobLink.mailBox = newMemoryMailBox(&mailBoxConfig{})

			if tc.pendingFee {
				pendingFeeRate := signedFeeRate * 10
				require.NoError(t, aliceChannel.UpdateFee(
					pendingFeeRate,
				))
				require.NoError(
					t,
					bobLink.processRemoteUpdateFee(
						&lnwire.UpdateFee{
							FeePerKw: uint32(
								pendingFeeRate,
							),
						},
					),
				)

				require.Equal(
					t, pendingFeeRate,
					bobChannel.WorstCaseFeeRate(),
				)
			}
			before := bobChannel.NumPendingUpdates(
				lntypes.Remote, lntypes.Local,
			)

			htlc := &lnwire.UpdateAddHTLC{
				Amount: lnwire.NewMSatFromSatoshis(40_000),
			}
			err = bobLink.processRemoteUpdateAddHTLC(htlc)

			if tc.wantErr {
				require.ErrorContains(
					t, err, "max fee exposure",
				)
				require.True(t, bobLink.failed)
				require.Equal(
					t, before, bobChannel.NumPendingUpdates(
						lntypes.Remote, lntypes.Local,
					),
				)

				return
			}

			require.NoError(t, err)
			require.False(t, bobLink.failed)
			require.Equal(
				t, before+1, bobChannel.NumPendingUpdates(
					lntypes.Remote, lntypes.Local,
				),
			)
		})
	}
}

// TestProcessRemoteAddRepricesExistingDust asserts that HTLC admission
// reclassifies every existing update at the worst-case fee rate.
func TestProcessRemoteAddRepricesExistingDust(t *testing.T) {
	t.Parallel()

	aliceChannel, bobChannel, err := lnwallet.CreateTestChannels(
		t, channeldb.SingleFunderTweaklessBit,
	)
	require.NoError(t, err)

	signedFeeRate := bobChannel.CommitFeeRate()
	pendingFeeRate := signedFeeRate * 10
	chanState := bobChannel.State()
	existingAmount := max(
		chanState.LocalChanCfg.DustLimit+
			lnwallet.HtlcSuccessFee(
				chanState.ChanType, signedFeeRate, false,
			),
		chanState.RemoteChanCfg.DustLimit+
			lnwallet.HtlcTimeoutFee(
				chanState.ChanType, signedFeeRate, false,
			),
	)

	// Add an HTLC that is non-dust at the signed rate but dust at the
	// pending rate on both commitments.
	existingHTLC := &lnwire.UpdateAddHTLC{
		Amount: lnwire.NewMSatFromSatoshis(existingAmount),
	}
	htlcID, err := aliceChannel.AddHTLC(existingHTLC, nil)
	require.NoError(t, err)
	existingHTLC.ID = htlcID
	_, err = bobChannel.ReceiveHTLC(existingHTLC)
	require.NoError(t, err)

	bobLink := newFeeExposureTestLink(
		t, bobChannel, btcutil.SatoshiPerBitcoin,
	)
	bobLink.mailBox = newMemoryMailBox(&mailBoxConfig{})

	dustClosure := bobLink.getDustClosure()
	for _, party := range lntypes.BothParties {
		require.False(t, dustClosure(
			signedFeeRate, true, party,
			existingHTLC.Amount.ToSatoshis(),
		))
		require.True(t, dustClosure(
			pendingFeeRate, true, party,
			existingHTLC.Amount.ToSatoshis(),
		))
	}

	localFee, remoteFee, err := bobChannel.CommitFeeTotalAt(
		pendingFeeRate,
	)
	require.NoError(t, err)

	staleLocalDust := bobLink.getDustSum(
		lntypes.Local, fn.None[chainfee.SatPerKWeight](),
	)
	staleRemoteDust := bobLink.getDustSum(
		lntypes.Remote, fn.None[chainfee.SatPerKWeight](),
	)
	dryRunFee := fn.Some(pendingFeeRate)
	repricedLocalDust := bobLink.getDustSum(lntypes.Local, dryRunFee)
	repricedRemoteDust := bobLink.getDustSum(lntypes.Remote, dryRunFee)
	require.Greater(t, repricedLocalDust, staleLocalDust)
	require.Greater(t, repricedRemoteDust, staleRemoteDust)

	// The fee update itself must fit below the cap. The next HTLC would
	// still fit if existing updates were classified at the signed rate,
	// but must cross the cap once every update is repriced.
	proposedHTLC := &lnwire.UpdateAddHTLC{
		ID:     htlcID + 1,
		Amount: lnwire.NewMSatFromSatoshis(existingAmount),
	}
	for _, party := range lntypes.BothParties {
		require.True(t, dustClosure(
			pendingFeeRate, true, party,
			proposedHTLC.Amount.ToSatoshis(),
		))
	}

	commitFee := max(
		localFee, remoteFee, bobChannel.WorstCaseCommitFee(),
	)
	commitFeeMSat := lnwire.NewMSatFromSatoshis(commitFee)
	localFeeMSat := lnwire.NewMSatFromSatoshis(localFee)
	remoteFeeMSat := lnwire.NewMSatFromSatoshis(remoteFee)
	correctBeforeAdd := max(
		repricedLocalDust+localFeeMSat,
		repricedRemoteDust+remoteFeeMSat,
	)
	staleAfterAdd := max(staleLocalDust, staleRemoteDust) +
		commitFeeMSat + proposedHTLC.Amount
	correctAfterAdd := max(repricedLocalDust, repricedRemoteDust) +
		commitFeeMSat + proposedHTLC.Amount
	lowerBound := max(correctBeforeAdd, staleAfterAdd)
	require.Less(t, lowerBound, correctAfterAdd)

	bobLink.cfg.MaxFeeExposure = lowerBound +
		(correctAfterAdd-lowerBound)/2
	require.NoError(t, aliceChannel.UpdateFee(pendingFeeRate))
	require.NoError(t, bobLink.processRemoteUpdateFee(&lnwire.UpdateFee{
		FeePerKw: uint32(pendingFeeRate),
	}))
	require.False(t, bobLink.failed)
	require.LessOrEqual(t, staleAfterAdd, bobLink.cfg.MaxFeeExposure)
	require.Greater(t, correctAfterAdd, bobLink.cfg.MaxFeeExposure)

	before := bobChannel.NumPendingUpdates(
		lntypes.Remote, lntypes.Local,
	)
	err = bobLink.processRemoteUpdateAddHTLC(proposedHTLC)
	require.ErrorContains(t, err, "max fee exposure")
	require.True(t, bobLink.failed)
	require.Equal(
		t, before, bobChannel.NumPendingUpdates(
			lntypes.Remote, lntypes.Local,
		),
	)
}

// TestProcessRemoteAddUnrevokedFeeTip asserts that a newer low update_fee does
// not hide a higher fee rate in a persisted remote commitment awaiting
// revocation.
func TestProcessRemoteAddUnrevokedFeeTip(t *testing.T) {
	t.Parallel()

	aliceChannel, _, err := lnwallet.CreateTestChannels(
		t, channeldb.SingleFunderTweaklessBit,
	)
	require.NoError(t, err)

	signedFeeRate := aliceChannel.CommitFeeRate()
	const maxFeeExposure = btcutil.Amount(50_000)
	aliceLink := newFeeExposureTestLink(
		t, aliceChannel, maxFeeExposure,
	)

	highFeeRate := signedFeeRate * 10
	exceeded, err := aliceLink.exceedsFeeExposureLimit(highFeeRate)
	require.NoError(t, err)
	require.False(t, exceeded)

	require.NoError(t, aliceChannel.UpdateFee(highFeeRate))

	// Alice signs the high rate into Bob's commitment. The pending remote
	// commitment is persisted before the signature is sent and remains
	// publishable until Bob revokes it.
	_, err = aliceChannel.SignNextCommitment(t.Context())
	require.NoError(t, err)
	pendingCommit, err := aliceChannel.State().RemoteCommitChainTip()
	require.NoError(t, err)
	require.Equal(
		t, btcutil.Amount(highFeeRate),
		pendingCommit.Commitment.FeePerKw,
	)

	// A newer low update supersedes the prior log entry for the next
	// commitment, but cannot remove the signed high-rate transaction from
	// the unrevoked set.
	require.NoError(t, aliceChannel.UpdateFee(signedFeeRate))
	require.Equal(t, highFeeRate, aliceChannel.WorstCaseFeeRate())

	err = aliceLink.processRemoteUpdateAddHTLC(&lnwire.UpdateAddHTLC{
		Amount: lnwire.NewMSatFromSatoshis(40_000),
	})
	require.ErrorContains(t, err, "max fee exposure")
	require.True(t, aliceLink.failed)
}

// TestProcessRemoteAddPreservesSignedFeeFloor asserts that pending removals
// cannot lower HTLC admission below the fee of a publishable commitment.
func TestProcessRemoteAddPreservesSignedFeeFloor(t *testing.T) {
	t.Parallel()

	aliceChannel, bobChannel, err := lnwallet.CreateTestChannels(
		t, channeldb.SingleFunderTweaklessBit,
	)
	require.NoError(t, err)

	const maxFeeExposure = btcutil.Amount(60_000)
	aliceLink := newFeeExposureTestLink(
		t, aliceChannel, maxFeeExposure,
	)

	// Commit a non-dust outgoing HTLC at a fee rate that remains below the
	// exposure cap.
	committedHTLC := &lnwire.UpdateAddHTLC{
		Amount: lnwire.NewMSatFromSatoshis(100_000),
	}
	htlcID, err := aliceChannel.AddHTLC(committedHTLC, nil)
	require.NoError(t, err)
	committedHTLC.ID = htlcID
	_, err = bobChannel.ReceiveHTLC(committedHTLC)
	require.NoError(t, err)

	highFeeRate := aliceChannel.CommitFeeRate() * 10
	exceeded, err := aliceLink.exceedsFeeExposureLimit(highFeeRate)
	require.NoError(t, err)
	require.False(t, exceeded)

	require.NoError(t, aliceChannel.UpdateFee(highFeeRate))
	require.NoError(t, bobChannel.ReceiveUpdateFee(highFeeRate))
	require.NoError(t, lnwallet.ForceStateTransition(
		aliceChannel, bobChannel,
	))

	// The peer's failure removes the HTLC from the next projection, but the
	// current commitment containing its output remains publishable.
	require.NoError(t, bobChannel.FailHTLC(
		htlcID, []byte("fail"), nil, nil, nil,
	))
	require.NoError(t, aliceChannel.ReceiveFailHTLC(
		htlcID, []byte("fail"),
	))

	localProjection, remoteProjection, err :=
		aliceChannel.CommitFeeTotalAt(highFeeRate)
	require.NoError(t, err)
	projectedFee := max(localProjection, remoteProjection)
	require.Less(t, projectedFee, maxFeeExposure)

	signedFee := aliceChannel.WorstCaseCommitFee()
	require.Greater(t, signedFee, projectedFee)

	before := aliceChannel.NumPendingUpdates(
		lntypes.Remote, lntypes.Local,
	)
	err = aliceLink.processRemoteUpdateAddHTLC(&lnwire.UpdateAddHTLC{
		Amount: lnwire.NewMSatFromSatoshis(10_000),
	})
	require.ErrorContains(t, err, "max fee exposure")
	require.Equal(
		t, before, aliceChannel.NumPendingUpdates(
			lntypes.Remote, lntypes.Local,
		),
	)
}

// TestProcessRemoteFeeDecreaseBelowNewExposureCap asserts that a lower
// operator cap does not prevent a fee decrease that brings the projected
// commitment below the new limit.
func TestProcessRemoteFeeDecreaseBelowNewExposureCap(t *testing.T) {
	t.Parallel()

	aliceChannel, bobChannel, err := lnwallet.CreateTestChannels(
		t, channeldb.SingleFunderTweaklessBit,
	)
	require.NoError(t, err)

	highFeeRate := aliceChannel.CommitFeeRate() * 20
	require.NoError(t, aliceChannel.UpdateFee(highFeeRate))
	require.NoError(t, bobChannel.ReceiveUpdateFee(highFeeRate))
	require.NoError(t, lnwallet.ForceStateTransition(
		aliceChannel, bobChannel,
	))

	const maxFeeExposure = btcutil.Amount(50_000)
	require.Greater(
		t, bobChannel.State().LocalCommitment.CommitFee,
		maxFeeExposure,
	)

	bobLink := newFeeExposureTestLink(
		t, bobChannel, maxFeeExposure,
	)
	bobLink.mailBox = newMemoryMailBox(&mailBoxConfig{})

	lowFeeRate := highFeeRate / 20
	require.NoError(t, aliceChannel.UpdateFee(lowFeeRate))
	require.NoError(t, bobLink.processRemoteUpdateFee(&lnwire.UpdateFee{
		FeePerKw: uint32(lowFeeRate),
	}))
	require.False(t, bobLink.failed)

	// The signed commitments remain part of the HTLC-admission bound until
	// the decrease is committed.
	require.Equal(
		t, highFeeRate, bobChannel.WorstCaseFeeRate(),
	)
}
