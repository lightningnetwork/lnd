package btcwallet

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightningnetwork/lnd/blockcache"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntest/unittest"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/require"
)

var (
	// seedBytes is the raw entropy of the aezeed:
	//   able promote dizzy mixture sword myth share public find tattoo
	//   catalog cousin bulb unfair machine alarm cool large promote kick
	//   shop rug mean year
	// Which corresponds to the master root key:
	//   xprv9s21ZrQH143K2KADjED57FvNbptdKLp4sqKzssegwEGKQMGoDkbyhUeCKe5m3A
	//   MU44z4vqkmGswwQVKrv599nFG16PPZDEkNrogwoDGeCmZ
	seedBytes, _ = hex.DecodeString("4a7611b6979ba7c4bc5c5cd2239b2973")

	// firstAddress is the first address that we should get from the wallet,
	// corresponding to the derivation path m/84'/0'/0'/0/0 (even on regtest
	// which is a special case for the BIP49/84 addresses in btcwallet).
	firstAddress = "bcrt1qgdlgjc5ede7fjv350wcjqat80m0zsmfaswsj9p"

	// firstAddressPubKey is the public key of the first address that we
	// should get from the wallet.
	firstAddressPubKey = "02b844aecf8250c29e46894147a7dae02de55a034a533b6" +
		"0c6a6469294ee356ce4"

	// firstAddressTaproot is the first address that we should get from the
	// wallet when deriving a taproot address.
	firstAddressTaproot = "bcrt1ps8c222fgysvnsj2m8hxk8khy6wthcrhv9va9z3t4" +
		"h3qeyz65sh4qqwvdgc"

	// firstAddressTaprootPubKey is the public key of the first address that
	// we should get from the wallet when deriving a taproot address.
	firstAddressTaprootPubKey = "03004113d6185c955d6e8f5922b50cc0ac3b64fa" +
		"0979402604c5b887f07e3b5388"

	testPubKeyBytes, _ = hex.DecodeString(
		"037a67771635344641d4b56aac33cd5f7a265b59678dce3aec31b89125e3" +
			"b8b9b2",
	)
	testPubKey, _          = btcec.ParsePubKey(testPubKeyBytes)
	testTaprootKeyBytes, _ = hex.DecodeString(
		"03f068684c9141027318eed958dccbf4f7f748700e1da53315630d82a362" +
			"d6a887",
	)
	testTaprootKey, _ = btcec.ParsePubKey(testTaprootKeyBytes)

	testTapscriptAddr = "bcrt1p7p5xsny3gyp8xx8wm9vdejl57lm5suqwrkjnx9trpk" +
		"p2xckk4zrs4xehl8"
	testTapscriptPkScript = append(
		[]byte{txscript.OP_1, txscript.OP_DATA_32},
		schnorr.SerializePubKey(testTaprootKey)...,
	)

	testCases = []struct {
		name string
		path []uint32
		err  string
		wif  string
	}{{
		name: "m/84'/0'/0'/0/0",
		path: []uint32{
			hardenedKey(84), hardenedKey(0), hardenedKey(0), 0, 0,
		},
		wif: "cPp3XUewCBQVg3pgwVWbtpzDwhWTQpHhu8saN3SdGRTkiLpu1R6h",
	}, {
		name: "m/84'/0'/0'/1/0",
		path: []uint32{
			hardenedKey(84), hardenedKey(0), hardenedKey(0), 1, 0,
		},
		wif: "cPUR1nFAeYAtSWSkKoWB6WbzRTbDSGdrGRmv1kVLRPyo7QXph2gt",
	}, {
		name: "m/84'/0'/0'/0/12345",
		path: []uint32{
			hardenedKey(84), hardenedKey(0), hardenedKey(0), 0,
			12345,
		},
		wif: "cQCdGxqKeGZKiC2uRYMAGenJHkDvajiPieT4Yg7k1BKawjKkywvz",
	}, {
		name: "m/49'/0'/0'/0/0",
		path: []uint32{
			hardenedKey(49), hardenedKey(0), hardenedKey(0), 0, 0,
		},
		wif: "cMwVK2bcTzivPZfcCH585rBGghqsJAP9MdVy8inRti1wZvLn5DvY",
	}, {
		name: "m/49'/0'/0'/1/0",
		path: []uint32{
			hardenedKey(49), hardenedKey(0), hardenedKey(0), 1, 0,
		},
		wif: "cNPW9bMtdc2YGBzWzSCXFN4excjrT34nZzGYtfkzkazUrt3dXuv7",
	}, {
		name: "m/49'/0'/0'/1/12345",
		path: []uint32{
			hardenedKey(49), hardenedKey(0), hardenedKey(0), 1,
			12345,
		},
		wif: "cNdJt2fSNUJYVSb8JFjhosPcQgNvJ92SjNeNpsf1gUwDVDv2KVRa",
	}, {
		name: "m/1017'/1'/0'/0/0",
		path: []uint32{
			hardenedKey(1017), hardenedKey(1), hardenedKey(0), 0, 0,
		},
		wif: "cPsCmbWQENgptj3eTiyd85QSAD1xqYKPM9jUkfvm7vgN3SoVPWSP",
	}, {
		name: "m/1017'/1'/6'/0/0",
		path: []uint32{
			hardenedKey(1017), hardenedKey(1), hardenedKey(6), 0, 0,
		},
		wif: "cPeQdpcGJmLqpdmvokh3DK9ZtjYAXxiw4p4ELNUWkWt6bMRqArEV",
	}, {
		name: "m/1017'/1'/7'/0/123",
		path: []uint32{
			hardenedKey(1017), hardenedKey(1), hardenedKey(7), 0,
			123,
		},
		wif: "cPcWZMqY4YErkcwjtFJaYoXkzd7bKxrfxAVzhDgy3n5BGH8CU8sn",
	}, {
		name: "m/84'/1'/0'/0/0",
		path: []uint32{
			hardenedKey(84), hardenedKey(1), hardenedKey(0), 0, 0,
		},
		err: "coin type must be 0 for BIP49/84 btcwallet keys",
	}, {
		name: "m/1017'/0'/0'/0/0",
		path: []uint32{
			hardenedKey(1017), hardenedKey(0), hardenedKey(0), 0, 0,
		},
		err: "expected coin type 1, instead was 0",
	}, {
		name: "m/84'/0'/1'/0/0",
		path: []uint32{
			hardenedKey(84), hardenedKey(0), hardenedKey(1), 0, 0,
		},
		err: "account 1 not found",
	}, {
		name: "m/49'/0'/1'/0/0",
		path: []uint32{
			hardenedKey(49), hardenedKey(0), hardenedKey(1), 0, 0,
		},
		err: "account 1 not found",
	}, {
		name: "non-hardened purpose m/84/0/0/0/0",
		path: []uint32{84, 0, 0, 0, 0},
		err:  "element at index 0 is not hardened",
	}, {
		name: "non-hardened account m/84'/0'/0/0/0",
		path: []uint32{hardenedKey(84), hardenedKey(0), 0, 0, 0},
		err:  "element at index 2 is not hardened",
	}}
)

// TestBip32KeyDerivation makes sure that private keys can be derived from a
// BIP32 key path correctly.
func TestBip32KeyDerivation(t *testing.T) {
	netParams := &chaincfg.RegressionNetParams
	w, _ := newTestWallet(t, netParams, seedBytes)

	// This is just a sanity check that the wallet was initialized
	// correctly. We make sure the first derived address is the expected
	// one.
	firstDerivedAddr, err := w.NewAddress(
		lnwallet.WitnessPubKey, false, lnwallet.DefaultAccountName,
	)
	require.NoError(t, err)
	require.Equal(t, firstAddress, firstDerivedAddr.String())

	// Let's go through the test cases now that we know our wallet is ready.
	for _, tc := range testCases {

		t.Run(tc.name, func(t *testing.T) {
			privKey, err := w.deriveKeyByBIP32Path(tc.path)

			if tc.err == "" {
				require.NoError(t, err)
				wif, err := btcutil.NewWIF(
					privKey, netParams, true,
				)
				require.NoError(t, err)
				require.Equal(t, tc.wif, wif.String())
			} else {
				require.Error(t, err)
				require.Contains(t, err.Error(), tc.err)
			}
		})
	}
}

// TestScriptImport tests the btcwallet's tapscript import capabilities by
// importing both a full taproot script tree and a partially revealed branch
// with a proof to make sure the resulting addresses match up.
func TestScriptImport(t *testing.T) {
	netParams := &chaincfg.RegressionNetParams
	w, miner := newTestWallet(t, netParams, seedBytes)

	firstDerivedAddr, err := w.NewAddress(
		lnwallet.TaprootPubkey, false, lnwallet.DefaultAccountName,
	)
	require.NoError(t, err)
	require.Equal(t, firstAddressTaproot, firstDerivedAddr.String())

	scope := waddrmgr.KeyScopeBIP0086
	_, err = w.InternalWallet().AddrManager().FetchScopedKeyManager(scope)
	require.NoError(t, err)

	// Let's create a taproot script output now. This is a hash lock with a
	// simple preimage of "foobar".
	builder := txscript.NewScriptBuilder()
	builder.AddOp(txscript.OP_DUP)
	builder.AddOp(txscript.OP_HASH160)
	builder.AddData(address.Hash160([]byte("foobar")))
	builder.AddOp(txscript.OP_EQUALVERIFY)
	script1, err := builder.Script()
	require.NoError(t, err)
	leaf1 := txscript.NewBaseTapLeaf(script1)

	// Let's add a second script output as well to test the partial reveal.
	builder = txscript.NewScriptBuilder()
	builder.AddData(schnorr.SerializePubKey(testPubKey))
	builder.AddOp(txscript.OP_CHECKSIG)
	script2, err := builder.Script()
	require.NoError(t, err)
	leaf2 := txscript.NewBaseTapLeaf(script2)

	// Our first test case is storing the script with all its leaves.
	tapscript1 := input.TapscriptFullTree(testPubKey, leaf1, leaf2)

	taprootKey1, err := tapscript1.TaprootKey()
	require.NoError(t, err)
	require.Equal(
		t, testTaprootKey.SerializeCompressed(),
		taprootKey1.SerializeCompressed(),
	)

	addr1, err := w.ImportTaprootScript(scope, tapscript1)
	require.NoError(t, err)

	require.Equal(t, testTapscriptAddr, addr1.Address().String())
	pkScript, err := txscript.PayToAddrScript(addr1.Address())
	require.NoError(t, err)
	require.Equal(t, testTapscriptPkScript, pkScript)

	// Send some coins to the taproot address now and wait until they are
	// seen as unconfirmed.
	_, err = miner.SendOutputs([]*wire.TxOut{{
		Value:    btcutil.SatoshiPerBitcoin,
		PkScript: pkScript,
	}}, 1)
	require.NoError(t, err)

	var utxos []*lnwallet.Utxo
	require.Eventually(t, func() bool {
		utxos, err = w.ListUnspentWitness(0, math.MaxInt32, "")
		require.NoError(t, err)

		return len(utxos) == 1
	}, time.Minute, 50*time.Millisecond)
	require.Equal(t, testTapscriptPkScript, utxos[0].PkScript)

	// Now, as a last test, make sure that when we try adding an address
	// with partial script reveal, we get an error that the address already
	// exists.
	inclusionProof := leaf2.TapHash()
	tapscript2 := input.TapscriptPartialReveal(
		testPubKey, leaf1, inclusionProof[:],
	)
	_, err = w.ImportTaprootScript(scope, tapscript2)
	require.Error(t, err)
	require.Contains(t, err.Error(), fmt.Sprintf(
		"address for script hash/key %x already exists",
		schnorr.SerializePubKey(testTaprootKey),
	))
}

func newTestWallet(t *testing.T, netParams *chaincfg.Params,
	seedBytes []byte) (*BtcWallet, *rpctest.Harness) {

	chainBackend, miner := getChainBackend(t, netParams)

	return newTestWalletOnChain(
		t, netParams, seedBytes, chainBackend, time.Time{},
	), miner
}

// newTestWalletOnChain creates a new test wallet with the given birthday on
// top of a chain backend, and starts it.
func newTestWalletOnChain(t *testing.T, netParams *chaincfg.Params,
	seedBytes []byte, chainBackend chain.Interface,
	birthday time.Time) *BtcWallet {

	loaderOpt := LoaderWithLocalWalletDB(t.TempDir(), false, time.Minute)
	config := Config{
		PrivatePass: []byte("some-pass"),
		HdSeed:      seedBytes,
		Birthday:    birthday,
		NetParams:   netParams,
		CoinType:    netParams.HDCoinType,
		ChainSource: chainBackend,
		// wallet starts in recovery mode
		RecoveryWindow: 2,
		LoaderOptions:  []LoaderOption{loaderOpt},
	}
	blockCache := blockcache.NewBlockCache(10000)
	w, err := New(config, blockCache)
	if err != nil {
		t.Fatalf("creating wallet failed: %v", err)
	}

	err = w.Start()
	if err != nil {
		t.Fatalf("starting wallet failed: %v", err)
	}

	// Ensure the started wallet and its background goroutines are stopped
	// cleanly before the test miner tears down.
	t.Cleanup(func() {
		require.NoError(t, w.Stop())
	})

	return w
}

// newChainBackend returns another chain backend on top of a miner.
func newChainBackend(t *testing.T, netParams *chaincfg.Params,
	miner *rpctest.Harness) chain.Interface {

	rpcConfig := miner.RPCConfig()
	chainClient, err := chain.NewRPCClient(
		netParams, rpcConfig.Host, rpcConfig.User, rpcConfig.Pass,
		rpcConfig.Certificates, false, 20,
	)
	require.NoError(t, err)

	return chainClient
}

// waitShrincsKeys waits until the wallet can hand out SHRINCS keys, and
// returns the epoch of its keys.
func waitShrincsKeys(t *testing.T, w *BtcWallet) uint32 {
	t.Helper()

	require.Eventually(
		t, w.ShrincsKeysReady, time.Minute, 20*time.Millisecond,
	)
	epoch, ok, err := w.shrincsEpoch()
	require.NoError(t, err)
	require.True(t, ok)

	return epoch
}

// getChainBackend returns a simple btcd based chain backend to back the wallet.
func getChainBackend(t *testing.T, netParams *chaincfg.Params) (chain.Interface,
	*rpctest.Harness) {

	miningNode := unittest.NewMiner(
		t, netParams, []string{"--txindex"}, true, 25,
	)

	// Next, mine enough blocks in order for SegWit and the CSV package
	// soft-fork to activate on RegNet.
	numBlocks := netParams.MinerConfirmationWindow * 2
	_, err := miningNode.Client.Generate(numBlocks)
	require.NoError(t, err)

	rpcConfig := miningNode.RPCConfig()
	chainClient, err := chain.NewRPCClient(
		netParams, rpcConfig.Host, rpcConfig.User, rpcConfig.Pass,
		rpcConfig.Certificates, false, 20,
	)
	require.NoError(t, err)

	return chainClient, miningNode
}

// hardenedKey returns a key of a hardened derivation key path.
func hardenedKey(part uint32) uint32 {
	return part + hdkeychain.HardenedKeyStart
}

// TestMaybeTweakPrivKey tests the maybeTweakPrivKey function to ensure it
// correctly applies single tweaks, double tweaks, both tweaks combined, and
// handles the case where no tweaks are applied.
func TestMaybeTweakPrivKey(t *testing.T) {
	// Create a test private key.
	privKeyBytes, err := hex.DecodeString(
		"e68abc8e2a7a5b9f0e4a3c7d8b9e6f5" +
			"a4b3c2d1e0f9e8d7c6b5a4938271605",
	)
	require.NoError(t, err)
	privKey, pubKey := btcec.PrivKeyFromBytes(privKeyBytes)

	// Create test tweak values.
	singleTweakBytes, err := hex.DecodeString(
		"1234567890abcdef1234567890abcdef" +
			"1234567890abcdef1234567890abcdef",
	)
	require.NoError(t, err)

	doubleTweakBytes, err := hex.DecodeString(
		"fedcba0987654321fedcba0987654321" +
			"fedcba0987654321fedcba0987654321",
	)
	require.NoError(t, err)
	doubleTweak, _ := btcec.PrivKeyFromBytes(doubleTweakBytes)

	testCases := []struct {
		name        string
		singleTweak []byte
		doubleTweak *btcec.PrivateKey
		validate    func(*testing.T, *btcec.PrivateKey,
			*btcec.PublicKey)
	}{
		{
			name:        "no tweaks applied",
			singleTweak: nil,
			doubleTweak: nil,
			validate: func(t *testing.T, result *btcec.PrivateKey,
				_ *btcec.PublicKey) {

				// Should return the original private key
				// unchanged.
				require.Equal(
					t, privKey.Serialize(),
					result.Serialize(),
					"expected private key to be unchanged",
				)
			},
		},
		{
			name:        "single tweak only",
			singleTweak: singleTweakBytes,
			doubleTweak: nil,
			validate: func(t *testing.T, result *btcec.PrivateKey,
				_ *btcec.PublicKey) {

				// Manually apply single tweak to verify.
				expected := input.TweakPrivKey(
					privKey, singleTweakBytes,
				)
				require.Equal(
					t, expected.Serialize(),
					result.Serialize(),
					"single tweak not applied correctly",
				)
				// Ensure it's different from the original.
				require.NotEqual(
					t, privKey.Serialize(),
					result.Serialize(),
					"tweaked key should differ from "+
						"original",
				)
			},
		},
		{
			name:        "double tweak only",
			singleTweak: nil,
			doubleTweak: doubleTweak,
			validate: func(t *testing.T, result *btcec.PrivateKey,
				_ *btcec.PublicKey) {

				// Manually apply double tweak to verify.
				expected := input.DeriveRevocationPrivKey(
					privKey, doubleTweak,
				)
				require.Equal(
					t, expected.Serialize(),
					result.Serialize(),
					"double tweak not applied correctly",
				)
				// Ensure it's different from the original.
				require.NotEqual(
					t, privKey.Serialize(),
					result.Serialize(),
					"tweaked key should differ from "+
						"original",
				)
			},
		},
		{
			name:        "both tweaks combined",
			singleTweak: singleTweakBytes,
			doubleTweak: doubleTweak,
			validate: func(t *testing.T, result *btcec.PrivateKey,
				origPubKey *btcec.PublicKey) {

				// Manually apply both tweaks in order: double
				// first, then single.
				afterDouble := input.DeriveRevocationPrivKey(
					privKey, doubleTweak,
				)
				expected := input.TweakPrivKey(
					afterDouble, singleTweakBytes,
				)
				require.Equal(
					t, expected.Serialize(),
					result.Serialize(),
					"combined tweaks not applied correctly",
				)
				// Ensure it's different from single tweak only.
				singleOnly := input.TweakPrivKey(
					privKey, singleTweakBytes,
				)
				require.NotEqual(
					t, singleOnly.Serialize(),
					result.Serialize(),
					"combined tweak should differ from "+
						"single tweak only",
				)

				// Calculate the expected tweaked public key by
				// applying the same tweaks to the original
				// public key.
				doubleTweakPub := doubleTweak.PubKey()
				afterDoublePub := input.DeriveRevocationPubkey(
					origPubKey, doubleTweakPub,
				)
				finalPK := input.TweakPubKeyWithTweak(
					afterDoublePub, singleTweakBytes,
				)

				// Verify that the tweaked private key can sign
				// for the expected tweaked public key.
				testMsg := []byte("test message for signing")
				msgHash := sha256.Sum256(testMsg)
				signature := ecdsa.Sign(result, msgHash[:])

				// Verify the signature with the tweaked public
				// key.
				require.True(
					t,
					signature.Verify(msgHash[:], finalPK),
					"signature verification failed for "+
						"combined tweaked key",
				)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Create a sign descriptor with the test tweaks.
			signDesc := &input.SignDescriptor{
				SingleTweak: tc.singleTweak,
				DoubleTweak: tc.doubleTweak,
			}

			// Call the function under test.
			result, err := maybeTweakPrivKey(signDesc, privKey)
			require.NoError(t, err)
			require.NotNil(t, result)

			// Validate the result.
			tc.validate(t, result, pubKey)
		})
	}
}

// TestSignCompactWithAddrSuccess verifies that SignCompactWithAddr produces a
// recoverable compact ECDSA signature whose recovered public key matches the
// wallet-derived address public key.
func TestSignCompactWithAddrSuccess(t *testing.T) {
	// Arrange: Initialize a test regtest wallet with the deterministic
	// test seed, derive its first P2WKH address, and compute a 32-byte
	// message digest to sign.
	netParams := &chaincfg.RegressionNetParams
	w, _ := newTestWallet(t, netParams, seedBytes)

	addr, err := w.NewAddress(
		lnwallet.WitnessPubKey, false, lnwallet.DefaultAccountName,
	)
	require.NoError(t, err)
	require.Equal(t, firstAddress, addr.String())

	digest := sha256.Sum256([]byte("compact address signing test"))

	// Act: Sign the 32-byte digest with the private key backing addr.
	sigBytes, err := w.SignCompactWithAddr(addr, digest[:])

	// Assert: Verify signing succeeds and recovering the compact signature
	// yields the exact compressed public key associated with firstAddress.
	require.NoError(t, err)

	recoveredPubKey, compressed, err := ecdsa.RecoverCompact(
		sigBytes, digest[:],
	)
	require.NoError(t, err)
	require.True(t, compressed)
	require.Equal(
		t, firstAddressPubKey,
		hex.EncodeToString(recoveredPubKey.SerializeCompressed()),
	)
}

// TestSignCompactWithAddrError verifies that SignCompactWithAddr enforces
// public-boundary validation for nil addresses and non-32-byte digests and
// wraps waddrmgr.ErrAddressNotFound when given an address not owned by the
// wallet.
func TestSignCompactWithAddrError(t *testing.T) {
	// Arrange: Initialize a test regtest wallet, derive one owned address
	// for digest-length checks, and prepare a valid 32-byte digest shared
	// across the error cases.
	netParams := &chaincfg.RegressionNetParams
	w, _ := newTestWallet(t, netParams, seedBytes)

	ownedAddr, err := w.NewAddress(
		lnwallet.WitnessPubKey, false, lnwallet.DefaultAccountName,
	)
	require.NoError(t, err)

	validDigest := sha256.Sum256([]byte("compact error test"))

	validationCases := []struct {
		name   string
		addr   address.Address
		digest []byte
		errSub string
	}{
		{
			name:   "nil address rejected",
			addr:   nil,
			digest: validDigest[:],
			errSub: "address cannot be nil",
		},
		{
			name:   "short digest rejected",
			addr:   ownedAddr,
			digest: validDigest[:31],
			errSub: "invalid digest length",
		},
	}

	for _, tc := range validationCases {
		t.Run(tc.name, func(t *testing.T) {
			// Act: Call SignCompactWithAddr with the invalid
			// public-boundary input for this case.
			sigBytes, signErr := w.SignCompactWithAddr(
				tc.addr, tc.digest,
			)

			// Assert: Confirm the boundary validation error is
			// returned with no signature bytes.
			require.Nil(t, sigBytes)
			require.ErrorContains(t, signErr, tc.errSub)
		})
	}

	t.Run("unknown external address rejected", func(t *testing.T) {
		// Arrange: Construct a valid regtest P2WKH address from a
		// zeroed hash that is absent from the test wallet's database.
		unknownAddr, err := address.NewAddressWitnessPubKeyHash(
			make([]byte, 20), netParams,
		)
		require.NoError(t, err)

		// Act: Call SignCompactWithAddr with the external address and
		// the parent wallet's valid 32-byte digest.
		sigBytes, signErr := w.SignCompactWithAddr(
			unknownAddr, validDigest[:],
		)

		// Assert: Confirm nil signature bytes and that the returned
		// error wraps waddrmgr.ManagerError with ErrAddressNotFound.
		require.Nil(t, sigBytes)

		var mgrErr waddrmgr.ManagerError
		require.ErrorAs(t, signErr, &mgrErr)
		require.Equal(t, waddrmgr.ErrAddressNotFound, mgrErr.ErrorCode)
	})
}

// TestShrincsSignerCounters checks the SHRINCS signatures for which the
// wallet keeps the state counter itself: every signature takes the next
// counter of its key, the counter is stored before the signature is made,
// and a key that has used up its stateful signatures signs statelessly.
func TestShrincsSignerCounters(t *testing.T) {
	netParams := &chaincfg.RegressionNetParams
	w, _ := newTestWallet(t, netParams, seedBytes)
	waitShrincsKeys(t, w)

	const treeDepth = 2
	keyLoc, err := w.NextShrincsKey(keychain.KeyFamilyShrincsCommit)
	require.NoError(t, err)
	otherKeyLoc, err := w.NextShrincsKey(keychain.KeyFamilyShrincsCommit)
	require.NoError(t, err)

	pubKey, err := w.ShrincsPubKey(keyLoc, treeDepth)
	require.NoError(t, err)
	otherPubKey, err := w.ShrincsPubKey(otherKeyLoc, treeDepth)
	require.NoError(t, err)
	require.NotEqual(t, pubKey, otherPubKey)

	storedCounter := func(keyLoc keychain.KeyLocator) uint64 {
		var key [9]byte
		binary.BigEndian.PutUint32(key[0:4], uint32(keyLoc.Family))
		binary.BigEndian.PutUint32(key[4:8], keyLoc.Index)
		key[8] = treeDepth

		var counter uint64
		err := walletdb.View(w.db, func(tx walletdb.ReadTx) error {
			bucket := tx.ReadBucket(shrincsCounterBucket)
			if bucket == nil {
				return nil
			}
			if stored := bucket.Get(key[:]); len(stored) == 8 {
				counter = binary.BigEndian.Uint64(stored)
			}

			return nil
		})
		require.NoError(t, err)

		return counter
	}
	require.Zero(t, storedCounter(keyLoc))

	digest := bytes.Repeat([]byte{0x05}, 32)

	// A key of depth 2 makes four stateful signatures. Signing the same
	// digest again takes another one-time key every time.
	seenSigs := make(map[string]struct{})
	for i := range uint64(1 << treeDepth) {
		sig, err := w.SignShrincsNext(keyLoc, treeDepth, digest)
		require.NoError(t, err)
		require.False(t, txscript.IsStatelessShrincsSig(sig))
		require.True(t, input.VerifyShrincsDigest(digest, sig, pubKey))
		require.EqualValues(t, i+1, storedCounter(keyLoc))

		// It is the signature that the counter in the database
		// stands for.
		want, err := w.SignShrincs(keyLoc, treeDepth, i, digest)
		require.NoError(t, err)
		require.Equal(t, want, sig)

		_, seen := seenSigs[string(sig)]
		require.False(t, seen)
		seenSigs[string(sig)] = struct{}{}
	}

	// The fifth signature is a stateless one, which is still valid.
	sig, err := w.SignShrincsNext(keyLoc, treeDepth, digest)
	require.NoError(t, err)
	require.True(t, txscript.IsStatelessShrincsSig(sig))
	require.True(t, input.VerifyShrincsDigest(digest, sig, pubKey))

	// Another key has a counter of its own.
	require.Zero(t, storedCounter(otherKeyLoc))
	sig, err = w.SignShrincsNext(otherKeyLoc, treeDepth, digest)
	require.NoError(t, err)
	require.False(t, txscript.IsStatelessShrincsSig(sig))
	require.True(t, input.VerifyShrincsDigest(digest, sig, otherPubKey))
	require.EqualValues(t, 1, storedCounter(otherKeyLoc))
	require.EqualValues(t, 5, storedCounter(keyLoc))
}
