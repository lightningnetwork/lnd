package input

import (
	"encoding/binary"
	"fmt"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/keychain"
)

// ShrincsWalletTreeDepth is the depth of the stateful tree of the SHRINCS key
// of a P2MR wallet address. Every address has a key of its own, which signs
// once for every output of the address that is spent, and again for every
// candidate of the spending transaction: a sweep is signed anew whenever its
// fee changes. A key with a tree of depth 10 makes 1024 stateful signatures,
// and stateless ones after that, which are valid but eight times as large as
// fees are estimated for.
const ShrincsWalletTreeDepth = 10

// HasStatefulSignature returns whether an input of the given witness type is
// spent with a stateful SHRINCS signature. Every signature for such an input
// uses up a one-time key, also for a transaction that is never published.
func HasStatefulSignature(witnessType WitnessType) bool {
	switch witnessType {
	case ShrincsLocalCommitSpend, ShrincsRemoteCommitSpend,
		ShrincsCommitmentRevoke, ShrincsWalletSpend:

		return true

	default:
		return false
	}
}

// ShrincsWalletLeaf returns the leaf that spends the output of a P2MR wallet
// address, a CHECKSIGMUX leaf with a single SHRINCS key:
//
//	<0x01 || key> OP_CHECKSIG
func ShrincsWalletLeaf(key ShrincsPubKey) (txscript.TapLeaf, error) {
	keyPush, err := txscript.ShrincsPubKeyPush(key[:])
	if err != nil {
		return txscript.TapLeaf{}, err
	}

	builder := txscript.NewScriptBuilder()
	builder.AddData(keyPush)
	builder.AddOp(txscript.OP_CHECKSIG)

	return shrincsLeaf(builder)
}

// ShrincsWalletAddr is a P2MR wallet address: an output that commits to a
// script tree with one leaf that can be spent, which holds a SHRINCS key, and
// to nothing else. Nothing on chain tells whose output it is, or what key
// spends it, until it is spent. The spend reveals the SHRINCS key and a
// signature, both of which are safe to show.
type ShrincsWalletAddr struct {
	// KeyLoc locates the wallet key that the seed of the SHRINCS key is
	// derived from.
	KeyLoc keychain.KeyLocator

	// TreeDepth is the depth of the stateful tree of the SHRINCS key.
	TreeDepth uint8

	// LeafScript is the script of the leaf that spends the output.
	LeafScript []byte

	// MerklePath is the merkle path of that leaf: the hash of the leaf
	// next to it, which can't be spent. It is there because a script tree
	// that is a single leaf is spendable by anyone.
	MerklePath []byte

	// MerkleRoot is the root of the script tree, the witness program of
	// the output.
	MerkleRoot chainhash.Hash
}

// NewShrincsWalletAddr returns the P2MR wallet address of a SHRINCS key.
func NewShrincsWalletAddr(keyLoc keychain.KeyLocator, treeDepth uint8,
	key ShrincsPubKey) (*ShrincsWalletAddr, error) {

	leaf, err := ShrincsWalletLeaf(key)
	if err != nil {
		return nil, err
	}

	tree := txscript.AssembleTaprootScriptTree(
		leaf, ShrincsUnspendableLeaf(),
	)

	return &ShrincsWalletAddr{
		KeyLoc:     keyLoc,
		TreeDepth:  treeDepth,
		LeafScript: leaf.Script,
		MerklePath: tree.LeafMerkleProofs[0].InclusionProof,
		MerkleRoot: tree.RootNode.TapHash(),
	}, nil
}

// PkScript returns the output script of the address.
func (a *ShrincsWalletAddr) PkScript() ([]byte, error) {
	return txscript.PayToMerkleRootScript(a.MerkleRoot[:])
}

// shrincsWalletAddrHeaderSize is the size of the fixed part of an encoded
// P2MR wallet address: the key family, the key index and the tree depth.
const shrincsWalletAddrHeaderSize = 4 + 4 + 1

// Encode serializes what the wallet needs to spend an output of the address.
// The wallet stores it with the address.
func (a *ShrincsWalletAddr) Encode() []byte {
	b := make([]byte, 0, shrincsWalletAddrHeaderSize+len(a.LeafScript)+
		len(a.MerklePath))

	b = binary.BigEndian.AppendUint32(b, uint32(a.KeyLoc.Family))
	b = binary.BigEndian.AppendUint32(b, a.KeyLoc.Index)
	b = append(b, a.TreeDepth)
	b = append(b, a.LeafScript...)

	return append(b, a.MerklePath...)
}

// DecodeShrincsWalletAddr parses a P2MR wallet address that Encode wrote, and
// checks that it is the address of the given output script.
func DecodeShrincsWalletAddr(b, pkScript []byte) (*ShrincsWalletAddr,
	error) {

	if len(b) <= shrincsWalletAddrHeaderSize+shrincsCommitMerklePathSize {
		return nil, fmt.Errorf("p2mr wallet address of %d bytes",
			len(b))
	}

	addr := &ShrincsWalletAddr{
		KeyLoc: keychain.KeyLocator{
			Family: keychain.KeyFamily(binary.BigEndian.Uint32(b)),
			Index:  binary.BigEndian.Uint32(b[4:]),
		},
		TreeDepth: b[8],
	}

	rest := b[shrincsWalletAddrHeaderSize:]
	pathStart := len(rest) - shrincsCommitMerklePathSize
	addr.LeafScript = rest[:pathStart]
	addr.MerklePath = rest[pathStart:]

	controlBlock := txscript.P2MRControlBlock{
		LeafVersion:    txscript.CheckSigMuxLeafVersion,
		InclusionProof: addr.MerklePath,
	}
	copy(addr.MerkleRoot[:], controlBlock.RootHash(addr.LeafScript))

	wantScript, err := addr.PkScript()
	if err != nil {
		return nil, err
	}
	if string(wantScript) != string(pkScript) {
		return nil, fmt.Errorf("p2mr wallet address is not the one "+
			"of output script %x", pkScript)
	}

	return addr, nil
}

// SignDesc returns the sign descriptor to spend an output of the address
// with. The key of the descriptor is the wallet key that the SHRINCS key is
// derived from, and its witness script is the leaf script followed by its
// merkle path.
func (a *ShrincsWalletAddr) SignDesc(output *wire.TxOut, inputIndex int,
	prevOuts txscript.PrevOutputFetcher) *SignDescriptor {

	witnessScript := make(
		[]byte, 0, len(a.LeafScript)+len(a.MerklePath),
	)
	witnessScript = append(witnessScript, a.LeafScript...)
	witnessScript = append(witnessScript, a.MerklePath...)

	return &SignDescriptor{
		KeyDesc: keychain.KeyDescriptor{
			KeyLocator: a.KeyLoc,
		},
		WitnessScript:     witnessScript,
		Output:            output,
		HashType:          shrincsFundingSigHashType,
		InputIndex:        inputIndex,
		PrevOutputFetcher: prevOuts,
	}
}

// ShrincsWalletSpendWitness signs a transaction that spends an output of a
// P2MR wallet address, and returns the witness of the input. The signature
// takes the next state counter of the SHRINCS key of the address, which the
// signer keeps: a transaction that replaces an earlier one is another
// message, and is signed with another one-time key.
func ShrincsWalletSpendWitness(signer Signer, addr *ShrincsWalletAddr,
	tx *wire.MsgTx, output *wire.TxOut, inputIndex int,
	prevOuts txscript.PrevOutputFetcher) (wire.TxWitness, error) {

	sig, leafScript, controlBlock, err := shrincsLeafSpend(
		signer, addr.SignDesc(output, inputIndex, prevOuts), tx,
		addr.TreeDepth,
	)
	if err != nil {
		return nil, err
	}

	return wire.TxWitness{sig, leafScript, controlBlock}, nil
}
