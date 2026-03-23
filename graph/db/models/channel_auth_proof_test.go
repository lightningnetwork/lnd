package models

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestChannelAuthProofFromAnnounceSignaturesV1 asserts that a v1 auth proof
// assembled from the two announce signatures messages of a channel places each
// node's signatures in the slots of that node, whichever of the two messages
// was received as ann.
func TestChannelAuthProofFromAnnounceSignaturesV1(t *testing.T) {
	t.Parallel()

	sig := func(b byte) lnwire.Sig {
		raw := bytes.Repeat([]byte{b}, 64)
		s, err := lnwire.NewSigFromWireECDSA(raw)
		require.NoError(t, err)

		return s
	}

	// node1Ann and node2Ann are the messages sent by the channel's node_1
	// and node_2.
	node1Ann := &lnwire.AnnounceSignatures1{
		NodeSignature:    sig(1),
		BitcoinSignature: sig(2),
	}
	node2Ann := &lnwire.AnnounceSignatures1{
		NodeSignature:    sig(3),
		BitcoinSignature: sig(4),
	}

	assertProof := func(t *testing.T, proof *ChannelAuthProof) {
		t.Helper()

		require.Equal(
			t, node1Ann.NodeSignature.ToSignatureBytes(),
			proof.NodeSig1(),
		)
		require.Equal(
			t, node2Ann.NodeSignature.ToSignatureBytes(),
			proof.NodeSig2(),
		)
		require.Equal(
			t, node1Ann.BitcoinSignature.ToSignatureBytes(),
			proof.BitcoinSig1(),
		)
		require.Equal(
			t, node2Ann.BitcoinSignature.ToSignatureBytes(),
			proof.BitcoinSig2(),
		)
	}

	// ann is node_1's message, so isFirstNode is true.
	t.Run("ann from node_1", func(t *testing.T) {
		t.Parallel()

		proof, err := ChannelAuthProofFromAnnounceSignatures(
			node1Ann, node2Ann, true,
		)
		require.NoError(t, err)
		assertProof(t, proof)
	})

	// ann is node_2's message, so isFirstNode is false, and the proof must
	// still hold node_1's signatures in its first slots.
	t.Run("ann from node_2", func(t *testing.T) {
		t.Parallel()

		proof, err := ChannelAuthProofFromAnnounceSignatures(
			node2Ann, node1Ann, false,
		)
		require.NoError(t, err)
		assertProof(t, proof)
	})
}

// TestChannelAuthProofFromAnnounceSignaturesV2Pending asserts that assembling
// an auth proof from v2 announce signatures, which is not implemented yet,
// fails with ErrV2AnnSigProofAssemblyPending.
func TestChannelAuthProofFromAnnounceSignaturesV2Pending(t *testing.T) {
	t.Parallel()

	ann := lnwire.NewAnnSigs2(
		lnwire.ChannelID{}, lnwire.ShortChannelID{},
		lnwire.AnnouncementSigPair{}, chainhash.Hash{},
	)

	proof, err := ChannelAuthProofFromAnnounceSignatures(ann, ann, true)
	require.ErrorIs(t, err, ErrV2AnnSigProofAssemblyPending)
	require.Nil(t, proof)
}

// TestChannelAuthProofFromAnnounceSignaturesVersionMismatch asserts that two
// announce signatures messages of different gossip versions are rejected.
func TestChannelAuthProofFromAnnounceSignaturesVersionMismatch(t *testing.T) {
	t.Parallel()

	ann1 := &lnwire.AnnounceSignatures1{}
	ann2 := lnwire.NewAnnSigs2(
		lnwire.ChannelID{}, lnwire.ShortChannelID{},
		lnwire.AnnouncementSigPair{}, chainhash.Hash{},
	)

	proof, err := ChannelAuthProofFromAnnounceSignatures(ann1, ann2, true)
	require.Error(t, err)
	require.Contains(t, err.Error(), "version mismatch")
	require.Nil(t, proof)
}
