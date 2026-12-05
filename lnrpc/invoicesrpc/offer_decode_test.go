package invoicesrpc

import (
	"encoding/hex"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// TestMarshalOfferResponse verifies that every offer field reaches the RPC
// response and that the offer paths pass through without a change.
func TestMarshalOfferResponse(t *testing.T) {
	t.Parallel()

	issuerKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	chain := [32]byte{1, 2, 3}
	offer := &bolt12.Offer{
		OfferChains: tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType2](bolt12.ChainsRecord{
				Chains: [][32]byte{chain},
			}),
		),
		OfferCurrency: tlv.SomeRecordT(
			tlv.NewPrimitiveRecord[tlv.TlvType6](tlv.Blob("USD")),
		),
		OfferAmount: tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType8](bolt12.TUint64(1500)),
		),
		OfferDescription: tlv.SomeRecordT(
			tlv.NewPrimitiveRecord[tlv.TlvType10](
				tlv.Blob("coffee"),
			),
		),
		OfferFeatures: tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType12](
				*lnwire.NewRawFeatureVector(lnwire.MPPOptional),
			),
		),
		OfferAbsoluteExpiry: tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType14](bolt12.TUint64(1 << 32)),
		),
		OfferIssuer: tlv.SomeRecordT(
			tlv.NewPrimitiveRecord[tlv.TlvType18](
				tlv.Blob("alice"),
			),
		),
		OfferQuantityMax: tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType20](bolt12.TUint64(5)),
		),
		OfferIssuerID: tlv.SomeRecordT(
			tlv.NewPrimitiveRecord[tlv.TlvType22](
				issuerKey.PubKey(),
			),
		),
	}

	paths := []*lnrpc.BlindedPath{{
		IntroductionNode: []byte{1, 2, 3},
		BlindingPoint:    issuerKey.PubKey().SerializeCompressed(),
		BlindedHops: []*lnrpc.BlindedHop{{
			BlindedNode:   issuerKey.PubKey().SerializeCompressed(),
			EncryptedData: []byte{4, 5},
		}},
	}}

	resp, err := MarshalOfferResponse(offer, paths)
	require.NoError(t, err)

	expectedHash, err := bolt12.OfferHash(offer)
	require.NoError(t, err)

	require.Equal(t, expectedHash[:], resp.OfferHash)
	require.Equal(t, "coffee", resp.Description)
	require.NotNil(t, resp.AmountMsat)
	require.EqualValues(t, 1500, *resp.AmountMsat)
	require.Equal(t, "alice", resp.Issuer)
	require.NotNil(t, resp.AbsoluteExpiry)
	require.EqualValues(t, 1<<32, *resp.AbsoluteExpiry)
	require.NotNil(t, resp.QuantityMax)
	require.EqualValues(t, 5, *resp.QuantityMax)
	require.Equal(t, issuerKey.PubKey().SerializeCompressed(),
		resp.OfferIssuerId)
	require.NotEmpty(t, resp.Features)
	require.Equal(t, []string{hex.EncodeToString(chain[:])}, resp.Chains)
	require.Equal(t, "USD", resp.Currency)
	require.Equal(t, paths, resp.OfferPaths)
}

// TestMarshalOfferResponseAbsentFields verifies that an offer without the
// optional fields reports no amount, expiry or quantity.
func TestMarshalOfferResponseAbsentFields(t *testing.T) {
	t.Parallel()

	offer := &bolt12.Offer{
		OfferDescription: tlv.SomeRecordT(
			tlv.NewPrimitiveRecord[tlv.TlvType10](
				tlv.Blob("coffee"),
			),
		),
	}

	resp, err := MarshalOfferResponse(offer, nil)
	require.NoError(t, err)
	require.Nil(t, resp.AmountMsat)
	require.Nil(t, resp.AbsoluteExpiry)
	require.Nil(t, resp.QuantityMax)
	require.Empty(t, resp.OfferPaths)
}
