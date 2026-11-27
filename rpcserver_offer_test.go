package lnd

import (
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/chainreg"
	"github.com/lightningnetwork/lnd/lnrpc/devrpc"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// TestDecodeOfferWithoutOfferStore verifies that DecodeOffer works when the
// node runs without BOLT 12 offers.
func TestDecodeOfferWithoutOfferStore(t *testing.T) {
	t.Parallel()

	issuerKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	offer := &bolt12.Offer{
		OfferDescription: tlv.SomeRecordT(
			tlv.NewPrimitiveRecord[tlv.TlvType10](
				tlv.Blob("coffee"),
			),
		),
		OfferIssuerID: tlv.SomeRecordT(
			tlv.NewPrimitiveRecord[tlv.TlvType22](
				issuerKey.PubKey(),
			),
		),
	}
	encoded, err := bolt12.EncodeOfferString(offer)
	require.NoError(t, err)

	rpc := &rpcServer{
		server: &server{
			cfg: &Config{
				ActiveNetParams: chainreg.BitcoinMainNetParams,
			},
		},
	}

	resp, err := rpc.DecodeOffer(
		t.Context(), &devrpc.DecodeOfferRequest{Offer: encoded},
	)
	require.NoError(t, err)
	require.NotEmpty(t, resp.OfferHash)
}
