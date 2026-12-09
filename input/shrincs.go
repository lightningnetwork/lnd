package input

import (
	"bytes"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/shrincs"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
)

// ShrincsPubKey is a SHRINCS public key.
type ShrincsPubKey = [shrincs.PublicKeySize]byte

// ShrincsFundingLeaf returns the leaf of a channel funding output that both
// parties spend with a SHRINCS signature each:
//
//	<0x01 || key1> OP_CHECKSIGVERIFY <0x01 || key2> OP_CHECKSIG
//
// It is a CHECKSIGMUX leaf, version 0xc2, of a P2MR output. The keys are in
// lexicographic order, so that both parties build the same script.
func ShrincsFundingLeaf(keyA, keyB ShrincsPubKey) (txscript.TapLeaf, error) {
	if bytes.Equal(keyA[:], keyB[:]) {
		return txscript.TapLeaf{}, fmt.Errorf("shrincs funding keys " +
			"must differ")
	}

	key1, key2 := sortShrincsKeys(keyA, keyB)
	push1, err := txscript.ShrincsPubKeyPush(key1[:])
	if err != nil {
		return txscript.TapLeaf{}, err
	}
	push2, err := txscript.ShrincsPubKeyPush(key2[:])
	if err != nil {
		return txscript.TapLeaf{}, err
	}

	script, err := txscript.NewScriptBuilder().
		AddData(push1).AddOp(txscript.OP_CHECKSIGVERIFY).
		AddData(push2).AddOp(txscript.OP_CHECKSIG).Script()
	if err != nil {
		return txscript.TapLeaf{}, err
	}

	return txscript.NewTapLeaf(txscript.CheckSigMuxLeafVersion, script), nil
}

// sortShrincsKeys returns two SHRINCS keys in lexicographic order.
func sortShrincsKeys(keyA, keyB ShrincsPubKey) (ShrincsPubKey,
	ShrincsPubKey) {

	if bytes.Compare(keyA[:], keyB[:]) > 0 {
		return keyB, keyA
	}

	return keyA, keyB
}

// ShrincsUnspendableLeaf returns a leaf that can't be spent: its script
// fails. A script that is alone in its tree gets this leaf as a sibling.
//
// The btcd branch this is built against follows BIP 360 as of version 0.12,
// where a P2MR output whose tree is a single leaf is spendable by anyone.
// From version 0.13 on the BIP runs the script of such a leaf, so the sibling
// can go once the node follows that. The leaf has the leaf version of the
// SHRINCS leaves, so it is enforced whenever they are.
func ShrincsUnspendableLeaf() txscript.TapLeaf {
	return txscript.NewTapLeaf(
		txscript.CheckSigMuxLeafVersion, []byte{txscript.OP_RETURN},
	)
}

// ShrincsFundingTree is the script tree of the funding output of a channel
// that both parties spend with a SHRINCS signature each.
type ShrincsFundingTree struct {
	// Leaf is the leaf that spends the funding output.
	Leaf txscript.TapLeaf

	// ControlBlock proves that the leaf is in the tree. It is the last
	// element of a witness that spends the funding output.
	ControlBlock []byte

	// MerkleRoot is the root of the tree, the witness program of the
	// funding output.
	MerkleRoot chainhash.Hash
}

// ShrincsVerifyFlags are the script flags to verify a spend of a P2MR output
// with SHRINCS keys with, the way the mempool does: the standard flags, of
// which the P2MR rules are a part, and the CHECKSIGMUX leaves that hold the
// keys.
const ShrincsVerifyFlags = txscript.StandardVerifyFlags |
	txscript.ScriptVerifyP2MR | txscript.ScriptVerifyCheckSigMux

// NewShrincsFundingTree returns the script tree of the funding output of a
// channel with the SHRINCS funding keys of both parties.
func NewShrincsFundingTree(keyA, keyB ShrincsPubKey) (*ShrincsFundingTree,
	error) {

	leaf, err := ShrincsFundingLeaf(keyA, keyB)
	if err != nil {
		return nil, err
	}

	tree := txscript.AssembleTaprootScriptTree(
		leaf, ShrincsUnspendableLeaf(),
	)
	controlBlock := txscript.P2MRControlBlock{
		LeafVersion:    leaf.LeafVersion,
		InclusionProof: tree.LeafMerkleProofs[0].InclusionProof,
	}

	return &ShrincsFundingTree{
		Leaf:         leaf,
		ControlBlock: controlBlock.ToBytes(),
		MerkleRoot:   tree.RootNode.TapHash(),
	}, nil
}

// ShrincsFundingPkScript returns the script of the funding output of a
// channel with SHRINCS funding keys: a P2MR output, which commits to a script
// tree and to nothing else. The only leaf of the tree that can be spent needs
// a SHRINCS signature of each party.
//
// The output has no key path and holds no elliptic curve key, so nothing on
// chain is exposed to an attacker who can break such keys, neither while the
// channel is open nor when the output is spent.
func ShrincsFundingPkScript(keyA, keyB ShrincsPubKey) ([]byte, error) {
	tree, err := NewShrincsFundingTree(keyA, keyB)
	if err != nil {
		return nil, err
	}

	pkScript, err := txscript.PayToMerkleRootScript(tree.MerkleRoot[:])
	if err != nil {
		return nil, fmt.Errorf("unable to make p2mr pkscript: %w", err)
	}

	return pkScript, nil
}

// GenShrincsFundingScript constructs the funding output of a channel with
// SHRINCS funding keys. It returns the script of the output and the output.
func GenShrincsFundingScript(keyA, keyB ShrincsPubKey,
	amt int64) ([]byte, *wire.TxOut, error) {

	if amt <= 0 {
		return nil, nil, fmt.Errorf("can't create FundTx script with " +
			"zero, or negative coins")
	}

	pkScript, err := ShrincsFundingPkScript(keyA, keyB)
	if err != nil {
		return nil, nil, err
	}

	return pkScript, wire.NewTxOut(amt, pkScript), nil
}

// ShrincsFundingWitness returns the witness that spends a channel funding
// output: the SHRINCS signature of each party, the funding leaf and its
// control block. Each signature ends with its sighash byte.
func ShrincsFundingWitness(keyA ShrincsPubKey, sigA []byte,
	keyB ShrincsPubKey, sigB []byte) (wire.TxWitness, error) {

	tree, err := NewShrincsFundingTree(keyA, keyB)
	if err != nil {
		return nil, err
	}

	// The script checks the first key in order first, so its signature
	// goes on top of the stack.
	sig1, sig2 := sigA, sigB
	if key1, _ := sortShrincsKeys(keyA, keyB); key1 != keyA {
		sig1, sig2 = sigB, sigA
	}

	return wire.TxWitness{
		sig2, sig1, tree.Leaf.Script, tree.ControlBlock,
	}, nil
}

// ShrincsSignature is a SHRINCS signature for a transaction that spends a
// channel funding output, with its sighash byte. It lets such a signature
// take the place of the elliptic curve signature of another channel type.
type ShrincsSignature []byte

// Serialize returns the signature as it goes into a witness.
//
// NOTE: This is part of the Signature interface.
func (s ShrincsSignature) Serialize() []byte {
	return s
}

// Verify always returns false: no elliptic curve key verifies a SHRINCS
// signature. Use VerifyShrincsFundingSig.
//
// NOTE: This is part of the Signature interface.
func (s ShrincsSignature) Verify([]byte, *btcec.PublicKey) bool {
	return false
}

// A compile time check to ensure ShrincsSignature implements Signature.
var _ Signature = (ShrincsSignature)(nil)
