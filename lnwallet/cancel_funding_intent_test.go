package lnwallet

import (
	"testing"

	"github.com/lightningnetwork/lnd/lnwallet/chanfunding"
	"github.com/stretchr/testify/require"
)

// countingFundingIntent records releases without involving a base wallet.
type countingFundingIntent struct {
	chanfunding.Intent
	cancels int
}

// Cancel counts the single release for an intent that was actually present.
func (i *countingFundingIntent) Cancel() {
	i.cancels++
}

// TestCancelFundingIntentAbsence checks that replay reports the exact ID and
// never releases another intent or repeats the original release.
func TestCancelFundingIntentAbsence(t *testing.T) {
	t.Parallel()

	wallet := &LightningWallet{
		fundingIntents: make(map[[32]byte]chanfunding.Intent),
	}
	id := [32]byte{1}
	first, second := &countingFundingIntent{}, &countingFundingIntent{}
	require.NoError(t, wallet.RegisterFundingIntent(id, first))
	require.NoError(t, wallet.RegisterFundingIntent([32]byte{2}, second))
	require.NoError(t, wallet.CancelFundingIntent(id))

	err := wallet.CancelFundingIntent(id)
	var missing FundingIntentNotFoundError
	require.ErrorAs(t, err, &missing)
	require.Equal(t, id, missing.MissingFundingIntent())
	require.Equal(t, 1, first.cancels)
	require.Zero(t, second.cancels)
}
