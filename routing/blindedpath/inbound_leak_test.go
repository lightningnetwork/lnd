package blindedpath

import (
	"strings"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/require"
)

// TestNotEnoughInboundHidesInbound checks that the refusal does not state the
// inbound. A caller that may create invoices must not read channel balances
// from the error.
func TestNotEnoughInboundHidesInbound(t *testing.T) {
	t.Parallel()

	_, pkA := btcec.PrivKeyFromBytes([]byte{1})
	_, pkB := btcec.PrivKeyFromBytes([]byte{2})
	alice, bob := route.NewVertex(pkA), route.NewVertex(pkB)

	viaBob := &route.Route{
		SourcePubKey: bob,
		Hops: []*route.Hop{
			{
				PubKeyBytes: alice,
				ChannelID:   1,
			},
		},
	}
	policy := &models.ChannelEdgePolicy{
		ChannelID: 1, ToNode: alice, MaxHTLC: 1_000_000,
	}

	// Bob gives a usable inbound of 1000 msat.
	_, err := BuildBlindedPaymentPaths(&BuildBlindedPathCfg{
		FetchOurOpenChannels: fetchInbound(1_000, pkB),
		FindRoutes: func(lnwire.MilliSatoshi,
			map[route.Vertex]lnwire.MilliSatoshi,
		) ([]*route.Route, error) {

			return []*route.Route{viaBob}, nil
		},
		FetchChannelEdgesByID: func(uint64) (*models.ChannelEdgeInfo,
			*models.ChannelEdgePolicy, *models.ChannelEdgePolicy,
			error) {

			return nil, policy, nil, nil
		},
		BestHeight: func() (uint32, error) {
			return 1000, nil
		},
		AddPolicyBuffer:         noPolicyBuffer,
		PathID:                  []byte{1, 2, 3},
		ValueMsat:               123_456,
		MinFinalCLTVExpiryDelta: 12,
		BlocksUntilExpiry:       200,
	})
	require.ErrorIs(t, err, ErrNotEnoughInbound)
	require.False(
		t, strings.Contains(err.Error(), "1000 mSAT"),
		"error states the inbound: %v", err,
	)
}
