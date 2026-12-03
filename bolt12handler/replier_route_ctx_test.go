package bolt12handler

import (
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/require"
)

// newTestReplyPath returns a reply path with numHops blinded hops.
func newTestReplyPath(t *testing.T, numHops int) *sphinx.BlindedPath {
	t.Helper()

	newKey := func() *btcec.PublicKey {
		k, err := btcec.NewPrivateKey()
		require.NoError(t, err)

		return k.PubKey()
	}

	path := &sphinx.BlindedPath{
		IntroductionPoint: newKey(),
		BlindingPoint:     newKey(),
	}
	for range numHops {
		path.BlindedHops = append(path.BlindedHops,
			&sphinx.BlindedHopInfo{
				BlindedNodePub: newKey(),
				CipherText:     []byte{1, 2, 3},
			})
	}

	return path
}

// TestReplyRouteSearchHonorsContext checks that the search for a route to a
// payer-chosen introduction node ends with the context of the reply.
func TestReplyRouteSearchHonorsContext(t *testing.T) {
	t.Parallel()

	release := make(chan struct{})
	defer close(release)

	findRoute := func(ctx context.Context, _ route.Vertex) ([]route.Vertex,
		error) {

		// A long graph walk that only the context can end.
		select {
		case <-release:
			return nil, nil

		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	replier := NewServerOnionReplier(&mockOnionSender{}, findRoute)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	// The result of the send is not this test's concern, because
	// TestServerOnionReplierRoute covers the fallback to a direct send.
	done := make(chan struct{})
	go func() {
		defer close(done)

		_ = replier.SendInvoiceReply(
			ctx, []byte{0x01}, newTestReplyPath(t, 1),
		)
	}()

	select {
	case <-done:

	case <-time.After(2 * time.Second):
		t.Fatal("route search ignores the reply context")
	}
}
