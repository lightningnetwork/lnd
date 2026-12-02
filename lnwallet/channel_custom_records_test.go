package lnwallet

import (
	"fmt"
	"testing"

	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// customRecordsForCount returns count one-byte records in the custom range.
func customRecordsForCount(count int) lnwire.CustomRecords {
	records := make(lnwire.CustomRecords, count)
	for i := range count {
		records[lnwire.MinCustomRecordsTlvType+uint64(i)] = []byte{
			byte(i),
		}
	}

	return records
}

type customRecordLogState struct {
	length      int
	logIndex    uint64
	htlcCounter uint64
}

func customRecordState(log *updateLog) customRecordLogState {
	return customRecordLogState{
		length:      log.Len(),
		logIndex:    log.logIndex,
		htlcCounter: log.htlcCounter,
	}
}

// TestCustomRecordAdmissionProperty asserts that only the number of retained
// records determines admission at the channel state-machine boundary.
func TestCustomRecordAdmissionProperty(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(rt *rapid.T) {
		count := rapid.IntRange(0, 2*maxHtlcCustomRecords).Draw(
			rt, "count",
		)
		htlc := &lnwire.UpdateAddHTLC{
			CustomRecords: customRecordsForCount(count),
		}

		err := validateHtlcCustomRecords(htlc)
		if count <= maxHtlcCustomRecords {
			require.NoError(rt, err)
			return
		}

		require.ErrorContains(rt, err, "too many custom records")
	})
}

// TestCustomRecordAdmissionBoundaries asserts that local and remote offers
// accept 256 records and reject 257 before their respective update log mutates.
func TestCustomRecordAdmissionBoundaries(t *testing.T) {
	t.Parallel()

	run := func(t *testing.T, incoming bool, count int) {
		t.Parallel()

		channel, _, err := CreateTestChannels(
			t, channeldb.SingleFunderTweaklessBit,
		)
		require.NoError(t, err)

		localBefore := customRecordState(
			channel.updateLogs.Local,
		)
		remoteBefore := customRecordState(
			channel.updateLogs.Remote,
		)

		htlc := &lnwire.UpdateAddHTLC{
			Amount: lnwire.NewMSatFromSatoshis(
				20_000,
			),
			Expiry: 500,
			CustomRecords: customRecordsForCount(
				count,
			),
		}
		if incoming {
			_, err = channel.ReceiveHTLC(
				htlc,
			)
		} else {
			_, err = channel.AddHTLC(htlc, nil)
		}

		if count > maxHtlcCustomRecords {
			require.ErrorContains(
				t,
				err,
				"too many custom "+
					"records",
			)
			require.Equal(
				t,
				localBefore,
				customRecordState(
					channel.updateLogs.Local,
				),
			)
			require.Equal(
				t,
				remoteBefore,
				customRecordState(
					channel.updateLogs.Remote,
				),
			)

			return
		}

		require.NoError(t, err)
		if incoming {
			remoteBefore.length++
			remoteBefore.logIndex++
			remoteBefore.htlcCounter++
			require.Equal(
				t,
				remoteBefore,
				customRecordState(
					channel.updateLogs.Remote,
				),
			)
			require.Equal(
				t,
				localBefore,
				customRecordState(
					channel.updateLogs.Local,
				),
			)

			return
		}

		localBefore.length++
		localBefore.logIndex++
		localBefore.htlcCounter++
		require.Equal(
			t,
			localBefore,
			customRecordState(
				channel.updateLogs.Local,
			),
		)
		require.Equal(
			t,
			remoteBefore,
			customRecordState(
				channel.updateLogs.Remote,
			),
		)
	}

	for _, incoming := range []bool{false, true} {
		direction := "local"
		if incoming {
			direction = "remote"
		}

		for _, count := range []int{
			maxHtlcCustomRecords, maxHtlcCustomRecords + 1,
		} {
			t.Run(
				direction+"/"+fmt.Sprint(count),
				func(t *testing.T) { run(t, incoming, count) },
			)
		}
	}
}
