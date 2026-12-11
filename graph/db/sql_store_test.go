//go:build test_db_sqlite || test_db_postgres

package graphdb

import (
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestDisconnectBlockAtHeightTakesCacheMutex asserts that SQLStore's
// DisconnectBlockAtHeight acquires cacheMu before opening its write
// transaction.
func TestDisconnectBlockAtHeightTakesCacheMutex(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	store, ok := NewTestDB(t).(*SQLStore)
	require.True(t, ok)

	store.cacheMu.Lock()

	disconnectErr := make(chan error, 1)
	go func() {
		_, err := store.DisconnectBlockAtHeight(ctx, 100)
		disconnectErr <- err
	}()

	select {
	case err := <-disconnectErr:
		t.Fatalf("DisconnectBlockAtHeight did not wait for the cache "+
			"mutex: %v", err)

	case <-time.After(250 * time.Millisecond):
	}

	store.cacheMu.Unlock()

	select {
	case err := <-disconnectErr:
		require.NoError(t, err)

	case <-time.After(time.Minute):
		t.Fatal("DisconnectBlockAtHeight did not complete")
	}
}

// TestUpdateChanCacheBatchSkipsStaleGen asserts that ChanUpdatesInHorizon does
// not re-insert a deleted edge into chanCache when a mutator advances cacheGen
// between reading the batch and updating the cache.
func TestUpdateChanCacheBatchSkipsStaleGen(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	store, ok := NewTestDB(t).(*SQLStore)
	require.True(t, ok)

	node1 := createTestVertex(t, lnwire.GossipVersion1)
	node2 := createTestVertex(t, lnwire.GossipVersion1)
	require.NoError(t, store.AddNode(ctx, node1))
	require.NoError(t, store.AddNode(ctx, node2))

	edgeInfo, edge1, edge2 := createChannelEdge(
		node1, node2, lnwire.GossipVersion1,
	)
	require.NoError(t, store.AddChannelEdge(ctx, edgeInfo))
	_, _, err := store.UpdateEdgePolicy(ctx, edge1)
	require.NoError(t, err)
	_, _, err = store.UpdateEdgePolicy(ctx, edge2)
	require.NoError(t, err)

	// Delete the edge while ChanUpdatesInHorizon is yielding the batch,
	// right between releasing cacheMu.RLock and calling
	// updateChanCacheBatch.
	updateRange := ChanUpdateRange{
		StartTime: fn.Some(time.Unix(0, 0)),
		EndTime:   fn.Some(edge2.LastUpdate.Add(time.Hour)),
	}
	var seen int
	for _, err := range store.ChanUpdatesInHorizon(
		ctx, lnwire.GossipVersion1, updateRange,
	) {
		require.NoError(t, err)
		seen++

		_, err = store.DeleteChannelEdges(
			ctx, lnwire.GossipVersion1, false, false,
			edgeInfo.ChannelID,
		)
		require.NoError(t, err)
	}
	require.Equal(t, 1, seen)

	// Because DeleteChannelEdges advanced cacheGen, updateChanCacheBatch
	// must have skipped inserting the deleted edge back into chanCache.
	store.cacheMu.RLock()
	_, inChanCache := store.chanCache.get(
		lnwire.GossipVersion1, edgeInfo.ChannelID,
	)
	currentGen := store.cacheGen
	store.cacheMu.RUnlock()
	require.False(t, inChanCache)

	// A direct call to updateChanCacheBatch with a stale generation must
	// also be ignored, whereas a matching generation populates the cache.
	staleEdges := map[uint64]ChannelEdge{
		edgeInfo.ChannelID: {
			Info:    edgeInfo,
			Policy1: edge1,
			Policy2: edge2,
			Node1:   node1,
			Node2:   node2,
		},
	}
	store.updateChanCacheBatch(
		lnwire.GossipVersion1, staleEdges, currentGen-1,
	)

	store.cacheMu.RLock()
	_, inChanCache = store.chanCache.get(
		lnwire.GossipVersion1, edgeInfo.ChannelID,
	)
	store.cacheMu.RUnlock()
	require.False(t, inChanCache)

	store.updateChanCacheBatch(
		lnwire.GossipVersion1, staleEdges, currentGen,
	)

	store.cacheMu.RLock()
	_, inChanCache = store.chanCache.get(
		lnwire.GossipVersion1, edgeInfo.ChannelID,
	)
	store.cacheMu.RUnlock()
	require.True(t, inChanCache)
}

// TestDeleteNodeEvictsCaches asserts that SQLStore.DeleteNode evicts all
// channels cascade-deleted along with the node from both rejectCache and
// chanCache.
func TestDeleteNodeEvictsCaches(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	store, ok := NewTestDB(t).(*SQLStore)
	require.True(t, ok)

	node1 := createTestVertex(t, lnwire.GossipVersion1)
	node2 := createTestVertex(t, lnwire.GossipVersion1)
	require.NoError(t, store.AddNode(ctx, node1))
	require.NoError(t, store.AddNode(ctx, node2))

	edgeInfo, edge1, edge2 := createChannelEdge(
		node1, node2, lnwire.GossipVersion1,
	)
	require.NoError(t, store.AddChannelEdge(ctx, edgeInfo))
	_, _, err := store.UpdateEdgePolicy(ctx, edge1)
	require.NoError(t, err)
	_, _, err = store.UpdateEdgePolicy(ctx, edge2)
	require.NoError(t, err)

	// Populate rejectCache via HasV1ChannelEdge and confirm it holds the
	// channel.
	_, _, exists, isZombie, err := store.HasV1ChannelEdge(
		ctx, edgeInfo.ChannelID,
	)
	require.NoError(t, err)
	require.True(t, exists)
	require.False(t, isZombie)

	store.cacheMu.RLock()
	_, inRejectCache := store.rejectCache.get(
		lnwire.GossipVersion1, edgeInfo.ChannelID,
	)
	store.cacheMu.RUnlock()
	require.True(t, inRejectCache)

	// Populate chanCache via ChanUpdatesInHorizon and confirm it holds the
	// channel.
	updateRange := ChanUpdateRange{
		StartTime: fn.Some(time.Unix(0, 0)),
		EndTime:   fn.Some(edge2.LastUpdate.Add(time.Hour)),
	}
	var seen int
	for _, err := range store.ChanUpdatesInHorizon(
		ctx, lnwire.GossipVersion1, updateRange,
	) {
		require.NoError(t, err)
		seen++
	}
	require.Equal(t, 1, seen)

	store.cacheMu.RLock()
	_, inChanCache := store.chanCache.get(
		lnwire.GossipVersion1, edgeInfo.ChannelID,
	)
	store.cacheMu.RUnlock()
	require.True(t, inChanCache)

	// Deleting node1 cascade-deletes the channel in SQL. Both caches must
	// evict the cascade-deleted channel.
	require.NoError(t, store.DeleteNode(
		ctx, lnwire.GossipVersion1, node1.PubKeyBytes,
	))

	store.cacheMu.RLock()
	_, inRejectCache = store.rejectCache.get(
		lnwire.GossipVersion1, edgeInfo.ChannelID,
	)
	_, inChanCache = store.chanCache.get(
		lnwire.GossipVersion1, edgeInfo.ChannelID,
	)
	store.cacheMu.RUnlock()
	require.False(t, inRejectCache)
	require.False(t, inChanCache)

	// Neither HasV1ChannelEdge nor HasChannelEdge may serve a stale entry
	// for the cascade-deleted channel.
	_, _, exists, isZombie, err = store.HasV1ChannelEdge(
		ctx, edgeInfo.ChannelID,
	)
	require.NoError(t, err)
	require.False(t, exists)
	require.False(t, isZombie)

	exists, isZombie, err = store.HasChannelEdge(
		ctx, lnwire.GossipVersion1, edgeInfo.ChannelID,
	)
	require.NoError(t, err)
	require.False(t, exists)
	require.False(t, isZombie)

	// ChanUpdatesInHorizon must no longer return the cascade-deleted edge.
	seen = 0
	for _, err := range store.ChanUpdatesInHorizon(
		ctx, lnwire.GossipVersion1, updateRange,
	) {
		require.NoError(t, err)
		seen++
	}
	require.Equal(t, 0, seen)
}
