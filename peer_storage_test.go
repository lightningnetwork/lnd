package lnd

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/require"
)

// TestStalePeerStorageOwners checks which blobs may be deleted.
func TestStalePeerStorageOwners(t *testing.T) {
	t.Parallel()

	newPeer := func() (*btcec.PublicKey, route.Vertex) {
		priv, err := btcec.NewPrivateKey()
		require.NoError(t, err)

		return priv.PubKey(), route.NewVertex(priv.PubKey())
	}

	openKey, openPeer := newPeer()
	oldKey, oldPeer := newPeer()
	recentKey, recentPeer := newPeer()
	pendingKey, pendingPeer := newPeer()
	_, unknownPeer := newPeer()
	twoKey, twoPeer := newPeer()
	canceledKey, canceledPeer := newPeer()
	mixedKey, mixedPeer := newPeer()

	const height = 10_000

	closed := []*channeldb.ChannelCloseSummary{
		// An old close of a peer that still has another channel open.
		{RemotePub: openKey, CloseHeight: 100},

		// The last channel closed exactly at the retention limit.
		{
			RemotePub:   oldKey,
			CloseHeight: height - peerStorageRetention,
		},

		// The last channel closed one block too recently.
		{
			RemotePub:   recentKey,
			CloseHeight: height - peerStorageRetention + 1,
		},

		// A force close whose outputs are not swept yet.
		{RemotePub: pendingKey, CloseHeight: 100, IsPending: true},

		// The most recent of several closes counts.
		{RemotePub: twoKey, CloseHeight: 100},
		{RemotePub: twoKey, CloseHeight: height - 10},

		// Channels canceled before their funding confirmed have no
		// close height. A peer with only such channels is stale.
		{RemotePub: canceledKey, CloseType: channeldb.FundingCanceled},

		// A canceled channel must not hide a recent real close.
		{RemotePub: mixedKey, CloseType: channeldb.FundingCanceled},
		{RemotePub: mixedKey, CloseHeight: height - 10},

		// A summary without a key is skipped.
		{CloseHeight: 100},
	}

	hasOpenChannel := func(owner route.Vertex) (bool, error) {
		return owner == openPeer, nil
	}

	owners := []route.Vertex{
		openPeer, oldPeer, recentPeer, pendingPeer, unknownPeer,
		twoPeer, canceledPeer, mixedPeer,
	}

	stale, err := stalePeerStorageOwners(
		owners, hasOpenChannel, closed, height,
	)
	require.NoError(t, err)
	require.Equal(t, []route.Vertex{oldPeer, canceledPeer}, stale)

	// An error while checking for open channels stops the pruning, so we
	// never delete a blob we couldn't check.
	failing := func(route.Vertex) (bool, error) {
		return false, errors.New("db down")
	}
	_, err = stalePeerStorageOwners(owners, failing, closed, height)
	require.Error(t, err)
}
