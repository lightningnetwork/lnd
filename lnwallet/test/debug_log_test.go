package lnwallettest

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestLogRing checks that the log ring returns the most recent lines in the
// order they were written, both before and after it wraps around.
func TestLogRing(t *testing.T) {
	t.Parallel()

	ring := newLogRing(3)
	require.Empty(t, ring.String())

	write := func(i int) {
		_, err := fmt.Fprintf(ring, "line %d\n", i)
		require.NoError(t, err)
	}

	write(1)
	write(2)
	require.Equal(t, "line 1\nline 2\n", ring.String())

	write(3)
	require.Equal(t, "line 1\nline 2\nline 3\n", ring.String())

	write(4)
	write(5)
	require.Equal(t, "line 3\nline 4\nline 5\n", ring.String())
}
