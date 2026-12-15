package peer

import (
	"bytes"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/msgmux"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// mockPeerStorageStore is an in-memory PeerStorageStore that records every
// write.
type mockPeerStorageStore struct {
	mu       sync.Mutex
	blobs    map[route.Vertex][]byte
	writes   [][]byte
	fetchErr error
}

func newMockPeerStorageStore() *mockPeerStorageStore {
	return &mockPeerStorageStore{
		blobs: make(map[route.Vertex][]byte),
	}
}

func (m *mockPeerStorageStore) StorePeerStorage(peer route.Vertex,
	blob []byte) error {

	m.mu.Lock()
	defer m.mu.Unlock()

	m.blobs[peer] = bytes.Clone(blob)
	m.writes = append(m.writes, bytes.Clone(blob))

	return nil
}

func (m *mockPeerStorageStore) FetchPeerStorage(
	peer route.Vertex) ([]byte, error) {

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.fetchErr != nil {
		return nil, m.fetchErr
	}

	blob, ok := m.blobs[peer]
	if !ok {
		return nil, channeldb.ErrNoPeerStorage
	}

	return bytes.Clone(blob), nil
}

func (m *mockPeerStorageStore) setFetchErr(err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.fetchErr = err
}

func (m *mockPeerStorageStore) writeLog() [][]byte {
	m.mu.Lock()
	defer m.mu.Unlock()

	return append([][]byte(nil), m.writes...)
}

// TestPeerStorageWriterRateLimit checks that the first blob is written right
// away, later blobs wait for the interval, only the newest waiting blob is
// written, and stop writes a blob that is still waiting.
func TestPeerStorageWriterRateLimit(t *testing.T) {
	t.Parallel()

	const interval = 200 * time.Millisecond

	store := newMockPeerStorageStore()
	peer := route.Vertex{1}
	w := newPeerStorageWriter(store, peer, interval, func(err error) {
		t.Errorf("unexpected write error: %v", err)
	})

	require.NoError(t, w.update([]byte{1}))
	require.Equal(t, [][]byte{{1}}, store.writeLog())

	// Both updates arrive inside the interval. Only the second one may
	// reach the store, and only once the interval is over.
	require.NoError(t, w.update([]byte{2}))
	require.NoError(t, w.update([]byte{3}))
	require.Len(t, store.writeLog(), 1)

	require.Eventually(t, func() bool {
		return len(store.writeLog()) == 2
	}, 5*interval, 10*time.Millisecond)
	require.Equal(t, [][]byte{{1}, {3}}, store.writeLog())

	// A blob that is still waiting when the peer goes away is written by
	// stop, and nothing is written after that.
	require.NoError(t, w.update([]byte{4}))
	require.NoError(t, w.stop())
	require.Equal(t, [][]byte{{1}, {3}, {4}}, store.writeLog())

	require.NoError(t, w.update([]byte{5}))
	time.Sleep(2 * interval)
	require.Equal(t, [][]byte{{1}, {3}, {4}}, store.writeLog())
}

// TestPeerStorageWriterKeepsOwnCopy makes sure a waiting blob doesn't change
// if the caller reuses its buffer.
func TestPeerStorageWriterKeepsOwnCopy(t *testing.T) {
	t.Parallel()

	store := newMockPeerStorageStore()
	w := newPeerStorageWriter(store, route.Vertex{1}, time.Hour, nil)

	require.NoError(t, w.update([]byte{1}))

	buf := []byte{2}
	require.NoError(t, w.update(buf))
	buf[0] = 9

	require.NoError(t, w.stop())
	require.Equal(t, [][]byte{{1}, {2}}, store.writeLog())
}

// storageTestPeer is a test peer whose read loop runs on its own, without
// the rest of the peer being started.
type storageTestPeer struct {
	t      *testing.T
	params *peerTestCtx
	peer   *Brontide
}

// newStorageTestPeer creates a test peer. If store is not nil the peer offers
// peer storage, with the given write interval.
func newStorageTestPeer(t *testing.T, store PeerStorageStore,
	interval time.Duration) *storageTestPeer {

	params := createTestPeer(t)
	peer := params.peer
	peer.remoteFeatures = lnwire.EmptyFeatureVector()

	if store != nil {
		peer.cfg.PeerStorage = store
		peer.storageWriter = newPeerStorageWriter(
			store, route.Vertex(peer.cfg.PubKeyBytes), interval,
			func(err error) {
				t.Errorf("unexpected write error: %v", err)
			},
		)
	}

	// The router doesn't claim any message, so every one of them reaches
	// the peer's own message switch.
	router := &mockMsgRouter{}
	router.On("RouteMsg", mock.Anything).Return(errors.New("unhandled"))
	peer.msgRouter = fn.Some[msgmux.Router](router)
	peer.globalMsgRouter = true

	return &storageTestPeer{t: t, params: params, peer: peer}
}

// addOpenChannel gives the peer an open channel.
func (s *storageTestPeer) addOpenChannel() {
	s.peer.activeChannels.Store(
		lnwire.ChannelID{1}, &lnwallet.LightningChannel{},
	)
}

// startReading launches the read loop and stops it at the end of the test.
func (s *storageTestPeer) startReading() {
	s.peer.cg.WgAdd(1)
	go s.peer.readHandler()

	s.t.Cleanup(func() {
		close(s.params.mockConn.readMessages)
	})
}

// send writes a message to the peer as if the remote node sent it.
func (s *storageTestPeer) send(msg lnwire.Message) {
	s.t.Helper()

	var b bytes.Buffer
	_, err := lnwire.WriteMessage(&b, msg, 0)
	require.NoError(s.t, err)

	select {
	case s.params.mockConn.readMessages <- b.Bytes():
	case <-s.peer.cg.Done():
		s.t.Fatal("peer disconnected")
	case <-time.After(timeout):
		s.t.Fatal("timeout sending message to peer")
	}
}

// sync waits until the read loop has handled every message sent before it.
// A ping in the no-reply range is handled without any write, so once its
// payload is recorded all earlier messages are done.
func (s *storageTestPeer) sync(payload byte) {
	s.t.Helper()

	padding := []byte{0xff, payload}
	s.send(&lnwire.Ping{
		NumPongBytes: lnwire.MaxPongBytes + 1,
		PaddingBytes: padding,
	})

	require.Eventually(s.t, func() bool {
		return bytes.Equal(s.peer.LastRemotePingPayload(), padding)
	}, timeout, 10*time.Millisecond)
}

// TestPeerStorageDisabled makes sure a node that doesn't offer peer storage
// drops both messages without an error and stays connected.
func TestPeerStorageDisabled(t *testing.T) {
	t.Parallel()

	// Errors are only kept for peers we have a channel with, so the peer
	// gets one. Otherwise an unknown message error would not be visible.
	p := newStorageTestPeer(t, nil, 0)
	p.addOpenChannel()
	p.startReading()

	p.send(&lnwire.PeerStorage{Blob: []byte{1, 2, 3}})
	p.send(&lnwire.PeerStorageRetrieval{Blob: []byte{4, 5, 6}})
	p.sync(1)

	require.Zero(t, atomic.LoadInt32(&p.peer.disconnect))
	require.Empty(t, p.peer.ErrorBuffer().List())

	err := p.peer.maybeSendPeerStorageRetrieval()
	require.NoError(t, err)
	require.Empty(t, p.params.mockConn.writtenMessages)
}

// TestPeerStorageStoresBlob makes sure we store the blob of a peer we have an
// open channel with, and keep only the newest one.
func TestPeerStorageStoresBlob(t *testing.T) {
	t.Parallel()

	store := newMockPeerStorageStore()
	p := newStorageTestPeer(t, store, 0)
	p.addOpenChannel()
	p.startReading()

	p.send(&lnwire.PeerStorage{Blob: []byte{1, 2, 3}})
	p.send(&lnwire.PeerStorage{Blob: []byte{4, 5}})
	p.sync(1)

	blob, err := store.FetchPeerStorage(route.Vertex(p.peer.PubKey()))
	require.NoError(t, err)
	require.Equal(t, []byte{4, 5}, blob)

	require.Zero(t, atomic.LoadInt32(&p.peer.disconnect))
	require.Empty(t, p.peer.ErrorBuffer().List())
}

// TestPeerStorageNeedsChannel makes sure we don't store the blob of a peer
// without a channel, but do once a channel is pending.
func TestPeerStorageNeedsChannel(t *testing.T) {
	t.Parallel()

	store := newMockPeerStorageStore()
	p := newStorageTestPeer(t, store, 0)
	p.startReading()

	p.send(&lnwire.PeerStorage{Blob: []byte{1, 2, 3}})
	p.sync(1)
	require.Empty(t, store.writeLog())

	// A pending channel is kept as a nil channel.
	p.peer.activeChannels.Store(lnwire.ChannelID{2}, nil)
	p.send(&lnwire.PeerStorage{Blob: []byte{4}})
	p.sync(2)
	require.Equal(t, [][]byte{{4}}, store.writeLog())
}

// TestPeerStorageFlushOnDisconnect makes sure a blob that is waiting for the
// rate limit is written when the read loop exits.
func TestPeerStorageFlushOnDisconnect(t *testing.T) {
	t.Parallel()

	store := newMockPeerStorageStore()
	p := newStorageTestPeer(t, store, time.Hour)
	p.addOpenChannel()

	p.peer.cg.WgAdd(1)
	go p.peer.readHandler()

	p.send(&lnwire.PeerStorage{Blob: []byte{1}})
	p.send(&lnwire.PeerStorage{Blob: []byte{2}})
	p.sync(1)
	require.Equal(t, [][]byte{{1}}, store.writeLog())

	// Closing the connection ends the read loop.
	close(p.params.mockConn.readMessages)

	require.Eventually(t, func() bool {
		return len(store.writeLog()) == 2
	}, timeout, 10*time.Millisecond)
	require.Equal(t, [][]byte{{1}, {2}}, store.writeLog())
}

// TestPeerStorageRetrieval makes sure the stored blob is sent back to the peer
// and that a missing or unreadable blob doesn't fail the connection.
func TestPeerStorageRetrieval(t *testing.T) {
	t.Parallel()

	store := newMockPeerStorageStore()
	p := newStorageTestPeer(t, store, 0)

	// Nothing is stored yet, so nothing is sent.
	require.NoError(t, p.peer.maybeSendPeerStorageRetrieval())
	require.Empty(t, p.params.mockConn.writtenMessages)

	store.setFetchErr(errors.New("db down"))
	require.NoError(t, p.peer.maybeSendPeerStorageRetrieval())
	require.Empty(t, p.params.mockConn.writtenMessages)
	store.setFetchErr(nil)

	blob := []byte{7, 8, 9}
	peerKey := route.Vertex(p.peer.PubKey())
	require.NoError(t, store.StorePeerStorage(peerKey, blob))
	require.NoError(t, p.peer.maybeSendPeerStorageRetrieval())

	rawMsg, err := fn.RecvOrTimeout(
		p.params.mockConn.writtenMessages, timeout,
	)
	require.NoError(t, err)

	msg, err := lnwire.ReadMessage(bytes.NewReader(rawMsg), 0)
	require.NoError(t, err)
	require.Equal(t, &lnwire.PeerStorageRetrieval{Blob: blob}, msg)
}

// TestPeerStorageCustomOverride makes sure an operator who handles these
// messages through the custom message API keeps receiving them while lnd's
// own peer storage is off.
//
// NOTE: The custom overrides are global, so this test must not run in
// parallel with other tests.
func TestPeerStorageCustomOverride(t *testing.T) {
	require.NoError(t, lnwire.SetCustomOverrides([]uint16{
		uint16(lnwire.MsgPeerStorage),
		uint16(lnwire.MsgPeerStorageRetrieval),
	}))
	t.Cleanup(func() {
		require.NoError(t, lnwire.SetCustomOverrides(nil))
	})

	p := newStorageTestPeer(t, nil, 0)
	p.startReading()

	testCases := []struct {
		msg      lnwire.Message
		wireData []byte
	}{
		{
			msg:      &lnwire.PeerStorage{Blob: []byte{1, 2}},
			wireData: []byte{0x00, 0x02, 0x01, 0x02},
		},
		{
			msg:      &lnwire.PeerStorageRetrieval{Blob: []byte{3}},
			wireData: []byte{0x00, 0x01, 0x03},
		},
	}

	for _, tc := range testCases {
		p.send(tc.msg)

		custom, err := fn.RecvOrTimeout(p.params.customChan, timeout)
		require.NoError(t, err)
		require.Equal(t, tc.msg.MsgType(), custom.msg.Type)
		require.Equal(t, tc.wireData, custom.msg.Data)
	}
}
