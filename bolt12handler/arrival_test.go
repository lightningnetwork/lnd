package bolt12handler

import (
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// newPathKey returns a fresh key that stands for the path key a message
// arrives under.
func newPathKey(t *testing.T) *btcec.PublicKey {
	t.Helper()

	key, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	return key.PubKey()
}

// setOfferPaths gives the request one offer path for each list of blinded node
// ids. The last id of a list is the final hop of its path.
func setOfferPaths(ir *bolt12.InvoiceRequest, hopIDs ...[]*btcec.PublicKey) {
	paths := lnwire.BlindedPaths{}
	for _, ids := range hopIDs {
		path := lnwire.BlindedPath{}
		for _, id := range ids {
			path.Hops = append(
				path.Hops, lnwire.BlindedHop{BlindedNodeID: id},
			)
		}

		paths.Paths = append(paths.Paths, path)
	}

	ir.OfferPaths = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType16, lnwire.BlindedPaths]{Val: paths},
	)
}

// TestCheckArrivalPath verifies that a request for an offer with offer_paths
// is answered only when it arrived on one of them with the path id of that
// offer, and that a request for an offer without them is ignored when it
// arrived on a path of this node.
func TestCheckArrivalPath(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	signer := newPrivKeySigner(nodeKey)
	offer := testOffer(t, nodeKey, 1000)

	key, err := DerivePathIDKey(signer)
	require.NoError(t, err)

	payerKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	// The node reached on the offer's second path.
	arrival := newPathKey(t)
	arrivalID, err := blindedNodeID(signer, arrival)
	require.NoError(t, err)

	otherID, err := blindedNodeID(signer, newPathKey(t))
	require.NoError(t, err)

	ir := testInvoiceRequest(t, offer, payerKey, 0)

	offerHash, err := bolt12.OfferHashWithoutPaths(ir)
	require.NoError(t, err)
	offerPathID := key.New(PathIDOffer, offerHash)
	otherOfferPathID := key.New(PathIDOffer, [32]byte{1})
	replyPathID := key.New(PathIDReply, [32]byte{2})

	check := func(pathKey *btcec.PublicKey, pathID []byte) error {
		_, err := CheckArrivalPath(ir, signer, key, pathKey, pathID)

		return err
	}

	// An offer without offer_paths answers a direct request, and one on a
	// path that another node made.
	require.NoError(t, check(arrival, nil))
	require.NoError(t, check(arrival, []byte{1, 2, 3}))

	// It ignores a request on any path of this node.
	require.ErrorIs(
		t, check(arrival, otherOfferPathID[:]), ErrArrivedOnBlindedPath,
	)
	require.ErrorIs(
		t, check(arrival, replyPathID[:]), ErrArrivedOnBlindedPath,
	)

	// The request came along one of the offer paths, with its path id. A
	// path without hops names no node.
	setOfferPaths(ir, nil, []*btcec.PublicKey{otherID, arrivalID})
	require.NoError(t, check(arrival, offerPathID[:]))

	// The right blinded node, but the path id of another offer, of a reply
	// path or none at all.
	require.ErrorIs(
		t, check(arrival, otherOfferPathID[:]), ErrWrongArrivalPath,
	)
	require.ErrorIs(t, check(arrival, replyPathID[:]), ErrWrongArrivalPath)
	require.ErrorIs(t, check(arrival, nil), ErrWrongArrivalPath)

	// The request came along a path of another offer, or the node is
	// named only by a hop that is not the final one.
	setOfferPaths(ir, []*btcec.PublicKey{otherID})
	require.ErrorIs(
		t, check(arrival, offerPathID[:]), ErrWrongArrivalPath,
	)
	setOfferPaths(ir, []*btcec.PublicKey{arrivalID, otherID})
	require.ErrorIs(
		t, check(arrival, offerPathID[:]), ErrWrongArrivalPath,
	)

	// No arrival path key at all.
	require.ErrorIs(t, check(nil, offerPathID[:]), ErrWrongArrivalPath)
}

// TestCheckArrivalPathECDH verifies that a request on a path with a wrong path
// id fails without an ECDH, the same as a request for an unknown offer. Only a
// request with the right path id pays the ECDH, and it gets the arrival key.
func TestCheckArrivalPathECDH(t *testing.T) {
	t.Parallel()

	nodeKey := testKey(t)
	signer := &ecdhCountingSigner{privKeySigner: newPrivKeySigner(nodeKey)}
	offer := testOffer(t, nodeKey, 1000)

	key, err := DerivePathIDKey(signer.privKeySigner)
	require.NoError(t, err)

	payerKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	arrival := newPathKey(t)
	arrivalID, err := blindedNodeID(signer.privKeySigner, arrival)
	require.NoError(t, err)

	ir := testInvoiceRequest(t, offer, payerKey, 0)
	offerHash, err := bolt12.OfferHashWithoutPaths(ir)
	require.NoError(t, err)
	setOfferPaths(ir, []*btcec.PublicKey{arrivalID})

	otherPathID := key.New(PathIDOffer, [32]byte{1})
	_, err = CheckArrivalPath(ir, signer, key, arrival, otherPathID[:])
	require.ErrorIs(t, err, ErrWrongArrivalPath)
	require.Zero(t, signer.ecdhCalls)

	pathID := key.New(PathIDOffer, offerHash)
	arrivalKey, err := CheckArrivalPath(ir, signer, key, arrival, pathID[:])
	require.NoError(t, err)
	require.Equal(t, 1, signer.ecdhCalls)

	got, err := signer.PubKey(arrivalKey.UnwrapOrFail(t))
	require.NoError(t, err)
	require.True(t, arrivalID.IsEqual(got))
}
