package models

import (
	"bytes"
	"image/color"
	"net"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/lightningnetwork/lnd/tor"
	"github.com/stretchr/testify/require"
)

// newTestKey generates a fresh private key for tests.
func newTestKey(t *testing.T) *btcec.PrivateKey {
	t.Helper()
	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	return key
}

// pubVertex returns the compressed-public-key route.Vertex for a key.
func pubVertex(key *btcec.PrivateKey) route.Vertex {
	var v route.Vertex
	copy(v[:], key.PubKey().SerializeCompressed())
	return v
}

// ecdsaSigBytes signs a 32-byte hash with an ECDSA key and returns DER bytes.
func ecdsaSigBytes(t *testing.T, key *btcec.PrivateKey, hash [32]byte) []byte {
	t.Helper()
	sig := ecdsa.Sign(key, hash[:])
	return sig.Serialize()
}

// schnorrSigBytes signs a 32-byte hash with a Schnorr key and returns 64 bytes.
func schnorrSigBytes(t *testing.T, key *btcec.PrivateKey,
	hash [32]byte) []byte {

	t.Helper()
	sig, err := schnorr.Sign(key, hash[:])
	require.NoError(t, err)

	return sig.Serialize()
}

// TestNodeAnnouncementV1UnsignedRoundTrip verifies that a v1 Node can
// reconstruct an unsigned NodeAnnouncement1 with all fields intact.
func TestNodeAnnouncementV1UnsignedRoundTrip(t *testing.T) {
	t.Parallel()

	key := newTestKey(t)
	pub := pubVertex(key)
	addr := &net.TCPAddr{IP: net.ParseIP("1.2.3.4"), Port: 9735}
	ts := time.Unix(1_000_000, 0).UTC()

	node := NewV1Node(pub, &NodeV1Fields{
		LastUpdate:      ts,
		Addresses:       []net.Addr{addr},
		Alias:           "alice",
		Color:           color.RGBA{R: 1, G: 2, B: 3},
		Features:        lnwire.EmptyFeatureVector().RawFeatureVector,
		ExtraOpaqueData: []byte{0xde, 0xad},
	})

	ann, err := node.WireNodeAnnouncement(false)
	require.NoError(t, err)

	ann1, ok := ann.(*lnwire.NodeAnnouncement1)
	require.True(t, ok, "expected *NodeAnnouncement1")
	require.Equal(t, pub, route.Vertex(ann1.NodeID))
	require.Equal(t, "alice", ann1.Alias.String())
	require.Equal(t, color.RGBA{R: 1, G: 2, B: 3}, ann1.RGBColor)
	require.Equal(t, uint32(ts.Unix()), ann1.Timestamp)
	require.EqualValues(t, []byte{0xde, 0xad}, ann1.ExtraOpaqueData)
	require.Len(t, ann1.Addresses, 1)
}

// TestNodeAnnouncementV1SignedRoundTrip verifies that NodeAnnouncement includes
// the stored ECDSA signature for v1 when signed=true.
func TestNodeAnnouncementV1SignedRoundTrip(t *testing.T) {
	t.Parallel()

	key := newTestKey(t)
	pub := pubVertex(key)
	sigBytes := ecdsaSigBytes(t, key, [32]byte{0x01})

	node := NewV1Node(pub, &NodeV1Fields{
		LastUpdate:   time.Now(),
		AuthSigBytes: sigBytes,
		Features:     lnwire.EmptyFeatureVector().RawFeatureVector,
	})

	ann, err := node.WireNodeAnnouncement(true)
	require.NoError(t, err)

	ann1, ok := ann.(*lnwire.NodeAnnouncement1)
	require.True(t, ok)
	require.Equal(t, sigBytes, ann1.Signature.ToSignatureBytes())
}

// TestNodeAnnouncementV2UnsignedRoundTrip verifies that a v2 Node can
// reconstruct an unsigned NodeAnnouncement2 with all core fields intact.
func TestNodeAnnouncementV2UnsignedRoundTrip(t *testing.T) {
	t.Parallel()

	key := newTestKey(t)
	pub := pubVertex(key)

	node := NewV2Node(pub, &NodeV2Fields{
		LastBlockHeight:   42,
		Alias:             fn.Some("bob"),
		Color:             fn.Some(color.RGBA{R: 10, G: 20, B: 30}),
		Features:          lnwire.EmptyFeatureVector().RawFeatureVector,
		ExtraSignedFields: map[uint64][]byte{9999: {0xab}},
	})

	ann, err := node.WireNodeAnnouncement(false)
	require.NoError(t, err)

	ann2, ok := ann.(*lnwire.NodeAnnouncement2)
	require.True(t, ok, "expected *NodeAnnouncement2")
	require.Equal(t, pub, route.Vertex(ann2.NodeID.Val))
	require.EqualValues(t, 42, ann2.BlockHeight.Val)
	require.EqualValues(
		t, map[uint64][]byte{9999: {0xab}}, ann2.ExtraSignedFields,
	)

	aliasOpt := ann2.Alias.ValOpt()
	require.True(t, aliasOpt.IsSome())
	aliasOpt.WhenSome(func(a lnwire.NodeAlias2) {
		require.Equal(t, "bob", string(a))
	})

	colorOpt := ann2.Color.ValOpt()
	require.True(t, colorOpt.IsSome())
	colorOpt.WhenSome(func(c lnwire.Color) {
		require.Equal(t, color.RGBA{R: 10, G: 20, B: 30}, color.RGBA(c))
	})
}

// TestNodeAnnouncementV2SignedRoundTrip verifies that NodeAnnouncement2
// includes the stored Schnorr signature when signed=true.
func TestNodeAnnouncementV2SignedRoundTrip(t *testing.T) {
	t.Parallel()

	key := newTestKey(t)
	pub := pubVertex(key)
	sigBytes := schnorrSigBytes(t, key, [32]byte{0x02})

	node := NewV2Node(pub, &NodeV2Fields{
		LastBlockHeight: 10,
		Signature:       sigBytes,
		Features:        lnwire.EmptyFeatureVector().RawFeatureVector,
	})

	ann, err := node.WireNodeAnnouncement(true)
	require.NoError(t, err)

	ann2, ok := ann.(*lnwire.NodeAnnouncement2)
	require.True(t, ok)
	require.Equal(t, sigBytes, ann2.Signature.Val.ToSignatureBytes())
}

// TestNodeAnnouncementV2AddressCategorization verifies that addresses of
// different types are placed into the correct TLV fields on NodeAnnouncement2.
func TestNodeAnnouncementV2AddressCategorization(t *testing.T) {
	t.Parallel()

	key := newTestKey(t)
	pub := pubVertex(key)

	ipv4Addr := &net.TCPAddr{IP: net.ParseIP("1.2.3.4").To4(), Port: 9735}
	ipv6Addr := &net.TCPAddr{IP: net.ParseIP("::1"), Port: 9736}
	torAddr := &tor.OnionAddr{
		OnionService: "aaaaaaaaaaaaaaaaaaaaaaaaaaaa" +
			"aaaaaaaaaaaaaaaaaaaaaaaaaaaa.onion",
		Port: 9737,
	}
	dnsAddr := &lnwire.DNSAddress{Hostname: "example.com", Port: 9738}

	node := NewV2Node(pub, &NodeV2Fields{
		Features:  lnwire.EmptyFeatureVector().RawFeatureVector,
		Addresses: []net.Addr{ipv4Addr, ipv6Addr, torAddr, dnsAddr},
	})

	ann, err := node.WireNodeAnnouncement(false)
	require.NoError(t, err)

	ann2, ok := ann.(*lnwire.NodeAnnouncement2)
	require.True(t, ok)

	ann2.IPV4Addrs.ValOpt().WhenSome(func(addrs lnwire.IPV4Addrs) {
		require.Len(t, addrs, 1)
		require.Equal(t, ipv4Addr.Port, addrs[0].Port)
	})
	require.True(t, ann2.IPV4Addrs.ValOpt().IsSome(), "expected ipv4 addrs")

	ann2.IPV6Addrs.ValOpt().WhenSome(func(addrs lnwire.IPV6Addrs) {
		require.Len(t, addrs, 1)
		require.Equal(t, ipv6Addr.Port, addrs[0].Port)
	})
	require.True(t, ann2.IPV6Addrs.ValOpt().IsSome(), "expected ipv6 addrs")

	ann2.TorV3Addrs.ValOpt().WhenSome(func(addrs lnwire.TorV3Addrs) {
		require.Len(t, addrs, 1)
		require.Equal(t, torAddr.Port, addrs[0].Port)
	})
	require.True(t, ann2.TorV3Addrs.ValOpt().IsSome(), "expected tor addrs")

	ann2.DNSHostNames.ValOpt().WhenSome(func(d lnwire.DNSAddrs) {
		require.Len(t, d, 1)
		require.Equal(t, dnsAddr.Hostname, d[0].Hostname)
		require.Equal(t, dnsAddr.Port, d[0].Port)
	})
	require.True(
		t, ann2.DNSHostNames.ValOpt().IsSome(), "expected dns addr",
	)
}

// TestNodeFromWireAnnouncementV1 verifies a NodeAnnouncement1 is parsed into
// a v1 Node with all fields correctly mapped.
func TestNodeFromWireAnnouncementV1(t *testing.T) {
	t.Parallel()

	key := newTestKey(t)
	var pubBytes [33]byte
	copy(pubBytes[:], key.PubKey().SerializeCompressed())

	rawSig := ecdsaSigBytes(t, key, [32]byte{0x03})
	wireSig, err := lnwire.NewSigFromECDSARawSignature(rawSig)
	require.NoError(t, err)

	alias, err := lnwire.NewNodeAlias("carol")
	require.NoError(t, err)

	ann1 := &lnwire.NodeAnnouncement1{
		Signature: wireSig,
		Features:  lnwire.EmptyFeatureVector().RawFeatureVector,
		Timestamp: uint32(1_000_000),
		NodeID:    pubBytes,
		RGBColor:  color.RGBA{R: 5, G: 6, B: 7},
		Alias:     alias,
		Addresses: []net.Addr{
			&net.TCPAddr{IP: net.ParseIP("9.8.7.6"), Port: 9735},
		},
		ExtraOpaqueData: []byte{0xff},
	}

	node, err := NodeFromWireAnnouncement(ann1)
	require.NoError(t, err)
	require.Equal(t, lnwire.GossipVersion1, node.Version)
	require.EqualValues(t, pubBytes, node.PubKeyBytes)
	require.Equal(t, "carol", node.Alias.UnwrapOr(""))
	require.Equal(
		t, color.RGBA{R: 5, G: 6, B: 7},
		node.Color.UnwrapOr(color.RGBA{}),
	)
	require.Equal(t, rawSig, node.AuthSigBytes)
	require.True(t, node.HaveAnnouncement())

	// Round-trip back to wire should yield a v1 announcement.
	roundTripped, err := node.WireNodeAnnouncement(true)
	require.NoError(t, err)
	_, ok := roundTripped.(*lnwire.NodeAnnouncement1)
	require.True(t, ok, "round-trip should produce *NodeAnnouncement1")
}

// TestNodeFromWireAnnouncementV2 verifies a NodeAnnouncement2 is parsed into
// a v2 Node with all fields correctly mapped.
func TestNodeFromWireAnnouncementV2(t *testing.T) {
	t.Parallel()

	key := newTestKey(t)
	var pubBytes [33]byte
	copy(pubBytes[:], key.PubKey().SerializeCompressed())

	rawSig := schnorrSigBytes(t, key, [32]byte{0x04})
	wireSig, err := lnwire.NewSigFromSchnorrRawSignature(rawSig)
	require.NoError(t, err)

	ann2 := &lnwire.NodeAnnouncement2{
		Features: tlv.NewRecordT[tlv.TlvType0](
			*lnwire.EmptyFeatureVector().RawFeatureVector,
		),
		BlockHeight: tlv.NewPrimitiveRecord[tlv.TlvType2](uint32(100)),
		NodeID: tlv.NewPrimitiveRecord[tlv.TlvType4, [33]byte](
			pubBytes,
		),
		Signature: tlv.NewRecordT[tlv.TlvType240](wireSig),
	}

	node, err := NodeFromWireAnnouncement(ann2)
	require.NoError(t, err)
	require.Equal(t, lnwire.GossipVersion2, node.Version)
	require.EqualValues(t, pubBytes, node.PubKeyBytes)
	require.EqualValues(t, 100, node.LastBlockHeight)
	require.Equal(t, rawSig, node.AuthSigBytes)
	require.True(t, node.HaveAnnouncement())

	// Round-trip back to wire should yield a v2 announcement.
	roundTripped, err := node.WireNodeAnnouncement(true)
	require.NoError(t, err)
	_, ok := roundTripped.(*lnwire.NodeAnnouncement2)
	require.True(t, ok, "round-trip should produce *NodeAnnouncement2")
}

// TestNodeHaveAnnouncementAndPubKey verifies HaveAnnouncement behaviour and
// that PubKey parses the node's key.
func TestNodeHaveAnnouncementAndPubKey(t *testing.T) {
	t.Parallel()

	key := newTestKey(t)
	pub := pubVertex(key)

	shell := NewShellNode(lnwire.GossipVersion1, pub)
	require.False(t, shell.HaveAnnouncement())

	pubKey, err := shell.PubKey()
	require.NoError(t, err)
	require.True(t, key.PubKey().IsEqual(pubKey))

	// After adding a signature, HaveAnnouncement returns true.
	shell.AuthSigBytes = []byte{0x01}
	require.True(t, shell.HaveAnnouncement())
}

// TestNodeAnnouncementUnsignedNoSigRequired verifies that unsigned
// announcements succeed even when no signature is stored, and that
// signed=true correctly fails in that case.
func TestNodeAnnouncementUnsignedNoSigRequired(t *testing.T) {
	t.Parallel()

	key := newTestKey(t)
	pub := pubVertex(key)

	// Shell node has no signature.
	node := NewShellNode(lnwire.GossipVersion1, pub)
	require.False(t, node.HaveAnnouncement())

	_, err := node.WireNodeAnnouncement(false)
	require.NoError(t, err)

	// Requesting signed=true must fail when no sig is stored.
	_, err = node.WireNodeAnnouncement(true)
	require.ErrorContains(t, err, "does not have node announcement")
}

// TestNodeAnnouncementWithoutSignature asserts that requesting the signed
// announcement of a node that has none fails with a clear error, both through
// the v1-only NodeAnnouncement and the version-aware WireNodeAnnouncement,
// rather than with an error from parsing the missing signature.
func TestNodeAnnouncementWithoutSignature(t *testing.T) {
	t.Parallel()

	node := NewShellNode(lnwire.GossipVersion1, pubVertex(newTestKey(t)))
	require.False(t, node.HaveAnnouncement())

	_, err := node.NodeAnnouncement(true)
	require.ErrorContains(t, err, "node does not have node announcement")

	_, err = node.WireNodeAnnouncement(true)
	require.ErrorContains(t, err, "node does not have node announcement")

	// Without a signature requested, the unsigned announcement can still
	// be built.
	ann, err := node.NodeAnnouncement(false)
	require.NoError(t, err)
	require.Equal(t, node.PubKeyBytes, ann.NodeID)
}

// TestWireNodeAnnouncementV2KeepsOnlyTorV3 asserts that building a v2 node
// announcement drops onion addresses other than tor v3, since gossip v2 only
// carries tor v3 addresses, and keeps the tor v3 ones.
func TestWireNodeAnnouncementV2KeepsOnlyTorV3(t *testing.T) {
	t.Parallel()

	// A tor v2 onion service has 16 base32 characters and a tor v3 one 56,
	// each followed by ".onion".
	torV2 := &tor.OnionAddr{
		OnionService: strings.Repeat("a", 16) + ".onion",
		Port:         9735,
	}
	torV3 := &tor.OnionAddr{
		OnionService: strings.Repeat("b", 56) + ".onion",
		Port:         9736,
	}
	require.Len(t, torV2.OnionService, tor.V2Len)
	require.Len(t, torV3.OnionService, tor.V3Len)

	node := NewV2Node(pubVertex(newTestKey(t)), &NodeV2Fields{
		Features:  lnwire.NewRawFeatureVector(),
		Addresses: []net.Addr{torV2, torV3},
	})

	ann, err := node.WireNodeAnnouncement(false)
	require.NoError(t, err)

	ann2, ok := ann.(*lnwire.NodeAnnouncement2)
	require.True(t, ok)

	// Only the tor v3 address may make it into the announcement.
	var kept []string
	ann2.TorV3Addrs.ValOpt().WhenSome(func(addrs lnwire.TorV3Addrs) {
		for _, addr := range addrs {
			kept = append(kept, addr.OnionService)
		}
	})
	require.Equal(t, []string{torV3.OnionService}, kept)
}

// TestWireNodeAnnouncementV2RejectsUnencodableAddrs asserts that building a v2
// node announcement fails for an address that it can't encode, rather than
// dropping the address and with it the validity of a signed announcement.
func TestWireNodeAnnouncementV2RejectsUnencodableAddrs(t *testing.T) {
	t.Parallel()

	torV2 := &tor.OnionAddr{
		OnionService: strings.Repeat("a", 16) + ".onion",
		Port:         9735,
	}

	tests := []struct {
		name   string
		addr   net.Addr
		signed bool
	}{
		{
			// A ":9735" listen address has no IP.
			name: "tcp address without ip",
			addr: &net.TCPAddr{Port: 9735},
		},
		{
			name: "unsupported address type",
			addr: &lnwire.OpaqueAddrs{Payload: []byte{0x01}},
		},
		{
			// Only the signed announcement rejects a non-v3 onion
			// address, the unsigned one drops it, see
			// TestWireNodeAnnouncementV2KeepsOnlyTorV3.
			name:   "tor v2 address in signed announcement",
			addr:   torV2,
			signed: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			node := NewV2Node(
				pubVertex(newTestKey(t)), &NodeV2Fields{
					Features:  lnwire.NewRawFeatureVector(),
					Addresses: []net.Addr{test.addr},
					Signature: []byte{0x01},
				},
			)

			_, err := node.WireNodeAnnouncement(test.signed)
			require.Error(t, err)
		})
	}
}

// TestNodeAnnouncementV2FullRoundTrip asserts that a v2 node announcement with
// every wire field set survives the conversion into a Node and back with the
// exact bytes the sender signed.
//
// The fixture is checked by reflection to have every field of
// lnwire.NodeAnnouncement2 set, so that a wire field added later fails this
// test until the fixture sets it, and with it the round trip that checks
// whether the conversion carries the new field.
func TestNodeAnnouncementV2FullRoundTrip(t *testing.T) {
	t.Parallel()

	key := newTestKey(t)
	rawSig := schnorrSigBytes(t, key, [32]byte{0x05})
	wireSig, err := lnwire.NewSigFromSchnorrRawSignature(rawSig)
	require.NoError(t, err)

	ann := &lnwire.NodeAnnouncement2{
		Features: tlv.NewRecordT[tlv.TlvType0](
			*lnwire.NewRawFeatureVector(
				lnwire.GossipQueriesOptional,
			),
		),
		BlockHeight: tlv.NewPrimitiveRecord[tlv.TlvType2](uint32(800)),
		NodeID: tlv.NewPrimitiveRecord[tlv.TlvType4, [33]byte](
			pubVertex(key),
		),
		Signature: tlv.NewRecordT[tlv.TlvType240](wireSig),
		ExtraSignedFields: lnwire.ExtraSignedFields{
			101: {0x01, 0x02},
		},
	}
	ann.Color = tlv.SomeRecordT(
		tlv.NewRecordT[tlv.TlvType1](lnwire.Color{R: 1, G: 2, B: 3}),
	)
	ann.Alias = tlv.SomeRecordT(
		tlv.NewRecordT[tlv.TlvType3](lnwire.NodeAlias2("alice")),
	)

	// The decoders hand back IPv4 addresses in their 4 byte form and IPv6
	// addresses in their 16 byte form, so use the same here.
	ann.IPV4Addrs = tlv.SomeRecordT(
		tlv.NewRecordT[tlv.TlvType5](lnwire.IPV4Addrs{
			{IP: net.ParseIP("1.2.3.4").To4(), Port: 9735},
		}),
	)
	ann.IPV6Addrs = tlv.SomeRecordT(
		tlv.NewRecordT[tlv.TlvType7](lnwire.IPV6Addrs{
			{IP: net.ParseIP("2001:db8::1"), Port: 9736},
		}),
	)
	ann.TorV3Addrs = tlv.SomeRecordT(
		tlv.NewRecordT[tlv.TlvType9](lnwire.TorV3Addrs{
			{
				OnionService: strings.Repeat("b", 56) +
					".onion",
				Port: 9737,
			},
		}),
	)
	ann.DNSHostNames = tlv.SomeRecordT(
		tlv.NewRecordT[tlv.TlvType11](lnwire.DNSAddrs{
			{Hostname: "example.com", Port: 9738},
		}),
	)

	// Every field of the wire message must be set in the fixture.
	fields := reflect.ValueOf(ann).Elem()
	for i := range fields.NumField() {
		require.Falsef(
			t, fields.Field(i).IsZero(), "fixture leaves field "+
				"%s of lnwire.NodeAnnouncement2 unset",
			fields.Type().Field(i).Name,
		)
	}

	node, err := NodeFromWireAnnouncement(ann)
	require.NoError(t, err)

	rebuilt, err := node.WireNodeAnnouncement(true)
	require.NoError(t, err)

	var want, got bytes.Buffer
	require.NoError(t, ann.Encode(&want, 0))
	require.NoError(t, rebuilt.Encode(&got, 0))
	require.Equal(t, want.Bytes(), got.Bytes())
}
