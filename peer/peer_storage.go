package peer

import (
	"bytes"
	"errors"
	"sync"
	"time"

	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/routing/route"
)

// peerStorageWriteInterval is the shortest time between two writes of a
// peer's blob to disk. BOLT 1 lets us limit a peer to one update per minute,
// so a peer can't make us start a write transaction for every message it
// sends.
const peerStorageWriteInterval = time.Minute

// PeerStorageStore persists the blobs our peers ask us to keep for them with
// the peer_storage message.
type PeerStorageStore interface {
	// StorePeerStorage replaces the blob we keep for the peer.
	StorePeerStorage(peer route.Vertex, blob []byte) error

	// FetchPeerStorage returns the blob we keep for the peer. It returns
	// channeldb.ErrNoPeerStorage if we don't hold one.
	FetchPeerStorage(peer route.Vertex) ([]byte, error)
}

// peerStorageWriter writes the blobs of a single peer to the store, at most
// once per interval. A blob that arrives sooner is held in memory and written
// when the interval has passed, replacing any blob that was still waiting, so
// only the latest blob is ever written.
type peerStorageWriter struct {
	store    PeerStorageStore
	peer     route.Vertex
	interval time.Duration

	// logErr reports a failed write that happened on the timer, where
	// there is no caller to return the error to.
	logErr func(error)

	mu        sync.Mutex
	lastWrite time.Time
	pending   []byte
	timer     *time.Timer
	stopped   bool
}

// newPeerStorageWriter returns a writer that stores the blobs of the given
// peer.
func newPeerStorageWriter(store PeerStorageStore, peer route.Vertex,
	interval time.Duration, logErr func(error)) *peerStorageWriter {

	return &peerStorageWriter{
		store:    store,
		peer:     peer,
		interval: interval,
		logErr:   logErr,
	}
}

// update stores the blob right away if the last write is at least one interval
// old. Otherwise the blob waits until the interval has passed.
func (w *peerStorageWriter) update(blob []byte) error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.stopped {
		return nil
	}

	// A blob already waiting means a write is scheduled. The new blob
	// takes its place.
	if w.timer != nil {
		w.pending = bytes.Clone(blob)
		return nil
	}

	wait := w.interval - time.Since(w.lastWrite)
	if w.lastWrite.IsZero() || wait <= 0 {
		return w.writeLocked(blob)
	}

	w.pending = bytes.Clone(blob)
	w.timer = time.AfterFunc(wait, w.flushPending)

	return nil
}

// flushPending writes the blob that is waiting, if any.
func (w *peerStorageWriter) flushPending() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.timer = nil

	if w.pending == nil {
		return
	}

	blob := w.pending
	w.pending = nil

	if err := w.writeLocked(blob); err != nil {
		w.logErr(err)
	}
}

// stop writes any blob that is still waiting, so the latest blob isn't lost
// when the peer disconnects, and ignores all later updates.
func (w *peerStorageWriter) stop() error {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.stopped {
		return nil
	}
	w.stopped = true

	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}

	if w.pending == nil {
		return nil
	}

	blob := w.pending
	w.pending = nil

	return w.writeLocked(blob)
}

// writeLocked stores the blob and records the time of the write. The caller
// must hold the mutex.
func (w *peerStorageWriter) writeLocked(blob []byte) error {
	w.lastWrite = time.Now()

	return w.store.StorePeerStorage(w.peer, blob)
}

// handlePeerStorage stores the blob the peer sent us, if we offer peer storage
// and have a channel with the peer.
func (p *Brontide) handlePeerStorage(msg *lnwire.PeerStorage) {
	if p.storageWriter == nil {
		p.forwardPeerStorageAsCustom(msg)
		return
	}

	// BOLT 1 only requires us to keep the blob of a peer we have a channel
	// with. Keeping it for anyone else would let any peer use our disk for
	// free, so we don't.
	if !p.hasAnyChannel() {
		p.log.Debugf("Ignoring peer_storage from peer without a " +
			"channel")

		return
	}

	if err := p.storageWriter.update(msg.Blob); err != nil {
		p.log.Errorf("Unable to store peer storage blob: %v", err)
	}
}

// hasAnyChannel returns true if we have a channel with the peer, including one
// that is still waiting for its funding transaction to confirm. Peers send
// their backup when a channel is created, which can be well before it is
// confirmed, so leaving pending channels out would drop that backup.
func (p *Brontide) hasAnyChannel() bool {
	var found bool
	p.activeChannels.Range(func(lnwire.ChannelID,
		*lnwallet.LightningChannel) bool {

		found = true

		return false
	})

	return found
}

// maybeSendPeerStorageRetrieval sends the peer the last blob it asked us to
// keep, if we offer peer storage and hold one.
func (p *Brontide) maybeSendPeerStorageRetrieval() error {
	if p.cfg.PeerStorage == nil {
		return nil
	}

	blob, err := p.cfg.PeerStorage.FetchPeerStorage(
		route.Vertex(p.cfg.PubKeyBytes),
	)
	switch {
	case errors.Is(err, channeldb.ErrNoPeerStorage):
		return nil

	// The blob is a courtesy to the peer, so failing to read it is no
	// reason to refuse the connection.
	case err != nil:
		p.log.Errorf("Unable to fetch peer storage blob: %v", err)
		return nil
	}

	p.log.Debugf("Sending peer_storage_retrieval with %d byte blob",
		len(blob))

	return p.writeMessage(&lnwire.PeerStorageRetrieval{Blob: blob})
}

// stopPeerStorageWriter writes any blob that is still waiting for the rate
// limit, so the peer's latest blob survives the disconnect.
func (p *Brontide) stopPeerStorageWriter() {
	if p.storageWriter == nil {
		return
	}

	if err := p.storageWriter.stop(); err != nil {
		p.log.Errorf("Unable to store peer storage blob: %v", err)
	}
}

// forwardPeerStorageAsCustom hands a peer storage message to the custom message
// handler if the operator listed its type in protocol.custom-message. Before
// lnd knew these messages that was the only way to handle them, so this keeps
// such setups working while lnd's own peer storage is off. Without the
// override the message is dropped.
func (p *Brontide) forwardPeerStorageAsCustom(msg lnwire.Message) {
	if !lnwire.IsCustomOverride(msg.MsgType()) {
		p.log.Debugf("Ignoring %v, peer storage is off", msg.MsgType())
		return
	}

	var b bytes.Buffer
	if err := msg.Encode(&b, 0); err != nil {
		p.log.Errorf("Unable to encode %v: %v", msg.MsgType(), err)
		return
	}

	custom := &lnwire.Custom{
		Type: msg.MsgType(),
		Data: b.Bytes(),
	}
	if err := p.handleCustomMessage(custom); err != nil {
		p.storeError(err)
		p.log.Errorf("%v", err)
	}
}
