package input

import (
	"crypto/sha256"
	"fmt"

	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/keychain"
)

// ShrincsCommitTreeDepth is the depth of the stateful tree of a SHRINCS
// commitment key. Such a key only signs transactions that sweep a commitment
// output on chain, once per attempt, so a key of depth 12 with its 4096
// signatures of 726 bytes lasts for every fee bump of every sweep.
const ShrincsCommitTreeDepth = 12

// ShrincsRevocationHash returns the revocation hash of a commitment of a
// channel with SHRINCS funding keys: the hash of the per commitment secret.
// The owner of a commitment hands the hash to the other party before the
// commitment is signed, and the secret once the commitment is revoked. The
// secret then spends the to_local output of the revoked commitment, together
// with a signature of the other party.
func ShrincsRevocationHash(commitSecret []byte) [32]byte {
	return sha256.Sum256(commitSecret)
}

// MerkleRootDescriptor is a script descriptor of a P2MR output: next to the
// script of each spending path, it gives the merkle path that proves that
// the script is a leaf of the tree of the output.
type MerkleRootDescriptor interface {
	ScriptDescriptor

	// MerklePathForPath returns the merkle path of the leaf of the given
	// spending path: the hashes of its siblings up to the root. For
	// unknown paths, an error is returned.
	MerklePathForPath(path ScriptPath) ([]byte, error)
}

// ShrincsCommitScript is the script of an output of the commitment
// transaction of a channel with SHRINCS funding keys: a P2MR output whose
// leaves are checked against SHRINCS keys.
type ShrincsCommitScript struct {
	pkScript []byte

	// leaves are the leaves of the spending paths of the output, with
	// their merkle paths.
	leaves      map[ScriptPath]txscript.TapLeaf
	merklePaths map[ScriptPath][]byte

	// signPath is the spending path that a party signs with its own key.
	signPath ScriptPath
}

// A compile time check to ensure ShrincsCommitScript implements the
// MerkleRootDescriptor interface.
var _ MerkleRootDescriptor = (*ShrincsCommitScript)(nil)

// newShrincsCommitScript makes the P2MR output of two leaves, each of which
// belongs to a spending path. A leaf without a path can't be spent.
func newShrincsCommitScript(signPath ScriptPath, leafA txscript.TapLeaf,
	pathA ScriptPath, leafB txscript.TapLeaf,
	pathB *ScriptPath) (*ShrincsCommitScript, error) {

	tree := txscript.AssembleTaprootScriptTree(leafA, leafB)
	rootHash := tree.RootNode.TapHash()

	pkScript, err := txscript.PayToMerkleRootScript(rootHash[:])
	if err != nil {
		return nil, err
	}

	script := &ShrincsCommitScript{
		pkScript: pkScript,
		leaves: map[ScriptPath]txscript.TapLeaf{
			pathA: leafA,
		},
		merklePaths: map[ScriptPath][]byte{
			pathA: tree.LeafMerkleProofs[0].InclusionProof,
		},
		signPath: signPath,
	}
	if pathB != nil {
		script.leaves[*pathB] = leafB
		script.merklePaths[*pathB] =
			tree.LeafMerkleProofs[1].InclusionProof
	}

	return script, nil
}

// PkScript is the public key script that commits to the final contract.
//
// NOTE: This is part of the ScriptDescriptor interface.
func (s *ShrincsCommitScript) PkScript() []byte {
	return s.pkScript
}

// WitnessScriptToSign returns the leaf script that the owner of the output
// signs to spend it.
//
// NOTE: This is part of the ScriptDescriptor interface.
func (s *ShrincsCommitScript) WitnessScriptToSign() []byte {
	return s.leaves[s.signPath].Script
}

// WitnessScriptForPath returns the leaf script of the given spending path.
//
// NOTE: This is part of the ScriptDescriptor interface.
func (s *ShrincsCommitScript) WitnessScriptForPath(
	path ScriptPath) ([]byte, error) {

	leaf, ok := s.leaves[path]
	if !ok {
		return nil, fmt.Errorf("unknown script path: %v", path)
	}

	return leaf.Script, nil
}

// MerklePathForPath returns the merkle path of the leaf of the given spending
// path.
//
// NOTE: This is part of the MerkleRootDescriptor interface.
func (s *ShrincsCommitScript) MerklePathForPath(
	path ScriptPath) ([]byte, error) {

	merklePath, ok := s.merklePaths[path]
	if !ok {
		return nil, fmt.Errorf("unknown script path: %v", path)
	}

	return merklePath, nil
}

// shrincsLeaf returns a CHECKSIGMUX leaf with the given script.
func shrincsLeaf(builder *txscript.ScriptBuilder) (txscript.TapLeaf, error) {
	script, err := builder.Script()
	if err != nil {
		return txscript.TapLeaf{}, err
	}

	return txscript.NewTapLeaf(txscript.CheckSigMuxLeafVersion, script), nil
}

// ShrincsCommitDelayLeaf returns the leaf that the owner of a commitment
// transaction spends its to_local output with, once the output has csvDelay
// confirmations:
//
//	<csvDelay> OP_CHECKSEQUENCEVERIFY OP_DROP
//	<0x01 || selfKey> OP_CHECKSIG
func ShrincsCommitDelayLeaf(csvDelay uint32,
	selfKey ShrincsPubKey) (txscript.TapLeaf, error) {

	keyPush, err := txscript.ShrincsPubKeyPush(selfKey[:])
	if err != nil {
		return txscript.TapLeaf{}, err
	}

	return shrincsLeaf(txscript.NewScriptBuilder().
		AddInt64(int64(csvDelay)).
		AddOp(txscript.OP_CHECKSEQUENCEVERIFY).
		AddOp(txscript.OP_DROP).
		AddData(keyPush).
		AddOp(txscript.OP_CHECKSIG))
}

// ShrincsCommitRevokeLeaf returns the leaf that the other party spends the
// to_local output of a revoked commitment transaction with. It takes the per
// commitment secret, which the owner reveals when it revokes the commitment,
// and a signature of the other party:
//
//	OP_SHA256 <revocationHash> OP_EQUALVERIFY
//	<0x01 || revokeKey> OP_CHECKSIG
//
// The secret alone spends nothing, so it doesn't matter who else learns it.
func ShrincsCommitRevokeLeaf(revocationHash [32]byte,
	revokeKey ShrincsPubKey) (txscript.TapLeaf, error) {

	keyPush, err := txscript.ShrincsPubKeyPush(revokeKey[:])
	if err != nil {
		return txscript.TapLeaf{}, err
	}

	return shrincsLeaf(txscript.NewScriptBuilder().
		AddOp(txscript.OP_SHA256).
		AddData(revocationHash[:]).
		AddOp(txscript.OP_EQUALVERIFY).
		AddData(keyPush).
		AddOp(txscript.OP_CHECKSIG))
}

// ShrincsCommitRemoteLeaf returns the leaf that the party that doesn't own a
// commitment transaction spends its to_remote output with, once the output
// has one confirmation:
//
//	<0x01 || remoteKey> OP_CHECKSIGVERIFY OP_1 OP_CHECKSEQUENCEVERIFY
func ShrincsCommitRemoteLeaf(remoteKey ShrincsPubKey) (txscript.TapLeaf,
	error) {

	keyPush, err := txscript.ShrincsPubKeyPush(remoteKey[:])
	if err != nil {
		return txscript.TapLeaf{}, err
	}

	return shrincsLeaf(txscript.NewScriptBuilder().
		AddData(keyPush).
		AddOp(txscript.OP_CHECKSIGVERIFY).
		AddOp(txscript.OP_1).
		AddOp(txscript.OP_CHECKSEQUENCEVERIFY))
}

// IsShrincsCommitRemoteLeaf returns true if the script is the leaf of a
// to_remote output, and false if it is a leaf of a to_local output. The
// former starts with a key, the latter with a number or a hash opcode. The
// script can be the witness script of a sign descriptor, which has the
// merkle path of the leaf behind it.
func IsShrincsCommitRemoteLeaf(leafScript []byte) bool {
	return len(leafScript) > 0 &&
		leafScript[0] == txscript.CheckSigMuxPubKeySize
}

// shrincsCommitMerklePathSize is the size of the merkle path of a leaf of a
// commitment output: every such leaf has one sibling.
const shrincsCommitMerklePathSize = sha256.Size

// splitShrincsWitnessScript splits the witness script of a sign descriptor
// for a commitment output into the leaf script and the merkle path of the
// leaf.
func splitShrincsWitnessScript(witnessScript []byte) ([]byte, []byte, error) {
	if len(witnessScript) <= shrincsCommitMerklePathSize {
		return nil, nil, fmt.Errorf("sign descriptor without the "+
			"merkle path of its shrincs leaf: %d bytes",
			len(witnessScript))
	}
	split := len(witnessScript) - shrincsCommitMerklePathSize

	return witnessScript[:split], witnessScript[split:], nil
}

// NewShrincsLocalCommitScript returns the script of the to_local output of a
// commitment transaction of a channel with SHRINCS funding keys. The owner of
// the commitment spends it with selfKey after csvDelay blocks. If the
// commitment is revoked, the other party spends it right away with revokeKey
// and the per commitment secret behind the revocation hash.
func NewShrincsLocalCommitScript(csvDelay uint32, selfKey,
	revokeKey ShrincsPubKey,
	revocationHash [32]byte) (*ShrincsCommitScript, error) {

	delayLeaf, err := ShrincsCommitDelayLeaf(csvDelay, selfKey)
	if err != nil {
		return nil, err
	}
	revokeLeaf, err := ShrincsCommitRevokeLeaf(revocationHash, revokeKey)
	if err != nil {
		return nil, err
	}

	revokePath := ScriptPathRevocation

	return newShrincsCommitScript(
		ScriptPathDelay, delayLeaf, ScriptPathDelay, revokeLeaf,
		&revokePath,
	)
}

// NewShrincsRemoteCommitScript returns the script of the to_remote output of
// a commitment transaction of a channel with SHRINCS funding keys. The party
// that doesn't own the commitment spends it with remoteKey after one block.
// The second leaf of its tree can't be spent.
func NewShrincsRemoteCommitScript(
	remoteKey ShrincsPubKey) (*ShrincsCommitScript, error) {

	remoteLeaf, err := ShrincsCommitRemoteLeaf(remoteKey)
	if err != nil {
		return nil, err
	}

	script, err := newShrincsCommitScript(
		ScriptPathDelay, remoteLeaf, ScriptPathDelay,
		ShrincsUnspendableLeaf(), nil,
	)
	if err != nil {
		return nil, err
	}

	// The one leaf of the output is its success path as well: callers
	// ask for either, as they do for the to_remote output of other
	// channel types.
	script.leaves[ScriptPathSuccess] = script.leaves[ScriptPathDelay]
	script.merklePaths[ScriptPathSuccess] =
		script.merklePaths[ScriptPathDelay]

	return script, nil
}

// ShrincsCommitSignDesc returns the sign descriptor that spends a commitment
// output of a channel with SHRINCS funding keys through one of its paths,
// with the SHRINCS commitment key derived from the wallet key at the locator.
//
// The descriptor holds all a signer needs after a restart, in the fields that
// are stored wherever a sign descriptor is: the key locator, and in
// WitnessScript the leaf script followed by the merkle path of the leaf. A
// SHRINCS key is not tweaked, so the descriptor has no single tweak. For the
// revocation path, the caller sets the per commitment secret as the double
// tweak.
func ShrincsCommitSignDesc(script MerkleRootDescriptor, path ScriptPath,
	keyLoc keychain.KeyLocator, value int64) (*SignDescriptor, error) {

	leafScript, err := script.WitnessScriptForPath(path)
	if err != nil {
		return nil, err
	}
	merklePath, err := script.MerklePathForPath(path)
	if err != nil {
		return nil, err
	}
	if len(merklePath) != shrincsCommitMerklePathSize {
		return nil, fmt.Errorf("merkle path of %d bytes for a "+
			"commitment output", len(merklePath))
	}

	witnessScript := make([]byte, 0, len(leafScript)+len(merklePath))
	witnessScript = append(witnessScript, leafScript...)
	witnessScript = append(witnessScript, merklePath...)

	return &SignDescriptor{
		KeyDesc: keychain.KeyDescriptor{
			KeyLocator: keyLoc,
		},
		WitnessScript: witnessScript,
		Output: &wire.TxOut{
			PkScript: script.PkScript(),
			Value:    value,
		},
		HashType: shrincsFundingSigHashType,
	}, nil
}

// shrincsCommitSpend signs a transaction that spends a commitment output of
// a channel with SHRINCS funding keys. It returns the signature with its
// sighash byte, the leaf script that is spent and its control block.
//
// Every call takes another state counter of the key, which the signer keeps
// track of: a transaction that replaces an earlier one is another message.
func shrincsCommitSpend(signer Signer, signDesc *SignDescriptor,
	sweepTx *wire.MsgTx) ([]byte, []byte, []byte, error) {

	return shrincsLeafSpend(
		signer, signDesc, sweepTx, ShrincsCommitTreeDepth,
	)
}

// shrincsLeafSpend signs a transaction that spends a P2MR output through a
// leaf with a single SHRINCS key, whose tree has the given depth. The sign
// descriptor names the key by its locator, and has the leaf script and its
// merkle path as its witness script. It returns the signature with its
// sighash byte, the leaf script and its control block.
func shrincsLeafSpend(signer Signer, signDesc *SignDescriptor,
	sweepTx *wire.MsgTx, treeDepth uint8) ([]byte, []byte, []byte, error) {

	shrincsSigner, ok := signer.(ShrincsSigner)
	if !ok {
		return nil, nil, nil, ErrNoShrincsSigner
	}

	leafScript, merklePath, err := splitShrincsWitnessScript(
		signDesc.WitnessScript,
	)
	if err != nil {
		return nil, nil, nil, err
	}
	controlBlock := txscript.P2MRControlBlock{
		LeafVersion:    txscript.CheckSigMuxLeafVersion,
		InclusionProof: merklePath,
	}

	// The signature commits to all outputs that the transaction spends,
	// which a sweep with more inputs than ours can only get from the
	// fetcher.
	prevOuts := signDesc.PrevOutputFetcher
	if prevOuts == nil {
		if len(sweepTx.TxIn) != 1 {
			return nil, nil, nil, fmt.Errorf("no previous "+
				"outputs for a shrincs spend with %d inputs",
				len(sweepTx.TxIn))
		}

		prevOuts = txscript.NewCannedPrevOutputFetcher(
			signDesc.Output.PkScript, signDesc.Output.Value,
		)
	}

	sigHash, err := txscript.CalcCheckSigMuxSignatureHash(
		txscript.NewTxSigHashes(sweepTx, prevOuts),
		shrincsFundingSigHashType, sweepTx, signDesc.InputIndex,
		prevOuts, txscript.NewTapLeaf(
			txscript.CheckSigMuxLeafVersion, leafScript,
		), txscript.CheckSigMuxFlagShrincs,
	)
	if err != nil {
		return nil, nil, nil, err
	}

	sig, err := shrincsSigner.SignShrincsNext(
		signDesc.KeyDesc.KeyLocator, treeDepth, sigHash,
	)
	if err != nil {
		return nil, nil, nil, err
	}
	sig = append(sig, byte(shrincsFundingSigHashType))

	return sig, leafScript, controlBlock.ToBytes(), nil
}

// ShrincsCommitSpendDelay constructs the witness that spends a commitment
// output of a channel with SHRINCS funding keys with a signature alone: the
// to_local output on our own commitment once its delay has passed, or the
// to_remote output on the commitment of the other party.
func ShrincsCommitSpendDelay(signer Signer, signDesc *SignDescriptor,
	sweepTx *wire.MsgTx) (wire.TxWitness, error) {

	sig, leafScript, controlBlock, err := shrincsCommitSpend(
		signer, signDesc, sweepTx,
	)
	if err != nil {
		return nil, err
	}

	return wire.TxWitness{sig, leafScript, controlBlock}, nil
}

// ShrincsCommitSpendRevoke constructs the witness that spends the to_local
// output of a revoked commitment of the other party: our signature and the
// per commitment secret, which the descriptor holds as its double tweak.
func ShrincsCommitSpendRevoke(signer Signer, signDesc *SignDescriptor,
	sweepTx *wire.MsgTx) (wire.TxWitness, error) {

	if signDesc.DoubleTweak == nil {
		return nil, fmt.Errorf("cannot generate shrincs revocation " +
			"witness without the commitment secret")
	}

	sig, leafScript, controlBlock, err := shrincsCommitSpend(
		signer, signDesc, sweepTx,
	)
	if err != nil {
		return nil, err
	}

	return wire.TxWitness{
		sig, signDesc.DoubleTweak.Serialize(), leafScript,
		controlBlock,
	}, nil
}
