package discovery

import (
	"bytes"
	"fmt"
	"io"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/davecgh/go-spew/spew"
	"github.com/lightningnetwork/lnd/lntest/wait"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/ticker"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

// randPeer creates a random peer.
func randPeer(t *testing.T, quit chan struct{}) *mockPeer {
	t.Helper()

	pk := randPubKey(t)
	return peerWithPubkey(pk, quit)
}

func peerWithPubkey(pk *btcec.PublicKey, quit chan struct{}) *mockPeer {
	return &mockPeer{
		pk:       pk,
		sentMsgs: make(chan lnwire.Message, 1),
		quit:     quit,
	}
}

// newTestSyncManager creates a new test SyncManager using mock implementations
// of its dependencies.
func newTestSyncManager(numActiveSyncers int) *SyncManager {
	return newPinnedTestSyncManager(numActiveSyncers, nil)
}

// newTestSyncManager creates a new test SyncManager with a set of pinned
// syncers using mock implementations of its dependencies.
func newPinnedTestSyncManager(numActiveSyncers int,
	pinnedSyncers PinnedSyncers) *SyncManager {

	hID := lnwire.ShortChannelID{BlockHeight: latestKnownHeight}
	return newSyncManager(&SyncManagerCfg{
		ChanSeries:           newMockChannelGraphTimeSeries(hID),
		RotateTicker:         ticker.NewForce(DefaultSyncerRotationInterval),
		HistoricalSyncTicker: ticker.NewForce(DefaultHistoricalSyncInterval),
		NumActiveSyncers:     numActiveSyncers,
		BestHeight: func() uint32 {
			return latestKnownHeight
		},
		PinnedSyncers: pinnedSyncers,
	})
}

// TestSyncManagerNumActiveSyncers ensures that we are unable to have more than
// NumActiveSyncers active syncers.
func TestSyncManagerNumActiveSyncers(t *testing.T) {
	t.Parallel()

	// We'll start by creating our test sync manager which will hold up to
	// 3 active syncers.
	const numActiveSyncers = 3
	const numPinnedSyncers = 3
	const numInactiveSyncers = 1

	pinnedSyncers := make(PinnedSyncers)
	pinnedPubkeys := make(map[route.Vertex]*btcec.PublicKey)
	for i := 0; i < numPinnedSyncers; i++ {
		pubkey := randPubKey(t)
		vertex := route.NewVertex(pubkey)

		pinnedSyncers[vertex] = struct{}{}
		pinnedPubkeys[vertex] = pubkey
	}

	syncMgr := newPinnedTestSyncManager(numActiveSyncers, pinnedSyncers)
	syncMgr.Start()
	defer syncMgr.Stop()

	// First we'll start by adding the pinned syncers. These should
	// immediately be assigned PinnedSync.
	for _, pubkey := range pinnedPubkeys {
		peer := peerWithPubkey(pubkey, syncMgr.quit)
		err := syncMgr.InitSyncState(peer)
		require.NoError(t, err)

		s := assertSyncerExistence(t, syncMgr, peer)
		assertTransitionToChansSynced(t, s, peer)
		assertActiveGossipTimestampRange(t, peer)
		assertSyncerStatus(t, s, chansSynced, PinnedSync)
	}

	// We'll go ahead and create our syncers. We'll gather the ones which
	// should be active and passive to check them later on. The pinned peers
	// added above should not influence the active syncer count.
	for i := 0; i < numActiveSyncers; i++ {
		peer := randPeer(t, syncMgr.quit)
		err := syncMgr.InitSyncState(peer)
		require.NoError(t, err)

		s := assertSyncerExistence(t, syncMgr, peer)

		// The first syncer registered always attempts a historical
		// sync.
		if i == 0 {
			assertTransitionToChansSynced(t, s, peer)
		}
		assertActiveGossipTimestampRange(t, peer)
		assertSyncerStatus(t, s, chansSynced, ActiveSync)
	}

	for i := 0; i < numInactiveSyncers; i++ {
		peer := randPeer(t, syncMgr.quit)
		err := syncMgr.InitSyncState(peer)
		require.NoError(t, err)

		s := assertSyncerExistence(t, syncMgr, peer)
		assertSyncerStatus(t, s, chansSynced, PassiveSync)
	}
}

// TestSyncManagerNewActiveSyncerAfterDisconnect ensures that we can regain an
// active syncer after losing one due to the peer disconnecting.
func TestSyncManagerNewActiveSyncerAfterDisconnect(t *testing.T) {
	t.Parallel()

	// We'll create our test sync manager to have two active syncers.
	syncMgr := newTestSyncManager(2)
	syncMgr.Start()
	defer syncMgr.Stop()

	// The first will be an active syncer that performs a historical sync
	// since it is the first one registered with the SyncManager.
	historicalSyncPeer := randPeer(t, syncMgr.quit)
	syncMgr.InitSyncState(historicalSyncPeer)
	historicalSyncer := assertSyncerExistence(t, syncMgr, historicalSyncPeer)
	assertTransitionToChansSynced(t, historicalSyncer, historicalSyncPeer)
	assertActiveGossipTimestampRange(t, historicalSyncPeer)
	assertSyncerStatus(t, historicalSyncer, chansSynced, ActiveSync)

	// Then, we'll create the second active syncer, which is the one we'll
	// disconnect.
	activeSyncPeer := randPeer(t, syncMgr.quit)
	syncMgr.InitSyncState(activeSyncPeer)
	activeSyncer := assertSyncerExistence(t, syncMgr, activeSyncPeer)
	assertActiveGossipTimestampRange(t, activeSyncPeer)
	assertSyncerStatus(t, activeSyncer, chansSynced, ActiveSync)

	// It will then be torn down to simulate a disconnection. Since there
	// are no other candidate syncers available, the active syncer won't be
	// replaced.
	syncMgr.PruneSyncState(activeSyncPeer.PubKey())

	// Then, we'll start our active syncer again, but this time we'll also
	// have a passive syncer available to replace the active syncer after
	// the peer disconnects.
	syncMgr.InitSyncState(activeSyncPeer)
	activeSyncer = assertSyncerExistence(t, syncMgr, activeSyncPeer)
	assertActiveGossipTimestampRange(t, activeSyncPeer)
	assertSyncerStatus(t, activeSyncer, chansSynced, ActiveSync)

	// Create our second peer, which should be initialized as a passive
	// syncer.
	newActiveSyncPeer := randPeer(t, syncMgr.quit)
	syncMgr.InitSyncState(newActiveSyncPeer)
	newActiveSyncer := assertSyncerExistence(t, syncMgr, newActiveSyncPeer)
	assertSyncerStatus(t, newActiveSyncer, chansSynced, PassiveSync)

	// Disconnect our active syncer, which should trigger the SyncManager to
	// replace it with our passive syncer.
	go syncMgr.PruneSyncState(activeSyncPeer.PubKey())
	assertPassiveSyncerTransition(t, newActiveSyncer, newActiveSyncPeer)
}

// TestSyncManagerReplacesOversizedHistoricalSyncer ensures that a peer which
// exceeds the channel range limit is kept connected while another peer takes
// over the initial historical sync.
func TestSyncManagerReplacesOversizedHistoricalSyncer(t *testing.T) {
	t.Parallel()

	syncMgr := newTestSyncManager(2)
	syncMgr.Start()
	defer syncMgr.Stop()

	oversizedPeer := randPeer(t, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(oversizedPeer))
	oversizedSyncer := assertSyncerExistence(t, syncMgr, oversizedPeer)

	var query *lnwire.QueryChannelRange
	select {
	case msg := <-oversizedPeer.sentMsgs:
		var ok bool
		query, ok = msg.(*lnwire.QueryChannelRange)
		require.True(t, ok)

	case <-time.After(time.Second):
		t.Fatal("expected initial channel range query")
	}

	require.Eventually(t, func() bool {
		return oversizedSyncer.syncState() == waitingQueryRangeReply
	}, time.Second, 10*time.Millisecond)

	replacementPeer := randPeer(t, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(replacementPeer))
	assertNoMsgSent(t, replacementPeer)

	// Leave room for no more SCIDs, then send one additional SCID through
	// the public message path.
	oversizedSyncer.numChanRangeReplySCIDsRcvd = maxChanRangeReplySCIDs
	err := oversizedSyncer.ProcessQueryMsg(&lnwire.ReplyChannelRange{
		ChainHash:        query.ChainHash,
		FirstBlockHeight: query.FirstBlockHeight,
		NumBlocks:        query.NumBlocks,
		EncodingType:     lnwire.EncodingSortedPlain,
		ShortChanIDs: []lnwire.ShortChannelID{{
			BlockHeight: query.FirstBlockHeight,
		}},
	}, nil)
	require.NoError(t, err)

	select {
	case msg := <-replacementPeer.sentMsgs:
		_, ok := msg.(*lnwire.QueryChannelRange)
		require.True(t, ok)

	case <-time.After(time.Second):
		t.Fatal("expected replacement channel range query")
	}

	require.False(t, oversizedPeer.disconnected.Load())
	require.Eventually(t, func() bool {
		return oversizedSyncer.syncState() == chansSynced
	}, time.Second, 10*time.Millisecond)

	// The failed peer remains ineligible for the next scheduled pick. The
	// replacement is still waiting for its reply, so the failed peer would
	// otherwise be the only eligible candidate.
	historicalTicker, isForce :=
		syncMgr.cfg.HistoricalSyncTicker.(*ticker.Force)
	require.True(t, isForce)
	historicalTicker.Force <- time.Time{}
	assertNoMsgSent(t, oversizedPeer)

	_, ok := syncMgr.GossipSyncer(oversizedPeer.PubKey())
	require.True(t, ok)
	require.NoError(
		t, oversizedSyncer.ProcessSyncTransition(
			oversizedSyncer.SyncType(),
		),
	)
}

// TestSyncManagerAcksFailureBeforeReplacement ensures that a failed syncer
// only waits for the manager to detach its completion signal, not for
// replacement selection.
func TestSyncManagerAcksFailureBeforeReplacement(t *testing.T) {
	t.Parallel()

	syncMgr := newTestSyncManager(2)
	syncMgr.Start()
	defer syncMgr.Stop()

	failedPeer := randPeer(t, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(failedPeer))
	failedSyncer := assertSyncerExistence(t, syncMgr, failedPeer)

	select {
	case <-failedPeer.sentMsgs:
	case <-time.After(time.Second):
		t.Fatal("expected initial channel range query")
	}

	replacementPeer := randPeer(t, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(replacementPeer))
	assertNoMsgSent(t, replacementPeer)

	// Hold the lock used by replacement selection. The failure report must
	// still return because the manager acknowledges it before taking this
	// lock to choose another peer.
	syncMgr.syncersMu.Lock()
	reported := make(chan struct{})
	go func() {
		syncMgr.reportHistoricalSyncFailure(
			failedSyncer, errInvalidChanRangeReply,
		)
		close(reported)
	}()

	var acknowledged bool
	select {
	case <-reported:
		acknowledged = true
	case <-time.After(time.Second):
	}
	syncMgr.syncersMu.Unlock()

	require.True(t, acknowledged, "failure report awaited replacement")
}

// TestSyncManagerCompletesInitialSyncBeforeReusingPeer ensures that a
// scheduled historical sync doesn't reuse the initial syncer before its
// ready completion has been handled. The manager must consume the
// completion first, which activates the peer as an active gossip syncer,
// rather than sending it a second channel range query.
func TestSyncManagerCompletesInitialSyncBeforeReusingPeer(t *testing.T) {
	t.Parallel()

	syncMgr := newTestSyncManager(1)
	syncMgr.Start()
	defer syncMgr.Stop()

	// The only connected peer becomes the initial historical syncer.
	peer := randPeer(t, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(peer))
	s := assertSyncerExistence(t, syncMgr, peer)
	assertSyncerStatus(t, s, waitingQueryRangeReply, PassiveSync)

	// Hold the lock guarding candidate selection, so the manager blocks
	// inside forceHistoricalSync after the ticker is received. The
	// initial historical sync then completes, and the graph is marked
	// as synced, all while the completion signal remains unconsumed.
	syncMgr.syncersMu.Lock()

	historicalTicker, isForce :=
		syncMgr.cfg.HistoricalSyncTicker.(*ticker.Force)
	require.True(t, isForce)
	historicalTicker.Force <- time.Time{}

	assertTransitionToChansSynced(t, s, peer)
	require.True(t, syncMgr.IsGraphSynced())
	syncMgr.syncersMu.Unlock()

	// The peer must not receive a second channel range query. Instead,
	// the completion is handled first, activating the syncer so we
	// receive new graph updates at tip.
	assertActiveGossipTimestampRange(t, peer)
	assertNoMsgSent(t, peer)
	assertSyncerStatus(t, s, chansSynced, ActiveSync)
}

// TestSyncManagerRetainsFailureAcrossReconnect ensures that reconnecting does
// not bypass the failed peer's bounded exclusion.
func TestSyncManagerRetainsFailureAcrossReconnect(t *testing.T) {
	t.Parallel()

	syncMgr := newTestSyncManager(1)
	syncMgr.Start()
	defer syncMgr.Stop()

	pubKey := randPubKey(t)
	failedPeer := peerWithPubkey(pubKey, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(failedPeer))
	failedSyncer := assertSyncerExistence(t, syncMgr, failedPeer)

	select {
	case <-failedPeer.sentMsgs:
	case <-time.After(time.Second):
		t.Fatal("expected initial channel range query")
	}

	syncMgr.reportHistoricalSyncFailure(
		failedSyncer, errInvalidChanRangeReply,
	)
	syncMgr.PruneSyncState(failedPeer.PubKey())

	reconnectedPeer := peerWithPubkey(pubKey, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(reconnectedPeer))
	assertNoMsgSent(t, reconnectedPeer)

	historicalTicker, isForce :=
		syncMgr.cfg.HistoricalSyncTicker.(*ticker.Force)
	require.True(t, isForce)

	// The next scheduled attempt consumes the exclusion. A later attempt
	// can retry the peer, so the exclusion does not become a ban.
	historicalTicker.Force <- time.Time{}
	assertNoMsgSent(t, reconnectedPeer)
	historicalTicker.Force <- time.Time{}
	assertMsgSent(t, reconnectedPeer, &lnwire.QueryChannelRange{
		FirstBlockHeight: 0,
		NumBlocks:        latestKnownHeight,
		QueryOptions:     lnwire.NewTimestampQueryOption(),
	})
}

// TestSyncManagerStartsLateHistoricalReplacement ensures that a healthy
// peer connecting after a replacement-less historical sync failure is
// used for a new attempt right away, rather than waiting for the next
// scheduled tick.
func TestSyncManagerStartsLateHistoricalReplacement(t *testing.T) {
	t.Parallel()

	syncMgr := newTestSyncManager(1)
	syncMgr.Start()
	defer syncMgr.Stop()

	// Peer A is the only connected peer, so it becomes the initial
	// historical syncer.
	failedPubKey := randPubKey(t)
	peerA := peerWithPubkey(failedPubKey, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(peerA))
	syncerA := assertSyncerExistence(t, syncMgr, peerA)

	var query *lnwire.QueryChannelRange
	select {
	case msg := <-peerA.sentMsgs:
		var ok bool
		query, ok = msg.(*lnwire.QueryChannelRange)
		require.True(t, ok)

	case <-time.After(time.Second):
		t.Fatal("expected initial channel range query")
	}

	require.Eventually(t, func() bool {
		return syncerA.syncState() == waitingQueryRangeReply
	}, time.Second, 10*time.Millisecond)

	// Deliver a reply that starts below the queried range, which
	// fails the attempt through the recovery path while keeping the
	// connection.
	err := syncerA.ProcessQueryMsg(&lnwire.ReplyChannelRange{
		ChainHash:        query.ChainHash,
		FirstBlockHeight: query.FirstBlockHeight - 1,
		NumBlocks:        query.NumBlocks,
		EncodingType:     lnwire.EncodingSortedPlain,
	}, nil)
	require.NoError(t, err)

	require.Eventually(t, func() bool {
		return syncerA.syncState() == chansSynced
	}, time.Second, 10*time.Millisecond)
	require.False(t, syncMgr.IsGraphSynced())

	// A healthy peer connecting now must receive the historical sync
	// query immediately, even though the failed peer remains
	// registered and no replacement could be found at failure time.
	peerB := randPeer(t, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(peerB))
	select {
	case msg := <-peerB.sentMsgs:
		_, ok := msg.(*lnwire.QueryChannelRange)
		require.True(t, ok)

	case <-time.After(time.Second):
		t.Fatal("expected late replacement to start historical sync")
	}

	// The failed peer's key remains excluded from immediate retries, so
	// a reconnect of the same peer must not restart a historical sync
	// before the exclusion is consumed.
	syncMgr.PruneSyncState(peerA.PubKey())
	reconnectedPeer := peerWithPubkey(failedPubKey, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(reconnectedPeer))
	assertNoMsgSent(t, reconnectedPeer)
}

// TestSyncManagerIgnoresStaleHistoricalSyncFailure ensures that a delayed
// failure from an old connection cannot be applied to a new syncer for the
// same peer.
func TestSyncManagerIgnoresStaleHistoricalSyncFailure(t *testing.T) {
	t.Parallel()

	syncMgr := newTestSyncManager(2)
	syncMgr.Start()
	defer syncMgr.Stop()

	pubKey := randPubKey(t)
	oldPeer := peerWithPubkey(pubKey, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(oldPeer))
	oldSyncer := assertSyncerExistence(t, syncMgr, oldPeer)

	select {
	case <-oldPeer.sentMsgs:
	case <-time.After(time.Second):
		t.Fatal("expected initial channel range query")
	}

	syncMgr.PruneSyncState(oldPeer.PubKey())

	newPeer := peerWithPubkey(pubKey, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(newPeer))
	newSyncer := assertSyncerExistence(t, syncMgr, newPeer)

	select {
	case <-newPeer.sentMsgs:
	case <-time.After(time.Second):
		t.Fatal("expected reconnected channel range query")
	}

	// Deliver an old instance's failure after a replacement with the same
	// peer key becomes the tracked historical syncer.
	syncMgr.reportHistoricalSyncFailure(oldSyncer, errInvalidChanRangeReply)

	replacementPeer := randPeer(t, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(replacementPeer))
	syncMgr.PruneSyncState(newPeer.PubKey())

	select {
	case msg := <-replacementPeer.sentMsgs:
		_, ok := msg.(*lnwire.QueryChannelRange)
		require.True(t, ok)

	case <-time.After(time.Second):
		t.Fatal("expected replacement channel range query")
	}

	require.NotSame(t, oldSyncer, newSyncer)
}

// TestSyncManagerRotateActiveSyncerCandidate tests that we can successfully
// rotate our active syncers after a certain interval.
func TestSyncManagerRotateActiveSyncerCandidate(t *testing.T) {
	t.Parallel()

	// We'll create our sync manager with three active syncers.
	syncMgr := newTestSyncManager(1)
	syncMgr.Start()
	defer syncMgr.Stop()

	// The first syncer registered always performs a historical sync.
	activeSyncPeer := randPeer(t, syncMgr.quit)
	syncMgr.InitSyncState(activeSyncPeer)
	activeSyncer := assertSyncerExistence(t, syncMgr, activeSyncPeer)
	assertTransitionToChansSynced(t, activeSyncer, activeSyncPeer)
	assertActiveGossipTimestampRange(t, activeSyncPeer)
	assertSyncerStatus(t, activeSyncer, chansSynced, ActiveSync)

	// We'll send a tick to force a rotation. Since there aren't any
	// candidates, none of the active syncers will be rotated.
	syncMgr.cfg.RotateTicker.(*ticker.Force).Force <- time.Time{}
	assertNoMsgSent(t, activeSyncPeer)
	assertSyncerStatus(t, activeSyncer, chansSynced, ActiveSync)

	// We'll then go ahead and add a passive syncer.
	passiveSyncPeer := randPeer(t, syncMgr.quit)
	syncMgr.InitSyncState(passiveSyncPeer)
	passiveSyncer := assertSyncerExistence(t, syncMgr, passiveSyncPeer)
	assertSyncerStatus(t, passiveSyncer, chansSynced, PassiveSync)

	// We'll force another rotation - this time, since we have a passive
	// syncer available, they should be rotated.
	syncMgr.cfg.RotateTicker.(*ticker.Force).Force <- time.Time{}

	// The transition from an active syncer to a passive syncer causes the
	// peer to send out a new GossipTimestampRange in the past so that they
	// don't receive new graph updates.
	assertActiveSyncerTransition(t, activeSyncer, activeSyncPeer)

	// The transition from a passive syncer to an active syncer causes the
	// peer to send a new GossipTimestampRange with the current timestamp to
	// signal that they would like to receive new graph updates from their
	// peers. This will also cause the gossip syncer to redo its state
	// machine, starting from its initial syncingChans state. We'll then
	// need to transition it to its final chansSynced state to ensure the
	// next syncer is properly started in the round-robin.
	assertPassiveSyncerTransition(t, passiveSyncer, passiveSyncPeer)
}

// TestSyncManagerNoInitialHistoricalSync ensures no initial sync is attempted
// when NumActiveSyncers is set to 0.
func TestSyncManagerNoInitialHistoricalSync(t *testing.T) {
	t.Parallel()

	syncMgr := newTestSyncManager(0)
	syncMgr.Start()
	defer syncMgr.Stop()

	// We should not expect any messages from the peer.
	peer := randPeer(t, syncMgr.quit)
	err := syncMgr.InitSyncState(peer)
	require.NoError(t, err)
	assertNoMsgSent(t, peer)

	// Force the historical syncer to tick. This shouldn't happen normally
	// since the ticker is never started. However, we will test that even if
	// this were to occur that a historical sync does not progress.
	syncMgr.cfg.HistoricalSyncTicker.(*ticker.Force).Force <- time.Time{}

	assertNoMsgSent(t, peer)
	s := assertSyncerExistence(t, syncMgr, peer)
	assertSyncerStatus(t, s, chansSynced, PassiveSync)
}

// TestSyncManagerInitialHistoricalSync ensures that we only attempt a single
// historical sync during the SyncManager's startup. If the peer corresponding
// to the initial historical syncer disconnects, we should attempt to find a
// replacement.
func TestSyncManagerInitialHistoricalSync(t *testing.T) {
	t.Parallel()

	syncMgr := newTestSyncManager(1)

	// The graph should not be considered as synced since the sync manager
	// has yet to start.
	if syncMgr.IsGraphSynced() {
		t.Fatal("expected graph to not be considered as synced")
	}

	syncMgr.Start()
	defer syncMgr.Stop()

	// We should expect to see a QueryChannelRange message with a
	// FirstBlockHeight of the genesis block, signaling that an initial
	// historical sync is being attempted.
	peer := randPeer(t, syncMgr.quit)
	syncMgr.InitSyncState(peer)
	assertMsgSent(t, peer, &lnwire.QueryChannelRange{
		FirstBlockHeight: 0,
		NumBlocks:        latestKnownHeight,
		QueryOptions:     lnwire.NewTimestampQueryOption(),
	})

	// The graph should not be considered as synced since the initial
	// historical sync has not finished.
	if syncMgr.IsGraphSynced() {
		t.Fatal("expected graph to not be considered as synced")
	}

	// If an additional peer connects, then another historical sync should
	// not be attempted.
	finalHistoricalPeer := randPeer(t, syncMgr.quit)
	syncMgr.InitSyncState(finalHistoricalPeer)
	finalHistoricalSyncer := assertSyncerExistence(t, syncMgr, finalHistoricalPeer)
	assertNoMsgSent(t, finalHistoricalPeer)

	// If we disconnect the peer performing the initial historical sync, a
	// new one should be chosen.
	syncMgr.PruneSyncState(peer.PubKey())

	// Complete the initial historical sync by transitionining the syncer to
	// its final chansSynced state. The graph should be considered as synced
	// after the fact.
	assertTransitionToChansSynced(t, finalHistoricalSyncer, finalHistoricalPeer)
	if !syncMgr.IsGraphSynced() {
		t.Fatal("expected graph to be considered as synced")
	}
	// The historical syncer should be active after the sync completes.
	assertActiveGossipTimestampRange(t, finalHistoricalPeer)

	// Once the initial historical sync has succeeded, another one should
	// not be attempted by disconnecting the peer who performed it.
	extraPeer := randPeer(t, syncMgr.quit)
	syncMgr.InitSyncState(extraPeer)

	// Pruning the first peer will cause the passive peer to send an active
	// gossip timestamp msg, which we must consume asynchronously for the
	// call to return.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		assertActiveGossipTimestampRange(t, extraPeer)
	}()
	syncMgr.PruneSyncState(finalHistoricalPeer.PubKey())
	wg.Wait()

	// No further messages should be sent.
	assertNoMsgSent(t, extraPeer)
}

// TestSyncManagerHistoricalSyncOnReconnect tests that the sync manager will
// re-trigger a historical sync when a new peer connects after a historical
// sync has completed, but we have lost all peers.
func TestSyncManagerHistoricalSyncOnReconnect(t *testing.T) {
	t.Parallel()

	syncMgr := newTestSyncManager(2)
	syncMgr.Start()
	defer syncMgr.Stop()

	// We should expect to see a QueryChannelRange message with a
	// FirstBlockHeight of the genesis block, signaling that an initial
	// historical sync is being attempted.
	peer := randPeer(t, syncMgr.quit)
	syncMgr.InitSyncState(peer)
	s := assertSyncerExistence(t, syncMgr, peer)
	assertTransitionToChansSynced(t, s, peer)
	assertActiveGossipTimestampRange(t, peer)
	assertSyncerStatus(t, s, chansSynced, ActiveSync)

	// Now that the historical sync is completed, we prune the syncer,
	// simulating all peers having disconnected.
	syncMgr.PruneSyncState(peer.PubKey())

	// If a new peer now connects, then another historical sync should
	// be attempted. This is to ensure we get an up-to-date graph if we
	// haven't had any peers for a time.
	nextPeer := randPeer(t, syncMgr.quit)
	syncMgr.InitSyncState(nextPeer)
	s1 := assertSyncerExistence(t, syncMgr, nextPeer)
	assertTransitionToChansSynced(t, s1, nextPeer)
	assertActiveGossipTimestampRange(t, nextPeer)
	assertSyncerStatus(t, s1, chansSynced, ActiveSync)
}

// TestSyncManagerForceHistoricalSync ensures that we can perform routine
// historical syncs whenever the HistoricalSyncTicker fires.
func TestSyncManagerForceHistoricalSync(t *testing.T) {
	t.Parallel()

	syncMgr := newTestSyncManager(1)
	syncMgr.Start()
	defer syncMgr.Stop()

	// We should expect to see a QueryChannelRange message with a
	// FirstBlockHeight of the genesis block, signaling that a historical
	// sync is being attempted.
	peer := randPeer(t, syncMgr.quit)
	syncMgr.InitSyncState(peer)
	assertMsgSent(t, peer, &lnwire.QueryChannelRange{
		FirstBlockHeight: 0,
		NumBlocks:        latestKnownHeight,
		QueryOptions:     lnwire.NewTimestampQueryOption(),
	})

	// If an additional peer connects, then a historical sync should not be
	// attempted again.
	extraPeer := randPeer(t, syncMgr.quit)
	syncMgr.InitSyncState(extraPeer)
	assertNoMsgSent(t, extraPeer)

	// Then, we'll send a tick to force a historical sync. This should
	// trigger the extra peer to also perform a historical sync since the
	// first peer is not eligible due to not being in a chansSynced state.
	syncMgr.cfg.HistoricalSyncTicker.(*ticker.Force).Force <- time.Time{}
	assertMsgSent(t, extraPeer, &lnwire.QueryChannelRange{
		FirstBlockHeight: 0,
		NumBlocks:        latestKnownHeight,
		QueryOptions:     lnwire.NewTimestampQueryOption(),
	})
}

// TestSyncManagerGraphSyncedAfterHistoricalSyncReplacement ensures that the
// sync manager properly marks the graph as synced given that our initial
// historical sync has stalled, but a replacement has fully completed.
func TestSyncManagerGraphSyncedAfterHistoricalSyncReplacement(t *testing.T) {
	t.Parallel()

	syncMgr := newTestSyncManager(1)
	syncMgr.Start()
	defer syncMgr.Stop()

	// We should expect to see a QueryChannelRange message with a
	// FirstBlockHeight of the genesis block, signaling that an initial
	// historical sync is being attempted.
	peer := randPeer(t, syncMgr.quit)
	syncMgr.InitSyncState(peer)
	assertMsgSent(t, peer, &lnwire.QueryChannelRange{
		FirstBlockHeight: 0,
		NumBlocks:        latestKnownHeight,
		QueryOptions:     lnwire.NewTimestampQueryOption(),
	})

	// The graph should not be considered as synced since the initial
	// historical sync has not finished.
	if syncMgr.IsGraphSynced() {
		t.Fatal("expected graph to not be considered as synced")
	}

	// If an additional peer connects, then another historical sync should
	// not be attempted.
	finalHistoricalPeer := randPeer(t, syncMgr.quit)
	syncMgr.InitSyncState(finalHistoricalPeer)
	finalHistoricalSyncer := assertSyncerExistence(t, syncMgr, finalHistoricalPeer)
	assertNoMsgSent(t, finalHistoricalPeer)

	// To simulate that our initial historical sync has stalled, we'll force
	// a historical sync with the new peer to ensure it is replaced.
	syncMgr.cfg.HistoricalSyncTicker.(*ticker.Force).Force <- time.Time{}

	// The graph should still not be considered as synced since the
	// replacement historical sync has not finished.
	if syncMgr.IsGraphSynced() {
		t.Fatal("expected graph to not be considered as synced")
	}

	// Complete the replacement historical sync by transitioning the syncer
	// to its final chansSynced state. The graph should be considered as
	// synced after the fact.
	assertTransitionToChansSynced(t, finalHistoricalSyncer, finalHistoricalPeer)
	if !syncMgr.IsGraphSynced() {
		t.Fatal("expected graph to be considered as synced")
	}
}

// TestSyncManagerWaitUntilInitialHistoricalSync ensures that no GossipSyncers
// are initialized as ActiveSync until the initial historical sync has been
// completed. Once it does, the pending GossipSyncers should be transitioned to
// ActiveSync.
func TestSyncManagerWaitUntilInitialHistoricalSync(t *testing.T) {
	t.Parallel()

	const numActiveSyncers = 2

	// We'll start by creating our test sync manager which will hold up to
	// 2 active syncers.
	syncMgr := newTestSyncManager(numActiveSyncers)
	syncMgr.Start()
	defer syncMgr.Stop()

	// We'll go ahead and create our syncers.
	peers := make([]*mockPeer, 0, numActiveSyncers)
	syncers := make([]*GossipSyncer, 0, numActiveSyncers)
	for i := 0; i < numActiveSyncers; i++ {
		peer := randPeer(t, syncMgr.quit)
		peers = append(peers, peer)

		syncMgr.InitSyncState(peer)
		s := assertSyncerExistence(t, syncMgr, peer)
		syncers = append(syncers, s)

		// The first one always attempts a historical sync. We won't
		// transition it to chansSynced to ensure the remaining syncers
		// aren't started as active.
		if i == 0 {
			assertSyncerStatus(
				t, s, waitingQueryRangeReply, PassiveSync,
			)
			continue
		}

		// The rest should remain in a passive and chansSynced state,
		// and they should be queued to transition to active once the
		// initial historical sync is completed.
		assertNoMsgSent(t, peer)
		assertSyncerStatus(t, s, chansSynced, PassiveSync)
	}

	// To ensure we don't transition any pending active syncers that have
	// previously disconnected, we'll disconnect the last one.
	stalePeer := peers[numActiveSyncers-1]
	syncMgr.PruneSyncState(stalePeer.PubKey())

	// Then, we'll complete the initial historical sync by transitioning the
	// historical syncer to its final chansSynced state. This should trigger
	// all of the pending active syncers to transition, except for the one
	// we disconnected.
	assertTransitionToChansSynced(t, syncers[0], peers[0])
	for i, s := range syncers {
		if i == numActiveSyncers-1 {
			assertNoMsgSent(t, peers[i])
			continue
		}
		assertPassiveSyncerTransition(t, s, peers[i])
	}
}

// assertNoMsgSent is a helper function that ensures a peer hasn't sent any
// messages.
func assertNoMsgSent(t *testing.T, peer *mockPeer) {
	t.Helper()

	select {
	case msg := <-peer.sentMsgs:
		t.Fatalf("peer %x sent unexpected message %v", peer.PubKey(),
			spew.Sdump(msg))
	case <-time.After(time.Second):
	}
}

// assertMsgSent asserts that the peer has sent the given message.
func assertMsgSent(t *testing.T, peer *mockPeer, msg lnwire.Message) {
	t.Helper()

	var msgSent lnwire.Message
	select {
	case msgSent = <-peer.sentMsgs:
	case <-time.After(time.Second):
		t.Fatalf("expected peer %x to send %T message", peer.PubKey(),
			msg)
	}

	if !reflect.DeepEqual(msgSent, msg) {
		t.Fatalf("expected peer %x to send message: %v\ngot: %v",
			peer.PubKey(), spew.Sdump(msg), spew.Sdump(msgSent))
	}
}

// assertActiveGossipTimestampRange is a helper function that ensures a peer has
// sent a lnwire.GossipTimestampRange message indicating that it would like to
// receive new graph updates.
func assertActiveGossipTimestampRange(t *testing.T, peer *mockPeer) {
	t.Helper()

	var msgSent lnwire.Message
	select {
	case msgSent = <-peer.sentMsgs:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected peer %x to send lnwire.GossipTimestampRange "+
			"message", peer.PubKey())
	}

	msg, ok := msgSent.(*lnwire.GossipTimestampRange)
	if !ok {
		t.Fatalf("expected peer %x to send %T message", peer.PubKey(),
			msg)
	}
	if msg.FirstTimestamp == 0 {
		t.Fatalf("expected *lnwire.GossipTimestampRange message with " +
			"non-zero FirstTimestamp")
	}
	if msg.TimestampRange == 0 {
		t.Fatalf("expected *lnwire.GossipTimestampRange message with " +
			"non-zero TimestampRange")
	}
}

// assertSyncerExistence asserts that a GossipSyncer exists for the given peer.
func assertSyncerExistence(t *testing.T, syncMgr *SyncManager,
	peer *mockPeer) *GossipSyncer {

	t.Helper()

	s, ok := syncMgr.GossipSyncer(peer.PubKey())
	if !ok {
		t.Fatalf("gossip syncer for peer %x not found", peer.PubKey())
	}

	return s
}

// assertSyncerStatus asserts that the gossip syncer for the given peer matches
// the expected sync state and type.
func assertSyncerStatus(t *testing.T, s *GossipSyncer, syncState syncerState,
	syncType SyncerType) {

	t.Helper()

	// We'll check the status of our syncer within a WaitPredicate as some
	// sync transitions might cause this to be racy.
	err := wait.NoError(func() error {
		state := s.syncState()
		if s.syncState() != syncState {
			return fmt.Errorf("expected syncState %v for peer "+
				"%x, got %v", syncState, s.cfg.peerPub, state)
		}

		typ := s.SyncType()
		if s.SyncType() != syncType {
			return fmt.Errorf("expected syncType %v for peer "+
				"%x, got %v", syncType, s.cfg.peerPub, typ)
		}

		return nil
	}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
}

// assertTransitionToChansSynced asserts the transition of an ActiveSync
// GossipSyncer to its final chansSynced state.
func assertTransitionToChansSynced(t *testing.T, s *GossipSyncer, peer *mockPeer) {
	t.Helper()

	query := &lnwire.QueryChannelRange{
		FirstBlockHeight: 0,
		NumBlocks:        latestKnownHeight,
		QueryOptions:     lnwire.NewTimestampQueryOption(),
	}
	assertMsgSent(t, peer, query)

	require.Eventually(t, func() bool {
		return s.syncState() == waitingQueryRangeReply
	}, time.Second, 500*time.Millisecond)

	require.NoError(t, s.ProcessQueryMsg(&lnwire.ReplyChannelRange{
		ChainHash:        query.ChainHash,
		FirstBlockHeight: query.FirstBlockHeight,
		NumBlocks:        query.NumBlocks,
		Complete:         1,
	}, nil))

	chanSeries := s.cfg.channelSeries.(*mockChannelGraphTimeSeries)

	select {
	case <-chanSeries.filterReq:
		chanSeries.filterResp <- nil
	case <-time.After(2 * time.Second):
		t.Fatal("expected to receive FilterKnownChanIDs request")
	}

	err := wait.NoError(func() error {
		state := syncerState(atomic.LoadUint32(&s.state))
		if state != chansSynced {
			return fmt.Errorf("expected syncerState %v, got %v",
				chansSynced, state)
		}

		return nil
	}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
}

// assertPassiveSyncerTransition asserts that a gossip syncer goes through all
// of its expected steps when transitioning from passive to active.
func assertPassiveSyncerTransition(t *testing.T, s *GossipSyncer, peer *mockPeer) {

	t.Helper()

	assertActiveGossipTimestampRange(t, peer)
	assertSyncerStatus(t, s, chansSynced, ActiveSync)
}

// assertActiveSyncerTransition asserts that a gossip syncer goes through all of
// its expected steps when transitioning from active to passive.
func assertActiveSyncerTransition(t *testing.T, s *GossipSyncer, peer *mockPeer) {
	t.Helper()

	assertMsgSent(t, peer, &lnwire.GossipTimestampRange{
		FirstTimestamp: uint32(zeroTimestamp.Unix()),
		TimestampRange: 0,
	})
	assertSyncerStatus(t, s, chansSynced, PassiveSync)
}

// TestSizeableMessage is a test implementation of lnwire.SizeableMessage.
type TestSizeableMessage struct {
	size    uint32
	sizeErr error
}

// Decode implements the lnwire.Message interface.
func (m *TestSizeableMessage) Decode(r io.Reader, pver uint32) error {
	return nil
}

// Encode implements the lnwire.Message interface.
func (m *TestSizeableMessage) Encode(w *bytes.Buffer, pver uint32) error {
	return nil
}

// MsgType implements the lnwire.Message interface.
func (m *TestSizeableMessage) MsgType() lnwire.MessageType {
	// Use a custom message type for testing purposes.
	return lnwire.MessageType(9999)
}

// SerializedSize implements the lnwire.SizeableMessage interface.
func (m *TestSizeableMessage) SerializedSize() (uint32, error) {
	if m.sizeErr != nil {
		return 0, m.sizeErr
	}

	return m.size, nil
}

// TestDeriveRateLimitReservation tests that the
// SyncManager.deriveRateLimitReservation method correctly computes delays based
// on message size.
func TestDeriveRateLimitReservation(t *testing.T) {
	// Define standard test parameters for rate limiting.
	bytesPerSec := uint64(1000) // 1000 bytes/second
	bytesBurst := uint64(100)   // 100 bytes burst capacity

	// Helper to create a fresh SyncManager with a clean rate limiter.
	newSyncManager := func(perSec, burst uint64) *SyncManager {
		limiter := rate.NewLimiter(rate.Limit(perSec), int(burst))
		return &SyncManager{
			rateLimiter: limiter,
		}
	}

	// Test sequential messages causing increasing delays - this is the core
	// property of the rate limiting mechanism.
	t.Run("sequential messages have increasing delays", func(t *testing.T) {
		sm := newSyncManager(bytesPerSec, bytesBurst)

		// Send a series of messages that exactly consume the burst
		// limit to make the behavior predictable.
		msg := &TestSizeableMessage{
			size: uint32(bytesBurst),
		}

		// First message should have no delay as it fits within burst.
		delay1, err := deriveRateLimitReservation(sm.rateLimiter, msg)
		require.NoError(t, err)
		require.Equal(
			t, time.Duration(0), delay1.Delay(), "first message "+
				"should have no delay",
		)

		// Second message should have a non-zero delay as the token
		// bucket is now depleted.
		delay2, err := deriveRateLimitReservation(sm.rateLimiter, msg)
		require.NoError(t, err)
		require.True(
			t, delay2.Delay() > 0, "second message should have "+
				"non-zero delay, got: %s", delay2,
		)

		// Third message should have an even longer delay since the
		// token bucket is still refilling at a constant rate.
		delay3, err := deriveRateLimitReservation(sm.rateLimiter, msg)
		require.NoError(t, err)
		require.True(t, delay3.Delay() > delay2.Delay(), "third "+
			"message should have longer delay than second: %s > %s",
			delay3, delay2)

		// The expected theoretical delay when sending messages at
		// exactly the burst size should be approximately 100ms with our
		// parameters.
		expectedDelay := time.Duration(
			float64(msg.size) / float64(bytesPerSec) * float64(time.Second), //nolint:ll
		)

		// Check that delays are increasing in a coherent manner.
		t.Logf("Delay sequence: %s → %s → %s (expected "+
			"theoretical: %s)", delay1.Delay(), delay2.Delay(),
			delay3.Delay(), expectedDelay)
	})

	// Test handling of errors from SerializedSize.
	t.Run("propagates serialization errors", func(t *testing.T) {
		sm := newSyncManager(bytesPerSec, bytesBurst)

		// Create a test message that returns an error from
		// SerializedSize.
		errMsg := fmt.Errorf("failed to serialize message")
		msg := &TestSizeableMessage{
			sizeErr: errMsg,
		}

		// The error should propagate through
		// deriveRateLimitReservation.
		_, err := deriveRateLimitReservation(sm.rateLimiter, msg)
		require.Error(t, err)
		require.Equal(
			t, errMsg, err, "Error should be propagated unchanged",
		)
	})

	// Test that message size affects delay.
	t.Run("larger messages have longer delays", func(t *testing.T) {
		// Create a rate limiter with a known burst size.
		sm := newSyncManager(bytesPerSec, bytesBurst)

		// First, empty the token bucket with a message exactly at the
		// burst size.
		initialMsg := &TestSizeableMessage{
			size: uint32(bytesBurst),
		}
		_, err := deriveRateLimitReservation(sm.rateLimiter, initialMsg)
		require.NoError(t, err)

		// Now send two messages of different sizes and compare their
		// delays.
		smallMsg := &TestSizeableMessage{
			size: 50,
		}
		largeMsg := &TestSizeableMessage{
			size: 200,
		}

		// Send the small message first.
		smallDelay, err := deriveRateLimitReservation(
			sm.rateLimiter, smallMsg,
		)
		require.NoError(t, err)

		// Reset the limiter to the same state, then empty the bucket.
		sm.rateLimiter = rate.NewLimiter(
			rate.Limit(bytesPerSec), int(bytesBurst),
		)
		_, err = deriveRateLimitReservation(sm.rateLimiter, initialMsg)
		require.NoError(t, err)

		// Now send the large message.
		largeDelay, err := deriveRateLimitReservation(
			sm.rateLimiter, largeMsg,
		)
		require.NoError(t, err)

		// The large message should have a longer delay than the small
		// one.
		require.True(
			t, largeDelay.Delay() > smallDelay.Delay(),
			"large message (size %d) should have longer delay "+
				"(%s) than small message (size %d, delay %s)",
			largeMsg.size, largeDelay.Delay(), smallMsg.size,
			smallDelay.Delay())
	})
}

// historicalChanRangeQuery is the QueryChannelRange a syncer of the test
// SyncManager sends to start a historical sync.
func historicalChanRangeQuery() *lnwire.QueryChannelRange {
	return &lnwire.QueryChannelRange{
		FirstBlockHeight: 0,
		NumBlocks:        latestKnownHeight,
		QueryOptions:     lnwire.NewTimestampQueryOption(),
	}
}

// sleepUntil advances the fake clock to the given time and waits for
// everything scheduled up to then to have run.
//
// NOTE: This must be run within a synctest bubble.
func sleepUntil(deadline time.Time) {
	time.Sleep(time.Until(deadline))
	synctest.Wait()
}

// replyChanRange lets the peer of the syncer answer our channel range query in
// full, with the given channels, which are all new to us.
//
// NOTE: This must be run within a synctest bubble.
func replyChanRange(t *testing.T, s *GossipSyncer,
	newChans []lnwire.ShortChannelID) {

	t.Helper()

	replyChanRangeFrom(t, s, 0, newChans)
}

// replyChanRangeStart lets the peer of the syncer start to answer our channel
// range query, with a reply for the first block only, in which it knows of no
// channels.
//
// NOTE: This must be run within a synctest bubble.
func replyChanRangeStart(t *testing.T, s *GossipSyncer) {
	t.Helper()

	query := historicalChanRangeQuery()
	require.NoError(t, s.ProcessQueryMsg(&lnwire.ReplyChannelRange{
		ChainHash:        query.ChainHash,
		FirstBlockHeight: query.FirstBlockHeight,
		NumBlocks:        1,
	}, nil))
	synctest.Wait()
}

// replyChanRangeFrom lets the peer of the syncer complete its answer to our
// channel range query, with a reply which starts at the given block and
// announces the given channels, which are all new to us.
//
// NOTE: This must be run within a synctest bubble.
func replyChanRangeFrom(t *testing.T, s *GossipSyncer, firstHeight uint32,
	newChans []lnwire.ShortChannelID) {

	t.Helper()

	query := historicalChanRangeQuery()
	require.NoError(t, s.ProcessQueryMsg(&lnwire.ReplyChannelRange{
		ChainHash:        query.ChainHash,
		FirstBlockHeight: firstHeight,
		NumBlocks:        query.NumBlocks - firstHeight,
		Complete:         1,
		ShortChanIDs:     newChans,
	}, nil))
	synctest.Wait()

	chanSeries, ok := s.cfg.channelSeries.(*mockChannelGraphTimeSeries)
	require.True(t, ok)

	select {
	case <-chanSeries.filterReq:
		chanSeries.filterResp <- newChans

	default:
		require.FailNow(t, "expected FilterKnownChanIDs request")
	}
	synctest.Wait()
}

// replyShortChanIDsEnd lets the peer of the syncer signal that it completed
// its reply to our QueryShortChanIDs.
//
// NOTE: This must be run within a synctest bubble.
func replyShortChanIDsEnd(t *testing.T, s *GossipSyncer) {
	t.Helper()

	require.NoError(t, s.ProcessQueryMsg(&lnwire.ReplyShortChanIDsEnd{
		Complete: 1,
	}, nil))
	synctest.Wait()
}

// assertChanQuery asserts that the peer was sent a QueryShortChanIDs for the
// given channels.
//
// NOTE: This must be run within a synctest bubble.
func assertChanQuery(t *testing.T, peer *mockPeer,
	chans []lnwire.ShortChannelID) {

	t.Helper()

	synctest.Wait()
	select {
	case msg := <-peer.sentMsgs:
		query, ok := msg.(*lnwire.QueryShortChanIDs)
		require.True(t, ok, "unexpected message %T", msg)
		require.Equal(t, chans, query.ShortChanIDs)

	default:
		require.FailNow(t, "expected QueryShortChanIDs")
	}
}

// testChans returns the given number of channels, in the order in which a
// peer announces them in its reply to a channel range query.
func testChans(num int) []lnwire.ShortChannelID {
	chans := make([]lnwire.ShortChannelID, num)
	for i := range chans {
		chans[i] = lnwire.ShortChannelID{
			BlockHeight: 1,
			TxIndex:     uint32(i + 1),
		}
	}

	return chans
}

// TestSyncManagerReplacesStalledHistoricalSyncer ensures that the initial
// historical sync is continued with another peer once the peer it was started
// with stops answering our queries. Otherwise, the graph is not considered
// synced and no peer is asked for graph updates until the next scheduled
// historical sync. The syncer of the stalled peer must keep waiting for it.
func TestSyncManagerReplacesStalledHistoricalSyncer(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const numActiveSyncers = 2

		syncMgr := newTestSyncManager(numActiveSyncers)
		syncMgr.Start()
		defer syncMgr.Stop()

		// The first peer to connect is chosen for the initial
		// historical sync. It accepts our query but never answers it.
		query := historicalChanRangeQuery()
		stalledPeer := randPeer(t, syncMgr.quit)
		require.NoError(t, syncMgr.InitSyncState(stalledPeer))
		synctest.Wait()
		queryTime := time.Now()

		stalledSyncer := assertSyncerExistence(t, syncMgr, stalledPeer)
		assertMsgSent(t, stalledPeer, query)
		assertSyncerStatus(
			t, stalledSyncer, waitingQueryRangeReply, PassiveSync,
		)

		// A peer connecting while the initial historical sync is
		// pending remains passive, so we don't ask it for anything.
		peer := randPeer(t, syncMgr.quit)
		require.NoError(t, syncMgr.InitSyncState(peer))
		s := assertSyncerExistence(t, syncMgr, peer)
		assertSyncerStatus(t, s, chansSynced, PassiveSync)

		// That remains the case until the first peer has made no
		// progress on our query for the query reply timeout.
		sleepUntil(queryTime.Add(queryReplyTimeout - time.Nanosecond))
		require.Empty(t, peer.sentMsgs)
		require.False(t, syncMgr.IsGraphSynced())

		// Then, the historical sync is attempted with the second
		// peer, which completes it.
		sleepUntil(queryTime.Add(queryReplyTimeout))
		assertTransitionToChansSynced(t, s, peer)
		require.True(t, syncMgr.IsGraphSynced())

		// With the graph synced, we start receiving graph updates.
		assertActiveGossipTimestampRange(t, peer)
		assertSyncerStatus(t, s, chansSynced, ActiveSync)

		// We didn't give up on the first peer. Its syncer still waits
		// for the reply, and completes its sync when the peer answers
		// after all. As it wasn't eligible while it was waiting, it
		// takes the remaining slot for active syncers now.
		assertSyncerStatus(
			t, stalledSyncer, waitingQueryRangeReply, PassiveSync,
		)
		require.Empty(t, stalledPeer.sentMsgs)

		replyChanRange(t, stalledSyncer, nil)
		assertActiveGossipTimestampRange(t, stalledPeer)
		assertSyncerStatus(t, stalledSyncer, chansSynced, ActiveSync)
	})
}

// TestSyncManagerIgnoresUnrelatedStall ensures that the initial historical
// sync isn't handed to another peer because a peer which it doesn't depend on
// has stalled.
func TestSyncManagerIgnoresUnrelatedStall(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const numActiveSyncers = 2

		// A pinned peer performs a historical sync of its own when it
		// connects, which the initial historical sync doesn't depend
		// on. It never answers our query.
		pinnedPubkey := randPubKey(t)
		syncMgr := newPinnedTestSyncManager(
			numActiveSyncers, PinnedSyncers{
				route.NewVertex(pinnedPubkey): {},
			},
		)
		syncMgr.Start()
		defer syncMgr.Stop()

		query := historicalChanRangeQuery()
		pinnedPeer := peerWithPubkey(pinnedPubkey, syncMgr.quit)
		require.NoError(t, syncMgr.InitSyncState(pinnedPeer))
		synctest.Wait()
		pinnedQueryTime := time.Now()

		// The SyncManager doesn't stop pinned syncers when it stops,
		// and the test can't complete while a syncer is running.
		pinnedSyncer := assertSyncerExistence(t, syncMgr, pinnedPeer)
		defer pinnedSyncer.Stop()
		assertMsgSent(t, pinnedPeer, query)

		// A while later, the peer which is chosen for the initial
		// historical sync connects, followed by one which could take
		// over.
		time.Sleep(queryReplyTimeout / 2)

		initialPeer := randPeer(t, syncMgr.quit)
		require.NoError(t, syncMgr.InitSyncState(initialPeer))
		synctest.Wait()
		queryTime := time.Now()

		initialSyncer := assertSyncerExistence(t, syncMgr, initialPeer)
		assertMsgSent(t, initialPeer, query)

		peer := randPeer(t, syncMgr.quit)
		require.NoError(t, syncMgr.InitSyncState(peer))

		// The pinned peer stalls first. Nobody takes over, as the
		// peer of the initial historical sync hasn't stalled.
		sleepUntil(pinnedQueryTime.Add(queryReplyTimeout))
		require.True(t, pinnedSyncer.queryStalled())
		require.False(t, initialSyncer.queryStalled())
		require.Empty(t, peer.sentMsgs)

		sleepUntil(queryTime.Add(queryReplyTimeout - time.Nanosecond))
		require.Empty(t, peer.sentMsgs)

		// Once it has, the other peer takes over.
		sleepUntil(queryTime.Add(queryReplyTimeout))
		require.True(t, initialSyncer.queryStalled())
		assertMsgSent(t, peer, query)
	})
}

// TestSyncManagerStalledHistoricalSyncerNoReplacement covers the case in which
// the peer of the initial historical sync stops answering our queries while no
// other peer can take over.
func TestSyncManagerStalledHistoricalSyncerNoReplacement(t *testing.T) {
	t.Parallel()

	const numActiveSyncers = 2

	// stall connects the peer which is chosen for the initial historical
	// sync, and lets it ignore our query for longer than the query reply
	// timeout.
	stall := func(t *testing.T, syncMgr *SyncManager) (*mockPeer,
		*GossipSyncer) {

		peer := randPeer(t, syncMgr.quit)
		require.NoError(t, syncMgr.InitSyncState(peer))
		synctest.Wait()
		queryTime := time.Now()

		s := assertSyncerExistence(t, syncMgr, peer)
		assertMsgSent(t, peer, historicalChanRangeQuery())

		sleepUntil(queryTime.Add(2 * queryReplyTimeout))
		assertSyncerStatus(t, s, waitingQueryRangeReply, PassiveSync)
		require.Empty(t, peer.sentMsgs)
		require.False(t, syncMgr.IsGraphSynced())

		return peer, s
	}

	// As we keep waiting for the peer, the sync completes as soon as the
	// peer answers after all. A peer which is only slow therefore doesn't
	// cost us more time than it takes to answer.
	t.Run("peer answers after all", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			syncMgr := newTestSyncManager(numActiveSyncers)
			syncMgr.Start()
			defer syncMgr.Stop()

			peer, s := stall(t, syncMgr)

			chans := testChans(requestBatchSize + 1)
			replyChanRange(t, s, chans)
			assertChanQuery(t, peer, chans[:requestBatchSize])
			replyShortChanIDsEnd(t, s)
			assertChanQuery(t, peer, chans[requestBatchSize:])
			require.False(t, syncMgr.IsGraphSynced())

			replyShortChanIDsEnd(t, s)
			require.True(t, syncMgr.IsGraphSynced())

			assertActiveGossipTimestampRange(t, peer)
			assertSyncerStatus(t, s, chansSynced, ActiveSync)
		})
	})

	// The next peer to connect takes over the historical sync right away,
	// rather than with the next scheduled historical sync.
	t.Run("new peer takes over", func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			syncMgr := newTestSyncManager(numActiveSyncers)
			syncMgr.Start()
			defer syncMgr.Stop()

			stalledPeer, stalledSyncer := stall(t, syncMgr)

			peer := randPeer(t, syncMgr.quit)
			require.NoError(t, syncMgr.InitSyncState(peer))
			s := assertSyncerExistence(t, syncMgr, peer)

			assertTransitionToChansSynced(t, s, peer)
			require.True(t, syncMgr.IsGraphSynced())

			assertActiveGossipTimestampRange(t, peer)
			assertSyncerStatus(t, s, chansSynced, ActiveSync)

			assertSyncerStatus(
				t, stalledSyncer, waitingQueryRangeReply,
				PassiveSync,
			)
			require.Empty(t, stalledPeer.sentMsgs)
		})
	})
}

// TestSyncManagerSupersededSyncerCompletes ensures that we start receiving
// graph updates when a stalled peer completes the historical sync after
// another peer was asked to take over, at which point we no longer wait for
// the completion signal of the stalled peer's syncer.
func TestSyncManagerSupersededSyncerCompletes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string

		// replacementStalls is true if the peer which took over has
		// stalled as well by the time the first peer answers.
		replacementStalls bool
	}{
		{
			name: "replacement pending",
		},
		{
			name:              "replacement stalled",
			replacementStalls: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				testSupersededSyncerCompletes(
					t, test.replacementStalls,
				)
			})
		})
	}
}

// testSupersededSyncerCompletes lets a first peer stall, a second one take
// over, and the first one complete the historical sync nevertheless.
//
// NOTE: This must be run within a synctest bubble.
func testSupersededSyncerCompletes(t *testing.T, replacementStalls bool) {
	const numActiveSyncers = 2

	syncMgr := newTestSyncManager(numActiveSyncers)
	syncMgr.Start()
	defer syncMgr.Stop()

	// The first peer stalls, so the second one takes over.
	query := historicalChanRangeQuery()
	firstPeer := randPeer(t, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(firstPeer))
	synctest.Wait()
	queryTime := time.Now()

	firstSyncer := assertSyncerExistence(t, syncMgr, firstPeer)
	assertMsgSent(t, firstPeer, query)

	secondPeer := randPeer(t, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(secondPeer))
	secondSyncer := assertSyncerExistence(t, syncMgr, secondPeer)

	sleepUntil(queryTime.Add(queryReplyTimeout))
	assertMsgSent(t, secondPeer, query)

	// The second peer may stall as well. There is no one left to take
	// over then.
	if replacementStalls {
		sleepUntil(queryTime.Add(3 * queryReplyTimeout))
		require.True(t, secondSyncer.queryStalled())
	}
	require.Empty(t, firstPeer.sentMsgs)
	require.Empty(t, secondPeer.sentMsgs)
	require.False(t, syncMgr.IsGraphSynced())

	// The first peer answers after all, which completes the historical
	// sync. We request graph updates from it right away, rather than
	// once the second peer has answered, which it may never do.
	replyChanRange(t, firstSyncer, nil)
	require.True(t, syncMgr.IsGraphSynced())

	assertActiveGossipTimestampRange(t, firstPeer)
	assertSyncerStatus(t, firstSyncer, chansSynced, ActiveSync)
	assertSyncerStatus(
		t, secondSyncer, waitingQueryRangeReply, PassiveSync,
	)

	// The first peer is the only one we can choose for the next scheduled
	// historical sync. That another peer had been asked to take over the
	// initial one has no bearing on this sync.
	chans := testChans(2 * requestBatchSize)
	historicalSyncTicker, ok :=
		syncMgr.cfg.HistoricalSyncTicker.(*ticker.Force)
	require.True(t, ok)
	historicalSyncTicker.Force <- time.Now()

	assertMsgSent(t, firstPeer, query)
	replyChanRange(t, firstSyncer, chans)
	assertChanQuery(t, firstPeer, chans[:requestBatchSize])
	replyShortChanIDsEnd(t, firstSyncer)
	assertChanQuery(t, firstPeer, chans[requestBatchSize:])
	replyShortChanIDsEnd(t, firstSyncer)
	assertSyncerStatus(t, firstSyncer, chansSynced, ActiveSync)

	// Once the second peer answers, it takes the remaining slot.
	replyChanRange(t, secondSyncer, nil)
	assertActiveGossipTimestampRange(t, secondPeer)
	assertSyncerStatus(t, secondSyncer, chansSynced, ActiveSync)
}

// stalledSyncHarness holds a SyncManager whose initial historical sync was
// handed from a peer which stalled to a second peer.
type stalledSyncHarness struct {
	t       *testing.T
	syncMgr *SyncManager

	// chans are the channels which the peers know of and we don't. It
	// takes two queries to request them.
	chans      []lnwire.ShortChannelID
	firstChunk []lnwire.ShortChannelID
	lastChunk  []lnwire.ShortChannelID

	// stalledPeer is the peer the sync was started with. It stalled at
	// stallTime, either on our QueryChannelRange, or on our
	// QueryShortChanIDs for the first chunk.
	stalledPeer   *mockPeer
	stalledSyncer *GossipSyncer
	stallTime     time.Time

	// peer is the peer which took over. It was sent a QueryChannelRange,
	// which it has yet to answer.
	peer   *mockPeer
	syncer *GossipSyncer
}

// newStalledSyncHarness starts the initial historical sync with a peer which
// stalls on the first QueryShortChanIDs, or on the QueryChannelRange before
// it, and lets a second peer take over.
//
// NOTE: This must be run within a synctest bubble.
func newStalledSyncHarness(t *testing.T,
	stallOnRangeQuery bool) *stalledSyncHarness {

	const numActiveSyncers = 2

	syncMgr := newTestSyncManager(numActiveSyncers)
	syncMgr.Start()
	t.Cleanup(syncMgr.Stop)

	chans := testChans(requestBatchSize + 1)
	h := &stalledSyncHarness{
		t:          t,
		syncMgr:    syncMgr,
		chans:      chans,
		firstChunk: chans[:requestBatchSize],
		lastChunk:  chans[requestBatchSize:],
	}

	// The first peer doesn't answer our channel range query, or it does,
	// but not the QueryShortChanIDs which follows.
	query := historicalChanRangeQuery()
	h.stalledPeer = randPeer(t, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(h.stalledPeer))
	h.stalledSyncer = assertSyncerExistence(t, syncMgr, h.stalledPeer)
	assertMsgSent(t, h.stalledPeer, query)
	h.stallTime = time.Now().Add(queryReplyTimeout)

	if !stallOnRangeQuery {
		replyChanRange(t, h.stalledSyncer, chans)
		assertChanQuery(t, h.stalledPeer, h.firstChunk)
	}

	h.peer = randPeer(t, syncMgr.quit)
	require.NoError(t, syncMgr.InitSyncState(h.peer))
	h.syncer = assertSyncerExistence(t, syncMgr, h.peer)

	// Once the first peer has stalled, the second one takes over.
	sleepUntil(h.stallTime.Add(-time.Nanosecond))
	require.Empty(t, h.peer.sentMsgs)

	sleepUntil(h.stallTime)
	assertMsgSent(t, h.peer, query)

	return h
}

// assertStopped asserts that the sync with the given peer has ended without
// completing the historical sync, and that the peer wasn't sent anything.
func (h *stalledSyncHarness) assertStopped(peer *mockPeer, s *GossipSyncer) {
	h.t.Helper()

	synctest.Wait()
	require.Empty(h.t, peer.sentMsgs)
	assertSyncerStatus(h.t, s, chansSynced, PassiveSync)
	require.False(h.t, h.syncMgr.IsGraphSynced())
}

// assertCompletes lets the given peer answer the query for the last chunk,
// and asserts that this completes the historical sync, upon which we request
// graph updates from both peers.
func (h *stalledSyncHarness) assertCompletes(s *GossipSyncer) {
	h.t.Helper()

	require.False(h.t, h.syncMgr.IsGraphSynced())
	replyShortChanIDsEnd(h.t, s)
	require.True(h.t, h.syncMgr.IsGraphSynced())

	assertActiveGossipTimestampRange(h.t, h.peer)
	assertSyncerStatus(h.t, h.syncer, chansSynced, ActiveSync)

	assertActiveGossipTimestampRange(h.t, h.stalledPeer)
	assertSyncerStatus(h.t, h.stalledSyncer, chansSynced, ActiveSync)

	// With their syncs having ended, neither syncer waits for the
	// channels it had requested any longer.
	for _, scid := range h.chans {
		require.Nil(h.t, h.syncer.noteChannelReceived(scid))
		require.Nil(h.t, h.stalledSyncer.noteChannelReceived(scid))
	}
}

// giveChannel has the peer of the given syncer give us a channel we requested
// from it, which we accept.
func (h *stalledSyncHarness) giveChannel(s *GossipSyncer,
	scid lnwire.ShortChannelID) {

	h.t.Helper()

	processed := s.noteChannelReceived(scid)
	require.NotNil(h.t, processed)
	processed(true)
}

// TestSyncManagerStalledHistoricalSyncerAnswers ensures that only one peer
// continues the initial historical sync when a peer which had stalled answers
// after another peer was asked to take over. Otherwise, we would download the
// same channels from each peer that had stalled at some point.
//
// It also ensures that the reply of the stalled peer is attributed to that
// peer's own query. A ReplyShortChanIDsEnd doesn't identify the query it
// completes, so it must neither complete a query of the peer that took over,
// nor let the graph be considered synced before a peer has answered its last
// query.
func TestSyncManagerStalledHistoricalSyncerAnswers(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string

		// stallOnRangeQuery is true if the first peer stalls on our
		// QueryChannelRange, rather than on the QueryShortChanIDs
		// for the first chunk.
		stallOnRangeQuery bool

		test func(t *testing.T, h *stalledSyncHarness)
	}{
		{
			// The first peer answers our channel range query
			// while the second one, which has yet to answer its
			// own, hasn't stalled. Neither has given us channels,
			// so the second one stays in charge. Should it stall
			// later on, the first one is asked to start over.
			name:              "neither gave us channels",
			stallOnRangeQuery: true,
			test: func(t *testing.T, h *stalledSyncHarness) {
				replyChanRange(t, h.stalledSyncer, h.chans)
				h.assertStopped(h.stalledPeer, h.stalledSyncer)

				sleepUntil(h.stallTime.Add(
					queryReplyTimeout - time.Nanosecond,
				))
				require.Empty(t, h.stalledPeer.sentMsgs)

				sleepUntil(h.stallTime.Add(queryReplyTimeout))
				assertMsgSent(
					t, h.stalledPeer,
					historicalChanRangeQuery(),
				)
			},
		},
		{
			// The first peer answers our channel range query once
			// the second one has stalled on its own. The first
			// one continues with the reply it gave us.
			name:              "both stalled on first query",
			stallOnRangeQuery: true,
			test: func(t *testing.T, h *stalledSyncHarness) {
				time.Sleep(queryReplyTimeout)
				synctest.Wait()
				require.True(t, h.syncer.queryStalled())
				require.Empty(t, h.stalledPeer.sentMsgs)

				replyChanRange(t, h.stalledSyncer, h.chans)
				assertChanQuery(t, h.stalledPeer, h.firstChunk)

				replyShortChanIDsEnd(t, h.stalledSyncer)
				assertChanQuery(t, h.stalledPeer, h.lastChunk)
				require.Empty(t, h.peer.sentMsgs)
			},
		},
		{
			// The first peer answers our channel range query once
			// the second one has disconnected. The first one
			// continues with the reply it gave us.
			name:              "replacement disconnected early",
			stallOnRangeQuery: true,
			test: func(t *testing.T, h *stalledSyncHarness) {
				h.syncMgr.PruneSyncState(h.peer.PubKey())
				require.Empty(t, h.stalledPeer.sentMsgs)

				replyChanRange(t, h.stalledSyncer, h.chans)
				assertChanQuery(t, h.stalledPeer, h.firstChunk)

				replyShortChanIDsEnd(t, h.stalledSyncer)
				assertChanQuery(t, h.stalledPeer, h.lastChunk)
			},
		},
		{
			// The first peer answers our channel range query with
			// a reply we can't use, which ends its sync, and the
			// second one disconnects. We don't depend on the
			// first peer again, as we don't wait for it any
			// longer. In particular, its sync having ended isn't
			// taken for the historical sync having completed.
			name:              "first peer failed",
			stallOnRangeQuery: true,
			test: func(t *testing.T, h *stalledSyncHarness) {
				query := historicalChanRangeQuery()
				reply := &lnwire.ReplyChannelRange{
					ChainHash:        query.ChainHash,
					FirstBlockHeight: query.NumBlocks + 1,
					NumBlocks:        1,
					Complete:         1,
				}
				require.NoError(
					t, h.stalledSyncer.ProcessQueryMsg(
						reply, nil,
					),
				)
				h.assertStopped(h.stalledPeer, h.stalledSyncer)

				h.syncMgr.PruneSyncState(h.peer.PubKey())
				h.assertStopped(h.stalledPeer, h.stalledSyncer)
			},
		},
		{
			// The stalled peer completes its reply right after the
			// second peer was asked to take over. As the second
			// peer has yet to give us anything, the first one
			// continues. The second one is only waited for.
			name: "replacement has yet to answer",
			test: func(t *testing.T, h *stalledSyncHarness) {
				time.Sleep(time.Nanosecond)
				replyShortChanIDsEnd(t, h.stalledSyncer)
				assertChanQuery(t, h.stalledPeer, h.lastChunk)

				require.Empty(t, h.peer.sentMsgs)
				assertSyncerStatus(
					t, h.syncer, waitingQueryRangeReply,
					PassiveSync,
				)

				// When the second peer answers, it isn't asked
				// for the channels as well.
				replyChanRange(t, h.syncer, h.chans)
				h.assertStopped(h.peer, h.syncer)

				h.assertCompletes(h.stalledSyncer)
			},
		},
		{
			// The second peer has been asked for the channels, but
			// has yet to give us any, when the first one completes
			// its reply. The first one continues. The second one
			// isn't asked for more once it has answered the query
			// it was sent.
			name: "replacement has yet to give us channels",
			test: func(t *testing.T, h *stalledSyncHarness) {
				replyChanRange(t, h.syncer, h.chans)
				assertChanQuery(t, h.peer, h.firstChunk)

				replyShortChanIDsEnd(t, h.stalledSyncer)
				assertChanQuery(t, h.stalledPeer, h.lastChunk)

				require.Empty(t, h.peer.sentMsgs)
				assertSyncerStatus(
					t, h.syncer, waitingQueryChanReply,
					PassiveSync,
				)

				replyShortChanIDsEnd(t, h.syncer)
				h.assertStopped(h.peer, h.syncer)

				h.assertCompletes(h.stalledSyncer)
			},
		},
		{
			// The first peer continues, and completes the sync
			// before the second one has answered. The second one,
			// which never stalled, isn't asked for the channels
			// when it does. We do request graph updates from it.
			name: "replacement answers once sync completed",
			test: func(t *testing.T, h *stalledSyncHarness) {
				replyShortChanIDsEnd(t, h.stalledSyncer)
				assertChanQuery(t, h.stalledPeer, h.lastChunk)

				replyShortChanIDsEnd(t, h.stalledSyncer)
				require.True(t, h.syncMgr.IsGraphSynced())
				assertActiveGossipTimestampRange(
					t, h.stalledPeer,
				)
				assertSyncerStatus(
					t, h.syncer, waitingQueryRangeReply,
					PassiveSync,
				)

				replyChanRange(t, h.syncer, h.chans)
				assertActiveGossipTimestampRange(t, h.peer)
				assertSyncerStatus(
					t, h.syncer, chansSynced, ActiveSync,
				)
				require.Empty(t, h.peer.sentMsgs)
			},
		},
		{
			// The first peer continues, but it is the second one
			// which completes the sync, as it knows of no channels
			// we don't. We request graph updates right away,
			// rather than once the first peer has answered.
			name: "replacement completes sync",
			test: func(t *testing.T, h *stalledSyncHarness) {
				replyShortChanIDsEnd(t, h.stalledSyncer)
				assertChanQuery(t, h.stalledPeer, h.lastChunk)

				replyChanRange(t, h.syncer, nil)
				require.True(t, h.syncMgr.IsGraphSynced())

				assertActiveGossipTimestampRange(t, h.peer)
				assertSyncerStatus(
					t, h.syncer, chansSynced, ActiveSync,
				)

				require.Empty(t, h.stalledPeer.sentMsgs)
				assertSyncerStatus(
					t, h.stalledSyncer,
					waitingQueryChanReply, PassiveSync,
				)
			},
		},
		{
			// The first peer continues, and stalls again while the
			// second one, which never stalled, is still answering.
			// There is no one to take over at that point. Once the
			// second peer has answered, its sync ends, as the
			// first peer has given us channels since. The second
			// one is then asked to start over right away.
			name: "first peer stalls again",
			test: func(t *testing.T, h *stalledSyncHarness) {
				replyShortChanIDsEnd(t, h.stalledSyncer)
				assertChanQuery(t, h.stalledPeer, h.lastChunk)

				time.Sleep(queryReplyTimeout / 2)
				replyChanRangeStart(t, h.syncer)

				time.Sleep(queryReplyTimeout / 2)
				synctest.Wait()
				require.True(t, h.stalledSyncer.queryStalled())
				require.False(t, h.syncer.queryStalled())
				require.Empty(t, h.peer.sentMsgs)

				replyChanRangeFrom(t, h.syncer, 1, h.chans)
				assertMsgSent(
					t, h.peer, historicalChanRangeQuery(),
				)
				require.Empty(t, h.stalledPeer.sentMsgs)
				require.False(t, h.syncMgr.IsGraphSynced())
			},
		},
		{
			// The second peer has disconnected, so we depend on
			// the first one again. As it has stalled, the next
			// peer to connect takes over.
			name: "replacement disconnected, new peer",
			test: func(t *testing.T, h *stalledSyncHarness) {
				h.syncMgr.PruneSyncState(h.peer.PubKey())

				thirdPeer := randPeer(t, h.syncMgr.quit)
				require.NoError(
					t, h.syncMgr.InitSyncState(thirdPeer),
				)
				assertMsgSent(
					t, thirdPeer,
					historicalChanRangeQuery(),
				)
				require.Empty(t, h.stalledPeer.sentMsgs)
			},
		},
		{
			// The second peer has given us one of the channels
			// when the first one completes its reply, so the
			// second one continues.
			name: "replacement has given us channels",
			test: func(t *testing.T, h *stalledSyncHarness) {
				replyChanRange(t, h.syncer, h.chans)
				assertChanQuery(t, h.peer, h.firstChunk)

				h.giveChannel(h.syncer, h.firstChunk[0])

				replyShortChanIDsEnd(t, h.stalledSyncer)
				h.assertStopped(h.stalledPeer, h.stalledSyncer)

				require.Empty(t, h.peer.sentMsgs)
				assertSyncerStatus(
					t, h.syncer, waitingQueryChanReply,
					PassiveSync,
				)

				replyShortChanIDsEnd(t, h.syncer)
				assertChanQuery(t, h.peer, h.lastChunk)

				h.assertCompletes(h.syncer)
			},
		},
		{
			// The second peer has given us one of the channels,
			// and has stalled since, when the first one completes
			// its reply. The first one would request the channels
			// which the second gave us again, so it starts over,
			// and is only asked for those we still don't know.
			name: "replacement stalled after giving us channels",
			test: func(t *testing.T, h *stalledSyncHarness) {
				replyChanRange(t, h.syncer, h.chans)
				assertChanQuery(t, h.peer, h.firstChunk)

				h.giveChannel(h.syncer, h.firstChunk[0])

				time.Sleep(queryReplyTimeout)
				synctest.Wait()
				require.True(t, h.syncer.queryStalled())
				require.Empty(t, h.stalledPeer.sentMsgs)

				replyShortChanIDsEnd(t, h.stalledSyncer)
				assertMsgSent(
					t, h.stalledPeer,
					historicalChanRangeQuery(),
				)
				require.False(t, h.syncMgr.IsGraphSynced())

				replyChanRange(
					t, h.stalledSyncer, h.lastChunk,
				)
				assertChanQuery(t, h.stalledPeer, h.lastChunk)

				replyShortChanIDsEnd(t, h.stalledSyncer)
				require.True(t, h.syncMgr.IsGraphSynced())

				assertActiveGossipTimestampRange(
					t, h.stalledPeer,
				)
				assertSyncerStatus(
					t, h.stalledSyncer, chansSynced,
					ActiveSync,
				)

				// The second peer is only waited for.
				require.Empty(t, h.peer.sentMsgs)
				assertSyncerStatus(
					t, h.syncer, waitingQueryChanReply,
					PassiveSync,
				)
			},
		},
		{
			// The second peer has stalled as well, without giving
			// us anything, when the first one completes its reply.
			// The first one continues where it left off.
			name: "replacement stalled",
			test: func(t *testing.T, h *stalledSyncHarness) {
				time.Sleep(queryReplyTimeout)
				synctest.Wait()
				require.True(t, h.syncer.queryStalled())
				require.Empty(t, h.stalledPeer.sentMsgs)

				replyShortChanIDsEnd(t, h.stalledSyncer)
				assertChanQuery(t, h.stalledPeer, h.lastChunk)

				require.Empty(t, h.peer.sentMsgs)
				assertSyncerStatus(
					t, h.syncer, waitingQueryRangeReply,
					PassiveSync,
				)

				replyShortChanIDsEnd(t, h.stalledSyncer)
				require.True(t, h.syncMgr.IsGraphSynced())

				assertActiveGossipTimestampRange(
					t, h.stalledPeer,
				)
				assertSyncerStatus(
					t, h.stalledSyncer, chansSynced,
					ActiveSync,
				)
			},
		},
		{
			// The second peer has disconnected when the first one
			// completes its reply, so the first one continues.
			name: "replacement disconnected",
			test: func(t *testing.T, h *stalledSyncHarness) {
				h.syncMgr.PruneSyncState(h.peer.PubKey())
				require.Empty(t, h.stalledPeer.sentMsgs)

				replyShortChanIDsEnd(t, h.stalledSyncer)
				assertChanQuery(t, h.stalledPeer, h.lastChunk)

				replyShortChanIDsEnd(t, h.stalledSyncer)
				require.True(t, h.syncMgr.IsGraphSynced())

				assertActiveGossipTimestampRange(
					t, h.stalledPeer,
				)
				assertSyncerStatus(
					t, h.stalledSyncer, chansSynced,
					ActiveSync,
				)
			},
		},
		{
			// The second peer has stalled as well, so a third one
			// was asked to take over, and both have disconnected
			// since. No peer is performing the sync when the first
			// one completes its reply, so it continues.
			name: "sync handed on, replacements disconnected",
			test: func(t *testing.T, h *stalledSyncHarness) {
				thirdPeer := randPeer(t, h.syncMgr.quit)
				require.NoError(
					t, h.syncMgr.InitSyncState(thirdPeer),
				)

				time.Sleep(queryReplyTimeout)
				assertMsgSent(
					t, thirdPeer,
					historicalChanRangeQuery(),
				)

				h.syncMgr.PruneSyncState(h.peer.PubKey())
				h.syncMgr.PruneSyncState(thirdPeer.PubKey())
				require.Empty(t, h.stalledPeer.sentMsgs)

				replyShortChanIDsEnd(t, h.stalledSyncer)
				assertChanQuery(t, h.stalledPeer, h.lastChunk)

				replyShortChanIDsEnd(t, h.stalledSyncer)
				require.True(t, h.syncMgr.IsGraphSynced())
			},
		},
		{
			// The second peer has stalled as well, so a third one
			// was asked to take over. When the first one completes
			// its reply, we no longer know which of the channels
			// it has yet to be asked for are still of use, so it
			// doesn't continue.
			name: "sync handed on since",
			test: func(t *testing.T, h *stalledSyncHarness) {
				thirdPeer := randPeer(t, h.syncMgr.quit)
				require.NoError(
					t, h.syncMgr.InitSyncState(thirdPeer),
				)

				time.Sleep(queryReplyTimeout)
				assertMsgSent(
					t, thirdPeer,
					historicalChanRangeQuery(),
				)

				replyShortChanIDsEnd(t, h.stalledSyncer)
				h.assertStopped(h.stalledPeer, h.stalledSyncer)

				// The third peer completes the sync.
				thirdSyncer := assertSyncerExistence(
					t, h.syncMgr, thirdPeer,
				)
				replyChanRange(t, thirdSyncer, h.lastChunk)
				assertChanQuery(t, thirdPeer, h.lastChunk)

				replyShortChanIDsEnd(t, thirdSyncer)
				require.True(t, h.syncMgr.IsGraphSynced())
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				h := newStalledSyncHarness(
					t, test.stallOnRangeQuery,
				)
				test.test(t, h)
			})
		})
	}
}

// TestStallHandoffDelay ensures that the first peers to take over the initial
// historical sync from a stalled peer do so at once, and that the stalled peer
// is given twice as long with each one after that, up to a limit.
func TestStallHandoffDelay(t *testing.T) {
	t.Parallel()

	delays := []time.Duration{
		0, 0, queryReplyTimeout, 2 * queryReplyTimeout,
		4 * queryReplyTimeout, 4 * queryReplyTimeout,
		4 * queryReplyTimeout,
	}
	for handoffs, delay := range delays {
		require.Equal(t, delay, stallHandoffDelay(handoffs))
	}

	require.Equal(t, maxStallHandoffDelay, stallHandoffDelay(1000))
}

// handoffHarness is a SyncManager which has started the initial historical
// sync with the first of a number of peers, along with what it takes to tell
// when the sync is handed to another one.
type handoffHarness struct {
	t *testing.T

	syncMgr *SyncManager

	// chans are the channels which the peers know of and we don't. It
	// takes two queries to request them.
	chans      []lnwire.ShortChannelID
	firstChunk []lnwire.ShortChannelID
	lastChunk  []lnwire.ShortChannelID

	peers   []*mockPeer
	syncers []*GossipSyncer

	// start is when the first peer was sent its channel range query.
	start time.Time
}

// newHandoffHarness connects the given number of peers to a new SyncManager.
// The first one has been sent a channel range query.
//
// NOTE: This must be run within a synctest bubble.
func newHandoffHarness(t *testing.T, numPeers int) *handoffHarness {
	const numActiveSyncers = 3

	syncMgr := newTestSyncManager(numActiveSyncers)
	syncMgr.Start()
	t.Cleanup(syncMgr.Stop)

	chans := testChans(requestBatchSize + 1)
	h := &handoffHarness{
		t:          t,
		syncMgr:    syncMgr,
		chans:      chans,
		firstChunk: chans[:requestBatchSize],
		lastChunk:  chans[requestBatchSize:],
	}

	for range numPeers {
		h.addPeer()
	}
	h.start = time.Now()
	require.Equal(t, 0, h.assertAsked())

	return h
}

// addPeer connects another peer, and returns its index.
func (h *handoffHarness) addPeer() int {
	h.t.Helper()

	peer := randPeer(h.t, h.syncMgr.quit)
	require.NoError(h.t, h.syncMgr.InitSyncState(peer))
	h.peers = append(h.peers, peer)
	h.syncers = append(
		h.syncers, assertSyncerExistence(h.t, h.syncMgr, peer),
	)

	return len(h.peers) - 1
}

// sleepUntil sleeps until the given duration has passed since the start.
func (h *handoffHarness) sleepUntil(sinceStart time.Duration) {
	sleepUntil(h.start.Add(sinceStart))
}

// assertNoneAsked asserts that no peer was sent anything.
func (h *handoffHarness) assertNoneAsked() {
	h.t.Helper()

	synctest.Wait()
	for _, peer := range h.peers {
		require.Empty(h.t, peer.sentMsgs)
	}
}

// assertAsked asserts that a single peer was sent a message, which is the
// channel range query a historical sync starts with, and returns its index.
func (h *handoffHarness) assertAsked() int {
	h.t.Helper()

	synctest.Wait()

	asked := -1
	for i, peer := range h.peers {
		if len(peer.sentMsgs) == 0 {
			continue
		}

		require.Equal(h.t, -1, asked)
		asked = i
	}
	require.NotEqual(h.t, -1, asked)
	assertMsgSent(h.t, h.peers[asked], historicalChanRangeQuery())

	return asked
}

// assertHandoffAt asserts that the sync is handed to another peer once the
// given duration has passed since the start, and no earlier, and returns the
// index of that peer.
func (h *handoffHarness) assertHandoffAt(sinceStart time.Duration) int {
	h.t.Helper()

	h.sleepUntil(sinceStart - time.Nanosecond)
	h.assertNoneAsked()

	h.sleepUntil(sinceStart)

	return h.assertAsked()
}

// assertCompletes lets the given peer, which was sent a channel range query,
// give us the last chunk of channels, and asserts that this completes the
// initial historical sync.
func (h *handoffHarness) assertCompletes(i int) {
	h.t.Helper()

	replyChanRange(h.t, h.syncers[i], h.lastChunk)
	assertChanQuery(h.t, h.peers[i], h.lastChunk)
	require.False(h.t, h.syncMgr.IsGraphSynced())

	replyShortChanIDsEnd(h.t, h.syncers[i])
	require.True(h.t, h.syncMgr.IsGraphSynced())
}

// TestSyncManagerStallHandoffBackoff ensures that once the initial historical
// sync was handed on twice because of a stalled peer, we wait longer for a
// stalled peer before the sync is handed on again. If it is our own connection
// that holds up the peers, replacing them only slows down the sync further.
// The wait is bounded, so that another peer still gets its turn.
func TestSyncManagerStallHandoffBackoff(t *testing.T) {
	t.Parallel()

	const timeout = queryReplyTimeout

	tests := []struct {
		name string
		test func(t *testing.T)
	}{
		{
			// No peer answers but the last one. Each of them takes
			// over once the one before has stalled, which it does
			// when the timeout has passed since it was asked, and
			// has been given the additional time, which grows up
			// to a limit. Each peer is asked once.
			name: "peers stall one after the other",
			test: func(t *testing.T) {
				delays := []time.Duration{
					0, 0, timeout, 2 * timeout,
					maxStallHandoffDelay,
					maxStallHandoffDelay,
				}
				h := newHandoffHarness(t, len(delays)+1)

				var (
					asked = []int{0}
					at    time.Duration
				)
				for _, delay := range delays {
					at += timeout + delay

					i := h.assertHandoffAt(at)
					require.NotContains(t, asked, i)
					asked = append(asked, i)
				}

				h.assertCompletes(asked[len(asked)-1])
			},
		},
		{
			// The stalled peer makes progress while we wait. The
			// sync stays with it, until it has stalled again for
			// as long.
			name: "progress while waiting",
			test: func(t *testing.T) {
				h := newHandoffHarness(t, 4)

				first := h.assertHandoffAt(timeout)
				second := h.assertHandoffAt(2 * timeout)

				// The peer has stalled, and is given until
				// four times the timeout.
				h.sleepUntil(3*timeout + timeout/2)
				h.assertNoneAsked()
				require.True(
					t, h.syncers[second].queryStalled(),
				)

				replyChanRange(t, h.syncers[second], h.chans)
				assertChanQuery(
					t, h.peers[second], h.firstChunk,
				)

				h.sleepUntil(4 * timeout)
				h.assertNoneAsked()

				third := h.assertHandoffAt(
					5*timeout + timeout/2,
				)
				require.NotContains(
					t, []int{0, first, second}, third,
				)
			},
		},
		{
			// Two peers we replaced answer after all, one of them
			// with a channel we requested. This tells us that
			// they're alive, not that replacing peers has helped,
			// so the peer in charge is given as long as it would
			// have been without those replies. Since no other
			// peer is left, one of the two then gets another
			// turn, and completes the sync.
			name: "late replies",
			test: func(t *testing.T) {
				h := newHandoffHarness(t, 3)

				replyChanRange(t, h.syncers[0], h.chans)
				assertChanQuery(t, h.peers[0], h.firstChunk)

				first := h.assertHandoffAt(timeout)
				second := h.assertHandoffAt(2 * timeout)

				h.sleepUntil(2*timeout + timeout/2)
				processed := h.syncers[0].noteChannelReceived(
					h.firstChunk[0],
				)
				require.NotNil(t, processed)
				processed(true)
				replyShortChanIDsEnd(t, h.syncers[0])
				replyChanRange(t, h.syncers[first], h.chans)

				h.assertNoneAsked()
				require.False(t, h.syncMgr.IsGraphSynced())
				for _, i := range []int{0, first} {
					assertSyncerStatus(
						t, h.syncers[i], chansSynced,
						PassiveSync,
					)
				}

				third := h.assertHandoffAt(4 * timeout)
				require.NotEqual(t, second, third)

				h.assertCompletes(third)
			},
		},
		{
			// A peer which connects while we wait for the stalled
			// peer doesn't take over before the wait is over. One
			// which connects after that takes over at once.
			name: "new peer",
			test: func(t *testing.T) {
				h := newHandoffHarness(t, 3)

				h.assertHandoffAt(timeout)
				h.assertHandoffAt(2 * timeout)

				h.sleepUntil(3*timeout + timeout/2)
				newPeer := h.addPeer()
				h.assertNoneAsked()

				require.Equal(
					t, newPeer,
					h.assertHandoffAt(4*timeout),
				)

				// That peer stalls as well, and no peer is
				// left to take over when it may be replaced.
				h.sleepUntil(7*timeout + timeout/2)
				h.assertNoneAsked()

				newPeer = h.addPeer()
				require.Equal(t, newPeer, h.assertAsked())

				// This counts like any other time a peer took
				// over, so this peer is given longer still.
				h.sleepUntil(12 * timeout)
				newPeer = h.addPeer()
				h.assertNoneAsked()

				require.Equal(
					t, newPeer, h.assertHandoffAt(
						12*timeout+timeout/2,
					),
				)

				h.assertCompletes(newPeer)
			},
		},
		{
			// The peer which took over disconnects while no other
			// peer is eligible, so we depend on the stalled peer
			// before it again. A peer which connects after that
			// takes over once that one has been given its time.
			name: "replacement disconnected",
			test: func(t *testing.T) {
				h := newHandoffHarness(t, 3)

				h.assertHandoffAt(timeout)
				second := h.assertHandoffAt(2 * timeout)

				h.sleepUntil(2*timeout + timeout/4)
				h.syncMgr.PruneSyncState(
					h.peers[second].PubKey(),
				)

				h.sleepUntil(2*timeout + timeout/2)
				newPeer := h.addPeer()
				h.assertNoneAsked()

				require.Equal(
					t, newPeer,
					h.assertHandoffAt(3*timeout),
				)
			},
		},
		{
			// A peer we replaced answers, and takes over from the
			// peer in charge, which has stalled as well. This
			// counts like any other time a peer took over.
			name: "stalled peer replaced by answering peer",
			test: func(t *testing.T) {
				h := newHandoffHarness(t, 2)

				replyChanRange(t, h.syncers[0], h.chans)
				assertChanQuery(t, h.peers[0], h.firstChunk)

				require.Equal(t, 1, h.assertHandoffAt(timeout))

				h.sleepUntil(2*timeout + timeout/2)
				h.assertNoneAsked()
				require.True(t, h.syncers[1].queryStalled())

				replyShortChanIDsEnd(t, h.syncers[0])
				assertChanQuery(t, h.peers[0], h.lastChunk)

				// The first peer stalls again. As the sync was
				// handed on twice, it is given more time.
				h.sleepUntil(3 * timeout)
				newPeer := h.addPeer()

				require.Equal(
					t, newPeer, h.assertHandoffAt(
						4*timeout+timeout/2,
					),
				)
			},
		},
		{
			// A peer we replaced a while ago answers while we wait
			// for the stalled peer in charge, which has given us
			// nothing. We prefer the peer which just answered to
			// waiting any longer. It starts over, as the channels
			// it has yet to be asked for may be known to us by
			// now.
			name: "peer answers while waiting",
			test: func(t *testing.T) {
				h := newHandoffHarness(t, 3)

				replyChanRange(t, h.syncers[0], h.chans)
				assertChanQuery(t, h.peers[0], h.firstChunk)

				h.assertHandoffAt(timeout)
				second := h.assertHandoffAt(2 * timeout)

				h.sleepUntil(3*timeout + timeout/2)
				h.assertNoneAsked()
				require.True(
					t, h.syncers[second].queryStalled(),
				)

				replyShortChanIDsEnd(t, h.syncers[0])
				require.Equal(t, 0, h.assertAsked())

				// The sync stays with that peer.
				h.sleepUntil(4 * timeout)
				h.assertNoneAsked()

				h.assertCompletes(0)
			},
		},
		{
			// A peer we replaced a while ago answers while we wait
			// for the stalled peer in charge, which has given us
			// channels. That peer isn't replaced before its time
			// is up.
			name: "peer answers, peer in charge gave us channels",
			test: func(t *testing.T) {
				h := newHandoffHarness(t, 3)

				replyChanRange(t, h.syncers[0], h.chans)
				assertChanQuery(t, h.peers[0], h.firstChunk)

				h.assertHandoffAt(timeout)
				second := h.assertHandoffAt(2 * timeout)

				h.sleepUntil(2*timeout + timeout/2)
				replyChanRange(t, h.syncers[second], h.chans)
				assertChanQuery(
					t, h.peers[second], h.firstChunk,
				)
				processed := h.syncers[second].
					noteChannelReceived(h.firstChunk[0])
				require.NotNil(t, processed)
				processed(true)

				// It stalls when the timeout has passed since
				// it gave us the channel.
				h.sleepUntil(4 * timeout)
				h.assertNoneAsked()
				require.True(
					t, h.syncers[second].queryStalled(),
				)

				replyShortChanIDsEnd(t, h.syncers[0])
				h.assertNoneAsked()
				assertSyncerStatus(
					t, h.syncers[0], chansSynced,
					PassiveSync,
				)

				// The peer which answered is the only one
				// which can take over once it is.
				require.Equal(
					t, 0, h.assertHandoffAt(
						4*timeout+timeout/2,
					),
				)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, test.test)
		})
	}
}

// TestSyncManagerStalledHistoricalSyncerUntriedPeer ensures that when the peer
// performing the initial historical sync has stalled, the sync is handed to a
// peer which we have yet to try rather than to one which stalled before.
func TestSyncManagerStalledHistoricalSyncerUntriedPeer(t *testing.T) {
	t.Parallel()

	// The peer is otherwise chosen at random, so we repeat the test.
	for range 16 {
		synctest.Test(t, func(t *testing.T) {
			h := newStalledSyncHarness(t, false)

			// The peer which took over gives us a channel, so the
			// first peer doesn't continue once it answers. It is
			// eligible for another sync from then on.
			replyChanRange(t, h.syncer, h.chans)
			assertChanQuery(t, h.peer, h.firstChunk)
			h.giveChannel(h.syncer, h.firstChunk[0])

			replyShortChanIDsEnd(t, h.stalledSyncer)
			h.assertStopped(h.stalledPeer, h.stalledSyncer)

			thirdPeer := randPeer(t, h.syncMgr.quit)
			require.NoError(t, h.syncMgr.InitSyncState(thirdPeer))

			// The peer which took over stalls. Of the two others,
			// the third peer is asked.
			time.Sleep(queryReplyTimeout)
			assertMsgSent(
				t, thirdPeer, historicalChanRangeQuery(),
			)
			require.Empty(t, h.stalledPeer.sentMsgs)
			require.Empty(t, h.peer.sentMsgs)
		})
	}
}

// TestSyncManagerSilentPeersHealthyPeer ensures that peers which don't answer
// our queries can't keep a peer which does from completing the initial
// historical sync, and that a peer which answers once the sync has moved on
// isn't asked for the channels again.
func TestSyncManagerSilentPeersHealthyPeer(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const numActiveSyncers = 3

		syncMgr := newTestSyncManager(numActiveSyncers)
		syncMgr.Start()
		defer syncMgr.Stop()

		chans := testChans(2 * requestBatchSize)

		// Three peers connect. The first one is asked to perform the
		// initial historical sync.
		query := historicalChanRangeQuery()
		peers := make([]*mockPeer, 3)
		syncers := make([]*GossipSyncer, len(peers))
		for i := range peers {
			peers[i] = randPeer(t, syncMgr.quit)
			require.NoError(t, syncMgr.InitSyncState(peers[i]))
			syncers[i] = assertSyncerExistence(
				t, syncMgr, peers[i],
			)
		}
		synctest.Wait()
		start := time.Now()

		// The sync is handed from one peer to the next for as long as
		// we get no answer. The order in which the remaining peers are
		// chosen is random.
		var order []int
		for len(order) < len(peers) {
			synctest.Wait()

			asked := -1
			for i, peer := range peers {
				if len(peer.sentMsgs) == 0 {
					continue
				}

				require.Equal(t, -1, asked)
				asked = i
			}
			require.NotEqual(t, -1, asked)
			require.NotContains(t, order, asked)

			assertMsgSent(t, peers[asked], query)
			order = append(order, asked)

			// The last peer to be asked is the one which answers.
			if len(order) == len(peers) {
				break
			}

			// The others don't, and we only move on once the peer
			// has stalled.
			stallTime := start.Add(
				time.Duration(len(order)) * queryReplyTimeout,
			)
			sleepUntil(stallTime.Add(-time.Nanosecond))
			for _, peer := range peers {
				require.Empty(t, peer.sentMsgs)
			}
			sleepUntil(stallTime)
		}
		require.Equal(t, 0, order[0])

		// Two silent peers have cost us the timeout twice.
		require.Equal(t, 2*queryReplyTimeout, time.Since(start))

		// The third peer completes the historical sync.
		healthy := order[2]
		replyChanRange(t, syncers[healthy], chans)
		assertChanQuery(t, peers[healthy], chans[:requestBatchSize])
		replyShortChanIDsEnd(t, syncers[healthy])
		assertChanQuery(t, peers[healthy], chans[requestBatchSize:])
		require.False(t, syncMgr.IsGraphSynced())

		replyShortChanIDsEnd(t, syncers[healthy])
		require.True(t, syncMgr.IsGraphSynced())

		assertActiveGossipTimestampRange(t, peers[healthy])
		assertSyncerStatus(
			t, syncers[healthy], chansSynced, ActiveSync,
		)

		// The silent peers are still waited for. When they answer
		// after all, the syncs we had started with them aren't
		// continued, as another peer was asked to take them over. We
		// only request graph updates from these peers.
		for _, silent := range order[:2] {
			require.Empty(t, peers[silent].sentMsgs)
			assertSyncerStatus(
				t, syncers[silent], waitingQueryRangeReply,
				PassiveSync,
			)

			replyChanRange(t, syncers[silent], chans)
			assertActiveGossipTimestampRange(t, peers[silent])
			assertSyncerStatus(
				t, syncers[silent], chansSynced, ActiveSync,
			)
			require.Empty(t, peers[silent].sentMsgs)
		}
	})
}

// TestSyncManagerSlowHistoricalSyncer ensures that a peer which takes longer
// than the query reply timeout to answer a query isn't considered as stalled
// for as long as it keeps giving us the channels we requested. This is what a
// historical sync looks like if our own connection is slow. Handing the sync
// to another peer wouldn't help then, as it would be just as slow.
func TestSyncManagerSlowHistoricalSyncer(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const (
			numActiveSyncers = 3
			numChunks        = 3

			// chunkTime is how long the peer takes to answer a
			// query for a full batch of channels.
			chunkTime = queryReplyTimeout * 5 / 4
			chanTime  = chunkTime / requestBatchSize
		)

		syncMgr := newTestSyncManager(numActiveSyncers)
		syncMgr.Start()
		defer syncMgr.Stop()

		chans := testChans(numChunks * requestBatchSize)

		peer := randPeer(t, syncMgr.quit)
		require.NoError(t, syncMgr.InitSyncState(peer))
		s := assertSyncerExistence(t, syncMgr, peer)
		assertMsgSent(t, peer, historicalChanRangeQuery())

		// Further peers are available to take over.
		otherPeers := make([]*mockPeer, numActiveSyncers)
		for i := range otherPeers {
			otherPeers[i] = randPeer(t, syncMgr.quit)
			err := syncMgr.InitSyncState(otherPeers[i])
			require.NoError(t, err)
		}

		start := time.Now()
		replyChanRange(t, s, chans)

		for len(chans) > 0 {
			chunk := chans[:requestBatchSize]
			chans = chans[requestBatchSize:]
			assertChanQuery(t, peer, chunk)

			// The requested channels arrive one by one, and are
			// added to our graph as they do.
			for _, scid := range chunk {
				time.Sleep(chanTime)
				processed := s.noteChannelReceived(scid)
				require.NotNil(t, processed)
				processed(true)
			}
			synctest.Wait()

			// The sync isn't complete, and wasn't handed to
			// another peer.
			require.False(t, syncMgr.IsGraphSynced())
			for _, otherPeer := range otherPeers {
				require.Empty(t, otherPeer.sentMsgs)
			}

			replyShortChanIDsEnd(t, s)
		}

		// The sync took as long as the peer needed to answer, and not
		// longer.
		require.True(t, syncMgr.IsGraphSynced())
		require.Equal(t, numChunks*chunkTime, time.Since(start))
	})
}
