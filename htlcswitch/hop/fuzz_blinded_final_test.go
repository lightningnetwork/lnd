package hop

import (
	"bytes"
	"testing"

	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
)

// FuzzBlindedFinalHopForwardingInfo runs decoded route data through the
// production final-hop derivation. It must not panic. The path id it returns
// is always 32 bytes (a chainhash), whatever length the route data carried:
// the property checked here is the exact mapping, so that any change to how
// short and long path ids are treated shows up. See
// TestFinalHopPathIDLength for the characterisation.
func FuzzBlindedFinalHopForwardingInfo(f *testing.F) {
	for _, n := range []int{0, 1, 31, 32, 33, 64} {
		rd := record.NewFinalHopBlindedRouteData(
			nil, bytes.Repeat([]byte{0x11}, n), []byte{9},
		)
		b, err := record.EncodeBlindedRouteData(rd)
		require.NoError(f, err)
		f.Add(b)
	}

	f.Fuzz(func(t *testing.T, in []byte) {
		rd, err := record.DecodeBlindedRouteData(bytes.NewReader(in))
		if err != nil {
			return
		}

		p, _, err := deriveBlindedRouteFinalHopForwardingInfo(
			rd, &Payload{}, RouteRoleCleartext,
		)
		if rd.PathID.IsNone() {
			require.Error(t, err)

			return
		}
		require.NoError(t, err)

		var want [32]byte
		copy(want[:], rd.PathID.UnwrapOr(rd.PathID.Zero()).Val)
		require.Equal(t, want, [32]byte(*p.FwdInfo.PathID))
	})
}

// TestFinalHopPathIDLength characterises how a path_id that is not 32 bytes is
// handled on the payment side: a shorter id is zero extended, a longer id is
// truncated, and an empty id becomes the zero hash. Two route data blobs with
// different path_ids therefore map to the same value.
// The path_id sits inside the encrypted recipient data, whose creator chooses
// it. The test records that the length is not checked on this path.
func TestFinalHopPathIDLength(t *testing.T) {
	t.Parallel()

	derive := func(id []byte) [32]byte {
		rd := record.NewFinalHopBlindedRouteData(nil, id, nil)
		p, _, err := deriveBlindedRouteFinalHopForwardingInfo(
			rd, &Payload{}, RouteRoleCleartext,
		)
		require.NoError(t, err)

		return [32]byte(*p.FwdInfo.PathID)
	}

	full := bytes.Repeat([]byte{0x11}, 32)
	short := full[:31]

	// 31 byte id equals the 32 byte id with a trailing zero.
	require.Equal(t, derive(append(bytes.Clone(short), 0)), derive(short))

	// 33 byte id collapses onto its first 32 bytes.
	require.Equal(t, derive(full), derive(append(bytes.Clone(full), 0xff)))

	// Empty id is the zero hash, same as 32 zero bytes.
	require.Equal(t, derive(make([]byte, 32)), derive([]byte{}))
}
