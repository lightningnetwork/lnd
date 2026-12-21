package bolt12handler

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/offers"
)

var (
	// ErrOfferDisabled is returned when the offer has been administratively
	// disabled.
	ErrOfferDisabled = errors.New("offer is disabled")

	// ErrWrongArrivalPath is returned when an invoice request for an offer
	// with offer_paths did not arrive on one of them. The reader must
	// ignore such a request, so a node never reveals that it also created
	// another offer.
	ErrWrongArrivalPath = errors.New("invoice request did not arrive " +
		"on one of the offer's paths")

	// ErrArrivedOnBlindedPath is returned when an invoice request for an
	// offer without offer_paths arrived on a blinded path that this node
	// made. The reader must ignore such a request, so a node never reveals
	// that its node id and one of its blinded paths belong together.
	ErrArrivedOnBlindedPath = errors.New("invoice request for an offer " +
		"without offer_paths arrived on a blinded path")
)

// CheckArrivalPath enforces the reader rules on the path that an invoice
// request arrived on. pathKey is the path key that the request arrived under,
// if it arrived on a blinded path, and pathID is the path_id of its final hop,
// if any. For an offer with offer_paths, it returns the key behind the blinded
// node id that the request arrived at, and the epoch of the key that made the
// path id. The caller must check that epoch against the key epoch that the
// offer store holds for the offer, once it has looked the offer up.
//
// For an offer with offer_paths, the request must arrive on one of those
// paths. The final hop of each offer path names this node by a blinded node id,
// and the node derives the same id from the path key only when the message came
// along that path. The path id must also be the one this node made for this
// offer.
//
// For an offer without offer_paths, the request must not arrive on a blinded
// path. The node can only see this for a path it made, through its path id. A
// path that someone else made to this node tells nothing about this node, so
// the request counts as direct.
//
// Both checks need no state. The path id is tried under each key of the ring,
// so the offer store is not read before the path id is known to belong to the
// offer. The path id check runs first, because it is cheap. The key derivation
// costs an ECDH with the node key, which can be a remote signer call. A
// request on a wrong path then fails as fast as one for an unknown offer, so
// its timing does not link a blinded offer to this node.
func CheckArrivalPath(ir *bolt12.InvoiceRequest, signer Signer,
	keys PathIDKeyRing, pathKey *btcec.PublicKey,
	pathID []byte) (fn.Option[KeyRef], uint32, error) {

	none := fn.None[KeyRef]()

	if !ir.OfferPaths.IsSome() {
		if isOwnPath(keys, pathID) {
			return none, 0, ErrArrivedOnBlindedPath
		}

		return none, 0, nil
	}
	paths := ir.OfferPaths.ValOpt().UnwrapOr(lnwire.BlindedPaths{})

	if pathKey == nil {
		return none, 0, ErrWrongArrivalPath
	}

	offerHash, err := bolt12.OfferHashWithoutPaths(ir)
	if err != nil {
		return none, 0, err
	}
	epoch, ok := keys.matchingEpoch(PathIDOffer, pathID, offerHash)
	if !ok {
		return none, 0, ErrWrongArrivalPath
	}

	arrivalKeyRef, err := blindedKeyRef(signer, pathKey)
	if err != nil {
		return none, 0, fmt.Errorf("derive blinded node key: %w", err)
	}

	arrivalID, err := signer.PubKey(arrivalKeyRef)
	if err != nil {
		return none, 0, fmt.Errorf("derive arrival blinded node id: "+
			"%w", err)
	}

	found := false
	for _, path := range paths.Paths {
		if len(path.Hops) == 0 {
			continue
		}

		final := path.Hops[len(path.Hops)-1].BlindedNodeID
		if final != nil && final.IsEqual(arrivalID) {
			found = true

			break
		}
	}
	if !found {
		return none, 0, ErrWrongArrivalPath
	}

	return fn.Some(arrivalKeyRef), epoch, nil
}

// isOwnPath reports whether pathID belongs to any kind of blinded path that
// this node makes, under any key of the ring.
func isOwnPath(keys PathIDKeyRing, pathID []byte) bool {
	return keys.isOurs(PathIDOffer, pathID) ||
		keys.isOurs(PathIDReply, pathID)
}

// validateInvoiceRequestForOffer performs the offer-specific validation of an
// invoice request that ValidateInvoiceRequestRead does not cover. It checks
// that the offer is not expired or disabled, and that the offer is priced in
// msat.
//
// The caller must look up the offer by the offer hash of the request. That hit
// proves the offer fields in the request match the stored offer, so the terms
// are read from the request. The caller must also run
// bolt12.ValidateInvoiceRequestRead first, because only the reader checks the
// quantity and the amount.
func validateInvoiceRequestForOffer(ir *bolt12.InvoiceRequest,
	offer *offers.Offer, now uint64) error {

	if offer.IsDisabled {
		return ErrOfferDisabled
	}

	// Offer must not be expired. The offer expires after its last second,
	// as the payer's codec reads offer_absolute_expiry, so a request that
	// the payer could still send in that second is answered.
	if ir.OfferAbsoluteExpiry.IsSome() &&
		now > uint64(ir.OfferAbsoluteExpiry.ValOpt().UnwrapOr(0)) {

		return bolt12.ErrOfferExpired
	}

	// The reader cannot check invreq_amount against an offer_amount in
	// offer_currency units, and the handler has no exchange rate to do it.
	if ir.OfferCurrency.IsSome() {
		return errCurrencyConversion
	}

	return nil
}
