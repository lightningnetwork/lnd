package chanstate

import (
	"bytes"
	"math"
	"testing"

	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

func TestSerializeLogUpdatesCountLimit(t *testing.T) {
	updates := make([]LogUpdate, math.MaxUint16+1)
	fee := &lnwire.UpdateFee{FeePerKw: 1000}
	for i := range updates {
		updates[i] = LogUpdate{
			LogIndex:  uint64(i),
			UpdateMsg: fee,
		}
	}

	var buf bytes.Buffer
	require.NoError(t, SerializeLogUpdates(
		&buf, updates[:math.MaxUint16],
	))

	decoded, err := DeserializeLogUpdates(bytes.NewReader(buf.Bytes()))
	require.NoError(t, err)
	require.Len(t, decoded, math.MaxUint16)
	require.Equal(
		t, uint64(math.MaxUint16-1), decoded[len(decoded)-1].LogIndex,
	)

	buf.Reset()
	err = SerializeLogUpdates(&buf, updates)
	require.ErrorContains(t, err, "too many log updates")
	require.Zero(t, buf.Len())
}

// TestLogUpdateHistoricalCustomRecords asserts that a stored add with more
// records than the fresh-admission policy remains readable after upgrade.
func TestLogUpdateHistoricalCustomRecords(t *testing.T) {
	const numRecords = 257

	customRecords := make(lnwire.CustomRecords, numRecords)
	for i := range numRecords {
		customRecords[lnwire.MinCustomRecordsTlvType+uint64(i)] =
			[]byte{byte(i)}
	}

	updates := []LogUpdate{{
		LogIndex: 7,
		UpdateMsg: &lnwire.UpdateAddHTLC{
			CustomRecords: customRecords,
		},
	}}

	var buf bytes.Buffer
	require.NoError(t, SerializeLogUpdates(&buf, updates))

	decoded, err := DeserializeLogUpdates(bytes.NewReader(buf.Bytes()))
	require.NoError(t, err)
	require.Len(t, decoded, 1)

	add, ok := decoded[0].UpdateMsg.(*lnwire.UpdateAddHTLC)
	require.True(t, ok)
	require.Equal(t, customRecords, add.CustomRecords)
}
