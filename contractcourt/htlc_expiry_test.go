package contractcourt

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestHTLCExpiryHelpers(t *testing.T) {
	t.Parallel()

	const currentHeight = uint32(800_000)

	require.False(
		t, isTimestampExpiry(maxValidLockTimeHeight-1),
	)
	require.True(t, isTimestampExpiry(maxValidLockTimeHeight))
	require.Equal(
		t, maxValidLockTimeHeight-1,
		effectiveExpiryHeight(
			maxValidLockTimeHeight-1, currentHeight,
		),
	)
	require.Equal(
		t, currentHeight,
		effectiveExpiryHeight(maxValidLockTimeHeight, currentHeight),
	)
}
