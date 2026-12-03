package lnwallet

import (
	"testing"

	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestIsNoOpHtlc verifies that an HTLC is only classified as a NoOp add when
// it carries the NoOp record and is offered on a channel with a tapscript
// root.
func TestIsNoOpHtlc(t *testing.T) {
	t.Parallel()

	noOpRecords := lnwire.CustomRecords{
		uint64(NoOpHtlcTLVEntry.TypeVal()): nil,
	}
	otherRecords := lnwire.CustomRecords{
		uint64(NoOpHtlcTLVEntry.TypeVal()) + 1: nil,
	}

	tapscriptChan := channeldb.SimpleTaprootFeatureBit |
		channeldb.TapscriptRootBit
	taprootChan := channeldb.SimpleTaprootFeatureBit

	testCases := []struct {
		name     string
		records  lnwire.CustomRecords
		chanType channeldb.ChannelType
		hasFlag  bool
		isNoOp   bool
	}{
		{
			name:     "noop record on tapscript root channel",
			records:  noOpRecords,
			chanType: tapscriptChan,
			hasFlag:  true,
			isNoOp:   true,
		},
		{
			name:     "noop record without tapscript root",
			records:  noOpRecords,
			chanType: taprootChan,
			hasFlag:  true,
		},
		{
			name:     "other record on tapscript root channel",
			records:  otherRecords,
			chanType: tapscriptChan,
		},
		{
			name:     "no records on tapscript root channel",
			chanType: tapscriptChan,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, tc.hasFlag, HasNoOpFlag(tc.records))
			isNoOp := IsNoOpHtlc(tc.records, tc.chanType)
			require.Equal(t, tc.isNoOp, isNoOp)
		})
	}
}
