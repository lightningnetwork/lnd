//go:build kvdb_etcd
// +build kvdb_etcd

package etcd

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestCommitQueue tests that non-conflicting transactions commit concurrently,
// while conflicting transactions are queued up.
func TestCommitQueue(t *testing.T) {
	// The duration of each commit.
	const commitDuration = time.Millisecond * 500
	const numCommits = 5

	var wg sync.WaitGroup
	commits := make([]string, numCommits)
	idx := int32(-1)

	commit := func(tag string, sleep bool) func() {
		return func() {
			defer wg.Done()

			// Update our log of commit order. Avoid blocking
			// by preallocating the commit log and increasing
			// the log index atomically.
			if sleep {
				time.Sleep(commitDuration)
			}

			i := atomic.AddInt32(&idx, 1)
			commits[i] = tag
		}
	}

	ctx := t.Context()
	ctx, cancel := context.WithCancel(ctx)
	q := NewCommitQueue(ctx)
	defer q.Stop()
	defer cancel()

	wg.Add(numCommits)
	t1 := time.Now()

	// Tx1 (long): reads: key1, key2, writes: key3, conflict: none
	q.Add(
		commit("free", true),
		[]string{"key1", "key2"},
		[]string{"key3"},
	)
	// Tx2: reads: key1, key2, writes: key3, conflict: Tx1
	q.Add(
		commit("blocked1", false),
		[]string{"key1", "key2"},
		[]string{"key3"},
	)
	// Tx3 (long): reads: key1, writes: key4, conflict: none
	q.Add(
		commit("free", true),
		[]string{"key1", "key2"},
		[]string{"key4"},
	)
	// Tx4 (long): reads: key1, writes: none, conflict: none
	q.Add(
		commit("free", true),
		[]string{"key1", "key2"},
		[]string{},
	)
	// Tx4: reads: key2, writes: key4 conflict: Tx3
	q.Add(
		commit("blocked2", false),
		[]string{"key2"},
		[]string{"key4"},
	)

	// Wait for all commits.
	wg.Wait()
	t2 := time.Now()

	// Expected total execution time: delta.
	// 2 * commitDuration <= delta < 3 * commitDuration
	delta := t2.Sub(t1)
	require.LessOrEqual(t, int64(commitDuration*2), int64(delta))
	require.Greater(t, int64(commitDuration*3), int64(delta))

	// Expect that the non-conflicting "free" transactions are executed
	// before the blocking ones, and the blocking ones are executed in
	// the order of addition.
	require.Equal(t,
		[]string{"free", "blocked1", "free", "free", "blocked2"},
		commits,
	)
}

// TestCommitQueueStopImmediateSuccess verifies that Stop never deadlocks when
// racing with mainLoop startup or draining after enqueued work.
func TestCommitQueueStopImmediateSuccess(t *testing.T) {
	t.Parallel()

	t.Run("immediate cancel and stop", func(t *testing.T) {
		t.Parallel()

		// Arrange: Construct a commitQueue over a cancellable context
		// so mainLoop startup races with shutdown.
		for range 200 {
			ctx, cancel := context.WithCancel(t.Context())
			q := NewCommitQueue(ctx)

			// Act: Cancel the context before immediately calling
			// Stop to exercise the mainLoop shutdown wakeup race.
			cancel()

			done := make(chan struct{})
			go func() {
				q.Stop()
				close(done)
			}()

			// Assert: Confirm Stop returns promptly without missing
			// the wakeup.
			select {
			case <-done:
			case <-time.After(time.Second):
				require.FailNow(t, "commitQueue.Stop timed out")
			}
		}
	})

	t.Run("stop after enqueued tx without cancel", func(t *testing.T) {
		t.Parallel()

		// Arrange: Construct a commitQueue with an active context and
		// enqueue a no-op tx before stopping.
		for range 200 {
			q := NewCommitQueue(t.Context())

			committed := make(chan struct{})
			q.Add(func() {
				close(committed)
			}, []string{"r"}, []string{"w"})

			select {
			case <-committed:
			case <-time.After(time.Second):
				require.FailNow(t, "queued tx did not run")
			}

			// Act: Stop the queue while its context stays live.
			done := make(chan struct{})
			go func() {
				q.Stop()
				close(done)
			}()

			// Assert: Confirm Stop exits mainLoop cleanly.
			select {
			case <-done:
			case <-time.After(time.Second):
				require.FailNow(t, "commitQueue.Stop timed out")
			}
		}
	})
}
