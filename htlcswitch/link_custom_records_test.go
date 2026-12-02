package htlcswitch

import (
	"testing"

	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// testCustomRecords returns count one-byte records in the custom type range.
func testCustomRecords(count int) lnwire.CustomRecords {
	records := make(lnwire.CustomRecords, count)
	for i := range count {
		records[lnwire.MinCustomRecordsTlvType+uint64(i)] = []byte{
			byte(i),
		}
	}

	return records
}

// TestHtlcCustomRecordAdmissionProperty asserts that the admission decision
// depends only on whether a fresh add exceeds the configured record count.
func TestHtlcCustomRecordAdmissionProperty(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		count := rapid.IntRange(0, 2*maxHtlcCustomRecords).Draw(
			rt, "count",
		)
		msg := &lnwire.UpdateAddHTLC{
			CustomRecords: testCustomRecords(count),
		}

		err := validateHtlcCustomRecords(msg)
		if count <= maxHtlcCustomRecords {
			require.NoError(t, err)
			return
		}

		require.ErrorContains(t, err, "too many custom records")
	})
}

// TestLocalHtlcCustomRecordAdmission asserts that an oversized local or
// forwarded offer is rejected before it enters the local update log.
func TestLocalHtlcCustomRecordAdmission(t *testing.T) {
	t.Parallel()

	channel, _, err := lnwallet.CreateTestChannels(
		t, channeldb.SingleFunderTweaklessBit,
	)
	require.NoError(t, err)

	candidate := NewChannelLink(ChannelLinkConfig{
		DisallowQuiescence: true,
		OnChannelFailure: func(lnwire.ChannelID,
			lnwire.ShortChannelID, LinkFailureError) {
		},
	}, channel)
	require.IsType(t, &channelLink{}, candidate)
	link, _ := candidate.(*channelLink)
	link.mailBox = newMemoryMailBox(&mailBoxConfig{})

	before := channel.NumPendingUpdates(lntypes.Local, lntypes.Remote)
	pkt := &htlcPacket{
		htlc: &lnwire.UpdateAddHTLC{
			Amount: lnwire.NewMSatFromSatoshis(100_000),
			CustomRecords: testCustomRecords(
				maxHtlcCustomRecords + 1,
			),
		},
	}

	err = link.handleDownstreamUpdateAdd(t.Context(), pkt)
	require.Error(t, err)
	require.Equal(
		t, before,
		channel.NumPendingUpdates(lntypes.Local, lntypes.Remote),
	)
}
