package lnwallet

import (
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/channeldb"
)

// TestCreateTestChannelsFundingOutpointsAreDistinct asserts that the test
// channels this package builds cannot share a funding outpoint. Every one of
// them uses the fixed testHdSeed hash, and a channel db keys a channel on its
// funding outpoint, so a repeated index makes SyncPending fail with "channel
// already exists" (contractcourt.TestChainArbitratorRepublishCloses).
func TestCreateTestChannelsFundingOutpointsAreDistinct(t *testing.T) {
	t.Parallel()

	const numChannels = 10

	seen := make(map[wire.OutPoint]struct{}, numChannels)
	for i := 0; i < numChannels; i++ {
		channel, _, err := CreateTestChannels(
			t, channeldb.SingleFunderTweaklessBit,
		)
		if err != nil {
			t.Fatalf("channel %d: %v", i, err)
		}

		outpoint := channel.State().FundingOutpoint
		if _, ok := seen[outpoint]; ok {
			t.Fatalf("channel %d reuses funding outpoint %v", i,
				outpoint)
		}
		seen[outpoint] = struct{}{}
	}
}
