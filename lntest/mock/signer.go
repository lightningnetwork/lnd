package mock

import (
	"crypto/sha256"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcec/v2/schnorr/musig2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
)

var (
	idKeyLoc = keychain.KeyLocator{Family: keychain.KeyFamilyNodeKey}
)

// DummySignature is a dummy Signature implementation.
type DummySignature struct{}

// Serialize returns an empty byte slice.
func (d *DummySignature) Serialize() []byte {
	return []byte{}
}

// Verify always returns true.
func (d *DummySignature) Verify(_ []byte, _ *btcec.PublicKey) bool {
	return true
}

// DummySigner is an implementation of the Signer interface that returns
// dummy values when called.
type DummySigner struct{}

// SignOutputRaw returns a dummy signature.
func (d *DummySigner) SignOutputRaw(tx *wire.MsgTx,
	signDesc *input.SignDescriptor) (input.Signature, error) {

	return &DummySignature{}, nil
}

// ComputeInputScript returns nil for both values.
func (d *DummySigner) ComputeInputScript(tx *wire.MsgTx,
	signDesc *input.SignDescriptor) (*input.Script, error) {

	return &input.Script{}, nil
}

// MuSig2CreateSession creates a new MuSig2 signing session using the local
// key identified by the key locator. The complete list of all public keys of
// all signing parties must be provided, including the public key of the local
// signing key. If nonces of other parties are already known, they can be
// submitted as well to reduce the number of method calls necessary later on.
func (d *DummySigner) MuSig2CreateSession(input.MuSig2Version,
	keychain.KeyLocator, []*btcec.PublicKey, *input.MuSig2Tweaks,
	[][musig2.PubNonceSize]byte, *musig2.Nonces,
) (*input.MuSig2SessionInfo, error) {

	return nil, nil
}

// MuSig2RegisterNonces registers one or more public nonces of other signing
// participants for a session identified by its ID. This method returns true
// once we have all nonces for all other signing participants.
func (d *DummySigner) MuSig2RegisterNonces(input.MuSig2SessionID,
	[][musig2.PubNonceSize]byte) (bool, error) {

	return false, nil
}

// MuSig2RegisterCombinedNonce registers a pre-aggregated combined nonce for a
// session identified by its ID.
func (d *DummySigner) MuSig2RegisterCombinedNonce(input.MuSig2SessionID,
	[musig2.PubNonceSize]byte) error {

	return nil
}

// MuSig2GetCombinedNonce retrieves the combined nonce for a session identified
// by its ID.
func (d *DummySigner) MuSig2GetCombinedNonce(input.MuSig2SessionID) (
	[musig2.PubNonceSize]byte, error) {

	return [musig2.PubNonceSize]byte{}, nil
}

// MuSig2Sign creates a partial signature using the local signing key
// that was specified when the session was created. This can only be
// called when all public nonces of all participants are known and have
// been registered with the session. If this node isn't responsible for
// combining all the partial signatures, then the cleanup parameter
// should be set, indicating that the session can be removed from memory
// once the signature was produced.
func (d *DummySigner) MuSig2Sign(input.MuSig2SessionID,
	[sha256.Size]byte, bool) (*musig2.PartialSignature, error) {

	return nil, nil
}

// MuSig2CombineSig combines the given partial signature(s) with the
// local one, if it already exists. Once a partial signature of all
// participants is registered, the final signature will be combined and
// returned.
func (d *DummySigner) MuSig2CombineSig(input.MuSig2SessionID,
	[]*musig2.PartialSignature) (*schnorr.Signature, bool, error) {

	return nil, false, nil
}

// MuSig2Cleanup removes a session from memory to free up resources.
func (d *DummySigner) MuSig2Cleanup(input.MuSig2SessionID) error {
	return nil
}

// SingleSigner is an implementation of the Signer interface that signs
// everything with a single private key.
type SingleSigner struct {
	Privkey *btcec.PrivateKey
	KeyLoc  keychain.KeyLocator

	*input.MusigSessionManager

	// shrincsKeys holds the SHRINCS keys of the signer.
	shrincsKeys *input.ShrincsSignerCache
}

func NewSingleSigner(privkey *btcec.PrivateKey) *SingleSigner {
	signer := &SingleSigner{
		Privkey:     privkey,
		KeyLoc:      idKeyLoc,
		shrincsKeys: input.NewShrincsSignerCache(),
	}

	keyFetcher := func(*keychain.KeyDescriptor) (*btcec.PrivateKey, error) {
		return signer.Privkey, nil
	}
	signer.MusigSessionManager = input.NewMusigSessionManager(keyFetcher)

	return signer
}

// shrincsSigner returns the SHRINCS key of the signer for a key locator. The
// key is derived from the private key of the signer and the locator.
func (s *SingleSigner) shrincsSigner(keyLoc keychain.KeyLocator,
	treeDepth uint8) (*input.ShrincsKey, error) {

	if s.shrincsKeys == nil {
		return nil, input.ErrNoShrincsSigner
	}

	return s.shrincsKeys.Signer(
		keyLoc, treeDepth, func() (*btcec.PrivateKey, error) {
			h := sha256.New()
			h.Write(s.Privkey.Serialize())
			fmt.Fprintf(h, "%d/%d", keyLoc.Family, keyLoc.Index)
			priv, _ := btcec.PrivKeyFromBytes(h.Sum(nil))

			return priv, nil
		},
	)
}

// ShrincsPubKey returns the public key of the SHRINCS key for a key locator.
//
// NOTE: This is part of the input.ShrincsSigner interface.
func (s *SingleSigner) ShrincsPubKey(keyLoc keychain.KeyLocator,
	treeDepth uint8) (input.ShrincsPubKey, error) {

	signer, err := s.shrincsSigner(keyLoc, treeDepth)
	if err != nil {
		return input.ShrincsPubKey{}, err
	}

	return signer.PubKey(), nil
}

// SignShrincs signs a digest with the SHRINCS key for a key locator.
//
// NOTE: This is part of the input.ShrincsSigner interface.
func (s *SingleSigner) SignShrincs(keyLoc keychain.KeyLocator,
	treeDepth uint8, counter uint64, digest []byte) ([]byte, error) {

	signer, err := s.shrincsSigner(keyLoc, treeDepth)
	if err != nil {
		return nil, err
	}

	return s.shrincsKeys.SignCounter(signer, keyLoc, counter, digest)
}

// SignShrincsNext signs a digest with the SHRINCS key for a key locator, with
// the next state counter of the key, which the signer keeps in memory.
//
// NOTE: This is part of the input.ShrincsSigner interface.
func (s *SingleSigner) SignShrincsNext(keyLoc keychain.KeyLocator,
	treeDepth uint8, digest []byte) ([]byte, error) {

	signer, err := s.shrincsSigner(keyLoc, treeDepth)
	if err != nil {
		return nil, err
	}

	return s.shrincsKeys.SignNext(signer, keyLoc, treeDepth, digest)
}

// NextShrincsKey returns the locator of the next unused wallet key of a key
// family, which the signer counts in memory.
//
// NOTE: This is part of the input.ShrincsSigner interface.
func (s *SingleSigner) NextShrincsKey(
	family keychain.KeyFamily) (keychain.KeyLocator, error) {

	if s.shrincsKeys == nil {
		return keychain.KeyLocator{}, input.ErrNoShrincsSigner
	}

	return s.shrincsKeys.NextKey(family), nil
}

// ShrincsKeyRecovered returns whether a key was marked as a recovered one
// with SetShrincsKeyRecovered.
//
// NOTE: This is part of the input.ShrincsSigner interface.
func (s *SingleSigner) ShrincsKeyRecovered(
	keyLoc keychain.KeyLocator) (bool, error) {

	if s.shrincsKeys == nil {
		return false, input.ErrNoShrincsSigner
	}

	return s.shrincsKeys.Recovered(keyLoc), nil
}

// SetShrincsKeyRecovered marks a key as a recovered one, which only signs
// statelessly from then on.
func (s *SingleSigner) SetShrincsKeyRecovered(keyLoc keychain.KeyLocator) {
	s.shrincsKeys.SetRecovered(keyLoc)
}

// ShrincsKeyState returns the state of a key that the signer keeps the
// counter of.
//
// NOTE: This is part of the input.ShrincsSigner interface.
func (s *SingleSigner) ShrincsKeyState(keyLoc keychain.KeyLocator,
	treeDepth uint8) (input.ShrincsKeyState, error) {

	if s.shrincsKeys == nil {
		return 0, input.ErrNoShrincsSigner
	}

	return s.shrincsKeys.State(keyLoc, treeDepth), nil
}

// A compile time check to ensure SingleSigner implements ShrincsSigner.
var _ input.ShrincsSigner = (*SingleSigner)(nil)

// SignOutputRaw generates a signature for the passed transaction using the
// stored private key.
func (s *SingleSigner) SignOutputRaw(tx *wire.MsgTx,
	signDesc *input.SignDescriptor) (input.Signature, error) {

	amt := signDesc.Output.Value
	witnessScript := signDesc.WitnessScript
	privKey := s.Privkey

	if !privKey.PubKey().IsEqual(signDesc.KeyDesc.PubKey) {
		return nil, fmt.Errorf("incorrect key passed")
	}

	switch {
	case signDesc.SingleTweak != nil:
		privKey = input.TweakPrivKey(privKey,
			signDesc.SingleTweak)
	case signDesc.DoubleTweak != nil:
		privKey = input.DeriveRevocationPrivKey(privKey,
			signDesc.DoubleTweak)
	}

	sig, err := txscript.RawTxInWitnessSignature(tx, signDesc.SigHashes,
		signDesc.InputIndex, amt, witnessScript, signDesc.HashType,
		privKey)
	if err != nil {
		return nil, err
	}

	return ecdsa.ParseDERSignature(sig[:len(sig)-1])
}

// ComputeInputScript computes an input script with the stored private key
// given a transaction and a SignDescriptor.
func (s *SingleSigner) ComputeInputScript(tx *wire.MsgTx,
	signDesc *input.SignDescriptor) (*input.Script, error) {

	privKey := s.Privkey

	switch {
	case signDesc.SingleTweak != nil:
		privKey = input.TweakPrivKey(privKey,
			signDesc.SingleTweak)
	case signDesc.DoubleTweak != nil:
		privKey = input.DeriveRevocationPrivKey(privKey,
			signDesc.DoubleTweak)
	}

	witnessScript, err := txscript.WitnessSignature(tx, signDesc.SigHashes,
		signDesc.InputIndex, signDesc.Output.Value, signDesc.Output.PkScript,
		signDesc.HashType, privKey, true)
	if err != nil {
		return nil, err
	}

	return &input.Script{
		Witness: witnessScript,
	}, nil
}

// SignMessage takes a public key and a message and only signs the message
// with the stored private key if the public key matches the private key.
func (s *SingleSigner) SignMessage(keyLoc keychain.KeyLocator,
	msg []byte, doubleHash bool) (*ecdsa.Signature, error) {

	mockKeyLoc := s.KeyLoc
	if s.KeyLoc.IsEmpty() {
		mockKeyLoc = idKeyLoc
	}

	if keyLoc != mockKeyLoc {
		return nil, fmt.Errorf("unknown public key")
	}

	var digest []byte
	if doubleHash {
		digest = chainhash.DoubleHashB(msg)
	} else {
		digest = chainhash.HashB(msg)
	}
	return ecdsa.Sign(s.Privkey, digest), nil
}
