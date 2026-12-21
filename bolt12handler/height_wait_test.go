package bolt12handler

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/bolt12handler/envelope"
	"github.com/stretchr/testify/require"
)

// errHeightUnknown is the error of a best height source before the first
// block notification.
var errHeightUnknown = errors.New("best block height not yet known")

// lateHeight is a best height source that knows no height until set is
// called. It counts the calls.
type lateHeight struct {
	height atomic.Uint32
	calls  atomic.Int32
}

// set makes the source give height.
func (l *lateHeight) set(height uint32) {
	l.height.Store(height)
}

// bestHeight returns the height once it is set.
func (l *lateHeight) bestHeight() (uint32, error) {
	l.calls.Add(1)

	height := l.height.Load()
	if height == 0 {
		return 0, errHeightUnknown
	}

	return height, nil
}

// newLateHeightSetup returns a request setup whose handler gets its best block
// height from a lateHeight that polls every millisecond.
func newLateHeightSetup(t *testing.T) (*requestSetup, *lateHeight) {
	t.Helper()

	r := newRequestSetup(t, false)
	late := &lateHeight{}
	r.handler.bestHeight = late.bestHeight
	r.handler.heightPoll = time.Millisecond

	return r, late
}

// handleAsync passes the request to the handler in a goroutine and returns the
// channel of its result.
func (r *requestSetup) handleAsync(ctx context.Context) <-chan error {
	result := make(chan error, 1)
	go func() {
		result <- r.handler.HandleInvoiceRequest(
			ctx, r.invreq, r.replyPath, r.pathKey, nil,
		)
	}()

	return result
}

// waitPolled waits until the request has asked for the height at least twice,
// so it waits in waitBestHeight.
func waitPolled(t *testing.T, late *lateHeight) {
	t.Helper()

	require.Eventually(t, func() bool {
		return late.calls.Load() >= 2
	}, 5*time.Second, time.Millisecond)
}

// TestHandleInvoiceRequestWaitsForHeight verifies that a request that arrives
// before the best block height is known waits for it and is answered with an
// invoice that records the height, instead of being dropped.
func TestHandleInvoiceRequestWaitsForHeight(t *testing.T) {
	t.Parallel()

	r, late := newLateHeightSetup(t)
	result := r.handleAsync(t.Context())

	waitPolled(t, late)
	select {
	case err := <-result:
		t.Fatalf("request returned before the height: %v", err)

	default:
	}

	late.set(812_345)

	select {
	case err := <-result:
		require.NoError(t, err)

	case <-time.After(5 * time.Second):
		t.Fatal("request not answered after the height arrived")
	}

	require.Len(t, r.replier.replies, 1)
	require.Empty(t, r.replier.errorPayloads)

	builder, ok := r.handler.paymentPathBuilder.(*fakePathBuilder)
	require.True(t, ok)
	data, err := envelope.Decode(builder.gotEnvelope)
	require.NoError(t, err)
	require.EqualValues(t, 812_345, data.CreatedHeight)
}

// TestHandleInvoiceRequestHeightStop verifies that a request that waits for
// the best block height does not keep Stop waiting: Stop ends the wait, and the
// request gets no invoice.
func TestHandleInvoiceRequestHeightStop(t *testing.T) {
	t.Parallel()

	r, late := newLateHeightSetup(t)

	result := make(chan error, 1)
	started := r.handler.gm.Go(t.Context(), func(ctx context.Context) {
		result <- r.handler.HandleInvoiceRequest(
			ctx, r.invreq, r.replyPath, r.pathKey, nil,
		)
	})
	require.True(t, started)
	waitPolled(t, late)

	stopped := make(chan struct{})
	go func() {
		r.handler.Stop()
		close(stopped)
	}()

	select {
	case <-stopped:

	case <-time.After(5 * time.Second):
		t.Fatal("Stop waits for a request that waits for the height")
	}

	require.ErrorIs(t, <-result, context.Canceled)
	require.Empty(t, r.replier.replies)
}

// TestHandleInvoiceRequestHeightTimeout verifies that a request does not wait
// for the best block height longer than heightWait.
func TestHandleInvoiceRequestHeightTimeout(t *testing.T) {
	t.Parallel()

	r, _ := newLateHeightSetup(t)
	r.handler.heightWait = 20 * time.Millisecond

	select {
	case err := <-r.handleAsync(t.Context()):
		require.ErrorIs(t, err, errHeightUnknown)
		require.ErrorContains(t, err, "still unknown")

	case <-time.After(5 * time.Second):
		t.Fatal("request waits past heightWait")
	}

	require.Empty(t, r.replier.replies)
}

// TestHandleInvoiceRequestKnownHeight verifies that a request does not wait
// when the best block height is known.
func TestHandleInvoiceRequestKnownHeight(t *testing.T) {
	t.Parallel()

	r, late := newLateHeightSetup(t)
	late.set(1)
	r.handler.heightPoll = time.Hour

	require.NoError(t, r.handle(t, nil))
	require.Len(t, r.replier.replies, 1)
	require.EqualValues(t, 1, late.calls.Load())
}
