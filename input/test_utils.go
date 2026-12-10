package input

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/keychain"
)

var (

	// For simplicity a single priv key controls all of our test outputs.
	testWalletPrivKey = []byte{
		0x2b, 0xd8, 0x06, 0xc9, 0x7f, 0x0e, 0x00, 0xaf,
		0x1a, 0x1f, 0xc3, 0x32, 0x8f, 0xa7, 0x63, 0xa9,
		0x26, 0x97, 0x23, 0xc8, 0xdb, 0x8f, 0xac, 0x4f,
		0x93, 0xaf, 0x71, 0xdb, 0x18, 0x6d, 0x6e, 0x90,
	}

	// We're alice :)
	bobsPrivKey = []byte{
		0x81, 0xb6, 0x37, 0xd8, 0xfc, 0xd2, 0xc6, 0xda,
		0x63, 0x59, 0xe6, 0x96, 0x31, 0x13, 0xa1, 0x17,
		0xd, 0xe7, 0x95, 0xe4, 0xb7, 0x25, 0xb8, 0x4d,
		0x1e, 0xb, 0x4c, 0xfd, 0x9e, 0xc5, 0x8c, 0xe9,
	}

	// Use a hard-coded HD seed.
	testHdSeed = chainhash.Hash{
		0xb7, 0x94, 0x38, 0x5f, 0x2d, 0x1e, 0xf7, 0xab,
		0x4d, 0x92, 0x73, 0xd1, 0x90, 0x63, 0x81, 0xb4,
		0x4f, 0x2f, 0x6f, 0x25, 0x88, 0xa3, 0xef, 0xb9,
		0x6a, 0x49, 0x18, 0x83, 0x31, 0x98, 0x47, 0x53,
	}
)

// MockSigner is a simple implementation of the Signer interface. Each one has
// a set of private keys in a slice and can sign messages using the appropriate
// one.
type MockSigner struct {
	Privkeys  []*btcec.PrivateKey
	NetParams *chaincfg.Params

	*MusigSessionManager
}

// NewMockSigner returns a new instance of the MockSigner given a set of
// backing private keys.
func NewMockSigner(privKeys []*btcec.PrivateKey,
	netParams *chaincfg.Params) *MockSigner {

	signer := &MockSigner{
		Privkeys:  privKeys,
		NetParams: netParams,
	}

	keyFetcher := func(*keychain.KeyDescriptor) (*btcec.PrivateKey, error) {
		return signer.Privkeys[0], nil
	}
	signer.MusigSessionManager = NewMusigSessionManager(keyFetcher)

	return signer
}

// SignOutputRaw generates a signature for the passed transaction according to
// the data within the passed SignDescriptor.
func (m *MockSigner) SignOutputRaw(tx *wire.MsgTx,
	signDesc *SignDescriptor) (Signature, error) {

	pubkey := signDesc.KeyDesc.PubKey
	switch {
	case signDesc.SingleTweak != nil:
		pubkey = TweakPubKeyWithTweak(pubkey, signDesc.SingleTweak)
	case signDesc.DoubleTweak != nil:
		pubkey = DeriveRevocationPubkey(pubkey, signDesc.DoubleTweak.PubKey())
	}

	hash160 := address.Hash160(pubkey.SerializeCompressed())
	privKey := m.findKey(hash160, signDesc.SingleTweak, signDesc.DoubleTweak)
	if privKey == nil {
		return nil, fmt.Errorf("mock signer does not have key")
	}

	// In case of a taproot output any signature is always a Schnorr
	// signature, based on the new tapscript sighash algorithm.
	if txscript.IsPayToTaproot(signDesc.Output.PkScript) {
		sigHashes := txscript.NewTxSigHashes(
			tx, signDesc.PrevOutputFetcher,
		)

		// Are we spending a script path or the key path? The API is
		// slightly different, so we need to account for that to get
		// the raw signature.
		var (
			rawSig []byte
			err    error
		)
		switch signDesc.SignMethod {
		case TaprootKeySpendBIP0086SignMethod,
			TaprootKeySpendSignMethod:

			// This function tweaks the private key using the tap
			// root key supplied as the tweak.
			rawSig, err = txscript.RawTxInTaprootSignature(
				tx, sigHashes, signDesc.InputIndex,
				signDesc.Output.Value, signDesc.Output.PkScript,
				signDesc.TapTweak, signDesc.HashType,
				privKey,
			)
			if err != nil {
				return nil, err
			}

		case TaprootScriptSpendSignMethod:
			leaf := txscript.TapLeaf{
				LeafVersion: txscript.BaseLeafVersion,
				Script:      signDesc.WitnessScript,
			}
			rawSig, err = txscript.RawTxInTapscriptSignature(
				tx, sigHashes, signDesc.InputIndex,
				signDesc.Output.Value, signDesc.Output.PkScript,
				leaf, signDesc.HashType, privKey,
			)
			if err != nil {
				return nil, err
			}
		}

		// The signature returned above might have a sighash flag
		// attached if a non-default type was used. We'll slice this
		// off if it exists to ensure we can properly parse the raw
		// signature.
		sig, err := schnorr.ParseSignature(
			rawSig[:schnorr.SignatureSize],
		)
		if err != nil {
			return nil, err
		}

		return sig, nil
	}

	sig, err := txscript.RawTxInWitnessSignature(
		tx, signDesc.SigHashes, signDesc.InputIndex,
		signDesc.Output.Value, signDesc.WitnessScript,
		signDesc.HashType, privKey,
	)
	if err != nil {
		return nil, err
	}

	return ecdsa.ParseDERSignature(sig[:len(sig)-1])
}

// ComputeInputScript generates a complete InputIndex for the passed transaction
// with the signature as defined within the passed SignDescriptor. This method
// should be capable of generating the proper input script for both regular
// p2wkh output and p2wkh outputs nested within a regular p2sh output.
func (m *MockSigner) ComputeInputScript(tx *wire.MsgTx, signDesc *SignDescriptor) (*Script, error) {
	scriptType, addresses, _, err := txscript.ExtractPkScriptAddrs(
		signDesc.Output.PkScript, m.NetParams)
	if err != nil {
		return nil, err
	}

	switch scriptType {
	case txscript.PubKeyHashTy:
		privKey := m.findKey(addresses[0].ScriptAddress(), signDesc.SingleTweak,
			signDesc.DoubleTweak)
		if privKey == nil {
			return nil, fmt.Errorf("mock signer does not have key for "+
				"address %v", addresses[0])
		}

		sigScript, err := txscript.SignatureScript(
			tx, signDesc.InputIndex, signDesc.Output.PkScript,
			txscript.SigHashAll, privKey, true,
		)
		if err != nil {
			return nil, err
		}

		return &Script{SigScript: sigScript}, nil

	case txscript.WitnessV0PubKeyHashTy:
		privKey := m.findKey(addresses[0].ScriptAddress(), signDesc.SingleTweak,
			signDesc.DoubleTweak)
		if privKey == nil {
			return nil, fmt.Errorf("mock signer does not have key for "+
				"address %v", addresses[0])
		}

		witnessScript, err := txscript.WitnessSignature(tx, signDesc.SigHashes,
			signDesc.InputIndex, signDesc.Output.Value,
			signDesc.Output.PkScript, txscript.SigHashAll, privKey, true)
		if err != nil {
			return nil, err
		}

		return &Script{Witness: witnessScript}, nil

	default:
		return nil, fmt.Errorf("unexpected script type: %v", scriptType)
	}
}

// findKey searches through all stored private keys and returns one
// corresponding to the hashed pubkey if it can be found. The public key may
// either correspond directly to the private key or to the private key with a
// tweak applied.
func (m *MockSigner) findKey(needleHash160 []byte, singleTweak []byte,
	doubleTweak *btcec.PrivateKey) *btcec.PrivateKey {

	for _, privkey := range m.Privkeys {
		// First check whether public key is directly derived from
		// private key.
		hash160 := address.Hash160(
			privkey.PubKey().SerializeCompressed(),
		)
		if bytes.Equal(hash160, needleHash160) {
			return privkey
		}

		// Otherwise check if public key is derived from tweaked
		// private key.
		switch {
		case singleTweak != nil:
			privkey = TweakPrivKey(privkey, singleTweak)
		case doubleTweak != nil:
			privkey = DeriveRevocationPrivKey(privkey, doubleTweak)
		default:
			continue
		}
		hash160 = address.Hash160(
			privkey.PubKey().SerializeCompressed(),
		)
		if bytes.Equal(hash160, needleHash160) {
			return privkey
		}
	}
	return nil
}

// pubkeyFromHex parses a Bitcoin public key from a hex encoded string.
func pubkeyFromHex(keyHex string) (*btcec.PublicKey, error) {
	bytes, err := hex.DecodeString(keyHex)
	if err != nil {
		return nil, err
	}
	return btcec.ParsePubKey(bytes)
}

// privkeyFromHex parses a Bitcoin private key from a hex encoded string.
func privkeyFromHex(keyHex string) (*btcec.PrivateKey, error) {
	bytes, err := hex.DecodeString(keyHex)
	if err != nil {
		return nil, err
	}
	key, _ := btcec.PrivKeyFromBytes(bytes)
	return key, nil

}

// pubkeyToHex serializes a Bitcoin public key to a hex encoded string.
func pubkeyToHex(key *btcec.PublicKey) string {
	return hex.EncodeToString(key.SerializeCompressed())
}

// privkeyFromHex serializes a Bitcoin private key to a hex encoded string.
func privkeyToHex(key *btcec.PrivateKey) string {
	return hex.EncodeToString(key.Serialize())
}

// mockShrincsCaches holds the SHRINCS keys of mock signers, which are often
// created as struct literals.
var (
	mockShrincsCaches   = make(map[*MockSigner]*ShrincsSignerCache)
	mockShrincsCachesMu sync.Mutex
)

// shrincsSigner returns the SHRINCS key of the mock signer for a key locator.
// The key is derived from the first private key of the signer.
func (m *MockSigner) shrincsSigner(keyLoc keychain.KeyLocator,
	treeDepth uint8) (*ShrincsKey, error) {

	if len(m.Privkeys) == 0 {
		return nil, fmt.Errorf("mock signer without private keys")
	}

	return m.shrincsCache().Signer(
		keyLoc, treeDepth, func() (*btcec.PrivateKey, error) {
			h := sha256.New()
			h.Write(m.Privkeys[0].Serialize())
			h.Write([]byte(fmt.Sprintf("%d/%d", keyLoc.Family,
				keyLoc.Index)))
			priv, _ := btcec.PrivKeyFromBytes(h.Sum(nil))

			return priv, nil
		},
	)
}

// shrincsCache returns the SHRINCS keys of the mock signer, and their state.
func (m *MockSigner) shrincsCache() *ShrincsSignerCache {
	mockShrincsCachesMu.Lock()
	defer mockShrincsCachesMu.Unlock()

	cache, ok := mockShrincsCaches[m]
	if !ok {
		cache = NewShrincsSignerCache()
		mockShrincsCaches[m] = cache
	}

	return cache
}

// ShrincsPubKey returns the public key of the SHRINCS key for a key locator.
//
// NOTE: This is part of the ShrincsSigner interface.
func (m *MockSigner) ShrincsPubKey(keyLoc keychain.KeyLocator,
	treeDepth uint8) (ShrincsPubKey, error) {

	signer, err := m.shrincsSigner(keyLoc, treeDepth)
	if err != nil {
		return ShrincsPubKey{}, err
	}

	return signer.PubKey(), nil
}

// SignShrincs signs a digest with the SHRINCS key for a key locator.
//
// NOTE: This is part of the ShrincsSigner interface.
func (m *MockSigner) SignShrincs(keyLoc keychain.KeyLocator, treeDepth uint8,
	counter uint64, digest []byte) ([]byte, error) {

	signer, err := m.shrincsSigner(keyLoc, treeDepth)
	if err != nil {
		return nil, err
	}

	return m.shrincsCache().SignCounter(signer, keyLoc, counter, digest)
}

// SignShrincsNext signs a digest with the SHRINCS key for a key locator, with
// the next state counter of the key, which the mock signer keeps in memory.
//
// NOTE: This is part of the ShrincsSigner interface.
func (m *MockSigner) SignShrincsNext(keyLoc keychain.KeyLocator,
	treeDepth uint8, digest []byte) ([]byte, error) {

	signer, err := m.shrincsSigner(keyLoc, treeDepth)
	if err != nil {
		return nil, err
	}

	return m.shrincsCache().SignNext(signer, keyLoc, treeDepth, digest)
}

// NextShrincsKey returns the locator of the next unused wallet key of a key
// family, which the mock signer counts in memory.
//
// NOTE: This is part of the ShrincsSigner interface.
func (m *MockSigner) NextShrincsKey(
	family keychain.KeyFamily) (keychain.KeyLocator, error) {

	return m.shrincsCache().NextKey(family), nil
}

// ShrincsKeyRecovered returns whether a key was marked as a recovered one
// with SetShrincsKeyRecovered.
//
// NOTE: This is part of the ShrincsSigner interface.
func (m *MockSigner) ShrincsKeyRecovered(
	keyLoc keychain.KeyLocator) (bool, error) {

	return m.shrincsCache().Recovered(keyLoc), nil
}

// SetShrincsKeyRecovered marks a key as a recovered one, which only signs
// statelessly from then on.
func (m *MockSigner) SetShrincsKeyRecovered(keyLoc keychain.KeyLocator) {
	m.shrincsCache().SetRecovered(keyLoc)
}

// ShrincsKeyState returns the state of a key that the mock signer keeps the
// counter of.
//
// NOTE: This is part of the ShrincsSigner interface.
func (m *MockSigner) ShrincsKeyState(keyLoc keychain.KeyLocator,
	treeDepth uint8) (ShrincsKeyState, error) {

	return m.shrincsCache().State(keyLoc, treeDepth), nil
}

// A compile time check to ensure MockSigner implements ShrincsSigner.
var _ ShrincsSigner = (*MockSigner)(nil)
