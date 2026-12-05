//go:build invoicesrpc
// +build invoicesrpc

package invoicesrpc

import (
	"context"
	"errors"

	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/offers"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// CreateOffer creates a persisted BOLT 12 offer and returns its encoded
// string and offer hash.
func (s *Server) CreateOffer(ctx context.Context,
	req *CreateOfferRequest) (*CreateOfferResponse, error) {

	if s.cfg.OfferCreator == nil {
		return nil, ErrBolt12Disabled
	}

	// BOLT 12 requires a description for an offer with an amount. The
	// encoder enforces it too, but its error has no gRPC code.
	if req.AmountMsat > 0 && req.Description == "" {
		return nil, status.Error(codes.InvalidArgument, "an offer "+
			"with an amount requires a description")
	}

	if req.PublicNodeId && req.BlindedPathConfig != nil {
		return nil, status.Error(codes.InvalidArgument, "an offer "+
			"with public_node_id has no blinded paths to configure")
	}

	result, err := s.cfg.OfferCreator.CreateOffer(
		ctx, req.Description, req.AmountMsat, req.AbsoluteExpiry,
		fn.OptionFromPtr(req.QuantityMax), req.PublicNodeId,
		req.BlindedPathConfig,
	)
	switch {
	case errors.Is(err, offers.ErrExpiryNotInFuture),
		errors.Is(err, ErrInvalidPathConfig):

		return nil, status.Error(codes.InvalidArgument, err.Error())

	case errors.Is(err, offers.ErrOfferExists):
		return nil, status.Error(codes.AlreadyExists, err.Error())

	case err != nil:
		return nil, err
	}

	return &CreateOfferResponse{
		Offer:     result.Encoded,
		OfferHash: result.Hash[:],
	}, nil
}

// DecodeOffer returns the fields of a bech32-encoded BOLT 12 offer string.
// It returns an error if the offer string is malformed.
func (s *Server) DecodeOffer(ctx context.Context,
	req *DecodeOfferRequest) (*DecodeOfferResponse, error) {

	if s.cfg.Bolt12Backend == nil {
		return nil, ErrBolt12Disabled
	}

	return s.cfg.Bolt12Backend.DecodeOffer(ctx, req)
}

// defaultNumMaxOffers is the number of offers ListOffers returns when the
// request sets no maximum.
const defaultNumMaxOffers = 100

// ListOffers returns the offers of this node in creation order.
func (s *Server) ListOffers(ctx context.Context,
	req *ListOffersRequest) (*ListOffersResponse, error) {

	if s.cfg.Bolt12Backend == nil {
		return nil, ErrBolt12Disabled
	}

	limit := req.NumMaxOffers
	if limit == 0 {
		limit = defaultNumMaxOffers
	}

	list, err := s.cfg.Bolt12Backend.ListOffers(
		ctx, req.IndexOffset, limit,
	)
	if err != nil {
		return nil, err
	}

	resp := &ListOffersResponse{
		Offers: list,
	}
	if len(list) > 0 {
		resp.LastIndexOffset = list[len(list)-1].Index
	}

	return resp, nil
}

// DisableOffer disables an offer of this node. A disabled offer takes no new
// invoice requests and no new payments. It also takes no payments for the
// invoices it already issued. Disabling a disabled offer succeeds.
func (s *Server) DisableOffer(ctx context.Context,
	req *DisableOfferRequest) (*DisableOfferResponse, error) {

	err := s.setOfferDisabled(ctx, req.OfferHash, true)
	if err != nil {
		return nil, err
	}

	return &DisableOfferResponse{}, nil
}

// EnableOffer enables an offer of this node again. An enabled offer takes
// new invoice requests and new payments. Enabling an enabled offer succeeds.
func (s *Server) EnableOffer(ctx context.Context,
	req *EnableOfferRequest) (*EnableOfferResponse, error) {

	err := s.setOfferDisabled(ctx, req.OfferHash, false)
	if err != nil {
		return nil, err
	}

	return &EnableOfferResponse{}, nil
}

// setOfferDisabled sets whether the offer with the given hash is disabled,
// through the BOLT 12 backend. It returns ErrBolt12Disabled when the node has
// no backend, and InvalidArgument when the hash is not 32 bytes.
func (s *Server) setOfferDisabled(ctx context.Context, offerHash []byte,
	disabled bool) error {

	if s.cfg.Bolt12Backend == nil {
		return ErrBolt12Disabled
	}

	hash, err := lntypes.MakeHash(offerHash)
	if err != nil {
		return status.Error(codes.InvalidArgument, "offer_hash "+
			"must be 32 bytes")
	}

	if disabled {
		err = s.cfg.Bolt12Backend.DisableOffer(ctx, hash)
	} else {
		err = s.cfg.Bolt12Backend.EnableOffer(ctx, hash)
	}
	switch {
	case errors.Is(err, offers.ErrOfferNotFound):
		return status.Error(codes.NotFound, err.Error())

	case err != nil:
		return err
	}

	return nil
}
