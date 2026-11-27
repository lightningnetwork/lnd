package lnd

import (
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// TestMarshalOfferPaths verifies that an offer path keeps its introduction
// node as bytes. A path that starts at a short-channel-id direction must not
// be dropped.
func TestMarshalOfferPaths(t *testing.T) {
	t.Parallel()

	blind, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	hop, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	intro, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	scid, err := lnwire.NewSciddirIntro(0x00, [8]byte{1, 2, 3})
	require.NoError(t, err)

	pubIntro, err := lnwire.NewPubkeyIntro(intro.PubKey())
	require.NoError(t, err)

	paths := []lnwire.BlindedPath{
		{
			IntroductionNode: scid,
			BlindingPoint:    blind.PubKey(),
			Hops: []lnwire.BlindedHop{{
				BlindedNodeID: hop.PubKey(),
				EncryptedData: []byte{4, 5},
			}},
		},
		{
			IntroductionNode: pubIntro,
			BlindingPoint:    blind.PubKey(),
			Hops: []lnwire.BlindedHop{{
				BlindedNodeID: hop.PubKey(),
				EncryptedData: []byte{6, 7},
			}},
		},
	}

	offer := &bolt12.Offer{
		OfferPaths: tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType16](lnwire.BlindedPaths{
				Paths: paths,
			}),
		),
	}

	got := marshalOfferPaths(offer)
	require.Len(t, got, 2)

	require.Equal(t, scid.Bytes(), got[0].IntroductionNode)
	require.Len(t, got[0].IntroductionNode, 9)
	require.Equal(t, blind.PubKey().SerializeCompressed(),
		got[0].BlindingPoint)
	require.Len(t, got[0].BlindedHops, 1)
	require.Equal(t, hop.PubKey().SerializeCompressed(),
		got[0].BlindedHops[0].BlindedNode)
	require.Equal(t, []byte{4, 5}, got[0].BlindedHops[0].EncryptedData)

	require.Equal(t, intro.PubKey().SerializeCompressed(),
		got[1].IntroductionNode)
}
