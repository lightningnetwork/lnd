package blindedpath

import (
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/require"
)

// testKey generates a deterministic private key from a seed byte.
func testKey(t *testing.T, seed byte) *btcec.PrivateKey {
	t.Helper()

	var keyBytes [32]byte
	keyBytes[0] = seed
	keyBytes[31] = 1

	key, _ := btcec.PrivKeyFromBytes(keyBytes[:])

	return key
}

// testVertex returns a route.Vertex from a private key.
func testVertex(key *btcec.PrivateKey) route.Vertex {
	var v route.Vertex
	copy(v[:], key.PubKey().SerializeCompressed())

	return v
}

// TestBuildBlindedMessagePaths_SingleHop verifies that a self-only path (where
// the destination is the introduction node) produces a single blinded hop that
// carries the path ID.
func TestBuildBlindedMessagePaths_SingleHop(t *testing.T) {
	t.Parallel()

	selfKey := testKey(t, 1)
	selfVertex := testVertex(selfKey)
	pathID := []byte("test-path-id-for-offer-matching")

	cfg := &BuildBlindedMessagePathCfg{
		FindRoutes: func() ([]*route.Route, error) {
			return []*route.Route{
				{SourcePubKey: selfVertex},
			}, nil
		},
		PathID: pathID,
	}

	paths, err := BuildBlindedMessagePaths(cfg)
	require.NoError(t, err)
	require.Len(t, paths, 1)

	path := paths[0].Path
	require.Len(t, path.BlindedHops, 1)
	require.Equal(t, selfKey.PubKey(), path.IntroductionPoint)

	data, _ := decryptAndDecodeHopData(
		t, selfKey, path.BlindingPoint, path.BlindedHops[0].CipherText,
	)
	require.Equal(t, pathID, data.PathID.UnwrapOrFail(t).Val)
}

// TestBuildBlindedMessagePaths_MultiHop verifies that a multi-hop route
// produces the correct number of blinded hops.
func TestBuildBlindedMessagePaths_MultiHop(t *testing.T) {
	t.Parallel()

	introKey := testKey(t, 1)
	hop1Key := testKey(t, 2)
	destKey := testKey(t, 3)

	introVertex := testVertex(introKey)
	hop1Vertex := testVertex(hop1Key)
	destVertex := testVertex(destKey)

	cfg := &BuildBlindedMessagePathCfg{
		FindRoutes: func() ([]*route.Route, error) {
			return []*route.Route{
				{
					SourcePubKey: introVertex,
					Hops: []*route.Hop{
						{PubKeyBytes: hop1Vertex},
						{PubKeyBytes: destVertex},
					},
				},
			}, nil
		},
	}

	paths, err := BuildBlindedMessagePaths(cfg)
	require.NoError(t, err)
	require.Len(t, paths, 1)

	path := paths[0]

	// 3 nodes: intro, hop1, dest → 3 blinded hops.
	require.Len(t, path.Path.BlindedHops, 3)
	require.Equal(
		t, introKey.PubKey(), path.Path.IntroductionPoint,
	)
}

// TestBuildBlindedMessagePaths_MultiplePaths verifies that multiple candidate
// routes each produce a separate blinded path.
func TestBuildBlindedMessagePaths_MultiplePaths(t *testing.T) {
	t.Parallel()

	key1 := testKey(t, 1)
	key2 := testKey(t, 2)
	destKey := testKey(t, 3)

	vertex1 := testVertex(key1)
	vertex2 := testVertex(key2)
	destVertex := testVertex(destKey)

	cfg := &BuildBlindedMessagePathCfg{
		FindRoutes: func() ([]*route.Route, error) {
			return []*route.Route{
				{
					SourcePubKey: vertex1,
					Hops: []*route.Hop{
						{PubKeyBytes: destVertex},
					},
				},
				{
					SourcePubKey: vertex2,
					Hops: []*route.Hop{
						{PubKeyBytes: destVertex},
					},
				},
			}, nil
		},
	}

	paths, err := BuildBlindedMessagePaths(cfg)
	require.NoError(t, err)
	require.Len(t, paths, 2)

	// Each path should have a different introduction point.
	require.NotEqual(
		t,
		paths[0].Path.IntroductionPoint,
		paths[1].Path.IntroductionPoint,
	)
}

// TestBuildBlindedMessagePaths_EmptyRoutes verifies that an error is returned
// when no routes are available.
func TestBuildBlindedMessagePaths_EmptyRoutes(t *testing.T) {
	t.Parallel()

	cfg := &BuildBlindedMessagePathCfg{
		FindRoutes: func() ([]*route.Route, error) {
			return nil, nil
		},
	}

	_, err := BuildBlindedMessagePaths(cfg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "could not find any routes")
}

// TestBuildBlindedMessagePathsDummyHops verifies that a route shorter than
// MinNumHops is padded with dummy hops to our node, and that only the final
// hop carries the path ID.
func TestBuildBlindedMessagePathsDummyHops(t *testing.T) {
	t.Parallel()

	introKey := testKey(t, 1)
	selfKey := testKey(t, 2)
	midKey := testKey(t, 3)
	pathID := []byte("path-id")

	tests := []struct {
		name       string
		route      *route.Route
		minNumHops uint8
		keys       []*btcec.PrivateKey
	}{{
		name: "one real hop",
		route: &route.Route{
			SourcePubKey: testVertex(introKey),
			Hops: []*route.Hop{
				{PubKeyBytes: testVertex(selfKey)},
			},
		},
		minNumHops: 2,
		keys:       []*btcec.PrivateKey{introKey, selfKey, selfKey},
	}, {
		// The padding repeats the last hop, not the first.
		name: "two real hops",
		route: &route.Route{
			SourcePubKey: testVertex(introKey),
			Hops: []*route.Hop{
				{PubKeyBytes: testVertex(midKey)},
				{PubKeyBytes: testVertex(selfKey)},
			},
		},
		minNumHops: 3,
		keys: []*btcec.PrivateKey{
			introKey, midKey, selfKey, selfKey,
		},
	}, {
		name:       "self only",
		route:      &route.Route{SourcePubKey: testVertex(selfKey)},
		minNumHops: 2,
		keys:       []*btcec.PrivateKey{selfKey, selfKey, selfKey},
	}}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			paths, err := BuildBlindedMessagePaths(
				&BuildBlindedMessagePathCfg{
					FindRoutes: func() ([]*route.Route,
						error) {

						return []*route.Route{tc.route},
							nil
					},
					PathID:     pathID,
					MinNumHops: tc.minNumHops,
				},
			)
			require.NoError(t, err)
			require.Len(t, paths, 1)

			path := paths[0].Path
			require.Len(t, path.BlindedHops, len(tc.keys))
			require.True(t, path.IntroductionPoint.IsEqual(
				tc.keys[0].PubKey(),
			))

			// Each hop names the next one, and the final hop
			// carries the path ID.
			ephem := path.BlindingPoint
			for i, hop := range path.BlindedHops {
				var data *record.BlindedRouteData
				data, ephem = decryptAndDecodeHopData(
					t, tc.keys[i], ephem, hop.CipherText,
				)

				if i == len(tc.keys)-1 {
					require.Equal(
						t, pathID,
						data.PathID.UnwrapOrFail(t).Val,
					)

					continue
				}

				require.True(t, data.PathID.IsNone())
				next := data.NextNodeID.UnwrapOrFail(t).Val
				require.True(
					t, next.IsEqual(tc.keys[i+1].PubKey()),
				)
			}
		})
	}
}

// TestBuildOfferPaths verifies that BuildOfferPaths gives lnwire paths with the
// introduction node, the padding and the path id of the sphinx paths, and that
// it reports the error of the route finder.
func TestBuildOfferPaths(t *testing.T) {
	t.Parallel()

	introKey := testKey(t, 1)
	selfKey := testKey(t, 2)
	pathID := []byte("path-id")

	findRoutes := func() ([]*route.Route, error) {
		return []*route.Route{{
			SourcePubKey: testVertex(introKey),
			Hops: []*route.Hop{
				{PubKeyBytes: testVertex(selfKey)},
			},
		}}, nil
	}

	// The route has one hop after the introduction node, so one dummy hop
	// is added to reach two.
	paths, err := BuildOfferPaths(findRoutes, pathID, 2)
	require.NoError(t, err)
	require.Len(t, paths, 1)
	require.Len(t, paths[0].Hops, 3)

	introNode, err := lnwire.NewPubkeyIntro(introKey.PubKey())
	require.NoError(t, err)
	require.Equal(t, introNode, paths[0].IntroductionNode)

	// Each hop names the next one, and the final hop holds the path id.
	keys := []*btcec.PrivateKey{introKey, selfKey, selfKey}
	ephem := paths[0].BlindingPoint
	for i, hop := range paths[0].Hops {
		var data *record.BlindedRouteData
		data, ephem = decryptAndDecodeHopData(
			t, keys[i], ephem, hop.EncryptedData,
		)

		if i == len(keys)-1 {
			require.Equal(
				t, pathID, data.PathID.UnwrapOrFail(t).Val,
			)
		}
	}

	// The error of the route finder comes back wrapped.
	findErr := errors.New("no routes")
	_, err = BuildOfferPaths(func() ([]*route.Route, error) {
		return nil, findErr
	}, pathID, 2)
	require.ErrorIs(t, err, findErr)
	require.ErrorContains(t, err, "build message paths")
}
