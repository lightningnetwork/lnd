package hop

import (
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// TestFinalHopPathIDLength verifies that the final hop of a blinded route
// takes a path_id only when it has the length of the path ids that this node
// creates. Any other length cannot match a route that this node created, so
// the payload is invalid, and the path_id is neither padded nor cut.
func TestFinalHopPathIDLength(t *testing.T) {
	t.Parallel()

	for _, size := range []int{0, 1, 16, 31, 32, 33, 64} {
		pathID := make([]byte, size)
		for i := range pathID {
			pathID[i] = byte(i + 1)
		}

		routeData := &record.BlindedRouteData{
			PathID: tlv.SomeRecordT(
				tlv.NewPrimitiveRecord[tlv.TlvType6](pathID),
			),
		}

		payload, _, err := deriveBlindedRouteFinalHopForwardingInfo(
			routeData, &Payload{}, RouteRoleCleartext,
		)
		if size == chainhash.HashSize {
			require.NoError(t, err, "size %d", size)
			require.Equal(t, pathID, payload.PathID()[:])

			continue
		}

		require.ErrorIs(t, err, ErrInvalidPayload{
			Type:      tlv.Type(6),
			Violation: InsufficientViolation,
			FinalHop:  true,
		}, "size %d", size)
		require.Nil(t, payload, "size %d", size)
	}
}
