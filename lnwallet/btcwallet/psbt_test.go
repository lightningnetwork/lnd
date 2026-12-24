package btcwallet

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
	"slices"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/psbt/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/stretchr/testify/require"
)

var (
	netParams             = &chaincfg.RegressionNetParams
	testValue      int64  = 345678
	testCSVTimeout uint32 = 2016

	testCommitSecretBytes, _ = hex.DecodeString(
		"9f1f0db609718cf70c580aec6a0e570c3f086ec85a2a6119295b1d64240d" +
			"aca5",
	)
	testCommitSecret, testCommitPoint = btcec.PrivKeyFromBytes(
		testCommitSecretBytes,
	)

	remoteRevocationBasePubKeyBytes, _ = hex.DecodeString(
		"02baf067bfd1a6cf7229c7c459b106d384ad33e948ea1d561f2034475ff1" +
			"7359fb",
	)
	remoteRevocationBasePubKey, _ = btcec.ParsePubKey(
		remoteRevocationBasePubKeyBytes,
	)

	testTweakSingle, _ = hex.DecodeString(
		"020143a30cf6b71ca2af01efbd1758a04b4c7f5c2299f2ea63a8a6b58107" +
			"63b1ed",
	)
)

// testInputType is a type that represents different types of inputs that are
// signed within a PSBT.
type testInputType uint8

const (
	plainP2WKH                  testInputType = 0
	tweakedP2WKH                testInputType = 1
	nestedP2WKH                 testInputType = 2
	singleKeyP2WSH              testInputType = 3
	singleKeyDoubleTweakedP2WSH testInputType = 4
	hardenedP2WKH               testInputType = 5
)

func (i testInputType) keyPath() []uint32 {
	switch i {
	case hardenedP2WKH:
		return []uint32{
			hardenedKey(waddrmgr.KeyScopeBIP0084.Purpose),
			hardenedKey(0),
			hardenedKey(0),
			0, hardenedKey(1),
		}

	case nestedP2WKH:
		return []uint32{
			hardenedKey(waddrmgr.KeyScopeBIP0049Plus.Purpose),
			hardenedKey(0),
			hardenedKey(0),
			0, 0,
		}

	case singleKeyP2WSH:
		return []uint32{
			hardenedKey(keychain.BIP0043Purpose),
			hardenedKey(netParams.HDCoinType),
			hardenedKey(uint32(keychain.KeyFamilyPaymentBase)),
			0, 7,
		}

	case singleKeyDoubleTweakedP2WSH:
		return []uint32{
			hardenedKey(keychain.BIP0043Purpose),
			hardenedKey(netParams.HDCoinType),
			hardenedKey(uint32(keychain.KeyFamilyDelayBase)),
			0, 9,
		}

	default:
		return []uint32{
			hardenedKey(waddrmgr.KeyScopeBIP0084.Purpose),
			hardenedKey(0),
			hardenedKey(0),
			0, 0,
		}
	}
}

func (i testInputType) output(t *testing.T,
	privKey *btcec.PrivateKey) (*wire.TxOut, []byte) {

	var (
		addr          address.Address
		witnessScript []byte
		err           error
	)
	switch i {
	case plainP2WKH, hardenedP2WKH:
		h := address.Hash160(privKey.PubKey().SerializeCompressed())
		addr, err = address.NewAddressWitnessPubKeyHash(h, netParams)
		require.NoError(t, err)

	case tweakedP2WKH:
		privKey = input.TweakPrivKey(privKey, testTweakSingle)

		h := address.Hash160(privKey.PubKey().SerializeCompressed())
		addr, err = address.NewAddressWitnessPubKeyHash(h, netParams)
		require.NoError(t, err)

	case nestedP2WKH:
		h := address.Hash160(privKey.PubKey().SerializeCompressed())
		witnessAddr, err := address.NewAddressWitnessPubKeyHash(
			h, netParams,
		)
		require.NoError(t, err)

		witnessProgram, err := txscript.PayToAddrScript(witnessAddr)
		require.NoError(t, err)

		addr, err = address.NewAddressScriptHash(
			witnessProgram, netParams,
		)
		require.NoError(t, err)

	case singleKeyP2WSH:
		// We're simulating a delay-to-self script which we're going to
		// spend through the time lock path. We don't actually need to
		// know the private key of the remote revocation base key.
		revokeKey := input.DeriveRevocationPubkey(
			remoteRevocationBasePubKey, testCommitPoint,
		)
		witnessScript, err = input.CommitScriptToSelf(
			testCSVTimeout, privKey.PubKey(), revokeKey,
		)
		require.NoError(t, err)

		h := sha256.Sum256(witnessScript)
		addr, err = address.NewAddressWitnessScriptHash(h[:], netParams)
		require.NoError(t, err)

	case singleKeyDoubleTweakedP2WSH:
		// We're simulating breaching a remote party's delay-to-self
		// output which we're going to spend through the revocation
		// path. In that case the self key is the other party's self key
		// and, we only know the revocation base private key and commit
		// secret.
		revokeKey := input.DeriveRevocationPubkey(
			privKey.PubKey(), testCommitPoint,
		)
		witnessScript, err = input.CommitScriptToSelf(
			testCSVTimeout, remoteRevocationBasePubKey, revokeKey,
		)
		require.NoError(t, err)

		h := sha256.Sum256(witnessScript)
		addr, err = address.NewAddressWitnessScriptHash(h[:], netParams)
		require.NoError(t, err)

	default:
		require.FailNow(t, "invalid input type")
	}

	pkScript, err := txscript.PayToAddrScript(addr)
	require.NoError(t, err)
	return &wire.TxOut{
		Value:    testValue,
		PkScript: pkScript,
	}, witnessScript
}

func (i testInputType) decorateInput(t *testing.T, privKey *btcec.PrivateKey,
	in *psbt.PInput) {

	switch i {
	case tweakedP2WKH:
		in.Unknowns = []*psbt.Unknown{{
			Key:   PsbtKeyTypeInputSignatureTweakSingle,
			Value: testTweakSingle,
		}}

	case nestedP2WKH:
		h := address.Hash160(privKey.PubKey().SerializeCompressed())
		witnessAddr, err := address.NewAddressWitnessPubKeyHash(
			h, netParams,
		)
		require.NoError(t, err)

		witnessProgram, err := txscript.PayToAddrScript(witnessAddr)
		require.NoError(t, err)
		in.RedeemScript = witnessProgram

	case singleKeyDoubleTweakedP2WSH:
		in.Unknowns = []*psbt.Unknown{{
			Key:   PsbtKeyTypeInputSignatureTweakDouble,
			Value: testCommitSecret.Serialize(),
		}}
	}
}

func (i testInputType) finalize(t *testing.T, packet *psbt.Packet) {
	in := &packet.Inputs[0]
	sigBytes := in.PartialSigs[0].Signature

	var witnessStack wire.TxWitness
	switch i {
	case singleKeyP2WSH:
		witnessStack = make([][]byte, 3)
		witnessStack[0] = sigBytes
		witnessStack[1] = nil
		witnessStack[2] = in.WitnessScript

	case singleKeyDoubleTweakedP2WSH:
		// Place a 1 as the first item in the evaluated witness stack to
		// force script execution to the revocation clause.
		witnessStack = make([][]byte, 3)
		witnessStack[0] = sigBytes
		witnessStack[1] = []byte{1}
		witnessStack[2] = in.WitnessScript

	default:
		// The PSBT finalizer knows what to do if we're not using a
		// custom script.
		err := psbt.MaybeFinalizeAll(packet)
		require.NoError(t, err)

		return
	}

	var err error
	in.FinalScriptWitness, err = serializeTxWitness(witnessStack)
	require.NoError(t, err)
}

// serializeTxWitness return the wire witness stack into raw bytes.
func serializeTxWitness(txWitness wire.TxWitness) ([]byte, error) {
	var witnessBytes bytes.Buffer
	err := psbt.WriteTxWitness(&witnessBytes, txWitness)
	if err != nil {
		return nil, fmt.Errorf("error serializing witness: %w", err)
	}

	return witnessBytes.Bytes(), nil
}

// TestSignPsbt tests the PSBT signing functionality.
func TestSignPsbt(t *testing.T) {
	w, _ := newTestWallet(t, netParams, seedBytes)

	testCases := []struct {
		name      string
		inputType testInputType
	}{
		{
			name:      "plain P2WKH",
			inputType: plainP2WKH,
		},
		{
			name:      "tweaked P2WKH",
			inputType: tweakedP2WKH,
		},
		{
			name:      "nested P2WKH",
			inputType: nestedP2WKH,
		},
		{
			name:      "single key P2WSH",
			inputType: singleKeyP2WSH,
		},
		{
			name:      "single key double tweaked P2WSH",
			inputType: singleKeyDoubleTweakedP2WSH,
		},
		{
			name:      "hardened P2WKH",
			inputType: hardenedP2WKH,
		},
	}

	for _, tc := range testCases {

		// This is the private key we're going to sign with.
		privKey, err := derivePrivKeyByBIP32PathForTest(
			w, tc.inputType.keyPath(),
		)
		require.NoError(t, err)

		txOut, witnessScript := tc.inputType.output(t, privKey)

		// Create the reference transaction that has the input that is
		// going to be spent by our PSBT.
		refTx := wire.NewMsgTx(2)
		refTx.AddTxIn(&wire.TxIn{})
		refTx.AddTxOut(txOut)

		// Create the unsigned spend transaction that is going to be the
		// main content of our PSBT.
		spendTx := wire.NewMsgTx(2)
		spendTx.LockTime = testCSVTimeout
		spendTx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: wire.OutPoint{
				Hash:  refTx.TxHash(),
				Index: 0,
			},
			Sequence: testCSVTimeout,
		})
		spendTx.AddTxOut(txOut)

		// Convert it to a PSBT now and add all required signing
		// metadata to it.
		packet, err := psbt.NewFromUnsignedTx(spendTx)
		require.NoError(t, err)
		packet.Inputs[0].WitnessScript = witnessScript
		packet.Inputs[0].SighashType = txscript.SigHashAll
		packet.Inputs[0].WitnessUtxo = refTx.TxOut[0]
		packet.Inputs[0].Bip32Derivation = []*psbt.Bip32Derivation{{
			PubKey:    privKey.PubKey().SerializeCompressed(),
			Bip32Path: tc.inputType.keyPath(),
		}}
		tc.inputType.decorateInput(t, privKey, &packet.Inputs[0])

		// Let the wallet do its job. We expect to be the only signer
		// for this PSBT, so we'll be able to finalize it later.
		signedInputs, err := w.SignPsbt(packet)
		require.NoError(t, err)

		// We expect one signed input at index 0.
		require.Len(t, signedInputs, 1)
		require.EqualValues(t, 0, signedInputs[0])

		// If the witness stack needs to be assembled, give the caller
		// the option to do that now.
		tc.inputType.finalize(t, packet)

		finalTx, err := psbt.Extract(packet)
		require.NoError(t, err)

		vm, err := txscript.NewEngine(
			refTx.TxOut[0].PkScript, finalTx, 0,
			txscript.StandardVerifyFlags, nil, nil,
			refTx.TxOut[0].Value,
			txscript.NewCannedPrevOutputFetcher(
				refTx.TxOut[0].PkScript, refTx.TxOut[0].Value,
			),
		)
		require.NoError(t, err)
		require.NoError(t, vm.Execute())
	}
}

// TestEstimateInputWeight tests that we correctly estimate the weight of a
// PSBT input if it supplies all required information.
func TestEstimateInputWeight(t *testing.T) {
	genScript := func(f func([]byte) ([]byte, error)) []byte {
		pkScript, _ := f([]byte{})
		return pkScript
	}

	var (
		witnessScaleFactor = blockchain.WitnessScaleFactor
		p2trScript, _      = txscript.PayToTaprootScript(
			&input.TaprootNUMSKey,
		)
		dummyLeaf = txscript.TapLeaf{
			LeafVersion: txscript.BaseLeafVersion,
			Script:      []byte("some bitcoin script"),
		}
		dummyLeafHash = dummyLeaf.TapHash()
	)

	testCases := []struct {
		name string
		in   *psbt.PInput

		expectedErr       error
		expectedErrString string

		// expectedWitnessWeight is the expected weight of the content
		// of the witness of the input (without the base input size that
		// is constant for all types of inputs).
		expectedWitnessWeight int
	}{{
		name:        "empty input",
		in:          &psbt.PInput{},
		expectedErr: ErrInputMissingUTXOInfo,
	}, {
		name: "empty pkScript",
		in: &psbt.PInput{
			WitnessUtxo: &wire.TxOut{},
		},
		expectedErr: ErrUnsupportedScript,
	}, {
		name: "nested p2wpkh input",
		in: &psbt.PInput{
			WitnessUtxo: &wire.TxOut{
				PkScript: genScript(input.GenerateP2SH),
			},
		},
		expectedWitnessWeight: input.P2WKHWitnessSize +
			input.NestedP2WPKHSize*witnessScaleFactor,
	}, {
		name: "p2wpkh input",
		in: &psbt.PInput{
			WitnessUtxo: &wire.TxOut{
				PkScript: genScript(input.WitnessPubKeyHash),
			},
		},
		expectedWitnessWeight: input.P2WKHWitnessSize,
	}, {
		name: "p2wsh input",
		in: &psbt.PInput{
			WitnessUtxo: &wire.TxOut{
				PkScript: genScript(input.WitnessScriptHash),
			},
		},
		expectedErr: ErrScriptSpendFeeEstimationUnsupported,
	}, {
		name: "p2tr with no derivation info",
		in: &psbt.PInput{
			WitnessUtxo: &wire.TxOut{
				PkScript: p2trScript,
			},
		},
		expectedErrString: "cannot sign for taproot input " +
			"without taproot BIP0032 derivation info",
	}, {
		name: "p2tr key spend",
		in: &psbt.PInput{
			WitnessUtxo: &wire.TxOut{
				PkScript: p2trScript,
			},
			SighashType: txscript.SigHashSingle,
			TaprootBip32Derivation: []*psbt.TaprootBip32Derivation{
				{},
			},
		},
		//nolint:ll
		expectedWitnessWeight: input.TaprootKeyPathCustomSighashWitnessSize,
	}, {
		name: "p2tr script spend",
		in: &psbt.PInput{
			WitnessUtxo: &wire.TxOut{
				PkScript: p2trScript,
			},
			TaprootBip32Derivation: []*psbt.TaprootBip32Derivation{
				{
					LeafHashes: [][]byte{
						dummyLeafHash[:],
					},
				},
			},
			TaprootLeafScript: []*psbt.TaprootTapLeafScript{
				{
					LeafVersion: dummyLeaf.LeafVersion,
					Script:      dummyLeaf.Script,
				},
			},
		},
		expectedErr: ErrScriptSpendFeeEstimationUnsupported,
	}}

	// The non-witness weight for a TX with a single input.
	nonWitnessWeight := input.BaseTxSize + 1 + 1 + input.InputSize

	// The base weight of a witness TX.
	baseWeight := (nonWitnessWeight * witnessScaleFactor) +
		input.WitnessHeaderSize

	for _, tc := range testCases {

		t.Run(tc.name, func(tt *testing.T) {
			estimator := input.TxWeightEstimator{}
			err := EstimateInputWeight(tc.in, &estimator)

			if tc.expectedErr != nil {
				require.Error(tt, err)
				require.ErrorIs(tt, err, tc.expectedErr)

				return
			}

			if tc.expectedErrString != "" {
				require.Error(tt, err)
				require.Contains(
					tt, err.Error(), tc.expectedErrString,
				)

				return
			}

			require.NoError(tt, err)

			require.EqualValues(
				tt, baseWeight+tc.expectedWitnessWeight,
				estimator.Weight(),
			)
		})
	}
}

// TestBip32DerivationFromKeyDesc tests that we can correctly extract a BIP32
// derivation path from a key descriptor.
func TestBip32DerivationFromKeyDesc(t *testing.T) {
	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	testCases := []struct {
		name              string
		keyDesc           keychain.KeyDescriptor
		coinType          uint32
		expectedPath      string
		expectedBip32Path []uint32
	}{
		{
			name: "testnet multi-sig family",
			keyDesc: keychain.KeyDescriptor{
				PubKey: privKey.PubKey(),
				KeyLocator: keychain.KeyLocator{
					Family: keychain.KeyFamilyMultiSig,
					Index:  123,
				},
			},
			coinType:     chaincfg.TestNet3Params.HDCoinType,
			expectedPath: "m/1017'/1'/0'/0/123",
			expectedBip32Path: []uint32{
				hardenedKey(keychain.BIP0043Purpose),
				hardenedKey(chaincfg.TestNet3Params.HDCoinType),
				hardenedKey(uint32(keychain.KeyFamilyMultiSig)),
				0, 123,
			},
		},
		{
			name: "mainnet watchtower family",
			keyDesc: keychain.KeyDescriptor{
				PubKey: privKey.PubKey(),
				KeyLocator: keychain.KeyLocator{
					Family: keychain.KeyFamilyTowerSession,
					Index:  456,
				},
			},
			coinType:     chaincfg.MainNetParams.HDCoinType,
			expectedPath: "m/1017'/0'/8'/0/456",
			expectedBip32Path: []uint32{
				hardenedKey(keychain.BIP0043Purpose),
				hardenedKey(chaincfg.MainNetParams.HDCoinType),
				hardenedKey(
					uint32(keychain.KeyFamilyTowerSession),
				),
				0, 456,
			},
		},
	}

	for _, tc := range testCases {

		t.Run(tc.name, func(tt *testing.T) {
			d, trD, path := Bip32DerivationFromKeyDesc(
				tc.keyDesc, tc.coinType,
			)
			require.NoError(tt, err)

			require.Equal(tt, tc.expectedPath, path)
			require.Equal(tt, tc.expectedBip32Path, d.Bip32Path)
			require.Equal(tt, tc.expectedBip32Path, trD.Bip32Path)

			serializedKey := tc.keyDesc.PubKey.SerializeCompressed()
			require.Equal(tt, serializedKey, d.PubKey)
			require.Equal(tt, serializedKey[1:], trD.XOnlyPubKey)
		})
	}
}

// TestBip32DerivationFromAddress tests that we can correctly extract a BIP32
// derivation path from an address.
func TestBip32DerivationFromAddress(t *testing.T) {
	testCases := []struct {
		name              string
		addrType          lnwallet.AddressType
		expectedAddr      string
		expectedPath      string
		expectedBip32Path []uint32
		expectedPubKey    string
	}{
		{
			name:         "p2wkh",
			addrType:     lnwallet.WitnessPubKey,
			expectedAddr: firstAddress,
			expectedPath: "m/84'/0'/0'/0/0",
			expectedBip32Path: []uint32{
				hardenedKey(waddrmgr.KeyScopeBIP0084.Purpose),
				hardenedKey(0), hardenedKey(0), 0, 0,
			},
			expectedPubKey: firstAddressPubKey,
		},
		{
			name:         "p2tr",
			addrType:     lnwallet.TaprootPubkey,
			expectedAddr: firstAddressTaproot,
			expectedPath: "m/86'/0'/0'/0/0",
			expectedBip32Path: []uint32{
				hardenedKey(waddrmgr.KeyScopeBIP0086.Purpose),
				hardenedKey(0), hardenedKey(0), 0, 0,
			},
			expectedPubKey: firstAddressTaprootPubKey,
		},
	}

	w, _ := newTestWallet(t, netParams, seedBytes)
	for _, tc := range testCases {

		addr, err := w.NewAddress(
			tc.addrType, false, lnwallet.DefaultAccountName,
		)
		require.NoError(t, err)

		require.Equal(t, tc.expectedAddr, addr.String())

		addrInfo, err := w.AddressInfo(addr)
		require.NoError(t, err)

		d, trD, path, err := Bip32DerivationFromAddress(addrInfo)
		require.NoError(t, err)

		require.Equal(t, tc.expectedPath, path)
		require.Equal(t, tc.expectedBip32Path, d.Bip32Path)
		require.Equal(t, tc.expectedBip32Path, trD.Bip32Path)
	}
}

// TestBip32DerivationFromAddressBIP174Vector checks the fingerprint the
// returned records hand to the PSBT codec against the BIP-0174 updater test
// vector, so the expected serialized bytes come from the specification.
func TestBip32DerivationFromAddressBIP174Vector(t *testing.T) {
	t.Parallel()

	// BIP-0174 derives its test keys from this master key. Its updater
	// vector records the key at m/0'/0'/0' with the value below: the master
	// key fingerprint followed by three little-endian path elements.
	const (
		vectorMasterKey = "tprv8ZgxMBicQKsPd9TeAdPADNnSyH9SSUUbTVeFsz" +
			"DE23Ki6TBB5nCefAdHkK8Fm3qMQR6sHwA56zqRmKmxnHk37JkiFz" +
			"vncDqoKmPWubu7hDF"
		vectorRecord = "d90c6a4f000000800000008000000080"
	)
	vectorPath := []uint32{hardenedKey(0), hardenedKey(0), hardenedKey(0)}

	masterKey, err := hdkeychain.NewKeyFromString(vectorMasterKey)
	require.NoError(t, err)
	masterPub, err := masterKey.ECPubKey()
	require.NoError(t, err)

	// The wallet reports a root's fingerprint as the big-endian integer of
	// the first four HASH160 bytes of its public key.
	fp := wallet.MasterFingerprint(binary.BigEndian.Uint32(
		address.Hash160(masterPub.SerializeCompressed()),
	))
	d, trD, _, err := Bip32DerivationFromAddress(&wallet.AddressInfo{
		PubKey: masterPub,
		Derivation: &wallet.AddressDerivation{
			KeyScope:             waddrmgr.KeyScopeBIP0084,
			MasterKeyFingerprint: &fp,
		},
	})
	require.NoError(t, err)

	// The BIP-0174 record must serialize to the vector's bytes.
	record := psbt.SerializeBIP32Derivation(
		d.MasterKeyFingerprint, vectorPath,
	)
	require.Equal(t, vectorRecord, hex.EncodeToString(record))

	// The BIP-0371 record holds the same bytes after its leaf hash count.
	trD.Bip32Path = vectorPath
	trRecord, err := psbt.SerializeTaprootBip32Derivation(trD)
	require.NoError(t, err)
	require.Equal(t, "00"+vectorRecord, hex.EncodeToString(trRecord))
}

// TestPopulateMissingInputDerivationsFingerprintWireOrder verifies that the
// derivation records attached to wallet-owned inputs serialize the wallet's
// master key fingerprint in BIP-0032 byte order. The serialized packet is
// inspected directly, since the PSBT codec undoes a reversed fingerprint when
// it parses the packet again.
//
// The helper is called directly because FinalizePsbt removes the records from
// every input it finalizes.
func TestPopulateMissingInputDerivationsFingerprintWireOrder(t *testing.T) {
	t.Parallel()

	w, _ := newTestWallet(t, netParams, seedBytes)

	// BIP-0032 defines the fingerprint as the first four HASH160 bytes of
	// the master public key.
	masterKey, err := hdkeychain.NewMaster(seedBytes, netParams)
	require.NoError(t, err)
	masterPub, err := masterKey.ECPubKey()
	require.NoError(t, err)
	fingerprint := address.Hash160(masterPub.SerializeCompressed())[:4]

	packet := &psbt.Packet{UnsignedTx: wire.NewMsgTx(2)}
	addInput := func(addrType lnwallet.AddressType) *btcec.PublicKey {
		addr, err := w.NewAddress(
			addrType, false, lnwallet.DefaultAccountName,
		)
		require.NoError(t, err)
		pkScript, err := txscript.PayToAddrScript(addr)
		require.NoError(t, err)
		addrInfo, err := w.AddressInfo(addr)
		require.NoError(t, err)

		idx := uint32(len(packet.Inputs))
		packet.UnsignedTx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: wire.OutPoint{Index: idx},
		})
		packet.Inputs = append(packet.Inputs, psbt.PInput{
			WitnessUtxo: wire.NewTxOut(testValue, pkScript),
		})

		return addrInfo.PubKey
	}
	p2wkhKey := addInput(lnwallet.WitnessPubKey)
	p2trKey := addInput(lnwallet.TaprootPubkey)

	w.populateMissingInputDerivations(packet)

	var buf bytes.Buffer
	require.NoError(t, packet.Serialize(&buf))

	// Both records are a key holding the type and public key, followed by
	// a value that starts with the fingerprint. The BIP-0371 value has the
	// number of leaf hashes in front of it, zero for a key spend.
	p2wkhRecord := slices.Concat(
		[]byte{34, byte(psbt.Bip32DerivationInputType)},
		p2wkhKey.SerializeCompressed(),
		[]byte{24}, fingerprint,
	)
	p2trRecord := slices.Concat(
		[]byte{33, byte(psbt.TaprootBip32DerivationInputType)},
		schnorr.SerializePubKey(p2trKey),
		[]byte{25, 0}, fingerprint,
	)
	require.Contains(t, hex.EncodeToString(buf.Bytes()),
		hex.EncodeToString(p2wkhRecord))
	require.Contains(t, hex.EncodeToString(buf.Bytes()),
		hex.EncodeToString(p2trRecord))
}

// assertFinalizedPsbtCleanAndValid verifies that packet is complete, has no
// leftover non-final signing fields in memory, survives a PSBT serialize and
// parse round-trip without duplicate keys, extracts a valid transaction, and
// passes script execution on every input.
func assertFinalizedPsbtCleanAndValid(t *testing.T, packet *psbt.Packet,
	prevOuts map[wire.OutPoint]*wire.TxOut) {

	t.Helper()

	require.True(t, packet.IsComplete())
	for idx := range packet.Inputs {
		in := &packet.Inputs[idx]
		require.Empty(t, in.PartialSigs)
		require.Nil(t, in.TaprootKeySpendSig)
		require.Empty(t, in.TaprootScriptSpendSig)
		require.Empty(t, in.Bip32Derivation)
		require.Empty(t, in.TaprootBip32Derivation)
	}

	var buf bytes.Buffer
	require.NoError(t, packet.Serialize(&buf))

	reparsed, err := psbt.NewFromRawBytes(
		bytes.NewReader(buf.Bytes()), false,
	)
	require.NoError(t, err)
	require.True(t, reparsed.IsComplete())

	finalTx, err := psbt.Extract(reparsed)
	require.NoError(t, err)

	prevOutFetcher := txscript.NewMultiPrevOutFetcher(prevOuts)
	sigHashes := txscript.NewTxSigHashes(finalTx, prevOutFetcher)
	for idx, txIn := range finalTx.TxIn {
		prevOut, ok := prevOuts[txIn.PreviousOutPoint]
		require.True(t, ok, "missing prevOut for input %d", idx)

		vm, err := txscript.NewEngine(
			prevOut.PkScript, finalTx, idx,
			txscript.StandardVerifyFlags, nil, sigHashes,
			prevOut.Value, prevOutFetcher,
		)
		require.NoError(t, err)
		require.NoError(t, vm.Execute())
	}
}

// assertPsbtRoundTrip verifies that packet serializes and re-parses cleanly
// without ErrDuplicateKey or format errors.
func assertPsbtRoundTrip(t *testing.T, packet *psbt.Packet) {
	t.Helper()

	var buf bytes.Buffer
	require.NoError(t, packet.Serialize(&buf))

	_, err := psbt.NewFromRawBytes(bytes.NewReader(buf.Bytes()), false)
	require.NoError(t, err)
}

// multisigTestFixture holds a 2-of-2 P2WSH multisig PSBT and its signing keys.
type multisigTestFixture struct {
	packet          *psbt.Packet
	prevOuts        map[wire.OutPoint]*wire.TxOut
	walletPrivKey   *btcec.PrivateKey
	externalPrivKey *btcec.PrivateKey
	witnessScript   []byte
	fundingAmount   int64
}

// new2of2MultisigFixture builds a 2-of-2 P2WSH multisig PSBT spending a
// non-wallet funding output, optionally pre-signing with the external cosigner.
func new2of2MultisigFixture(t *testing.T, w *BtcWallet,
	derivations func(walletPub, extPub *btcec.PublicKey,
		walletPath []uint32) []*psbt.Bip32Derivation,
	sighashType txscript.SigHashType,
	addExternalSig bool) *multisigTestFixture {

	t.Helper()

	// Derive a key from the wallet (simulates lnd's cosigner key).
	walletKeyPath := []uint32{
		hardenedKey(keychain.BIP0043Purpose),
		hardenedKey(netParams.HDCoinType),
		hardenedKey(uint32(keychain.KeyFamilyMultiSig)),
		0, 0,
	}
	walletPrivKey, err := derivePrivKeyByBIP32PathForTest(
		w, walletKeyPath,
	)
	require.NoError(t, err)
	walletPub := walletPrivKey.PubKey()

	// Generate an external cosigner key (not in lnd's wallet).
	externalPrivKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	externalPub := externalPrivKey.PubKey()

	// Build a 2-of-2 multisig witness script.
	addr1, err := address.NewAddressPubKey(
		walletPub.SerializeCompressed(), netParams,
	)
	require.NoError(t, err)
	addr2, err := address.NewAddressPubKey(
		externalPub.SerializeCompressed(), netParams,
	)
	require.NoError(t, err)

	witnessScript, err := txscript.MultiSigScript(
		[]*address.AddressPubKey{addr1, addr2}, 2,
	)
	require.NoError(t, err)

	// Create the P2WSH output.
	witnessScriptHash := sha256.Sum256(witnessScript)
	p2wshAddr, err := address.NewAddressWitnessScriptHash(
		witnessScriptHash[:], netParams,
	)
	require.NoError(t, err)
	p2wshPkScript, err := txscript.PayToAddrScript(p2wshAddr)
	require.NoError(t, err)

	// Create a funding tx and a spend tx.
	const fundingAmount int64 = 1_000_000
	fundingTx := wire.NewMsgTx(2)
	fundingTx.AddTxIn(&wire.TxIn{})
	fundingTx.AddTxOut(&wire.TxOut{
		Value:    fundingAmount,
		PkScript: p2wshPkScript,
	})

	outPoint := wire.OutPoint{
		Hash:  fundingTx.TxHash(),
		Index: 0,
	}
	spendTx := wire.NewMsgTx(2)
	spendTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: outPoint,
	})
	spendTx.AddTxOut(&wire.TxOut{
		Value:    fundingAmount - 1000,
		PkScript: p2wshPkScript,
	})

	// Wrap in a PSBT and populate the input.
	packet, err := psbt.NewFromUnsignedTx(spendTx)
	require.NoError(t, err)

	packet.Inputs[0].WitnessUtxo = fundingTx.TxOut[0]
	packet.Inputs[0].WitnessScript = witnessScript
	packet.Inputs[0].SighashType = sighashType
	packet.Inputs[0].Bip32Derivation = derivations(
		walletPub, externalPub, walletKeyPath,
	)

	if addExternalSig {
		extHashType := sighashType
		if extHashType == txscript.SigHashDefault {
			extHashType = txscript.SigHashAll
		}
		prevOutFetcher := txscript.NewCannedPrevOutputFetcher(
			p2wshPkScript, fundingAmount,
		)
		sigHashes := txscript.NewTxSigHashes(spendTx, prevOutFetcher)
		externalSig, err := txscript.RawTxInWitnessSignature(
			spendTx, sigHashes, 0, fundingAmount,
			witnessScript, extHashType, externalPrivKey,
		)
		require.NoError(t, err)

		packet.Inputs[0].PartialSigs = []*psbt.PartialSig{{
			PubKey:    externalPub.SerializeCompressed(),
			Signature: externalSig,
		}}
	}

	prevOuts := map[wire.OutPoint]*wire.TxOut{
		outPoint: fundingTx.TxOut[0],
	}

	return &multisigTestFixture{
		packet:          packet,
		prevOuts:        prevOuts,
		walletPrivKey:   walletPrivKey,
		externalPrivKey: externalPrivKey,
		witnessScript:   witnessScript,
		fundingAmount:   fundingAmount,
	}
}

// TestFinalize2of2Multisig tests that FinalizePsbt correctly handles a 2-of-2
// P2WSH multisig PSBT that already carries the external cosigner's partial
// signature, including multi-entry Bip32Derivation where an external cosigner
// appears at index 0 and omitted SighashType (SigHashDefault).
func TestFinalize2of2Multisig(t *testing.T) {
	w, _ := newTestWallet(t, netParams, seedBytes)

	testCases := []struct {
		name        string
		sighashType txscript.SigHashType
		derivations func(walletPub, extPub *btcec.PublicKey,
			walletPath []uint32) []*psbt.Bip32Derivation
	}{
		{
			name:        "single wallet Bip32Derivation",
			sighashType: txscript.SigHashAll,
			derivations: func(walletPub, _ *btcec.PublicKey,
				walletPath []uint32) []*psbt.Bip32Derivation {

				wPub := walletPub.SerializeCompressed()

				return []*psbt.Bip32Derivation{{
					PubKey:    wPub,
					Bip32Path: walletPath,
				}}
			},
		},
		{
			name:        "external BIP48 cosigner at index 0",
			sighashType: txscript.SigHashAll,
			derivations: func(walletPub, extPub *btcec.PublicKey,
				walletPath []uint32) []*psbt.Bip32Derivation {

				// Place an external cosigner with a 6-element
				// BIP-48 path at index 0 before our key.
				wPub := walletPub.SerializeCompressed()
				ePub := extPub.SerializeCompressed()

				return []*psbt.Bip32Derivation{
					{
						PubKey: ePub,
						Bip32Path: []uint32{
							hardenedKey(48),
							hardenedKey(0),
							hardenedKey(0),
							hardenedKey(2),
							0, 0,
						},
					},
					{
						PubKey:    wPub,
						Bip32Path: walletPath,
					},
				}
			},
		},
		{
			name:        "external BIP84 cosigner at index 0",
			sighashType: txscript.SigHashAll,
			derivations: func(walletPub, extPub *btcec.PublicKey,
				walletPath []uint32) []*psbt.Bip32Derivation {

				// Place an external cosigner whose path is
				// derivable by our wallet but produces a
				// different pubkey at index 0.
				wPub := walletPub.SerializeCompressed()
				ePub := extPub.SerializeCompressed()

				return []*psbt.Bip32Derivation{
					{
						PubKey: ePub,
						Bip32Path: []uint32{
							hardenedKey(84),
							hardenedKey(0),
							hardenedKey(0),
							0, 0,
						},
					},
					{
						PubKey:    wPub,
						Bip32Path: walletPath,
					},
				}
			},
		},
		{
			name:        "omitted SighashType defaults",
			sighashType: txscript.SigHashDefault,
			derivations: func(walletPub, extPub *btcec.PublicKey,
				walletPath []uint32) []*psbt.Bip32Derivation {

				wPub := walletPub.SerializeCompressed()
				ePub := extPub.SerializeCompressed()

				return []*psbt.Bip32Derivation{
					{
						PubKey: ePub,
						Bip32Path: []uint32{
							hardenedKey(48),
							hardenedKey(0),
							hardenedKey(0),
							hardenedKey(2),
							0, 0,
						},
					},
					{
						PubKey:    wPub,
						Bip32Path: walletPath,
					},
				}
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			f := new2of2MultisigFixture(
				t, w, tc.derivations, tc.sighashType, true,
			)

			err := w.FinalizePsbt(
				f.packet, lnwallet.DefaultAccountName,
			)
			require.NoError(t, err)

			assertFinalizedPsbtCleanAndValid(
				t, f.packet, f.prevOuts,
			)
		})
	}
}

// TestSignAndFinalizePsbtIdempotency verifies that calling SignPsbt twice and
// then FinalizePsbt produces zero duplicate signatures, serializes and parses
// cleanly under BIP-174, and yields valid witnesses across 2-of-2 P2WSH
// multisig, P2WPKH, NP2WPKH, P2TR key spend, and P2TR script spend inputs.
func TestSignAndFinalizePsbtIdempotency(t *testing.T) {
	w, _ := newTestWallet(t, netParams, seedBytes)

	// Helper that builds a single-input unsigned spend PSBT.
	buildSpend := func(t *testing.T, txOut *wire.TxOut) (
		*psbt.Packet, map[wire.OutPoint]*wire.TxOut) {

		t.Helper()
		refTx := wire.NewMsgTx(2)
		refTx.AddTxIn(&wire.TxIn{})
		refTx.AddTxOut(txOut)

		outPoint := wire.OutPoint{Hash: refTx.TxHash(), Index: 0}
		spendTx := wire.NewMsgTx(2)
		spendTx.AddTxIn(&wire.TxIn{PreviousOutPoint: outPoint})
		spendTx.AddTxOut(&wire.TxOut{
			Value:    txOut.Value - 1000,
			PkScript: txOut.PkScript,
		})

		packet, err := psbt.NewFromUnsignedTx(spendTx)
		require.NoError(t, err)
		packet.Inputs[0].WitnessUtxo = txOut

		return packet, map[wire.OutPoint]*wire.TxOut{outPoint: txOut}
	}

	runIdempotencyCheck := func(t *testing.T, packet *psbt.Packet,
		prevOuts map[wire.OutPoint]*wire.TxOut) {

		t.Helper()

		// First SignPsbt signs input 0.
		signed, err := w.SignPsbt(packet)
		require.NoError(t, err)
		require.Equal(t, []uint32{0}, signed)
		assertPsbtRoundTrip(t, packet)

		// Second SignPsbt must be a no-op with no duplicate sigs.
		signed, err = w.SignPsbt(packet)
		require.NoError(t, err)
		require.Empty(t, signed)
		assertPsbtRoundTrip(t, packet)

		// FinalizePsbt must finalize cleanly without duplicate sigs.
		err = w.FinalizePsbt(packet, lnwallet.DefaultAccountName)
		require.NoError(t, err)
		assertFinalizedPsbtCleanAndValid(t, packet, prevOuts)
	}

	t.Run("2-of-2 P2WSH multisig", func(t *testing.T) {
		f := new2of2MultisigFixture(
			t, w,
			func(walletPub, extPub *btcec.PublicKey,
				walletPath []uint32) []*psbt.Bip32Derivation {

				wPub := walletPub.SerializeCompressed()
				ePub := extPub.SerializeCompressed()

				return []*psbt.Bip32Derivation{
					{
						PubKey: ePub,
						Bip32Path: []uint32{
							hardenedKey(48),
							hardenedKey(0),
							hardenedKey(0),
							hardenedKey(2),
							0, 0,
						},
					},
					{
						PubKey:    wPub,
						Bip32Path: walletPath,
					},
				}
			},
			txscript.SigHashAll, true,
		)
		runIdempotencyCheck(t, f.packet, f.prevOuts)
	})

	t.Run("P2WPKH with omitted SighashType", func(t *testing.T) {
		keyPath := plainP2WKH.keyPath()
		privKey, err := derivePrivKeyByBIP32PathForTest(w, keyPath)
		require.NoError(t, err)

		txOut, _ := plainP2WKH.output(t, privKey)
		packet, prevOuts := buildSpend(t, txOut)
		packet.Inputs[0].Bip32Derivation = []*psbt.Bip32Derivation{{
			PubKey:    privKey.PubKey().SerializeCompressed(),
			Bip32Path: keyPath,
		}}

		runIdempotencyCheck(t, packet, prevOuts)
	})

	t.Run("NP2WPKH", func(t *testing.T) {
		keyPath := nestedP2WKH.keyPath()
		privKey, err := derivePrivKeyByBIP32PathForTest(w, keyPath)
		require.NoError(t, err)

		txOut, _ := nestedP2WKH.output(t, privKey)
		packet, prevOuts := buildSpend(t, txOut)
		packet.Inputs[0].SighashType = txscript.SigHashAll
		packet.Inputs[0].Bip32Derivation = []*psbt.Bip32Derivation{{
			PubKey:    privKey.PubKey().SerializeCompressed(),
			Bip32Path: keyPath,
		}}
		nestedP2WKH.decorateInput(t, privKey, &packet.Inputs[0])

		runIdempotencyCheck(t, packet, prevOuts)
	})

	t.Run("P2TR key spend", func(t *testing.T) {
		keyPath := []uint32{
			hardenedKey(waddrmgr.KeyScopeBIP0086.Purpose),
			hardenedKey(0),
			hardenedKey(0),
			0, 0,
		}
		privKey, err := derivePrivKeyByBIP32PathForTest(w, keyPath)
		require.NoError(t, err)

		taprootKey := txscript.ComputeTaprootKeyNoScript(
			privKey.PubKey(),
		)
		pkScript, err := txscript.PayToTaprootScript(taprootKey)
		require.NoError(t, err)

		txOut := &wire.TxOut{Value: testValue, PkScript: pkScript}
		packet, prevOuts := buildSpend(t, txOut)
		pubBytes := privKey.PubKey().SerializeCompressed()
		packet.Inputs[0].SighashType = txscript.SigHashDefault
		packet.Inputs[0].Bip32Derivation = []*psbt.Bip32Derivation{{
			PubKey:    pubBytes,
			Bip32Path: keyPath,
		}}
		trDeriv := &psbt.TaprootBip32Derivation{
			XOnlyPubKey: pubBytes[1:],
			Bip32Path:   keyPath,
		}
		packet.Inputs[0].TaprootBip32Derivation =
			[]*psbt.TaprootBip32Derivation{trDeriv}

		runIdempotencyCheck(t, packet, prevOuts)
	})

	t.Run("P2TR script spend", func(t *testing.T) {
		keyPath := []uint32{
			hardenedKey(keychain.BIP0043Purpose),
			hardenedKey(netParams.HDCoinType),
			hardenedKey(uint32(keychain.KeyFamilyMultiSig)),
			0, 1,
		}
		privKey, err := derivePrivKeyByBIP32PathForTest(w, keyPath)
		require.NoError(t, err)

		xOnlyPub := schnorr.SerializePubKey(privKey.PubKey())
		leafScriptBytes, err := txscript.NewScriptBuilder().
			AddData(xOnlyPub).
			AddOp(txscript.OP_CHECKSIG).
			Script()
		require.NoError(t, err)

		leaf := txscript.NewBaseTapLeaf(leafScriptBytes)
		tapTree := txscript.AssembleTaprootScriptTree(leaf)
		rootHash := tapTree.RootNode.TapHash()
		internalKey := &input.TaprootNUMSKey
		taprootKey := txscript.ComputeTaprootOutputKey(
			internalKey, rootHash[:],
		)
		pkScript, err := txscript.PayToTaprootScript(taprootKey)
		require.NoError(t, err)

		ctrlBlock := tapTree.LeafMerkleProofs[0].ToControlBlock(
			internalKey,
		)
		ctrlBlockBytes, err := ctrlBlock.ToBytes()
		require.NoError(t, err)

		leafHash := leaf.TapHash()
		txOut := &wire.TxOut{Value: testValue, PkScript: pkScript}
		packet, prevOuts := buildSpend(t, txOut)
		packet.Inputs[0].SighashType = txscript.SigHashDefault
		packet.Inputs[0].Bip32Derivation = []*psbt.Bip32Derivation{{
			PubKey:    privKey.PubKey().SerializeCompressed(),
			Bip32Path: keyPath,
		}}
		trDeriv := &psbt.TaprootBip32Derivation{
			XOnlyPubKey: xOnlyPub,
			Bip32Path:   keyPath,
			LeafHashes:  [][]byte{leafHash[:]},
		}
		packet.Inputs[0].TaprootBip32Derivation =
			[]*psbt.TaprootBip32Derivation{trDeriv}
		trLeaf := &psbt.TaprootTapLeafScript{
			ControlBlock: ctrlBlockBytes,
			Script:       leaf.Script,
			LeafVersion:  leaf.LeafVersion,
		}
		packet.Inputs[0].TaprootLeafScript =
			[]*psbt.TaprootTapLeafScript{trLeaf}

		runIdempotencyCheck(t, packet, prevOuts)
	})
}

// TestFinalizePsbtWalletOwnedInput verifies FundPsbt -> FinalizePsbt and
// FundPsbt -> SignPsbt -> FinalizePsbt flows on wallet-owned UTXOs (P2WPKH,
// NP2WPKH, and P2TR) produce clean, BIP-174-compliant PSBTs with valid
// witnesses and no leftover partial signatures.
func TestFinalizePsbtWalletOwnedInput(t *testing.T) {
	w, miner := newTestWallet(t, netParams, seedBytes)

	// A confirmed UTXO can be visible during initial sync. Wait for
	// the wallet to accept funding requests before exercising FundPsbt.
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	require.NoError(t, w.WaitForSync(ctx))

	addrTypes := []struct {
		name     string
		addrType lnwallet.AddressType
	}{
		{name: "P2WPKH", addrType: lnwallet.WitnessPubKey},
		{name: "NP2WPKH", addrType: lnwallet.NestedWitnessPubKey},
		{name: "P2TR", addrType: lnwallet.TaprootPubkey},
	}

	destAddr, err := w.NewAddress(
		lnwallet.WitnessPubKey, false, lnwallet.DefaultAccountName,
	)
	require.NoError(t, err)
	destPkScript, err := txscript.PayToAddrScript(destAddr)
	require.NoError(t, err)

	for _, tc := range addrTypes {
		t.Run(tc.name, func(t *testing.T) {
			// Fund a fresh wallet address of this type.
			addr, err := w.NewAddress(
				tc.addrType, false, lnwallet.DefaultAccountName,
			)
			require.NoError(t, err)
			pkScript, err := txscript.PayToAddrScript(addr)
			require.NoError(t, err)

			txHash, err := miner.SendOutputs([]*wire.TxOut{{
				Value:    btcutil.SatoshiPerBitcoin,
				PkScript: pkScript,
			}}, 1)
			require.NoError(t, err)

			_, err = miner.Client.Generate(1)
			require.NoError(t, err)

			var fundedUtxo *lnwallet.Utxo
			require.Eventually(t, func() bool {
				utxos, err := w.ListUnspentWitness(
					1, math.MaxInt32,
					lnwallet.DefaultAccountName,
				)
				if err != nil {
					return false
				}
				for _, u := range utxos {
					if u.OutPoint.Hash == *txHash {
						fundedUtxo = u

						return true
					}
				}

				return false
			}, time.Minute, 50*time.Millisecond)

			fundPacket := func(t *testing.T) (*psbt.Packet,
				map[wire.OutPoint]*wire.TxOut) {

				t.Helper()
				tx := wire.NewMsgTx(2)
				tx.AddTxIn(&wire.TxIn{
					PreviousOutPoint: fundedUtxo.OutPoint,
				})
				tx.AddTxOut(&wire.TxOut{
					Value:    int64(fundedUtxo.Value) / 2,
					PkScript: destPkScript,
				})

				packet, err := psbt.NewFromUnsignedTx(tx)
				require.NoError(t, err)

				// FundPsbt is rejected while the wallet is
				// syncing, which it briefly is after the new
				// block, so wait for it to settle first.
				waitForWalletSynced(t, w)

				_, err = w.FundPsbt(
					packet, 1, chainfee.FeePerKwFloor,
					lnwallet.DefaultAccountName, nil,
					wallet.CoinSelectionLargest, nil,
				)
				require.NoError(t, err)

				fundedTxOut := &wire.TxOut{
					Value:    int64(fundedUtxo.Value),
					PkScript: fundedUtxo.PkScript,
				}
				prevOuts := map[wire.OutPoint]*wire.TxOut{
					fundedUtxo.OutPoint: fundedTxOut,
				}

				return packet, prevOuts
			}

			// 1. Direct FundPsbt -> FinalizePsbt.
			packet1, prevOuts1 := fundPacket(t)
			err = w.FinalizePsbt(
				packet1, lnwallet.DefaultAccountName,
			)
			require.NoError(t, err)
			assertFinalizedPsbtCleanAndValid(t, packet1, prevOuts1)

			// 2. FundPsbt -> SignPsbt -> FinalizePsbt.
			packet2, prevOuts2 := fundPacket(t)
			signed, err := w.SignPsbt(packet2)
			require.NoError(t, err)
			require.Equal(t, []uint32{0}, signed)

			err = w.FinalizePsbt(
				packet2, lnwallet.DefaultAccountName,
			)
			require.NoError(t, err)
			assertFinalizedPsbtCleanAndValid(t, packet2, prevOuts2)
		})
	}
}

// TestFinalizePsbtWatchOnlyAccount verifies that FinalizePsbt refuses to sign
// with wallet keys when invoked for a watch-only account (either an imported
// xpub account or the default imported account), while still finalizing PSBTs
// that already carry all required signatures.
func TestFinalizePsbtWatchOnlyAccount(t *testing.T) {
	w, _ := newTestWallet(t, netParams, seedBytes)

	// Derive a fresh external xpub and import it as a watch-only account.
	extSeed := bytes.Repeat([]byte{0x42}, 32)
	masterKey, err := hdkeychain.NewMaster(extSeed, netParams)
	require.NoError(t, err)
	purposeKey, err := masterKey.Derive(
		hardenedKey(waddrmgr.KeyScopeBIP0084.Purpose),
	)
	require.NoError(t, err)
	coinKey, err := purposeKey.Derive(hardenedKey(netParams.HDCoinType))
	require.NoError(t, err)
	acctPrivKey, err := coinKey.Derive(hardenedKey(0))
	require.NoError(t, err)
	acctPubKey, err := acctPrivKey.Neuter()
	require.NoError(t, err)

	const watchOnlyAccountName = "watch_only_test"
	addrType := waddrmgr.WitnessPubKey
	props, _, _, err := w.ImportAccount(
		watchOnlyAccountName, acctPubKey, 0xdeadbeef, &addrType, false,
	)
	require.NoError(t, err)
	require.True(t, props.IsWatchOnly)

	accounts := []string{
		watchOnlyAccountName,
		waddrmgr.ImportedAddrAccountName,
	}

	singleWalletDeriv := func(walletPub, _ *btcec.PublicKey,
		walletPath []uint32) []*psbt.Bip32Derivation {

		return []*psbt.Bip32Derivation{{
			PubKey:    walletPub.SerializeCompressed(),
			Bip32Path: walletPath,
		}}
	}

	for _, accountName := range accounts {
		t.Run(accountName, func(t *testing.T) {
			// 1. Missing wallet signature: FinalizePsbt must NOT
			// sign with wallet keys for a watch-only account.
			f1 := new2of2MultisigFixture(
				t, w, singleWalletDeriv,
				txscript.SigHashAll, true,
			)
			err := w.FinalizePsbt(f1.packet, accountName)
			require.Error(t, err)
			require.Len(t, f1.packet.Inputs[0].PartialSigs, 1)

			// 2. Both signatures already present: FinalizePsbt
			// still finalizes cleanly without signing.
			f2 := new2of2MultisigFixture(
				t, w, singleWalletDeriv,
				txscript.SigHashAll, true,
			)
			signed, err := w.SignPsbt(f2.packet)
			require.NoError(t, err)
			require.Equal(t, []uint32{0}, signed)

			err = w.FinalizePsbt(f2.packet, accountName)
			require.NoError(t, err)
			assertFinalizedPsbtCleanAndValid(
				t, f2.packet, f2.prevOuts,
			)
		})
	}
}

// TestFinalizePsbtSurfacesSigningError verifies that a BIP32 signing error on
// one input does not abort signing of subsequent inputs and is surfaced in the
// returned error when FinalizePsbt fails.
func TestFinalizePsbtSurfacesSigningError(t *testing.T) {
	w, _ := newTestWallet(t, netParams, seedBytes)

	// Input 0: P2TR input with wallet Bip32Derivation but missing
	// TaprootBip32Derivation, which causes validateSigningMethod to error.
	p2trPath := []uint32{
		hardenedKey(waddrmgr.KeyScopeBIP0086.Purpose),
		hardenedKey(0),
		hardenedKey(0),
		0, 0,
	}
	p2trPrivKey, err := derivePrivKeyByBIP32PathForTest(w, p2trPath)
	require.NoError(t, err)
	p2trOutKey := txscript.ComputeTaprootKeyNoScript(p2trPrivKey.PubKey())
	p2trPkScript, err := txscript.PayToTaprootScript(p2trOutKey)
	require.NoError(t, err)

	// Input 1: 2-of-2 P2WSH multisig input with external sig + wallet key.
	multisigPath := []uint32{
		hardenedKey(keychain.BIP0043Purpose),
		hardenedKey(netParams.HDCoinType),
		hardenedKey(uint32(keychain.KeyFamilyMultiSig)),
		0, 0,
	}
	multisigPrivKey, err := derivePrivKeyByBIP32PathForTest(
		w, multisigPath,
	)
	require.NoError(t, err)
	externalPrivKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	addr1, err := address.NewAddressPubKey(
		multisigPrivKey.PubKey().SerializeCompressed(), netParams,
	)
	require.NoError(t, err)
	addr2, err := address.NewAddressPubKey(
		externalPrivKey.PubKey().SerializeCompressed(), netParams,
	)
	require.NoError(t, err)
	witnessScript, err := txscript.MultiSigScript(
		[]*address.AddressPubKey{addr1, addr2}, 2,
	)
	require.NoError(t, err)

	wshHash := sha256.Sum256(witnessScript)
	p2wshAddr, err := address.NewAddressWitnessScriptHash(
		wshHash[:], netParams,
	)
	require.NoError(t, err)
	p2wshPkScript, err := txscript.PayToAddrScript(p2wshAddr)
	require.NoError(t, err)

	const amount int64 = 500_000
	refTx0 := wire.NewMsgTx(2)
	refTx0.AddTxIn(&wire.TxIn{})
	refTx0.AddTxOut(&wire.TxOut{Value: amount, PkScript: p2trPkScript})

	refTx1 := wire.NewMsgTx(2)
	refTx1.AddTxIn(&wire.TxIn{})
	refTx1.AddTxOut(&wire.TxOut{Value: amount, PkScript: p2wshPkScript})

	spendTx := wire.NewMsgTx(2)
	spendTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash:  refTx0.TxHash(),
			Index: 0,
		},
	})
	spendTx.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Hash:  refTx1.TxHash(),
			Index: 0,
		},
	})
	spendTx.AddTxOut(&wire.TxOut{
		Value:    amount*2 - 1000,
		PkScript: p2wshPkScript,
	})

	packet, err := psbt.NewFromUnsignedTx(spendTx)
	require.NoError(t, err)

	packet.Inputs[0].WitnessUtxo = refTx0.TxOut[0]
	packet.Inputs[0].Bip32Derivation = []*psbt.Bip32Derivation{{
		PubKey:    p2trPrivKey.PubKey().SerializeCompressed(),
		Bip32Path: p2trPath,
	}}

	packet.Inputs[1].WitnessUtxo = refTx1.TxOut[0]
	packet.Inputs[1].WitnessScript = witnessScript
	packet.Inputs[1].SighashType = txscript.SigHashAll
	packet.Inputs[1].Bip32Derivation = []*psbt.Bip32Derivation{{
		PubKey:    multisigPrivKey.PubKey().SerializeCompressed(),
		Bip32Path: multisigPath,
	}}

	prevOuts := map[wire.OutPoint]*wire.TxOut{
		spendTx.TxIn[0].PreviousOutPoint: refTx0.TxOut[0],
		spendTx.TxIn[1].PreviousOutPoint: refTx1.TxOut[0],
	}
	sigHashes := txscript.NewTxSigHashes(
		spendTx, txscript.NewMultiPrevOutFetcher(prevOuts),
	)
	extSig, err := txscript.RawTxInWitnessSignature(
		spendTx, sigHashes, 1, amount, witnessScript,
		txscript.SigHashAll, externalPrivKey,
	)
	require.NoError(t, err)
	packet.Inputs[1].PartialSigs = []*psbt.PartialSig{{
		PubKey:    externalPrivKey.PubKey().SerializeCompressed(),
		Signature: extSig,
	}}

	err = w.FinalizePsbt(packet, lnwallet.DefaultAccountName)
	require.Error(t, err)
	require.ErrorIs(t, err, wallet.ErrSigningKeyMismatch)
	require.Contains(t, err.Error(), "prior BIP32 signing error")

	// FinalizePsbt operates on a working copy so the caller's packet stays
	// untouched on failure; invoking signNonWalletInputs directly verifies
	// that input 1 still gets signed despite input 0's error.
	require.Len(t, packet.Inputs[1].PartialSigs, 1)
	err = w.signNonWalletInputs(packet)
	require.ErrorIs(t, err, wallet.ErrSigningKeyMismatch)
	require.Len(t, packet.Inputs[1].PartialSigs, 2)
}

// TestSignPsbtMultipleLocalOriginsSuccess verifies that SignPsbt signs every
// spendable local BIP32 derivation on a multi-origin SegWit v0 input without
// dropping subsequent local keys, remains idempotent on repeat calls, and
// finalizes cleanly.
func TestSignPsbtMultipleLocalOriginsSuccess(t *testing.T) {
	t.Parallel()

	// Arrange an unlocked wallet and a 2-of-2 P2WSH multisig input whose
	// two cosigner keys both belong to this wallet.
	w, _ := newTestWallet(t, netParams, seedBytes)

	keyPath1 := []uint32{
		hardenedKey(keychain.BIP0043Purpose),
		hardenedKey(netParams.HDCoinType),
		hardenedKey(uint32(keychain.KeyFamilyMultiSig)),
		0, 0,
	}
	keyPath2 := []uint32{
		hardenedKey(keychain.BIP0043Purpose),
		hardenedKey(netParams.HDCoinType),
		hardenedKey(uint32(keychain.KeyFamilyMultiSig)),
		0, 1,
	}

	privKey1, err := derivePrivKeyByBIP32PathForTest(w, keyPath1)
	require.NoError(t, err)
	privKey2, err := derivePrivKeyByBIP32PathForTest(w, keyPath2)
	require.NoError(t, err)

	pub1 := privKey1.PubKey().SerializeCompressed()
	pub2 := privKey2.PubKey().SerializeCompressed()
	addr1, err := address.NewAddressPubKey(pub1, netParams)
	require.NoError(t, err)
	addr2, err := address.NewAddressPubKey(pub2, netParams)
	require.NoError(t, err)

	witnessScript, err := txscript.MultiSigScript(
		[]*address.AddressPubKey{addr1, addr2}, 2,
	)
	require.NoError(t, err)

	wshHash := sha256.Sum256(witnessScript)
	p2wshAddr, err := address.NewAddressWitnessScriptHash(
		wshHash[:], netParams,
	)
	require.NoError(t, err)
	pkScript, err := txscript.PayToAddrScript(p2wshAddr)
	require.NoError(t, err)

	const amount = int64(1_000_000)
	fundingTx := wire.NewMsgTx(2)
	fundingTx.AddTxIn(&wire.TxIn{})
	fundingTx.AddTxOut(&wire.TxOut{
		Value:    amount,
		PkScript: pkScript,
	})

	outPoint := wire.OutPoint{Hash: fundingTx.TxHash(), Index: 0}
	spendTx := wire.NewMsgTx(2)
	spendTx.AddTxIn(&wire.TxIn{PreviousOutPoint: outPoint})
	spendTx.AddTxOut(&wire.TxOut{
		Value:    amount - 1_000,
		PkScript: pkScript,
	})

	packet, err := psbt.NewFromUnsignedTx(spendTx)
	require.NoError(t, err)

	packet.Inputs[0].WitnessUtxo = fundingTx.TxOut[0]
	packet.Inputs[0].WitnessScript = witnessScript
	packet.Inputs[0].SighashType = txscript.SigHashAll
	packet.Inputs[0].Bip32Derivation = []*psbt.Bip32Derivation{
		{PubKey: pub1, Bip32Path: keyPath1},
		{PubKey: pub2, Bip32Path: keyPath2},
	}

	prevOuts := map[wire.OutPoint]*wire.TxOut{
		outPoint: fundingTx.TxOut[0],
	}

	// Act by signing twice to verify all local origins sign on the first
	// call and no duplicate signatures are emitted on the second call.
	signed, err := w.SignPsbt(packet)

	// Assert both wallet keys produced partial signatures, the second call
	// is a no-op, and finalization yields a clean verified transaction.
	require.NoError(t, err)
	require.Equal(t, []uint32{0}, signed)
	require.Len(t, packet.Inputs[0].PartialSigs, 2)
	assertPsbtRoundTrip(t, packet)

	signedAgain, err := w.SignPsbt(packet)
	require.NoError(t, err)
	require.Empty(t, signedAgain)
	require.Len(t, packet.Inputs[0].PartialSigs, 2)

	err = w.FinalizePsbt(packet, lnwallet.DefaultAccountName)
	require.NoError(t, err)
	assertFinalizedPsbtCleanAndValid(t, packet, prevOuts)
}

// TestFinalizePsbtWatchOnlyAccountSuccess verifies that FinalizePsbt
// finalizes and verifies supplied signatures on a watch-only/imported account
// through the unlocked wallet for both WitnessUtxo and full-parent
// NonWitnessUtxo inputs.
func TestFinalizePsbtWatchOnlyAccountSuccess(t *testing.T) {
	t.Parallel()

	// Arrange an external P2WPKH spend signature and both BIP-174 UTXO
	// forms (compact WitnessUtxo and full parent NonWitnessUtxo).
	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	pubBytes := privKey.PubKey().SerializeCompressed()
	pkScript, err := txscript.NewScriptBuilder().
		AddOp(txscript.OP_0).
		AddData(address.Hash160(pubBytes)).
		Script()
	require.NoError(t, err)

	prevOut := &wire.TxOut{Value: 50_000, PkScript: pkScript}
	parentTx := &wire.MsgTx{
		Version: 2,
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: wire.OutPoint{
				Hash:  chainhash.Hash{0x01},
				Index: 0,
			},
		}},
		TxOut: []*wire.TxOut{prevOut},
	}

	tx := &wire.MsgTx{
		Version: 2,
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: wire.OutPoint{
				Hash:  parentTx.TxHash(),
				Index: 0,
			},
		}},
		TxOut: []*wire.TxOut{{Value: 40_000, PkScript: pkScript}},
	}

	sigHashes := txscript.NewTxSigHashes(
		tx, txscript.NewCannedPrevOutputFetcher(
			prevOut.PkScript, prevOut.Value,
		),
	)
	sig, err := txscript.RawTxInWitnessSignature(
		tx, sigHashes, 0, prevOut.Value, prevOut.PkScript,
		txscript.SigHashAll, privKey,
	)
	require.NoError(t, err)

	testCases := []struct {
		name           string
		witnessUtxo    *wire.TxOut
		nonWitnessUtxo *wire.MsgTx
	}{
		{
			name:        "witness utxo",
			witnessUtxo: prevOut,
		},
		{
			name:           "full parent non-witness utxo",
			nonWitnessUtxo: parentTx,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange an unlocked spendable wallet and a fresh
			// packet holding the supplied partial signature and
			// configured UTXO record.
			w, _ := newTestWallet(t, netParams, seedBytes)
			packet, err := psbt.NewFromUnsignedTx(tx.Copy())
			require.NoError(t, err)

			packet.Inputs[0].WitnessUtxo = tc.witnessUtxo
			packet.Inputs[0].NonWitnessUtxo = tc.nonWitnessUtxo
			packet.Inputs[0].PartialSigs = []*psbt.PartialSig{{
				PubKey:    pubBytes,
				Signature: sig,
			}}

			// Act by finalizing the already-signed PSBT through
			// the imported watch-only account path.
			err = w.FinalizePsbt(
				packet, waddrmgr.ImportedAddrAccountName,
			)

			// Assert finalization succeeds through btcwallet and
			// extracts the witness without a legacy scriptSig.
			require.NoError(t, err)
			require.True(t, packet.IsComplete())

			finalTx, err := psbt.Extract(packet)
			require.NoError(t, err)
			require.Empty(t, finalTx.TxIn[0].SignatureScript)
			require.Equal(
				t, wire.TxWitness{sig, pubBytes},
				finalTx.TxIn[0].Witness,
			)
		})
	}
}

// TestFinalizePsbtWatchOnlyAccountInvalidSigError verifies that FinalizePsbt
// on a watch-only/imported account delegates final-script verification to
// btcwallet, rejecting a structurally valid witness signature committed to the
// wrong output value while leaving the original packet unfinalized.
func TestFinalizePsbtWatchOnlyAccountInvalidSigError(t *testing.T) {
	t.Parallel()

	// Arrange an unlocked spendable wallet and a P2WPKH PSBT carrying a
	// structurally valid signature over a mismatched input amount.
	w, _ := newTestWallet(t, netParams, seedBytes)
	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	pubBytes := privKey.PubKey().SerializeCompressed()
	pkScript, err := txscript.NewScriptBuilder().
		AddOp(txscript.OP_0).
		AddData(address.Hash160(pubBytes)).
		Script()
	require.NoError(t, err)

	prevOut := &wire.TxOut{Value: 50_000, PkScript: pkScript}
	tx := &wire.MsgTx{
		Version: 2,
		TxIn: []*wire.TxIn{{
			PreviousOutPoint: wire.OutPoint{
				Hash:  chainhash.Hash{0x02},
				Index: 0,
			},
		}},
		TxOut: []*wire.TxOut{{Value: 40_000, PkScript: pkScript}},
	}

	wrongAmount := prevOut.Value - 1_000
	sigHashes := txscript.NewTxSigHashes(
		tx, txscript.NewCannedPrevOutputFetcher(
			prevOut.PkScript, wrongAmount,
		),
	)
	sig, err := txscript.RawTxInWitnessSignature(
		tx, sigHashes, 0, wrongAmount, prevOut.PkScript,
		txscript.SigHashAll, privKey,
	)
	require.NoError(t, err)

	packet, err := psbt.NewFromUnsignedTx(tx)
	require.NoError(t, err)

	packet.Inputs[0].WitnessUtxo = prevOut
	packet.Inputs[0].PartialSigs = []*psbt.PartialSig{{
		PubKey:    pubBytes,
		Signature: sig,
	}}

	// Act by attempting to finalize the watch-only account PSBT with the
	// mismatched signature.
	err = w.FinalizePsbt(packet, waddrmgr.ImportedAddrAccountName)

	// Assert btcwallet rejects the final script and leaves the caller's
	// packet unfinalized.
	require.ErrorIs(t, err, wallet.ErrInvalidFinalScript)
	require.False(t, packet.IsComplete())
	require.Nil(t, packet.Inputs[0].FinalScriptWitness)
}

// TestSignPsbtCombinedTweaks asserts that the PSBT signing path derives the
// same key as the direct signing path when an input carries both the
// revocation (double) tweak and the per-HTLC-index (single) tweak, whatever
// order the two appear in. Second-level HTLC signing for aux channels attaches
// both, and a remote signer receives them through the PSBT unknowns.
func TestSignPsbtCombinedTweaks(t *testing.T) {
	w, _ := newTestWallet(t, netParams, seedBytes)

	keyPath := singleKeyDoubleTweakedP2WSH.keyPath()
	privKey, err := derivePrivKeyByBIP32PathForTest(w, keyPath)
	require.NoError(t, err)

	singleTweak := sha256.Sum256([]byte("htlc index tweak"))

	// The key the signer is expected to derive: the double tweak first,
	// then the single tweak.
	tweakedPriv := input.TweakPrivKey(
		input.DeriveRevocationPrivKey(privKey, testCommitSecret),
		singleTweak[:],
	)
	tweakedPub := tweakedPriv.PubKey()

	singleUnknown := &psbt.Unknown{
		Key:   PsbtKeyTypeInputSignatureTweakSingle,
		Value: singleTweak[:],
	}
	doubleUnknown := &psbt.Unknown{
		Key:   PsbtKeyTypeInputSignatureTweakDouble,
		Value: testCommitSecret.Serialize(),
	}
	orders := map[string][]*psbt.Unknown{
		"single first": {singleUnknown, doubleUnknown},
		"double first": {doubleUnknown, singleUnknown},
	}

	// Both tweaks are collected regardless of their order.
	for name, unknowns := range orders {
		gotSingle, gotDouble := extractPsbtInputTweaks(&psbt.PInput{
			Unknowns: unknowns,
		})
		require.Equal(t, singleTweak[:], gotSingle, name)
		require.NotNil(t, gotDouble, name)
		require.Equal(
			t, testCommitSecret.Serialize(), gotDouble.Serialize(),
			name,
		)
	}

	// A lone tweak is still returned on its own.
	gotSingle, gotDouble := extractPsbtInputTweaks(&psbt.PInput{
		Unknowns: []*psbt.Unknown{singleUnknown},
	})
	require.Equal(t, singleTweak[:], gotSingle)
	require.Nil(t, gotDouble)

	gotSingle, gotDouble = extractPsbtInputTweaks(&psbt.PInput{
		Unknowns: []*psbt.Unknown{doubleUnknown},
	})
	require.Nil(t, gotSingle)
	require.NotNil(t, gotDouble)

	// buildSpend creates a PSBT that spends the given output.
	buildSpend := func(txOut *wire.TxOut) *psbt.Packet {
		refTx := wire.NewMsgTx(2)
		refTx.AddTxIn(&wire.TxIn{})
		refTx.AddTxOut(txOut)

		spendTx := wire.NewMsgTx(2)
		spendTx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: wire.OutPoint{
				Hash:  refTx.TxHash(),
				Index: 0,
			},
		})
		spendTx.AddTxOut(txOut)

		packet, err := psbt.NewFromUnsignedTx(spendTx)
		require.NoError(t, err)
		packet.Inputs[0].WitnessUtxo = txOut

		return packet
	}

	// execute runs the finalized spend through the script engine.
	execute := func(packet *psbt.Packet, txOut *wire.TxOut) {
		finalTx, err := psbt.Extract(packet)
		require.NoError(t, err)

		fetcher := txscript.NewCannedPrevOutputFetcher(
			txOut.PkScript, txOut.Value,
		)
		vm, err := txscript.NewEngine(
			txOut.PkScript, finalTx, 0,
			txscript.StandardVerifyFlags, nil,
			txscript.NewTxSigHashes(finalTx, fetcher), txOut.Value,
			fetcher,
		)
		require.NoError(t, err)
		require.NoError(t, vm.Execute())
	}

	for name, unknowns := range orders {
		// A SegWit v0 script that is spent with the tweaked key through
		// its revocation clause.
		t.Run("P2WSH "+name, func(t *testing.T) {
			witnessScript, err := input.CommitScriptToSelf(
				testCSVTimeout, remoteRevocationBasePubKey,
				tweakedPub,
			)
			require.NoError(t, err)

			pkScript, err := input.WitnessScriptHash(witnessScript)
			require.NoError(t, err)
			txOut := &wire.TxOut{
				Value:    testValue,
				PkScript: pkScript,
			}

			packet := buildSpend(txOut)
			in := &packet.Inputs[0]
			in.WitnessScript = witnessScript
			in.SighashType = txscript.SigHashAll
			pubKey := privKey.PubKey().SerializeCompressed()
			in.Bip32Derivation = []*psbt.Bip32Derivation{{
				PubKey:    pubKey,
				Bip32Path: keyPath,
			}}
			in.Unknowns = unknowns

			signedInputs, err := w.SignPsbt(packet)
			require.NoError(t, err)
			require.Equal(t, []uint32{0}, signedInputs)

			in = &packet.Inputs[0]
			require.Len(t, in.PartialSigs, 1)
			in.FinalScriptWitness, err = serializeTxWitness(
				wire.TxWitness{
					in.PartialSigs[0].Signature, {1},
					witnessScript,
				},
			)
			require.NoError(t, err)

			execute(packet, txOut)
		})

		// A taproot output that is spent with the tweaked key through
		// the key path, with nothing but a taproot derivation to
		// identify the base key.
		t.Run("P2TR "+name, func(t *testing.T) {
			taprootKey := txscript.ComputeTaprootKeyNoScript(
				tweakedPub,
			)
			pkScript, err := txscript.PayToTaprootScript(taprootKey)
			require.NoError(t, err)
			txOut := &wire.TxOut{
				Value:    testValue,
				PkScript: pkScript,
			}

			packet := buildSpend(txOut)
			in := &packet.Inputs[0]
			in.SighashType = txscript.SigHashDefault
			trDeriv := &psbt.TaprootBip32Derivation{
				XOnlyPubKey: schnorr.SerializePubKey(
					privKey.PubKey(),
				),
				Bip32Path: keyPath,
			}
			in.TaprootBip32Derivation =
				[]*psbt.TaprootBip32Derivation{trDeriv}
			in.Unknowns = unknowns

			signedInputs, err := w.SignPsbt(packet)
			require.NoError(t, err)
			require.Equal(t, []uint32{0}, signedInputs)

			in = &packet.Inputs[0]
			require.NotEmpty(t, in.TaprootKeySpendSig)

			in.FinalScriptWitness, err = serializeTxWitness(
				wire.TxWitness{in.TaprootKeySpendSig},
			)
			require.NoError(t, err)

			execute(packet, txOut)
		})
	}
}
