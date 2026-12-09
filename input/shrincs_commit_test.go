package input

import (
	"bytes"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

const (
	shrincsCommitTestAmt   = 1_000_000
	shrincsCommitTestDelay = 144
)

// shrincsCommitCtx holds the SHRINCS commitment keys of two channel parties,
// the owner of a commitment transaction and the other party, with what it
// takes to sweep the outputs of that commitment.
type shrincsCommitCtx struct {
	t *testing.T

	ownerSigner, otherSigner *MockSigner
	ownerKey, otherKey       ShrincsPubKey
	keyLoc                   keychain.KeyLocator

	// secret is the per commitment secret of the commitment.
	secret  *btcec.PrivateKey
	revHash [32]byte
}

func newShrincsCommitCtx(t *testing.T) *shrincsCommitCtx {
	t.Helper()

	ownerPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	otherPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	secret, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	c := &shrincsCommitCtx{
		t: t,
		ownerSigner: NewMockSigner(
			[]*btcec.PrivateKey{ownerPriv},
			&chaincfg.RegressionNetParams,
		),
		otherSigner: NewMockSigner(
			[]*btcec.PrivateKey{otherPriv},
			&chaincfg.RegressionNetParams,
		),
		keyLoc: keychain.KeyLocator{
			Family: keychain.KeyFamilyShrincsCommit,
			Index:  3,
		},
		secret:  secret,
		revHash: ShrincsRevocationHash(secret.Serialize()),
	}

	c.ownerKey, err = c.ownerSigner.ShrincsPubKey(
		c.keyLoc, ShrincsCommitTreeDepth,
	)
	require.NoError(t, err)
	c.otherKey, err = c.otherSigner.ShrincsPubKey(
		c.keyLoc, ShrincsCommitTreeDepth,
	)
	require.NoError(t, err)

	return c
}

// toLocal returns the to_local output of the commitment.
func (c *shrincsCommitCtx) toLocal() *ShrincsCommitScript {
	c.t.Helper()

	script, err := NewShrincsLocalCommitScript(
		shrincsCommitTestDelay, c.ownerKey, c.otherKey, c.revHash,
	)
	require.NoError(c.t, err)
	require.True(c.t, txscript.IsPayToMerkleRoot(script.PkScript()))

	return script
}

// toRemote returns the to_remote output of the commitment.
func (c *shrincsCommitCtx) toRemote() *ShrincsCommitScript {
	c.t.Helper()

	script, err := NewShrincsRemoteCommitScript(c.otherKey)
	require.NoError(c.t, err)
	require.True(c.t, txscript.IsPayToMerkleRoot(script.PkScript()))

	return script
}

// signDesc returns the sign descriptor for a path of an output.
func (c *shrincsCommitCtx) signDesc(script *ShrincsCommitScript,
	path ScriptPath) *SignDescriptor {

	c.t.Helper()

	desc, err := ShrincsCommitSignDesc(
		script, path, c.keyLoc, shrincsCommitTestAmt,
	)
	require.NoError(c.t, err)

	return desc
}

// sweepTx returns a transaction that spends an output with the given
// sequence.
func shrincsSweepTx(sequence uint32) *wire.MsgTx {
	tx := wire.NewMsgTx(2)
	tx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: 2},
		Sequence:         sequence,
	})
	tx.AddTxOut(&wire.TxOut{
		Value:    shrincsCommitTestAmt - 2000,
		PkScript: []byte{txscript.OP_TRUE},
	})

	return tx
}

// executeShrincsSpend runs the script engine on the first input of a sweep
// of an output, under the policy of a node with P2MR active.
func executeShrincsSpend(t *testing.T, tx *wire.MsgTx, desc *SignDescriptor,
	witness wire.TxWitness) error {

	t.Helper()

	tx.TxIn[0].Witness = witness
	prevOuts := txscript.NewCannedPrevOutputFetcher(
		desc.Output.PkScript, desc.Output.Value,
	)
	vm, err := txscript.NewEngine(
		desc.Output.PkScript, tx, 0,
		ShrincsVerifyFlags, nil,
		txscript.NewTxSigHashes(tx, prevOuts), desc.Output.Value,
		prevOuts,
	)
	require.NoError(t, err)

	return vm.Execute()
}

// TestShrincsCommitToLocalDelay checks the delay path of a to_local output:
// only the owner of the commitment spends it, and only after the delay.
func TestShrincsCommitToLocalDelay(t *testing.T) {
	t.Parallel()

	c := newShrincsCommitCtx(t)
	script := c.toLocal()
	desc := c.signDesc(script, ScriptPathDelay)

	// The descriptor has the delay leaf, followed by the hash of the
	// revoke leaf as its merkle path.
	delayLeaf, err := ShrincsCommitDelayLeaf(
		shrincsCommitTestDelay, c.ownerKey,
	)
	require.NoError(t, err)
	revokeLeaf, err := ShrincsCommitRevokeLeaf(c.revHash, c.otherKey)
	require.NoError(t, err)
	revokeLeafHash := revokeLeaf.TapHash()
	require.Equal(
		t, append(bytes.Clone(delayLeaf.Script), revokeLeafHash[:]...),
		desc.WitnessScript,
	)
	require.Nil(t, desc.SingleTweak)
	require.Equal(t, delayLeaf.Script, script.WitnessScriptToSign())
	require.False(t, IsShrincsCommitRemoteLeaf(desc.WitnessScript))
	require.LessOrEqual(
		t, len(delayLeaf.Script), ShrincsToLocalScriptSize,
	)

	// After the delay, the signature of the owner spends the output.
	tx := shrincsSweepTx(shrincsCommitTestDelay)
	witness, err := ShrincsCommitSpendDelay(c.ownerSigner, desc, tx)
	require.NoError(t, err)
	require.Len(t, witness, 3)
	require.Len(t, witness[0], ShrincsCommitSigSize)
	require.Equal(t, delayLeaf.Script, witness[1])
	require.NoError(t, executeShrincsSpend(t, tx, desc, witness))
	require.LessOrEqual(
		t, witness.SerializeSize(), ShrincsToLocalWitnessSize,
	)

	// One block earlier it doesn't, with a signature for that
	// transaction.
	early := shrincsSweepTx(shrincsCommitTestDelay - 1)
	earlyWitness, err := ShrincsCommitSpendDelay(
		c.ownerSigner, desc, early,
	)
	require.NoError(t, err)
	err = executeShrincsSpend(t, early, desc, earlyWitness)
	require.Error(t, err)
	require.True(
		t, txscript.IsErrorCode(err, txscript.ErrUnsatisfiedLockTime),
	)

	// The other party can't take the delay path.
	otherWitness, err := ShrincsCommitSpendDelay(c.otherSigner, desc, tx)
	require.NoError(t, err)
	require.Error(t, executeShrincsSpend(t, tx, desc, otherWitness))

	// A signature is for one transaction only.
	other := shrincsSweepTx(shrincsCommitTestDelay)
	other.TxOut[0].Value--
	require.Error(t, executeShrincsSpend(t, other, desc, witness))

	// Without the merkle path of its leaf, a descriptor can't be signed
	// for.
	noPath := *desc
	noPath.WitnessScript = desc.WitnessScript[:20]
	_, err = ShrincsCommitSpendDelay(c.ownerSigner, &noPath, tx)
	require.Error(t, err)
}

// TestShrincsCommitToLocalRevoke checks the revocation path of a to_local
// output: it takes the per commitment secret and a signature of the party
// that doesn't own the commitment, and neither is enough alone.
func TestShrincsCommitToLocalRevoke(t *testing.T) {
	t.Parallel()

	c := newShrincsCommitCtx(t)
	script := c.toLocal()
	desc := c.signDesc(script, ScriptPathRevocation)
	desc.DoubleTweak = c.secret

	// The other party spends the output right away, with the secret.
	tx := shrincsSweepTx(0)
	witness, err := ShrincsCommitSpendRevoke(c.otherSigner, desc, tx)
	require.NoError(t, err)
	require.Len(t, witness, 4)
	require.Equal(t, c.secret.Serialize(), witness[1])
	require.Len(t, witness[2], ShrincsToLocalRevokeScriptSize)
	require.NoError(t, executeShrincsSpend(t, tx, desc, witness))
	require.LessOrEqual(
		t, witness.SerializeSize(), ShrincsToLocalRevokeWitnessSize,
	)

	// Another secret doesn't open the hash lock.
	wrongSecret := slices.Clone(witness)
	wrongSecret[1] = bytes.Repeat([]byte{0x01}, 32)
	err = executeShrincsSpend(t, tx, desc, wrongSecret)
	require.Error(t, err)
	require.True(t, txscript.IsErrorCode(err, txscript.ErrEqualVerify))

	// The secret alone spends nothing: whoever learns it still needs a
	// signature of the other party.
	noSig := slices.Clone(witness)
	noSig[0] = nil
	require.Error(t, executeShrincsSpend(t, tx, desc, noSig))

	// The owner of the commitment knows the secret, but its key is not
	// the one of the revocation leaf.
	ownerWitness, err := ShrincsCommitSpendRevoke(c.ownerSigner, desc, tx)
	require.NoError(t, err)
	require.Error(t, executeShrincsSpend(t, tx, desc, ownerWitness))

	// Without the secret there is no witness to build.
	noSecret := *desc
	noSecret.DoubleTweak = nil
	_, err = ShrincsCommitSpendRevoke(c.otherSigner, &noSecret, tx)
	require.Error(t, err)

	// The delay leaf doesn't open with the control block of the
	// revocation leaf.
	delayScript, err := script.WitnessScriptForPath(ScriptPathDelay)
	require.NoError(t, err)
	mixed := wire.TxWitness{witness[0], delayScript, witness[3]}
	err = executeShrincsSpend(t, tx, desc, mixed)
	require.Error(t, err)
	require.True(t, txscript.IsErrorCode(
		err, txscript.ErrWitnessProgramMismatch,
	))

	// Another commitment has another revocation hash, and with it
	// another output.
	otherScript, err := NewShrincsLocalCommitScript(
		shrincsCommitTestDelay, c.ownerKey, c.otherKey, [32]byte{1},
	)
	require.NoError(t, err)
	require.NotEqual(t, script.PkScript(), otherScript.PkScript())
}

// TestShrincsCommitToRemote checks the to_remote output: the party that
// doesn't own the commitment spends it after one confirmation.
func TestShrincsCommitToRemote(t *testing.T) {
	t.Parallel()

	c := newShrincsCommitCtx(t)
	script := c.toRemote()

	// Callers ask for the success or the delay path of this output, which
	// are the same leaf.
	desc := c.signDesc(script, ScriptPathSuccess)
	delayDesc := c.signDesc(script, ScriptPathDelay)
	require.Equal(t, desc, delayDesc)
	require.True(t, IsShrincsCommitRemoteLeaf(desc.WitnessScript))
	require.Len(t, desc.WitnessScript, ShrincsToRemoteScriptSize+32)

	_, err := script.WitnessScriptForPath(ScriptPathRevocation)
	require.Error(t, err)
	_, err = script.MerklePathForPath(ScriptPathRevocation)
	require.Error(t, err)

	tx := shrincsSweepTx(1)
	witness, err := ShrincsCommitSpendDelay(c.otherSigner, desc, tx)
	require.NoError(t, err)
	require.NoError(t, executeShrincsSpend(t, tx, desc, witness))
	require.LessOrEqual(
		t, witness.SerializeSize(), ShrincsToRemoteWitnessSize,
	)

	// Not in the block of the commitment itself.
	unconfirmed := shrincsSweepTx(0)
	unconfWitness, err := ShrincsCommitSpendDelay(
		c.otherSigner, desc, unconfirmed,
	)
	require.NoError(t, err)
	require.Error(
		t, executeShrincsSpend(t, unconfirmed, desc, unconfWitness),
	)

	// The owner of the commitment can't spend it.
	ownerWitness, err := ShrincsCommitSpendDelay(c.ownerSigner, desc, tx)
	require.NoError(t, err)
	require.Error(t, executeShrincsSpend(t, tx, desc, ownerWitness))

	// The second leaf of the output can't be spent by anyone.
	remoteLeaf, err := ShrincsCommitRemoteLeaf(c.otherKey)
	require.NoError(t, err)
	remoteLeafHash := remoteLeaf.TapHash()
	filler := ShrincsUnspendableLeaf()
	fillerCtrlBlock := txscript.P2MRControlBlock{
		LeafVersion:    filler.LeafVersion,
		InclusionProof: remoteLeafHash[:],
	}
	err = executeShrincsSpend(t, tx, desc, wire.TxWitness{
		filler.Script, fillerCtrlBlock.ToBytes(),
	})
	require.Error(t, err)
	require.True(t, txscript.IsErrorCode(err, txscript.ErrEarlyReturn))

	// The output is the same on every commitment, and another one for
	// another key.
	again, err := NewShrincsRemoteCommitScript(c.otherKey)
	require.NoError(t, err)
	require.Equal(t, script.PkScript(), again.PkScript())
	ownerScript, err := NewShrincsRemoteCommitScript(c.ownerKey)
	require.NoError(t, err)
	require.NotEqual(t, script.PkScript(), ownerScript.PkScript())
}

// TestShrincsCommitWitnessTypes checks the witness types of the commitment
// outputs: their generators, their size bounds, and that every witness uses
// another one-time key of the signer.
func TestShrincsCommitWitnessTypes(t *testing.T) {
	t.Parallel()

	c := newShrincsCommitCtx(t)

	revokeDesc := c.signDesc(c.toLocal(), ScriptPathRevocation)
	revokeDesc.DoubleTweak = c.secret

	tests := []struct {
		witnessType StandardWitnessType
		signer      *MockSigner
		desc        *SignDescriptor
		sequence    uint32
	}{{
		witnessType: ShrincsLocalCommitSpend,
		signer:      c.ownerSigner,
		desc:        c.signDesc(c.toLocal(), ScriptPathDelay),
		sequence:    shrincsCommitTestDelay,
	}, {
		witnessType: ShrincsRemoteCommitSpend,
		signer:      c.otherSigner,
		desc:        c.signDesc(c.toRemote(), ScriptPathSuccess),
		sequence:    1,
	}, {
		witnessType: ShrincsCommitmentRevoke,
		signer:      c.otherSigner,
		desc:        revokeDesc,
	}}

	seenSigs := make(map[string]struct{})
	for _, test := range tests {
		tx := shrincsSweepTx(test.sequence)
		sizeBound, nested, err := test.witnessType.SizeUpperBound()
		require.NoError(t, err)
		require.False(t, nested)

		var estimator TxWeightEstimator
		require.NoError(
			t, test.witnessType.AddWeightEstimation(&estimator),
		)

		// Sign the same transaction a few times, as a sweeper that
		// retries does. Every signature is valid, and every one comes
		// from another one-time key.
		for range 3 {
			script, err := test.witnessType.WitnessGenerator(
				test.signer, test.desc,
			)(tx, nil, 0)
			require.NoError(t, err)
			require.Empty(t, script.SigScript)
			require.NoError(t, executeShrincsSpend(
				t, tx, test.desc, script.Witness,
			))
			require.LessOrEqual(
				t, script.Witness.SerializeSize(),
				int(sizeBound),
			)

			sig := script.Witness[0]
			require.False(t, txscript.IsStatelessShrincsSig(sig))
			_, seen := seenSigs[string(sig)]
			require.False(t, seen)
			seenSigs[string(sig)] = struct{}{}
		}

		// A signer without SHRINCS keys can't make the witness.
		_, err = test.witnessType.WitnessGenerator(
			&noShrincsSigner{}, test.desc,
		)(tx, nil, 0)
		require.ErrorIs(t, err, ErrNoShrincsSigner)
	}
}

// noShrincsSigner is a signer without SHRINCS keys.
type noShrincsSigner struct {
	Signer
}

// TestShrincsCommitSignDescPersistence checks that a sign descriptor for a
// commitment output still signs after it went through the encoding that
// resolvers store it with: a node must be able to sweep after a restart.
func TestShrincsCommitSignDescPersistence(t *testing.T) {
	t.Parallel()

	c := newShrincsCommitCtx(t)
	desc := c.signDesc(c.toLocal(), ScriptPathRevocation)
	desc.DoubleTweak = c.secret

	var b bytes.Buffer
	require.NoError(t, WriteSignDescriptor(&b, desc))

	var restored SignDescriptor
	require.NoError(t, ReadSignDescriptor(&b, &restored))
	require.Equal(t, desc.KeyDesc.KeyLocator, restored.KeyDesc.KeyLocator)
	require.Equal(t, desc.DoubleTweak, restored.DoubleTweak)
	require.Equal(t, desc.WitnessScript, restored.WitnessScript)
	require.Equal(t, desc.Output, restored.Output)

	tx := shrincsSweepTx(0)
	witness, err := ShrincsCommitSpendRevoke(c.otherSigner, &restored, tx)
	require.NoError(t, err)
	require.NoError(t, executeShrincsSpend(t, tx, desc, witness))
}

// TestShrincsCommitMultiInputSweep checks a sweep that spends a commitment
// output together with other inputs: the signature commits to all outputs
// that the transaction spends, so it needs the fetcher of the sweeper.
func TestShrincsCommitMultiInputSweep(t *testing.T) {
	t.Parallel()

	c := newShrincsCommitCtx(t)
	toRemoteDesc := c.signDesc(c.toRemote(), ScriptPathSuccess)
	toLocalDesc := c.signDesc(c.toLocal(), ScriptPathRevocation)
	toLocalDesc.DoubleTweak = c.secret

	// The other party sweeps both outputs of a revoked commitment, and a
	// wallet output, in one transaction.
	walletScript := append(
		[]byte{txscript.OP_0, txscript.OP_DATA_20},
		bytes.Repeat([]byte{0x02}, 20)...,
	)
	tx := wire.NewMsgTx(2)
	prevOuts := txscript.NewMultiPrevOutFetcher(nil)
	for i, prevOut := range []*wire.TxOut{
		toRemoteDesc.Output, wire.NewTxOut(5_000, walletScript),
		toLocalDesc.Output,
	} {
		outPoint := wire.OutPoint{Index: uint32(i)}
		tx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: outPoint,
			Sequence:         1,
		})
		prevOuts.AddPrevOut(outPoint, prevOut)
	}
	tx.AddTxOut(&wire.TxOut{Value: 1_000, PkScript: walletScript})
	hashes := txscript.NewTxSigHashes(tx, prevOuts)

	execute := func(idx int, desc *SignDescriptor) error {
		vm, err := txscript.NewEngine(
			desc.Output.PkScript, tx, idx,
			ShrincsVerifyFlags,
			nil, hashes, desc.Output.Value, prevOuts,
		)
		require.NoError(t, err)

		return vm.Execute()
	}

	// Without the fetcher, a transaction with more inputs can't be signed
	// for.
	toRemoteDesc.InputIndex = 0
	_, err := ShrincsCommitSpendDelay(c.otherSigner, toRemoteDesc, tx)
	require.Error(t, err)

	toRemoteDesc.PrevOutputFetcher = prevOuts
	toLocalDesc.PrevOutputFetcher = prevOuts

	script, err := ShrincsRemoteCommitSpend.WitnessGenerator(
		c.otherSigner, toRemoteDesc,
	)(tx, hashes, 0)
	require.NoError(t, err)
	tx.TxIn[0].Witness = script.Witness
	require.NoError(t, execute(0, toRemoteDesc))

	script, err = ShrincsCommitmentRevoke.WitnessGenerator(
		c.otherSigner, toLocalDesc,
	)(tx, hashes, 2)
	require.NoError(t, err)
	tx.TxIn[2].Witness = script.Witness
	require.NoError(t, execute(2, toLocalDesc))

	// A signature is bound to the index of its input.
	tx.TxIn[0].Witness, tx.TxIn[2].Witness = nil, tx.TxIn[0].Witness
	require.Error(t, execute(2, toRemoteDesc))
}
