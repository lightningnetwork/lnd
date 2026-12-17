package models

import (
	"testing"

	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestLegacyAliasRoundTrip checks that rebuilding an announcement for
// relay preserves the exact bytes signed by the original node.
func TestLegacyAliasRoundTrip(t *testing.T) {
	t.Parallel()

	for _, text := range []string{"👩‍💻", "node\u200b", "cafe\u0301"} {
		alias, err := lnwire.ParseNodeAlias(text)
		require.NoError(t, err)

		msg := &lnwire.NodeAnnouncement1{
			Features:  lnwire.NewRawFeatureVector(),
			Alias:     alias,
			Timestamp: 100,
		}
		before, err := msg.DataToSign()
		require.NoError(t, err)

		node := NodeFromWireAnnouncement(msg)
		restored, err := node.NodeAnnouncement(false)
		require.NoError(t, err)
		after, err := restored.DataToSign()
		require.NoError(t, err)
		require.Equal(t, before, after)
	}
}
