package htlcswitch

import (
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/shachain"
	"github.com/stretchr/testify/require"
)

// scidUpdateStore updates the link's SCID during a channel state transition.
type scidUpdateStore struct {
	shachain.Store
	afterAdd func() error
}

func (s *scidUpdateStore) AddNextEntry(secret *chainhash.Hash) error {
	if err := s.Store.AddNextEntry(secret); err != nil {
		return err
	}

	return s.afterAdd()
}

// TestChannelLinkUpdateShortChanIDStateTransition checks that a zero-conf SCID
// update retains in-flight channel state and persists the confirmed SCID.
func TestChannelLinkUpdateShortChanIDStateTransition(t *testing.T) {
	t.Parallel()

	chanType := channeldb.SingleFunderTweaklessBit | channeldb.ZeroConfBit
	alice, bob, err := lnwallet.CreateTestChannels(t, chanType)
	require.NoError(t, err)

	link := &channelLink{channel: alice, log: log}
	state := alice.State()
	realScid := lnwire.ShortChannelID{BlockHeight: 500, TxIndex: 1}
	oldCommitment := bob.State().LocalCommitment.CommitTx.Copy()
	secret, err := bob.State().RevocationProducer.AtIndex(0)
	require.NoError(t, err)

	// Run the confirmation callback within an in-flight state transition.
	// The test-only wrapper makes the ordering deterministic.
	confirmed := false
	state.RevocationStore = &scidUpdateStore{
		Store: state.RevocationStore,
		afterAdd: func() error {
			confirmed = true
			_, err := link.UpdateShortChanID(realScid)
			return err
		},
	}
	require.NoError(t, lnwallet.ForceStateTransition(alice, bob))
	require.True(t, confirmed)

	// Check both live state and a fresh read from disk after the transition.
	assertState := func() {
		t.Helper()
		require.EqualValues(t, 1, state.RemoteCommitment.CommitHeight)
		require.Equal(t, realScid, state.ZeroConfRealScid())
		stored, err := state.RevocationStore.LookUp(0)
		require.NoError(t, err)
		require.Equal(t, secret, stored)
	}
	assertState()
	require.NoError(t, state.Refresh())
	assertState()

	// Check the persisted state for the previous commitment, then complete
	// another transition after the confirmed SCID has been written.
	_, err = lnwallet.NewBreachRetribution(
		state, 0, 500, oldCommitment, fn.None[lnwallet.AuxLeafStore](),
		fn.None[lnwallet.AuxContractResolver](),
		fn.None[lnwallet.AuxSigner](),
	)
	require.NoError(t, err)
	require.NoError(t, lnwallet.ForceStateTransition(alice, bob))
	require.NoError(t, state.Refresh())
	require.Equal(t, realScid, state.ZeroConfRealScid())
	_, err = state.RevocationStore.LookUp(1)
	require.NoError(t, err)
}
