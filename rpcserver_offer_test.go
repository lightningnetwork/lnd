package lnd

import (
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/chainreg"
	"github.com/lightningnetwork/lnd/lnrpc/invoicesrpc"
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
		t.Context(), &invoicesrpc.DecodeOfferRequest{Offer: encoded},
	)
	require.NoError(t, err)
	require.NotEmpty(t, resp.OfferHash)
}

// TestListOffersWithoutOfferStore verifies that ListOffers returns the
// disabled error when the node runs without an offer store.
func TestListOffersWithoutOfferStore(t *testing.T) {
	t.Parallel()

	rpc := &rpcServer{server: &server{cfg: &Config{}}}

	_, err := rpc.ListOffers(t.Context(), 0, 10)
	require.ErrorIs(t, err, invoicesrpc.ErrBolt12Disabled)
}

// TestDisableOfferWithoutOfferStore verifies that DisableOffer returns the
// disabled error when the node runs without an offer store.
func TestDisableOfferWithoutOfferStore(t *testing.T) {
	t.Parallel()

	rpc := &rpcServer{server: &server{cfg: &Config{}}}

	err := rpc.DisableOffer(t.Context(), [32]byte{1})
	require.ErrorIs(t, err, invoicesrpc.ErrBolt12Disabled)
}

// TestEnableOfferWithoutOfferStore verifies that EnableOffer returns the
// disabled error when the node runs without an offer store.
func TestEnableOfferWithoutOfferStore(t *testing.T) {
	t.Parallel()

	rpc := &rpcServer{server: &server{cfg: &Config{}}}

	err := rpc.EnableOffer(t.Context(), [32]byte{1})
	require.ErrorIs(t, err, invoicesrpc.ErrBolt12Disabled)
}
