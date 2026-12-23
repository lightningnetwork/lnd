package discovery

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/require"
)

// TestInitialSyncTimeout exercises both waits, then simulates the server
// pruning the disconnected peer so the usual replacement path runs.
func TestInitialSyncTimeout(t *testing.T) {
	t.Parallel()

	for _, state := range []syncerState{
		waitingQueryRangeReply, waitingQueryChanReply,
	} {
		t.Run(state.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				testInitialSyncTimeout(t, state)
			})
		})
	}
}

func testInitialSyncTimeout(t *testing.T, state syncerState) {
	m := newTestSyncManager(2)
	m.Start()
	defer m.Stop()

	peer := randPeer(t, m.quit)
	require.NoError(t, m.InitSyncState(peer))
	s := assertSyncerExistence(t, m, peer)
	replacement := randPeer(t, m.quit)
	require.NoError(t, m.InitSyncState(replacement))
	synctest.Wait()
	require.Len(t, peer.sentMsgs, 1)
	query := (<-peer.sentMsgs).(*lnwire.QueryChannelRange)

	// A valid range reply starts a fresh deadline for the batch.
	if state == waitingQueryChanReply {
		time.Sleep(4 * time.Minute)
		ids := []lnwire.ShortChannelID{{BlockHeight: 1}}
		series := s.cfg.channelSeries.(*mockChannelGraphTimeSeries)
		series.filterResp <- ids
		require.NoError(t, s.ProcessQueryMsg(&lnwire.ReplyChannelRange{
			ChainHash:        query.ChainHash,
			FirstBlockHeight: query.FirstBlockHeight,
			NumBlocks:        query.NumBlocks,
			Complete:         1,
			ShortChanIDs:     ids,
		}, nil))
		synctest.Wait()
		require.Len(t, series.filterReq, 1)
		<-series.filterReq
		require.Len(t, peer.sentMsgs, 1)
		require.IsType(t, &lnwire.QueryShortChanIDs{}, <-peer.sentMsgs)
	}

	require.Equal(t, state, s.syncState())
	time.Sleep(5*time.Minute - time.Second)
	synctest.Wait()
	require.False(t, peer.disconnected.Load())
	time.Sleep(time.Second)
	synctest.Wait()
	require.True(t, peer.disconnected.Load())
	require.False(t, m.IsGraphSynced())
	require.Empty(t, replacement.sentMsgs)

	m.PruneSyncState(peer.PubKey())
	next := assertSyncerExistence(t, m, replacement)
	assertTransitionToChansSynced(t, next, replacement)
	synctest.Wait()
	require.True(t, m.IsGraphSynced())
	require.False(t, replacement.disconnected.Load())
}

// TestPinnedSyncTimeout ensures that an independent pinned sync isn't
// disconnected while the initial graph sync is still outstanding.
func TestPinnedSyncTimeout(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		key := randPubKey(t)
		pinned := PinnedSyncers{route.NewVertex(key): {}}
		m := newPinnedTestSyncManager(1, pinned)
		m.Start()
		defer m.Stop()

		peer := peerWithPubkey(key, m.quit)
		require.NoError(t, m.InitSyncState(peer))
		defer m.PruneSyncState(peer.PubKey())
		synctest.Wait()
		require.Len(t, peer.sentMsgs, 1)
		time.Sleep(6 * time.Minute)
		synctest.Wait()
		require.False(t, peer.disconnected.Load())
	})
}

// TestLatePeerAfterSyncTimeout leaves an ineligible peer connected while
// the replacement stalls. The next healthy peer should start immediately.
func TestLatePeerAfterSyncTimeout(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		m := newTestSyncManager(1)
		m.Start()
		defer m.Stop()

		failed := randPeer(t, m.quit)
		require.NoError(t, m.InitSyncState(failed))
		s := assertSyncerExistence(t, m, failed)
		synctest.Wait()
		require.Len(t, failed.sentMsgs, 1)
		query := (<-failed.sentMsgs).(*lnwire.QueryChannelRange)
		require.NoError(t, s.ProcessQueryMsg(&lnwire.ReplyChannelRange{
			FirstBlockHeight: query.FirstBlockHeight - 1,
			NumBlocks:        query.NumBlocks,
		}, nil))
		synctest.Wait()
		require.Equal(t, chansSynced, s.syncState())

		stalled := randPeer(t, m.quit)
		require.NoError(t, m.InitSyncState(stalled))
		synctest.Wait()
		time.Sleep(queryReplyTimeout)
		synctest.Wait()
		require.True(t, stalled.disconnected.Load())
		m.PruneSyncState(stalled.PubKey())
		synctest.Wait()
		require.Empty(t, failed.sentMsgs)

		late := randPeer(t, m.quit)
		require.NoError(t, m.InitSyncState(late))
		synctest.Wait()
		require.Len(t, late.sentMsgs, 1)
		require.IsType(t, &lnwire.QueryChannelRange{}, <-late.sentMsgs)
	})
}
