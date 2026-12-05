package invoicesrpc

import (
	"context"
	"errors"

	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/offers"
)

// ErrInvalidPathConfig is wrapped by the error of CreateOffer for a blinded
// path config that the node cannot use for offer paths.
var ErrInvalidPathConfig = errors.New("invalid offer path config")

// OfferCreator creates and stores the BOLT 12 offers of this node.
type OfferCreator interface {
	// CreateOffer creates an offer, stores it, and returns its encoded
	// string and offer hash. The offer reaches the node over blinded
	// message paths, and pathCfg overrides the node's defaults for them.
	// If publicNodeID is set, the offer names the node's identity instead,
	// and pathCfg must be nil.
	CreateOffer(ctx context.Context, description string, amountMsat,
		absoluteExpiry uint64, quantityMax fn.Option[uint64],
		publicNodeID bool, pathCfg *lnrpc.BlindedPathConfig) (
		*offers.CreateOfferResult, error)
}
