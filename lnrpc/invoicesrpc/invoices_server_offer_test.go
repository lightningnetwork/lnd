//go:build invoicesrpc
// +build invoicesrpc

package invoicesrpc

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/offers"
	"github.com/lightningnetwork/lnd/onionmessage"
	"github.com/lightningnetwork/lnd/routing"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gopkg.in/macaroon-bakery.v2/bakery"
)

// fakeOfferHash is the offer hash that fakeOfferCreator returns.
var fakeOfferHash = [32]byte{1}

// fakeOfferCreator returns a fixed result and records the quantity limit and
// the path options.
type fakeOfferCreator struct {
	err          error
	quantityMax  fn.Option[uint64]
	publicNodeID bool
	pathCfg      *lnrpc.BlindedPathConfig
}

// CreateOffer returns err, or a fixed offer when err is nil.
func (f *fakeOfferCreator) CreateOffer(_ context.Context, _ string,
	_, _ uint64, quantityMax fn.Option[uint64], publicNodeID bool,
	pathCfg *lnrpc.BlindedPathConfig) (*offers.CreateOfferResult, error) {

	f.quantityMax = quantityMax
	f.publicNodeID = publicNodeID
	f.pathCfg = pathCfg
	if f.err != nil {
		return nil, f.err
	}

	return &offers.CreateOfferResult{
		Encoded: "lno1test",
		Hash:    fakeOfferHash,
	}, nil
}

// TestCreateOffer checks the gRPC code of each CreateOffer result.
func TestCreateOffer(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		creator *fakeOfferCreator
		req     *CreateOfferRequest
		code    codes.Code
	}{
		{
			name: "offers disabled",
			req:  &CreateOfferRequest{Description: "coffee"},
			code: codes.FailedPrecondition,
		},
		{
			name:    "amount without description",
			creator: &fakeOfferCreator{},
			req:     &CreateOfferRequest{AmountMsat: 1},
			code:    codes.InvalidArgument,
		},
		{
			name: "expiry in the past",
			creator: &fakeOfferCreator{
				err: offers.ErrExpiryNotInFuture,
			},
			req:  &CreateOfferRequest{Description: "coffee"},
			code: codes.InvalidArgument,
		},
		{
			name: "invalid path config",
			creator: &fakeOfferCreator{
				err: fmt.Errorf("%w: test",
					ErrInvalidPathConfig),
			},
			req:  &CreateOfferRequest{Description: "coffee"},
			code: codes.InvalidArgument,
		},
		{
			name: "offer exists",
			creator: &fakeOfferCreator{
				err: offers.ErrOfferExists,
			},
			req:  &CreateOfferRequest{Description: "coffee"},
			code: codes.AlreadyExists,
		},
		{
			name: "store failure",
			creator: &fakeOfferCreator{
				err: errors.New("disk full"),
			},
			req:  &CreateOfferRequest{Description: "coffee"},
			code: codes.Unknown,
		},
		{
			name:    "path config with public node id",
			creator: &fakeOfferCreator{},
			req: &CreateOfferRequest{
				Description:       "coffee",
				PublicNodeId:      true,
				BlindedPathConfig: &lnrpc.BlindedPathConfig{},
			},
			code: codes.InvalidArgument,
		},
		{
			name:    "success",
			creator: &fakeOfferCreator{},
			req:     &CreateOfferRequest{Description: "coffee"},
			code:    codes.OK,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := &Config{}
			if tc.creator != nil {
				cfg.OfferCreator = tc.creator
			}
			server, _, err := New(cfg)
			require.NoError(t, err)

			resp, err := server.CreateOffer(t.Context(), tc.req)
			require.Equal(t, tc.code, status.Code(err))
			if tc.code != codes.OK {
				return
			}

			require.Equal(t, "lno1test", resp.Offer)
			require.Equal(t, fakeOfferHash[:], resp.OfferHash)
		})
	}
}

// TestCreateOfferQuantityMax checks that an unset quantity_max reaches the
// creator as None, and a set one as Some.
func TestCreateOfferQuantityMax(t *testing.T) {
	t.Parallel()

	creator := &fakeOfferCreator{}
	server, _, err := New(&Config{OfferCreator: creator})
	require.NoError(t, err)

	_, err = server.CreateOffer(t.Context(), &CreateOfferRequest{})
	require.NoError(t, err)
	require.True(t, creator.quantityMax.IsNone())

	qty := uint64(1)
	_, err = server.CreateOffer(t.Context(), &CreateOfferRequest{
		QuantityMax: &qty,
	})
	require.NoError(t, err)
	require.Equal(t, fn.Some(qty), creator.quantityMax)
}

// TestCreateOfferPathOptions checks that public_node_id and the path config
// reach the creator.
func TestCreateOfferPathOptions(t *testing.T) {
	t.Parallel()

	creator := &fakeOfferCreator{}
	server, _, err := New(&Config{OfferCreator: creator})
	require.NoError(t, err)

	_, err = server.CreateOffer(t.Context(), &CreateOfferRequest{
		PublicNodeId: true,
	})
	require.NoError(t, err)
	require.True(t, creator.publicNodeID)
	require.Nil(t, creator.pathCfg)

	pathCfg := &lnrpc.BlindedPathConfig{IncomingChannelList: []uint64{1}}
	_, err = server.CreateOffer(t.Context(), &CreateOfferRequest{
		BlindedPathConfig: pathCfg,
	})
	require.NoError(t, err)
	require.False(t, creator.publicNodeID)
	require.Equal(t, pathCfg, creator.pathCfg)
}

// TestOfferPathRestrictions verifies that the defaults and the overrides of
// the offer paths pass the same checks.
func TestOfferPathRestrictions(t *testing.T) {
	t.Parallel()

	u32 := func(v uint32) *uint32 { return &v }

	omitted := route.Vertex{2}
	noNodes := fn.NewSet[route.Vertex]()

	tests := []struct {
		name     string
		defaults lncfg.BlindedPaths
		pathCfg  *lnrpc.BlindedPathConfig
		want     routing.BlindedMessagePathRestrictions
		wantErr  bool
	}{
		{
			// The self-only opt-in of invoices does not apply to
			// offer paths, because such a path names the node.
			name: "opt-in default gets a real hop",
			defaults: lncfg.BlindedPaths{
				NumHops: 2, MaxNumPaths: 3,
			},
			want: routing.BlindedMessagePathRestrictions{
				MinNumHops: 1, NumHops: 2, MaxNumPaths: 3,
				NodeOmissionSet: noNodes,
			},
		},
		{
			name: "default within limits",
			defaults: lncfg.BlindedPaths{
				MinNumRealHops: 2, NumHops: 3, MaxNumPaths: 3,
			},
			want: routing.BlindedMessagePathRestrictions{
				MinNumHops: 2, NumHops: 3, MaxNumPaths: 3,
				NodeOmissionSet: noNodes,
			},
		},
		{
			name: "default with too many hops",
			defaults: lncfg.BlindedPaths{
				MinNumRealHops: 1,
				NumHops:        onionmessage.MaxDummyHops + 1,
				MaxNumPaths:    3,
			},
			wantErr: true,
		},
		{
			name: "override of zero real hops",
			pathCfg: &lnrpc.BlindedPathConfig{
				MinNumRealHops: u32(0),
			},
			wantErr: true,
		},
		{
			// 256 is zero in a uint8.
			name: "override of 256 real hops",
			pathCfg: &lnrpc.BlindedPathConfig{
				MinNumRealHops: u32(256),
			},
			wantErr: true,
		},
		{
			name: "override with too many hops",
			pathCfg: &lnrpc.BlindedPathConfig{
				NumHops: u32(onionmessage.MaxDummyHops + 1),
			},
			wantErr: true,
		},
		{
			name: "override with more real hops than hops",
			pathCfg: &lnrpc.BlindedPathConfig{
				MinNumRealHops: u32(3), NumHops: u32(2),
			},
			wantErr: true,
		},
		{
			name: "override of zero paths",
			pathCfg: &lnrpc.BlindedPathConfig{
				MaxNumPaths: u32(0),
			},
			wantErr: true,
		},
		{
			name: "override of 256 paths",
			pathCfg: &lnrpc.BlindedPathConfig{
				MaxNumPaths: u32(256),
			},
			wantErr: true,
		},
		{
			name: "override with incoming channels",
			pathCfg: &lnrpc.BlindedPathConfig{
				IncomingChannelList: []uint64{1},
			},
			wantErr: true,
		},
		{
			name: "override within limits",
			pathCfg: &lnrpc.BlindedPathConfig{
				MinNumRealHops: u32(2), NumHops: u32(2),
			},
			want: routing.BlindedMessagePathRestrictions{
				MinNumHops: 2, NumHops: 2, MaxNumPaths: 3,
				NodeOmissionSet: noNodes,
			},
		},
		{
			name: "override of paths and omitted node",
			pathCfg: &lnrpc.BlindedPathConfig{
				MaxNumPaths:      u32(5),
				NodeOmissionList: [][]byte{omitted[:]},
			},
			want: routing.BlindedMessagePathRestrictions{
				MinNumHops: 1, NumHops: 2, MaxNumPaths: 5,
				NodeOmissionSet: fn.NewSet(omitted),
			},
		},
		{
			name: "override with invalid omitted node",
			pathCfg: &lnrpc.BlindedPathConfig{
				NodeOmissionList: [][]byte{{1}},
			},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			defaults := tc.defaults
			if defaults == (lncfg.BlindedPaths{}) {
				defaults = lncfg.BlindedPaths{
					MinNumRealHops: 1, NumHops: 2,
					MaxNumPaths: 3,
				}
			}

			restrictions, err := OfferPathRestrictions(
				defaults, tc.pathCfg,
			)
			if tc.wantErr {
				require.ErrorIs(t, err, ErrInvalidPathConfig)

				return
			}

			require.NoError(t, err)
			require.Equal(t, &tc.want, restrictions)
		})
	}
}

// TestOfferRPCPermissions verifies the macaroon permissions of the offer RPCs.
// DecodeOffer needs invoices:read, so a macaroon that manages offers can also
// decode them.
func TestOfferRPCPermissions(t *testing.T) {
	t.Parallel()

	write := []bakery.Op{{Entity: "invoices", Action: "write"}}
	read := []bakery.Op{{Entity: "invoices", Action: "read"}}
	tests := map[string][]bakery.Op{
		"CreateOffer":  write,
		"DisableOffer": write,
		"EnableOffer":  write,
		"ListOffers":   read,
		"DecodeOffer":  read,
	}
	for method, want := range tests {
		uri := "/invoicesrpc.Invoices/" + method
		require.Equal(t, want, macPermissions[uri], method)
	}
}
