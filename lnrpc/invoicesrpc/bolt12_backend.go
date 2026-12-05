package invoicesrpc

import (
	"context"
)

// Bolt12Backend serves the BOLT 12 methods of the Invoices service that need
// the internals of the node.
type Bolt12Backend interface {
	// DecodeOffer returns the fields of a bech32-encoded offer string, or
	// an error if the string is not a valid offer.
	DecodeOffer(ctx context.Context,
		req *DecodeOfferRequest) (*DecodeOfferResponse, error)

	// ListOffers returns at most limit offers of this node whose index is
	// greater than afterIndex, in creation order.
	ListOffers(ctx context.Context, afterIndex uint64,
		limit uint32) ([]*Offer, error)

	// DisableOffer disables the offer with the given offer hash. It
	// returns offers.ErrOfferNotFound if the node has no such offer, and
	// ErrBolt12Disabled if the node has no offer store.
	DisableOffer(ctx context.Context, offerHash [32]byte) error

	// EnableOffer enables the offer with the given offer hash. It returns
	// offers.ErrOfferNotFound if the node has no such offer, and
	// ErrBolt12Disabled if the node has no offer store.
	EnableOffer(ctx context.Context, offerHash [32]byte) error
}
