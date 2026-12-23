package discovery

import (
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/ticker"
	"github.com/stretchr/testify/require"
)

// stallSeries is a mockChannelGraphTimeSeries which knows of the announcements
// of the channels that were added to it.
type stallSeries struct {
	*mockChannelGraphTimeSeries

	mu    sync.Mutex
	added map[lnwire.ShortChannelID]struct{}
	err   error
}

func newStallSeries(mock *mockChannelGraphTimeSeries) *stallSeries {
	added := make(map[lnwire.ShortChannelID]struct{})

	return &stallSeries{
		mockChannelGraphTimeSeries: mock,
		added:                      added,
	}
}

// FetchChanAnns returns the announcements of all given channels that we know.
func (s *stallSeries) FetchChanAnns(_ chainhash.Hash,
	chans []lnwire.ShortChannelID) ([]lnwire.Message, error) {

	s.mu.Lock()
	defer s.mu.Unlock()

	var msgs []lnwire.Message
	for _, scid := range chans {
		if _, ok := s.added[scid]; ok {
			msgs = append(msgs, &lnwire.ChannelAnnouncement1{
				ShortChannelID: scid,
			})
		}
	}

	return msgs, s.err
}

// add adds the channels to the graph.
func (s *stallSeries) add(chans ...lnwire.ShortChannelID) {
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, scid := range chans {
		s.added[scid] = struct{}{}
	}
}

// setErr lets all further lookups fail.
func (s *stallSeries) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.err = err
}

// stallHarness drives the peers of a SyncManager through an initial historical
// sync. It must be used within a synctest bubble.
type stallHarness struct {
	*testing.T

	mgr    *SyncManager
	series *stallSeries
	chans  []lnwire.ShortChannelID
}

// stallPeer is a peer of a stallHarness along with its syncer.
type stallPeer struct {
	*mockPeer

	h *stallHarness
	s *GossipSyncer
}

// runStallTest runs the test with the given number of connected peers, the
// first of which was asked to perform the initial historical sync.
func runStallTest(t *testing.T, name string, numPeers int,
	test func(h *stallHarness, peers []*stallPeer)) {

	t.Run(name, func(t *testing.T) {
		t.Parallel()

		synctest.Test(t, func(t *testing.T) {
			h := &stallHarness{
				T:   t,
				mgr: newTestSyncManager(numPeers + 1),
			}

			cfg := &h.mgr.cfg
			mock, ok := cfg.ChanSeries.(*mockChannelGraphTimeSeries)
			require.True(t, ok)
			h.series = newStallSeries(mock)
			cfg.ChanSeries = h.series

			// The channels we have yet to learn about take two
			// QueryShortChanIDs to request.
			for i := range 2 * requestBatchSize {
				h.chans = append(h.chans, lnwire.ShortChannelID{
					BlockHeight: 1,
					TxIndex:     uint32(i),
				})
			}

			h.mgr.Start()
			defer h.mgr.Stop()

			peers := make([]*stallPeer, numPeers)
			for i := range peers {
				peers[i] = h.connect()
			}
			peers[0].assertRangeQuery()

			test(h, peers)
		})
	})
}

// connect adds a new peer.
func (h *stallHarness) connect() *stallPeer {
	h.Helper()

	peer := randPeer(h.T, h.mgr.quit)
	require.NoError(h, h.mgr.InitSyncState(peer))
	synctest.Wait()

	return &stallPeer{
		mockPeer: peer,
		h:        h,
		s:        assertSyncerExistence(h.T, h.mgr, peer),
	}
}

// sleep lets the given time pass.
func (h *stallHarness) sleep(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// tick triggers a scheduled historical sync.
func (h *stallHarness) tick() {
	h.Helper()

	force, ok := h.mgr.cfg.HistoricalSyncTicker.(*ticker.Force)
	require.True(h, ok)
	force.Force <- time.Now()
	synctest.Wait()
}

// disconnect removes the peer.
func (p *stallPeer) disconnect() {
	p.h.mgr.PruneSyncState(p.PubKey())
	synctest.Wait()
}

// assertRangeQuery asserts that a historical sync was started with the peer.
func (p *stallPeer) assertRangeQuery() {
	p.h.Helper()

	assertMsgSent(p.h.T, p.mockPeer, &lnwire.QueryChannelRange{
		FirstBlockHeight: 0,
		NumBlocks:        latestKnownHeight,
		QueryOptions:     lnwire.NewTimestampQueryOption(),
	})
}

// assertChanQuery asserts that the peer was asked for the given channels.
func (p *stallPeer) assertChanQuery(chans []lnwire.ShortChannelID) {
	p.h.Helper()

	require.Len(p.h, p.sentMsgs, 1)
	msg := <-p.sentMsgs
	query, ok := msg.(*lnwire.QueryShortChanIDs)
	require.True(p.h, ok, "unexpected message %T", msg)
	require.Equal(p.h, chans, query.ShortChanIDs)
}

// assertIdle asserts that the peer wasn't sent anything.
func (p *stallPeer) assertIdle() {
	p.h.Helper()

	require.Empty(p.h, p.sentMsgs)
}

// replyRange answers our QueryChannelRange with all channels.
func (p *stallPeer) replyRange() {
	p.h.Helper()

	require.NoError(p.h, p.s.ProcessQueryMsg(&lnwire.ReplyChannelRange{
		NumBlocks:    latestKnownHeight,
		Complete:     1,
		ShortChanIDs: p.h.chans,
	}, nil))

	<-p.h.series.filterReq
	p.h.series.filterResp <- p.h.chans
	synctest.Wait()
}

// replyInvalidRange answers our QueryChannelRange with blocks that we didn't
// ask for.
func (p *stallPeer) replyInvalidRange() {
	p.h.Helper()

	require.NoError(p.h, p.s.ProcessQueryMsg(&lnwire.ReplyChannelRange{
		NumBlocks: latestKnownHeight + 1,
		Complete:  1,
	}, nil))
	synctest.Wait()
}

// replyEnd completes the answer to our QueryShortChanIDs.
func (p *stallPeer) replyEnd() {
	p.h.Helper()

	require.NoError(p.h, p.s.ProcessQueryMsg(
		&lnwire.ReplyShortChanIDsEnd{Complete: 1}, nil,
	))
	synctest.Wait()
}

// completeSync answers all queries of a historical sync, and asserts that we
// then consider the graph as synced and request graph updates from the peer.
func (p *stallPeer) completeSync() {
	p.h.Helper()

	p.replyRange()
	p.assertChanQuery(p.h.chans[:requestBatchSize])
	p.replyEnd()
	p.assertChanQuery(p.h.chans[requestBatchSize:])
	require.False(p.h, p.h.mgr.IsGraphSynced())
	p.replyEnd()
	p.assertSynced()
}

// assertSynced asserts that the graph is synced and that we request graph
// updates from the peer.
func (p *stallPeer) assertSynced() {
	p.h.Helper()

	require.True(p.h, p.h.mgr.IsGraphSynced())
	assertActiveGossipTimestampRange(p.h.T, p.mockPeer)
	assertSyncerStatus(p.h.T, p.s, chansSynced, ActiveSync)
}

// TestSyncManagerStalledHistoricalSyncer asserts that the initial historical
// sync completes if peers stop answering our queries.
func TestSyncManagerStalledHistoricalSyncer(t *testing.T) {
	t.Parallel()

	// A peer which never answers is replaced after the timeout. If it
	// answers later on, we don't ask it for the channels again.
	runStallTest(t, "silent on range query", 2, func(h *stallHarness,
		peers []*stallPeer) {

		h.sleep(queryReplyTimeout - time.Nanosecond)
		peers[1].assertIdle()
		h.sleep(time.Nanosecond)
		peers[1].assertRangeQuery()
		peers[1].completeSync()

		peers[0].assertIdle()
		peers[0].replyRange()
		peers[0].assertIdle()
		require.Equal(h, chansSynced, peers[0].s.syncState())
	})

	// The late reply to the last query of the stalled peer completes the
	// sync, even though another peer took it over. It's promoted right
	// away, and the replacement once it is done as well.
	runStallTest(t, "silent on channel query", 2, func(h *stallHarness,
		peers []*stallPeer) {

		peers[0].replyRange()
		peers[0].assertChanQuery(h.chans[:requestBatchSize])
		peers[0].replyEnd()
		peers[0].assertChanQuery(h.chans[requestBatchSize:])

		h.sleep(queryReplyTimeout)
		require.Equal(h, waitingQueryChanReply, peers[0].s.syncState())
		peers[1].assertRangeQuery()

		require.False(h, h.mgr.IsGraphSynced())
		peers[0].replyEnd()
		peers[0].assertSynced()

		peers[1].replyRange()
		peers[1].assertChanQuery(h.chans[:requestBatchSize])
		peers[1].replyEnd()
		peers[1].assertChanQuery(h.chans[requestBatchSize:])
		peers[1].replyEnd()
		peers[1].assertSynced()
	})

	// The sync is handed on until it reaches a peer which answers.
	runStallTest(t, "two silent peers", 3, func(h *stallHarness,
		peers []*stallPeer) {

		h.sleep(queryReplyTimeout)
		second, third := peers[1], peers[2]
		if len(second.sentMsgs) == 0 {
			second, third = third, second
		}
		second.assertRangeQuery()
		third.assertIdle()

		h.sleep(queryReplyTimeout)
		third.assertRangeQuery()
		third.completeSync()
	})

	// A peer isn't replaced for as long as some channels of the current
	// batch are added to the graph within each timeout.
	runStallTest(t, "slow channel query", 2, func(h *stallHarness,
		peers []*stallPeer) {

		first := h.chans[:requestBatchSize]
		second := h.chans[requestBatchSize:]

		peers[0].replyRange()
		peers[0].assertChanQuery(first)
		for i := range 3 {
			h.series.add(first[i])
			h.sleep(queryReplyTimeout)
			peers[1].assertIdle()
		}

		// The next batch is tracked on its own.
		peers[0].replyEnd()
		peers[0].assertChanQuery(second)
		h.series.add(second[0])
		h.sleep(queryReplyTimeout)
		peers[1].assertIdle()

		// More channels of the previous batch make no difference.
		h.series.add(first...)
		h.sleep(queryReplyTimeout)
		peers[1].assertRangeQuery()
		peers[1].completeSync()
	})

	// If we can't tell whether there was any progress, we assume that there
	// was none.
	runStallTest(t, "progress unknown", 2, func(h *stallHarness,
		peers []*stallPeer) {

		peers[0].replyRange()
		peers[0].assertChanQuery(h.chans[:requestBatchSize])
		h.series.add(h.chans...)
		h.series.setErr(errors.New("graph unavailable"))

		h.sleep(queryReplyTimeout)
		peers[1].assertRangeQuery()
		peers[1].completeSync()
	})

	// Replies of the wrong type don't buy a peer more time.
	runStallTest(t, "wrong reply to range query", 2, func(h *stallHarness,
		peers []*stallPeer) {

		h.sleep(queryReplyTimeout - time.Minute)
		require.Error(h, peers[0].s.ProcessQueryMsg(
			&lnwire.ReplyShortChanIDsEnd{Complete: 1}, nil,
		))

		h.sleep(time.Minute)
		peers[1].assertRangeQuery()
		peers[1].completeSync()
	})
	runStallTest(t, "wrong reply to channel query", 2, func(h *stallHarness,
		peers []*stallPeer) {

		peers[0].replyRange()
		peers[0].assertChanQuery(h.chans[:requestBatchSize])

		h.sleep(queryReplyTimeout - time.Minute)
		require.Error(h, peers[0].s.ProcessQueryMsg(
			&lnwire.ReplyChannelRange{
				NumBlocks: latestKnownHeight,
				Complete:  1,
			}, nil,
		))

		h.sleep(time.Minute)
		peers[1].assertRangeQuery()
		peers[1].completeSync()
	})

	// Without another peer, we wait for as long as it takes.
	runStallTest(t, "no other peer", 1, func(h *stallHarness,
		peers []*stallPeer) {

		h.sleep(3 * queryReplyTimeout)
		peers[0].completeSync()
	})

	// If the stalled peer completes the sync after all, we promote it right
	// away, and no longer need to replace the peer that took over.
	runStallTest(t, "stalled peer completes", 3, func(h *stallHarness,
		peers []*stallPeer) {

		h.chans = nil

		h.sleep(queryReplyTimeout)
		second, third := peers[1], peers[2]
		if len(second.sentMsgs) == 0 {
			second, third = third, second
		}
		second.assertRangeQuery()
		peers[0].replyRange()
		peers[0].assertSynced()
		third.assertSynced()

		h.sleep(queryReplyTimeout)
		peers[0].assertIdle()
		third.assertIdle()

		second.replyRange()
		second.assertSynced()
	})

	// That a peer was replaced must not affect its next sync.
	runStallTest(t, "replaced peer syncs again", 2, func(h *stallHarness,
		peers []*stallPeer) {

		h.sleep(queryReplyTimeout)
		peers[1].assertRangeQuery()
		peers[0].replyInvalidRange()
		peers[1].disconnect()

		// The invalid reply excludes the peer from one scheduled sync.
		h.tick()
		peers[0].assertIdle()
		h.tick()
		peers[0].assertRangeQuery()
		peers[0].completeSync()
	})

	// A peer which connects after the stall takes over at the next timeout.
	runStallTest(t, "peer connects later", 1, func(h *stallHarness,
		peers []*stallPeer) {

		h.sleep(queryReplyTimeout + time.Second)
		peer := h.connect()
		peer.assertIdle()

		h.sleep(queryReplyTimeout)
		peer.assertRangeQuery()
		peer.completeSync()
	})
}

// TestSyncManagerLostHistoricalReplacement asserts that the initial historical
// sync completes if the peer which took over from a stalled one doesn't
// complete it either.
func TestSyncManagerLostHistoricalReplacement(t *testing.T) {
	t.Parallel()

	// If the replacement is gone, the sync carries on with the stalled
	// peer once it answers.
	runStallTest(t, "disconnects", 2, func(h *stallHarness,
		peers []*stallPeer) {

		h.sleep(queryReplyTimeout)
		peers[1].assertRangeQuery()
		peers[1].disconnect()

		peers[0].assertIdle()
		peers[0].completeSync()
	})

	// The same goes for a replacement with an invalid reply.
	runStallTest(t, "invalid reply", 2, func(h *stallHarness,
		peers []*stallPeer) {

		h.sleep(queryReplyTimeout)
		peers[1].assertRangeQuery()
		peers[1].replyInvalidRange()

		peers[0].assertIdle()
		peers[0].completeSync()
	})

	// If the stalled peer still doesn't answer, another one takes over.
	runStallTest(t, "disconnects, peer connects later", 2,
		func(h *stallHarness, peers []*stallPeer) {
			h.sleep(queryReplyTimeout)
			peers[1].assertRangeQuery()
			peers[1].disconnect()

			peer := h.connect()
			h.sleep(queryReplyTimeout)
			peer.assertRangeQuery()
			peer.completeSync()
		},
	)

	// If we don't wait for any peer, the next one to connect starts the
	// sync over right away.
	runStallTest(t, "disconnects, no peer left", 2,
		func(h *stallHarness, peers []*stallPeer) {
			peers[0].replyInvalidRange()
			peers[1].assertRangeQuery()
			peers[1].disconnect()

			peer := h.connect()
			peer.assertRangeQuery()
			peer.completeSync()
		},
	)

	// A peer which answered after it was replaced has ended its sync. If
	// its replacement disconnects, the peer is asked again.
	runStallTest(t, "disconnects after late answer", 2,
		func(h *stallHarness, peers []*stallPeer) {
			h.sleep(queryReplyTimeout)
			peers[1].assertRangeQuery()
			peers[0].replyRange()
			peers[0].assertIdle()

			peers[1].disconnect()
			peers[0].assertRangeQuery()
			peers[0].completeSync()
		},
	)

	// It is also asked again if its replacement stalls.
	runStallTest(t, "stalls after late answer", 2,
		func(h *stallHarness, peers []*stallPeer) {
			h.sleep(queryReplyTimeout)
			peers[1].assertRangeQuery()
			peers[0].replyRange()
			peers[0].assertIdle()

			h.sleep(queryReplyTimeout)
			peers[0].assertRangeQuery()
			peers[0].completeSync()
		},
	)

	// If all peers keep stalling, we only ask one of them again until the
	// next scheduled sync, rather than adding a sync with each timeout.
	runStallTest(t, "asked again once per scheduled sync", 4,
		func(h *stallHarness, peers []*stallPeer) {
			// asked returns the only peer that was sent a query.
			asked := func() *stallPeer {
				var peer *stallPeer
				for _, p := range peers {
					if len(p.sentMsgs) == 0 {
						continue
					}
					require.Nil(h, peer)
					peer = p
				}
				require.NotNil(h, peer)
				peer.assertRangeQuery()

				return peer
			}

			// Each peer takes over once, and the one before it
			// answers late.
			current := peers[0]
			for range len(peers) - 1 {
				h.sleep(queryReplyTimeout)
				next := asked()
				current.replyRange()
				current.assertIdle()
				current = next
			}

			// Now, one is asked again, but no other after that.
			h.sleep(queryReplyTimeout)
			asked()
			h.sleep(3 * queryReplyTimeout)
			for _, p := range peers {
				p.assertIdle()
			}

			// The scheduled sync starts over with one of the two
			// remaining peers. The other one takes over from it,
			// and the first is asked again.
			h.tick()
			first := asked()
			h.sleep(queryReplyTimeout)
			asked()
			first.replyRange()
			first.assertIdle()
			h.sleep(queryReplyTimeout)
			require.Same(h, first, asked())
			first.completeSync()
		},
	)

	// If the only peer sends an invalid reply, we must not depend on it
	// any longer. It returns to chansSynced without having synced.
	runStallTest(t, "no other peer after invalid reply", 1,
		func(h *stallHarness, peers []*stallPeer) {
			peers[0].replyInvalidRange()
			peers[0].assertIdle()
			assertSyncerStatus(
				h.T, peers[0].s, chansSynced, PassiveSync,
			)
			require.False(h, h.mgr.IsGraphSynced())

			peer := h.connect()
			peer.assertRangeQuery()
			peer.completeSync()
		},
	)

	// If the stalled peer completes the sync, all passive peers that are
	// done are promoted, and it no longer matters if we lose the
	// replacement.
	runStallTest(t, "disconnects after late completion", 3,
		func(h *stallHarness, peers []*stallPeer) {
			h.chans = nil

			// An invalid reply rules out the first peer.
			peers[0].replyInvalidRange()
			second, third := peers[1], peers[2]
			if len(second.sentMsgs) == 0 {
				second, third = third, second
			}
			second.assertRangeQuery()

			h.sleep(queryReplyTimeout)
			third.assertRangeQuery()
			second.replyRange()
			second.assertSynced()
			peers[0].assertSynced()

			// There is no need to start another sync.
			third.disconnect()
			second.assertIdle()
			peers[0].assertIdle()
		},
	)
	runStallTest(t, "invalid reply after late completion", 2,
		func(h *stallHarness, peers []*stallPeer) {
			h.chans = nil

			h.sleep(queryReplyTimeout)
			peers[1].assertRangeQuery()
			peers[0].replyRange()
			peers[0].assertSynced()

			peers[1].replyInvalidRange()
			peers[0].assertIdle()
		},
	)

	// If we lose the replacement after that, we don't depend on any other
	// peer that is still stalled either.
	runStallTest(t, "disconnects after late completion, one stalled", 3,
		func(h *stallHarness, peers []*stallPeer) {
			h.chans = nil

			h.sleep(queryReplyTimeout)
			second, third := peers[1], peers[2]
			if len(second.sentMsgs) == 0 {
				second, third = third, second
			}
			second.assertRangeQuery()
			h.sleep(queryReplyTimeout)
			third.assertRangeQuery()

			second.replyRange()
			second.assertSynced()
			third.disconnect()

			h.sleep(2 * queryReplyTimeout)
			second.assertIdle()
			peers[0].assertIdle()
		},
	)

	// If we lose all peers, we sync again with the next one to connect. The
	// graph is still considered synced from before, but that sync must be
	// replaced as well if it can't be completed.
	runResyncTest := func(name string, lose func(*stallHarness,
		*stallPeer)) {

		runStallTest(t, name, 1, func(h *stallHarness,
			peers []*stallPeer) {

			h.chans = nil
			peers[0].replyRange()
			peers[0].assertSynced()
			peers[0].disconnect()

			first := h.connect()
			first.assertRangeQuery()
			second := h.connect()
			assertActiveGossipTimestampRange(h.T, second.mockPeer)

			lose(h, first)
			second.assertRangeQuery()
			second.replyRange()
			second.assertIdle()
		})
	}
	runResyncTest("resync, disconnects", func(_ *stallHarness,
		p *stallPeer) {

		p.disconnect()
	})
	runResyncTest("resync, invalid reply", func(_ *stallHarness,
		p *stallPeer) {

		p.replyInvalidRange()
	})
	runResyncTest("resync, stalls", func(h *stallHarness, _ *stallPeer) {
		h.sleep(queryReplyTimeout)
	})

	// If both peers take longer than the timeout for each reply, they must
	// not keep taking over from each other.
	runStallTest(t, "both slow", 2, func(h *stallHarness,
		peers []*stallPeer) {

		h.sleep(queryReplyTimeout)
		peers[1].assertRangeQuery()
		h.sleep(time.Minute)
		peers[0].replyRange()

		// Here, the replacement stalls as well and the first peer is
		// asked again, but the replacement may carry on.
		h.sleep(queryReplyTimeout)
		peers[0].assertRangeQuery()
		peers[1].replyRange()
		peers[1].assertChanQuery(h.chans[:requestBatchSize])
		h.sleep(queryReplyTimeout + time.Minute)
		peers[1].replyEnd()
		peers[1].assertChanQuery(h.chans[requestBatchSize:])
		h.sleep(queryReplyTimeout + time.Minute)
		peers[1].replyEnd()

		// The first peer never answered this time, but there is nothing
		// left to wait for.
		peers[1].assertSynced()
	})
}
