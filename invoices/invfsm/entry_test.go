package invfsm

import (
	"testing"

	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// drawEntry draws an entry with everything that makes it due.
func drawEntry(t *rapid.T) Entry {
	small := rapid.Uint64Range(0, 6)
	e := Entry{
		State: rapid.SampledFrom([]InvoiceState{
			0, InvoiceOpen, InvoiceAccepted, InvoicePending,
			InvoiceSettled, InvoiceCanceled,
		}).Draw(t, "state"),
		ExpiresAt:   small.Draw(t, "expires at"),
		ForceExpiry: rapid.Bool().Draw(t, "force expiry"),
		MinExpiry:   small.Draw(t, "min expiry"),
		Memory:      rapid.Bool().Draw(t, "memory"),
		Stale:       rapid.Bool().Draw(t, "stale"),
	}
	if e.Stale {
		e.RetryAt = rapid.Uint64Range(1, 6).Draw(t, "retry at")
	}
	for i := range rapid.Uint64Range(0, 3).Draw(t, "holds") {
		e.Holds = append(e.Holds, Hold{
			Key:      HtlcKey{Index: i},
			Deadline: rapid.Uint64Range(1, 6).Draw(t, "deadline"),
		})
	}
	if rapid.Bool().Draw(t, "pending") {
		e.Pending = []HtlcKey{{}}
	}

	return e
}

// TestEntryWakes checks that the entry tells its owner of each time and height
// at which it has something to do. The owner doesn't look at it otherwise.
func TestEntryWakes(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		e := drawEntry(t)
		now := rapid.Uint64Range(0, 7).Draw(t, "now")
		height := rapid.Uint64Range(0, 7).Draw(t, "height")

		// Without its height, the entry is due from the wake time on.
		wake := e.NextWake()
		timed := wake != 0 && now >= wake
		require.Equal(t, timed || e.HeightBound() &&
			height >= e.MinExpiry, e.due(now, height).Op != OpNone)

		// An entry that can go has nothing to wait for.
		if e.Idle() {
			require.Zero(t, wake)
			require.False(t, e.HeightBound())
			require.Empty(t, e.Holds)
			require.Empty(t, e.Pending)
		}
	})
}

// TestIdle checks each reason to keep an entry.
func TestIdle(t *testing.T) {
	t.Parallel()

	require.True(t, Entry{}.Idle())
	require.True(t, Entry{State: InvoiceSettled}.Idle())
	require.True(t, Entry{State: InvoiceCanceled}.Idle())

	for _, e := range []Entry{
		{Stale: true}, {Memory: true}, {State: InvoiceOpen},
		{State: InvoiceAccepted}, {Holds: []Hold{{}}},
		{Pending: []HtlcKey{{}}},
	} {
		require.False(t, e.Idle(), "%+v", e)
	}
}

// TestRetryDelay checks that the delay doubles with each failure, up to the
// longest one.
func TestRetryDelay(t *testing.T) {
	t.Parallel()

	const now = 1000
	env := Environment{RetryMin: 3, RetryMax: 20}

	var e Entry
	for _, delay := range []uint64{3, 6, 12, 20, 20} {
		e = e.failed(now, env)
		require.True(t, e.Stale)
		require.EqualValues(t, now+delay, e.RetryAt)
	}
}
