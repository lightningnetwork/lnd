package discovery

import (
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestMakeFundingScriptShrincs checks the funding script the gossiper expects
// for a channel with SHRINCS funding keys: the P2MR output of the root that
// comes with the announcement of one of our own channels. An announcement of
// such a channel without the root, as a remote peer would send it, is
// refused.
func TestMakeFundingScriptShrincs(t *testing.T) {
	t.Parallel()

	priv1, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	priv2, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	key1 := priv1.PubKey().SerializeCompressed()
	key2 := priv2.PubKey().SerializeCompressed()

	var root chainhash.Hash
	copy(root[:], []byte("root of the funding script tree!"))

	shrincsFeatures := lnwire.NewRawFeatureVector(
		lnwire.ShrincsFundingChansRequired,
	)

	script, err := makeFundingScript(
		key1, key2, shrincsFeatures, fn.Some(root),
	)
	require.NoError(t, err)
	require.True(t, txscript.IsPayToMerkleRoot(script))
	require.Equal(
		t, append(
			[]byte{txscript.OP_2, txscript.OP_DATA_32}, root[:]...,
		), script,
	)

	// The script depends on the root alone, not on the keys of the
	// announcement.
	sameRoot, err := makeFundingScript(
		key2, key2, shrincsFeatures, fn.Some(root),
	)
	require.NoError(t, err)
	require.Equal(t, script, sameRoot)

	_, err = makeFundingScript(
		key1, key2, shrincsFeatures, fn.None[chainhash.Hash](),
	)
	require.Error(t, err)

	// Without the feature, the root doesn't change the script of a
	// segwit v0 channel.
	legacy, err := makeFundingScript(
		key1, key2, lnwire.NewRawFeatureVector(),
		fn.None[chainhash.Hash](),
	)
	require.NoError(t, err)
	require.Len(t, legacy, input.P2WSHSize)

	legacyWithRoot, err := makeFundingScript(
		key1, key2, lnwire.NewRawFeatureVector(), fn.Some(root),
	)
	require.NoError(t, err)
	require.Equal(t, legacy, legacyWithRoot)
}
