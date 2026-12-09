//go:build invoicesrpc
// +build invoicesrpc

package invoicesrpc

import (
	"context"
	"errors"
	"testing"

	"github.com/lightningnetwork/lnd/offers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// fakeBolt12Backend serves fixed offers and records the arguments of the
// offer list, disable and enable calls. The embedded interface is nil, so a
// method the fake does not override panics.
type fakeBolt12Backend struct {
	Bolt12Backend

	offers     []*Offer
	afterIndex uint64
	limit      uint32
	listErr    error
	disableErr error
	disabled   [32]byte
	enableErr  error
	enabled    [32]byte
}

// ListOffers returns the fixed offers and records its arguments.
func (f *fakeBolt12Backend) ListOffers(_ context.Context, afterIndex uint64,
	limit uint32) ([]*Offer, error) {

	f.afterIndex = afterIndex
	f.limit = limit

	return f.offers, f.listErr
}

// DisableOffer records the offer hash and returns disableErr.
func (f *fakeBolt12Backend) DisableOffer(_ context.Context,
	offerHash [32]byte) error {

	f.disabled = offerHash

	return f.disableErr
}

// EnableOffer records the offer hash and returns enableErr.
func (f *fakeBolt12Backend) EnableOffer(_ context.Context,
	offerHash [32]byte) error {

	f.enabled = offerHash

	return f.enableErr
}

// TestListOffersWithoutBackend verifies that a node without a BOLT 12 backend
// fails the call.
func TestListOffersWithoutBackend(t *testing.T) {
	t.Parallel()

	_, err := (&Server{cfg: &Config{}}).ListOffers(
		t.Context(), &ListOffersRequest{},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

// TestDecodeOfferWithoutBackend verifies that a server without a BOLT 12
// backend fails the call and does not panic.
func TestDecodeOfferWithoutBackend(t *testing.T) {
	t.Parallel()

	_, err := (&Server{cfg: &Config{}}).DecodeOffer(
		t.Context(), &DecodeOfferRequest{},
	)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

// TestListOffers checks that ListOffers applies the default maximum and
// reports the index of the last offer for the next page.
func TestListOffers(t *testing.T) {
	t.Parallel()

	backend := &fakeBolt12Backend{}
	server := &Server{cfg: &Config{Bolt12Backend: backend}}

	resp, err := server.ListOffers(t.Context(), &ListOffersRequest{
		IndexOffset: 7,
	})
	require.NoError(t, err)
	require.Empty(t, resp.Offers)
	require.Zero(t, resp.LastIndexOffset)
	require.EqualValues(t, 7, backend.afterIndex)
	require.EqualValues(t, 100, backend.limit)

	backend.offers = []*Offer{
		{Index: 8},
		{Index: 9},
	}
	resp, err = server.ListOffers(t.Context(), &ListOffersRequest{
		IndexOffset:  7,
		NumMaxOffers: 2,
	})
	require.NoError(t, err)
	require.Len(t, resp.Offers, 2)
	require.EqualValues(t, 9, resp.LastIndexOffset)
	require.EqualValues(t, 2, backend.limit)
}

// TestListOffersBackendError verifies that ListOffers returns the backend
// error.
func TestListOffersBackendError(t *testing.T) {
	t.Parallel()

	backendErr := errors.New("list failed")
	server := &Server{cfg: &Config{
		Bolt12Backend: &fakeBolt12Backend{listErr: backendErr},
	}}

	_, err := server.ListOffers(t.Context(), &ListOffersRequest{})
	require.ErrorIs(t, err, backendErr)
}

// testOfferState checks the gRPC code of a disable or enable call.
func testOfferState(t *testing.T, call func(*Server, context.Context,
	[]byte) error, state func(*fakeBolt12Backend) [32]byte) {

	t.Helper()

	hash := [32]byte{2}
	tests := []struct {
		name    string
		backend *fakeBolt12Backend
		hash    []byte
		code    codes.Code
	}{
		{
			name: "offers disabled",
			hash: hash[:],
			code: codes.FailedPrecondition,
		},
		{
			name:    "short offer hash",
			backend: &fakeBolt12Backend{},
			hash:    hash[:31],
			code:    codes.InvalidArgument,
		},
		{
			name: "unknown offer",
			backend: &fakeBolt12Backend{
				disableErr: offers.ErrOfferNotFound,
				enableErr:  offers.ErrOfferNotFound,
			},
			hash: hash[:],
			code: codes.NotFound,
		},
		{
			name: "backend error",
			backend: &fakeBolt12Backend{
				disableErr: errors.New("disable failed"),
				enableErr:  errors.New("enable failed"),
			},
			hash: hash[:],
			code: codes.Unknown,
		},
		{
			name:    "ok",
			backend: &fakeBolt12Backend{},
			hash:    hash[:],
			code:    codes.OK,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cfg := &Config{}
			if test.backend != nil {
				cfg.Bolt12Backend = test.backend
			}

			err := call(&Server{cfg: cfg}, t.Context(), test.hash)
			require.Equal(t, test.code, status.Code(err))

			if test.code == codes.OK {
				require.Equal(t, hash, state(test.backend))
			}
		})
	}
}

// TestDisableOffer checks the gRPC code of each DisableOffer result.
func TestDisableOffer(t *testing.T) {
	t.Parallel()

	testOfferState(
		t,
		func(s *Server, ctx context.Context, hash []byte) error {
			_, err := s.DisableOffer(ctx, &DisableOfferRequest{
				OfferHash: hash,
			})

			return err
		},
		func(b *fakeBolt12Backend) [32]byte {
			return b.disabled
		},
	)
}

// TestEnableOffer checks the gRPC code of each EnableOffer result.
func TestEnableOffer(t *testing.T) {
	t.Parallel()

	testOfferState(
		t,
		func(s *Server, ctx context.Context, hash []byte) error {
			_, err := s.EnableOffer(ctx, &EnableOfferRequest{
				OfferHash: hash,
			})

			return err
		},
		func(b *fakeBolt12Backend) [32]byte {
			return b.enabled
		},
	)
}
