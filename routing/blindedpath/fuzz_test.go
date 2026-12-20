package blindedpath

import (
	"math"
	"testing"

	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
)

// FuzzCalcBlindedPathPolicies checks the CLTV aggregation of
// calcBlindedPathPolicies against an exact uint64 oracle: when the true sum
// of the final delta and the per-hop deltas fits in a uint16 the total is
// exact (or the call fails on the fee aggregates with an invalid path
// error), and otherwise the call returns an error wrapping
// errInvalidBlindedPath.
func FuzzCalcBlindedPathPolicies(f *testing.F) {
	f.Add(uint32(40), uint16(144), uint32(1000), uint64(1000), uint8(3))
	f.Add(uint32(0), uint16(0), uint32(0), uint64(0), uint8(0))
	f.Add(uint32(math.MaxUint32), uint16(1), uint32(0), uint64(0), uint8(1))

	f.Fuzz(func(t *testing.T, final uint32, delta uint16, rate uint32,
		base uint64, n uint8) {

		infos := make([]*record.PaymentRelayInfo, 0, n)
		want := uint64(final)
		for i := uint8(0); i < n; i++ {
			// Vary the delta per hop so the sum is order
			// sensitive.
			d := delta + uint16(i)*257
			infos = append(infos, &record.PaymentRelayInfo{
				CltvExpiryDelta: d,
				FeeRate:         rate,
				BaseFee:         lnwire.MilliSatoshi(base),
			})
			want += uint64(d)
		}

		_, _, cltv, err := calcBlindedPathPolicies(infos, final)
		if want > math.MaxUint16 {
			require.ErrorIs(t, err, errInvalidBlindedPath)

			return
		}
		if err != nil {
			// A fee aggregate overflowed first.
			require.ErrorIs(t, err, errInvalidBlindedPath)

			return
		}
		require.EqualValues(t, want, cltv)
	})
}

// TestCalcBlindedPathPoliciesLargeDeltas pins the aggregate for per-hop deltas
// whose exact sum exceeds the uint16 range.
func TestCalcBlindedPathPoliciesLargeDeltas(t *testing.T) {
	t.Parallel()

	infos := []*record.PaymentRelayInfo{
		{CltvExpiryDelta: 30000},
		{CltvExpiryDelta: 30000},
		{CltvExpiryDelta: 30000},
	}
	_, _, _, err := calcBlindedPathPolicies(infos, 40)
	require.ErrorIs(t, err, errInvalidBlindedPath)
}
