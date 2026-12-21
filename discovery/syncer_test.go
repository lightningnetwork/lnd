package discovery

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"math"
	"reflect"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/davecgh/go-spew/spew"
	graphdb "github.com/lightningnetwork/lnd/graph/db"
	"github.com/lightningnetwork/lnd/lnpeer"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

const (
	defaultEncoding   = lnwire.EncodingSortedPlain
	latestKnownHeight = 1337
)

var (
	defaultChunkSize = encodingTypeToChunkSize[defaultEncoding]
)

type horizonQuery struct {
	start time.Time
	end   time.Time
}
type filterRangeReq struct {
	startHeight, endHeight uint32
}

type mockChannelGraphTimeSeries struct {
	highestID      lnwire.ShortChannelID
	highestIDCalls atomic.Int32

	horizonReq  chan horizonQuery
	horizonResp chan []lnwire.Message

	filterReq  chan []graphdb.ChannelUpdateInfo
	filterResp chan []lnwire.ShortChannelID

	filterRangeReqs chan filterRangeReq
	filterRangeResp chan []lnwire.ShortChannelID

	annReq  chan []lnwire.ShortChannelID
	annResp chan []lnwire.Message

	updateReq  chan lnwire.ShortChannelID
	updateResp chan []*lnwire.ChannelUpdate1
}

func newMockChannelGraphTimeSeries(
	hID lnwire.ShortChannelID) *mockChannelGraphTimeSeries {

	return &mockChannelGraphTimeSeries{
		highestID: hID,

		horizonReq:  make(chan horizonQuery, 1),
		horizonResp: make(chan []lnwire.Message, 1),

		filterReq:  make(chan []graphdb.ChannelUpdateInfo, 1),
		filterResp: make(chan []lnwire.ShortChannelID, 1),

		filterRangeReqs: make(chan filterRangeReq, 1),
		filterRangeResp: make(chan []lnwire.ShortChannelID, 1),

		annReq:  make(chan []lnwire.ShortChannelID, 1),
		annResp: make(chan []lnwire.Message, 1),

		updateReq:  make(chan lnwire.ShortChannelID, 1),
		updateResp: make(chan []*lnwire.ChannelUpdate1, 1),
	}
}

func (m *mockChannelGraphTimeSeries) HighestChanID(_ context.Context,
	_ chainhash.Hash) (*lnwire.ShortChannelID, error) {

	m.highestIDCalls.Add(1)
	return &m.highestID, nil
}

func (m *mockChannelGraphTimeSeries) UpdatesInHorizon(_ context.Context,
	startTime, endTime time.Time) iter.Seq2[lnwire.Message, error] {

	return func(yield func(lnwire.Message, error) bool) {
		m.horizonReq <- horizonQuery{
			startTime, endTime,
		}

		// We'll get the response from the channel, then yield it
		// immediately.
		msgs := <-m.horizonResp
		for _, msg := range msgs {
			if !yield(msg, nil) {
				return
			}
		}
	}
}

func (m *mockChannelGraphTimeSeries) FilterKnownChanIDs(chain chainhash.Hash,
	superSet []graphdb.ChannelUpdateInfo,
	isZombieChan func(graphdb.ChannelUpdateInfo) bool) (
	[]lnwire.ShortChannelID, error) {

	m.filterReq <- superSet

	return <-m.filterResp, nil
}
func (m *mockChannelGraphTimeSeries) FilterChannelRange(chain chainhash.Hash,
	startHeight, endHeight uint32, withTimestamps bool) (
	[]graphdb.BlockChannelRange, error) {

	m.filterRangeReqs <- filterRangeReq{startHeight, endHeight}
	reply := <-m.filterRangeResp

	channelsPerBlock := make(map[uint32][]graphdb.ChannelUpdateInfo)
	for _, cid := range reply {
		channelsPerBlock[cid.BlockHeight] = append(
			channelsPerBlock[cid.BlockHeight],
			graphdb.ChannelUpdateInfo{
				ShortChannelID: cid,
			},
		)
	}

	// Return the channel ranges in ascending block height order.
	blocks := make([]uint32, 0, len(channelsPerBlock))
	for block := range channelsPerBlock {
		blocks = append(blocks, block)
	}
	sort.Slice(blocks, func(i, j int) bool {
		return blocks[i] < blocks[j]
	})

	channelRanges := make(
		[]graphdb.BlockChannelRange, 0, len(channelsPerBlock),
	)
	for _, block := range blocks {
		channelRanges = append(
			channelRanges, graphdb.BlockChannelRange{
				Height:   block,
				Channels: channelsPerBlock[block],
			},
		)
	}

	return channelRanges, nil
}

func (m *mockChannelGraphTimeSeries) FetchChanAnns(chain chainhash.Hash,
	shortChanIDs []lnwire.ShortChannelID) ([]lnwire.Message, error) {

	m.annReq <- shortChanIDs

	return <-m.annResp, nil
}
func (m *mockChannelGraphTimeSeries) FetchChanUpdates(chain chainhash.Hash,
	shortChanID lnwire.ShortChannelID) ([]*lnwire.ChannelUpdate1, error) {

	m.updateReq <- shortChanID

	return <-m.updateResp, nil
}

var _ ChannelGraphTimeSeries = (*mockChannelGraphTimeSeries)(nil)

// newTestSyncer creates a new test instance of a GossipSyncer. A buffered
// message channel is returned for intercepting messages sent from the syncer,
// in addition to a mock channel series which allows the test to control which
// messages the syncer knows of or wishes to filter out. The variadic flags are
// treated as positional arguments where the first index signals that the syncer
// should spawn a channelGraphSyncer and second index signals that the syncer
// should spawn a replyHandler. Any flags beyond the first two are currently
// ignored. If no flags are provided, both a channelGraphSyncer and replyHandler
// will be spawned by default.
func newTestSyncer(hID lnwire.ShortChannelID,
	encodingType lnwire.QueryEncoding, chunkSize int32,
	flags ...bool) (chan []lnwire.Message,
	*GossipSyncer, *mockChannelGraphTimeSeries) {

	var (
		syncChannels = true
		replyQueries = true
		timestamps   = false
	)
	if len(flags) > 0 {
		syncChannels = flags[0]
	}
	if len(flags) > 1 {
		replyQueries = flags[1]
	}
	if len(flags) > 2 {
		timestamps = flags[2]
	}

	msgChan := make(chan []lnwire.Message, 20)
	cfg := gossipSyncerCfg{
		channelSeries:          newMockChannelGraphTimeSeries(hID),
		encodingType:           encodingType,
		chunkSize:              chunkSize,
		batchSize:              chunkSize,
		noSyncChannels:         !syncChannels,
		noReplyQueries:         !replyQueries,
		noTimestampQueryOption: !timestamps,
		sendMsg: func(_ context.Context, _ bool,
			msgs ...lnwire.Message) error {

			msgChan <- msgs
			return nil
		},
		bestHeight: func() uint32 {
			return latestKnownHeight
		},
		markGraphSynced:          func() {},
		maxQueryChanRangeReplies: maxQueryChanRangeReplies,
		timestampQueueSize:       10,
	}

	syncerSema := make(chan struct{}, 1)
	syncerSema <- struct{}{}

	syncer := newGossipSyncer(cfg, syncerSema)

	//nolint:forcetypeassert
	return msgChan, syncer, cfg.channelSeries.(*mockChannelGraphTimeSeries)
}

// errorInjector provides thread-safe error injection for test syncers and
// tracks the number of send attempts to detect endless loops.
type errorInjector struct {
	mu           sync.Mutex
	err          error
	attemptCount int
}

// setError sets the error that will be returned by sendMsg calls.
func (ei *errorInjector) setError(err error) {
	ei.mu.Lock()
	defer ei.mu.Unlock()
	ei.err = err
}

// getError retrieves the current error in a thread-safe manner and increments
// the attempt counter.
func (ei *errorInjector) getError() error {
	ei.mu.Lock()
	defer ei.mu.Unlock()
	ei.attemptCount++

	return ei.err
}

// getAttemptCount returns the number of times sendMsg was called.
func (ei *errorInjector) getAttemptCount() int {
	ei.mu.Lock()
	defer ei.mu.Unlock()
	return ei.attemptCount
}

// newErrorInjectingSyncer creates a GossipSyncer with controllable error
// injection for testing error handling. The returned errorInjector can be used
// to inject errors into sendMsg calls.
func newErrorInjectingSyncer(hID lnwire.ShortChannelID, chunkSize int32) (
	*GossipSyncer, *errorInjector, chan []lnwire.Message) {

	ei := &errorInjector{}
	msgChan := make(chan []lnwire.Message, 20)

	cfg := gossipSyncerCfg{
		channelSeries:          newMockChannelGraphTimeSeries(hID),
		encodingType:           defaultEncoding,
		chunkSize:              chunkSize,
		batchSize:              chunkSize,
		noSyncChannels:         false,
		noReplyQueries:         true,
		noTimestampQueryOption: false,
		sendMsg: func(_ context.Context, _ bool,
			msgs ...lnwire.Message) error {

			// Check if we should inject an error.
			if err := ei.getError(); err != nil {
				return err
			}

			msgChan <- msgs
			return nil
		},
		bestHeight: func() uint32 {
			return latestKnownHeight
		},
		markGraphSynced:          func() {},
		maxQueryChanRangeReplies: maxQueryChanRangeReplies,
		timestampQueueSize:       10,
	}

	syncerSema := make(chan struct{}, 1)
	syncerSema <- struct{}{}

	syncer := newGossipSyncer(cfg, syncerSema)

	return syncer, ei, msgChan
}

// assertSyncerExitsCleanly verifies that a syncer stops cleanly within the
// given timeout. This is used to ensure error handling doesn't cause endless
// loops.
func assertSyncerExitsCleanly(t *testing.T, syncer *GossipSyncer,
	timeout time.Duration) {

	t.Helper()

	stopChan := make(chan struct{})
	go func() {
		syncer.Stop()
		close(stopChan)
	}()

	select {
	case <-stopChan:
		// Success - syncer stopped cleanly.
	case <-time.After(timeout):
		t.Fatal(
			"syncer did not stop within timeout - possible " +
				"endless loop",
		)
	}
}

// TestGossipSyncerFilterGossipMsgsNoHorizon tests that if the remote peer
// doesn't have a horizon set, then we won't send any incoming messages to it.
func TestGossipSyncerFilterGossipMsgsNoHorizon(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// First, we'll create a GossipSyncer instance with a canned sendToPeer
	// message to allow us to intercept their potential sends.
	msgChan, syncer, _ := newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding,
		defaultChunkSize,
	)

	// With the syncer created, we'll create a set of messages to filter
	// through the gossiper to the target peer.
	msgs := []msgWithSenders{
		{
			msg: &lnwire.NodeAnnouncement1{
				Timestamp: uint32(time.Now().Unix()),
			},
		},
		{
			msg: &lnwire.NodeAnnouncement1{
				Timestamp: uint32(time.Now().Unix()),
			},
		},
	}

	// We'll then attempt to filter the set of messages through the target
	// peer.
	syncer.FilterGossipMsgs(ctx, msgs...)

	// As the remote peer doesn't yet have a gossip timestamp set, we
	// shouldn't receive any outbound messages.
	select {
	case msg := <-msgChan:
		t.Fatalf("received message but shouldn't have: %v",
			spew.Sdump(msg))

	case <-time.After(time.Millisecond * 10):
	}
}

func unixStamp(a int64) uint32 {
	t := time.Unix(a, 0)
	return uint32(t.Unix())
}

// TestGossipSyncerFilterGossipMsgsAll tests that we're able to properly filter
// out a set of incoming messages based on the set remote update horizon for a
// peer. We tests all messages type, and all time straddling. We'll also send a
// channel ann that already has a channel update on disk.
func TestGossipSyncerFilterGossipMsgsAllInMemory(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// First, we'll create a GossipSyncer instance with a canned sendToPeer
	// message to allow us to intercept their potential sends.
	msgChan, syncer, chanSeries := newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding,
		defaultChunkSize,
	)

	// We'll create then apply a remote horizon for the target peer with a
	// set of manually selected timestamps.
	remoteHorizon := &lnwire.GossipTimestampRange{
		FirstTimestamp: unixStamp(25000),
		TimestampRange: uint32(1000),
	}
	syncer.remoteUpdateHorizon = remoteHorizon

	// With the syncer created, we'll create a set of messages to filter
	// through the gossiper to the target peer. Our message will consist of
	// one node announcement above the horizon, one below. Additionally,
	// we'll include a chan ann with an update below the horizon, one
	// with an update timestamp above the horizon, and one without any
	// channel updates at all.
	msgs := []msgWithSenders{
		{
			// Node ann above horizon.
			msg: &lnwire.NodeAnnouncement1{
				Timestamp: unixStamp(25001),
			},
		},
		{
			// Node ann below horizon.
			msg: &lnwire.NodeAnnouncement1{
				Timestamp: unixStamp(5),
			},
		},
		{
			// Node ann above horizon.
			msg: &lnwire.NodeAnnouncement1{
				Timestamp: unixStamp(999999),
			},
		},
		{
			// Ann tuple below horizon.
			msg: &lnwire.ChannelAnnouncement1{
				ShortChannelID: lnwire.NewShortChanIDFromInt(10),
			},
		},
		{
			msg: &lnwire.ChannelUpdate1{
				ShortChannelID: lnwire.NewShortChanIDFromInt(10),
				Timestamp:      unixStamp(5),
			},
		},
		{
			// Ann tuple above horizon.
			msg: &lnwire.ChannelAnnouncement1{
				ShortChannelID: lnwire.NewShortChanIDFromInt(15),
			},
		},
		{
			msg: &lnwire.ChannelUpdate1{
				ShortChannelID: lnwire.NewShortChanIDFromInt(15),
				Timestamp:      unixStamp(25002),
			},
		},
		{
			// Ann tuple beyond horizon.
			msg: &lnwire.ChannelAnnouncement1{
				ShortChannelID: lnwire.NewShortChanIDFromInt(20),
			},
		},
		{
			msg: &lnwire.ChannelUpdate1{
				ShortChannelID: lnwire.NewShortChanIDFromInt(20),
				Timestamp:      unixStamp(999999),
			},
		},
		{
			// Ann w/o an update at all, the update in the DB will
			// be below the horizon.
			msg: &lnwire.ChannelAnnouncement1{
				ShortChannelID: lnwire.NewShortChanIDFromInt(25),
			},
		},
	}

	// Before we send off the query, we'll ensure we send the missing
	// channel update for that final ann. It will be below the horizon, so
	// shouldn't be sent anyway.
	errCh := make(chan error, 1)
	go func() {
		select {
		case <-time.After(time.Second * 15):
			errCh <- errors.New("no query received")
			return
		case query := <-chanSeries.updateReq:
			// It should be asking for the chan updates of short
			// chan ID 25.
			expectedID := lnwire.NewShortChanIDFromInt(25)
			if expectedID != query {
				errCh <- fmt.Errorf("wrong query id: expected %v, got %v",
					expectedID, query)
				return
			}

			// If so, then we'll send back the missing update.
			chanSeries.updateResp <- []*lnwire.ChannelUpdate1{
				{
					ShortChannelID: lnwire.NewShortChanIDFromInt(25),
					Timestamp:      unixStamp(5),
				},
			}
			errCh <- nil
		}
	}()

	// We'll then instruct the gossiper to filter this set of messages.
	syncer.FilterGossipMsgs(ctx, msgs...)

	// Out of all the messages we sent in, we should only get 3 of them
	// back.
	msgReceived := make([]lnwire.Message, 0, 3)
	for {
		select {
		case <-time.After(time.Second * 1):
			t.Fatalf("timeout receiving msg, want 3 msgs, got %v "+
				"messages: %v", len(msgReceived), msgReceived)

		case msgs := <-msgChan:
			msgReceived = append(msgReceived, msgs...)
		}

		if len(msgReceived) == 3 {
			break
		}
	}

	// Wait for error from goroutine.
	select {
	case <-time.After(time.Second * 30):
		t.Fatalf("goroutine did not return within 30 seconds")
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestGossipSyncerLiveHorizonCoversInFlightUpdates asserts that a channel
// update signed shortly before we enable live updates from a peer, but only
// accepted by that peer after it answered our sync queries, is still relayed
// to us.
//
// The remote peer filters relayed gossip by the timestamp the message was
// signed with. If our update horizon started at the current time, such an
// update would neither be part of the peer's query replies nor pass its relay
// filter, and since a range sync only compares channel IDs, we'd never learn
// that half of the channel's policy.
func TestGossipSyncerLiveHorizonCoversInFlightUpdates(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// The update was signed by its origin node a few seconds before we
	// enable live updates, and is still in flight at our peer.
	signedAt := time.Now().Add(-3 * time.Second)

	// Our syncer moves to an active sync, which makes it send its update
	// horizon to the peer.
	localMsgs, localSyncer, _ := newTestSyncer(
		lnwire.ShortChannelID{BlockHeight: latestKnownHeight},
		defaultEncoding, defaultChunkSize,
	)
	localSyncer.setSyncState(chansSynced)
	localSyncer.setSyncType(PassiveSync)
	localSyncer.Start()
	defer localSyncer.Stop()

	require.NoError(t, localSyncer.ProcessSyncTransition(ActiveSync))

	var horizon *lnwire.GossipTimestampRange
	select {
	case msgs := <-localMsgs:
		require.Len(t, msgs, 1)
		require.IsType(t, &lnwire.GossipTimestampRange{}, msgs[0])
		horizon, _ = msgs[0].(*lnwire.GossipTimestampRange)

	case <-time.After(time.Second):
		require.FailNow(t, "no update horizon sent")
	}

	// The peer's syncer for us applies that horizon. Once the peer has
	// accepted the in-flight update, it filters the update through the
	// horizon before relaying it to us.
	remoteMsgs, remoteSyncer, _ := newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding,
		defaultChunkSize,
	)
	remoteSyncer.remoteUpdateHorizon = horizon

	update := &lnwire.ChannelUpdate1{
		ShortChannelID: lnwire.NewShortChanIDFromInt(10),
		Timestamp:      uint32(signedAt.Unix()),
	}
	remoteSyncer.FilterGossipMsgs(ctx, msgWithSenders{msg: update})

	select {
	case msgs := <-remoteMsgs:
		require.Equal(t, []lnwire.Message{update}, msgs)

	case <-time.After(time.Second):
		require.FailNow(t, "in-flight channel update was not relayed")
	}
}

// TestGossipSyncerApplyNoHistoricalGossipFilter tests that once a gossip filter
// is applied for the remote peer, then we don't send the peer all known
// messages which are within their desired time horizon.
func TestGossipSyncerApplyNoHistoricalGossipFilter(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// First, we'll create a GossipSyncer instance with a canned sendToPeer
	// message to allow us to intercept their potential sends.
	_, syncer, chanSeries := newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding,
		defaultChunkSize,
	)
	syncer.cfg.ignoreHistoricalFilters = true

	// We'll apply this gossip horizon for the remote peer.
	remoteHorizon := &lnwire.GossipTimestampRange{
		FirstTimestamp: unixStamp(25000),
		TimestampRange: uint32(1000),
	}

	// After applying the gossip filter, the chan series should not be
	// queried using the updated horizon.
	errChan := make(chan error, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()

		select {
		// No query received, success.
		case <-time.After(3 * time.Second):
			errChan <- nil

		// Unexpected query received.
		case <-chanSeries.horizonReq:
			errChan <- errors.New("chan series should not have been " +
				"queried")
		}
	}()

	// We'll now attempt to apply the gossip filter for the remote peer.
	require.NoError(t, syncer.ApplyGossipFilter(ctx, remoteHorizon))

	// Ensure that the syncer's remote horizon was properly updated.
	if !reflect.DeepEqual(syncer.remoteUpdateHorizon, remoteHorizon) {
		t.Fatalf("expected remote horizon: %v, got: %v",
			remoteHorizon, syncer.remoteUpdateHorizon)
	}

	// Wait for the query check to finish.
	wg.Wait()

	// Assert that no query was made as a result of applying the gossip
	// filter.
	err := <-errChan
	if err != nil {
		t.Fatal(err)
	}
}

// TestGossipSyncerApplyGossipFilter tests that once a gossip filter is applied
// for the remote peer, then we send the peer all known messages which are
// within their desired time horizon.
func TestGossipSyncerApplyGossipFilter(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// First, we'll create a GossipSyncer instance with a canned sendToPeer
	// message to allow us to intercept their potential sends.
	msgChan, syncer, chanSeries := newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding,
		defaultChunkSize,
	)

	// We'll apply this gossip horizon for the remote peer.
	remoteHorizon := &lnwire.GossipTimestampRange{
		FirstTimestamp: unixStamp(25000),
		TimestampRange: uint32(1000),
	}

	// Before we apply the horizon, we'll dispatch a response to the query
	// that the syncer will issue.
	errCh := make(chan error, 1)
	go func() {
		select {
		case <-time.After(time.Second * 15):
			errCh <- errors.New("no query recvd")
			return
		case query := <-chanSeries.horizonReq:
			// The syncer should have translated the time range
			// into the proper star time.
			if remoteHorizon.FirstTimestamp != uint32(query.start.Unix()) {
				errCh <- fmt.Errorf("wrong query stamp: expected %v, got %v",
					remoteHorizon.FirstTimestamp, query.start)
				return
			}

			// For this first response, we'll send back an empty
			// set of messages. As result, we shouldn't send any
			// messages.
			chanSeries.horizonResp <- []lnwire.Message{}
			errCh <- nil
		}
	}()

	// We'll now attempt to apply the gossip filter for the remote peer.
	err := syncer.ApplyGossipFilter(ctx, remoteHorizon)
	require.NoError(t, err, "unable to apply filter")

	// There should be no messages in the message queue as we didn't send
	// the syncer and messages within the horizon.
	select {
	case msgs := <-msgChan:
		t.Fatalf("expected no msgs, instead got %v", spew.Sdump(msgs))
	default:
	}

	// Wait for error result from goroutine.
	select {
	case <-time.After(time.Second * 30):
		t.Fatalf("goroutine did not return within 30 seconds")
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	}

	// If we repeat the process, but give the syncer a set of valid
	// messages, then these should be sent to the remote peer.
	go func() {
		select {
		case <-time.After(time.Second * 15):
			errCh <- errors.New("no query recvd")
			return
		case query := <-chanSeries.horizonReq:
			// The syncer should have translated the time range
			// into the proper star time.
			if remoteHorizon.FirstTimestamp != uint32(query.start.Unix()) {
				errCh <- fmt.Errorf("wrong query stamp: expected %v, got %v",
					remoteHorizon.FirstTimestamp, query.start)
				return
			}

			// For this first response, we'll send back a proper
			// set of messages that should be echoed back.
			chanSeries.horizonResp <- []lnwire.Message{
				&lnwire.ChannelUpdate1{
					ShortChannelID: lnwire.NewShortChanIDFromInt(25),
					Timestamp:      unixStamp(5),
				},
			}
			errCh <- nil
		}
	}()
	err = syncer.ApplyGossipFilter(ctx, remoteHorizon)
	require.NoError(t, err, "unable to apply filter")

	// We should get back the exact same message.
	select {
	case <-time.After(time.Second * 15):
		t.Fatalf("no msgs received")

	case msgs := <-msgChan:
		if len(msgs) != 1 {
			t.Fatalf("wrong messages: expected %v, got %v",
				1, len(msgs))
		}
	}

	// Wait for error result from goroutine.
	select {
	case <-time.After(time.Second * 30):
		t.Fatalf("goroutine did not return within 30 seconds")
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestGossipSyncerQueryChannelRangeWrongChainHash tests that if we receive a
// channel range query for the wrong chain, then we send back a response with no
// channels and complete=0.
func TestGossipSyncerQueryChannelRangeWrongChainHash(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// First, we'll create a GossipSyncer instance with a canned sendToPeer
	// message to allow us to intercept their potential sends.
	msgChan, syncer, _ := newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding,
		defaultChunkSize,
	)

	// We'll now ask the syncer to reply to a channel range query, but for a
	// chain that it isn't aware of.
	query := &lnwire.QueryChannelRange{
		ChainHash:        *chaincfg.SimNetParams.GenesisHash,
		FirstBlockHeight: 0,
		NumBlocks:        math.MaxUint32,
	}
	err := syncer.replyChanRangeQuery(ctx, query)
	require.NoError(t, err, "unable to process short chan ID's")

	select {
	case <-time.After(time.Second * 15):
		t.Fatalf("no msgs received")

	case msgs := <-msgChan:
		// We should get back exactly one message, that's a
		// ReplyChannelRange with a matching query, and a complete value
		// of zero.
		if len(msgs) != 1 {
			t.Fatalf("wrong messages: expected %v, got %v",
				1, len(msgs))
		}

		msg, ok := msgs[0].(*lnwire.ReplyChannelRange)
		if !ok {
			t.Fatalf("expected lnwire.ReplyChannelRange, got %T", msg)
		}

		if msg.ChainHash != query.ChainHash {
			t.Fatalf("wrong chain hash: expected %v got %v",
				query.ChainHash, msg.ChainHash)
		}
		if msg.Complete != 0 {
			t.Fatalf("expected complete set to 0, got %v",
				msg.Complete)
		}
	}
}

// TestGossipSyncerReplyShortChanIDsWrongChainHash tests that if we get a chan
// ID query for the wrong chain, then we send back only a short ID end with
// complete=0.
func TestGossipSyncerReplyShortChanIDsWrongChainHash(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// First, we'll create a GossipSyncer instance with a canned sendToPeer
	// message to allow us to intercept their potential sends.
	msgChan, syncer, _ := newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding,
		defaultChunkSize,
	)

	// We'll now ask the syncer to reply to a chan ID query, but for a
	// chain that it isn't aware of.
	err := syncer.replyShortChanIDs(ctx, &lnwire.QueryShortChanIDs{
		ChainHash: *chaincfg.SimNetParams.GenesisHash,
	})
	require.NoError(t, err, "unable to process short chan ID's")

	select {
	case <-time.After(time.Second * 15):
		t.Fatalf("no msgs received")
	case msgs := <-msgChan:

		// We should get back exactly one message, that's a
		// ReplyShortChanIDsEnd with a matching chain hash, and a
		// complete value of zero.
		if len(msgs) != 1 {
			t.Fatalf("wrong messages: expected %v, got %v",
				1, len(msgs))
		}

		msg, ok := msgs[0].(*lnwire.ReplyShortChanIDsEnd)
		if !ok {
			t.Fatalf("expected lnwire.ReplyShortChanIDsEnd "+
				"instead got %T", msg)
		}

		if msg.ChainHash != *chaincfg.SimNetParams.GenesisHash {
			t.Fatalf("wrong chain hash: expected %v, got %v",
				msg.ChainHash, chaincfg.SimNetParams.GenesisHash)
		}
		if msg.Complete != 0 {
			t.Fatalf("complete set incorrectly")
		}
	}
}

// TestGossipSyncerReplyShortChanIDs tests that in the case of a known chain
// hash for a QueryShortChanIDs, we'll return the set of matching
// announcements, as well as an ending ReplyShortChanIDsEnd message.
func TestGossipSyncerReplyShortChanIDs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// First, we'll create a GossipSyncer instance with a canned sendToPeer
	// message to allow us to intercept their potential sends.
	msgChan, syncer, chanSeries := newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding,
		defaultChunkSize,
	)

	queryChanIDs := []lnwire.ShortChannelID{
		lnwire.NewShortChanIDFromInt(1),
		lnwire.NewShortChanIDFromInt(2),
		lnwire.NewShortChanIDFromInt(3),
	}

	queryReply := []lnwire.Message{
		&lnwire.ChannelAnnouncement1{
			ShortChannelID: lnwire.NewShortChanIDFromInt(20),
		},
		&lnwire.ChannelUpdate1{
			ShortChannelID: lnwire.NewShortChanIDFromInt(20),
			Timestamp:      unixStamp(999999),
		},
		&lnwire.NodeAnnouncement1{Timestamp: unixStamp(25001)},
	}

	// We'll then craft a reply to the upcoming query for all the matching
	// channel announcements for a particular set of short channel ID's.
	errCh := make(chan error, 1)
	go func() {
		select {
		case <-time.After(time.Second * 15):
			errCh <- errors.New("no query recvd")
			return
		case chanIDs := <-chanSeries.annReq:
			// The set of chan ID's should match exactly.
			if !reflect.DeepEqual(chanIDs, queryChanIDs) {
				errCh <- fmt.Errorf("wrong chan IDs: expected %v, got %v",
					queryChanIDs, chanIDs)
				return
			}

			// If they do, then we'll send back a response with
			// some canned messages.
			chanSeries.annResp <- queryReply
			errCh <- nil
		}
	}()

	// With our set up above complete, we'll now attempt to obtain a reply
	// from the channel syncer for our target chan ID query.
	err := syncer.replyShortChanIDs(ctx, &lnwire.QueryShortChanIDs{
		ShortChanIDs: queryChanIDs,
	})
	require.NoError(t, err, "unable to query for chan IDs")

	for i := 0; i < len(queryReply)+1; i++ {
		select {
		case <-time.After(time.Second * 15):
			t.Fatalf("no msgs received")

		// We should get back exactly 4 messages. The first 3 are the
		// same messages we sent above, and the query end message.
		case msgs := <-msgChan:
			if len(msgs) != 1 {
				t.Fatalf("wrong number of messages: "+
					"expected %v, got %v", 1, len(msgs))
			}

			isQueryReply := i < len(queryReply)
			finalMsg, ok := msgs[0].(*lnwire.ReplyShortChanIDsEnd)

			switch {
			case isQueryReply &&
				!reflect.DeepEqual(queryReply[i], msgs[0]):

				t.Fatalf("wrong message: expected %v, got %v",
					spew.Sdump(queryReply[i]),
					spew.Sdump(msgs[0]))

			case !isQueryReply && !ok:
				t.Fatalf("expected lnwire.ReplyShortChanIDsEnd"+
					" instead got %T", msgs[3])

			case !isQueryReply && finalMsg.Complete != 1:
				t.Fatalf("complete wasn't set")
			}
		}
	}

	// Wait for error from goroutine.
	select {
	case <-time.After(time.Second * 30):
		t.Fatalf("goroutine did not return within 30 seconds")
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestGossipSyncerReplyChanRangeQuery tests that if we receive a
// QueryChannelRange message, then we'll properly send back a chunked reply to
// the remote peer.
func TestGossipSyncerReplyChanRangeQuery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// We'll use a smaller chunk size so we can easily test all the edge
	// cases.
	const chunkSize = 2

	// We'll now create our test gossip syncer that will shortly respond to
	// our canned query.
	msgChan, syncer, chanSeries := newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding, chunkSize,
	)

	// Next, we'll craft a query to ask for all the new chan ID's after
	// block 100.
	const startingBlockHeight = 100
	const numBlocks = 50
	const endingBlockHeight = startingBlockHeight + numBlocks - 1
	query := &lnwire.QueryChannelRange{
		FirstBlockHeight: uint32(startingBlockHeight),
		NumBlocks:        uint32(numBlocks),
	}

	// We'll then launch a goroutine to reply to the query with a set of 5
	// responses. This will ensure we get two full chunks, and one partial
	// chunk.
	queryResp := []lnwire.ShortChannelID{
		{
			BlockHeight: uint32(startingBlockHeight),
		},
		{
			BlockHeight: 102,
		},
		{
			BlockHeight: 104,
		},
		{
			BlockHeight: 106,
		},
		{
			BlockHeight: 108,
		},
	}

	errCh := make(chan error, 1)
	go func() {
		select {
		case <-time.After(time.Second * 15):
			errCh <- errors.New("no query recvd")
			return
		case filterReq := <-chanSeries.filterRangeReqs:
			// We should be querying for block 100 to 150.
			if filterReq.startHeight != startingBlockHeight &&
				filterReq.endHeight != endingBlockHeight {

				errCh <- fmt.Errorf("wrong height range: %v",
					spew.Sdump(filterReq))
				return
			}

			// If the proper request was sent, then we'll respond
			// with our set of short channel ID's.
			chanSeries.filterRangeResp <- queryResp
			errCh <- nil
		}
	}()

	// With our goroutine active, we'll now issue the query.
	if err := syncer.replyChanRangeQuery(ctx, query); err != nil {
		t.Fatalf("unable to issue query: %v", err)
	}

	// At this point, we'll now wait for the syncer to send the chunked
	// reply. We should get three sets of messages as two of them should be
	// full, while the other is the final fragment.
	const numExpectedChunks = 3
	var prevResp *lnwire.ReplyChannelRange
	respMsgs := make([]lnwire.ShortChannelID, 0, 5)
	for i := 0; i < numExpectedChunks; i++ {
		select {
		case <-time.After(time.Second * 15):
			t.Fatalf("no msgs received")

		case msg := <-msgChan:
			resp := msg[0]
			rangeResp, ok := resp.(*lnwire.ReplyChannelRange)
			if !ok {
				t.Fatalf("expected ReplyChannelRange instead got %T", msg)
			}

			// We'll determine the correct values of each field in
			// each response based on the order that they were sent.
			var (
				expectedFirstBlockHeight uint32
				expectedNumBlocks        uint32
				expectedComplete         uint8
			)

			switch {
			// The first reply should range from our starting block
			// height until it reaches its maximum capacity of
			// channels.
			case i == 0:
				expectedFirstBlockHeight = startingBlockHeight
				expectedNumBlocks = 4

			// The last reply should range starting from the next
			// block of our previous reply up until the ending
			// height of the query. It should also have the Complete
			// bit set.
			case i == numExpectedChunks-1:
				expectedFirstBlockHeight = prevResp.LastBlockHeight() + 1
				expectedNumBlocks = endingBlockHeight - expectedFirstBlockHeight + 1
				expectedComplete = 1

			// Any intermediate replies should range starting from
			// the next block of our previous reply up until it
			// reaches its maximum capacity of channels.
			default:
				expectedFirstBlockHeight = prevResp.LastBlockHeight() + 1
				expectedNumBlocks = 4
			}

			switch {
			case rangeResp.FirstBlockHeight != expectedFirstBlockHeight:
				t.Fatalf("FirstBlockHeight in resp #%d "+
					"incorrect: expected %v, got %v", i+1,
					expectedFirstBlockHeight,
					rangeResp.FirstBlockHeight)

			case rangeResp.NumBlocks != expectedNumBlocks:
				t.Fatalf("NumBlocks in resp #%d incorrect: "+
					"expected %v, got %v", i+1,
					expectedNumBlocks, rangeResp.NumBlocks)

			case rangeResp.Complete != expectedComplete:
				t.Fatalf("Complete in resp #%d incorrect: "+
					"expected %v, got %v", i+1,
					expectedComplete, rangeResp.Complete)
			}

			prevResp = rangeResp
			respMsgs = append(respMsgs, rangeResp.ShortChanIDs...)
		}
	}

	// We should get back exactly 5 short chan ID's, and they should match
	// exactly the ID's we sent as a reply.
	if len(respMsgs) != len(queryResp) {
		t.Fatalf("expected %v chan ID's, instead got %v",
			len(queryResp), spew.Sdump(respMsgs))
	}
	if !reflect.DeepEqual(queryResp, respMsgs) {
		t.Fatalf("mismatched response: expected %v, got %v",
			spew.Sdump(queryResp), spew.Sdump(respMsgs))
	}

	// Wait for error from goroutine.
	select {
	case <-time.After(time.Second * 30):
		t.Fatalf("goroutine did not return within 30 seconds")
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestGossipSyncerReplyChanRangeQueryDenseFirstBlock tests that a dense first
// block does not cause a zero-block reply to be sent before the final reply.
func TestGossipSyncerReplyChanRangeQueryDenseFirstBlock(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	const (
		chunkSize           = 2
		startingBlockHeight = 100
		numBlocks           = 50
	)

	msgChan, syncer, chanSeries := newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding, chunkSize,
	)
	query := &lnwire.QueryChannelRange{
		FirstBlockHeight: startingBlockHeight,
		NumBlocks:        numBlocks,
	}
	chanSeries.filterRangeResp <- []lnwire.ShortChannelID{
		{BlockHeight: startingBlockHeight, TxIndex: 1},
		{BlockHeight: startingBlockHeight, TxIndex: 2},
		{BlockHeight: startingBlockHeight, TxIndex: 3},
	}

	require.NoError(t, syncer.replyChanRangeQuery(ctx, query))

	msg := <-msgChan
	require.Len(t, msg, 1)
	reply, ok := msg[0].(*lnwire.ReplyChannelRange)
	require.True(t, ok)
	require.Equal(t, uint32(startingBlockHeight), reply.FirstBlockHeight)
	require.Equal(t, uint32(numBlocks), reply.NumBlocks)
	require.Equal(t, uint8(1), reply.Complete)
	require.Len(t, reply.ShortChanIDs, chunkSize)
	for _, scid := range reply.ShortChanIDs {
		require.Equal(t, uint32(startingBlockHeight), scid.BlockHeight)
	}

	select {
	case extraMsg := <-msgChan:
		t.Fatalf("unexpected extra reply: %v", extraMsg)
	default:
	}
}

// TestGossipSyncerReplyChanRangeQueryBlockRange tests a variety of
// QueryChannelRange messages to ensure the underlying queries are executed
// with the correct block range.
func TestGossipSyncerReplyChanRangeQueryBlockRange(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// First create our test gossip syncer that will handle and
	// respond to the test queries
	_, syncer, chanSeries := newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding, math.MaxInt32,
	)

	// Next construct test queries with various startBlock and endBlock
	// ranges
	queryReqs := []*lnwire.QueryChannelRange{
		// full range example
		{
			FirstBlockHeight: uint32(0),
			NumBlocks:        uint32(math.MaxUint32),
		},

		// small query example that does not overflow
		{
			FirstBlockHeight: uint32(1000),
			NumBlocks:        uint32(100),
		},

		// overflow example
		{
			FirstBlockHeight: uint32(1000),
			NumBlocks:        uint32(math.MaxUint32),
		},

		// zero-block range at the genesis block
		{
			FirstBlockHeight: uint32(0),
			NumBlocks:        uint32(0),
		},

		// zero-block range after the genesis block
		{
			FirstBlockHeight: uint32(1000),
			NumBlocks:        uint32(0),
		},
	}

	// Next construct the expected filterRangeReq startHeight and endHeight
	// values that we will compare to the captured values
	expFilterReqs := []filterRangeReq{
		{
			startHeight: uint32(0),
			endHeight:   uint32(math.MaxUint32 - 1),
		},
		{
			startHeight: uint32(1000),
			endHeight:   uint32(1099),
		},
		{
			startHeight: uint32(1000),
			endHeight:   uint32(math.MaxUint32),
		},
		{
			startHeight: uint32(0),
			endHeight:   uint32(0),
		},
		{
			startHeight: uint32(1000),
			endHeight:   uint32(1000),
		},
	}

	// We'll then launch a goroutine to capture the filterRangeReqs for
	// each request and return those results once all queries have been
	// received
	resultsCh := make(chan []filterRangeReq, 1)
	errCh := make(chan error, 1)
	go func() {
		// We will capture the values supplied to the chanSeries here
		// and return the results once all the requests have been
		// collected
		capFilterReqs := []filterRangeReq{}

		for filterReq := range chanSeries.filterRangeReqs {
			// capture the filter request so we can compare to the
			// expected values later
			capFilterReqs = append(capFilterReqs, filterReq)

			// Reply with an empty result for each query to allow
			// unblock the caller
			queryResp := []lnwire.ShortChannelID{}
			chanSeries.filterRangeResp <- queryResp

			// Once we have collected all results send the results
			// back to the main thread and terminate the goroutine
			if len(capFilterReqs) == len(expFilterReqs) {
				resultsCh <- capFilterReqs
				return
			}
		}
	}()

	// We'll launch a goroutine to send the query sequentially. This
	// goroutine ensures that the timeout logic below on the mainthread
	// will be reached
	go func() {
		for _, query := range queryReqs {
			err := syncer.replyChanRangeQuery(ctx, query)
			if err != nil {
				errCh <- fmt.Errorf("unable to issue query: %w",
					err)
				return
			}
		}
	}()

	// Wait for the results to be collected and validate that the
	// collected results match the expected results, the timeout to
	// expire, or an error to occur
	select {
	case capFilterReq := <-resultsCh:
		if !reflect.DeepEqual(expFilterReqs, capFilterReq) {
			t.Fatalf("mismatched filter reqs: expected %v, got %v",
				spew.Sdump(expFilterReqs), spew.Sdump(capFilterReq))
		}
	case <-time.After(time.Second * 10):
		t.Fatalf("goroutine did not return within 10 seconds")
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestGossipSyncerReplyChanRangeQueryNoNewChans tests that if we issue a reply
// for a channel range query, and we don't have any new channels, then we send
// back a single response that signals completion.
func TestGossipSyncerReplyChanRangeQueryNoNewChans(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// We'll now create our test gossip syncer that will shortly respond to
	// our canned query.
	msgChan, syncer, chanSeries := newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding,
		defaultChunkSize,
	)

	// Next, we'll craft a query to ask for all the new chan ID's after
	// block 100.
	query := &lnwire.QueryChannelRange{
		FirstBlockHeight: 100,
		NumBlocks:        50,
	}

	// We'll then launch a goroutine to reply to the query no new channels.
	resp := []lnwire.ShortChannelID{}
	errCh := make(chan error, 1)
	go func() {
		select {
		case <-time.After(time.Second * 15):
			errCh <- errors.New("no query recvd")
			return
		case filterReq := <-chanSeries.filterRangeReqs:
			// We should be querying for block 100 to 150.
			if filterReq.startHeight != 100 && filterReq.endHeight != 150 {
				errCh <- fmt.Errorf("wrong height range: %v",
					spew.Sdump(filterReq))
				return
			}
			// If the proper request was sent, then we'll respond
			// with our blank set of short chan ID's.
			chanSeries.filterRangeResp <- resp
			errCh <- nil
		}
	}()

	// With our goroutine active, we'll now issue the query.
	if err := syncer.replyChanRangeQuery(ctx, query); err != nil {
		t.Fatalf("unable to issue query: %v", err)
	}

	// We should get back exactly one message, and the message should
	// indicate that this is the final in the series.
	select {
	case <-time.After(time.Second * 15):
		t.Fatalf("no msgs received")

	case msg := <-msgChan:
		resp := msg[0]
		rangeResp, ok := resp.(*lnwire.ReplyChannelRange)
		if !ok {
			t.Fatalf("expected ReplyChannelRange instead got %T", msg)
		}

		if len(rangeResp.ShortChanIDs) != 0 {
			t.Fatalf("expected no chan ID's, instead "+
				"got: %v", spew.Sdump(rangeResp.ShortChanIDs))
		}
		if rangeResp.Complete != 1 {
			t.Fatalf("complete wasn't set")
		}
	}

	// Wait for error from goroutine.
	select {
	case <-time.After(time.Second * 30):
		t.Fatalf("goroutine did not return within 30 seconds")
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestGossipSyncerGenChanRangeQuery tests that given the current best known
// channel ID, we properly generate an correct initial channel range response.
func TestGossipSyncerGenChanRangeQuery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	// First, we'll create a GossipSyncer instance with a canned sendToPeer
	// message to allow us to intercept their potential sends.
	const startingHeight = 200
	_, syncer, _ := newTestSyncer(
		lnwire.ShortChannelID{BlockHeight: startingHeight},
		defaultEncoding, defaultChunkSize,
	)

	// If we now ask the syncer to generate an initial range query, it
	// should return a start height that's back chanRangeQueryBuffer
	// blocks.
	rangeQuery, err := syncer.genChanRangeQuery(ctx, false)
	require.NoError(t, err, "unable to resp")

	firstHeight := uint32(startingHeight - chanRangeQueryBuffer)
	if rangeQuery.FirstBlockHeight != firstHeight {
		t.Fatalf("incorrect chan range query: expected %v, %v",
			rangeQuery.FirstBlockHeight,
			startingHeight-chanRangeQueryBuffer)
	}
	if rangeQuery.NumBlocks != latestKnownHeight-firstHeight {
		t.Fatalf("wrong num blocks: expected %v, got %v",
			latestKnownHeight-firstHeight, rangeQuery.NumBlocks)
	}

	// Generating a historical range query should result in a start height
	// of 0.
	rangeQuery, err = syncer.genChanRangeQuery(ctx, true)
	require.NoError(t, err, "unable to resp")
	if rangeQuery.FirstBlockHeight != 0 {
		t.Fatalf("incorrect chan range query: expected %v, %v", 0,
			rangeQuery.FirstBlockHeight)
	}
	if rangeQuery.NumBlocks != latestKnownHeight {
		t.Fatalf("wrong num blocks: expected %v, got %v",
			latestKnownHeight, rangeQuery.NumBlocks)
	}
}

// TestGossipSyncerHistoricalChanRangePages tests that historical range queries
// cover a fixed tip snapshot with contiguous, bounded pages.
func TestGossipSyncerHistoricalChanRangePages(t *testing.T) {
	t.Parallel()

	const syncEnd = 2*historicalChanRangeQueryBlocks + 123
	bestHeight := uint32(syncEnd)

	_, syncer, chanSeries := newTestSyncer(
		lnwire.ShortChannelID{}, defaultEncoding, defaultChunkSize,
	)
	syncer.cfg.bestHeight = func() uint32 {
		return bestHeight
	}

	var syncedCount int
	syncer.cfg.markGraphSynced = func() {
		syncedCount++
	}
	syncer.genHistoricalChanRangeQuery = true

	expectedPages := []struct {
		start uint32
		count uint32
	}{
		{start: 0, count: historicalChanRangeQueryBlocks},
		{
			start: historicalChanRangeQueryBlocks,
			count: historicalChanRangeQueryBlocks,
		},
		{start: 2 * historicalChanRangeQueryBlocks, count: 123},
	}

	for i, expected := range expectedPages {
		query, err := syncer.genChanRangeQuery(t.Context(), true)
		require.NoError(t, err)
		require.Equal(t, expected.start, query.FirstBlockHeight)
		require.Equal(t, expected.count, query.NumBlocks)

		go func() {
			<-chanSeries.filterReq
			chanSeries.filterResp <- nil
		}()

		reply := &lnwire.ReplyChannelRange{
			ChainHash:        query.ChainHash,
			FirstBlockHeight: query.FirstBlockHeight,
			NumBlocks:        query.NumBlocks,
			Complete:         1,
			EncodingType:     lnwire.EncodingSortedPlain,
		}
		require.NoError(
			t, syncer.processChanRangeReply(t.Context(), reply),
		)

		if i < len(expectedPages)-1 {
			require.Equal(t, syncingChans, syncer.syncState())
			require.Zero(t, syncedCount)
			require.Nil(t, syncer.bufferedChanRangeReplies)
			bestHeight += historicalChanRangeQueryBlocks

			continue
		}

		require.Equal(t, chansSynced, syncer.syncState())
		require.Equal(t, 1, syncedCount)
		require.False(t, syncer.genHistoricalChanRangeQuery)
	}

	require.Zero(t, chanSeries.highestIDCalls.Load())
}

// TestGossipSyncerHistoricalPageQueriesChannels tests that a syncer finishes
// querying unknown channels before it advances to the next historical page.
func TestGossipSyncerHistoricalPageQueriesChannels(t *testing.T) {
	t.Parallel()

	msgChan, syncer, chanSeries := newTestSyncer(
		lnwire.ShortChannelID{}, defaultEncoding, defaultChunkSize,
	)
	syncer.cfg.bestHeight = func() uint32 {
		return historicalChanRangeQueryBlocks + 1
	}

	var syncedCount int
	syncer.cfg.markGraphSynced = func() {
		syncedCount++
	}
	syncer.genHistoricalChanRangeQuery = true

	query, err := syncer.genChanRangeQuery(t.Context(), true)
	require.NoError(t, err)

	newChan := lnwire.ShortChannelID{BlockHeight: 42}
	go func() {
		<-chanSeries.filterReq
		chanSeries.filterResp <- []lnwire.ShortChannelID{newChan}
	}()

	reply := &lnwire.ReplyChannelRange{
		ChainHash:        query.ChainHash,
		FirstBlockHeight: query.FirstBlockHeight,
		NumBlocks:        query.NumBlocks,
		Complete:         1,
		EncodingType:     lnwire.EncodingSortedPlain,
		ShortChanIDs:     []lnwire.ShortChannelID{newChan},
	}
	require.NoError(t, syncer.processChanRangeReply(t.Context(), reply))
	require.Equal(t, queryNewChannels, syncer.syncState())
	require.Zero(t, syncedCount)

	done, err := syncer.synchronizeChanIDs(t.Context())
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, waitingQueryChanReply, syncer.syncState())

	msgs := <-msgChan
	require.Len(t, msgs, 1)
	queryIDs, ok := msgs[0].(*lnwire.QueryShortChanIDs)
	require.True(t, ok)
	require.Equal(
		t, []lnwire.ShortChannelID{newChan}, queryIDs.ShortChanIDs,
	)

	syncer.setSyncState(queryNewChannels)
	done, err = syncer.synchronizeChanIDs(t.Context())
	require.NoError(t, err)
	require.True(t, done)
	syncer.finishChanRangePage()
	require.Equal(t, syncingChans, syncer.syncState())
	require.Zero(t, syncedCount)
}

// TestGossipSyncerHistoricalBoundaryHeights tests historical range query
// boundary heights and uint32 cursor clamping.
func TestGossipSyncerHistoricalBoundaryHeights(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		bestHeight uint32
		expNumBlks uint32
	}{
		{
			name:       "bestHeight zero",
			bestHeight: 0,
			expNumBlks: 1,
		},
		{
			name:       "bestHeight equals page size",
			bestHeight: historicalChanRangeQueryBlocks,
			expNumBlks: historicalChanRangeQueryBlocks,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, syncer, chanSeries := newTestSyncer(
				lnwire.ShortChannelID{}, defaultEncoding,
				defaultChunkSize,
			)
			syncer.cfg.bestHeight = func() uint32 {
				return tc.bestHeight
			}

			var syncedCount int
			syncer.cfg.markGraphSynced = func() {
				syncedCount++
			}
			syncer.genHistoricalChanRangeQuery = true

			query, err := syncer.genChanRangeQuery(
				t.Context(), true,
			)
			require.NoError(t, err)
			require.Zero(t, query.FirstBlockHeight)
			require.Equal(t, tc.expNumBlks, query.NumBlocks)
			require.Equal(
				t, tc.bestHeight, syncer.historicalSyncEnd,
			)
			require.Zero(t, chanSeries.highestIDCalls.Load())

			go func() {
				<-chanSeries.filterReq
				chanSeries.filterResp <- nil
			}()

			reply := &lnwire.ReplyChannelRange{
				ChainHash:        query.ChainHash,
				FirstBlockHeight: query.FirstBlockHeight,
				NumBlocks:        query.NumBlocks,
				Complete:         1,
				EncodingType:     lnwire.EncodingSortedPlain,
			}
			require.NoError(t, syncer.processChanRangeReply(
				t.Context(), reply,
			))

			require.Equal(t, chansSynced, syncer.syncState())
			require.Equal(t, 1, syncedCount)
			require.False(t, syncer.genHistoricalChanRangeQuery)
			require.Zero(t, syncer.historicalSyncNextStart)
			require.Zero(t, syncer.historicalSyncEnd)
		})
	}

	t.Run("advanceHistoricalSync uint32 clamp", func(t *testing.T) {
		t.Parallel()

		_, syncer, _ := newTestSyncer(
			lnwire.ShortChannelID{}, defaultEncoding,
			defaultChunkSize,
		)
		syncer.genHistoricalChanRangeQuery = true
		syncer.curQueryRangeMsg = &lnwire.QueryChannelRange{
			FirstBlockHeight: math.MaxUint32 - 5,
			NumBlocks:        10,
		}

		syncer.advanceHistoricalSync()
		require.Equal(
			t, uint32(math.MaxUint32),
			syncer.historicalSyncNextStart,
		)
	})
}

// TestGossipSyncerMaxRepliesCutoff verifies that hitting
// maxQueryChanRangeReplies before the queried range completes returns
// errChanRangeReplyTooLarge without advancing pagination or filtering partial
// replies.
func TestGossipSyncerMaxRepliesCutoff(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		legacy bool
	}{
		{
			name:   "non-legacy",
			legacy: false,
		},
		{
			name:   "legacy",
			legacy: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, syncer, _ := newTestSyncer(
				lnwire.ShortChannelID{}, defaultEncoding,
				defaultChunkSize,
			)
			syncer.cfg.bestHeight = func() uint32 {
				return 2 * historicalChanRangeQueryBlocks
			}
			syncer.cfg.maxQueryChanRangeReplies = 2
			syncer.genHistoricalChanRangeQuery = true

			query, err := syncer.genChanRangeQuery(
				t.Context(), true,
			)
			require.NoError(t, err)

			reply1 := &lnwire.ReplyChannelRange{
				ChainHash:        query.ChainHash,
				FirstBlockHeight: query.FirstBlockHeight,
				NumBlocks:        100,
				Complete:         0,
				EncodingType:     lnwire.EncodingSortedPlain,
			}
			reply2 := &lnwire.ReplyChannelRange{
				ChainHash:        query.ChainHash,
				FirstBlockHeight: 100,
				NumBlocks:        100,
				Complete:         0,
				EncodingType:     lnwire.EncodingSortedPlain,
			}
			if tc.legacy {
				reply1.NumBlocks = query.NumBlocks
				reply2.FirstBlockHeight = query.FirstBlockHeight
				reply2.NumBlocks = query.NumBlocks
			}

			require.NoError(t, syncer.processChanRangeReply(
				t.Context(), reply1,
			))

			err = syncer.processChanRangeReply(t.Context(), reply2)
			require.ErrorIs(t, err, errChanRangeReplyTooLarge)
			require.Empty(t, syncer.bufferedChanRangeReplies)
			require.Nil(t, syncer.curQueryRangeMsg)
			require.Zero(t, syncer.numChanRangeRepliesRcvd)
			require.Zero(t, syncer.historicalSyncNextStart)
			assertRangeSyncAborted(t, syncer)
		})
	}

	t.Run("complete on exact limit", func(t *testing.T) {
		t.Parallel()

		_, syncer, chanSeries := newTestSyncer(
			lnwire.ShortChannelID{}, defaultEncoding,
			defaultChunkSize,
		)
		syncer.cfg.bestHeight = func() uint32 {
			return 2 * historicalChanRangeQueryBlocks
		}
		syncer.cfg.maxQueryChanRangeReplies = 2
		syncer.genHistoricalChanRangeQuery = true

		query, err := syncer.genChanRangeQuery(t.Context(), true)
		require.NoError(t, err)

		reply1 := &lnwire.ReplyChannelRange{
			ChainHash:        query.ChainHash,
			FirstBlockHeight: 0,
			NumBlocks:        100,
			EncodingType:     lnwire.EncodingSortedPlain,
		}
		require.NoError(t, syncer.processChanRangeReply(
			t.Context(), reply1,
		))

		go func() {
			<-chanSeries.filterReq
			chanSeries.filterResp <- nil
		}()

		reply2 := &lnwire.ReplyChannelRange{
			ChainHash:        query.ChainHash,
			FirstBlockHeight: 100,
			NumBlocks:        query.NumBlocks - 100,
			Complete:         1,
			EncodingType:     lnwire.EncodingSortedPlain,
		}
		require.NoError(t, syncer.processChanRangeReply(
			t.Context(), reply2,
		))
		require.Equal(t, syncingChans, syncer.syncState())
		require.Equal(
			t, uint32(historicalChanRangeQueryBlocks),
			syncer.historicalSyncNextStart,
		)
	})
}

// TestGossipSyncerHistoricalMultiPageStaleAndFailure exercises the full
// syncer goroutine across multiple historical pages, verifying
// chanRangeQueryGen
// discards stale page-1 replies during page 2, a mid-pagination
// maxQueryChanRangeReplies failure aborts without issuing page 3, and a fresh
// historical sync restarts cleanly from height 0.
func TestGossipSyncerHistoricalMultiPageStaleAndFailure(t *testing.T) {
	t.Parallel()

	msgChan, syncer, chanSeries := newTestSyncer(
		lnwire.ShortChannelID{}, defaultEncoding, defaultChunkSize,
	)

	var bestHeight atomic.Uint32
	bestHeight.Store(2*historicalChanRangeQueryBlocks + 100)
	syncer.cfg.bestHeight = bestHeight.Load
	syncer.cfg.maxQueryChanRangeReplies = 2

	var syncedCount atomic.Int32
	syncer.cfg.markGraphSynced = func() {
		syncedCount.Add(1)
	}

	failureErr := make(chan error, 2)
	syncer.cfg.historicalSyncFailed = func(_ *GossipSyncer, err error) {
		failureErr <- err
	}

	syncer.setSyncState(syncerIdle)
	syncer.Start()
	defer syncer.Stop()

	readQuery := func() *lnwire.QueryChannelRange {
		t.Helper()

		select {
		case msgs := <-msgChan:
			require.Len(t, msgs, 1)
			q, ok := msgs[0].(*lnwire.QueryChannelRange)
			require.True(t, ok, "expected QueryChannelRange, "+
				"got %T", msgs[0])

			return q

		case <-time.After(time.Second):
			require.FailNow(t, "expected channel range query")
			return nil
		}
	}

	require.NoError(t, syncer.historicalSync())

	// Page 1: [0, 50_000).
	page1Query := readQuery()
	require.Zero(t, page1Query.FirstBlockHeight)
	require.Equal(
		t, uint32(historicalChanRangeQueryBlocks), page1Query.NumBlocks,
	)
	require.Eventually(t, func() bool {
		return syncer.syncState() == waitingQueryRangeReply
	}, time.Second, 10*time.Millisecond)
	page1Gen := syncer.chanRangeQueryGen.Load()

	page1Reply := &lnwire.ReplyChannelRange{
		ChainHash:        page1Query.ChainHash,
		FirstBlockHeight: page1Query.FirstBlockHeight,
		NumBlocks:        page1Query.NumBlocks,
		Complete:         1,
		EncodingType:     lnwire.EncodingSortedPlain,
	}
	require.NoError(t, syncer.ProcessQueryMsg(page1Reply, nil))

	select {
	case <-chanSeries.filterReq:
		chanSeries.filterResp <- nil
	case <-time.After(time.Second):
		require.FailNow(t, "expected filter request for page 1")
	}

	// Page 2: [50_000, 100_000).
	page2Query := readQuery()
	require.Equal(
		t, uint32(historicalChanRangeQueryBlocks),
		page2Query.FirstBlockHeight,
	)
	require.Equal(
		t, uint32(historicalChanRangeQueryBlocks), page2Query.NumBlocks,
	)
	require.Eventually(t, func() bool {
		return syncer.syncState() == waitingQueryRangeReply
	}, time.Second, 10*time.Millisecond)
	page2Gen := syncer.chanRangeQueryGen.Load()
	require.Greater(t, page2Gen, page1Gen)

	// Stage a stale page-1 reply carrying page1Gen. It must be discarded
	// without failing or completing page 2.
	staleReply := &lnwire.ReplyChannelRange{
		ChainHash:        page2Query.ChainHash,
		FirstBlockHeight: 0,
		NumBlocks:        1,
		Complete:         1,
		EncodingType:     lnwire.EncodingSortedPlain,
	}
	syncer.gossipMsgs <- replyEnvelope{gen: page1Gen, msg: staleReply}

	require.Eventually(t, func() bool {
		return len(syncer.gossipMsgs) == 0
	}, time.Second, 10*time.Millisecond)

	select {
	case err := <-failureErr:
		require.FailNowf(t, "unexpected sync failure",
			"stale page-1 reply failed page 2: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	require.Equal(t, waitingQueryRangeReply, syncer.syncState())
	require.Zero(t, syncedCount.Load())

	// Deliver maxQueryChanRangeReplies incomplete chunks for page 2. The
	// syncer must abort with errChanRangeReplyTooLarge and NOT send page 3.
	for i := range uint32(2) {
		reply := &lnwire.ReplyChannelRange{
			ChainHash:        page2Query.ChainHash,
			FirstBlockHeight: page2Query.FirstBlockHeight + i,
			NumBlocks:        1,
			EncodingType:     lnwire.EncodingSortedPlain,
		}
		require.NoError(t, syncer.ProcessQueryMsg(reply, nil))
	}

	select {
	case err := <-failureErr:
		require.ErrorIs(t, err, errChanRangeReplyTooLarge)
	case <-time.After(time.Second):
		require.FailNow(t, "expected mid-pagination failure")
	}

	assertRangeSyncAborted(t, syncer)
	require.Zero(t, syncedCount.Load())
	require.Eventually(t, func() bool {
		return syncer.syncState() == chansSynced
	}, time.Second, 10*time.Millisecond)

	// Drain the live update horizon message sent on entering chansSynced,
	// and verify no page-3 QueryChannelRange was sent.
	select {
	case msgs := <-msgChan:
		require.Len(t, msgs, 1)
		require.IsType(t, &lnwire.GossipTimestampRange{}, msgs[0])
	case <-time.After(time.Second):
		require.FailNow(t, "expected update horizon")
	}

	select {
	case msgs := <-msgChan:
		require.FailNowf(t, "unexpected extra query",
			"received unexpected message after failure: %T",
			msgs[0])
	case <-time.After(100 * time.Millisecond):
	}

	// A fresh historical sync must restart from height 0 against a new tip
	// snapshot, proving pagination state was cleared on failure.
	const newTip = 2*historicalChanRangeQueryBlocks + 250
	bestHeight.Store(newTip)
	require.NoError(t, syncer.historicalSync())

	expectedPages := []struct {
		start uint32
		count uint32
	}{
		{start: 0, count: historicalChanRangeQueryBlocks},
		{
			start: historicalChanRangeQueryBlocks,
			count: historicalChanRangeQueryBlocks,
		},
		{start: 2 * historicalChanRangeQueryBlocks, count: 250},
	}
	for _, expected := range expectedPages {
		q := readQuery()
		require.Equal(t, expected.start, q.FirstBlockHeight)
		require.Equal(t, expected.count, q.NumBlocks)
		require.Eventually(t, func() bool {
			return syncer.syncState() == waitingQueryRangeReply
		}, time.Second, 10*time.Millisecond)

		reply := &lnwire.ReplyChannelRange{
			ChainHash:        q.ChainHash,
			FirstBlockHeight: q.FirstBlockHeight,
			NumBlocks:        q.NumBlocks,
			Complete:         1,
			EncodingType:     lnwire.EncodingSortedPlain,
		}
		require.NoError(t, syncer.ProcessQueryMsg(reply, nil))

		select {
		case <-chanSeries.filterReq:
			chanSeries.filterResp <- nil
		case <-time.After(time.Second):
			require.FailNow(t, "expected filter request")
		}
	}

	require.Eventually(t, func() bool {
		return syncer.syncState() == chansSynced
	}, time.Second, 10*time.Millisecond)
	require.Equal(t, int32(1), syncedCount.Load())
}

// TestGossipSyncerProcessChanRangeReply tests that we'll properly buffer
// replied channel replies until we have the complete version.
func TestGossipSyncerProcessChanRangeReply(t *testing.T) {
	t.Parallel()

	t.Run("legacy", func(t *testing.T) {
		testGossipSyncerProcessChanRangeReply(t, true)
	})
	t.Run("block ranges", func(t *testing.T) {
		testGossipSyncerProcessChanRangeReply(t, false)
	})
}

// testGossipSyncerProcessChanRangeReply tests that we'll properly buffer
// replied channel replies until we have the complete version. The legacy
// option, if set, uses the Complete field of the reply to determine when we've
// received all expected replies. Otherwise, it looks at the block ranges of
// each reply instead.
func testGossipSyncerProcessChanRangeReply(t *testing.T, legacy bool) {
	t.Parallel()
	ctx := t.Context()

	// First, we'll create a GossipSyncer instance with a canned sendToPeer
	// message to allow us to intercept their potential sends.
	highestID := lnwire.ShortChannelID{
		BlockHeight: latestKnownHeight,
	}
	_, syncer, chanSeries := newTestSyncer(
		highestID, defaultEncoding, defaultChunkSize,
	)

	startingState := syncer.state

	query, err := syncer.genChanRangeQuery(ctx, true)
	require.NoError(t, err, "unable to generate channel range query")

	currentTimestamp := time.Now().Unix()
	// Timestamp more than 2 weeks in the past hence expired.
	expiredTimestamp := time.Unix(0, 0).Unix()
	// Timestamp three weeks in the future.
	skewedTimestamp := time.Now().Add(time.Hour * 24 * 18).Unix()

	// When interpreting block ranges, the first reply should start from
	// our requested first block, and the last should end at our requested
	// last block.
	replies := []*lnwire.ReplyChannelRange{
		{
			FirstBlockHeight: 0,
			NumBlocks:        11,
			ShortChanIDs: []lnwire.ShortChannelID{
				{
					BlockHeight: 10,
				},
			},
		},
		{
			FirstBlockHeight: 11,
			NumBlocks:        1,
			ShortChanIDs: []lnwire.ShortChannelID{
				{
					BlockHeight: 11,
				},
			},
		},
		{
			FirstBlockHeight: 12,
			NumBlocks:        1,
			ShortChanIDs: []lnwire.ShortChannelID{
				{
					BlockHeight: 12,
				},
			},
		},
		{
			FirstBlockHeight: 13,
			NumBlocks:        query.NumBlocks - 13,
			Complete:         1,
			ShortChanIDs: []lnwire.ShortChannelID{
				{
					BlockHeight: 13,
					TxIndex:     1,
				},
				{
					BlockHeight: 13,
					TxIndex:     2,
				},
				{
					BlockHeight: 13,
					TxIndex:     3,
				},
				{
					BlockHeight: 13,
					TxIndex:     4,
				},
				{
					BlockHeight: 13,
					TxIndex:     5,
				},
				{
					BlockHeight: 13,
					TxIndex:     6,
				},
			},
			Timestamps: []lnwire.ChanUpdateTimestamps{
				{
					// Both timestamps are valid.
					Timestamp1: uint32(currentTimestamp),
					Timestamp2: uint32(currentTimestamp),
				},
				{
					// One of the timestamps is valid.
					Timestamp1: uint32(currentTimestamp),
					Timestamp2: uint32(expiredTimestamp),
				},
				{
					// Both timestamps are expired.
					Timestamp1: uint32(expiredTimestamp),
					Timestamp2: uint32(expiredTimestamp),
				},
				{
					// Both timestamps are skewed.
					Timestamp1: uint32(skewedTimestamp),
					Timestamp2: uint32(skewedTimestamp),
				},
				{
					// One timestamp is skewed the other
					// expired.
					Timestamp1: uint32(expiredTimestamp),
					Timestamp2: uint32(skewedTimestamp),
				},
				{
					// One timestamp is skewed the other
					// expired.
					Timestamp1: uint32(skewedTimestamp),
					Timestamp2: uint32(expiredTimestamp),
				},
			},
		},
	}

	// Each reply query is the same as the original query in the legacy
	// mode.
	if legacy {
		replies[0].FirstBlockHeight = query.FirstBlockHeight
		replies[0].NumBlocks = query.NumBlocks

		replies[1].FirstBlockHeight = query.FirstBlockHeight
		replies[1].NumBlocks = query.NumBlocks

		replies[2].FirstBlockHeight = query.FirstBlockHeight
		replies[2].NumBlocks = query.NumBlocks

		replies[3].FirstBlockHeight = query.FirstBlockHeight
		replies[3].NumBlocks = query.NumBlocks
	}

	// We'll begin by sending the syncer a set of non-complete channel
	// range replies.
	if err := syncer.processChanRangeReply(ctx, replies[0]); err != nil {
		t.Fatalf("unable to process reply: %v", err)
	}
	if err := syncer.processChanRangeReply(ctx, replies[1]); err != nil {
		t.Fatalf("unable to process reply: %v", err)
	}
	if err := syncer.processChanRangeReply(ctx, replies[2]); err != nil {
		t.Fatalf("unable to process reply: %v", err)
	}

	// At this point, we should still be in our starting state as the query
	// hasn't finished.
	if syncer.state != startingState {
		t.Fatalf("state should not have transitioned")
	}

	expectedReq := []lnwire.ShortChannelID{
		{
			BlockHeight: 10,
		},
		{
			BlockHeight: 11,
		},
		{
			BlockHeight: 12,
		},
		{
			BlockHeight: 13,
			TxIndex:     1,
		},
		{
			BlockHeight: 13,
			TxIndex:     2,
		},
	}

	// As we're about to send the final response, we'll launch a goroutine
	// to respond back with a filtered set of chan ID's.
	errCh := make(chan error, 1)
	go func() {
		select {
		case <-time.After(time.Second * 15):
			errCh <- errors.New("no query received")
			return

		case req := <-chanSeries.filterReq:
			scids := make([]lnwire.ShortChannelID, len(req))
			for i, scid := range req {
				scids[i] = scid.ShortChannelID
			}

			// We should get a request for the entire range of short
			// chan ID's.
			if !reflect.DeepEqual(expectedReq, scids) {
				errCh <- fmt.Errorf("wrong request: "+
					"expected %v, got %v", expectedReq, req)

				return
			}

			// We'll send back only the last two to simulate filtering.
			chanSeries.filterResp <- expectedReq[1:]
			errCh <- nil
		}
	}()

	// If we send the final message, then we should transition to
	// queryNewChannels as we've sent a non-empty set of new channels.
	if err := syncer.processChanRangeReply(ctx, replies[3]); err != nil {
		t.Fatalf("unable to process reply: %v", err)
	}

	if syncer.syncState() != queryNewChannels {
		t.Fatalf("wrong state: expected %v instead got %v",
			queryNewChannels, syncer.state)
	}
	if !reflect.DeepEqual(syncer.newChansToQuery, expectedReq[1:]) {
		t.Fatalf("wrong set of chans to query: expected %v, got %v",
			syncer.newChansToQuery, expectedReq[1:])
	}

	// Wait for error from goroutine.
	select {
	case <-time.After(time.Second * 30):
		t.Fatalf("goroutine did not return within 30 seconds")
	case err := <-errCh:
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestGossipSyncerSynchronizeChanIDs tests that we properly request chunks of
// the short chan ID's which were unknown to us. We'll ensure that we request
// chunk by chunk, and after the last chunk, we return true indicating that we
// can transition to the synced stage.
func TestGossipSyncerSynchronizeChanIDs(t *testing.T) {
	t.Parallel()

	// We'll modify the chunk size to be a smaller value, so we can ensure
	// our chunk parsing works properly. With this value we should get 3
	// queries: two full chunks, and one lingering chunk.
	const chunkSize = 2

	// First, we'll create a GossipSyncer instance with a canned sendToPeer
	// message to allow us to intercept their potential sends.
	msgChan, syncer, _ := newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding, chunkSize,
	)

	// Next, we'll construct a set of chan ID's that we should query for,
	// and set them as newChansToQuery within the state machine.
	newChanIDs := []lnwire.ShortChannelID{
		lnwire.NewShortChanIDFromInt(1),
		lnwire.NewShortChanIDFromInt(2),
		lnwire.NewShortChanIDFromInt(3),
		lnwire.NewShortChanIDFromInt(4),
		lnwire.NewShortChanIDFromInt(5),
	}
	syncer.newChansToQuery = newChanIDs

	for i := 0; i < chunkSize*2; i += 2 {
		// With our set up complete, we'll request a sync of chan ID's.
		done, err := syncer.synchronizeChanIDs(t.Context())
		require.NoError(t, err)

		// At this point, we shouldn't yet be done as only 2 items
		// should have been queried for.
		if done {
			t.Fatalf("syncer shown as done, but shouldn't be!")
		}

		// We should've received a new message from the syncer.
		select {
		case <-time.After(time.Second * 15):
			t.Fatalf("no msgs received")

		case msg := <-msgChan:
			queryMsg, ok := msg[0].(*lnwire.QueryShortChanIDs)
			if !ok {
				t.Fatalf("expected QueryShortChanIDs instead "+
					"got %T", msg)
			}

			// The query message should have queried for the first
			// two chan ID's, and nothing more.
			if !reflect.DeepEqual(queryMsg.ShortChanIDs, newChanIDs[i:i+chunkSize]) {
				t.Fatalf("wrong query: expected %v, got %v",
					spew.Sdump(newChanIDs[i:i+chunkSize]),
					queryMsg.ShortChanIDs)
			}
		}

		// With the proper message sent out, the internal state of the
		// syncer should reflect that it still has more channels to
		// query for.
		if !reflect.DeepEqual(syncer.newChansToQuery, newChanIDs[i+chunkSize:]) {
			t.Fatalf("incorrect chans to query for: expected %v, got %v",
				spew.Sdump(newChanIDs[i+chunkSize:]),
				syncer.newChansToQuery)
		}
	}

	// At this point, only one more channel should be lingering for the
	// syncer to query for.
	if !reflect.DeepEqual(newChanIDs[chunkSize*2:], syncer.newChansToQuery) {
		t.Fatalf("wrong chans to query: expected %v, got %v",
			newChanIDs[chunkSize*2:], syncer.newChansToQuery)
	}

	// If we issue another query, the syncer should tell us that it's done.
	done, err := syncer.synchronizeChanIDs(t.Context())
	require.NoError(t, err)
	if done {
		t.Fatalf("syncer should be finished!")
	}

	select {
	case <-time.After(time.Second * 15):
		t.Fatalf("no msgs received")

	case msg := <-msgChan:
		queryMsg, ok := msg[0].(*lnwire.QueryShortChanIDs)
		if !ok {
			t.Fatalf("expected QueryShortChanIDs instead "+
				"got %T", msg)
		}

		// The query issued should simply be the last item.
		if !reflect.DeepEqual(queryMsg.ShortChanIDs, newChanIDs[chunkSize*2:]) {
			t.Fatalf("wrong query: expected %v, got %v",
				spew.Sdump(newChanIDs[chunkSize*2:]),
				queryMsg.ShortChanIDs)
		}

		// There also should be no more channels to query.
		if len(syncer.newChansToQuery) != 0 {
			t.Fatalf("should be no more chans to query for, "+
				"instead have %v",
				spew.Sdump(syncer.newChansToQuery))
		}
	}
}

// queryBatch is a helper method that will query for a single batch of channels
// from a peer and assert the responses. The method can also be used to assert
// the same transition happens, but is delayed by the remote peer's DOS
// rate-limiting. The provided chanSeries should belong to syncer2.
//
// The state transition performed is the following:
//
//	syncer1  -- QueryShortChanIDs -->   syncer2
//	                                    chanSeries.FetchChanAnns()
//	syncer1 <-- ReplyShortChanIDsEnd -- syncer2
//
// If expDelayResponse is true, this method will assert that the call the
// FetchChanAnns happens between:
//
//	[delayedQueryInterval-delayTolerance,
//	 delayedQueryInterval+delayTolerance].
func queryBatch(t *testing.T,
	msgChan1, msgChan2 chan []lnwire.Message,
	syncer1, syncer2 *GossipSyncer,
	chanSeries *mockChannelGraphTimeSeries,
	expDelayResponse bool,
	delayedQueryInterval, delayTolerance time.Duration) {

	t.Helper()

	// First, we'll assert that syncer1 sends a QueryShortChanIDs message to
	// the remote peer.
	select {
	case <-time.After(time.Second * 2):
		t.Fatalf("didn't get msg from syncer2")

	case msgs := <-msgChan1:
		for _, msg := range msgs {
			// The message MUST be a QueryShortChanIDs message.
			_, ok := msg.(*lnwire.QueryShortChanIDs)
			if !ok {
				t.Fatalf("wrong message: expected "+
					"QueryShortChanIDs for %T", msg)
			}

			select {
			case <-time.After(time.Second * 2):
				t.Fatalf("node 2 didn't read msg")

			case syncer2.queryMsgs <- msg:
			}
		}
	}

	// We'll then respond to with an empty set of replies (as it doesn't
	// affect the test).
	switch {

	// If this query has surpassed the undelayed query threshold, we will
	// impose stricter timing constraints on the response times. We'll first
	// test that syncer2's chanSeries doesn't immediately receive a query,
	// and then check that the query hasn't gone unanswered entirely.
	case expDelayResponse:
		// Create a before and after timeout to test, our test
		// will ensure the messages are delivered to the peer
		// in this timeframe.
		before := time.After(
			delayedQueryInterval - delayTolerance,
		)
		after := time.After(
			delayedQueryInterval + delayTolerance,
		)

		// First, ensure syncer2 doesn't try to respond up until the
		// before time fires.
		select {
		case <-before:
			// Query is delayed, proceed.

		case <-chanSeries.annReq:
			t.Fatalf("DOSy query was not delayed")
		}

		// If syncer2 doesn't attempt a response within the allowed
		// interval, then the messages are probably lost.
		select {
		case <-after:
			t.Fatalf("no delayed query received")

		case <-chanSeries.annReq:
			chanSeries.annResp <- []lnwire.Message{}
		}

	// Otherwise, syncer2 should query its chanSeries promtly.
	default:
		select {
		case <-time.After(50 * time.Millisecond):
			t.Fatalf("no query recvd")

		case <-chanSeries.annReq:
			chanSeries.annResp <- []lnwire.Message{}
		}
	}

	// Finally, assert that syncer2 replies to syncer1 with a
	// ReplyShortChanIDsEnd.
	select {
	case <-time.After(50 * time.Millisecond):
		t.Fatalf("didn't get msg from syncer2")

	case msgs := <-msgChan2:
		for _, msg := range msgs {
			// The message MUST be a ReplyShortChanIDsEnd message.
			_, ok := msg.(*lnwire.ReplyShortChanIDsEnd)
			if !ok {
				t.Fatalf("wrong message: expected "+
					"ReplyShortChanIDsEnd for %T", msg)
			}

			select {
			case <-time.After(time.Second * 2):
				t.Fatalf("node 2 didn't read msg")

			case syncer1.gossipMsgs <- replyEnvelope{
				gen: syncer1.chanRangeQueryGen.Load(),
				msg: msg,
			}:
			}
		}
	}
}

// TestGossipSyncerRoutineSync tests all state transitions of the main syncer
// goroutine. This ensures that given an encounter with a peer that has a set
// of distinct channels, then we'll properly synchronize our channel state with
// them.
func TestGossipSyncerRoutineSync(t *testing.T) {
	t.Parallel()

	// We'll modify the chunk size to be a smaller value, so we can ensure
	// our chunk parsing works properly. With this value we should get 3
	// queries: two full chunks, and one lingering chunk.
	const chunkSize = 2

	// First, we'll create two GossipSyncer instances with a canned
	// sendToPeer message to allow us to intercept their potential sends.
	highestID := lnwire.ShortChannelID{
		BlockHeight: 1144,
	}
	msgChan1, syncer1, chanSeries1 := newTestSyncer(
		highestID, defaultEncoding, chunkSize, true, false,
	)
	syncer1.Start()
	defer syncer1.Stop()

	msgChan2, syncer2, chanSeries2 := newTestSyncer(
		highestID, defaultEncoding, chunkSize, false, true,
	)
	syncer2.Start()
	defer syncer2.Stop()

	// Although both nodes are at the same height, syncer will have 3 chan
	// ID's that syncer1 doesn't know of.
	syncer2Chans := []lnwire.ShortChannelID{
		{BlockHeight: highestID.BlockHeight - 3},
		{BlockHeight: highestID.BlockHeight - 2},
		{BlockHeight: highestID.BlockHeight - 1},
	}

	// We'll kick off the test by passing over the QueryChannelRange
	// messages from syncer1 to syncer2.
	select {
	case <-time.After(time.Second * 2):
		t.Fatalf("didn't get msg from syncer1")

	case msgs := <-msgChan1:
		for _, msg := range msgs {
			// The message MUST be a QueryChannelRange message.
			_, ok := msg.(*lnwire.QueryChannelRange)
			if !ok {
				t.Fatalf("wrong message: expected "+
					"QueryChannelRange for %T", msg)
			}

			select {
			case <-time.After(time.Second * 2):
				t.Fatalf("node 2 didn't read msg")

			case syncer2.queryMsgs <- msg:

			}
		}
	}

	// At this point, we'll need to send a response from syncer2 to syncer1
	// using syncer2's channels This will cause syncer1 to simply request
	// the entire set of channels from the other.
	select {
	case <-time.After(time.Second * 2):
		t.Fatalf("no query recvd")

	case <-chanSeries2.filterRangeReqs:
		// We'll send back all the channels that it should know of.
		chanSeries2.filterRangeResp <- syncer2Chans
	}

	// At this point, we'll assert that syncer2 replies with the
	// ReplyChannelRange messages. Two replies are expected since the chunk
	// size is 2, and we need to query for 3 channels.
	for i := 0; i < chunkSize; i++ {
		select {
		case <-time.After(time.Second * 2):
			t.Fatalf("didn't get msg from syncer2")

		case msgs := <-msgChan2:
			for _, msg := range msgs {
				// The message MUST be a ReplyChannelRange message.
				_, ok := msg.(*lnwire.ReplyChannelRange)
				if !ok {
					t.Fatalf("wrong message: expected "+
						"QueryChannelRange for %T", msg)
				}

				select {
				case <-time.After(time.Second * 2):
					t.Fatalf("node 2 didn't read msg")

				case syncer1.gossipMsgs <- replyEnvelope{
					gen: syncer1.chanRangeQueryGen.Load(),
					msg: msg,
				}:
				}
			}
		}
	}

	// We'll now send back a chunked response from syncer2 back to sycner1.
	select {
	case <-time.After(time.Second * 2):
		t.Fatalf("no query recvd")

	case <-chanSeries1.filterReq:
		chanSeries1.filterResp <- syncer2Chans
	}

	// At this point, syncer1 should start to send out initial requests to
	// query the chan IDs of the remote party. As the chunk size is 2,
	// they'll need 2 rounds in order to fully reconcile the state.
	for i := 0; i < chunkSize; i++ {
		queryBatch(t,
			msgChan1, msgChan2,
			syncer1, syncer2,
			chanSeries2,
			false, 0, 0,
		)
	}

	// At this stage syncer1 should now be sending over its initial
	// GossipTimestampRange messages as it should be fully synced.
	select {
	case <-time.After(time.Second * 2):
		t.Fatalf("didn't get msg from syncer1")

	case msgs := <-msgChan1:
		for _, msg := range msgs {
			// The message MUST be a GossipTimestampRange message.
			_, ok := msg.(*lnwire.GossipTimestampRange)
			if !ok {
				t.Fatalf("wrong message: expected "+
					"QueryChannelRange for %T", msg)
			}

			select {
			case <-time.After(time.Second * 2):
				t.Fatalf("node 2 didn't read msg")

			case syncer2.gossipMsgs <- replyEnvelope{
				gen: syncer2.chanRangeQueryGen.Load(),
				msg: msg,
			}:

			}
		}
	}
}

// TestGossipSyncerAlreadySynced tests that if we attempt to synchronize two
// syncers that have the exact same state, then they'll skip straight to the
// final state and not perform any channel queries.
func TestGossipSyncerAlreadySynced(t *testing.T) {
	t.Parallel()

	// We'll modify the chunk size to be a smaller value, so we can ensure
	// our chunk parsing works properly. With this value we should get 3
	// queries: two full chunks, and one lingering chunk.
	const chunkSize = 2
	const numChans = 3

	// First, we'll create two GossipSyncer instances with a canned
	// sendToPeer message to allow us to intercept their potential sends.
	highestID := lnwire.ShortChannelID{
		BlockHeight: 1144,
	}
	msgChan1, syncer1, chanSeries1 := newTestSyncer(
		highestID, defaultEncoding, chunkSize,
	)
	syncer1.Start()
	defer syncer1.Stop()

	msgChan2, syncer2, chanSeries2 := newTestSyncer(
		highestID, defaultEncoding, chunkSize,
	)
	syncer2.Start()
	defer syncer2.Stop()

	// The channel state of both syncers will be identical. They should
	// recognize this, and skip the sync phase below.
	var syncer1Chans, syncer2Chans []lnwire.ShortChannelID
	for i := numChans; i > 0; i-- {
		shortChanID := lnwire.ShortChannelID{
			BlockHeight: highestID.BlockHeight - uint32(i),
		}
		syncer1Chans = append(syncer1Chans, shortChanID)
		syncer2Chans = append(syncer2Chans, shortChanID)
	}

	// We'll now kick off the test by allowing both side to send their
	// QueryChannelRange messages to each other.
	select {
	case <-time.After(time.Second * 2):
		t.Fatalf("didn't get msg from syncer1")

	case msgs := <-msgChan1:
		for _, msg := range msgs {
			// The message MUST be a QueryChannelRange message.
			_, ok := msg.(*lnwire.QueryChannelRange)
			if !ok {
				t.Fatalf("wrong message: expected "+
					"QueryChannelRange for %T", msg)
			}

			select {
			case <-time.After(time.Second * 2):
				t.Fatalf("node 2 didn't read msg")

			case syncer2.queryMsgs <- msg:

			}
		}
	}
	select {
	case <-time.After(time.Second * 2):
		t.Fatalf("didn't get msg from syncer2")

	case msgs := <-msgChan2:
		for _, msg := range msgs {
			// The message MUST be a QueryChannelRange message.
			_, ok := msg.(*lnwire.QueryChannelRange)
			if !ok {
				t.Fatalf("wrong message: expected "+
					"QueryChannelRange for %T", msg)
			}

			select {
			case <-time.After(time.Second * 2):
				t.Fatalf("node 2 didn't read msg")

			case syncer1.queryMsgs <- msg:

			}
		}
	}

	// We'll now send back the range each side should send over: the set of
	// channels they already know about.
	select {
	case <-time.After(time.Second * 2):
		t.Fatalf("no query recvd")

	case <-chanSeries1.filterRangeReqs:
		// We'll send all the channels that it should know of.
		chanSeries1.filterRangeResp <- syncer1Chans
	}
	select {
	case <-time.After(time.Second * 2):
		t.Fatalf("no query recvd")

	case <-chanSeries2.filterRangeReqs:
		// We'll send back all the channels that it should know of.
		chanSeries2.filterRangeResp <- syncer2Chans
	}

	// Next, we'll thread through the replies of both parties. As the chunk
	// size is 2, and they both know of 3 channels, it'll take two around
	// and two chunks.
	for i := 0; i < chunkSize; i++ {
		select {
		case <-time.After(time.Second * 2):
			t.Fatalf("didn't get msg from syncer1")

		case msgs := <-msgChan1:
			for _, msg := range msgs {
				// The message MUST be a ReplyChannelRange message.
				_, ok := msg.(*lnwire.ReplyChannelRange)
				if !ok {
					t.Fatalf("wrong message: expected "+
						"QueryChannelRange for %T", msg)
				}

				select {
				case <-time.After(time.Second * 2):
					t.Fatalf("node 2 didn't read msg")

				case syncer2.gossipMsgs <- replyEnvelope{
					gen: syncer2.chanRangeQueryGen.Load(),
					msg: msg,
				}:
				}
			}
		}
	}
	for i := 0; i < chunkSize; i++ {
		select {
		case <-time.After(time.Second * 2):
			t.Fatalf("didn't get msg from syncer2")

		case msgs := <-msgChan2:
			for _, msg := range msgs {
				// The message MUST be a ReplyChannelRange message.
				_, ok := msg.(*lnwire.ReplyChannelRange)
				if !ok {
					t.Fatalf("wrong message: expected "+
						"QueryChannelRange for %T", msg)
				}

				select {
				case <-time.After(time.Second * 2):
					t.Fatalf("node 2 didn't read msg")

				case syncer1.gossipMsgs <- replyEnvelope{
					gen: syncer1.chanRangeQueryGen.Load(),
					msg: msg,
				}:
				}
			}
		}
	}

	// Now that both sides have the full responses, we'll send over the
	// channels that they need to filter out. As both sides have the exact
	// same set of channels, they should skip to the final state.
	select {
	case <-time.After(time.Second * 2):
		t.Fatalf("no query recvd")

	case <-chanSeries1.filterReq:
		chanSeries1.filterResp <- []lnwire.ShortChannelID{}
	}
	select {
	case <-time.After(time.Second * 2):
		t.Fatalf("no query recvd")

	case <-chanSeries2.filterReq:
		chanSeries2.filterResp <- []lnwire.ShortChannelID{}
	}

	// As both parties are already synced, the next message they send to
	// each other should be the GossipTimestampRange message.
	select {
	case <-time.After(time.Second * 2):
		t.Fatalf("didn't get msg from syncer1")

	case msgs := <-msgChan1:
		for _, msg := range msgs {
			// The message MUST be a GossipTimestampRange message.
			_, ok := msg.(*lnwire.GossipTimestampRange)
			if !ok {
				t.Fatalf("wrong message: expected "+
					"QueryChannelRange for %T", msg)
			}

			select {
			case <-time.After(time.Second * 2):
				t.Fatalf("node 2 didn't read msg")

			case syncer2.gossipMsgs <- replyEnvelope{
				gen: syncer2.chanRangeQueryGen.Load(),
				msg: msg,
			}:

			}
		}
	}
	select {
	case <-time.After(time.Second * 2):
		t.Fatalf("didn't get msg from syncer1")

	case msgs := <-msgChan2:
		for _, msg := range msgs {
			// The message MUST be a GossipTimestampRange message.
			_, ok := msg.(*lnwire.GossipTimestampRange)
			if !ok {
				t.Fatalf("wrong message: expected "+
					"QueryChannelRange for %T", msg)
			}

			select {
			case <-time.After(time.Second * 2):
				t.Fatalf("node 2 didn't read msg")

			case syncer1.gossipMsgs <- replyEnvelope{
				gen: syncer1.chanRangeQueryGen.Load(),
				msg: msg,
			}:

			}
		}
	}
}

// TestGossipSyncerSyncTransitions ensures that the gossip syncer properly
// carries out its duties when accepting a new sync transition request.
func TestGossipSyncerSyncTransitions(t *testing.T) {
	t.Parallel()

	assertMsgSent := func(t *testing.T, msgChan chan []lnwire.Message,
		msg lnwire.Message) {

		t.Helper()

		var msgSent lnwire.Message
		select {
		case msgs := <-msgChan:
			if len(msgs) != 1 {
				t.Fatalf("expected to send a single message at "+
					"a time, got %d", len(msgs))
			}
			msgSent = msgs[0]
		case <-time.After(time.Second):
			t.Fatalf("expected to send %T message", msg)
		}

		if !reflect.DeepEqual(msgSent, msg) {
			t.Fatalf("expected to send message: %v\ngot: %v",
				spew.Sdump(msg), spew.Sdump(msgSent))
		}
	}

	// assertFullSyncMsgSent asserts that the syncer sends a
	// GossipTimestampRange message requesting all future updates. The
	// syncer stamps the message with its own clock, so we can't
	// assert an exact first timestamp: a second boundary may be
	// crossed between the syncer stamping the message and the test
	// sampling its own expectation, making an exact comparison
	// flaky. Instead, we assert that the stamped first timestamp
	// falls within [startTime, now], shifted into the past by the
	// update horizon slack, where startTime is sampled just before
	// the syncer is started.
	assertFullSyncMsgSent := func(t *testing.T,
		msgChan chan []lnwire.Message, g *GossipSyncer,
		startTime time.Time) {

		t.Helper()

		var msgSent lnwire.Message
		select {
		case msgs := <-msgChan:
			require.Len(t, msgs, 1, "expected to send a single "+
				"message at a time")
			msgSent = msgs[0]

		case <-time.After(time.Second):
			require.FailNowf(t, "no message sent",
				"expected to send %T message",
				&lnwire.GossipTimestampRange{})
		}

		require.IsType(t, &lnwire.GossipTimestampRange{}, msgSent)
		rangeMsg, _ := msgSent.(*lnwire.GossipTimestampRange)

		require.Equal(t, g.cfg.chainHash, rangeMsg.ChainHash)
		require.Equal(
			t, uint32(math.MaxUint32), rangeMsg.TimestampRange,
		)

		firstTimestamp := rangeMsg.FirstTimestamp
		require.GreaterOrEqual(
			t, firstTimestamp,
			uint32(liveUpdateHorizonStart(startTime).Unix()),
			"first timestamp starts too far in the past",
		)
		require.LessOrEqual(
			t, firstTimestamp,
			uint32(liveUpdateHorizonStart(time.Now()).Unix()),
			"first timestamp lacks the update horizon slack",
		)
	}

	tests := []struct {
		name          string
		entrySyncType SyncerType
		finalSyncType SyncerType
		assert        func(t *testing.T, msgChan chan []lnwire.Message,
			syncer *GossipSyncer, startTime time.Time)
	}{
		{
			name:          "active to passive",
			entrySyncType: ActiveSync,
			finalSyncType: PassiveSync,
			assert: func(t *testing.T, mChan chan []lnwire.Message,
				g *GossipSyncer, startTime time.Time) {

				// When we first boot up, we expect that we
				// send out a message that indicates we want
				// all the updates from here on.
				assertFullSyncMsgSent(t, mChan, g, startTime)

				// When transitioning from active to passive, we
				// should expect to see a new local update
				// horizon sent to the remote peer indicating
				// that it would not like to receive any future
				// updates.
				assertMsgSent(
					t, mChan, &lnwire.GossipTimestampRange{
						FirstTimestamp: uint32(
							zeroTimestamp.Unix(),
						),
						TimestampRange: 0,
					},
				)

				require.Equal(t, chansSynced, g.syncState())
			},
		},
		{
			name:          "passive to active",
			entrySyncType: PassiveSync,
			finalSyncType: ActiveSync,
			assert: func(t *testing.T, msgChan chan []lnwire.Message,
				g *GossipSyncer, startTime time.Time) {

				// When transitioning from historical to active,
				// we should expect to see a new local update
				// horizon sent to the remote peer indicating
				// that it would like to receive any future
				// updates.
				assertFullSyncMsgSent(t, msgChan, g, startTime)

				require.Equal(t, chansSynced, g.syncState())
			},
		},
	}

	for _, test := range tests {

		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			// We'll start each test by creating our syncer. We'll
			// initialize it with a state of chansSynced, as that's
			// the only time when it can process sync transitions.
			msgChan, syncer, _ := newTestSyncer(
				lnwire.ShortChannelID{
					BlockHeight: latestKnownHeight,
				},
				defaultEncoding, defaultChunkSize,
			)
			syncer.setSyncState(chansSynced)

			// We'll set the initial syncType to what the test
			// demands.
			syncer.setSyncType(test.entrySyncType)

			// We'll then start the syncer in order to process the
			// request. We sample the current time just before, as
			// any GossipTimestampRange the syncer sends from here
			// on is stamped no earlier than this.
			startTime := time.Now()
			syncer.Start()
			defer syncer.Stop()

			err := syncer.ProcessSyncTransition(test.finalSyncType)
			require.NoError(t, err)

			// The syncer should now have the expected final
			// SyncerType that the test expects.
			require.Equal(t, test.finalSyncType, syncer.SyncType())

			// Finally, we'll run a set of assertions for each test
			// to ensure the syncer performed its expected duties
			// after processing its sync transition.
			test.assert(t, msgChan, syncer, startTime)
		})
	}
}

// TestProcessSyncTransitionShutdown asserts that ProcessSyncTransition
// surfaces a syncer shutdown that occurs while it is awaiting the syncer's
// reply as the historical ErrGossipSyncerExiting sentinel, rather than the
// raw context.Canceled error from the bridge context. This locks in the
// pre-actor.Future error contract for callers using errors.Is to detect
// shutdown.
func TestProcessSyncTransitionShutdown(t *testing.T) {
	t.Parallel()

	// Spin up a syncer that is in chansSynced so it is willing to accept
	// a transition request, but DON'T call Start so the syncer's
	// channelGraphSyncer goroutine will never drain syncTransitionReqs.
	// This deterministically forces ProcessSyncTransition into the await
	// path with no chance of the request being processed before we close
	// the syncer's quit channel.
	_, syncer, _ := newTestSyncer(
		lnwire.ShortChannelID{BlockHeight: latestKnownHeight},
		defaultEncoding, defaultChunkSize,
	)
	syncer.setSyncState(chansSynced)
	syncer.setSyncType(PassiveSync)

	// Buffer the request channel so the enqueue select succeeds without
	// any consumer present, mirroring how the gossip syncer is wired in
	// production (syncTransitionReqs is unbuffered there, but here we
	// only need the enqueue arm to win).
	syncer.syncTransitionReqs = make(chan *syncTransitionReq, 1)

	errCh := make(chan error, 1)
	go func() {
		errCh <- syncer.ProcessSyncTransition(ActiveSync)
	}()

	// Give the goroutine a moment to enqueue the request and enter the
	// await path. We deliberately wait longer than syncTransitionTimeout
	// to prove the await is no longer bounded by it.
	select {
	case err := <-errCh:
		t.Fatalf("ProcessSyncTransition returned early before "+
			"shutdown: %v", err)
	case <-time.After(syncTransitionTimeout + 100*time.Millisecond):
	}

	// Now signal the syncer's quit and assert that the await unblocks
	// with the historical sentinel.
	syncer.cg.Quit()

	select {
	case err := <-errCh:
		require.ErrorIs(t, err, ErrGossipSyncerExiting)
	case <-time.After(time.Second):
		t.Fatal("ProcessSyncTransition did not return after syncer " +
			"shutdown")
	}
}

// TestGossipSyncerHistoricalSync tests that a gossip syncer can perform a
// historical sync with the remote peer.
func TestGossipSyncerHistoricalSync(t *testing.T) {
	t.Parallel()

	// We'll create a new gossip syncer and manually override its state to
	// chansSynced. This is necessary as the syncer can only process
	// historical sync requests in this state.
	msgChan, syncer, _ := newTestSyncer(
		lnwire.ShortChannelID{BlockHeight: latestKnownHeight},
		defaultEncoding, defaultChunkSize, true, true, true,
	)
	syncer.setSyncType(PassiveSync)
	syncer.setSyncState(chansSynced)

	syncer.Start()
	defer syncer.Stop()

	syncer.historicalSync()

	// We should expect to see a single lnwire.QueryChannelRange message be
	// sent to the remote peer with a FirstBlockHeight of 0.
	expectedMsg := &lnwire.QueryChannelRange{
		FirstBlockHeight: 0,
		NumBlocks:        latestKnownHeight,
		QueryOptions:     lnwire.NewTimestampQueryOption(),
	}

	select {
	case msgs := <-msgChan:
		if len(msgs) != 1 {
			t.Fatalf("expected to send a single "+
				"lnwire.QueryChannelRange message, got %d",
				len(msgs))
		}
		if !reflect.DeepEqual(msgs[0], expectedMsg) {
			t.Fatalf("expected to send message: %v\ngot: %v",
				spew.Sdump(expectedMsg), spew.Sdump(msgs[0]))
		}
	case <-time.After(time.Second):
		t.Fatalf("expected to send a lnwire.QueryChannelRange message")
	}
}

// TestGossipSyncerSyncedSignal ensures that we receive a signal when a gossip
// syncer reaches its terminal chansSynced state.
func TestGossipSyncerSyncedSignal(t *testing.T) {
	t.Parallel()

	// We'll create a new gossip syncer and manually override its state to
	// chansSynced.
	_, syncer, _ := newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding,
		defaultChunkSize,
	)
	syncer.setSyncState(chansSynced)

	// We'll go ahead and request a signal to be notified of when it reaches
	// this state.
	signalChan := syncer.ResetSyncedSignal()

	// Starting the gossip syncer should cause the signal to be delivered.
	syncer.Start()

	select {
	case <-signalChan:
	case <-time.After(time.Second):
		t.Fatal("expected to receive chansSynced signal")
	}

	syncer.Stop()

	// We'll try this again, but this time we'll request the signal after
	// the syncer is active and has already reached its chansSynced state.
	_, syncer, _ = newTestSyncer(
		lnwire.NewShortChanIDFromInt(10), defaultEncoding,
		defaultChunkSize,
	)

	syncer.setSyncState(chansSynced)

	syncer.Start()
	defer syncer.Stop()

	signalChan = syncer.ResetSyncedSignal()

	// The signal should be delivered immediately.
	select {
	case <-signalChan:
	case <-time.After(time.Second):
		t.Fatal("expected to receive chansSynced signal")
	}
}

// TestGossipSyncerMaxChannelRangeReplies ensures that a gossip syncer aborts
// a truncated channel range reply stream after receiving the maximum number
// of replies before the queried range completes, transitions to chansSynced,
// and rejects any further replies.
func TestGossipSyncerMaxChannelRangeReplies(t *testing.T) {
	t.Parallel()

	msgChan, syncer, _ := newTestSyncer(
		lnwire.ShortChannelID{BlockHeight: latestKnownHeight},
		defaultEncoding, defaultChunkSize,
	)

	// We'll tune the maxQueryChanRangeReplies to a more sensible value for
	// the sake of testing.
	syncer.cfg.maxQueryChanRangeReplies = 100
	failureErr := make(chan error, 1)
	syncer.cfg.historicalSyncFailed = func(_ *GossipSyncer, err error) {
		failureErr <- err
	}

	syncer.Start()
	defer syncer.Stop()

	// Upon initialization, the syncer should submit a QueryChannelRange
	// request.
	var query *lnwire.QueryChannelRange
	select {
	case msgs := <-msgChan:
		require.Len(t, msgs, 1)
		require.IsType(t, &lnwire.QueryChannelRange{}, msgs[0])
		query = msgs[0].(*lnwire.QueryChannelRange)

	case <-time.After(time.Second):
		t.Fatal("expected query channel range request msg")
	}

	// We'll send the maximum number of incomplete replies allowed to a
	// QueryChannelRange request with each reply consuming only one block.
	// Since the range has not completed, the syncer should abort with
	// errChanRangeReplyTooLarge rather than filtering partial replies.
	for i := uint32(0); i < syncer.cfg.maxQueryChanRangeReplies; i++ {
		reply := &lnwire.ReplyChannelRange{
			ChainHash:        query.ChainHash,
			FirstBlockHeight: query.FirstBlockHeight + i,
			NumBlocks:        1,
			EncodingType:     lnwire.EncodingSortedPlain,
			ShortChanIDs: []lnwire.ShortChannelID{
				{
					BlockHeight: query.FirstBlockHeight + i,
				},
			},
		}
		require.NoError(t, syncer.ProcessQueryMsg(reply, nil))
	}

	select {
	case err := <-failureErr:
		require.ErrorIs(t, err, errChanRangeReplyTooLarge)
	case <-time.After(time.Second):
		t.Fatal("expected historical sync failure")
	}

	assertRangeSyncAborted(t, syncer)
	require.Eventually(t, func() bool {
		return syncer.syncState() == chansSynced
	}, time.Second, 10*time.Millisecond)
	assertSyncerStatus(t, syncer, chansSynced, ActiveSync)

	// Finally, attempting to process another reply for the same query
	// should result in an error.
	require.Error(t, syncer.ProcessQueryMsg(&lnwire.ReplyChannelRange{
		ChainHash:        query.ChainHash,
		FirstBlockHeight: query.FirstBlockHeight,
		NumBlocks:        query.NumBlocks,
		ShortChanIDs: []lnwire.ShortChannelID{
			{
				BlockHeight: query.LastBlockHeight() + 1,
			},
		},
	}, nil))
}

// TestGossipSyncerMaxChannelRangeSCIDs ensures that a gossip syncer rejects a
// range response once the aggregate number of short channel IDs exceeds its
// resource limit.
func TestGossipSyncerMaxChannelRangeSCIDs(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	_, syncer, _ := newTestSyncer(
		lnwire.ShortChannelID{BlockHeight: latestKnownHeight},
		defaultEncoding, defaultChunkSize,
	)

	query, err := syncer.genChanRangeQuery(ctx, true)
	require.NoError(t, err)

	scids := make([]lnwire.ShortChannelID, defaultChunkSize)
	for i := range scids {
		scids[i] = lnwire.NewShortChanIDFromInt(uint64(i))
	}

	reply := &lnwire.ReplyChannelRange{
		ChainHash:        query.ChainHash,
		FirstBlockHeight: query.FirstBlockHeight,
		NumBlocks:        query.NumBlocks,
		EncodingType:     lnwire.EncodingSortedPlain,
		ShortChanIDs:     scids,
	}

	numFullReplies := maxChanRangeReplySCIDs / len(scids)
	for range numFullReplies {
		require.NoError(t, syncer.processChanRangeReply(ctx, reply))
	}

	require.Len(
		t, syncer.bufferedChanRangeReplies,
		numFullReplies*len(scids),
	)

	numRemaining := maxChanRangeReplySCIDs -
		numFullReplies*len(scids)
	reply.ShortChanIDs = scids[:numRemaining]
	require.NoError(t, syncer.processChanRangeReply(ctx, reply))
	require.Len(
		t, syncer.bufferedChanRangeReplies,
		maxChanRangeReplySCIDs,
	)

	reply.ShortChanIDs = []lnwire.ShortChannelID{
		lnwire.NewShortChanIDFromInt(uint64(len(scids))),
	}
	err = syncer.processChanRangeReply(ctx, reply)
	require.ErrorIs(t, err, errChanRangeReplyTooLarge)
	require.ErrorContains(
		t, err, "exceeds maximum number of short channel IDs",
	)
	require.Empty(t, syncer.bufferedChanRangeReplies)
	require.Zero(t, syncer.numChanRangeReplySCIDsRcvd)
	require.Nil(t, syncer.curQueryRangeMsg)
}

// TestGossipSyncerRotatesOnRejectedChannelRange ensures that a rejected range
// response requests another historical syncer without stopping this one.
func TestGossipSyncerRotatesOnRejectedChannelRange(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		mutate      func(*GossipSyncer, *lnwire.ReplyChannelRange)
		expectedErr error
	}{
		{
			name: "SCID limit",
			mutate: func(syncer *GossipSyncer,
				reply *lnwire.ReplyChannelRange) {

				syncer.numChanRangeReplySCIDsRcvd =
					maxChanRangeReplySCIDs
				reply.ShortChanIDs = []lnwire.ShortChannelID{{
					BlockHeight: reply.FirstBlockHeight,
				}}
			},
			expectedErr: errChanRangeReplyTooLarge,
		},
		{
			name: "range before query",
			mutate: func(_ *GossipSyncer,
				reply *lnwire.ReplyChannelRange) {

				reply.FirstBlockHeight--
			},
			expectedErr: errInvalidChanRangeReply,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			msgChan, syncer, _ := newTestSyncer(
				lnwire.ShortChannelID{
					BlockHeight: latestKnownHeight,
				}, defaultEncoding, defaultChunkSize,
			)
			failureErr := make(chan error, 1)
			syncer.cfg.historicalSyncFailed = func(_ *GossipSyncer,
				err error) {

				failureErr <- err
			}

			syncer.Start()
			defer syncer.Stop()

			var query *lnwire.QueryChannelRange
			select {
			case msgs := <-msgChan:
				require.Len(t, msgs, 1)
				var ok bool
				query, ok = msgs[0].(*lnwire.QueryChannelRange)
				require.True(t, ok)

			case <-time.After(time.Second):
				t.Fatal("expected channel range query")
			}

			require.Eventually(t, func() bool {
				state := syncer.syncState()

				return state == waitingQueryRangeReply
			}, time.Second, 10*time.Millisecond)

			reply := &lnwire.ReplyChannelRange{
				ChainHash:        query.ChainHash,
				FirstBlockHeight: query.FirstBlockHeight,
				NumBlocks:        query.NumBlocks,
				EncodingType:     lnwire.EncodingSortedPlain,
			}
			test.mutate(syncer, reply)
			require.NoError(
				t, syncer.ProcessQueryMsg(reply, nil),
			)

			select {
			case err := <-failureErr:
				require.ErrorIs(t, err, test.expectedErr)

			case <-time.After(time.Second):
				t.Fatal("expected historical sync failure")
			}

			require.Eventually(t, func() bool {
				return syncer.syncState() == chansSynced
			}, time.Second, 10*time.Millisecond)
			syncType := syncer.SyncType()
			require.NoError(
				t, syncer.ProcessSyncTransition(syncType),
			)
		})
	}
}

// TestGossipSyncerDoesNotReuseQueuedRangeReply ensures that a
// ReplyChannelRange accepted for one query attempt and left queued when
// that attempt fails cannot be consumed as a response to a later attempt.
func TestGossipSyncerDoesNotReuseQueuedRangeReply(t *testing.T) {
	t.Parallel()

	msgChan, syncer, _ := newTestSyncer(
		lnwire.ShortChannelID{
			BlockHeight: latestKnownHeight,
		}, defaultEncoding, defaultChunkSize,
	)
	failureErr := make(chan error, 2)
	syncer.cfg.historicalSyncFailed = func(_ *GossipSyncer, err error) {
		failureErr <- err
	}

	syncer.Start()
	defer syncer.Stop()

	var query *lnwire.QueryChannelRange
	select {
	case msgs := <-msgChan:
		require.Len(t, msgs, 1)
		require.IsType(t, &lnwire.QueryChannelRange{}, msgs[0])
		query, _ = msgs[0].(*lnwire.QueryChannelRange)

	case <-time.After(time.Second):
		require.FailNow(t, "expected channel range query")
	}

	require.Eventually(t, func() bool {
		return syncer.syncState() == waitingQueryRangeReply
	}, time.Second, 10*time.Millisecond)

	// This reply starts one block below the queried range, so it
	// fails the current attempt.
	invalidReply := &lnwire.ReplyChannelRange{
		ChainHash:        query.ChainHash,
		FirstBlockHeight: query.FirstBlockHeight - 1,
		NumBlocks:        query.NumBlocks,
		EncodingType:     lnwire.EncodingSortedPlain,
	}
	firstQueryGen := syncer.chanRangeQueryGen.Load()
	require.NoError(t, syncer.ProcessQueryMsg(invalidReply, nil))

	select {
	case err := <-failureErr:
		require.ErrorIs(t, err, errInvalidChanRangeReply)

	case <-time.After(time.Second):
		require.FailNow(t, "expected historical sync failure")
	}

	require.Eventually(t, func() bool {
		return syncer.syncState() == chansSynced
	}, time.Second, 10*time.Millisecond)

	// Stage a reply that was accepted for the first attempt but left
	// unread when it failed. Queue the envelope directly so the test
	// does not depend on which goroutine runs after the invalid reply.
	staleReply := &lnwire.ReplyChannelRange{
		ChainHash:        query.ChainHash,
		FirstBlockHeight: query.LastBlockHeight() + 1,
		NumBlocks:        query.NumBlocks,
		EncodingType:     lnwire.EncodingSortedPlain,
	}
	syncer.gossipMsgs <- replyEnvelope{gen: firstQueryGen, msg: staleReply}

	// Start a new attempt. Its query generation differs from the one
	// the queued reply was accepted for, so the reply must be discarded
	// and the new attempt must stay waiting rather than treating the
	// stale reply as its response.
	require.NoError(t, syncer.historicalSync())

	// After returning to chansSynced the syncer first sends its update
	// horizon, so drain that before awaiting the new query.
	select {
	case msgs := <-msgChan:
		require.Len(t, msgs, 1)
		require.IsType(t, &lnwire.GossipTimestampRange{}, msgs[0])

	case <-time.After(time.Second):
		require.FailNow(t, "expected update horizon")
	}

	select {
	case msgs := <-msgChan:
		require.Len(t, msgs, 1)
		require.IsType(t, &lnwire.QueryChannelRange{}, msgs[0])

	case <-time.After(time.Second):
		require.FailNow(t, "expected new channel range query")
	}

	require.Eventually(t, func() bool {
		return syncer.syncState() == waitingQueryRangeReply
	}, time.Second, 10*time.Millisecond)

	// The stale reply is consumed and dropped without failing the new
	// attempt or completing it. The queue drains as the reply is
	// discarded, and the syncer must still be waiting for the response
	// to the new query, with no failure reported for it.
	require.Eventually(t, func() bool {
		return len(syncer.gossipMsgs) == 0
	}, time.Second, 10*time.Millisecond)

	select {
	case err := <-failureErr:
		require.FailNowf(t, "unexpected sync failure",
			"new attempt failed from stale reply: %v", err)

	case <-time.After(200 * time.Millisecond):
	}
	require.Equal(t, waitingQueryRangeReply, syncer.syncState())
}

// TestGossipSyncerChanRangeReplyNoQuery ensures that a range reply which
// arrives without an active query is rejected rather than dereferencing the
// nil query.
func TestGossipSyncerChanRangeReplyNoQuery(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	_, syncer, _ := newTestSyncer(
		lnwire.ShortChannelID{BlockHeight: latestKnownHeight},
		defaultEncoding, defaultChunkSize,
	)

	// Note that we deliberately skip genChanRangeQuery here, so
	// curQueryRangeMsg is still nil.
	require.Nil(t, syncer.curQueryRangeMsg)

	err := syncer.processChanRangeReply(ctx, &lnwire.ReplyChannelRange{
		FirstBlockHeight: 0,
		NumBlocks:        100,
		EncodingType:     lnwire.EncodingSortedPlain,
		ShortChanIDs: []lnwire.ShortChannelID{
			lnwire.NewShortChanIDFromInt(1),
		},
	})
	require.ErrorContains(t, err, "without an active query")
}

// TestGossipSyncerCountsReceivedEncoding ensures that compressed range
// replies consume the larger reply budget even when the local syncer uses
// plain encoding.
func TestGossipSyncerCountsReceivedEncoding(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	_, syncer, _ := newTestSyncer(
		lnwire.ShortChannelID{BlockHeight: latestKnownHeight},
		defaultEncoding, defaultChunkSize,
	)

	query, err := syncer.genChanRangeQuery(ctx, true)
	require.NoError(t, err)

	reply := &lnwire.ReplyChannelRange{
		ChainHash:        query.ChainHash,
		FirstBlockHeight: query.FirstBlockHeight,
		NumBlocks:        query.NumBlocks,
		EncodingType:     lnwire.EncodingSortedZlib,
	}
	require.NoError(t, syncer.processChanRangeReply(ctx, reply))
	require.Equal(
		t, uint32(maxQueryChanRangeRepliesZlibFactor),
		syncer.numChanRangeRepliesRcvd,
	)
}

// deliverOverBudgetRangeReply waits for the syncer to send its initial range
// query, then answers it with a single reply that overruns the aggregate SCID
// budget. Sending the query is what populates curQueryRangeMsg and moves the
// syncer into waitingQueryRangeReply, both of which ProcessQueryMsg requires.
func deliverOverBudgetRangeReply(t *testing.T, syncer *GossipSyncer,
	msgChan chan []lnwire.Message) {

	t.Helper()

	var query *lnwire.QueryChannelRange
	select {
	case msgs := <-msgChan:
		require.Len(t, msgs, 1)

		q, ok := msgs[0].(*lnwire.QueryChannelRange)
		require.True(t, ok)
		query = q

	case <-time.After(time.Second):
		t.Fatal("expected query channel range request msg")
	}

	scids := make([]lnwire.ShortChannelID, maxChanRangeReplySCIDs+1)
	for i := range scids {
		scids[i] = lnwire.NewShortChanIDFromInt(uint64(i))
	}

	// Complete is set so that, absent the budget check, this reply would be
	// taken as the final one and carry on to the completion path. That is
	// what lets assertRangeSyncAborted tell the two apart.
	reply := &lnwire.ReplyChannelRange{
		ChainHash:        query.ChainHash,
		FirstBlockHeight: query.FirstBlockHeight,
		NumBlocks:        query.NumBlocks,
		Complete:         1,
		EncodingType:     lnwire.EncodingSortedPlain,
		ShortChanIDs:     scids,
	}
	require.NoError(t, syncer.ProcessQueryMsg(reply, nil))
}

// assertRangeSyncAborted asserts that the syncer bailed out of its range sync
// rather than treating the reply stream as complete. Reaching the completion
// path would filter the buffered SCIDs against our local graph, so the absence
// of that request is what tells us the sync was torn down instead.
//
// NOTE: we cannot instead wait on the syncer's wait group, as ContextGuard
// holds a reference on it until the syncer is signalled to quit.
func assertRangeSyncAborted(t *testing.T, syncer *GossipSyncer) {
	t.Helper()

	series, ok := syncer.cfg.channelSeries.(*mockChannelGraphTimeSeries)
	require.True(t, ok)

	select {
	case <-series.filterReq:
		t.Fatal("syncer treated an over-budget reply stream as a " +
			"completed response")

	default:
	}
}

// TestGossipSyncerStateHandlerErrors tests that errors in state handlers cause
// the channelGraphSyncer goroutine to exit cleanly without endless retry loops.
// This is a table-driven test covering various error types and states.
func TestGossipSyncerStateHandlerErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		state       syncerState
		setupState  func(*GossipSyncer)
		chunkSize   int32
		injectedErr error

		// deliverMsg, if set, is run after the syncer has been started
		// and is used to drive the syncer into an error through the
		// public message path rather than through sendMsg injection.
		deliverMsg func(*testing.T, *GossipSyncer,
			chan []lnwire.Message)

		// assertOutcome, if set, asserts the terminal state the syncer
		// is left in once its goroutine has stopped.
		assertOutcome func(*testing.T, *GossipSyncer)
	}{
		{
			name:        "context cancel during syncingChans",
			state:       syncingChans,
			chunkSize:   defaultChunkSize,
			injectedErr: context.Canceled,
			setupState:  func(s *GossipSyncer) {},
		},
		{
			name:        "peer exit during syncingChans",
			state:       syncingChans,
			chunkSize:   defaultChunkSize,
			injectedErr: lnpeer.ErrPeerExiting,
			setupState:  func(s *GossipSyncer) {},
		},
		{
			name:        "context cancel during queryNewChannels",
			state:       queryNewChannels,
			chunkSize:   2,
			injectedErr: context.Canceled,
			setupState: func(s *GossipSyncer) {
				s.newChansToQuery = []lnwire.ShortChannelID{
					lnwire.NewShortChanIDFromInt(1),
					lnwire.NewShortChanIDFromInt(2),
					lnwire.NewShortChanIDFromInt(3),
				}
			},
		},
		{
			name:        "network error during queryNewChannels",
			state:       queryNewChannels,
			chunkSize:   2,
			injectedErr: errors.New("connection closed"),
			setupState: func(s *GossipSyncer) {
				s.newChansToQuery = []lnwire.ShortChannelID{
					lnwire.NewShortChanIDFromInt(1),
					lnwire.NewShortChanIDFromInt(2),
				}
			},
		},
		{
			// Unlike the cases above, this one drives the error in
			// through ProcessQueryMsg so that we exercise the
			// syncer's lifecycle rather than calling
			// processChanRangeReply directly. The syncer starts in
			// syncingChans and moves itself into
			// waitingQueryRangeReply once it has sent its query.
			name:        "SCID budget exceeded while waiting",
			state:       syncingChans,
			chunkSize:   defaultChunkSize,
			injectedErr: nil,
			setupState:  func(s *GossipSyncer) {},
			deliverMsg:  deliverOverBudgetRangeReply,
			assertOutcome: func(t *testing.T, s *GossipSyncer) {
				// The budget check must abort the sync rather
				// than let the partial stream be taken as a
				// completed response.
				//
				// NOTE: the release of the buffered reply
				// state is asserted by
				// TestGossipSyncerMaxChannelRangeSCIDs, which
				// can read those fields directly without
				// racing the syncer's own goroutine.
				assertRangeSyncAborted(t, s)

				// The peer remains connected and the syncer
				// returns to its terminal state.
				require.Equal(
					t, chansSynced,
					s.syncState(),
				)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			// Create syncer with error injection capability.
			hID := lnwire.NewShortChanIDFromInt(10)
			syncer, errInj, msgChan := newErrorInjectingSyncer(
				hID, tt.chunkSize,
			)

			// Set up the initial state and any required state data.
			syncer.setSyncState(tt.state)
			tt.setupState(syncer)

			// Inject the error that should cause the goroutine to
			// exit.
			errInj.setError(tt.injectedErr)

			// Start the syncer which spawns the channelGraphSyncer
			// goroutine.
			syncer.Start()

			// If this case drives its error in over the wire, do
			// so now that the goroutine is running.
			if tt.deliverMsg != nil {
				tt.deliverMsg(t, syncer, msgChan)
			}

			// Wait long enough that an endless loop would
			// accumulate many attempts. With the fix, we should
			// only see 1-3 attempts. Without the fix, we'd see
			// 50-100+ attempts.
			time.Sleep(500 * time.Millisecond)

			// Check how many send attempts were made. This verifies
			// that the state handler doesn't loop endlessly.
			attemptCount := errInj.getAttemptCount()
			require.GreaterOrEqual(
				t, attemptCount, 1,
				"state handler was not called - test "+
					"setup issue",
			)
			require.LessOrEqual(
				t, attemptCount, 5,
				"too many attempts (%d) - endless loop "+
					"not fixed",
				attemptCount,
			)

			// Verify the terminal state, if this case cares about
			// it, before we signal the syncer to quit.
			if tt.assertOutcome != nil {
				tt.assertOutcome(t, syncer)
			}

			// Verify the syncer exits cleanly without hanging.
			assertSyncerExitsCleanly(t, syncer, 2*time.Second)
		})
	}
}

// queryStallHarness bundles what a TestGossipSyncerQueryStall case needs to
// drive a syncer to the point at which its peer stops making progress.
type queryStallHarness struct {
	t          *testing.T
	syncer     *GossipSyncer
	msgChan    chan []lnwire.Message
	chanSeries *mockChannelGraphTimeSeries

	// query is the QueryChannelRange the syncer sent to the peer.
	query *lnwire.QueryChannelRange
}

// reply delivers a reply of the peer to the syncer and waits for the syncer to
// process it.
func (h *queryStallHarness) reply(msg lnwire.Message) {
	h.t.Helper()

	require.NoError(h.t, h.syncer.ProcessQueryMsg(msg, nil))
	synctest.Wait()
}

// replyChannelRange delivers the peer's complete reply to our channel range
// query, announcing the given channels, all of which are new to us.
func (h *queryStallHarness) replyChannelRange(
	newChans []lnwire.ShortChannelID) {

	h.t.Helper()

	h.reply(&lnwire.ReplyChannelRange{
		ChainHash:        h.query.ChainHash,
		FirstBlockHeight: h.query.FirstBlockHeight,
		NumBlocks:        h.query.NumBlocks,
		Complete:         1,
		EncodingType:     defaultEncoding,
		ShortChanIDs:     newChans,
	})

	select {
	case <-h.chanSeries.filterReq:
		h.chanSeries.filterResp <- newChans

	default:
		require.FailNow(h.t, "expected filter request")
	}
}

// replyEnd delivers the peer's signal that it completed its reply to our
// QueryShortChanIDs.
func (h *queryStallHarness) replyEnd() {
	h.t.Helper()

	h.reply(&lnwire.ReplyShortChanIDsEnd{
		ChainHash: h.query.ChainHash,
		Complete:  1,
	})
}

// assertQueryChunk asserts that the syncer queried the peer for the given
// chunk of channels and now awaits the reply.
func (h *queryStallHarness) assertQueryChunk(chunk []lnwire.ShortChannelID) {
	h.t.Helper()

	synctest.Wait()
	select {
	case msgs := <-h.msgChan:
		require.Len(h.t, msgs, 1)
		query, ok := msgs[0].(*lnwire.QueryShortChanIDs)
		require.True(h.t, ok)
		require.Equal(h.t, chunk, query.ShortChanIDs)

	default:
		require.FailNow(h.t, "expected short chan IDs query")
	}
	require.Equal(h.t, waitingQueryChanReply, h.syncer.syncState())
}

// chanAccepted has the remote peer give us the given channel, which we accept
// right away.
func (h *queryStallHarness) chanAccepted(scid lnwire.ShortChannelID) {
	h.t.Helper()

	if processed := h.syncer.noteChannelReceived(scid); processed != nil {
		processed(true)
	}
}

// assertNoQuery asserts that the syncer didn't send anything to the peer.
func (h *queryStallHarness) assertNoQuery() {
	h.t.Helper()

	synctest.Wait()
	require.Empty(h.t, h.msgChan)
}

// TestGossipSyncerQueryStall ensures that a syncer notices when its peer stops
// making progress on one of our queries, rather than silently waiting for a
// reply until the peer disconnects. The stall must be reported once the peer
// made no progress for the query reply timeout, where only what advances the
// pending query counts as progress. The syncer must keep waiting for the peer,
// and carry on with the sync where it left off if the peer answers after all.
func TestGossipSyncerQueryStall(t *testing.T) {
	t.Parallel()

	const (
		// batchSize is the number of channels queried per chunk.
		batchSize = 2

		// halfTimeout is how long the peer takes for what it does
		// send.
		halfTimeout = queryReplyTimeout / 2
	)

	// newChans is the set of channels the peer knows of that we don't. It
	// spans three query chunks.
	newChans := []lnwire.ShortChannelID{
		{BlockHeight: latestKnownHeight, TxIndex: 1},
		{BlockHeight: latestKnownHeight, TxIndex: 2},
		{BlockHeight: latestKnownHeight, TxIndex: 3},
		{BlockHeight: latestKnownHeight, TxIndex: 4},
		{BlockHeight: latestKnownHeight, TxIndex: 5},
	}

	tests := []struct {
		name string

		// stall drives the syncer to the point at which the peer stops
		// making progress on our query. It returns the state the
		// syncer is left waiting in, and how long it takes from that
		// point on until the stall is reported.
		stall func(h *queryStallHarness) (syncerState, time.Duration)

		// resume lets the peer answer after the stall was reported,
		// and asserts that the syncer carries on with the sync.
		resume func(h *queryStallHarness)
	}{
		{
			// The peer never answers our QueryChannelRange.
			name: "no channel range reply",
			stall: func(*queryStallHarness) (syncerState,
				time.Duration) {

				return waitingQueryRangeReply, queryReplyTimeout
			},
			resume: func(h *queryStallHarness) {
				h.replyChannelRange(newChans)
				h.assertQueryChunk(newChans[:batchSize])
			},
		},
		{
			// The peer answers our QueryChannelRange with a reply
			// that isn't one to that query. As it doesn't advance
			// the query, it isn't progress.
			name: "unexpected reply to channel range query",
			stall: func(h *queryStallHarness) (syncerState,
				time.Duration) {

				time.Sleep(halfTimeout)
				h.replyEnd()

				return waitingQueryRangeReply,
					queryReplyTimeout - halfTimeout
			},
		},
		{
			// The peer starts streaming its channel range reply,
			// but never completes it. The reply it did send is
			// progress, so the timeout starts over with it.
			name: "incomplete channel range reply",
			stall: func(h *queryStallHarness) (syncerState,
				time.Duration) {

				query := h.query
				firstHeight := query.FirstBlockHeight

				time.Sleep(halfTimeout)
				h.reply(&lnwire.ReplyChannelRange{
					ChainHash:        query.ChainHash,
					FirstBlockHeight: firstHeight,
					NumBlocks:        1,
					EncodingType:     defaultEncoding,
					ShortChanIDs: []lnwire.ShortChannelID{{
						BlockHeight: firstHeight,
					}},
				})

				return waitingQueryRangeReply, queryReplyTimeout
			},
		},
		{
			// The peer completes its channel range reply and
			// answers our first QueryShortChanIDs, but not our
			// second. This is the scenario of issue 11084.
			name: "no short chan IDs reply",
			stall: func(h *queryStallHarness) (syncerState,
				time.Duration) {

				h.replyChannelRange(newChans)
				h.assertQueryChunk(newChans[:batchSize])

				time.Sleep(halfTimeout)
				h.replyEnd()
				h.assertQueryChunk(
					newChans[batchSize : 2*batchSize],
				)

				// A reply which isn't one to our pending query
				// doesn't advance it, so it isn't progress.
				query := h.query
				firstHeight := query.FirstBlockHeight

				time.Sleep(halfTimeout)
				h.reply(&lnwire.ReplyChannelRange{
					ChainHash:        query.ChainHash,
					FirstBlockHeight: firstHeight,
					NumBlocks:        query.NumBlocks,
					Complete:         1,
					EncodingType:     defaultEncoding,
				})

				return waitingQueryChanReply,
					queryReplyTimeout - halfTimeout
			},

			// The peer signals the end of its reply to our second
			// query right after the stall was reported. As we kept
			// waiting for it and didn't send another query in the
			// meantime, it can only be the end of that reply, so
			// the syncer moves on to the third query.
			resume: func(h *queryStallHarness) {
				h.replyEnd()
				h.assertQueryChunk(newChans[2*batchSize:])

				h.replyEnd()
				require.Equal(
					h.t, chansSynced, h.syncer.syncState(),
				)
			},
		},
		{
			// The peer gives us the channels we requested, but so
			// slowly that the full reply takes longer than the
			// timeout. Each requested channel that we add to our
			// graph is progress.
			name: "requested channels are progress",
			stall: func(h *queryStallHarness) (syncerState,
				time.Duration) {

				h.replyChannelRange(newChans)
				h.assertQueryChunk(newChans[:batchSize])

				time.Sleep(halfTimeout)
				h.chanAccepted(newChans[0])

				time.Sleep(halfTimeout)
				h.chanAccepted(newChans[1])

				// A channel only counts once, and a channel
				// that we didn't request doesn't count at all.
				time.Sleep(halfTimeout)
				h.chanAccepted(newChans[0])
				h.chanAccepted(newChans[1])
				h.chanAccepted(newChans[4])
				h.chanAccepted(
					lnwire.ShortChannelID{BlockHeight: 1},
				)

				return waitingQueryChanReply,
					queryReplyTimeout - halfTimeout
			},
			resume: func(h *queryStallHarness) {
				h.replyEnd()
				h.assertQueryChunk(
					newChans[batchSize : 2*batchSize],
				)
			},
		},
		{
			// The peer signals the end of its reply to our first
			// QueryShortChanIDs while we are still validating the
			// channels of that reply, so we send the second query
			// before we have added them. Those channels keep
			// counting as progress, or the peer would appear to
			// have stalled on the second query while we are busy
			// with its reply to the first.
			name: "channels of earlier query still being added",
			stall: func(h *queryStallHarness) (syncerState,
				time.Duration) {

				h.replyChannelRange(newChans)
				h.assertQueryChunk(newChans[:batchSize])

				h.replyEnd()
				h.assertQueryChunk(
					newChans[batchSize : 2*batchSize],
				)

				time.Sleep(halfTimeout)
				h.chanAccepted(newChans[0])

				time.Sleep(halfTimeout)
				h.chanAccepted(newChans[1])

				// Each of them still only counts once, so the
				// stall is reported once progress stops.
				time.Sleep(halfTimeout)
				h.chanAccepted(newChans[0])
				h.chanAccepted(newChans[1])

				return waitingQueryChanReply,
					queryReplyTimeout - halfTimeout
			},
			resume: func(h *queryStallHarness) {
				h.replyEnd()
				h.assertQueryChunk(newChans[2*batchSize:])
			},
		},
		{
			// The peer gives us a requested channel which we take
			// longer than the timeout to validate. That time isn't
			// held against the peer, whether or not we end up
			// accepting the channel.
			name: "requested channels being validated",
			stall: func(h *queryStallHarness) (syncerState,
				time.Duration) {

				h.replyChannelRange(newChans)
				h.assertQueryChunk(newChans[:batchSize])

				// We reject the first channel, so the peer has
				// what remained of the timeout when it gave us
				// that channel.
				time.Sleep(halfTimeout)
				processed := h.syncer.noteChannelReceived(
					newChans[0],
				)
				require.NotNil(h.t, processed)
				time.Sleep(10 * queryReplyTimeout)
				processed(false)

				// We accept the second one, so the peer has
				// the full timeout again.
				time.Sleep(halfTimeout - time.Nanosecond)
				processed = h.syncer.noteChannelReceived(
					newChans[1],
				)
				require.NotNil(h.t, processed)
				time.Sleep(10 * queryReplyTimeout)
				processed(true)

				return waitingQueryChanReply, queryReplyTimeout
			},
			resume: func(h *queryStallHarness) {
				h.replyEnd()
				h.assertQueryChunk(
					newChans[batchSize : 2*batchSize],
				)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				testQueryStall(
					t, batchSize, test.stall, test.resume,
				)
			})
		})
	}
}

// testQueryStall starts a syncer, uses the stall closure to bring it to the
// point at which its peer stops making progress on our query, and asserts that
// the syncer reports the stall once the time returned by the closure has
// elapsed, and not before. It then asserts that the syncer still waits for the
// peer, and uses the resume closure, if any, to let the peer answer.
//
// NOTE: This must be run within a synctest bubble.
func testQueryStall(t *testing.T, batchSize int32,
	stall func(*queryStallHarness) (syncerState, time.Duration),
	resume func(*queryStallHarness)) {

	msgChan, syncer, chanSeries := newTestSyncer(
		lnwire.ShortChannelID{
			BlockHeight: latestKnownHeight,
		}, defaultEncoding, batchSize,
	)

	var numStalls atomic.Int32
	syncer.cfg.queryStallChanged = func() {
		if syncer.queryStalled() {
			numStalls.Add(1)
		}
	}

	syncer.Start()
	defer syncer.Stop()

	synctest.Wait()
	var query *lnwire.QueryChannelRange
	select {
	case msgs := <-msgChan:
		require.Len(t, msgs, 1)
		var ok bool
		query, ok = msgs[0].(*lnwire.QueryChannelRange)
		require.True(t, ok)

	default:
		require.FailNow(t, "expected channel range query")
	}
	require.Equal(t, waitingQueryRangeReply, syncer.syncState())

	h := &queryStallHarness{
		t:          t,
		syncer:     syncer,
		msgChan:    msgChan,
		chanSeries: chanSeries,
		query:      query,
	}
	stallState, remaining := stall(h)
	synctest.Wait()
	require.Equal(t, stallState, syncer.syncState())

	// The timeout runs from the last time the peer made progress, so no
	// stall may be reported just before it has elapsed.
	time.Sleep(remaining - time.Nanosecond)
	synctest.Wait()
	require.Zero(t, numStalls.Load())

	// Once it has, the stall is reported. The syncer doesn't give up on
	// the peer: it remains in the state it was waiting in, and sends
	// nothing to the peer.
	time.Sleep(time.Nanosecond)
	synctest.Wait()
	require.EqualValues(t, 1, numStalls.Load())
	require.True(t, syncer.queryStalled())
	require.Equal(t, stallState, syncer.syncState())
	h.assertNoQuery()

	// As long as the peer makes no progress, the stall isn't reported
	// again.
	time.Sleep(10 * queryReplyTimeout)
	synctest.Wait()
	require.EqualValues(t, 1, numStalls.Load())
	require.True(t, syncer.queryStalled())
	require.Equal(t, stallState, syncer.syncState())
	h.assertNoQuery()

	// If the peer answers after all, the sync goes on where it left off,
	// and the peer no longer counts as stalled.
	if resume != nil {
		resume(h)
		require.False(t, syncer.queryStalled())
	}
}

// TestGossipSyncerSupersededSync ensures that a syncer whose sync another peer
// was asked to take over waits for the reply to its pending query, but only
// sends the remaining queries of that sync if it is told to continue. If it
// isn't, the sync ends without the graph being marked as synced.
func TestGossipSyncerSupersededSync(t *testing.T) {
	t.Parallel()

	const batchSize = 2

	newChans := []lnwire.ShortChannelID{
		{BlockHeight: 1}, {BlockHeight: 2}, {BlockHeight: 3},
	}

	tests := []struct {
		name string

		// bestHeight determines how many channel range queries the
		// historical sync takes.
		bestHeight uint32

		// newChans are the channels which the peer announces in its
		// reply to the first channel range query.
		newChans []lnwire.ShortChannelID

		// action is what the syncer is told to do with its sync.
		action supersededSyncAction

		// asked is whether the syncer is expected to ask.
		asked bool
	}{
		{
			name:       "channels left to request",
			bestHeight: latestKnownHeight,
			newChans:   newChans,
			action:     abandonSync,
			asked:      true,
		},
		{
			name:       "channels left to request, resumed",
			bestHeight: latestKnownHeight,
			newChans:   newChans,
			action:     continueSync,
			asked:      true,
		},
		{
			name:       "channels left to request, restarted",
			bestHeight: latestKnownHeight,
			newChans:   newChans,
			action:     restartSync,
			asked:      true,
		},
		{
			name:       "blocks left to request",
			bestHeight: historicalChanRangeQueryBlocks + 1,
			action:     abandonSync,
			asked:      true,
		},
		{
			name:       "blocks left to request, resumed",
			bestHeight: historicalChanRangeQueryBlocks + 1,
			action:     continueSync,
			asked:      true,
		},
		{
			name:       "blocks left to request, restarted",
			bestHeight: historicalChanRangeQueryBlocks + 1,
			action:     restartSync,
			asked:      true,
		},
		{
			// The reply the syncer was waiting for completes the
			// sync, so there is nothing to decide.
			name:       "nothing left to request",
			bestHeight: latestKnownHeight,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				msgChan, syncer, chanSeries := newTestSyncer(
					lnwire.ShortChannelID{},
					defaultEncoding, batchSize,
				)
				syncer.genHistoricalChanRangeQuery = true
				syncer.cfg.bestHeight = func() uint32 {
					return test.bestHeight
				}

				// A passive syncer sends nothing to its peer
				// once its sync has ended.
				syncer.setSyncType(PassiveSync)

				var numSynced, numAsked atomic.Int32
				syncer.cfg.markGraphSynced = func() {
					numSynced.Add(1)
				}
				syncer.cfg.resumeSupersededSync = func(
					*GossipSyncer) supersededSyncAction {

					numAsked.Add(1)

					return test.action
				}

				syncer.Start()
				defer syncer.Stop()

				// assertRangeQuery asserts that the peer was
				// sent a channel range query.
				type rangeQuery = lnwire.QueryChannelRange
				assertRangeQuery := func() *rangeQuery {
					synctest.Wait()

					var msgs []lnwire.Message
					select {
					case msgs = <-msgChan:
					default:
					}
					require.Len(t, msgs, 1)

					query, ok := msgs[0].(*rangeQuery)
					require.True(t, ok)

					return query
				}

				h := &queryStallHarness{
					t:          t,
					syncer:     syncer,
					msgChan:    msgChan,
					chanSeries: chanSeries,
					query:      assertRangeQuery(),
				}
				require.Zero(t, h.query.FirstBlockHeight)

				// Another peer is asked to take over while we
				// wait for the reply, which then arrives.
				syncer.supersede()
				h.replyChannelRange(test.newChans)
				synctest.Wait()

				wantAsked := int32(0)
				if test.asked {
					wantAsked = 1
				}
				require.Equal(t, wantAsked, numAsked.Load())

				switch {
				// The sync is complete.
				case !test.asked:
					h.assertNoQuery()
					require.Equal(
						t, chansSynced,
						syncer.syncState(),
					)
					require.EqualValues(
						t, 1, numSynced.Load(),
					)

				// The sync has ended without completing.
				case test.action == abandonSync:
					h.assertNoQuery()
					require.Equal(
						t, chansSynced,
						syncer.syncState(),
					)
					require.Zero(t, numSynced.Load())

				// The sync starts over. The channels which the
				// peer announced before aren't requested, only
				// those that it announces now. The syncer
				// doesn't ask again.
				case test.action == restartSync:
					h.query = assertRangeQuery()
					require.Zero(
						t, h.query.FirstBlockHeight,
					)
					require.Zero(t, numSynced.Load())

					h.replyChannelRange(newChans[2:])
					h.assertQueryChunk(newChans[2:])
					require.EqualValues(
						t, 1, numAsked.Load(),
					)

				// The sync goes on with the channels the peer
				// announced. The syncer doesn't ask again.
				case len(test.newChans) > 0:
					h.assertQueryChunk(newChans[:batchSize])
					h.replyEnd()
					h.assertQueryChunk(newChans[batchSize:])
					h.replyEnd()
					require.EqualValues(
						t, 1, numSynced.Load(),
					)
					require.EqualValues(
						t, 1, numAsked.Load(),
					)

				// The sync goes on with the next blocks.
				default:
					query := assertRangeQuery()
					require.EqualValues(
						t,
						historicalChanRangeQueryBlocks,
						query.FirstBlockHeight,
					)
					require.Zero(t, numSynced.Load())
				}
			})
		})
	}
}

// TestGossipSyncerExpectsChannelsBeforeQuery ensures that a syncer expects the
// channels it requests from its peer by the time the query is handed to the
// peer, so that even the first channel of a reply is recognized as requested.
func TestGossipSyncerExpectsChannelsBeforeQuery(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		msgChan, syncer, chanSeries := newTestSyncer(
			lnwire.ShortChannelID{BlockHeight: latestKnownHeight},
			defaultEncoding, defaultChunkSize,
		)

		// The peer gives us the first requested channel the moment it
		// is handed our query.
		var expected atomic.Bool
		sendMsg := syncer.cfg.sendMsg
		syncer.cfg.sendMsg = func(ctx context.Context, sync bool,
			msgs ...lnwire.Message) error {

			for _, msg := range msgs {
				query, ok := msg.(*lnwire.QueryShortChanIDs)
				if !ok {
					continue
				}

				processed := syncer.noteChannelReceived(
					query.ShortChanIDs[0],
				)
				expected.Store(processed != nil)
			}

			return sendMsg(ctx, sync, msgs...)
		}

		syncer.Start()
		defer syncer.Stop()

		synctest.Wait()
		var msgs []lnwire.Message
		select {
		case msgs = <-msgChan:
		default:
		}
		require.Len(t, msgs, 1)
		query, ok := msgs[0].(*lnwire.QueryChannelRange)
		require.True(t, ok)

		h := &queryStallHarness{
			t:          t,
			syncer:     syncer,
			msgChan:    msgChan,
			chanSeries: chanSeries,
			query:      query,
		}
		newChans := []lnwire.ShortChannelID{{BlockHeight: 1}}
		h.replyChannelRange(newChans)
		h.assertQueryChunk(newChans)

		require.True(t, expected.Load())
	})
}
