package keychain

import (
	"fmt"
	"math/rand"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	bwmock "github.com/btcsuite/btcwallet/bwtest/mock"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/davecgh/go-spew/spew"
	"github.com/stretchr/testify/require"
)

var (
	testHDSeed = chainhash.Hash{
		0xb7, 0x94, 0x38, 0x5f, 0x2d, 0x1e, 0xf7, 0xab,
		0x4d, 0x92, 0x73, 0xd1, 0x90, 0x63, 0x81, 0xb4,
		0x4f, 0x2f, 0x6f, 0x25, 0x98, 0xa3, 0xef, 0xb9,
		0x69, 0x49, 0x18, 0x83, 0x31, 0x98, 0x47, 0x53,
	}

	fastScryptOnce sync.Once
)

// createTestBtcWallet creates and unlocks a managed SQLite wallet for keychain
// tests and benchmarks.
func createTestBtcWallet(t testing.TB) (*wallet.Wallet, error) {
	// Set the SQLite vault's test scrypt parameters once.
	fastScryptOnce.Do(func() {
		waddrmgr.DefaultScryptOptions = waddrmgr.FastScryptOptions
	})

	ctx := t.Context()
	chainSrc := bwmock.NewGenesisChain(t, true)
	mgr, err := wallet.NewManager(ctx, wallet.ManagerConfig{
		Backend:     wallet.DBBackendSQLite,
		DataSource:  filepath.Join(t.TempDir(), "wallet.sqlite"),
		ChainParams: chaincfg.RegressionNetParams,
		ChainSource: chainSrc,
	})
	if err != nil {
		return nil, err
	}

	if _, err := mgr.Start(ctx); err != nil {
		return nil, err
	}

	t.Cleanup(func() {
		_ = mgr.Stop()
	})

	pass := []byte("test-passphrase")
	baseWallet, err := mgr.Create(wallet.CreateWalletParams{
		Name:              "default",
		Mode:              wallet.ModeImportSeed,
		Seed:              testHDSeed[:],
		Birthday:          time.Now(),
		PubPassphrase:     pass,
		PrivatePassphrase: pass,
	})
	if err != nil {
		return nil, err
	}

	err = baseWallet.Unlock(ctx, wallet.UnlockRequest{
		Passphrase: pass,
		Timeout:    -1,
	})
	if err != nil {
		return nil, err
	}

	return baseWallet, nil
}

func assertEqualKeyLocator(t *testing.T, a, b KeyLocator) {
	t.Helper()
	if a != b {
		t.Fatalf("mismatched key locators: expected %v, "+
			"got %v", spew.Sdump(a), spew.Sdump(b))
	}
}

// secretKeyRingConstructor is a function signature that's used as a generic
// constructor for various implementations of the KeyRing interface. A string
// naming the returned interface, and the KeyRing interface itself are to be
// returned.
type keyRingConstructor func() (string, KeyRing, error)

// TestKeyRingDerivation tests that each known KeyRing implementation properly
// adheres to the expected behavior of the set of interfaces.
func TestKeyRingDerivation(t *testing.T) {
	t.Parallel()

	keyRingImplementations := []keyRingConstructor{
		func() (string, KeyRing, error) {
			wallet, err := createTestBtcWallet(t)
			require.NoError(t, err)

			keyRing := NewBtcWalletKeyRing(wallet, CoinTypeBitcoin)

			return "btcwallet", keyRing, nil
		},
		func() (string, KeyRing, error) {
			wallet, err := createTestBtcWallet(t)
			require.NoError(t, err)

			keyRing := NewBtcWalletKeyRing(wallet, CoinTypeTestnet)

			return "testwallet", keyRing, nil
		},
	}

	const numKeysToDerive = 10

	// For each implementation constructor registered above, we'll execute
	// an identical set of tests in order to ensure that the interface
	// adheres to our nominal specification.
	for _, keyRingConstructor := range keyRingImplementations {
		keyRingName, keyRing, err := keyRingConstructor()
		if err != nil {
			t.Fatalf("unable to create key ring %v: %v", keyRingName,
				err)
		}

		success := t.Run(fmt.Sprintf("%v", keyRingName), func(t *testing.T) {
			// First, we'll ensure that we're able to derive keys
			// from each of the known key families.
			for _, keyFam := range VersionZeroKeyFamilies {
				// First, we'll ensure that we can derive the
				// *next* key in the keychain.
				keyDesc, err := keyRing.DeriveNextKey(keyFam)
				require.NoError(t, err)
				assertEqualKeyLocator(t,
					KeyLocator{
						Family: keyFam,
						Index:  0,
					}, keyDesc.KeyLocator,
				)

				// We'll now re-derive that key to ensure that
				// we're able to properly access the key via
				// the random access derivation methods.
				keyLoc := KeyLocator{
					Family: keyFam,
					Index:  0,
				}
				firstKeyDesc, err := keyRing.DeriveKey(keyLoc)
				require.NoError(t, err)
				if !keyDesc.PubKey.IsEqual(firstKeyDesc.PubKey) {
					t.Fatalf("mismatched keys: expected %x, "+
						"got %x",
						keyDesc.PubKey.SerializeCompressed(),
						firstKeyDesc.PubKey.SerializeCompressed())
				}
				assertEqualKeyLocator(t,
					KeyLocator{
						Family: keyFam,
						Index:  0,
					}, firstKeyDesc.KeyLocator,
				)

				// If we now try to manually derive the next 10
				// keys (including the original key), then we
				// should get an identical public key back and
				// their KeyLocator information
				// should be set properly.
				for i := 0; i < numKeysToDerive+1; i++ {
					keyLoc := KeyLocator{
						Family: keyFam,
						Index:  uint32(i),
					}
					keyDesc, err := keyRing.DeriveKey(keyLoc)
					require.NoError(t, err)

					// Ensure that the key locator matches
					// up as well.
					assertEqualKeyLocator(
						t, keyLoc, keyDesc.KeyLocator,
					)
				}

				// If this succeeds, then we'll also try to
				// derive a random index within the range.
				randKeyIndex := uint32(rand.Int31())
				keyLoc = KeyLocator{
					Family: keyFam,
					Index:  randKeyIndex,
				}
				keyDesc, err = keyRing.DeriveKey(keyLoc)
				require.NoError(t, err)
				assertEqualKeyLocator(
					t, keyLoc, keyDesc.KeyLocator,
				)
			}
		})
		if !success {
			break
		}
	}
}

// secretKeyRingConstructor is a function signature that's used as a generic
// constructor for various implementations of the SecretKeyRing interface. A
// string naming the returned interface, and the SecretKeyRing interface itself
// are to be returned.
type secretKeyRingConstructor func() (string, SecretKeyRing, error)

// TestSecretKeyRingDerivation tests that each known SecretKeyRing
// implementation properly adheres to the expected behavior of the set of
// interface.
func TestSecretKeyRingDerivation(t *testing.T) {
	t.Parallel()

	secretKeyRingImplementations := []secretKeyRingConstructor{
		func() (string, SecretKeyRing, error) {
			wallet, err := createTestBtcWallet(t)
			require.NoError(t, err)

			keyRing := NewBtcWalletKeyRing(wallet, CoinTypeBitcoin)

			return "btcwallet", keyRing, nil
		},
		func() (string, SecretKeyRing, error) {
			wallet, err := createTestBtcWallet(t)
			require.NoError(t, err)

			keyRing := NewBtcWalletKeyRing(wallet, CoinTypeTestnet)

			return "testwallet", keyRing, nil
		},
	}

	// For each implementation constructor registered above, we'll execute
	// an identical set of tests in order to ensure that the interface
	// adheres to our nominal specification.
	for _, secretKeyRingConstructor := range secretKeyRingImplementations {
		keyRingName, secretKeyRing, err := secretKeyRingConstructor()
		if err != nil {
			t.Fatalf("unable to create secret key ring %v: %v",
				keyRingName, err)
		}

		success := t.Run(fmt.Sprintf("%v", keyRingName), func(t *testing.T) {
			// For, each key family, we'll ensure that we're able
			// to obtain the private key of a randomly select child
			// index within the key family.
			for _, keyFam := range VersionZeroKeyFamilies {
				randKeyIndex := uint32(rand.Int31())
				keyLoc := KeyLocator{
					Family: keyFam,
					Index:  randKeyIndex,
				}

				// First, we'll query for the public key for
				// this target key locator.
				pubKeyDesc, err := secretKeyRing.DeriveKey(keyLoc)
				if err != nil {
					t.Fatalf("unable to derive pubkey "+
						"(fam=%v, index=%v): %v",
						keyLoc.Family,
						keyLoc.Index, err)
				}

				// With the public key derive, ensure that
				// we're able to obtain the corresponding
				// private key correctly.
				privKey, err := secretKeyRing.DerivePrivKey(KeyDescriptor{
					KeyLocator: keyLoc,
				})
				if err != nil {
					t.Fatalf("unable to derive priv "+
						"(fam=%v, index=%v): %v", keyLoc.Family,
						keyLoc.Index, err)
				}

				// Finally, ensure that the keys match up
				// properly.
				if !pubKeyDesc.PubKey.IsEqual(privKey.PubKey()) {
					t.Fatalf("pubkeys mismatched: expected %x, got %x",
						pubKeyDesc.PubKey.SerializeCompressed(),
						privKey.PubKey().SerializeCompressed())
				}

				// Next, we'll test that we're able to derive a
				// key given only the public key and key
				// family.
				//
				// Derive a new key from the key ring.
				keyDesc, err := secretKeyRing.DeriveNextKey(keyFam)
				if err != nil {
					t.Fatalf("unable to derive key: %v", err)
				}

				// We'll now construct a key descriptor that
				// requires us to scan the key range, and query
				// for the key, we should be able to find it as
				// it's valid.
				keyDesc = KeyDescriptor{
					PubKey: keyDesc.PubKey,
					KeyLocator: KeyLocator{
						Family: keyFam,
					},
				}
				privKey, err = secretKeyRing.DerivePrivKey(keyDesc)
				if err != nil {
					t.Fatalf("unable to derive priv key "+
						"via scanning: %v", err)
				}

				// Having to resort to scanning, we should be
				// able to find the target public key.
				if !keyDesc.PubKey.IsEqual(privKey.PubKey()) {
					t.Fatalf("pubkeys mismatched: expected %x, got %x",
						pubKeyDesc.PubKey.SerializeCompressed(),
						privKey.PubKey().SerializeCompressed())
				}

				// We'll try again, but this time with an
				// unknown public key.
				_, pub := btcec.PrivKeyFromBytes(
					testHDSeed[:],
				)
				keyDesc.PubKey = pub

				// If we attempt to query for this key, then we
				// should get ErrCannotDerivePrivKey.
				_, err = secretKeyRing.DerivePrivKey(
					keyDesc,
				)
				if err != ErrCannotDerivePrivKey {
					t.Fatalf("expected %T, instead got %v",
						ErrCannotDerivePrivKey, err)
				}

				// TODO(roasbeef): scalar mult once integrated
			}
		})
		if !success {
			break
		}
	}
}

// TestDeriveKeyCustomFamilySuccess verifies that DeriveNextKey and DeriveKey
// provision missing custom purpose-1017 accounts above 255 on demand.
func TestDeriveKeyCustomFamilySuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Create a fresh spendable wallet and keyring targeting two
	// uninitialized custom families above 255 (outside startup batch init).
	baseWallet, err := createTestBtcWallet(t)
	require.NoError(t, err)

	keyRing := NewBtcWalletKeyRing(baseWallet, CoinTypeBitcoin)

	const nextFamily = KeyFamily(300)
	const explicitFamily = KeyFamily(301)
	explicitLoc := KeyLocator{
		Family: explicitFamily,
		Index:  0,
	}

	// Act: Call DeriveNextKey and DeriveKey on the uninitialized custom
	// families so each provisions its purpose-1017 account on demand.
	nextDesc, err := keyRing.DeriveNextKey(nextFamily)
	require.NoError(t, err)

	explicitDesc, err := keyRing.DeriveKey(explicitLoc)

	// Assert: Both calls return non-nil derived public keys and persist
	// their corresponding custom purpose-1017 accounts.
	require.NoError(t, err)
	require.NotNil(t, nextDesc.PubKey)
	require.Equal(t, nextFamily, nextDesc.Family)
	require.NotNil(t, explicitDesc.PubKey)
	require.Equal(t, explicitLoc, explicitDesc.KeyLocator)

	chainScope := waddrmgr.KeyScope{
		Purpose: BIP0043Purpose,
		Coin:    CoinTypeBitcoin,
	}
	for _, fam := range []KeyFamily{nextFamily, explicitFamily} {
		acctNum := wallet.AccountNumber(uint32(fam))
		acctInfo, err := baseWallet.GetAccount(
			t.Context(), wallet.NewAccountSelectorByNumber(
				chainScope, acctNum,
			),
		)
		require.NoError(t, err)
		require.NotNil(t, acctInfo.AccountNumber)
		require.Equal(t, acctNum, *acctInfo.AccountNumber)
	}
}

func init() {
	// We'll clamp the max range scan to constrain the run time of the
	// private key scan test.
	MaxKeyRangeScan = 3
}

// TestMissingAccountSigningAndECDHError verifies that ECDH and SignMessage on
// an un-derived custom key family above the 0..255 range return
// ErrAccountNotFound without implicitly creating the account.
func TestMissingAccountSigningAndECDHError(t *testing.T) {
	t.Parallel()

	// Arrange: Create a fresh spendable wallet and keyring with an
	// un-derived custom key family above 255.
	baseWallet, err := createTestBtcWallet(t)
	require.NoError(t, err)

	keyRing := NewBtcWalletKeyRing(baseWallet, CoinTypeBitcoin)

	_, targetPub := btcec.PrivKeyFromBytes(testHDSeed[:])
	remotePriv, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	const missingFamily = KeyFamily(300)
	keyDesc := KeyDescriptor{
		PubKey: targetPub,
		KeyLocator: KeyLocator{
			Family: missingFamily,
		},
	}
	signLoc := KeyLocator{
		Family: missingFamily,
		Index:  1,
	}

	// Act: Call ECDH and SignMessage before any derivation for the family.
	_, ecdhErr := keyRing.ECDH(keyDesc, remotePriv.PubKey())
	_, signErr := keyRing.SignMessage(signLoc, []byte("msg"), false)

	// Assert: Both calls fail with ErrAccountNotFound and leave family
	// 300 uncreated in the wallet store.
	require.ErrorIs(t, ecdhErr, wallet.ErrAccountNotFound)
	require.ErrorIs(t, signErr, wallet.ErrAccountNotFound)

	chainScope := waddrmgr.KeyScope{
		Purpose: BIP0043Purpose,
		Coin:    CoinTypeBitcoin,
	}
	_, acctErr := baseWallet.GetAccount(
		t.Context(), wallet.NewAccountSelectorByNumber(
			chainScope, wallet.AccountNumber(missingFamily),
		),
	)
	require.ErrorIs(t, acctErr, wallet.ErrAccountNotFound)
}
