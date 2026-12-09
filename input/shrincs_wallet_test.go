package input

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// TestShrincsWalletAddr checks the P2MR address of a SHRINCS wallet key: its
// script, what the wallet stores to spend it, and the spend itself.
func TestShrincsWalletAddr(t *testing.T) {
	t.Parallel()

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	signer := NewMockSigner(
		[]*btcec.PrivateKey{priv}, &chaincfg.RegressionNetParams,
	)

	keyLoc := keychain.KeyLocator{
		Family: keychain.KeyFamilyShrincsWallet,
		Index:  7,
	}
	pubKey, err := signer.ShrincsPubKey(keyLoc, ShrincsWalletTreeDepth)
	require.NoError(t, err)

	addr, err := NewShrincsWalletAddr(
		keyLoc, ShrincsWalletTreeDepth, pubKey,
	)
	require.NoError(t, err)
	require.Len(t, addr.LeafScript, ShrincsWalletScriptSize)
	require.Len(t, addr.MerklePath, 32)

	pkScript, err := addr.PkScript()
	require.NoError(t, err)
	require.True(t, txscript.IsPayToMerkleRoot(pkScript))

	// Another key has another address.
	otherLoc := keychain.KeyLocator{
		Family: keychain.KeyFamilyShrincsWallet,
		Index:  8,
	}
	otherKey, err := signer.ShrincsPubKey(otherLoc, ShrincsWalletTreeDepth)
	require.NoError(t, err)
	otherAddr, err := NewShrincsWalletAddr(
		otherLoc, ShrincsWalletTreeDepth, otherKey,
	)
	require.NoError(t, err)
	otherScript, err := otherAddr.PkScript()
	require.NoError(t, err)
	require.NotEqual(t, pkScript, otherScript)

	// What the wallet stores gives the address back.
	encoded := addr.Encode()
	decoded, err := DecodeShrincsWalletAddr(encoded, pkScript)
	require.NoError(t, err)
	require.Equal(t, addr, decoded)

	// It is bound to its output script, and is refused when it is cut
	// short or altered.
	_, err = DecodeShrincsWalletAddr(encoded, otherScript)
	require.ErrorContains(t, err, "not the one of output script")
	_, err = DecodeShrincsWalletAddr(encoded[:20], pkScript)
	require.ErrorContains(t, err, "p2mr wallet address of 20 bytes")
	_, err = DecodeShrincsWalletAddr(nil, pkScript)
	require.Error(t, err)

	altered := bytes.Clone(encoded)
	altered[len(altered)-1] ^= 1
	_, err = DecodeShrincsWalletAddr(altered, pkScript)
	require.ErrorContains(t, err, "not the one of output script")

	// The key locator is not part of the script, so an altered one still
	// decodes. It then names a key whose signature doesn't spend.
	wrongKey := bytes.Clone(encoded)
	wrongKey[7] ^= 1
	wrongAddr, err := DecodeShrincsWalletAddr(wrongKey, pkScript)
	require.NoError(t, err)
	require.NotEqual(t, addr.KeyLoc, wrongAddr.KeyLoc)

	// Spend an output of the address, together with one of the other
	// address.
	const value = 250_000
	tx := wire.NewMsgTx(2)
	prevOuts := txscript.NewMultiPrevOutFetcher(nil)
	outputs := []*wire.TxOut{
		{Value: value, PkScript: pkScript},
		{Value: value, PkScript: otherScript},
	}
	for i, output := range outputs {
		op := wire.OutPoint{Index: uint32(i)}
		tx.AddTxIn(&wire.TxIn{PreviousOutPoint: op})
		prevOuts.AddPrevOut(op, output)
	}
	tx.AddTxOut(&wire.TxOut{Value: value, PkScript: pkScript})

	execute := func(idx int, witness wire.TxWitness) error {
		tx.TxIn[idx].Witness = witness
		vm, err := txscript.NewEngine(
			outputs[idx].PkScript, tx, idx, ShrincsVerifyFlags,
			nil, txscript.NewTxSigHashes(tx, prevOuts),
			outputs[idx].Value, prevOuts,
		)
		require.NoError(t, err)

		return vm.Execute()
	}

	witness, err := ShrincsWalletSpendWitness(
		signer, addr, tx, outputs[0], 0, prevOuts,
	)
	require.NoError(t, err)
	require.Len(t, witness, 3)
	require.Len(t, witness[0], ShrincsWalletSigSize)
	require.EqualValues(
		t, ShrincsWalletWitnessSize, witness.SerializeSize(),
	)
	require.NoError(t, execute(0, witness))

	otherWitness, err := ShrincsWalletSpendWitness(
		signer, otherAddr, tx, outputs[1], 1, prevOuts,
	)
	require.NoError(t, err)
	require.NoError(t, execute(1, otherWitness))

	// A signature of one input doesn't spend the other, and neither does
	// a signature of the key that the altered locator names.
	require.Error(t, execute(1, wire.TxWitness{
		witness[0], otherWitness[1], otherWitness[2],
	}))
	wrongWitness, err := ShrincsWalletSpendWitness(
		signer, wrongAddr, tx, outputs[0], 0, prevOuts,
	)
	require.NoError(t, err)
	err = execute(0, wrongWitness)
	require.Error(t, err)
	require.True(t, txscript.IsErrorCode(
		err, txscript.ErrShrincsSigInvalid,
	))

	// The other leaf of the tree can't be spent, and the tree doesn't
	// open as a single leaf, which anyone could spend.
	sibling := ShrincsUnspendableLeaf()
	leafHash := txscript.NewTapLeaf(
		txscript.CheckSigMuxLeafVersion, addr.LeafScript,
	).TapHash()
	siblingCtrl := txscript.P2MRControlBlock{
		LeafVersion:    sibling.LeafVersion,
		InclusionProof: leafHash[:],
	}
	err = execute(0, wire.TxWitness{sibling.Script, siblingCtrl.ToBytes()})
	require.Error(t, err)
	require.True(t, txscript.IsErrorCode(err, txscript.ErrEarlyReturn))

	err = execute(0, wire.TxWitness{
		witness[0], witness[1], witness[2][:1],
	})
	require.Error(t, err)
	require.True(t, txscript.IsErrorCode(
		err, txscript.ErrWitnessProgramMismatch,
	))

	// Every signature takes another one-time key of the address key.
	again, err := ShrincsWalletSpendWitness(
		signer, addr, tx, outputs[0], 0, prevOuts,
	)
	require.NoError(t, err)
	require.NoError(t, execute(0, again))
	_, firstLeaf, ok := txscript.ShrincsStatefulLeaf(witness[0])
	require.True(t, ok)
	_, secondLeaf, ok := txscript.ShrincsStatefulLeaf(again[0])
	require.True(t, ok)
	require.NotEqual(t, firstLeaf, secondLeaf)

	// A sweep with several inputs can't be signed without the outputs it
	// spends, and a signer without SHRINCS keys can't sign at all.
	_, err = ShrincsWalletSpendWitness(
		signer, addr, tx, outputs[0], 0, nil,
	)
	require.ErrorContains(t, err, "no previous outputs")

	// The witness type of such an input has the size of the witness.
	size, hasSigScript, err := ShrincsWalletSpend.SizeUpperBound()
	require.NoError(t, err)
	require.False(t, hasSigScript)
	require.EqualValues(t, ShrincsWalletWitnessSize, size)
	require.Equal(t, "ShrincsWalletSpend", ShrincsWalletSpend.String())

	// The sweeper has to know which inputs use up a one-time key with
	// every signature.
	for _, witnessType := range []StandardWitnessType{
		ShrincsWalletSpend, ShrincsLocalCommitSpend,
		ShrincsRemoteCommitSpend, ShrincsCommitmentRevoke,
	} {
		require.True(t, HasStatefulSignature(witnessType))
	}
	for _, witnessType := range []StandardWitnessType{
		WitnessKeyHash, TaprootPubKeySpend, CommitmentAnchor,
		HtlcOfferedTimeoutSecondLevel, TaprootLocalCommitSpend,
	} {
		require.False(t, HasStatefulSignature(witnessType))
	}
}
