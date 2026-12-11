//go:build !test_db_sqlite && !test_db_postgres

package graphdb

import (
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestPruneGraphNodesTakesCacheMutex asserts that PruneGraphNodes acquires the
// store's cache mutex before it opens its write transaction, just like every
// other mutator of the graph does.
//
// Beyond guarding the caches, that mutex is also the in-process serialization
// point against the batched channel edge insertion path. That path reads a
// node's row without writing it, so a node prune that ran concurrently with it
// could delete a node that the edge being added still references, leaving a
// dangling edge behind.
func TestPruneGraphNodesTakesCacheMutex(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	backend, backendCleanup, err := kvdb.GetTestBackend(t.TempDir(), "cgr")
	require.NoError(t, err)
	t.Cleanup(backendCleanup)

	store, err := NewKVStore(backend)
	require.NoError(t, err)

	// The prune walks the graph starting from the source node, so we need
	// one to be set for the prune to succeed.
	sourceNode := createTestVertex(t, lnwire.GossipVersion1)
	require.NoError(t, store.SetSourceNode(ctx, sourceNode))

	// With the cache mutex held, a prune must not be able to make any
	// progress.
	store.cacheMu.Lock()

	pruneErr := make(chan error, 1)
	go func() {
		_, err := store.PruneGraphNodes(ctx)
		pruneErr <- err
	}()

	select {
	case err := <-pruneErr:
		t.Fatalf("PruneGraphNodes did not wait for the cache "+
			"mutex: %v", err)

	case <-time.After(250 * time.Millisecond):
	}

	// Once we release the mutex, the prune should be able to run to
	// completion.
	store.cacheMu.Unlock()

	select {
	case err := <-pruneErr:
		require.NoError(t, err)

	case <-time.After(time.Minute):
		t.Fatal("PruneGraphNodes did not complete")
	}
}

// TestUpdateChanCacheBatchSkipsStaleGen asserts that ChanUpdatesInHorizon does
// not re-insert a deleted edge into chanCache when a mutator advances cacheGen
// between reading the batch and updating the cache.
func TestUpdateChanCacheBatchSkipsStaleGen(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	backend, backendCleanup, err := kvdb.GetTestBackend(t.TempDir(), "cgr")
	require.NoError(t, err)
	t.Cleanup(backendCleanup)

	store, err := NewKVStore(backend)
	require.NoError(t, err)

	node1 := createTestVertex(t, lnwire.GossipVersion1)
	node2 := createTestVertex(t, lnwire.GossipVersion1)
	require.NoError(t, store.AddNode(ctx, node1))
	require.NoError(t, store.AddNode(ctx, node2))

	edgeInfo, edge1, edge2 := createChannelEdge(
		node1, node2, lnwire.GossipVersion1,
	)
	require.NoError(t, store.AddChannelEdge(ctx, edgeInfo))
	_, _, err = store.UpdateEdgePolicy(ctx, edge1)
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
	store.updateChanCacheBatch(staleEdges, currentGen-1)

	store.cacheMu.RLock()
	_, inChanCache = store.chanCache.get(
		lnwire.GossipVersion1, edgeInfo.ChannelID,
	)
	store.cacheMu.RUnlock()
	require.False(t, inChanCache)

	store.updateChanCacheBatch(staleEdges, currentGen)

	store.cacheMu.RLock()
	_, inChanCache = store.chanCache.get(
		lnwire.GossipVersion1, edgeInfo.ChannelID,
	)
	store.cacheMu.RUnlock()
	require.True(t, inChanCache)
}

// TestDeleteNodeTakesCacheMutex asserts that DeleteNode acquires the store's
// cache mutex before it opens its write transaction. It removes a node from the
// graph just like PruneGraphNodes does, so it needs the same exclusion against
// the batched channel edge insertion path.
func TestDeleteNodeTakesCacheMutex(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	backend, backendCleanup, err := kvdb.GetTestBackend(t.TempDir(), "cgr")
	require.NoError(t, err)
	t.Cleanup(backendCleanup)

	store, err := NewKVStore(backend)
	require.NoError(t, err)

	// Add the node we're about to delete. This has to happen before we take
	// the mutex below, since the node insertion path goes through the batch
	// scheduler, which takes the very same mutex.
	node := createTestVertex(t, lnwire.GossipVersion1)
	require.NoError(t, store.AddNode(ctx, node))

	// With the cache mutex held, a delete must not be able to make any
	// progress.
	store.cacheMu.Lock()

	deleteErr := make(chan error, 1)
	go func() {
		deleteErr <- store.DeleteNode(
			ctx, lnwire.GossipVersion1, node.PubKeyBytes,
		)
	}()

	select {
	case err := <-deleteErr:
		t.Fatalf("DeleteNode did not wait for the cache "+
			"mutex: %v", err)

	case <-time.After(250 * time.Millisecond):
	}

	// Once we release the mutex, the delete should be able to run to
	// completion.
	store.cacheMu.Unlock()

	select {
	case err := <-deleteErr:
		require.NoError(t, err)

	case <-time.After(time.Minute):
		t.Fatal("DeleteNode did not complete")
	}
}
