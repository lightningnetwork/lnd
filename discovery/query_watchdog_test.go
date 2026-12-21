package discovery

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// processedFuncs holds the functions with which we report what became of the
// requested channels that a watchdog was given.
type processedFuncs map[lnwire.ShortChannelID]func(bool)

// watchdogHarness is a queryWatchdog along with the channels that we are
// processing on its behalf.
type watchdogHarness struct {
	*queryWatchdog

	processed processedFuncs
}

// channelReceived gives the channel to the watchdog, and returns true if the
// watchdog expects to be told what became of it.
func (h *watchdogHarness) channelReceived(scid lnwire.ShortChannelID) bool {
	processed := h.queryWatchdog.channelReceived(scid)
	if processed == nil {
		return false
	}
	h.processed[scid] = processed

	return true
}

// channelDone tells the watchdog what became of a channel it was given, if it
// expects to be told.
func (h *watchdogHarness) channelDone(scid lnwire.ShortChannelID,
	accepted bool) {

	processed, ok := h.processed[scid]
	if !ok {
		return
	}
	delete(h.processed, scid)

	processed(accepted)
}

// assertWatchdogExpiry asserts that the watchdog expires after exactly the
// given duration.
//
// NOTE: This must be run within a synctest bubble.
func assertWatchdogExpiry(t *testing.T, w *watchdogHarness,
	d time.Duration) {

	t.Helper()

	time.Sleep(d - time.Nanosecond)
	synctest.Wait()
	select {
	case <-w.expired():
		require.FailNow(t, "watchdog expired early")
	default:
	}

	time.Sleep(time.Nanosecond)
	synctest.Wait()
	select {
	case <-w.expired():
	default:
		require.FailNow(t, "watchdog didn't expire")
	}
}

// assertWatchdogPaused asserts that the watchdog doesn't expire, however long
// we wait.
//
// NOTE: This must be run within a synctest bubble.
func assertWatchdogPaused(t *testing.T, w *watchdogHarness) {
	t.Helper()

	time.Sleep(10 * time.Hour)
	synctest.Wait()
	select {
	case <-w.expired():
		require.FailNow(t, "watchdog expired while paused")
	default:
	}
}

// TestQueryWatchdog asserts that the watchdog only holds the time against the
// peer during which we wait for it, and not the time during which we process
// one of the channels that we requested from it.
func TestQueryWatchdog(t *testing.T) {
	t.Parallel()

	const (
		timeout = time.Minute
		elapsed = 20 * time.Second
	)

	chans := []lnwire.ShortChannelID{
		{BlockHeight: 1}, {BlockHeight: 2}, {BlockHeight: 3},
		{BlockHeight: 4},
	}

	tests := []struct {
		name string
		test func(t *testing.T, w *watchdogHarness)
	}{
		{
			// A channel which we didn't request doesn't pause the
			// watchdog, and isn't to be reported.
			name: "channel not requested",
			test: func(t *testing.T, w *watchdogHarness) {
				time.Sleep(elapsed)
				require.False(t, w.channelReceived(chans[3]))
				w.channelDone(chans[3], true)

				assertWatchdogExpiry(t, w, timeout-elapsed)
			},
		},
		{
			// While we process a requested channel, the watchdog
			// is paused. The peer has the full timeout again once
			// we've accepted the channel.
			name: "requested channel accepted",
			test: func(t *testing.T, w *watchdogHarness) {
				time.Sleep(elapsed)
				require.True(t, w.channelReceived(chans[0]))
				assertWatchdogPaused(t, w)

				w.channelDone(chans[0], true)
				assertWatchdogExpiry(t, w, timeout)
			},
		},
		{
			// A requested channel which we reject isn't progress.
			// Once we're done with it, the peer has what remained
			// of the timeout when it gave us the channel.
			name: "requested channel rejected",
			test: func(t *testing.T, w *watchdogHarness) {
				time.Sleep(elapsed)
				require.True(t, w.channelReceived(chans[0]))
				assertWatchdogPaused(t, w)

				w.channelDone(chans[0], false)
				assertWatchdogExpiry(t, w, timeout-elapsed)
			},
		},
		{
			// A rejected channel can be given to us again, and
			// counts if we accept it then.
			name: "requested channel rejected then accepted",
			test: func(t *testing.T, w *watchdogHarness) {
				require.True(t, w.channelReceived(chans[0]))
				w.channelDone(chans[0], false)

				time.Sleep(elapsed)
				require.True(t, w.channelReceived(chans[0]))
				w.channelDone(chans[0], true)

				assertWatchdogExpiry(t, w, timeout)
			},
		},
		{
			// An accepted channel only counts once.
			name: "requested channel accepted twice",
			test: func(t *testing.T, w *watchdogHarness) {
				require.True(t, w.channelReceived(chans[0]))
				w.channelDone(chans[0], true)

				time.Sleep(elapsed)
				require.False(t, w.channelReceived(chans[0]))

				assertWatchdogExpiry(t, w, timeout-elapsed)
			},
		},
		{
			// A channel which the peer gives us again while we
			// process it is only tracked once.
			name: "requested channel received twice",
			test: func(t *testing.T, w *watchdogHarness) {
				require.True(t, w.channelReceived(chans[0]))
				require.False(t, w.channelReceived(chans[0]))

				w.channelDone(chans[0], true)
				assertWatchdogExpiry(t, w, timeout)
			},
		},
		{
			// The watchdog remains paused until we've processed
			// all of the requested channels we were given. As one
			// of them was accepted, the peer has the full timeout
			// again, even though we rejected the last one.
			name: "several requested channels",
			test: func(t *testing.T, w *watchdogHarness) {
				time.Sleep(elapsed)
				require.True(t, w.channelReceived(chans[0]))
				require.True(t, w.channelReceived(chans[1]))
				require.True(t, w.channelReceived(chans[2]))

				w.channelDone(chans[1], false)
				assertWatchdogPaused(t, w)

				w.channelDone(chans[0], true)
				assertWatchdogPaused(t, w)

				w.channelDone(chans[2], false)
				assertWatchdogExpiry(t, w, timeout)
			},
		},
		{
			// The channels of an earlier query still count once
			// the next query was sent, which gives the peer the
			// full timeout but doesn't resume a paused watchdog.
			name: "next query sent while processing",
			test: func(t *testing.T, w *watchdogHarness) {
				time.Sleep(elapsed)
				require.True(t, w.channelReceived(chans[0]))

				w.arm(timeout, chans[3:])
				assertWatchdogPaused(t, w)

				w.channelDone(chans[0], false)
				assertWatchdogExpiry(t, w, timeout)

				require.True(t, w.channelReceived(chans[1]))
				require.True(t, w.channelReceived(chans[3]))
			},
		},
		{
			// An accepted reply to a channel range query gives the
			// peer the full timeout as well.
			name: "progress",
			test: func(t *testing.T, w *watchdogHarness) {
				time.Sleep(elapsed)
				w.progress()

				assertWatchdogExpiry(t, w, timeout)
			},
		},
		{
			// Once the watchdog has expired, it doesn't expire
			// again until the peer made progress. A rejected
			// channel isn't progress.
			name: "expired",
			test: func(t *testing.T, w *watchdogHarness) {
				assertWatchdogExpiry(t, w, timeout)
				require.True(t, w.markStalled())
				require.True(t, w.isStalled())

				require.True(t, w.channelReceived(chans[0]))
				w.channelDone(chans[0], false)
				require.True(t, w.isStalled())
				assertWatchdogPaused(t, w)

				require.True(t, w.channelReceived(chans[0]))
				w.channelDone(chans[0], true)
				require.False(t, w.isStalled())
				assertWatchdogExpiry(t, w, timeout)
			},
		},
		{
			// Once the watchdog has expired, it tells for how long
			// the peer has made no progress beyond the timeout. A
			// channel which we reject doesn't change that.
			name: "stalled for",
			test: func(t *testing.T, w *watchdogHarness) {
				_, stalled := w.stalledFor()
				require.False(t, stalled)

				assertWatchdogExpiry(t, w, timeout)
				_, stalled = w.stalledFor()
				require.False(t, stalled)

				require.True(t, w.markStalled())
				stalledFor, stalled := w.stalledFor()
				require.True(t, stalled)
				require.Zero(t, stalledFor)

				time.Sleep(elapsed)
				require.True(t, w.channelReceived(chans[0]))
				time.Sleep(elapsed)
				w.channelDone(chans[0], false)

				stalledFor, stalled = w.stalledFor()
				require.True(t, stalled)
				require.Equal(t, 2*elapsed, stalledFor)

				w.progress()
				_, stalled = w.stalledFor()
				require.False(t, stalled)
			},
		},
		{
			// The peer makes progress after the expiry was
			// received, but before it was recorded. The peer
			// hasn't stalled then.
			name: "progress upon expiry",
			test: func(t *testing.T, w *watchdogHarness) {
				assertWatchdogExpiry(t, w, timeout)
				w.progress()
				require.False(t, w.markStalled())
				require.False(t, w.isStalled())

				assertWatchdogExpiry(t, w, timeout)
				require.True(t, w.channelReceived(chans[0]))
				require.False(t, w.markStalled())
				require.False(t, w.isStalled())

				w.channelDone(chans[0], true)
				assertWatchdogExpiry(t, w, timeout)
				require.True(t, w.markStalled())
			},
		},
		{
			// If the peer gives us a requested channel right when
			// the watchdog expires, and we reject it, nothing
			// remains of the timeout, so the watchdog expires as
			// soon as we're done with the channel.
			name: "received upon expiry",
			test: func(t *testing.T, w *watchdogHarness) {
				time.Sleep(timeout)
				require.True(t, w.channelReceived(chans[0]))
				assertWatchdogPaused(t, w)

				w.channelDone(chans[0], false)
				synctest.Wait()
				select {
				case <-w.expired():
				default:
					require.FailNow(
						t, "watchdog didn't expire",
					)
				}
			},
		},
		{
			// We are still processing a channel when the sync
			// ends. The peer gives us the same channel again as
			// part of its next sync. What became of the first one
			// has no bearing on that sync.
			name: "channel of earlier sync processed late",
			test: func(t *testing.T, w *watchdogHarness) {
				earlier := w.queryWatchdog.channelReceived(
					chans[0],
				)
				require.NotNil(t, earlier)

				w.disarm()
				w.arm(timeout, chans[:1])

				time.Sleep(elapsed)
				require.True(t, w.channelReceived(chans[0]))

				earlier(true)
				require.False(t, w.hasDelivered())
				assertWatchdogPaused(t, w)

				w.channelDone(chans[0], false)
				assertWatchdogExpiry(t, w, timeout-elapsed)
			},
		},
		{
			// A disarmed watchdog doesn't expire, and forgets the
			// channels that were requested, including those that
			// we're still processing.
			name: "disarmed",
			test: func(t *testing.T, w *watchdogHarness) {
				require.False(t, w.hasDelivered())
				require.True(t, w.channelReceived(chans[2]))
				w.channelDone(chans[2], true)
				require.True(t, w.hasDelivered())

				require.True(t, w.channelReceived(chans[0]))
				w.disarm()
				require.False(t, w.hasDelivered())
				require.False(t, w.channelReceived(chans[1]))
				assertWatchdogPaused(t, w)

				w.arm(timeout, chans[3:])
				time.Sleep(elapsed)
				w.channelDone(chans[0], true)
				require.False(t, w.channelReceived(chans[1]))

				assertWatchdogExpiry(t, w, timeout-elapsed)
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				var w queryWatchdog
				require.Nil(t, w.expired())
				require.Nil(t, w.channelReceived(chans[0]))

				w.arm(timeout, chans[:3])
				defer w.disarm()

				test.test(t, &watchdogHarness{
					queryWatchdog: &w,
					processed:     make(processedFuncs),
				})
			})
		})
	}
}
