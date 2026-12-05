package invoicesrpc

import (
	"bytes"
	"encoding/hex"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/tlv"
)

// MarshalOfferResponse converts a decoded BOLT 12 offer into its RPC response.
// paths holds the offer paths in RPC form. It returns an error when it cannot
// compute the offer hash.
func MarshalOfferResponse(offer *bolt12.Offer,
	paths []*lnrpc.BlindedPath) (*DecodeOfferResponse, error) {

	resp := &DecodeOfferResponse{
		OfferPaths: paths,
	}

	offerHash, err := bolt12.OfferHash(offer)
	if err != nil {
		return nil, fmt.Errorf("offer hash: %w", err)
	}
	resp.OfferHash = offerHash[:]

	offer.OfferDescription.WhenSome(
		func(r tlv.RecordT[tlv.TlvType10, tlv.Blob]) {
			resp.Description = string(r.Val)
		},
	)

	offer.OfferAmount.WhenSome(
		func(r tlv.RecordT[tlv.TlvType8, bolt12.TUint64]) {
			amount := uint64(r.Val)
			resp.AmountMsat = &amount
		},
	)

	offer.OfferIssuer.WhenSome(
		func(r tlv.RecordT[tlv.TlvType18, tlv.Blob]) {
			resp.Issuer = string(r.Val)
		},
	)

	offer.OfferAbsoluteExpiry.WhenSome(
		func(r tlv.RecordT[tlv.TlvType14, bolt12.TUint64]) {
			expiry := uint64(r.Val)
			resp.AbsoluteExpiry = &expiry
		},
	)

	offer.OfferQuantityMax.WhenSome(
		func(r tlv.RecordT[tlv.TlvType20, bolt12.TUint64]) {
			quantity := uint64(r.Val)
			resp.QuantityMax = &quantity
		},
	)

	offer.OfferIssuerID.WhenSome(
		func(r tlv.RecordT[tlv.TlvType22, *btcec.PublicKey]) {
			resp.OfferIssuerId = r.Val.SerializeCompressed()
		},
	)

	offer.OfferFeatures.WhenSome(
		func(r tlv.RecordT[tlv.TlvType12, lnwire.RawFeatureVector]) {
			var buf bytes.Buffer
			if err := r.Val.EncodeBase256(&buf); err == nil {
				resp.Features = buf.Bytes()
			}
		},
	)

	offer.OfferChains.WhenSome(
		func(r tlv.RecordT[tlv.TlvType2, bolt12.ChainsRecord]) {
			for _, chain := range r.Val.Chains {
				resp.Chains = append(
					resp.Chains,
					hex.EncodeToString(chain[:]),
				)
			}
		},
	)

	offer.OfferCurrency.WhenSome(
		func(r tlv.RecordT[tlv.TlvType6, tlv.Blob]) {
			resp.Currency = string(r.Val)
		},
	)

	return resp, nil
}
