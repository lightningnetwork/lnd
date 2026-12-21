package bolt12handler

import (
	"errors"
	"fmt"

	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lntypes"
)

const (
	// LegacyPathIDEpoch is the epoch of the path id key that is derived
	// from the node key (DeriveLegacyPathIDKey). The node only verifies
	// path ids under it.
	LegacyPathIDEpoch uint32 = 0

	// CurrentPathIDEpoch is the epoch of the path id key that the node
	// makes new path ids under. Its key comes from the receive root of the
	// same epoch.
	CurrentPathIDEpoch = keychain.ReceiveRootFirstEpoch
)

// EpochPathIDKey is a path id key and the epoch that it belongs to.
type EpochPathIDKey struct {
	// Epoch is the key epoch.
	Epoch uint32

	// Key is the path id key of the epoch.
	Key PathIDKey
}

// PathIDKeyRing holds the path id keys of this node: the current key, which
// makes and verifies path ids, and at most one previous key, which only
// verifies them. A path id carries no epoch. It travels in the
// encrypted_recipient_data of the final hop, which only this node can read, so
// the payer never sees it, and the node finds its epoch by trying the current
// key and then the previous key, one HMAC each. An offer stores the epoch of
// its offer path ids, and the check of a request on an offer path holds the
// path id to that epoch.
//
// The keys are derived once, when the ring is built, so a check costs no ECDH.
type PathIDKeyRing struct {
	current     EpochPathIDKey
	previous    EpochPathIDKey
	hasPrevious bool
}

// NewPathIDKeyRing returns a key ring that makes path ids under current and
// verifies them under current and previous, if given. It returns an error for
// a zero key, for more than one previous key, and for a previous key whose
// epoch is not below the current epoch.
func NewPathIDKeyRing(current EpochPathIDKey,
	previous ...EpochPathIDKey) (PathIDKeyRing, error) {

	if current.Key.isZero() {
		return PathIDKeyRing{}, errors.New("zero current path id key")
	}

	ring := PathIDKeyRing{current: current}
	switch len(previous) {
	case 0:
		return ring, nil

	case 1:

	default:
		return PathIDKeyRing{}, fmt.Errorf("%d previous path id keys, "+
			"at most one", len(previous))
	}

	prev := previous[0]
	switch {
	case prev.Key.isZero():
		return PathIDKeyRing{}, errors.New("zero previous path id key")

	case prev.Epoch >= current.Epoch:
		return PathIDKeyRing{}, fmt.Errorf("previous path id epoch %d "+
			"is not below the current epoch %d", prev.Epoch,
			current.Epoch)
	}

	ring.previous = prev
	ring.hasPrevious = true

	return ring, nil
}

// IsZero reports whether r is the zero ring, which holds no key.
func (r PathIDKeyRing) IsZero() bool {
	return r.current.Key.isZero()
}

// CurrentEpoch returns the epoch that new path ids are made under.
func (r PathIDKeyRing) CurrentEpoch() uint32 {
	return r.current.Epoch
}

// keys returns the keys of the ring in the order that a check tries them:
// the current key first.
func (r PathIDKeyRing) keys() []EpochPathIDKey {
	if r.IsZero() {
		return nil
	}
	if !r.hasPrevious {
		return []EpochPathIDKey{r.current}
	}

	return []EpochPathIDKey{r.current, r.previous}
}

// keyForEpoch returns the key of the epoch, if the ring holds it.
func (r PathIDKeyRing) keyForEpoch(epoch uint32) (PathIDKey, bool) {
	for _, k := range r.keys() {
		if k.Epoch == epoch {
			return k.Key, true
		}
	}

	return PathIDKey{}, false
}

// New returns the path id, under the current key, for a path of kind ctx that
// belongs to the message with the given binding.
func (r PathIDKeyRing) New(ctx PathIDContext,
	binding [32]byte) [pathIDLen]byte {

	return r.current.Key.New(ctx, binding)
}

// isOurs reports whether id is a path id of kind ctx that this node made under
// any key of the ring.
func (r PathIDKeyRing) isOurs(ctx PathIDContext, id []byte) bool {
	for _, k := range r.keys() {
		if k.Key.isOurs(ctx, id) {
			return true
		}
	}

	return false
}

// matchingEpoch returns the epoch of the key under which id is the path id of
// kind ctx for the message with the given binding.
func (r PathIDKeyRing) matchingEpoch(ctx PathIDContext, id []byte,
	binding [32]byte) (uint32, bool) {

	for _, k := range r.keys() {
		if k.Key.matches(ctx, id, binding) {
			return k.Epoch, true
		}
	}

	return 0, false
}

// matchesEpoch reports whether id is the path id of kind ctx for the message
// with the given binding under the key of the given epoch. It tries no other
// key.
func (r PathIDKeyRing) matchesEpoch(ctx PathIDContext, id []byte,
	binding [32]byte, epoch uint32) bool {

	key, ok := r.keyForEpoch(epoch)
	if !ok {
		return false
	}

	return key.matches(ctx, id, binding)
}

// newPaymentPathID returns a new payment path id under the current key, see
// PathIDKey.newPaymentPathID.
func (r PathIDKeyRing) newPaymentPathID(binding [32]byte) ([pathIDLen]byte,
	error) {

	return r.current.Key.newPaymentPathID(binding)
}

// checkPaymentPathID reports whether id is a payment path id that this node
// made for the given binding under any key of the ring. Only then does it
// return the preimage of the payment, which comes from the key that verified
// the path id, and the epoch of that key. An invoice made under the previous
// key so still gets its own preimage.
func (r PathIDKeyRing) checkPaymentPathID(id []byte,
	binding [32]byte) (lntypes.Preimage, uint32, bool) {

	for _, k := range r.keys() {
		preimage, ok := k.Key.checkPaymentPathID(id, binding)
		if ok {
			return preimage, k.Epoch, true
		}
	}

	return lntypes.Preimage{}, 0, false
}

// DerivePathIDKeyRing derives the path id key ring of this node: the key of
// CurrentPathIDEpoch from the receive root, which needs the receive key
// family through keyRing, and the verify-only key of LegacyPathIDEpoch from
// the node key through nodeECDH. Each key costs one ECDH, here and nowhere
// else.
func DerivePathIDKeyRing(keyRing keychain.ECDHRing,
	nodeECDH ECDHer) (PathIDKeyRing, error) {

	root, err := keychain.DeriveReceiveRoot(keyRing, CurrentPathIDEpoch)
	if err != nil {
		return PathIDKeyRing{}, err
	}
	current, err := PathIDKeyFromRoot(root)
	if err != nil {
		return PathIDKeyRing{}, err
	}

	legacy, err := DeriveLegacyPathIDKey(nodeECDH)
	if err != nil {
		return PathIDKeyRing{}, err
	}

	return NewPathIDKeyRing(
		EpochPathIDKey{Epoch: CurrentPathIDEpoch, Key: current},
		EpochPathIDKey{Epoch: LegacyPathIDEpoch, Key: legacy},
	)
}
