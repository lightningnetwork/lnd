package invoicesrpc

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/zpay32"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
)

// testPreimage is a deterministic preimage used across tests.
var testPreimage = lntypes.Preimage{
	0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08,
	0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f, 0x10,
	0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18,
	0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f, 0x20,
}

// TestCreateRPCInvoiceNoPayReq verifies that an invoice without a BOLT 11
// payment request takes its payment hash from the preimage, and has none
// without a preimage.
func TestCreateRPCInvoiceNoPayReq(t *testing.T) {
	t.Parallel()

	preimage := testPreimage
	hash := preimage.Hash()

	tests := []struct {
		name     string
		bolt12   bool
		preimage *lntypes.Preimage
		wantHash []byte
	}{
		{
			name:     "keysend",
			preimage: &preimage,
			wantHash: hash[:],
		},
		{
			name:   "bolt12 without preimage",
			bolt12: true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			features := lnwire.EmptyFeatureVector()
			inv := &invoices.Invoice{
				IsBolt12: test.bolt12,
				Terms: invoices.ContractTerm{
					PaymentPreimage: test.preimage,
					Features:        features,
				},
			}

			rpcInv, err := CreateRPCInvoice(
				inv, &chaincfg.MainNetParams,
			)
			require.NoError(t, err)
			require.Equal(t, test.wantHash, rpcInv.RHash)
		})
	}
}

// TestCreateRPCInvoiceBolt12Detail verifies that a BOLT 12 invoice shows its
// offer hash, payer id and quantity, and that a BOLT 11 invoice shows none.
func TestCreateRPCInvoiceBolt12Detail(t *testing.T) {
	t.Parallel()

	offerHash := bytes.Repeat([]byte{0xab}, 32)
	payerID := []byte{0x03, 0x02}

	tests := []struct {
		name       string
		bolt12     bool
		payerNote  []byte
		wantDetail *lnrpc.OfferInvoiceDetail
	}{
		{
			name:      "bolt12",
			bolt12:    true,
			payerNote: []byte("tip"),
			wantDetail: &lnrpc.OfferInvoiceDetail{
				OfferHash:     offerHash,
				InvreqPayerId: payerID,
				Quantity:      3,
				PayerNote:     "tip",
			},
		},
		{
			// A proto string must be valid UTF-8, and the codec
			// does not check the note.
			name:      "payer note not UTF-8",
			bolt12:    true,
			payerNote: []byte{'a', 0xff},
			wantDetail: &lnrpc.OfferInvoiceDetail{
				OfferHash:     offerHash,
				InvreqPayerId: payerID,
				Quantity:      3,
				PayerNote:     "a\uFFFD",
			},
		},
		{
			name: "bolt11",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			preimage := testPreimage
			features := lnwire.EmptyFeatureVector()
			inv := &invoices.Invoice{
				IsBolt12:        test.bolt12,
				OfferHash:       offerHash,
				InvreqPayerID:   payerID,
				InvreqQuantity:  3,
				InvreqPayerNote: test.payerNote,
				Terms: invoices.ContractTerm{
					PaymentPreimage: &preimage,
					Features:        features,
				},
			}

			rpcInv, err := CreateRPCInvoice(
				inv, &chaincfg.MainNetParams,
			)
			require.NoError(t, err)

			if test.wantDetail == nil {
				require.Nil(t, rpcInv.Bolt12Detail)

				return
			}
			require.True(t, proto.Equal(
				test.wantDetail, rpcInv.Bolt12Detail,
			))

			_, err = proto.Marshal(rpcInv)
			require.NoError(t, err)
		})
	}
}

// TestCreateRPCInvoiceBolt12 verifies that a BOLT 12 invoice converts to an
// RPC invoice. Its lni1 payment request is not a BOLT 11 string, so the
// conversion must take the payment hash from the preimage.
func TestCreateRPCInvoiceBolt12(t *testing.T) {
	t.Parallel()

	const payReq = "lni1qqgsqvgnwgcg35z6ee2h3yczraddm72xrfua9uve2rlrm9" +
		"deu7xyfzr"

	// The conversion would fail if it decoded the string as BOLT 11.
	_, err := zpay32.Decode(payReq, &chaincfg.MainNetParams)
	require.Error(t, err)

	var preimage lntypes.Preimage
	preimage[0] = 0x12

	invoice := &invoices.Invoice{
		PaymentRequest: []byte(payReq),
		IsBolt12:       true,
		Terms: invoices.ContractTerm{
			PaymentPreimage: &preimage,
			Value:           lnwire.MilliSatoshi(10000),
			Features: lnwire.NewFeatureVector(
				lnwire.NewRawFeatureVector(
					lnwire.MPPOptional,
				), lnwire.Features,
			),
		},
	}

	rpcInvoice, err := CreateRPCInvoice(invoice, &chaincfg.MainNetParams)
	require.NoError(t, err)

	hash := preimage.Hash()
	require.Equal(t, hash[:], rpcInvoice.RHash)
	require.Equal(t, payReq, rpcInvoice.PaymentRequest)
	require.EqualValues(t, 10000, rpcInvoice.ValueMsat)
}

// TestCreateRPCInvoiceLegacyDescription uses a signed payment request
// created by the previous encoder with a multiline description.
func TestCreateRPCInvoiceLegacyDescription(t *testing.T) {
	t.Parallel()

	const paymentRequest = "lnbc1pvjluezpp5" +
		"quqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqqq" +
		"qqqqqqqqqqqdqhd3jkwctr0y9xjmnkda5kxegdrgpr3ns2ve86upu3xj" +
		"z36e2cgn4nplrddldup6sexfncx740hnqepaf5s8hl6vj7w5lzhc5y0g" +
		"ehzmdv0tk487cekp6gxv52s4sg3cp8n0duu"
	const memo = "legacy\ninvoice"

	net := &chaincfg.MainNetParams
	decoded, err := zpay32.Decode(paymentRequest, net)
	require.NoError(t, err)
	require.Equal(t, memo, *decoded.Description)

	stored := &invoices.Invoice{
		Memo:           []byte(memo),
		PaymentRequest: []byte(paymentRequest),
		Terms: invoices.ContractTerm{
			Features: lnwire.NewFeatureVector(nil, lnwire.Features),
		},
	}

	rpcInvoice, err := CreateRPCInvoice(stored, net)
	require.NoError(t, err)
	require.Equal(t, paymentRequest, rpcInvoice.PaymentRequest)
	require.Equal(t, memo, rpcInvoice.Memo)
	hash := [32]byte{7}
	require.Equal(t, hash[:], rpcInvoice.RHash)
}

// TestCreateRPCInvoiceUndecodableRequest verifies that an invoice whose stored
// payment request no longer decodes still converts to an RPC invoice. A request
// written by an earlier version can fail the current decoder, for example
// when it has a description that is not valid UTF-8. This version no longer
// writes such a request, and building one needs the package's unexported
// encoder, so this test covers the fallback branch with a request that fails
// to decode rather than a historically stored one. The stored preimage
// supplies the payment hash, and no error is raised.
func TestCreateRPCInvoiceUndecodableRequest(t *testing.T) {
	t.Parallel()

	// The stored request fails to decode. Its exact content does not
	// matter for the fallback, so a truncated request stands in for one
	// the current decoder rejects.
	const payReq = "lnbc1"

	_, err := zpay32.Decode(payReq, &chaincfg.MainNetParams)
	require.Error(t, err)

	var preimage lntypes.Preimage
	preimage[0] = 0x42

	stored := &invoices.Invoice{
		PaymentRequest: []byte(payReq),
		Terms: invoices.ContractTerm{
			PaymentPreimage: &preimage,
			Value:           lnwire.MilliSatoshi(1000),
		},
	}

	rpcInvoice, err := CreateRPCInvoice(stored, &chaincfg.MainNetParams)
	require.NoError(t, err)

	hash := preimage.Hash()
	require.Equal(t, hash[:], rpcInvoice.RHash)
	require.EqualValues(t, 1000, rpcInvoice.ValueMsat)
	require.Equal(t, payReq, rpcInvoice.PaymentRequest)
}

// TestCreateRPCInvoiceUndecodableHoldInvoice verifies the same fallback for a
// hold invoice, which stores a payment hash and no preimage. The hash is not on
// any field the decoder can reach, so the invoice is returned without one.
// A lookup by payment hash fills it in at the call site; a list call has no
// hash to fill, so a hold invoice there is listed with an empty hash.
func TestCreateRPCInvoiceUndecodableHoldInvoice(t *testing.T) {
	t.Parallel()

	const payReq = "lnbc1"

	_, err := zpay32.Decode(payReq, &chaincfg.MainNetParams)
	require.Error(t, err)

	stored := &invoices.Invoice{
		PaymentRequest: []byte(payReq),
		Terms: invoices.ContractTerm{
			Value: lnwire.MilliSatoshi(1000),
		},
	}

	rpcInvoice, err := CreateRPCInvoice(stored, &chaincfg.MainNetParams)
	require.NoError(t, err)
	require.Empty(t, rpcInvoice.RHash)
	require.EqualValues(t, 1000, rpcInvoice.ValueMsat)
}
