package lncfg

import (
	"testing"

	flags "github.com/jessevdk/go-flags"
	"github.com/stretchr/testify/require"
)

// TestBolt12OffersOption verifies that every build parses the BOLT 12 receive
// option, and that it is off by default.
func TestBolt12OffersOption(t *testing.T) {
	t.Parallel()

	var opts ProtocolOptions
	_, err := flags.ParseArgs(&opts, nil)
	require.NoError(t, err)
	require.False(t, opts.Bolt12OffersEnabled())

	_, err = flags.ParseArgs(&opts, []string{"--bolt12-offers"})
	require.NoError(t, err)
	require.True(t, opts.Bolt12OffersEnabled())
}
