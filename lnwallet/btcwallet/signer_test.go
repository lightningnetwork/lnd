package btcwallet

import (
	"crypto/sha256"
	"encoding/hex"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/wallet/txauthor"
	"github.com/lightningnetwork/lnd/blockcache"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntest/unittest"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/btcwallet/testutil"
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
		name      string
		path      []uint32
		err       string
		targetErr error
		wif       string
	}{
		{
			name: "m/84'/0'/0'/0/0",
			path: []uint32{
				hardenedKey(84), hardenedKey(0), hardenedKey(0),
				0, 0,
			},
			wif: "cPp3XUewCBQVg3pgwVWbtpzDwhWTQp" +
				"Hhu8saN3SdGRTkiLpu1R6h",
		},
		{
			name: "m/84'/0'/0'/1/0",
			path: []uint32{
				hardenedKey(84), hardenedKey(0), hardenedKey(0),
				1, 0,
			},
			wif: "cPUR1nFAeYAtSWSkKoWB6WbzRTbDSG" +
				"drGRmv1kVLRPyo7QXph2gt",
		},
		{
			name: "m/84'/0'/0'/0/12345",
			path: []uint32{
				hardenedKey(84), hardenedKey(0), hardenedKey(0),
				0, 12345,
			},
			wif: "cQCdGxqKeGZKiC2uRYMAGenJHkDvaj" +
				"iPieT4Yg7k1BKawjKkywvz",
		},
		{
			name: "m/49'/0'/0'/0/0",
			path: []uint32{
				hardenedKey(49), hardenedKey(0), hardenedKey(0),
				0, 0,
			},
			wif: "cMwVK2bcTzivPZfcCH585rBGghqsJA" +
				"P9MdVy8inRti1wZvLn5DvY",
		},
		{
			name: "m/49'/0'/0'/1/0",
			path: []uint32{
				hardenedKey(49), hardenedKey(0), hardenedKey(0),
				1, 0,
			},
			wif: "cNPW9bMtdc2YGBzWzSCXFN4excjrT3" +
				"4nZzGYtfkzkazUrt3dXuv7",
		},
		{
			name: "m/49'/0'/0'/1/12345",
			path: []uint32{
				hardenedKey(49), hardenedKey(0), hardenedKey(0),
				1, 12345,
			},
			wif: "cNdJt2fSNUJYVSb8JFjhosPcQgNvJ9" +
				"2SjNeNpsf1gUwDVDv2KVRa",
		},
		{
			name: "m/1017'/1'/0'/0/0",
			path: []uint32{
				hardenedKey(1017), hardenedKey(1),
				hardenedKey(0), 0, 0,
			},
			wif: "cPsCmbWQENgptj3eTiyd85QSAD1xqY" +
				"KPM9jUkfvm7vgN3SoVPWSP",
		},
		{
			name: "m/1017'/1'/6'/0/0",
			path: []uint32{
				hardenedKey(1017), hardenedKey(1),
				hardenedKey(6), 0, 0,
			},
			wif: "cPeQdpcGJmLqpdmvokh3DK9ZtjYAXx" +
				"iw4p4ELNUWkWt6bMRqArEV",
		},
		{
			name: "m/1017'/1'/7'/0/123",
			path: []uint32{
				hardenedKey(1017), hardenedKey(1),
				hardenedKey(7), 0, 123,
			},
			wif: "cPcWZMqY4YErkcwjtFJaYoXkzd7bKx" +
				"rfxAVzhDgy3n5BGH8CU8sn",
		},
		{
			name: "m/84'/1'/0'/0/0",
			path: []uint32{
				hardenedKey(84), hardenedKey(1), hardenedKey(0),
				0, 0,
			},
			err: "coin type must be 0 for BIP49/84 btcwallet keys",
		},
		{
			name: "m/1017'/0'/0'/0/0",
			path: []uint32{
				hardenedKey(1017), hardenedKey(0),
				hardenedKey(0), 0, 0,
			},
			err: "expected coin type 1, instead was 0",
		},
		{
			name: "m/84'/0'/1'/0/0",
			path: []uint32{
				hardenedKey(84), hardenedKey(0), hardenedKey(1),
				0, 0,
			},
			targetErr: base.ErrAccountNotInStore,
		},
		{
			name: "m/49'/0'/1'/0/0",
			path: []uint32{
				hardenedKey(49), hardenedKey(0), hardenedKey(1),
				0, 0,
			},
			targetErr: base.ErrAccountNotInStore,
		},
		{
			name: "non-hardened purpose m/84/0/0/0/0",
			path: []uint32{84, 0, 0, 0, 0},
			err:  "element at index 0 is not hardened",
		},
		{
			name: "non-hardened account m/84'/0'/0/0/0",
			path: []uint32{
				hardenedKey(84), hardenedKey(0), 0, 0, 0,
			},
			err: "element at index 2 is not hardened",
		},
	}
)

// TestBip32KeyDerivation makes sure that private keys can be derived from a
// BIP32 key path correctly.
func TestBip32KeyDerivation(t *testing.T) {
	// Initialize a native SQLite regtest wallet from seedBytes and verify
	// its first BIP-0084 address matches firstAddress before exercising
	// positive and negative BIP-0032 path cases.
	netParams := &chaincfg.RegressionNetParams
	w, _ := newTestWallet(t, netParams, seedBytes)

	firstDerivedAddr, err := w.NewAddress(
		lnwallet.WitnessPubKey, false, lnwallet.DefaultAccountName,
	)
	require.NoError(t, err)
	require.Equal(t, firstAddress, firstDerivedAddr.String())

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Resolve the 5-element BIP-0032 path against the
			// wallet's configured scopes and derive the private key
			// via the managed wallet API.
			privKey, err := derivePrivKeyByBIP32PathForTest(
				w, tc.path,
			)

			// Verify unallocated accounts by sentinel error
			// identity, malformed paths by validation message
			// substring, and valid paths by exact compressed WIF
			// bytes.
			switch {
			case tc.targetErr != nil:
				require.ErrorIs(t, err, tc.targetErr)

			case tc.err != "":
				require.ErrorContains(t, err, tc.err)

			default:
				require.NoError(t, err)
				wif, err := btcutil.NewWIF(
					privKey, netParams, true,
				)
				require.NoError(t, err)
				require.Equal(t, tc.wif, wif.String())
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

	addr1, err := w.ImportTaprootScript(tapscript1)
	require.NoError(t, err)

	require.Equal(t, testTapscriptAddr, addr1.Addr.String())
	pkScript, err := txscript.PayToAddrScript(addr1.Addr)
	require.NoError(t, err)
	require.Equal(t, testTapscriptPkScript, pkScript)

	// Wait for initial block catch-up to reach the regtest tip so the
	// wallet's live mempool watches are active before broadcasting.
	require.Eventually(t, func() bool {
		synced, _, syncErr := w.IsSynced()
		return syncErr == nil && synced
	}, time.Minute, 50*time.Millisecond)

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

	// Re-importing the same Taproot output script with a partial reveal
	// retains the canonical stored address metadata idempotently on SQL.
	inclusionProof := leaf2.TapHash()
	tapscript2 := input.TapscriptPartialReveal(
		testPubKey, leaf1, inclusionProof[:],
	)
	addr2, err := w.ImportTaprootScript(tapscript2)
	require.NoError(t, err)
	require.Equal(t, testTapscriptAddr, addr2.Addr.String())

	// Arrange a distinct hash-lock Taproot leaf paired with a sibling
	// inclusion proof to construct an unstored partial-reveal script
	// whose derived P2TR address differs from testTapscriptAddr.
	builder = txscript.NewScriptBuilder()
	builder.AddOp(txscript.OP_DUP)
	builder.AddOp(txscript.OP_HASH160)
	builder.AddData(address.Hash160([]byte("barbaz")))
	builder.AddOp(txscript.OP_EQUALVERIFY)
	script3, err := builder.Script()
	require.NoError(t, err)
	leaf3 := txscript.NewBaseTapLeaf(script3)

	siblingProof := leaf1.TapHash()
	tapscript3 := input.TapscriptPartialReveal(
		testPubKey, leaf3, siblingProof[:],
	)
	taprootKey3, err := tapscript3.TaprootKey()
	require.NoError(t, err)
	expectedAddr3, err := address.NewAddressTaproot(
		schnorr.SerializePubKey(taprootKey3), netParams,
	)
	require.NoError(t, err)
	require.NotEqual(t, testTapscriptAddr, expectedAddr3.String())

	// Act by importing the fresh partial-reveal Taproot script into the
	// wallet.
	addr3, err := w.ImportTaprootScript(tapscript3)

	// Assert the import succeeds and derives the exact P2TR address
	// committed to the revealed leaf and sibling proof.
	require.NoError(t, err)
	require.Equal(t, expectedAddr3.String(), addr3.Addr.String())
}

// waitForWalletSynced blocks until the wallet reports that it is synced to the
// chain tip. Operations that select coins, such as FundPsbt, fail with
// wallet.ErrStateForbidden while the wallet is syncing, and a new block can
// move it out of the synced state for a moment.
func waitForWalletSynced(t *testing.T, w *BtcWallet) {
	t.Helper()

	require.Eventually(t, func() bool {
		synced, _, err := w.IsSynced()

		return err == nil && synced
	}, time.Minute, 50*time.Millisecond)
}

func newTestWallet(t *testing.T, netParams *chaincfg.Params,
	seedBytes []byte) (*BtcWallet, *rpctest.Harness) {

	chainBackend, miner := getChainBackend(t, netParams)

	mgrCfg := base.ManagerConfig{
		Backend:        base.DBBackendSQLite,
		DataSource:     filepath.Join(t.TempDir(), "wallet.sqlite"),
		ChainParams:    *netParams,
		ChainSource:    chainBackend,
		RecoveryWindow: 2,
	}
	privatePass := []byte("some-pass")
	managedWallet, cleanup, err := testutil.OpenOrCreateManagedWallet(
		t.Context(), testutil.ManagedWalletConfig{
			PrivatePass: privatePass,
			HdSeed:      seedBytes,
		}, mgrCfg,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, cleanup())
	})

	config := Config{
		PrivatePass:    privatePass,
		NetParams:      netParams,
		CoinType:       netParams.HDCoinType,
		ChainSource:    chainBackend,
		Wallet:         managedWallet,
		Backend:        mgrCfg.Backend,
		RecoveryWindow: 2,
	}

	blockCache := blockcache.NewBlockCache(10000)
	w, err := New(config, blockCache)
	require.NoError(t, err, "creating wallet failed")
	t.Cleanup(func() {
		require.NoError(t, w.Stop())
	})

	err = w.Start()
	require.NoError(t, err, "starting wallet failed")

	return w, miner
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

// TestBuildKeyTweakSuccess verifies that buildKeyTweak constructs declarative
// wallet.KeyTweak values matching single tweaks, revocation double tweaks, both
// tweaks combined, and untweaked identity keys.
func TestBuildKeyTweakSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Pre-compute deterministic base and expected tweaked keys for
	// each tweak combination.
	privKeyBytes, err := hex.DecodeString(
		"e68abc8e2a7a5b9f0e4a3c7d8b9e6f5" +
			"a4b3c2d1e0f9e8d7c6b5a4938271605",
	)
	require.NoError(t, err)
	privKey, pubKey := btcec.PrivKeyFromBytes(privKeyBytes)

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

	singleExpected := input.TweakPrivKey(privKey, singleTweakBytes)
	doubleExpected := input.DeriveRevocationPrivKey(privKey, doubleTweak)
	combinedExpected := input.TweakPrivKey(doubleExpected, singleTweakBytes)

	msgHash := sha256.Sum256([]byte("test message for signing"))

	testCases := []struct {
		name              string
		singleTweak       []byte
		doubleTweak       *btcec.PrivateKey
		expectedPrivBytes []byte
		expectedPubBytes  []byte
	}{
		{
			name:              "no tweaks applied",
			singleTweak:       nil,
			doubleTweak:       nil,
			expectedPrivBytes: privKey.Serialize(),
			expectedPubBytes:  pubKey.SerializeCompressed(),
		},
		{
			name:              "single tweak only",
			singleTweak:       singleTweakBytes,
			doubleTweak:       nil,
			expectedPrivBytes: singleExpected.Serialize(),
			expectedPubBytes: singleExpected.PubKey().
				SerializeCompressed(),
		},
		{
			name:              "double tweak only",
			singleTweak:       nil,
			doubleTweak:       doubleTweak,
			expectedPrivBytes: doubleExpected.Serialize(),
			expectedPubBytes: doubleExpected.PubKey().
				SerializeCompressed(),
		},
		{
			name:              "both tweaks combined",
			singleTweak:       singleTweakBytes,
			doubleTweak:       doubleTweak,
			expectedPrivBytes: combinedExpected.Serialize(),
			expectedPubBytes: combinedExpected.PubKey().
				SerializeCompressed(),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Copy the base private key so Apply mutates
			// an isolated instance per case.
			privCopy, _ := btcec.PrivKeyFromBytes(
				privKey.Serialize(),
			)

			// Act: Build the declarative KeyTweak, apply it to the
			// private and public keys, and sign msgHash.
			tweak, err := buildKeyTweak(
				pubKey, tc.singleTweak, tc.doubleTweak,
			)
			require.NoError(t, err)
			require.NoError(t, tweak.Apply(privCopy))

			derivedPub, err := tweak.PubKey(pubKey)
			require.NoError(t, err)

			sig := ecdsa.Sign(privCopy, msgHash[:])

			// Assert: Verify derived private key, derived public
			// key, and ECDSA signature validity.
			require.Equal(
				t, tc.expectedPrivBytes, privCopy.Serialize(),
			)
			require.Equal(
				t, tc.expectedPubBytes,
				derivedPub.SerializeCompressed(),
			)
			require.True(t, sig.Verify(msgHash[:], derivedPub))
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
// wraps base.ErrAddressNotFound when given an address not owned by the wallet.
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
		// error wraps base.ErrAddressNotFound.
		require.Nil(t, sigBytes)
		require.ErrorIs(t, signErr, base.ErrAddressNotFound)
	})
}

// TestImportedXPubSignerError verifies that a spendable wallet importing an
// external watch-only account xpub colliding with local account 0 rejects
// SignCompactWithAddr, SignOutputRaw, and tweaked ComputeInputScript instead of
// signing with the local wallet's account-0 private key.
func TestImportedXPubSignerError(t *testing.T) {
	t.Parallel()

	// Arrange: Create a spendable wallet, derive a foreign m/84'/0'/0'
	// xpub from an independent seed, import it as "hw-acct", and obtain its
	// first external BIP-0084 address metadata.
	netParams := &chaincfg.RegressionNetParams
	w, _ := newTestWallet(t, netParams, seedBytes)

	foreignSeed := make([]byte, 32)
	for i := range foreignSeed {
		foreignSeed[i] = 0x42
	}
	foreignMaster, err := hdkeychain.NewMaster(foreignSeed, netParams)
	require.NoError(t, err)
	purposeKey, err := foreignMaster.Derive(hardenedKey(84))
	require.NoError(t, err)
	coinKey, err := purposeKey.Derive(hardenedKey(0))
	require.NoError(t, err)
	acctKey, err := coinKey.Derive(hardenedKey(0))
	require.NoError(t, err)
	acctXPub, err := acctKey.Neuter()
	require.NoError(t, err)

	ctx := t.Context()
	fp := base.MasterFingerprint(0x01020304)
	_, err = w.wallet.ImportAccount(ctx, base.ImportAccountParams{
		XPub:                 acctXPub,
		MasterKeyFingerprint: &fp,
		Name:                 "hw-acct",
		AddrType:             waddrmgr.WitnessPubKey,
	}, false)
	require.NoError(t, err)

	importedAddrInfo, err := w.wallet.NewAddress(
		ctx, base.NewAccountSelectorByName(
			waddrmgr.KeyScopeBIP0084, "hw-acct",
		), false,
	)
	require.NoError(t, err)
	require.NotNil(t, importedAddrInfo.PubKey)
	require.NotNil(t, importedAddrInfo.Derivation)
	require.Zero(t, importedAddrInfo.Derivation.Account)
	require.NotEqual(
		t, firstAddressPubKey,
		hex.EncodeToString(importedAddrInfo.PubKey.SerializeCompressed()),
	)

	pkScript, err := txscript.PayToAddrScript(importedAddrInfo.Addr)
	require.NoError(t, err)

	prevOut := &wire.TxOut{
		Value:    100_000,
		PkScript: pkScript,
	}
	tx := &wire.MsgTx{
		Version: 2,
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: wire.OutPoint{
				Hash:  chainhash.Hash{0xaa},
				Index: 0,
			},
		}},
		TxOut: []*wire.TxOut{{
			Value:    90_000,
			PkScript: pkScript,
		}},
	}
	sigHashes := txscript.NewTxSigHashes(
		tx, txscript.NewCannedPrevOutputFetcher(
			prevOut.PkScript, prevOut.Value,
		),
	)
	digest := sha256.Sum256([]byte("watch-only collision test"))
	singleTweak := make([]byte, 32)
	singleTweak[0] = 0x07

	// Act: Call SignCompactWithAddr on the imported watch-only address.
	compactSig, err := w.SignCompactWithAddr(
		importedAddrInfo.Addr, digest[:],
	)

	// Assert: Signing must reject the watch-only imported address with
	// ErrNoAssocPrivateKey rather than using colliding local account 0.
	require.Nil(t, compactSig)
	require.ErrorIs(t, err, base.ErrNoAssocPrivateKey)

	// Act: Call SignOutputRaw with an empty KeyLocator and the imported
	// public key.
	rawSig, err := w.SignOutputRaw(tx, &input.SignDescriptor{
		KeyDesc: keychain.KeyDescriptor{
			PubKey: importedAddrInfo.PubKey,
		},
		Output:        prevOut,
		WitnessScript: pkScript,
		SigHashes:     sigHashes,
		HashType:      txscript.SigHashAll,
		SignMethod:    input.WitnessV0SignMethod,
		InputIndex:    0,
	})

	// Assert: Raw output signing must reject the imported public key with
	// ErrNoAssocPrivateKey.
	require.Nil(t, rawSig)
	require.ErrorIs(t, err, base.ErrNoAssocPrivateKey)

	// Act: Call ComputeInputScript with a single tweak on the imported
	// watch-only output.
	scriptSig, err := w.ComputeInputScript(tx, &input.SignDescriptor{
		SingleTweak: singleTweak,
		Output:      prevOut,
		SigHashes:   sigHashes,
		HashType:    txscript.SigHashAll,
		SignMethod:  input.WitnessV0SignMethod,
		InputIndex:  0,
	})

	// Assert: Tweaked input script computation must reject the imported
	// output with ErrNoAssocPrivateKey.
	require.Nil(t, scriptSig)
	require.ErrorIs(t, err, base.ErrNoAssocPrivateKey)
}

// TestComputeInputScriptTaprootMissingSigHashesError verifies that
// ComputeInputScript rejects a tweaked multi-input Taproot spend when neither
// PrevOutputFetcher nor SigHashes is provided.
func TestComputeInputScriptTaprootMissingSigHashesError(t *testing.T) {
	t.Parallel()

	// Arrange a spendable wallet, a wallet-owned P2TR output, and a tweaked
	// two-input tx with both PrevOutputFetcher and SigHashes absent.
	netParams := &chaincfg.RegressionNetParams
	w, _ := newTestWallet(t, netParams, seedBytes)

	addr, err := w.NewAddress(
		lnwallet.TaprootPubkey, false, lnwallet.DefaultAccountName,
	)
	require.NoError(t, err)

	pkScript, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)

	tx := &wire.MsgTx{
		Version: 2,
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: wire.OutPoint{
				Hash:  chainhash.Hash{0x01},
				Index: 0,
			}},
			{PreviousOutPoint: wire.OutPoint{
				Hash:  chainhash.Hash{0x02},
				Index: 0,
			}},
		},
		TxOut: []*wire.TxOut{{
			Value:    50_000,
			PkScript: pkScript,
		}},
	}
	singleTweak := make([]byte, 32)
	singleTweak[0] = 1
	signDesc := &input.SignDescriptor{
		Output: &wire.TxOut{
			Value:    60_000,
			PkScript: pkScript,
		},
		SingleTweak: singleTweak,
		HashType:    txscript.SigHashDefault,
		InputIndex:  0,
	}

	// Act by computing the tweaked Taproot input script through the public
	// signing entry point without multi-input sighash context.
	script, err := w.ComputeInputScript(tx, signDesc)

	// Assert an explicit error is returned instead of building a
	// single-input canned fetcher.
	require.Nil(t, script)
	require.ErrorContains(t, err, "multi-input taproot spend")
}

// TestSignOutputRawTaprootSigHashesSuccess verifies that SignOutputRaw rebuilds
// Taproot sighashes from PrevOutputFetcher even when a caller supplies a
// v0-only TxSigHashes cache.
func TestSignOutputRawTaprootSigHashesSuccess(t *testing.T) {
	t.Parallel()

	// Arrange a spendable wallet and a two-input tx spending a Taproot
	// key-path output where SigHashes is v0-only while PrevOutputFetcher
	// has all input prevouts.
	netParams := &chaincfg.RegressionNetParams
	w, _ := newTestWallet(t, netParams, seedBytes)

	keyRing := keychain.NewBtcWalletKeyRing(
		w.InternalWallet(), netParams.HDCoinType,
	)
	keyDesc, err := keyRing.DeriveNextKey(keychain.KeyFamilyMultiSig)
	require.NoError(t, err)

	tapKey := txscript.ComputeTaprootKeyNoScript(keyDesc.PubKey)
	pkScript, err := txscript.PayToTaprootScript(tapKey)
	require.NoError(t, err)

	op0 := wire.OutPoint{Hash: chainhash.Hash{0x01}, Index: 0}
	op1 := wire.OutPoint{Hash: chainhash.Hash{0x02}, Index: 0}
	out0 := &wire.TxOut{Value: 80_000, PkScript: pkScript}
	out1 := &wire.TxOut{Value: 40_000, PkScript: pkScript}
	tx := &wire.MsgTx{
		Version: 2,
		TxIn: []*wire.TxIn{
			{PreviousOutPoint: op0},
			{PreviousOutPoint: op1},
		},
		TxOut: []*wire.TxOut{{Value: 100_000, PkScript: pkScript}},
	}
	fetcher := txscript.NewMultiPrevOutFetcher(
		map[wire.OutPoint]*wire.TxOut{op0: out0, op1: out1},
	)
	signDesc := &input.SignDescriptor{
		KeyDesc:           keyDesc,
		Output:            out0,
		SigHashes:         input.NewTxSigHashesV0Only(tx),
		PrevOutputFetcher: fetcher,
		HashType:          txscript.SigHashDefault,
		SignMethod:        input.TaprootKeySpendBIP0086SignMethod,
		InputIndex:        0,
	}

	// Act by generating a raw Taproot key-path signature.
	sig, err := w.SignOutputRaw(tx, signDesc)
	require.NoError(t, err)

	// Assert the resulting witness signature executes cleanly against the
	// full multi-input Taproot sighash cache.
	tx.TxIn[0].Witness = wire.TxWitness{sig.Serialize()}
	fullHashes := txscript.NewTxSigHashes(tx, fetcher)
	vm, err := txscript.NewEngine(
		out0.PkScript, tx, 0, txscript.StandardVerifyFlags, nil,
		fullHashes, out0.Value, fetcher,
	)
	require.NoError(t, err)
	require.NoError(t, vm.Execute())
}

// TestSignAuthoredTxSigHashTypes verifies that signAuthoredTx signs a Taproot
// key-spend input with SIGHASH_DEFAULT, which gives a 64-byte Schnorr
// signature, and keeps SIGHASH_ALL for the P2WKH and NP2WKH inputs of the same
// tx. An explicit SIGHASH_ALL on the Taproot input commits to the same data but
// costs an extra witness byte and marks the tx as one lnd built.
func TestSignAuthoredTxSigHashTypes(t *testing.T) {
	t.Parallel()

	// Arrange a spendable wallet and an authored tx that spends one
	// wallet-owned output of each address type lnd funds from.
	netParams := &chaincfg.RegressionNetParams
	w, _ := newTestWallet(t, netParams, seedBytes)

	addrTypes := []lnwallet.AddressType{
		lnwallet.TaprootPubkey,
		lnwallet.WitnessPubKey,
		lnwallet.NestedWitnessPubKey,
	}

	authoredTx := &txauthor.AuthoredTx{
		Tx:          &wire.MsgTx{Version: 2},
		ChangeIndex: -1,
	}
	prevOutputs := make(map[wire.OutPoint]*wire.TxOut, len(addrTypes))
	for i, addrType := range addrTypes {
		addr, err := w.NewAddress(
			addrType, false, lnwallet.DefaultAccountName,
		)
		require.NoError(t, err)

		pkScript, err := txscript.PayToAddrScript(addr)
		require.NoError(t, err)

		op := wire.OutPoint{Hash: chainhash.Hash{byte(i + 1)}}
		value := btcutil.Amount(100_000 * (i + 1))

		authoredTx.Tx.AddTxIn(&wire.TxIn{PreviousOutPoint: op})
		authoredTx.PrevScripts = append(
			authoredTx.PrevScripts, pkScript,
		)
		authoredTx.PrevInputValues = append(
			authoredTx.PrevInputValues, value,
		)
		prevOutputs[op] = &wire.TxOut{
			Value:    int64(value),
			PkScript: pkScript,
		}
	}
	authoredTx.Tx.AddTxOut(&wire.TxOut{
		Value:    500_000,
		PkScript: authoredTx.PrevScripts[0],
	})

	// Act by signing every input through the wallet-authored tx path.
	err := w.signAuthoredTx(t.Context(), authoredTx)
	require.NoError(t, err)

	// Assert that each input's witness has the expected signature size and
	// sighash type, and that every input verifies under the script engine.
	tx := authoredTx.Tx
	fetcher := txscript.NewMultiPrevOutFetcher(prevOutputs)
	sigHashes := txscript.NewTxSigHashes(tx, fetcher)
	for i, txIn := range tx.TxIn {
		prevOut := prevOutputs[txIn.PreviousOutPoint]

		switch addrTypes[i] {
		// The Taproot key-spend witness is a single 64-byte signature
		// with no trailing sighash byte.
		case lnwallet.TaprootPubkey:
			require.Len(t, txIn.Witness, 1)
			require.Len(t, txIn.Witness[0], schnorr.SignatureSize)
			require.Empty(t, txIn.SignatureScript)

		// The v0 witnesses keep their DER signature with a trailing
		// SIGHASH_ALL byte, followed by the public key.
		default:
			require.Len(t, txIn.Witness, 2)
			sig := txIn.Witness[0]
			require.Equal(
				t, byte(txscript.SigHashAll), sig[len(sig)-1],
			)

			if addrTypes[i] == lnwallet.NestedWitnessPubKey {
				require.NotEmpty(t, txIn.SignatureScript)
			} else {
				require.Empty(t, txIn.SignatureScript)
			}
		}

		vm, err := txscript.NewEngine(
			prevOut.PkScript, tx, i, txscript.StandardVerifyFlags,
			nil, sigHashes, prevOut.Value, fetcher,
		)
		require.NoError(t, err)
		require.NoError(t, vm.Execute(), "input %d", i)
	}
}
