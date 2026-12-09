package channeldb

import (
	"bytes"
	"testing"

	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// TestShrincsFundingPersistence checks that the state of the SHRINCS keys of
// a channel is stored with the channel: its keys, the state counter of the
// funding key, and the revocation hashes of the remote party, which are
// written together with its commitment points.
func TestShrincsFundingPersistence(t *testing.T) {
	t.Parallel()

	fullDB, err := MakeTestDB(t)
	require.NoError(t, err)
	cdb := fullDB.ChannelStateDB()

	shrincsFunding := &chanstate.ShrincsFunding{
		LocalKeyLoc: keychain.KeyLocator{
			Family: keychain.KeyFamilyShrincsFunding,
			Index:  7,
		},
		TreeDepth: 16,
		LocalCommitKeyLoc: keychain.KeyLocator{
			Family: keychain.KeyFamilyShrincsCommit,
			Index:  9,
		},
		RemoteRevHash: [32]byte{5},
	}
	copy(shrincsFunding.LocalKey[:], bytes.Repeat([]byte{1}, 48))
	copy(shrincsFunding.RemoteKey[:], bytes.Repeat([]byte{2}, 48))
	copy(shrincsFunding.LocalCommitKey[:], bytes.Repeat([]byte{3}, 48))
	copy(shrincsFunding.RemoteCommitKey[:], bytes.Repeat([]byte{4}, 48))

	channel := createTestChannel(
		t, cdb, openChannelOption(),
		func(params *testChannelParams) {
			params.channel.ChanType |= ShrincsFundingBit
			params.channel.ShrincsFunding = shrincsFunding
		},
	)

	fetch := func() *chanstate.ShrincsFunding {
		t.Helper()

		dbChannel, err := cdb.FetchChannel(channel.FundingOutpoint)
		require.NoError(t, err)
		require.NotNil(t, dbChannel.ShrincsFunding)

		return dbChannel.ShrincsFunding
	}

	// Everything is read back as it was written. The remote party has
	// not sent the hash of its second commitment yet.
	stored := fetch()
	require.Equal(t, shrincsFunding, stored)
	require.True(t, stored.RemoteNextRevHash.IsNone())

	// The hash of the next commitment arrives with its commitment point,
	// and both are stored.
	nextHash := [32]byte{6}
	require.NoError(t, channel.InsertNextShrincsRevocation(
		*channel.IdentityPub, nextHash,
	))
	stored = fetch()
	require.Equal(t, [32]byte{5}, stored.RemoteRevHash)
	require.Equal(t, fn.Some(nextHash), stored.RemoteNextRevHash)

	dbChannel, err := cdb.FetchChannel(channel.FundingOutpoint)
	require.NoError(t, err)
	nextPoint := dbChannel.RemoteNextRevocation.UnwrapOrFail(t)
	require.True(t, channel.IdentityPub.IsEqual(&nextPoint))

	// A reserved counter is on disk before it's returned, and is never
	// handed out again: not by a copy of the channel that was read before
	// either.
	for want := range uint64(3) {
		counter, err := channel.ReserveShrincsCounter()
		require.NoError(t, err)
		require.Equal(t, want, counter)
		require.Equal(t, want+1, fetch().NextCounter)
	}
	counter, err := dbChannel.ReserveShrincsCounter()
	require.NoError(t, err)
	require.EqualValues(t, 3, counter)

	// The keys and the hashes are untouched by that.
	stored = fetch()
	require.Equal(t, shrincsFunding.LocalCommitKey, stored.LocalCommitKey)
	require.Equal(t, shrincsFunding.RemoteCommitKey, stored.RemoteCommitKey)
	require.Equal(t, fn.Some(nextHash), stored.RemoteNextRevHash)

	// A channel without SHRINCS keys has no such state, and refuses the
	// SHRINCS operations.
	plain := createTestChannel(t, cdb, openChannelOption())
	dbPlain, err := cdb.FetchChannel(plain.FundingOutpoint)
	require.NoError(t, err)
	require.Nil(t, dbPlain.ShrincsFunding)

	_, err = dbPlain.ReserveShrincsCounter()
	require.ErrorIs(t, err, chanstate.ErrNoShrincsFunding)
	require.ErrorIs(
		t, dbPlain.InsertNextShrincsRevocation(
			*plain.IdentityPub, nextHash,
		), chanstate.ErrNoShrincsFunding,
	)
}
