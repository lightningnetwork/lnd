package input

import (
	"bytes"
	"container/list"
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
//
// A key signs statelessly instead, with a signature of several times the
// size, once its stateful signatures are used up, and from the start if it
// is a recovered key, whose counter nobody has.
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

	// NextShrincsKey returns the locator of a wallet key of the given key
	// family that no SHRINCS key was derived from yet, by this wallet or
	// by a wallet of the same seed before it. It fails with
	// ErrShrincsKeysNotReady while the signer doesn't know yet which
	// keys the earlier wallets used.
	NextShrincsKey(family keychain.KeyFamily) (keychain.KeyLocator,
		error)

	// ShrincsKeyRecovered returns whether the SHRINCS key derived from
	// the wallet key at the locator is a recovered one: a key that an
	// earlier wallet of the same seed handed out. The signer makes only
	// stateless signatures with such a key, whatever the counter.
	ShrincsKeyRecovered(keyLoc keychain.KeyLocator) (bool, error)

	// ShrincsKeyState returns the state of a SHRINCS key that the signer
	// keeps the counter of, which tells whether SignShrincsNext makes a
	// stateful signature next.
	ShrincsKeyState(keyLoc keychain.KeyLocator,
		treeDepth uint8) (ShrincsKeyState, error)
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

// DefaultShrincsSignerCacheSize is the number of SHRINCS keys that a signer
// cache keeps in memory by default. A key holds the top of its tree and one
// bottom subtree, about 35 kB for a tree of depth 16.
const DefaultShrincsSignerCacheSize = 2048

// ShrincsTreeStore keeps the tops of the stateful trees of SHRINCS keys, so
// that a key that is loaded again doesn't compute its tree again. What it
// stores are public tree nodes, never key material.
type ShrincsTreeStore interface {
	// FetchShrincsTree returns what was stored for a key, or nil if
	// nothing was.
	FetchShrincsTree(keyLoc keychain.KeyLocator,
		treeDepth uint8) ([]byte, error)

	// StoreShrincsTree stores the tree of a key.
	StoreShrincsTree(keyLoc keychain.KeyLocator, treeDepth uint8,
		tree []byte) error
}

// shrincsCacheEntry is a SHRINCS key of the cache, or one that is being
// loaded.
type shrincsCacheEntry struct {
	cacheKey shrincsCacheKey

	// ready is closed once signer and err are set.
	ready chan struct{}

	signer *ShrincsKey
	err    error

	// elem is the place of the entry in the order of use.
	elem *list.Element
}

// ShrincsSignerCache keeps the SHRINCS keys of a wallet in memory. Building
// the stateful tree of a key takes 2^depth one-time key generations, so it is
// done once per key: the cache holds the keys that were used last, and a
// store, if there is one, keeps the top of every tree for the keys that are
// loaded again, after a restart or after they were dropped from the cache.
//
// A key that is being built doesn't hold up any other key: only the callers
// that want the same key wait for it.
type ShrincsSignerCache struct {
	mu      sync.Mutex
	entries map[shrincsCacheKey]*shrincsCacheEntry

	// order lists the entries with the one that was used last in front.
	order *list.List

	maxKeys int
	store   ShrincsTreeStore

	// counters are the next unused state counters of the keys that a
	// signer without a database keeps the counters of itself.
	counters map[shrincsCacheKey]uint64

	// nextKeys and recovered are the rest of the state that a signer
	// without a database keeps: the number of the next key of every key
	// family, and the keys that were marked as recovered ones.
	nextKeys  map[keychain.KeyFamily]uint32
	recovered map[keychain.KeyLocator]struct{}
}

// ShrincsSignerCacheOption is an option of a signer cache.
type ShrincsSignerCacheOption func(*ShrincsSignerCache)

// WithShrincsTreeStore makes the cache keep the tops of the trees of its
// keys in a store.
func WithShrincsTreeStore(store ShrincsTreeStore) ShrincsSignerCacheOption {
	return func(c *ShrincsSignerCache) {
		c.store = store
	}
}

// WithShrincsSignerCacheSize sets the number of keys the cache keeps in
// memory.
func WithShrincsSignerCacheSize(maxKeys int) ShrincsSignerCacheOption {
	return func(c *ShrincsSignerCache) {
		c.maxKeys = max(maxKeys, 1)
	}
}

// NewShrincsSignerCache returns an empty cache.
func NewShrincsSignerCache(
	opts ...ShrincsSignerCacheOption) *ShrincsSignerCache {

	c := &ShrincsSignerCache{
		entries:  make(map[shrincsCacheKey]*shrincsCacheEntry),
		order:    list.New(),
		maxKeys:  DefaultShrincsSignerCacheSize,
		counters: make(map[shrincsCacheKey]uint64),

		nextKeys:  make(map[keychain.KeyFamily]uint32),
		recovered: make(map[keychain.KeyLocator]struct{}),
	}
	for _, opt := range opts {
		opt(c)
	}

	return c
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

// NextKey returns the locator of the next unused wallet key of a key family,
// for signers of tests, which keep the numbers in memory.
func (c *ShrincsSignerCache) NextKey(
	family keychain.KeyFamily) keychain.KeyLocator {

	c.mu.Lock()
	defer c.mu.Unlock()

	number := c.nextKeys[family]
	c.nextKeys[family] = number + 1

	return keychain.KeyLocator{
		Family: family,
		Index:  ShrincsKeyIndex(0, number),
	}
}

// SetRecovered marks a key as a recovered one, for signers of tests.
func (c *ShrincsSignerCache) SetRecovered(keyLoc keychain.KeyLocator) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.recovered[keyLoc] = struct{}{}
}

// Recovered returns whether a key was marked as a recovered one.
func (c *ShrincsSignerCache) Recovered(keyLoc keychain.KeyLocator) bool {
	c.mu.Lock()
	defer c.mu.Unlock()

	_, ok := c.recovered[keyLoc]

	return ok
}

// State returns the state of a key that the cache keeps the counter of in
// memory, for signers of tests.
func (c *ShrincsSignerCache) State(keyLoc keychain.KeyLocator,
	treeDepth uint8) ShrincsKeyState {

	c.mu.Lock()
	defer c.mu.Unlock()

	if _, ok := c.recovered[keyLoc]; ok {
		return ShrincsKeyRecovered
	}

	cacheKey := shrincsCacheKey{keyLoc: keyLoc, treeDepth: treeDepth}

	return ShrincsCounterState(
		c.counters[cacheKey], uint64(1)<<min(treeDepth, 63),
	)
}

// SignNext signs a digest with a key and the next state counter that the
// cache keeps for it in memory, for signers of tests. A recovered key signs
// statelessly, and uses no counter.
func (c *ShrincsSignerCache) SignNext(signer *ShrincsKey,
	keyLoc keychain.KeyLocator, treeDepth uint8,
	digest []byte) ([]byte, error) {

	if c.Recovered(keyLoc) {
		return signer.SignStateless(digest)
	}

	return signer.Sign(digest, c.NextCounter(keyLoc, treeDepth))
}

// SignCounter signs a digest with a key and a state counter of the caller,
// for signers of tests. A recovered key signs statelessly.
func (c *ShrincsSignerCache) SignCounter(signer *ShrincsKey,
	keyLoc keychain.KeyLocator, counter uint64,
	digest []byte) ([]byte, error) {

	if c.Recovered(keyLoc) {
		return signer.SignStateless(digest)
	}

	return signer.Sign(digest, counter)
}

// Signer returns the SHRINCS key for a wallet key. The wallet key is only
// fetched when the SHRINCS key is not in the cache.
func (c *ShrincsSignerCache) Signer(keyLoc keychain.KeyLocator,
	treeDepth uint8,
	fetchPrivKey func() (*btcec.PrivateKey, error)) (*ShrincsKey,
	error) {

	cacheKey := shrincsCacheKey{keyLoc: keyLoc, treeDepth: treeDepth}

	c.mu.Lock()
	if entry, ok := c.entries[cacheKey]; ok {
		c.order.MoveToFront(entry.elem)
		c.mu.Unlock()

		<-entry.ready

		return entry.signer, entry.err
	}

	entry := &shrincsCacheEntry{
		cacheKey: cacheKey,
		ready:    make(chan struct{}),
	}
	entry.elem = c.order.PushFront(entry)
	c.entries[cacheKey] = entry
	c.mu.Unlock()

	// The key is loaded without the lock of the cache, so that the other
	// keys keep signing in the meantime.
	entry.signer, entry.err = c.loadKey(keyLoc, treeDepth, fetchPrivKey)

	c.mu.Lock()
	if entry.err != nil {
		// The next caller tries again.
		c.order.Remove(entry.elem)
		delete(c.entries, cacheKey)
	}
	close(entry.ready)
	c.dropUnused()
	c.mu.Unlock()

	return entry.signer, entry.err
}

// dropUnused removes the keys that were used the longest time ago, until the
// cache is no larger than it may be. A key that is still being loaded stays.
// The lock of the cache must be held.
func (c *ShrincsSignerCache) dropUnused() {
	elem := c.order.Back()
	for elem != nil && len(c.entries) > c.maxKeys {
		entry, _ := elem.Value.(*shrincsCacheEntry)
		prev := elem.Prev()

		select {
		case <-entry.ready:
			c.order.Remove(elem)
			delete(c.entries, entry.cacheKey)
		default:
		}

		elem = prev
	}
}

// loadKey returns the SHRINCS key for a wallet key: from the top of its tree
// if the store has it, and by building the tree otherwise.
func (c *ShrincsSignerCache) loadKey(keyLoc keychain.KeyLocator,
	treeDepth uint8,
	fetchPrivKey func() (*btcec.PrivateKey, error)) (*ShrincsKey,
	error) {

	priv, err := fetchPrivKey()
	if err != nil {
		return nil, err
	}
	seed := ShrincsSeedFromPrivKey(priv)

	if c.store == nil {
		return NewShrincsKey(seed, treeDepth)
	}

	// A stored tree that isn't the one of the key, for whatever reason,
	// is as good as none: the tree is built and stored again.
	stored, err := c.store.FetchShrincsTree(keyLoc, treeDepth)
	if err == nil && stored != nil {
		signer, err := newShrincsKeyFromTree(seed, treeDepth, stored)
		if err == nil {
			return signer, nil
		}
	}

	signer, err := NewShrincsKey(seed, treeDepth)
	if err != nil {
		return nil, err
	}

	// A key whose tree can't be stored still signs. It is built again
	// when it is loaded the next time.
	_ = c.store.StoreShrincsTree(keyLoc, treeDepth, signer.tree())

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

// tree returns what a store keeps of the key: its public key, followed by
// the top of its stateful tree.
func (k *ShrincsKey) tree() []byte {
	pubKey := k.PubKey()

	return append(pubKey[:], k.priv.NodeCacheTop()...)
}

// newShrincsKeyFromTree returns the SHRINCS key of a seed from what a store
// kept of it, without building its stateful tree. The first stateful
// signature of the key builds the bottom subtree it needs.
//
// The public key of the key depends on the stored top, so it must be the one
// that was stored with it. A bottom subtree that is built later is checked
// against the top too, by the signature that needs it.
func newShrincsKeyFromTree(seed [shrincs.SeedSize]byte, treeDepth uint8,
	stored []byte) (*ShrincsKey, error) {

	if len(stored) < shrincs.PublicKeySize {
		return nil, fmt.Errorf("stored shrincs tree of %d bytes",
			len(stored))
	}
	pubKey, top := stored[:shrincs.PublicKeySize],
		stored[shrincs.PublicKeySize:]

	priv, err := shrincs.GenerateKey(
		seed[:], shrincs.Structure{
			Shape: shrincs.ShapeBalanced,
			Depth: treeDepth,
		}, shrincs.WithNodeCacheTop(top),
	)
	if err != nil {
		return nil, err
	}

	if !bytes.Equal(priv.PubKey().Serialize(), pubKey) {
		return nil, fmt.Errorf("stored shrincs tree is not the one " +
			"of the key")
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
