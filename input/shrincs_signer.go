package input

import (
	"crypto/sha256"
	"fmt"
	"sync"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/shrincs"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/keychain"
)

// ShrincsSigner is implemented by signers that can sign with SHRINCS funding
// keys. Each key is derived from a wallet key, and has a balanced stateful
// tree of the given depth.
//
// A SHRINCS key signs statefully: every signature uses a state counter, and a
// counter must never sign two different messages. A key is signed with in one
// of two ways, never both: either the caller keeps the counter and persists
// the next one before it releases a signature, or the signer does.
type ShrincsSigner interface {
	// ShrincsPubKey returns the public key of the SHRINCS key derived
	// from the wallet key at the locator.
	ShrincsPubKey(keyLoc keychain.KeyLocator,
		treeDepth uint8) (ShrincsPubKey, error)

	// SignShrincs signs a digest with the SHRINCS key derived from the
	// wallet key at the locator. It makes a stateful signature with the
	// counter, or a stateless one once the counter is beyond the capacity
	// of the stateful tree.
	SignShrincs(keyLoc keychain.KeyLocator, treeDepth uint8,
		counter uint64, digest []byte) ([]byte, error)

	// SignShrincsNext signs a digest with the SHRINCS key derived from
	// the wallet key at the locator, with the next unused state counter
	// of that key. The signer keeps the counter, and stores the one after
	// it before it signs. It is for keys whose signatures aren't tied to
	// a state of the caller, such as the keys that sweep outputs on
	// chain.
	SignShrincsNext(keyLoc keychain.KeyLocator, treeDepth uint8,
		digest []byte) ([]byte, error)
}

// ErrNoShrincsSigner is returned when a signer can't sign with SHRINCS keys.
var ErrNoShrincsSigner = fmt.Errorf("signer does not support SHRINCS keys")

// ShrincsSeedFromPrivKey derives the seed of a SHRINCS key from a wallet key.
// The seed is the secret seed, the PRF key and the public seed of the key.
func ShrincsSeedFromPrivKey(priv *btcec.PrivateKey) [shrincs.SeedSize]byte {
	raw := priv.Serialize()
	secret := sha256.Sum256(
		append([]byte("lnd/shrincs/funding/secret"), raw...),
	)
	public := sha256.Sum256(
		append([]byte("lnd/shrincs/funding/public"), raw...),
	)

	var seed [shrincs.SeedSize]byte
	copy(seed[:], secret[:])
	copy(seed[sha256.Size:], public[:])

	return seed
}

// shrincsCacheKey identifies a SHRINCS key of a wallet.
type shrincsCacheKey struct {
	keyLoc    keychain.KeyLocator
	treeDepth uint8
}

// ShrincsSignerCache keeps the SHRINCS keys of a wallet in memory. Building
// the stateful tree of a key takes 2^depth one-time key generations, so it is
// done once per key.
type ShrincsSignerCache struct {
	mu      sync.Mutex
	signers map[shrincsCacheKey]*ShrincsKey

	// counters are the next unused state counters of the keys that a
	// signer without a database keeps the counters of itself.
	counters map[shrincsCacheKey]uint64
}

// NewShrincsSignerCache returns an empty cache.
func NewShrincsSignerCache() *ShrincsSignerCache {
	return &ShrincsSignerCache{
		signers:  make(map[shrincsCacheKey]*ShrincsKey),
		counters: make(map[shrincsCacheKey]uint64),
	}
}

// NextCounter returns the next unused state counter of a key, and moves past
// it. The counters only live in memory, so this is for signers of tests. A
// wallet must store the counter after the one it hands out first.
func (c *ShrincsSignerCache) NextCounter(keyLoc keychain.KeyLocator,
	treeDepth uint8) uint64 {

	c.mu.Lock()
	defer c.mu.Unlock()

	cacheKey := shrincsCacheKey{keyLoc: keyLoc, treeDepth: treeDepth}
	counter := c.counters[cacheKey]
	c.counters[cacheKey] = counter + 1

	return counter
}

// Signer returns the SHRINCS key for a wallet key. The wallet key is only
// fetched when the SHRINCS key is not in the cache yet.
func (c *ShrincsSignerCache) Signer(keyLoc keychain.KeyLocator,
	treeDepth uint8,
	fetchPrivKey func() (*btcec.PrivateKey, error)) (*ShrincsKey,
	error) {

	c.mu.Lock()
	defer c.mu.Unlock()

	cacheKey := shrincsCacheKey{keyLoc: keyLoc, treeDepth: treeDepth}
	if signer, ok := c.signers[cacheKey]; ok {
		return signer, nil
	}

	priv, err := fetchPrivKey()
	if err != nil {
		return nil, err
	}

	seed := ShrincsSeedFromPrivKey(priv)
	signer, err := NewShrincsKey(seed, treeDepth)
	if err != nil {
		return nil, err
	}
	c.signers[cacheKey] = signer

	return signer, nil
}

// ShrincsKey is a SHRINCS key with a balanced stateful tree. It keeps the
// nodes of the tree that its stateful signatures need, so a signature doesn't
// compute the tree again.
type ShrincsKey struct {
	// mu guards the node cache of the key, which a signature moves.
	mu sync.Mutex

	priv *shrincs.PrivateKey
}

// NewShrincsKey generates the SHRINCS key of a seed, with a balanced stateful
// tree of the given depth. This takes 2^depth one-time key generations.
func NewShrincsKey(seed [shrincs.SeedSize]byte,
	treeDepth uint8) (*ShrincsKey, error) {

	priv, err := shrincs.GenerateKey(
		seed[:], shrincs.Structure{
			Shape: shrincs.ShapeBalanced,
			Depth: treeDepth,
		}, shrincs.WithNodeCache(),
	)
	if err != nil {
		return nil, err
	}

	return &ShrincsKey{priv: priv}, nil
}

// PubKey returns the public key.
func (k *ShrincsKey) PubKey() ShrincsPubKey {
	var pubKey ShrincsPubKey
	copy(pubKey[:], k.priv.PubKey().Serialize())

	return pubKey
}

// Capacity returns the number of stateful signatures that the key makes: its
// state counters 0 to Capacity-1 select a one-time key each.
func (k *ShrincsKey) Capacity() uint64 {
	maxCounter, ok := k.priv.Structure().MaxStateCounter()
	if !ok {
		return 0
	}

	return maxCounter + 1
}

// Sign signs a digest with the one-time key of a state counter. A counter
// beyond the capacity of the stateful tree gives a stateless signature, which
// is larger but needs no state.
func (k *ShrincsKey) Sign(digest []byte, counter uint64) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()

	return k.priv.Sign(digest, nil, shrincs.WithStateCounter(counter))
}

// SignStateless makes a stateless signature of a digest.
func (k *ShrincsKey) SignStateless(digest []byte) ([]byte, error) {
	k.mu.Lock()
	defer k.mu.Unlock()

	return k.priv.Sign(digest, nil)
}

// SignShrincsDigest signs a digest with a SHRINCS key and a state counter. A
// counter beyond the capacity of the stateful tree gives a stateless
// signature, which is larger but needs no state.
func SignShrincsDigest(signer *ShrincsKey, counter uint64,
	digest []byte) ([]byte, error) {

	return signer.Sign(digest, counter)
}

// VerifyShrincsDigest reports whether a signature, without a sighash byte, is
// a valid SHRINCS signature of a digest under a public key.
func VerifyShrincsDigest(digest, sig []byte, pubKey ShrincsPubKey) bool {
	parsed, err := shrincs.ParsePublicKey(pubKey[:])
	if err != nil {
		return false
	}

	return shrincs.Verify(digest, sig, nil, parsed)
}

// ShrincsStatefulSigSize returns the size of a stateful signature, without a
// sighash byte, of a key with a balanced tree of the given depth.
func ShrincsStatefulSigSize(treeDepth uint8) int {
	// The smallest stateful signature is the one of a tree of depth one.
	// A deeper tree adds a node of 16 bytes to the authentication path
	// with every level, and bytes to the index of the one-time key.
	const hashSize = 16

	depth := max(int(treeDepth), 1)
	indexSize := (min(depth, 64) + 7) / 8

	return shrincs.StatefulSignatureSizeMin + (indexSize - 1) +
		hashSize*(depth-1)
}

// ErrShrincsSigTooLarge is returned for a SHRINCS signature that is larger
// than the commitment transaction of a channel pays for.
var ErrShrincsSigTooLarge = fmt.Errorf("shrincs signature larger than %d "+
	"bytes", ShrincsFundingMaxSigSize)

// CheckShrincsCommitSigSize checks that a SHRINCS signature for a commitment
// transaction is one the fee of the commitment pays for: a stateful signature
// of a key with a tree of at most ShrincsFundingMaxTreeDepth. A commitment
// with a larger signature, such as a stateless one, would pay a lower fee
// rate than the parties agreed on.
func CheckShrincsCommitSigSize(sig []byte) error {
	if len(sig) > ShrincsFundingMaxSigSize ||
		txscript.IsStatelessShrincsSig(sig) {

		return ErrShrincsSigTooLarge
	}

	return nil
}

// shrincsFundingSigHashType is the sighash type of every SHRINCS signature
// for a spend of a channel funding output. A signature in a CHECKSIGMUX leaf
// always ends with its sighash byte.
const shrincsFundingSigHashType = txscript.SigHashAll

// ShrincsFundingSigHash returns the digest that a SHRINCS signature for a
// transaction spending a channel funding output signs. The funding output is
// the only input of the transaction.
func ShrincsFundingSigHash(tx *wire.MsgTx, fundingOutput *wire.TxOut,
	leaf txscript.TapLeaf) ([]byte, error) {

	if len(tx.TxIn) != 1 {
		return nil, fmt.Errorf("funding spend with %d inputs",
			len(tx.TxIn))
	}

	prevOuts := txscript.NewCannedPrevOutputFetcher(
		fundingOutput.PkScript, fundingOutput.Value,
	)

	return txscript.CalcCheckSigMuxSignatureHash(
		txscript.NewTxSigHashes(tx, prevOuts),
		shrincsFundingSigHashType, tx, 0, prevOuts, leaf,
		txscript.CheckSigMuxFlagShrincs,
	)
}

// SignShrincsFunding signs a transaction that spends a channel funding output
// with the SHRINCS funding key derived from the wallet key at the locator,
// and the given state counter. The signature ends with its sighash byte, as
// it goes into the witness.
//
// A counter must never sign two different transactions. The caller must make
// sure that the counter is spent on disk before it releases the signature.
func SignShrincsFunding(signer ShrincsSigner, keyLoc keychain.KeyLocator,
	treeDepth uint8, counter uint64, tx *wire.MsgTx,
	fundingOutput *wire.TxOut, leaf txscript.TapLeaf) (ShrincsSignature,
	error) {

	sigHash, err := ShrincsFundingSigHash(tx, fundingOutput, leaf)
	if err != nil {
		return nil, err
	}

	sig, err := signer.SignShrincs(keyLoc, treeDepth, counter, sigHash)
	if err != nil {
		return nil, err
	}

	return append(sig, byte(shrincsFundingSigHashType)), nil
}

// VerifyShrincsFundingSig verifies a SHRINCS signature for a transaction that
// spends a channel funding output. The signature must be exactly as consensus
// accepts it in the witness: with its sighash byte, which must be the one all
// channel transactions use.
func VerifyShrincsFundingSig(tx *wire.MsgTx, fundingOutput *wire.TxOut,
	leaf txscript.TapLeaf, pubKey ShrincsPubKey, sig []byte) error {

	if len(sig) < 2 {
		return fmt.Errorf("missing shrincs signature")
	}

	rawSig, hashType := sig[:len(sig)-1], sig[len(sig)-1]
	if txscript.SigHashType(hashType) != shrincsFundingSigHashType {
		return fmt.Errorf("shrincs signature with sighash type %#x",
			hashType)
	}

	sigHash, err := ShrincsFundingSigHash(tx, fundingOutput, leaf)
	if err != nil {
		return err
	}

	// The verification checks that the signature has the exact size that
	// its first byte implies.
	if !VerifyShrincsDigest(sigHash, rawSig, pubKey) {
		return fmt.Errorf("invalid shrincs signature")
	}

	return nil
}
