package htlcswitch

import (
	"testing"

	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestExternalCloseHold checks commitment and add admission without starting
// a link or exchanging messages. Ordinary flushing is not a commitment hold.
func TestExternalCloseHold(t *testing.T) {
	t.Parallel()

	state, _, err := createTestChannel(
		t, alicePrivKey, bobPrivKey, 100000, 100000, 1000, 1000,
		lnwire.ShortChannelID{},
	)
	require.NoError(t, err)
	link := &channelLink{channel: state.channel}
	require.True(t, link.channel.IsChannelClean())
	link.DisableAdds(Incoming)
	link.DisableAdds(Outgoing)
	require.False(t, link.externalCloseFrozen())

	for range 2 {
		link.SetExternalCloseHold(true)
		link.EnableAdds(Incoming)
		link.EnableAdds(Outgoing)
		require.True(t, link.IsFlushing(Incoming))
		require.True(t, link.IsFlushing(Outgoing))
		require.True(t, link.externalCloseFrozen())
		require.NoError(t, link.handleUpdateFee(t.Context()))
		require.NoError(t, link.updateCommitTx(t.Context()))
	}

	link.DisableAdds(Incoming)
	link.SetExternalCloseHold(false)
	require.False(t, link.externalCloseFrozen())
	require.True(t, link.IsFlushing(Incoming))
	require.False(t, link.IsFlushing(Outgoing))
}

// TestExternalCloseHoldIgnoresRemoteUpdateFee verifies that a routine remote
// update_fee (and its commit_sig) does not disconnect the peer while the clean
// commitment is frozen, leaves the commitment unchanged, and triggers one
// re-synchronizing disconnect only if the hold is later released.
func TestExternalCloseHoldIgnoresRemoteUpdateFee(t *testing.T) {
	t.Parallel()

	_, bobState, err := createTestChannel(
		t, alicePrivKey, bobPrivKey, 100000, 100000, 1000, 1000,
		lnwire.ShortChannelID{},
	)
	require.NoError(t, err)

	var failures []LinkFailureError
	link := &channelLink{
		cfg: ChannelLinkConfig{
			OnChannelFailure: func(_ lnwire.ChannelID,
				_ lnwire.ShortChannelID,
				linkErr LinkFailureError) {

				failures = append(failures, linkErr)
			},
		},
		channel:             bobState.channel,
		quiescer:            &quiescerNoop{},
		externalCloseResync: make(chan struct{}, 1),
		log:                 log,
	}

	initialFee := link.channel.CommitFeeRate()
	link.SetExternalCloseHold(true)
	require.True(t, link.externalCloseFrozen())

	// Remote initiator sends update_fee and commit_sig while unaware of
	// the local hold. Both must be ignored without disconnecting or
	// mutating the clean commitment.
	link.handleUpstreamMsg(t.Context(), &lnwire.UpdateFee{
		FeePerKw: uint32(initialFee) * 2,
	})
	link.handleUpstreamMsg(t.Context(), &lnwire.CommitSig{})
	require.Empty(t, failures)
	require.Equal(t, initialFee, link.channel.CommitFeeRate())
	link.externalCloseMu.Lock()
	desynced := link.externalCloseDesynced
	link.externalCloseMu.Unlock()
	require.True(t, desynced)

	// Releasing the hold signals one clean resync disconnect so
	// channel_reestablish can reconcile the skipped remote updates.
	link.SetExternalCloseHold(false)
	select {
	case <-link.externalCloseResync:
	default:
		t.Fatal("expected resync signal after releasing hold")
	}

	require.True(t, link.maybeResyncAfterExternalCloseHold())
	require.Len(t, failures, 1)
	require.Equal(t, LinkFailureDisconnect, failures[0].FailureAction)
	require.True(t, failures[0].Warning)
	link.externalCloseMu.Lock()
	desynced = link.externalCloseDesynced
	link.externalCloseMu.Unlock()
	require.False(t, desynced)
}

// TestExternalCloseHoldConcurrentReleaseResync verifies that releasing the
// hold concurrently with a remote update gate check never drops the resync
// signal when the update was ignored.
func TestExternalCloseHoldConcurrentReleaseResync(t *testing.T) {
	t.Parallel()

	_, bobState, err := createTestChannel(
		t, alicePrivKey, bobPrivKey, 100000, 100000, 1000, 1000,
		lnwire.ShortChannelID{},
	)
	require.NoError(t, err)

	for range 200 {
		link := &channelLink{
			channel:             bobState.channel,
			quiescer:            &quiescerNoop{},
			externalCloseResync: make(chan struct{}, 1),
		}
		link.SetExternalCloseHold(true)

		done := make(chan struct{})
		go func() {
			defer close(done)
			link.SetExternalCloseHold(false)
		}()

		ignore, resync := link.checkExternalCloseGate(
			lnwire.MsgUpdateFee,
		)
		<-done

		require.False(t, resync)
		if ignore {
			select {
			case <-link.externalCloseResync:
			default:
				t.Fatal("resync signal lost after concurrent " +
					"release")
			}
		}
	}
}

// TestExternalCloseHoldReleaseWithoutUpdatesNoResync verifies releasing a hold
// without skipped remote updates does not request a disconnect.
func TestExternalCloseHoldReleaseWithoutUpdatesNoResync(t *testing.T) {
	t.Parallel()

	_, bobState, err := createTestChannel(
		t, alicePrivKey, bobPrivKey, 100000, 100000, 1000, 1000,
		lnwire.ShortChannelID{},
	)
	require.NoError(t, err)

	link := &channelLink{
		channel:             bobState.channel,
		quiescer:            &quiescerNoop{},
		externalCloseResync: make(chan struct{}, 1),
		log:                 log,
	}

	link.SetExternalCloseHold(true)
	link.SetExternalCloseHold(false)
	require.Empty(t, link.externalCloseResync)
	require.False(t, link.maybeResyncAfterExternalCloseHold())
}
