package keychain

import (
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chainhash/v2"
	"golang.org/x/crypto/hkdf"
)

const (
	// receiveSecretPointTag tags the hashes that ReceiveSecretPoint is
	// selected from. It is a public domain separator, not a credential.
	//
	//nolint:gosec
	receiveSecretPointTag = "lnd/receive/v1/point"

	// receiveRootInfo is the HKDF info of the receive root.
	receiveRootInfo = "lnd/receive/v1"

	// ReceiveRootFirstEpoch is the first epoch that has a receive root.
	// Epoch 0 names the secrets that were derived from the node key before
	// the receive key family existed, so it has no root.
	ReceiveRootFirstEpoch uint32 = 1
)

// ReceiveSecretPoint is the fixed point that the receive secret keys are
// multiplied with. Its discrete logarithm must be unknown: the public keys of
// KeyFamilyReceiveSecret can be derived from the exported account xpub, and
// anybody who knew the logarithm p of this point could compute k*P as p*K.
// So the point is selected by hashing, see deriveReceiveSecretPoint.
var ReceiveSecretPoint = deriveReceiveSecretPoint()

// deriveReceiveSecretPoint returns the first point on the curve whose x
// coordinate is the tagged hash, with receiveSecretPointTag, of a big endian
// 32-bit counter starting at 0, with the even y coordinate (BIP 340 lift_x).
// Nobody knows the discrete logarithm of a point that a hash selects.
func deriveReceiveSecretPoint() *btcec.PublicKey {
	var counter [4]byte
	for i := uint32(0); ; i++ {
		binary.BigEndian.PutUint32(counter[:], i)
		x := chainhash.TaggedHash(
			[]byte(receiveSecretPointTag), counter[:],
		)

		point, err := schnorr.ParsePubKey(x[:])
		if err == nil {
			return point
		}
	}
}

// ReceiveRoot is the root secret of the receive secrets of one epoch. The keys
// of each purpose are derived from it with Key.
type ReceiveRoot struct {
	epoch uint32
	root  [32]byte
}

// Epoch returns the epoch of the root.
func (r ReceiveRoot) Epoch() uint32 {
	return r.epoch
}

// IsZero reports whether r is the zero value, which is no root.
func (r ReceiveRoot) IsZero() bool {
	return r.root == [32]byte{}
}

// Key returns the key of the given purpose: HKDF-Expand-SHA256 of the root
// with the info "lnd/receive/v1/" || purpose. Two purposes give independent
// keys.
func (r ReceiveRoot) Key(purpose string) ([32]byte, error) {
	var key [32]byte
	if r.IsZero() {
		return key, errors.New("zero receive root")
	}

	info := []byte(receiveRootInfo + "/" + purpose)
	_, err := io.ReadFull(hkdf.Expand(sha256.New, r.root[:], info), key[:])
	if err != nil {
		return key, fmt.Errorf("expand receive key: %w", err)
	}

	return key, nil
}

// ReceiveKeyLocator returns the locator of the key behind the receive root of
// the given epoch.
func ReceiveKeyLocator(epoch uint32) KeyLocator {
	return KeyLocator{
		Family: KeyFamilyReceiveSecret,
		Index:  epoch,
	}
}

// DeriveReceiveRoot derives the receive root of the given epoch:
//
//	root = HKDF-SHA256(ikm = ECDH(KeyLoc{KeyFamilyReceiveSecret, epoch},
//	                              ReceiveSecretPoint),
//	                   salt = none, info = "lnd/receive/v1")
//
// where ECDH is the SHA256 of the compressed shared point, as ECDHRing
// returns it. The private key stays behind ecdh, so this works with a remote
// signer. The root depends only on the seed and the epoch.
func DeriveReceiveRoot(ecdh ECDHRing, epoch uint32) (ReceiveRoot, error) {
	if epoch < ReceiveRootFirstEpoch {
		return ReceiveRoot{}, fmt.Errorf("receive epoch %d has no "+
			"root", epoch)
	}

	keyDesc := KeyDescriptor{
		KeyLocator: ReceiveKeyLocator(epoch),
	}
	shared, err := ecdh.ECDH(keyDesc, ReceiveSecretPoint)
	if err != nil {
		return ReceiveRoot{}, fmt.Errorf("receive root ECDH: %w", err)
	}

	return receiveRootFromShared(epoch, shared)
}

// receiveRootFromShared runs the HKDF of DeriveReceiveRoot on the ECDH output.
func receiveRootFromShared(epoch uint32,
	shared [32]byte) (ReceiveRoot, error) {

	root := ReceiveRoot{epoch: epoch}
	kdf := hkdf.New(sha256.New, shared[:], nil, []byte(receiveRootInfo))
	if _, err := io.ReadFull(kdf, root.root[:]); err != nil {
		return ReceiveRoot{}, fmt.Errorf("receive root HKDF: %w", err)
	}

	return root, nil
}

// IsReservedKeyFamily reports whether the RPC servers must refuse to operate
// on keys of the family unless the caller holds the receive key permission.
func IsReservedKeyFamily(family KeyFamily) bool {
	return family == KeyFamilyReceiveSecret
}
