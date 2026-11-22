package watchtower

import (
	"testing"

	"github.com/lightningnetwork/lnd/watchtower/wtdb"
	"github.com/stretchr/testify/require"
)

// TestConfReservationBudget verifies that the watchtower exposes a finite,
// positive default reservation budget and rejects zero.
func TestConfReservationBudget(t *testing.T) {
	t.Parallel()

	conf := DefaultConf()
	require.Equal(
		t, wtdb.DefaultMaxReservedUpdates, conf.MaxReservedUpdates,
	)
	require.NoError(t, conf.Validate())

	conf.MaxReservedUpdates = 0
	require.Error(t, conf.Validate())
}
