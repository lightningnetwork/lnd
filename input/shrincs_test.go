package input

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/shrincs"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// shrincsFundingFlags are the consensus flags of a block with P2MR active.
const shrincsFundingFlags = txscript.ScriptBip16 |
	txscript.ScriptVerifyWitness | txscript.ScriptVerifyTaproot |
	txscript.ScriptVerifyP2MR | txscript.ScriptVerifyCheckSigMux

// shrincsFundingCtx is the funding output of a channel with SHRINCS funding
// keys, and a transaction that spends it.
type shrincsFundingCtx struct {
	t *testing.T

	aliceSigner, bobSigner *MockSigner
	aliceKey, bobKey       ShrincsPubKey
	keyLoc                 keychain.KeyLocator

	tree     *ShrincsFundingTree
	fundOut  *wire.TxOut
	spendTx  *wire.MsgTx
	prevOuts txscript.PrevOutputFetcher
}

const (
	shrincsTestDepth = 4
	shrincsTestAmt   = 500_000
)

func newShrincsFundingCtx(t *testing.T) *shrincsFundingCtx {
	t.Helper()

	alicePriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	bobPriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	c := &shrincsFundingCtx{
		t: t,
		aliceSigner: NewMockSigner(
			[]*btcec.PrivateKey{alicePriv},
			&chaincfg.RegressionNetParams,
		),
		bobSigner: NewMockSigner(
			[]*btcec.PrivateKey{bobPriv},
			&chaincfg.RegressionNetParams,
		),
		keyLoc: keychain.KeyLocator{
			Family: keychain.KeyFamilyShrincsFunding,
			Index:  7,
		},
	}

	c.aliceKey, err = c.aliceSigner.ShrincsPubKey(
		c.keyLoc, shrincsTestDepth,
	)
	require.NoError(t, err)
	c.bobKey, err = c.bobSigner.ShrincsPubKey(c.keyLoc, shrincsTestDepth)
	require.NoError(t, err)

	c.tree, err = NewShrincsFundingTree(c.aliceKey, c.bobKey)
	require.NoError(t, err)

	pkScript, fundOut, err := GenShrincsFundingScript(
		c.aliceKey, c.bobKey, shrincsTestAmt,
	)
	require.NoError(t, err)
	require.True(t, txscript.IsPayToMerkleRoot(pkScript))
	c.fundOut = fundOut

	c.spendTx = wire.NewMsgTx(2)
	c.spendTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{Index: 1},
	})
	c.spendTx.AddTxOut(&wire.TxOut{
		Value:    shrincsTestAmt - 1000,
		PkScript: pkScript,
	})
	c.prevOuts = txscript.NewCannedPrevOutputFetcher(
		pkScript, shrincsTestAmt,
	)

	return c
}

// sign makes the SHRINCS signature of a party for the spending transaction.
func (c *shrincsFundingCtx) sign(signer *MockSigner, counter uint64) []byte {
	c.t.Helper()

	sig, err := SignShrincsFunding(
		signer, c.keyLoc, shrincsTestDepth, counter, c.spendTx,
		c.fundOut, c.tree.Leaf,
	)
	require.NoError(c.t, err)

	return sig
}

// verify verifies the SHRINCS signature of a party for the spending
// transaction.
func (c *shrincsFundingCtx) verify(key ShrincsPubKey, sig []byte) error {
	return VerifyShrincsFundingSig(
		c.spendTx, c.fundOut, c.tree.Leaf, key, sig,
	)
}

// execute runs the spend with a witness.
func (c *shrincsFundingCtx) execute(witness wire.TxWitness,
	flags txscript.ScriptFlags) error {

	c.t.Helper()

	c.spendTx.TxIn[0].Witness = witness
	vm, err := txscript.NewEngine(
		c.fundOut.PkScript, c.spendTx, 0, flags, nil,
		txscript.NewTxSigHashes(c.spendTx, c.prevOuts),
		c.fundOut.Value, c.prevOuts,
	)
	require.NoError(c.t, err)

	return vm.Execute()
}

// TestShrincsFundingSpend checks that the witness lnd builds for the funding
// output of a channel with SHRINCS funding keys is valid under the consensus
// rules of P2MR, and that nothing less than a signature of each party spends
// the output.
func TestShrincsFundingSpend(t *testing.T) {
	t.Parallel()

	c := newShrincsFundingCtx(t)
	aliceSig := c.sign(c.aliceSigner, 0)
	bobSig := c.sign(c.bobSigner, 3)

	// A signature ends with its sighash byte.
	require.EqualValues(
		t, txscript.SigHashAll, aliceSig[len(aliceSig)-1],
	)
	require.Len(
		t, aliceSig,
		ShrincsStatefulSigSize(shrincs.FXMSSHeight-aliceSig[0])+1,
	)

	// Both signatures verify on their own.
	require.NoError(t, c.verify(c.aliceKey, aliceSig))
	require.NoError(t, c.verify(c.bobKey, bobSig))
	require.Error(t, c.verify(c.bobKey, aliceSig))
	require.Error(t, c.verify(c.aliceKey, nil))

	// The witness is the same whichever party builds it.
	witness, err := ShrincsFundingWitness(
		c.aliceKey, aliceSig, c.bobKey, bobSig,
	)
	require.NoError(t, err)
	mirrored, err := ShrincsFundingWitness(
		c.bobKey, bobSig, c.aliceKey, aliceSig,
	)
	require.NoError(t, err)
	require.Equal(t, witness, mirrored)
	require.LessOrEqual(
		t, witness.SerializeSize(), ShrincsFundingWitnessSize,
	)

	// It spends the output: under the consensus rules, under standard
	// policy, and with the quantum tripwire active, as the output has no
	// elliptic curve key.
	require.NoError(t, c.execute(witness, shrincsFundingFlags))
	require.NoError(t, c.execute(
		witness, ShrincsVerifyFlags,
	))
	require.NoError(t, c.execute(
		witness, shrincsFundingFlags|
			txscript.ScriptVerifyQuantumTripwire,
	))

	// Signatures assigned to the wrong keys don't.
	swapped, err := ShrincsFundingWitness(
		c.aliceKey, bobSig, c.bobKey, aliceSig,
	)
	require.NoError(t, err)
	require.Error(t, c.execute(swapped, shrincsFundingFlags))

	// One party can't spend the output alone, with its own signatures in
	// both places or with an empty one for the other party.
	aliceSig2 := c.sign(c.aliceSigner, 1)
	alone, err := ShrincsFundingWitness(
		c.aliceKey, aliceSig, c.bobKey, aliceSig2,
	)
	require.NoError(t, err)
	require.Error(t, c.execute(alone, shrincsFundingFlags))

	missing, err := ShrincsFundingWitness(
		c.aliceKey, aliceSig, c.bobKey, nil,
	)
	require.NoError(t, err)
	require.Error(t, c.execute(missing, shrincsFundingFlags))

	// The output has no key path: a lone signature spends nothing.
	require.Error(t, c.execute(
		wire.TxWitness{make([]byte, 64)}, shrincsFundingFlags,
	))

	// The other leaf of the tree can't be spent.
	sibling := ShrincsUnspendableLeaf()
	fundingLeafHash := c.tree.Leaf.TapHash()
	siblingCtrlBlock := txscript.P2MRControlBlock{
		LeafVersion:    sibling.LeafVersion,
		InclusionProof: fundingLeafHash[:],
	}
	siblingWitness := wire.TxWitness{
		sibling.Script, siblingCtrlBlock.ToBytes(),
	}
	err = c.execute(siblingWitness, shrincsFundingFlags)
	require.Error(t, err)
	require.True(t, txscript.IsErrorCode(err, txscript.ErrEarlyReturn))

	// Nor can the tree be opened as a single leaf, which anyone could
	// spend: the funding leaf is at depth one.
	shallow := wire.TxWitness{
		aliceSig, bobSig, c.tree.Leaf.Script,
		c.tree.ControlBlock[:1],
	}
	err = c.execute(shallow, shrincsFundingFlags)
	require.Error(t, err)
	require.True(t, txscript.IsErrorCode(
		err, txscript.ErrWitnessProgramMismatch,
	))

	// A signature for another transaction doesn't verify.
	c.spendTx.TxOut[0].Value--
	require.Error(t, c.execute(witness, shrincsFundingFlags))
	require.Error(t, c.verify(c.aliceKey, aliceSig))
}

// TestShrincsFundingSigEncoding checks that only a signature exactly as
// consensus accepts it in the witness verifies.
func TestShrincsFundingSigEncoding(t *testing.T) {
	t.Parallel()

	c := newShrincsFundingCtx(t)
	sig := c.sign(c.aliceSigner, 0)
	require.NoError(t, c.verify(c.aliceKey, sig))

	// Without its sighash byte.
	require.Error(t, c.verify(c.aliceKey, sig[:len(sig)-1]))

	// With another sighash type, also one consensus accepts.
	for _, hashType := range []txscript.SigHashType{
		txscript.SigHashDefault, txscript.SigHashNone,
		txscript.SigHashAll | txscript.SigHashAnyOneCanPay, 0x04,
	} {
		other := bytes.Clone(sig)
		other[len(other)-1] = byte(hashType)
		require.Error(t, c.verify(c.aliceKey, other))
	}

	// With a trailing byte, or a flipped bit.
	require.Error(t, c.verify(c.aliceKey, append(bytes.Clone(sig), 0x01)))
	flipped := bytes.Clone(sig)
	flipped[20] ^= 1
	require.Error(t, c.verify(c.aliceKey, flipped))

	// A sighash byte alone.
	require.Error(t, c.verify(c.aliceKey, []byte{0x01}))

	// The wrapper for a signature takes the place of an elliptic curve
	// signature, and no elliptic curve key verifies it.
	wrapped := ShrincsSignature(sig)
	require.Equal(t, sig, wrapped.Serialize())
	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	require.False(t, wrapped.Verify(make([]byte, 32), priv.PubKey()))
}

// TestShrincsFundingTree checks the script tree of the funding output.
func TestShrincsFundingTree(t *testing.T) {
	t.Parallel()

	c := newShrincsFundingCtx(t)

	// The tree does not depend on the order of the keys.
	mirrored, err := NewShrincsFundingTree(c.bobKey, c.aliceKey)
	require.NoError(t, err)
	require.Equal(t, c.tree, mirrored)
	require.Equal(
		t, txscript.CheckSigMuxLeafVersion, c.tree.Leaf.LeafVersion,
	)
	require.Len(t, c.tree.Leaf.Script, ShrincsFundingLeafScriptSize)

	// The funding leaf is at depth one, next to a leaf that can't be
	// spent: the output commits to both.
	require.Len(t, c.tree.ControlBlock, 1+32)
	sibling := ShrincsUnspendableLeaf()
	siblingHash := sibling.TapHash()
	require.Equal(t, siblingHash[:], c.tree.ControlBlock[1:])
	require.Equal(t, []byte{txscript.OP_RETURN}, sibling.Script)

	pkScript, err := ShrincsFundingPkScript(c.aliceKey, c.bobKey)
	require.NoError(t, err)
	require.Equal(t, c.fundOut.PkScript, pkScript)
	require.Equal(
		t, append(
			[]byte{txscript.OP_2, txscript.OP_DATA_32},
			c.tree.MerkleRoot[:]...,
		), pkScript,
	)

	// The output is another one for other keys.
	otherScript, err := ShrincsFundingPkScript(c.aliceKey, ShrincsPubKey{})
	require.NoError(t, err)
	require.NotEqual(t, pkScript, otherScript)

	// Two times the same key would let one party spend alone.
	_, err = NewShrincsFundingTree(c.aliceKey, c.aliceKey)
	require.Error(t, err)
	_, _, err = GenShrincsFundingScript(
		c.aliceKey, c.aliceKey, shrincsTestAmt,
	)
	require.Error(t, err)

	// A funding output has a value.
	_, _, err = GenShrincsFundingScript(c.aliceKey, c.bobKey, 0)
	require.Error(t, err)
}

// TestShrincsFundingStateless checks that a key signs statelessly past the
// capacity of its stateful tree, and that only stateful signatures are
// accepted for a commitment.
func TestShrincsFundingStateless(t *testing.T) {
	t.Parallel()

	c := newShrincsFundingCtx(t)

	capacity := uint64(1) << shrincsTestDepth
	stateful := c.sign(c.aliceSigner, capacity-1)
	require.False(t, txscript.IsStatelessShrincsSig(stateful))
	require.NoError(t, CheckShrincsCommitSigSize(stateful))

	stateless := c.sign(c.aliceSigner, capacity)
	require.True(t, txscript.IsStatelessShrincsSig(stateless))
	require.Len(t, stateless, shrincs.StatelessSignatureSize+1)
	require.NoError(t, c.verify(c.aliceKey, stateless))
	require.ErrorIs(
		t, CheckShrincsCommitSigSize(stateless), ErrShrincsSigTooLarge,
	)

	// A stateless signature spends the output as well.
	witness, err := ShrincsFundingWitness(
		c.aliceKey, stateless, c.bobKey, c.sign(c.bobSigner, 0),
	)
	require.NoError(t, err)
	require.NoError(t, c.execute(
		witness, ShrincsVerifyFlags,
	))

	// The largest stateful signature a commitment may carry is the one of
	// a key with the deepest tree.
	largest := make([]byte, ShrincsFundingMaxSigSize)
	require.NoError(t, CheckShrincsCommitSigSize(largest))
	tooLarge := make([]byte, ShrincsFundingMaxSigSize+1)
	require.ErrorIs(
		t, CheckShrincsCommitSigSize(tooLarge), ErrShrincsSigTooLarge,
	)
}
