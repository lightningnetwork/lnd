package lnd

import (
	"strings"
	"testing"

	"github.com/lightningnetwork/lnd/chainreg"
	"github.com/lightningnetwork/lnd/lnrpc/invoicesrpc"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestDecodeOfferRejectsOversizedInput verifies that DecodeOffer refuses an
// offer string above the accepted limit before it runs the TLV decoder. A
// read-only caller must not spend unbounded memory on one decode.
func TestDecodeOfferRejectsOversizedInput(t *testing.T) {
	t.Parallel()

	rpc := &rpcServer{
		server: &server{
			cfg: &Config{
				ActiveNetParams: chainreg.BitcoinMainNetParams,
			},
		},
	}

	// The decoder has no length limit, so only this RPC can stop the input.
	oversized := "lno1" + strings.Repeat("q", 4<<20)

	_, err := rpc.DecodeOffer(
		t.Context(), &invoicesrpc.DecodeOfferRequest{Offer: oversized},
	)
	require.Error(t, err)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// TestDecodeOfferRejectsMalformedInput verifies that DecodeOffer returns the
// decoder error for a string it cannot parse.
func TestDecodeOfferRejectsMalformedInput(t *testing.T) {
	t.Parallel()

	rpc := &rpcServer{
		server: &server{
			cfg: &Config{
				ActiveNetParams: chainreg.BitcoinMainNetParams,
			},
		},
	}

	_, err := rpc.DecodeOffer(
		t.Context(),
		&invoicesrpc.DecodeOfferRequest{Offer: "lno1invalid"},
	)
	require.Error(t, err)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}
