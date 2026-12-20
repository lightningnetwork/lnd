package bolt12handler

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// testChainHash returns the Bitcoin mainnet genesis hash, the chain
// the codec defaults to when offer_chains/invreq_chain is absent.
func testChainHash() [32]byte {
	return *chaincfg.MainNetParams.GenesisHash
}

// testNow is the time of the test clock. It is near the real time, because
// the invoice reader checks the expiry against the real time.
var testNow = time.Unix(time.Now().Unix(), 0)

// testFinalCLTVDelta is the final CLTV delta of testInvoiceConfig. It differs
// from every default, so a test detects a hard-coded value.
const testFinalCLTVDelta = 42

// testHeight is the best block height of testBestHeight.
const testHeight = 900_000

// testBestHeight is the best height source of the tests. It gives testHeight.
func testBestHeight() (uint32, error) {
	return testHeight, nil
}

// fixedBestHeight returns a best height source that gives height.
func fixedBestHeight(height uint32) BestHeightFunc {
	return func() (uint32, error) {
		return height, nil
	}
}

// testInvoiceConfig returns an InvoiceConfig that signs with key and has no
// PaymentPathBuilder.
func testInvoiceConfig(key *btcec.PrivateKey) *InvoiceConfig {
	return &InvoiceConfig{
		Signer:         newPrivKeySigner(key),
		PathIDKeys:     testPathIDKey(key),
		Clock:          clock.NewTestClock(testNow),
		BestHeight:     testBestHeight,
		FinalCLTVDelta: testFinalCLTVDelta,
	}
}

// testKey returns a deterministic private key for testing.
func testKey(t *testing.T) *btcec.PrivateKey {
	t.Helper()

	var seed [32]byte
	for i := range seed {
		seed[i] = byte(i + 1)
	}

	privKey, _ := btcec.PrivKeyFromBytes(seed[:])

	return privKey
}

// testKey2 returns a second deterministic test key distinct from testKey.
func testKey2(t *testing.T) *btcec.PrivateKey {
	t.Helper()

	var seed [32]byte
	for i := range seed {
		seed[i] = byte(i + 100)
	}

	key, _ := btcec.PrivKeyFromBytes(seed[:])

	return key
}

// testOffer creates a codec offer from the test issuer key with a
// description and, when amountMsat is non-zero, an amount.
func testOffer(t *testing.T, key *btcec.PrivateKey,
	amountMsat uint64) *bolt12.Offer {

	t.Helper()

	offer := &bolt12.Offer{}
	offer.OfferIssuerID = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType22, *btcec.PublicKey]{
			Val: key.PubKey(),
		},
	)
	offer.OfferDescription = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType10, tlv.Blob]{
			Val: []byte("test offer"),
		},
	)

	if amountMsat > 0 {
		offer.OfferAmount = tlv.SomeRecordT(
			tlv.RecordT[tlv.TlvType8, bolt12.TUint64]{
				Val: bolt12.TUint64(amountMsat),
			},
		)
	}

	return offer
}

// setQuantityMax sets offer_quantity_max on the offer.
func setQuantityMax(offer *bolt12.Offer, quantityMax uint64) {
	offer.OfferQuantityMax = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType20, bolt12.TUint64]{
			Val: bolt12.TUint64(quantityMax),
		},
	)
}

// testInvoiceRequest creates a minimal invoice request that mirrors the given
// offer's fields.
func testInvoiceRequest(t *testing.T, offer *bolt12.Offer,
	payerKey *btcec.PrivateKey,
	invreqAmount uint64) *bolt12.InvoiceRequest {

	t.Helper()

	ir, err := bolt12.NewInvoiceRequestFromOffer(
		offer, payerKey.PubKey(), []byte("test-metadata"),
		testChainHash(),
	)
	require.NoError(t, err)

	if invreqAmount > 0 {
		amt := bolt12.TUint64(invreqAmount)
		ir.InvreqAmount = tlv.SomeRecordT(
			tlv.RecordT[tlv.TlvType82, bolt12.TUint64]{
				Val: amt,
			},
		)
	}

	return ir
}

// testPathIDKey returns the path id key ring of the node with the given key:
// the current key from the receive root of the key, and the legacy key from
// the node key. Both use the same private key here, which the ring does not
// care about. It panics when the derivation fails.
func testPathIDKey(key *btcec.PrivateKey) PathIDKeyRing {
	ring, err := DerivePathIDKeyRing(
		&privKeyECDHRing{priv: key},
		&keychain.PrivKeyECDH{PrivKey: key},
	)
	if err != nil {
		panic(err)
	}

	return ring
}

// testLegacyPathIDKey returns the legacy path id key of the node with the given
// key. It panics when the derivation fails.
func testLegacyPathIDKey(key *btcec.PrivateKey) PathIDKey {
	pathIDKey, err := DeriveLegacyPathIDKey(
		&keychain.PrivKeyECDH{PrivKey: key},
	)
	if err != nil {
		panic(err)
	}

	return pathIDKey
}

// testCurrentPathIDKey returns the current path id key of the node with the
// given key. It panics when the derivation fails.
func testCurrentPathIDKey(key *btcec.PrivateKey) PathIDKey {
	k, ok := testPathIDKey(key).keyForEpoch(CurrentPathIDEpoch)
	if !ok {
		panic("no current path id key")
	}

	return k
}

// privKeyECDHRing is an ECDH ring over one private key, whatever the locator.
// It records the locators that it is asked for.
type privKeyECDHRing struct {
	priv *btcec.PrivateKey

	locators []keychain.KeyLocator
}

// ECDH returns the ECDH of the private key with pub.
func (r *privKeyECDHRing) ECDH(desc keychain.KeyDescriptor,
	pub *btcec.PublicKey) ([32]byte, error) {

	r.locators = append(r.locators, desc.KeyLocator)

	return (&keychain.PrivKeyECDH{PrivKey: r.priv}).ECDH(pub)
}

// privKeySigner implements Signer with a raw private key for tests.
type privKeySigner struct {
	privKey *btcec.PrivateKey
}

// newPrivKeySigner creates a Signer backed by a raw private key.
func newPrivKeySigner(privKey *btcec.PrivateKey) *privKeySigner {
	return &privKeySigner{privKey: privKey}
}

// NodePubKey returns the node identity public key.
//
// NOTE: This is part of the Signer interface.
func (s *privKeySigner) NodePubKey() *btcec.PublicKey {
	return s.privKey.PubKey()
}

// PubKey returns the public key of key.
//
// NOTE: This is part of the Signer interface.
func (s *privKeySigner) PubKey(key KeyRef) (*btcec.PublicKey, error) {
	return tweakPubKey(s.privKey.PubKey(), key)
}

// SignSchnorr signs the tagged hash of msg with the tweaked private key.
//
// NOTE: This is part of the Signer interface.
func (s *privKeySigner) SignSchnorr(key KeyRef, tag string,
	msg []byte) ([64]byte, error) {

	privKey, err := tweakPrivKey(s.privKey, key)
	if err != nil {
		return [64]byte{}, err
	}

	digest := chainhash.TaggedHash([]byte(tag), msg)
	sig, err := schnorr.Sign(privKey, digest[:])
	if err != nil {
		return [64]byte{}, err
	}

	return [64]byte(sig.Serialize()), nil
}

// ECDH returns the shared secret of the private key and pub.
//
// NOTE: This is part of the Signer interface.
func (s *privKeySigner) ECDH(pub *btcec.PublicKey) ([32]byte, error) {
	return (&keychain.PrivKeyECDH{PrivKey: s.privKey}).ECDH(pub)
}

// tweakPrivKey applies the tweaks of key to the node private key, in the
// same order as the key ring does.
func tweakPrivKey(nodeKey *btcec.PrivateKey,
	key KeyRef) (*btcec.PrivateKey, error) {

	privKey := nodeKey

	if len(key.MulTweak) > 0 {
		var err error
		privKey, err = keychain.MulTweakPrivKey(privKey, key.MulTweak)
		if err != nil {
			return nil, err
		}
	}

	return privKey, nil
}

// blindedNodeID returns the blinded_node_id of this node for pathKey.
func blindedNodeID(signer Signer,
	pathKey *btcec.PublicKey) (*btcec.PublicKey, error) {

	key, err := blindedKeyRef(signer, pathKey)
	if err != nil {
		return nil, err
	}

	return signer.PubKey(key)
}

// arrivalKeyRef returns the arrival key of a request that arrived under
// pathKey, or none for a nil pathKey.
func arrivalKeyRef(t *testing.T, signer Signer,
	pathKey *btcec.PublicKey) fn.Option[KeyRef] {

	t.Helper()

	if pathKey == nil {
		return fn.None[KeyRef]()
	}

	key, err := blindedKeyRef(signer, pathKey)
	require.NoError(t, err)

	return fn.Some(key)
}
