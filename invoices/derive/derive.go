// Package derive creates and checks BOLT 11 payment secrets that carry the
// terms of their invoice. The receiver stores nothing when it issues such an
// invoice. On receipt it reads the terms back from the payment secret, and it
// derives the preimage again when the node chose the payment hash.
//
// A payment secret is a 16 byte IV followed by the 16 byte terms, encrypted
// with XChaCha20 under the info key and the IV:
//
//	payment_addr = iv || XChaCha20(info_key, iv || 0^8, info)
//
// The terms are the method, the minimum amount, the final CLTV delta and the
// absolute expiry. The method names how the payment hash came about:
//
//   - MethodDerivedHash: the node chose the hash. The IV is random, and the
//     preimage is HMAC(preimage_key, iv || info || len(meta) || meta). The
//     hash check authenticates the IV and the terms.
//   - MethodUserHash: the caller supplied the hash, as for a hold invoice.
//     The IV is HMAC(user_hash_key, info || hash || len(meta) || meta)
//     truncated to 16 bytes, so the IV authenticates the hash and the terms.
//
// The keys come from one 32 byte secret, expanded with HKDF-SHA256 under
// distinct labels. The package does not decide where that secret comes from.
//
// The package has no state. It does not detect a second payment to the same
// invoice: the caller must keep the outcome of each payment.
package derive

import (
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/lightningnetwork/lnd/lntypes"
	"golang.org/x/crypto/chacha20"
)

const (
	// SecretLen is the byte length of the secret that the keys are
	// expanded from.
	SecretLen = 32

	// ivLen is the byte length of the IV at the start of a payment
	// secret.
	ivLen = 16

	// infoLen is the byte length of the encrypted terms at the end of a
	// payment secret.
	infoLen = 16

	// methodShift is the shift of the three method bits at the top of the
	// first info byte.
	methodShift = 5

	// reservedByte is the index of the info byte that must be zero.
	reservedByte = 15

	// MaxMinAmtMsat is the largest minimum amount that fits next to the
	// method bits. It is above the 21 million BTC supply.
	MaxMinAmtMsat = 1<<61 - 1

	// MaxExpiresAt is the largest absolute expiry, in unix seconds, that
	// fits the 40 bit expiry field.
	MaxExpiresAt = 1<<40 - 1

	// hkdfSalt is the salt of the key expansion. A change to it, or to a
	// label below, changes every derived value, so it is versioned.
	hkdfSalt = "lnd/invoices/derive/v1"

	labelInfo     = "info"
	labelPreimage = "preimage"
	labelUserHash = "user-hash"
)

var (
	// ErrNotOurs is returned for a payment secret that these keys did not
	// make for the given payment hash and metadata. All authentication
	// failures return this one error, so a caller cannot tell them apart.
	ErrNotOurs = errors.New("payment secret not issued by this node")

	// ErrAmountTooLow is returned when the paid total is below the minimum
	// amount of the terms.
	ErrAmountTooLow = errors.New("payment total below invoice minimum")

	// ErrExpired is returned when the terms expired before the given
	// time.
	ErrExpired = errors.New("invoice expired")

	// ErrExpiryTooSoon is returned when the HTLC expiry is below the
	// current height plus the final CLTV delta of the terms.
	ErrExpiryTooSoon = errors.New("htlc expiry too soon")

	// ErrZeroSecret is returned for the all zero secret.
	ErrZeroSecret = errors.New("zero secret")

	// ErrAmountRange is returned for a minimum amount above
	// MaxMinAmtMsat.
	ErrAmountRange = errors.New("minimum amount out of range")

	// ErrExpiryRange is returned for an expiry above MaxExpiresAt.
	ErrExpiryRange = errors.New("expiry out of range")
)

// Method names how the payment hash of an invoice came about. It takes three
// bits of the terms. Values other than the ones below never verify.
type Method uint8

const (
	// MethodDerivedHash marks an invoice whose preimage the node derives
	// from the payment secret.
	MethodDerivedHash Method = 0

	// MethodUserHash marks an invoice whose payment hash the caller
	// supplied. The node does not know the preimage.
	MethodUserHash Method = 1
)

// String returns the name of the method.
func (m Method) String() string {
	switch m {
	case MethodDerivedHash:
		return "derived-hash"

	case MethodUserHash:
		return "user-hash"

	default:
		return fmt.Sprintf("unknown(%d)", uint8(m))
	}
}

// Terms are the invoice terms that a payment secret carries.
type Terms struct {
	// MinAmtMsat is the least total that the payment must carry. Zero
	// accepts any amount.
	MinAmtMsat uint64

	// FinalCltvDelta is the least number of blocks between the current
	// height and the expiry of an HTLC that pays the invoice.
	FinalCltvDelta uint16

	// ExpiresAt is the last unix second at which the invoice takes a new
	// payment.
	ExpiresAt uint64
}

// validate checks that the terms fit their fields.
func (t Terms) validate() error {
	if t.MinAmtMsat > MaxMinAmtMsat {
		return ErrAmountRange
	}

	if t.ExpiresAt > MaxExpiresAt {
		return ErrExpiryRange
	}

	return nil
}

// Context is what a verified payment secret shows: the method, the terms and,
// for MethodDerivedHash, the preimage. A Context is only as good as the Verify
// call that returned it.
type Context struct {
	// Method names how the payment hash came about.
	Method Method

	// Terms are the terms that the payment secret carries.
	Terms Terms

	// Preimage is the preimage of the payment hash. It is set only for
	// MethodDerivedHash.
	Preimage *lntypes.Preimage
}

// CheckPayment checks the paid total against the minimum amount and the time
// against the expiry. The caller chooses the time source and any slack.
func (c Context) CheckPayment(totalMsat, now uint64) error {
	if totalMsat < c.Terms.MinAmtMsat {
		return ErrAmountTooLow
	}

	if now > c.Terms.ExpiresAt {
		return ErrExpired
	}

	return nil
}

// CheckHTLC checks the expiry of one HTLC against the final CLTV delta.
func (c Context) CheckHTLC(htlcExpiry, height uint32) error {
	if uint64(htlcExpiry) < uint64(height)+uint64(c.Terms.FinalCltvDelta) {
		return ErrExpiryTooSoon
	}

	return nil
}

// Derived is a new invoice that the node can verify without storing it.
type Derived struct {
	// Hash is the payment hash of the invoice.
	Hash lntypes.Hash

	// Preimage is the preimage of Hash. It is the zero value for
	// MethodUserHash.
	Preimage lntypes.Preimage

	// PaymentAddr is the payment secret to put into the invoice.
	PaymentAddr [32]byte
}

// Keys are the keys that create and verify payment secrets. They are expanded
// from one secret under distinct labels, so no key serves two purposes.
type Keys struct {
	infoKey     [32]byte
	preimageKey [32]byte
	userHashKey [32]byte
}

// NewKeys expands the keys from secret. It refuses the zero secret, which
// anybody could use.
func NewKeys(secret [SecretLen]byte) (*Keys, error) {
	if secret == [SecretLen]byte{} {
		return nil, ErrZeroSecret
	}

	prk, err := hkdf.Extract(sha256.New, secret[:], []byte(hkdfSalt))
	if err != nil {
		return nil, err
	}

	var k Keys
	for _, d := range []struct {
		label string
		key   *[32]byte
	}{
		{labelInfo, &k.infoKey},
		{labelPreimage, &k.preimageKey},
		{labelUserHash, &k.userHashKey},
	} {
		key, err := hkdf.Expand(sha256.New, prk, d.label, 32)
		if err != nil {
			return nil, err
		}
		copy(d.key[:], key)
	}

	return &k, nil
}

// String hides the key material, so the keys never reach a log.
func (k *Keys) String() string {
	return "derive.Keys{...}"
}

// GoString hides the key material from %#v.
func (k *Keys) GoString() string {
	return k.String()
}

// Create makes a new MethodDerivedHash invoice with a random IV read from
// rand. The metadata, if any, must come back unchanged at Verify.
func (k *Keys) Create(rand io.Reader, terms Terms,
	metadata []byte) (Derived, error) {

	if err := terms.validate(); err != nil {
		return Derived{}, err
	}

	var iv [ivLen]byte
	if _, err := io.ReadFull(rand, iv[:]); err != nil {
		return Derived{}, fmt.Errorf("read iv: %w", err)
	}

	return k.createWithIV(iv, terms, metadata), nil
}

// createWithIV makes a MethodDerivedHash invoice with the given IV.
func (k *Keys) createWithIV(iv [ivLen]byte, terms Terms,
	metadata []byte) Derived {

	info := encodeInfo(MethodDerivedHash, terms)
	preimage := k.preimage(iv, info, metadata)

	return Derived{
		Hash:        preimage.Hash(),
		Preimage:    preimage,
		PaymentAddr: k.seal(iv, info),
	}
}

// CreateForHash returns the payment secret of a MethodUserHash invoice for a
// payment hash that the caller chose. The secret depends only on the inputs,
// so equal inputs give equal secrets.
func (k *Keys) CreateForHash(hash lntypes.Hash, terms Terms,
	metadata []byte) ([32]byte, error) {

	if err := terms.validate(); err != nil {
		return [32]byte{}, err
	}

	info := encodeInfo(MethodUserHash, terms)

	return k.seal(k.userIV(info, hash, metadata), info), nil
}

// Verify checks that addr is a payment secret that these keys made for hash
// and metadata, and returns what it carries. It does not check the amount,
// the expiry or the CLTV of a payment; see Context.
//
// Verify does the work of both methods for every input, so its time does not
// show which method a payment secret uses.
func (k *Keys) Verify(hash lntypes.Hash, addr [32]byte,
	metadata []byte) (Context, error) {

	iv, info := k.open(addr)
	method := Method(info[0] >> methodShift)

	preimage := k.preimage(iv, info, metadata)
	derivedHash := preimage.Hash()
	derivedOK := subtle.ConstantTimeCompare(derivedHash[:], hash[:])

	userIV := k.userIV(info, hash, metadata)
	userOK := subtle.ConstantTimeCompare(userIV[:], iv[:])

	isDerived := subtle.ConstantTimeByteEq(
		uint8(method), uint8(MethodDerivedHash),
	)
	isUser := subtle.ConstantTimeByteEq(
		uint8(method), uint8(MethodUserHash),
	)
	reservedOK := subtle.ConstantTimeByteEq(info[reservedByte], 0)

	ok := (isDerived&derivedOK | isUser&userOK) & reservedOK
	if ok != 1 {
		return Context{}, ErrNotOurs
	}

	ctx := Context{
		Method: method,
		Terms:  decodeTerms(info),
	}
	if method == MethodDerivedHash {
		ctx.Preimage = &preimage
	}

	return ctx, nil
}

// seal encrypts the info under the IV and returns the payment secret.
func (k *Keys) seal(iv [ivLen]byte, info [infoLen]byte) [32]byte {
	var addr [32]byte
	copy(addr[:ivLen], iv[:])
	k.xor(iv, addr[ivLen:], info[:])

	return addr
}

// open splits a payment secret into its IV and decrypted info. The info is
// not authenticated yet.
func (k *Keys) open(addr [32]byte) ([ivLen]byte, [infoLen]byte) {
	var (
		iv   [ivLen]byte
		info [infoLen]byte
	)
	copy(iv[:], addr[:ivLen])
	k.xor(iv, info[:], addr[ivLen:])

	return iv, info
}

// xor writes src XOR the XChaCha20 key stream of the info key and the IV to
// dst. The 24 byte nonce is the IV and eight zero bytes. HChaCha20 takes the
// IV, so the 128 bit random IV alone keeps the key stream unique.
func (k *Keys) xor(iv [ivLen]byte, dst, src []byte) {
	var nonce [chacha20.NonceSizeX]byte
	copy(nonce[:], iv[:])

	cipher, err := chacha20.NewUnauthenticatedCipher(
		k.infoKey[:], nonce[:],
	)
	if err != nil {
		// The key and nonce lengths are constants.
		panic(err)
	}
	cipher.XORKeyStream(dst, src)
}

// preimage derives the preimage of a MethodDerivedHash invoice.
func (k *Keys) preimage(iv [ivLen]byte, info [infoLen]byte,
	metadata []byte) lntypes.Preimage {

	h := hmac.New(sha256.New, k.preimageKey[:])
	h.Write(iv[:])
	h.Write(info[:])
	writeMetadata(h, metadata)

	var p lntypes.Preimage
	copy(p[:], h.Sum(nil))

	return p
}

// userIV derives the IV of a MethodUserHash invoice.
func (k *Keys) userIV(info [infoLen]byte, hash lntypes.Hash,
	metadata []byte) [ivLen]byte {

	h := hmac.New(sha256.New, k.userHashKey[:])
	h.Write(info[:])
	h.Write(hash[:])
	writeMetadata(h, metadata)

	var iv [ivLen]byte
	copy(iv[:], h.Sum(nil))

	return iv
}

// writeMetadata writes the length of the metadata and the metadata, so no two
// inputs share an encoding. Nil and empty metadata are the same.
func writeMetadata(w io.Writer, metadata []byte) {
	var l [8]byte
	binary.BigEndian.PutUint64(l[:], uint64(len(metadata)))
	_, _ = w.Write(l[:])
	_, _ = w.Write(metadata)
}

// encodeInfo lays out the terms:
//
//	bytes 0-7:   method (3 bits) || min amount (61 bits)
//	bytes 8-9:   final CLTV delta
//	bytes 10-14: absolute expiry (40 bits)
//	byte 15:     reserved, zero
//
// The terms must be valid.
func encodeInfo(method Method, terms Terms) [infoLen]byte {
	var info [infoLen]byte
	binary.BigEndian.PutUint64(info[0:8], terms.MinAmtMsat)
	info[0] |= uint8(method) << methodShift
	binary.BigEndian.PutUint16(info[8:10], terms.FinalCltvDelta)

	var expiry [8]byte
	binary.BigEndian.PutUint64(expiry[:], terms.ExpiresAt)
	copy(info[10:15], expiry[3:])

	return info
}

// decodeTerms reads the terms back from an authenticated info.
func decodeTerms(info [infoLen]byte) Terms {
	var amt [8]byte
	copy(amt[:], info[0:8])
	amt[0] &= 1<<methodShift - 1

	var expiry [8]byte
	copy(expiry[3:], info[10:15])

	return Terms{
		MinAmtMsat:     binary.BigEndian.Uint64(amt[:]),
		FinalCltvDelta: binary.BigEndian.Uint16(info[8:10]),
		ExpiresAt:      binary.BigEndian.Uint64(expiry[:]),
	}
}

// KeyRing holds the current keys and the keys of earlier epochs, so invoices
// that are still out verify after a key change.
type KeyRing struct {
	keys []*Keys
}

// NewKeyRing returns a ring that creates with current and verifies with
// current and each of previous.
func NewKeyRing(current *Keys, previous ...*Keys) *KeyRing {
	keys := make([]*Keys, 0, 1+len(previous))
	keys = append(keys, current)
	keys = append(keys, previous...)

	return &KeyRing{keys: keys}
}

// Current returns the keys that new invoices use.
func (r *KeyRing) Current() *Keys {
	return r.keys[0]
}

// Verify tries every key of the ring and returns the context of the first
// that verifies, with its index (0 for the current keys). It tries all keys
// for every input, so its time does not show which key verified.
func (r *KeyRing) Verify(hash lntypes.Hash, addr [32]byte,
	metadata []byte) (Context, int, error) {

	var (
		found Context
		index = -1
	)
	for i, k := range r.keys {
		ctx, err := k.Verify(hash, addr, metadata)
		if err == nil && index == -1 {
			found, index = ctx, i
		}
	}

	if index == -1 {
		return Context{}, -1, ErrNotOurs
	}

	return found, index, nil
}
