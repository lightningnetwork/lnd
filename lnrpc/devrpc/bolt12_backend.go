package devrpc

import (
	"context"
)

// Bolt12Backend serves the BOLT 12 methods of the Dev service that need the
// internals of the node.
type Bolt12Backend interface {
	// DecodeOffer returns the fields of a bech32-encoded offer string, or
	// an error if the string is not a valid offer.
	DecodeOffer(ctx context.Context,
		req *DecodeOfferRequest) (*DecodeOfferResponse, error)
}
