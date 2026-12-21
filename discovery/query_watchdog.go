package discovery

import (
	"sync"
	"time"

	"github.com/lightningnetwork/lnd/lnwire"
)

// queryWatchdog detects that the remote peer stopped making progress on the
// queries of a sync. It expires once the peer has made no progress for the
// timeout it was armed with.
//
// For a QueryChannelRange, each reply of the peer that we accept is progress.
// For a QueryShortChanIDs, progress is each of the requested channels that the
// peer gives us and that we don't reject. A channel only counts once, and only
// if we requested it, so a peer can't delay the expiry with messages we have
// no use for.
//
// The time we take to process a requested channel isn't held against the
// peer: the watchdog is paused for as long as we hold a requested channel that
// we have yet to accept or reject. If we are slow to validate channels, we
// would otherwise mistake a peer which sent us all we asked for, for one which
// stopped answering. It also means that the watchdog doesn't expire if we
// never finish processing such a channel, in which case no other peer could
// give it to us either.
//
// A peer signals the end of its reply to a QueryShortChanIDs once it has sent
// us the channels, at which point we may still be processing them. The
// channels requested by the earlier queries of a sync therefore keep counting
// while we wait on a later one.
//
// The zero value is a disarmed watchdog.
type queryWatchdog struct {
	mu sync.Mutex

	// timer expires once the peer has made no progress for the timeout.
	// It is created the first time the watchdog is armed.
	timer *time.Timer

	// timeout is how long the peer may go without making progress.
	timeout time.Duration

	// armed is true from the first query of a sync until the watchdog is
	// disarmed.
	armed bool

	// stalled is true if the watchdog expired and the peer has made no
	// progress since.
	stalled bool

	// deadline is when the timer expires. It is only meaningful while the
	// timer is running.
	deadline time.Time

	// remaining is what was left of the timeout when the watchdog was
	// paused. It is only meaningful while the watchdog is paused.
	remaining time.Duration

	// requested holds the channels that we requested with the queries of
	// the sync and that the peer has yet to be credited for.
	requested map[lnwire.ShortChannelID]struct{}

	// processing holds the requested channels that the peer gave us and
	// that we have yet to accept or reject, along with the ID under which
	// we expect to be told the outcome. The watchdog is paused while there
	// are any.
	processing map[lnwire.ShortChannelID]uint64

	// lastID is the ID given to the channel that was last added to
	// processing.
	lastID uint64

	// delivered is true if the peer has answered one of the
	// QueryShortChanIDs of the sync, in full or in part.
	delivered bool
}

// arm gives the peer the full timeout to make progress on a query that was
// just sent to it. For a QueryShortChanIDs, chans are the channels it
// requests. They are tracked in addition to the channels of earlier queries,
// until the watchdog is disarmed.
func (w *queryWatchdog) arm(timeout time.Duration,
	chans []lnwire.ShortChannelID) {

	w.mu.Lock()
	defer w.mu.Unlock()

	if w.timer == nil {
		w.timer = time.NewTimer(timeout)
		w.timer.Stop()
	}
	if w.requested == nil {
		w.requested = make(map[lnwire.ShortChannelID]struct{})
		w.processing = make(map[lnwire.ShortChannelID]uint64)
	}

	w.armed = true
	w.timeout = timeout

	for _, scid := range chans {
		w.requested[scid] = struct{}{}
	}

	w.restart()
}

// progress gives the peer the full timeout again, as it made progress on the
// query we are waiting on.
func (w *queryWatchdog) progress() {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.armed {
		return
	}

	w.restart()
}

// chanQueryAnswered gives the peer the full timeout again, as it signalled
// that it completed its reply to our QueryShortChanIDs.
func (w *queryWatchdog) chanQueryAnswered() {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.armed {
		return
	}

	w.delivered = true
	w.restart()
}

// channelReceived is called when the peer gave us a channel which we are about
// to process. If we requested that channel, the watchdog is paused, and a
// function is returned which must be called once the channel was processed,
// with whether we accepted it. Otherwise, nil is returned.
func (w *queryWatchdog) channelReceived(
	scid lnwire.ShortChannelID) func(accepted bool) {

	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.armed {
		return nil
	}

	if _, ok := w.requested[scid]; !ok {
		return nil
	}

	// The peer may send us a channel again while we're still processing
	// it. Only the first one is tracked.
	if _, ok := w.processing[scid]; ok {
		return nil
	}

	// With the first channel to be processed, the watchdog is paused. If
	// it has expired already without the expiry having been received yet,
	// nothing remains of the timeout, and it expires once it is resumed.
	if len(w.processing) == 0 && !w.stalled {
		w.remaining = max(time.Until(w.deadline), 0)
		w.timer.Stop()
	}

	w.lastID++
	id := w.lastID
	w.processing[scid] = id

	return func(accepted bool) {
		w.channelProcessed(scid, id, accepted)
	}
}

// channelProcessed is called when we are done processing a requested channel.
// If we didn't reject the channel, the peer made progress. Either way, the
// watchdog is no longer paused on behalf of this channel.
func (w *queryWatchdog) channelProcessed(scid lnwire.ShortChannelID,
	id uint64, accepted bool) {

	w.mu.Lock()
	defer w.mu.Unlock()

	// The sync may have ended while we were processing the channel, and
	// the peer may have given us the channel again as part of a later one.
	if w.processing[scid] != id {
		return
	}
	delete(w.processing, scid)

	if accepted {
		delete(w.requested, scid)
		w.delivered = true
		w.restart()

		return
	}

	// The peer isn't credited for a channel that we rejected, so it only
	// has what remained of the timeout when the watchdog was paused.
	if len(w.processing) == 0 && !w.stalled {
		w.run(w.remaining)
	}
}

// run lets the watchdog expire after the given duration.
//
// NOTE: The mutex must be held.
func (w *queryWatchdog) run(d time.Duration) {
	// The deadline is taken first, so that the timer can't expire before
	// it.
	w.deadline = time.Now().Add(d)
	w.timer.Reset(d)
}

// restart gives the peer the full timeout again. The timer only runs once
// there are no channels left to process.
//
// NOTE: The mutex must be held.
func (w *queryWatchdog) restart() {
	w.stalled = false

	if len(w.processing) > 0 {
		w.remaining = w.timeout
		w.timer.Stop()

		return
	}

	w.run(w.timeout)
}

// disarm stops the watchdog and forgets the requested channels, as the sync
// has ended.
func (w *queryWatchdog) disarm() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.armed = false
	w.stalled = false
	w.delivered = false
	clear(w.requested)
	clear(w.processing)

	if w.timer != nil {
		w.timer.Stop()
	}
}

// markStalled records that the watchdog expired, and returns true if it did.
// It is called by the receiver of the expiry. The watchdog doesn't expire
// again until the peer has made progress.
//
// The peer may have made progress, or given us a channel to process, right
// after the expiry was received. The peer hasn't stalled then.
func (w *queryWatchdog) markStalled() bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.stalled = w.armed && len(w.processing) == 0 &&
		!time.Now().Before(w.deadline)

	return w.stalled
}

// isStalled returns true if the watchdog expired and the peer has made no
// progress since.
func (w *queryWatchdog) isStalled() bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.stalled
}

// stalledFor returns how long ago the watchdog expired, if the peer has made
// no progress since.
func (w *queryWatchdog) stalledFor() (time.Duration, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()

	if !w.stalled {
		return 0, false
	}

	return time.Since(w.deadline), true
}

// hasDelivered returns true if the peer has given us one of the channels we
// requested as part of the sync, or signalled that it completed its reply to
// one of our QueryShortChanIDs.
func (w *queryWatchdog) hasDelivered() bool {
	w.mu.Lock()
	defer w.mu.Unlock()

	return w.delivered
}

// expired returns the channel on which the watchdog signals that the peer has
// made no progress for the timeout. It is nil until the watchdog is armed for
// the first time.
func (w *queryWatchdog) expired() <-chan time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.timer == nil {
		return nil
	}

	return w.timer.C
}
