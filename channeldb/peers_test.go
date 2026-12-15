package channeldb

import (
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/require"
)

// TestFlapCount tests lookup and writing of flap count to disk.
func TestFlapCount(t *testing.T) {
	db, err := MakeTestDB(t)
	require.NoError(t, err)

	// Try to read flap count for a peer that we have no records for.
	_, err = db.ReadFlapCount(testPub)
	require.Equal(t, ErrNoPeerBucket, err)

	var (
		testPub2       = route.Vertex{2, 2, 2}
		peer1FlapCount = &FlapCount{
			Count:    20,
			LastFlap: time.Unix(100, 23),
		}
		peer2FlapCount = &FlapCount{
			Count:    39,
			LastFlap: time.Unix(200, 23),
		}
	)

	peers := map[route.Vertex]*FlapCount{
		testPub:  peer1FlapCount,
		testPub2: peer2FlapCount,
	}

	err = db.WriteFlapCounts(peers)
	require.NoError(t, err)

	// Lookup flap count for our first pubkey.
	count, err := db.ReadFlapCount(testPub)
	require.NoError(t, err)
	require.Equal(t, peer1FlapCount, count)

	// Lookup our flap count for the second peer.
	count, err = db.ReadFlapCount(testPub2)
	require.NoError(t, err)
	require.Equal(t, peer2FlapCount, count)
}

// TestPeerStorage tests storing, replacing, listing and deleting the blobs we
// keep for our peers.
func TestPeerStorage(t *testing.T) {
	db, err := MakeTestDB(t)
	require.NoError(t, err)

	peer1 := route.Vertex{1, 1, 1}
	peer2 := route.Vertex{2, 2, 2}

	_, err = db.FetchPeerStorage(peer1)
	require.ErrorIs(t, err, ErrNoPeerStorage)

	owners, err := db.FetchPeerStorageOwners()
	require.NoError(t, err)
	require.Empty(t, owners)

	// A peer that only has a flap count recorded has a bucket but no
	// blob, so it must not be reported as an owner.
	err = db.WriteFlapCounts(map[route.Vertex]*FlapCount{
		peer2: {Count: 1, LastFlap: time.Unix(100, 0)},
	})
	require.NoError(t, err)

	_, err = db.FetchPeerStorage(peer2)
	require.ErrorIs(t, err, ErrNoPeerStorage)

	require.NoError(t, db.StorePeerStorage(peer1, []byte{1, 2, 3}))

	blob, err := db.FetchPeerStorage(peer1)
	require.NoError(t, err)
	require.Equal(t, []byte{1, 2, 3}, blob)

	// A new blob replaces the old one.
	require.NoError(t, db.StorePeerStorage(peer1, []byte{4, 5}))

	blob, err = db.FetchPeerStorage(peer1)
	require.NoError(t, err)
	require.Equal(t, []byte{4, 5}, blob)

	require.NoError(t, db.StorePeerStorage(peer2, []byte{6}))

	owners, err = db.FetchPeerStorageOwners()
	require.NoError(t, err)
	require.ElementsMatch(t, []route.Vertex{peer1, peer2}, owners)

	// Deleting the blob keeps the rest of the peer's data.
	require.NoError(t, db.DeletePeerStorage(peer2))

	_, err = db.FetchPeerStorage(peer2)
	require.ErrorIs(t, err, ErrNoPeerStorage)

	_, err = db.ReadFlapCount(peer2)
	require.NoError(t, err)

	owners, err = db.FetchPeerStorageOwners()
	require.NoError(t, err)
	require.Equal(t, []route.Vertex{peer1}, owners)

	// Deleting a blob we don't hold is not an error.
	require.NoError(t, db.DeletePeerStorage(peer2))
	require.NoError(t, db.DeletePeerStorage(route.Vertex{3}))
}
