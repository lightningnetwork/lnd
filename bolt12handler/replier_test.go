package bolt12handler

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/onionmessage"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// TestServerOnionReplierPathChecks verifies that the replier refuses a reply
// path that it cannot send to. Otherwise it sends the invoice as a type-66
// payload and the invoice_error as a type-68 payload to the introduction node.
func TestServerOnionReplierPathChecks(t *testing.T) {
	t.Parallel()

	introKey := testKey(t)
	hopKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pathKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	newPath := func() *sphinx.BlindedPath {
		return &sphinx.BlindedPath{
			IntroductionPoint: introKey.PubKey(),
			BlindingPoint:     pathKey.PubKey(),
			BlindedHops: []*sphinx.BlindedHopInfo{{
				BlindedNodePub: hopKey.PubKey(),
				CipherText:     []byte{1, 2, 3},
			}},
		}
	}

	noHops := newPath()
	noHops.BlindedHops = nil

	noIntroKey := newPath()
	noIntroKey.IntroductionPoint = nil

	invoiceBytes := []byte{0x01, 0x02}

	tests := []struct {
		name    string
		path    *sphinx.BlindedPath
		isError bool
		wantErr string
	}{
		{name: "nil path", wantErr: "no reply path"},
		{name: "no hops", path: noHops, wantErr: "no hops"},
		{
			name:    "no introduction node key",
			path:    noIntroKey,
			wantErr: "no introduction node key",
		},
		{name: "valid path", path: newPath()},
		{
			name:    "invoice error",
			path:    newPath(),
			isError: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sender := &mockOnionSender{}
			replier := NewServerOnionReplier(sender, nil)

			send := replier.SendInvoiceReply
			wantType := lnwire.InvoiceNamespaceType
			if tc.isError {
				send = replier.SendInvoiceError
				wantType = lnwire.InvoiceErrorNamespaceType
			}

			err := send(t.Context(), invoiceBytes, tc.path)
			if tc.wantErr != "" {
				require.ErrorContains(t, err, tc.wantErr)
				require.Empty(t, sender.peers)

				return
			}

			require.NoError(t, err)
			require.Len(t, sender.peers, 1)

			var want [33]byte
			copy(want[:], introKey.PubKey().SerializeCompressed())
			require.Equal(t, want, sender.peers[0])

			// The path has no real blinding, so the hop key alone
			// peels the onion.
			msg := &lnwire.OnionMessage{
				OnionBlob: sender.onions[0],
			}
			hops := onionmessage.PeelOnionLayers(
				t, []*btcec.PrivateKey{hopKey}, msg,
			)
			require.Len(t, hops, 1)
			require.Equal(t, []*lnwire.FinalHopTLV{{
				TLVType: wantType,
				Value:   invoiceBytes,
			}}, hops[0].Payload.FinalHopTLVs)
		})
	}
}

// TestServerOnionReplierPacketSize verifies that a reply that fits in the
// small packet uses it, and a larger reply uses the large packet.
func TestServerOnionReplierPacketSize(t *testing.T) {
	t.Parallel()

	// An onion packet is a version byte, an ephemeral key, the payload
	// and an HMAC.
	const overhead = 1 + 33 + 32

	tests := []struct {
		name     string
		payload  []byte
		wantSize int
	}{
		{
			name:     "short invoice_error",
			payload:  []byte("offer is disabled"),
			wantSize: sphinx.MaxRoutingPayloadSize,
		},
		{
			name: "large payload",
			payload: make(
				[]byte, sphinx.MaxRoutingPayloadSize+1,
			),
			wantSize: sphinx.MaxOnionMessagePayloadSize,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sender := &mockOnionSender{}
			replier := NewServerOnionReplier(sender, nil)

			err := replier.SendInvoiceError(
				t.Context(), tc.payload,
				newTestReplyPath(t, 1),
			)
			require.NoError(t, err)
			require.Len(t, sender.onions, 1)
			require.Len(t, sender.onions[0], tc.wantSize+overhead)
		})
	}
}

// TestBuildForwardPathToBlinded verifies that a route to a reply path's
// introduction node is joined to the reply path.
func TestBuildForwardPathToBlinded(t *testing.T) {
	t.Parallel()

	newKey := func() *btcec.PrivateKey {
		key, err := btcec.NewPrivateKey()
		require.NoError(t, err)

		return key
	}
	hop0Key, introKey := newKey(), newKey()
	blindedHopKey, pathKey := newKey(), newKey()

	replyPath := &sphinx.BlindedPath{
		IntroductionPoint: introKey.PubKey(),
		BlindingPoint:     pathKey.PubKey(),
		BlindedHops: []*sphinx.BlindedHopInfo{
			{
				BlindedNodePub: blindedHopKey.PubKey(),
				CipherText:     []byte{1, 2, 3},
			},
		},
	}

	hop0 := route.NewVertex(hop0Key.PubKey())
	intro := route.NewVertex(introKey.PubKey())

	t.Run("peer introduction node", func(t *testing.T) {
		t.Parallel()

		info, err := BuildForwardPathToBlinded(
			[]route.Vertex{intro}, replyPath,
		)
		require.NoError(t, err)
		require.Same(t, replyPath, info.Path)
	})

	t.Run("route ends at another node", func(t *testing.T) {
		t.Parallel()

		routes := [][]route.Vertex{{hop0}, {intro, hop0}}
		for _, routeHops := range routes {
			_, err := BuildForwardPathToBlinded(
				routeHops, replyPath,
			)
			require.ErrorIs(t, err, errRouteEndsElsewhere)
		}
	})

	t.Run("two cleartext hops", func(t *testing.T) {
		t.Parallel()

		hop1Key := newKey()
		hop1 := route.NewVertex(hop1Key.PubKey())

		info, err := BuildForwardPathToBlinded(
			[]route.Vertex{hop0, hop1, intro}, replyPath,
		)
		require.NoError(t, err)

		path := info.Path
		require.True(
			t, path.IntroductionPoint.IsEqual(hop0Key.PubKey()),
		)

		// Two cleartext hops and the one blinded hop.
		require.Len(t, path.BlindedHops, 3)
		require.Same(t, replyPath.BlindedHops[0], path.BlindedHops[2])

		// Each cleartext hop names the next node. Only the last one
		// switches to the reply path's path key.
		hop0Data, hop1PathKey := decryptHop(
			t, hop0Key, path.BlindingPoint, path.BlindedHops[0],
		)
		require.True(t, hop0Data.NextNodeID.IsSome())
		hop0Data.NextNodeID.WhenSome(func(
			r tlv.RecordT[tlv.TlvType4, *btcec.PublicKey]) {

			require.True(t, r.Val.IsEqual(hop1Key.PubKey()))
		})
		require.True(t, hop0Data.NextBlindingOverride.IsNone())

		hop1Data, _ := decryptHop(
			t, hop1Key, hop1PathKey, path.BlindedHops[1],
		)
		require.True(t, hop1Data.NextNodeID.IsSome())
		hop1Data.NextNodeID.WhenSome(func(
			r tlv.RecordT[tlv.TlvType4, *btcec.PublicKey]) {

			require.True(t, r.Val.IsEqual(introKey.PubKey()))
		})
		require.True(t, hop1Data.NextBlindingOverride.IsSome())
		hop1Data.NextBlindingOverride.WhenSome(func(
			r tlv.RecordT[tlv.TlvType8, *btcec.PublicKey]) {

			require.True(t, r.Val.IsEqual(pathKey.PubKey()))
		})
	})
}

// staticRoute returns a route search that expects the introduction node want
// and returns hops. A nil hops makes the search fail.
func staticRoute(t *testing.T, want route.Vertex,
	hops []route.Vertex) RouteToIntroNode {

	return func(_ context.Context,
		introNode route.Vertex) ([]route.Vertex, error) {

		require.Equal(t, want, introNode)
		if hops == nil {
			return nil, errors.New("no route")
		}

		return hops, nil
	}
}

// decryptHop decrypts the route data of a blinded hop with the node key and
// returns it with the path key of the next hop.
func decryptHop(t *testing.T, nodeKey *btcec.PrivateKey,
	pathKey *btcec.PublicKey,
	hop *sphinx.BlindedHopInfo) (*record.BlindedRouteData,
	*btcec.PublicKey) {

	t.Helper()

	router := sphinx.NewRouter(
		&sphinx.PrivKeyECDH{PrivKey: nodeKey},
		sphinx.NewNoOpReplayLog(),
	)

	plainText, err := router.DecryptBlindedHopData(
		pathKey, hop.CipherText,
	)
	require.NoError(t, err)

	data, err := record.DecodeBlindedRouteData(bytes.NewReader(plainText))
	require.NoError(t, err)

	nextPathKey, err := router.NextEphemeral(pathKey)
	require.NoError(t, err)

	return data, nextPathKey
}

// TestServerOnionReplierRoute verifies that the replier sends over the route to
// the reply path's introduction node, and sends directly without a route.
func TestServerOnionReplierRoute(t *testing.T) {
	t.Parallel()

	replyPath := newTestReplyPath(t, 1)
	intro := route.NewVertex(replyPath.IntroductionPoint)

	hop0Key, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	hop0 := route.NewVertex(hop0Key.PubKey())

	tests := []struct {
		name string

		// route is the route that findRoute returns. A nil route
		// makes findRoute fail.
		route []route.Vertex

		wantPeer [33]byte

		// wantReplyPathKey states whether the first hop receives the
		// reply path's path key. A routed send hides it behind the
		// path key of the cleartext route.
		wantReplyPathKey bool

		wantErr bool
	}{
		{
			name:             "routed send",
			route:            []route.Vertex{hop0, intro},
			wantPeer:         hop0,
			wantReplyPathKey: false,
		},
		{
			name:             "no route sends directly",
			route:            nil,
			wantPeer:         intro,
			wantReplyPathKey: true,
		},
		{
			name:    "invalid route hop",
			route:   []route.Vertex{{}, intro},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sender := &mockOnionSender{}
			findRoute := staticRoute(t, intro, tc.route)
			replier := NewServerOnionReplier(sender, findRoute)

			err := replier.SendInvoiceReply(
				t.Context(), []byte{0x01}, replyPath,
			)
			if tc.wantErr {
				require.Error(t, err)
				require.Empty(t, sender.peers)

				return
			}
			require.NoError(t, err)
			require.Equal(t, [][33]byte{tc.wantPeer}, sender.peers)
			require.Equal(
				t, tc.wantReplyPathKey,
				sender.pathKeys[0].IsEqual(
					replyPath.BlindingPoint,
				),
			)
		})
	}
}

// mockOnionSender records the onion messages it sends.
type mockOnionSender struct {
	peers    [][33]byte
	pathKeys []*btcec.PublicKey
	onions   [][]byte
}

func (m *mockOnionSender) SendOnionMessage(_ context.Context,
	peerPub [33]byte, pathKey *btcec.PublicKey, onion []byte) error {

	m.peers = append(m.peers, peerPub)
	m.pathKeys = append(m.pathKeys, pathKey)
	m.onions = append(m.onions, onion)

	return nil
}
