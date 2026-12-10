package input

import (
	"bytes"
	"errors"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/shrincs"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// memShrincsTreeStore is a tree store in memory that counts its calls.
type memShrincsTreeStore struct {
	mu      sync.Mutex
	trees   map[shrincsCacheKey][]byte
	fetches int
	stores  int
	failing bool
}

func newMemShrincsTreeStore() *memShrincsTreeStore {
	return &memShrincsTreeStore{
		trees: make(map[shrincsCacheKey][]byte),
	}
}

func (m *memShrincsTreeStore) FetchShrincsTree(keyLoc keychain.KeyLocator,
	treeDepth uint8) ([]byte, error) {

	m.mu.Lock()
	defer m.mu.Unlock()

	m.fetches++
	if m.failing {
		return nil, errors.New("store is down")
	}

	return m.trees[shrincsCacheKey{keyLoc, treeDepth}], nil
}

func (m *memShrincsTreeStore) StoreShrincsTree(keyLoc keychain.KeyLocator,
	treeDepth uint8, tree []byte) error {

	m.mu.Lock()
	defer m.mu.Unlock()

	m.stores++
	if m.failing {
		return errors.New("store is down")
	}
	m.trees[shrincsCacheKey{keyLoc, treeDepth}] = bytes.Clone(tree)

	return nil
}

// testShrincsPrivKey returns the wallet key of a locator for the tests of
// the signer cache, and counts how often it is fetched.
func testShrincsPrivKey(keyLoc keychain.KeyLocator,
	fetched *atomic.Int32) func() (*btcec.PrivateKey, error) {

	return func() (*btcec.PrivateKey, error) {
		if fetched != nil {
			fetched.Add(1)
		}

		var raw [32]byte
		raw[0] = 1
		raw[30] = byte(keyLoc.Family)
		raw[31] = byte(keyLoc.Index)
		priv, _ := btcec.PrivKeyFromBytes(raw[:])

		return priv, nil
	}
}

// TestShrincsSignerCacheLoadsOnce checks that a key is loaded once, however
// many callers ask for it at the same time, and that a key that is still
// being loaded doesn't keep another key from being loaded and signing.
func TestShrincsSignerCacheLoadsOnce(t *testing.T) {
	t.Parallel()

	const treeDepth = 4

	cache := NewShrincsSignerCache()
	slowLoc := keychain.KeyLocator{Family: 10, Index: 1}
	fastLoc := keychain.KeyLocator{Family: 10, Index: 2}

	// The wallet key of the slow key is held back until the test lets it
	// go, which keeps the key in the state of being loaded.
	var (
		fetched atomic.Int32
		started = make(chan struct{})
		release = make(chan struct{})
	)
	slowFetch := func() (*btcec.PrivateKey, error) {
		if fetched.Add(1) == 1 {
			close(started)
		}
		<-release

		return testShrincsPrivKey(slowLoc, nil)()
	}

	const callers = 8
	signers := make([]*ShrincsKey, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Go(func() {
			signer, err := cache.Signer(
				slowLoc, treeDepth, slowFetch,
			)
			require.NoError(t, err)
			signers[i] = signer
		})
	}
	<-started

	// The other key loads and signs while the slow one is held back.
	fast, err := cache.Signer(
		fastLoc, treeDepth, testShrincsPrivKey(fastLoc, nil),
	)
	require.NoError(t, err)
	digest := bytes.Repeat([]byte{1}, 32)
	sig, err := fast.Sign(digest, 0)
	require.NoError(t, err)
	require.True(t, VerifyShrincsDigest(digest, sig, fast.PubKey()))

	close(release)
	wg.Wait()

	require.EqualValues(t, 1, fetched.Load())
	for _, signer := range signers {
		require.Same(t, signers[0], signer)
	}
	require.NotEqual(t, fast.PubKey(), signers[0].PubKey())
}

// TestShrincsSignerCacheError checks that a key that failed to load is not
// kept: every waiting caller gets the error, and the next caller tries again.
func TestShrincsSignerCacheError(t *testing.T) {
	t.Parallel()

	cache := NewShrincsSignerCache()
	keyLoc := keychain.KeyLocator{Family: 10, Index: 1}

	errLocked := errors.New("wallet locked")
	_, err := cache.Signer(
		keyLoc, 4, func() (*btcec.PrivateKey, error) {
			return nil, errLocked
		},
	)
	require.ErrorIs(t, err, errLocked)
	require.Empty(t, cache.entries)
	require.Zero(t, cache.order.Len())

	// A tree that is too deep to build fails as well.
	_, err = cache.Signer(
		keyLoc, 64, testShrincsPrivKey(keyLoc, nil),
	)
	require.Error(t, err)
	require.Empty(t, cache.entries)

	signer, err := cache.Signer(
		keyLoc, 4, testShrincsPrivKey(keyLoc, nil),
	)
	require.NoError(t, err)
	require.NotNil(t, signer)
}

// TestShrincsSignerCacheSize checks that the cache keeps no more keys than
// it may, drops the key that was used the longest time ago, and loads a
// dropped key again.
func TestShrincsSignerCacheSize(t *testing.T) {
	t.Parallel()

	const treeDepth = 3

	cache := NewShrincsSignerCache(WithShrincsSignerCacheSize(2))

	var fetched [4]atomic.Int32
	load := func(index uint32) *ShrincsKey {
		keyLoc := keychain.KeyLocator{Family: 12, Index: index}
		signer, err := cache.Signer(
			keyLoc, treeDepth,
			testShrincsPrivKey(keyLoc, &fetched[index]),
		)
		require.NoError(t, err)

		return signer
	}

	first := load(1)
	load(2)

	// Using the first key again makes the second one the oldest.
	require.Same(t, first, load(1))
	load(3)
	require.Len(t, cache.entries, 2)
	require.Equal(t, 2, cache.order.Len())

	require.Same(t, first, load(1))
	require.EqualValues(t, 1, fetched[1].Load())

	// The second key was dropped, and is loaded again: the same key.
	require.EqualValues(t, 1, fetched[2].Load())
	second := load(2)
	require.EqualValues(t, 2, fetched[2].Load())
	require.Len(t, cache.entries, 2)

	keyLoc := keychain.KeyLocator{Family: 12, Index: 2}
	priv, _ := testShrincsPrivKey(keyLoc, nil)()
	want, err := NewShrincsKey(ShrincsSeedFromPrivKey(priv), treeDepth)
	require.NoError(t, err)
	require.Equal(t, want.PubKey(), second.PubKey())
}

// TestShrincsSignerCacheStore checks that a cache with a store builds the
// tree of a key once, and loads the key from the stored top after that: the
// same key, with the same signatures. A stored tree that is not the one of
// the key is replaced, and a store that fails costs nothing but time.
func TestShrincsSignerCacheStore(t *testing.T) {
	t.Parallel()

	// A tree of depth 12 has four bottom subtrees, so its top holds more
	// than the root.
	const treeDepth = 12

	keyLoc := keychain.KeyLocator{Family: 10, Index: 7}
	fetch := testShrincsPrivKey(keyLoc, nil)
	store := newMemShrincsTreeStore()

	built, err := NewShrincsSignerCache(
		WithShrincsTreeStore(store),
	).Signer(keyLoc, treeDepth, fetch)
	require.NoError(t, err)
	require.Equal(t, 1, store.stores)

	stored := store.trees[shrincsCacheKey{keyLoc, treeDepth}]
	require.Len(t, stored, shrincs.PublicKeySize+4*16)

	// A new cache, as after a restart, takes the key from the store.
	loaded, err := NewShrincsSignerCache(
		WithShrincsTreeStore(store),
	).Signer(keyLoc, treeDepth, fetch)
	require.NoError(t, err)
	require.Equal(t, 1, store.stores)
	require.Equal(t, built.PubKey(), loaded.PubKey())

	// The counters are in different bottom subtrees, and the last one is
	// past the tree: a stateless signature.
	digest := bytes.Repeat([]byte{2}, 32)
	for _, counter := range []uint64{0, 1023, 1024, 4095, 4096} {
		wantSig, err := built.Sign(digest, counter)
		require.NoError(t, err)
		sig, err := loaded.Sign(digest, counter)
		require.NoError(t, err)

		// A stateless signature is randomized, a stateful one is not.
		if counter < built.Capacity() {
			require.Equal(t, wantSig, sig)
		}
		require.True(
			t, VerifyShrincsDigest(digest, sig, built.PubKey()),
		)
	}

	// Stored trees that are not the one of the key: a changed root of a
	// bottom subtree, a changed public key, and one that is cut short.
	badTrees := [][]byte{
		bytes.Clone(stored), bytes.Clone(stored), stored[:40],
		stored[:len(stored)-1],
	}
	badTrees[0][shrincs.PublicKeySize+16] ^= 1
	badTrees[1][0] ^= 1
	for i, bad := range badTrees {
		store.trees[shrincsCacheKey{keyLoc, treeDepth}] = bad
		stores := store.stores

		rebuilt, err := NewShrincsSignerCache(
			WithShrincsTreeStore(store),
		).Signer(keyLoc, treeDepth, fetch)
		require.NoError(t, err, "tree %d", i)
		require.Equal(t, built.PubKey(), rebuilt.PubKey())
		require.Equal(t, stores+1, store.stores)
		require.Equal(
			t, stored,
			store.trees[shrincsCacheKey{keyLoc, treeDepth}],
		)
	}

	// A store that is down doesn't keep the key from signing.
	store.failing = true
	withoutStore, err := NewShrincsSignerCache(
		WithShrincsTreeStore(store),
	).Signer(keyLoc, treeDepth, fetch)
	require.NoError(t, err)
	require.Equal(t, built.PubKey(), withoutStore.PubKey())
}
