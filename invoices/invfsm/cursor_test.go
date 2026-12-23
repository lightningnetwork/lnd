package invfsm

import (
	"testing"

	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// TestCursor checks that a client sees every index once and in order, if it
// fills the gaps from the store.
func TestCursor(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		start := rapid.Uint64Range(1, 5).Draw(t, "start")
		c := NewCursor(start)

		// The events come in any order, and some never come.
		events := rapid.SliceOf(
			rapid.Uint64Range(1, 20),
		).Draw(t, "events")

		var (
			got  []uint64
			last = start
		)
		for _, index := range events {
			last = max(last, index)
			switch c.Offer(index) {
			case OfferSkip:
				require.LessOrEqual(t, index, c.Last)

			case OfferDeliver:
				got = append(got, index)
				c = c.Advance(index)

			case OfferFill:
				for i := c.Last + 1; i <= index; i++ {
					got = append(got, i)
					c = c.Advance(i)
				}
			}
		}

		require.Len(t, got, int(last-start))
		for i, index := range got {
			require.Equal(t, start+uint64(i)+1, index)
		}
	})

	// A client that named no index gets each event as it comes.
	c := NewCursor(0)
	for _, index := range []uint64{7, 9, 8} {
		require.Equal(t, OfferDeliver, c.Offer(index))
		c = c.Advance(index)
	}
}
