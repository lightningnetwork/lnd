package input

import (
	"errors"
	"time"

	"github.com/lightningnetwork/lnd/keychain"
)

// ShrincsKeyState is the state of a SHRINCS key of a wallet. It tells which
// kind of signature the key makes next.
type ShrincsKeyState uint8

const (
	// ShrincsKeyFresh is the state of a key that has not signed yet. Its
	// next signature is a stateful one.
	ShrincsKeyFresh ShrincsKeyState = iota

	// ShrincsKeyLive is the state of a key that has signed, and has
	// stateful signatures left.
	ShrincsKeyLive

	// ShrincsKeyExhausted is the state of a key whose stateful
	// signatures are used up. It only makes stateless signatures.
	ShrincsKeyExhausted

	// ShrincsKeyRecovered is the state of a key that the wallet did not
	// hand out itself: it comes from a wallet that was created from the
	// same seed before this one. Which of its one-time keys have signed
	// is unknown, so it only makes stateless signatures, forever.
	ShrincsKeyRecovered
)

// Stateful returns whether the next signature of a key in this state is a
// stateful one.
func (s ShrincsKeyState) Stateful() bool {
	return s == ShrincsKeyFresh || s == ShrincsKeyLive
}

// String returns the name of the state.
func (s ShrincsKeyState) String() string {
	switch s {
	case ShrincsKeyFresh:
		return "fresh"
	case ShrincsKeyLive:
		return "live"
	case ShrincsKeyExhausted:
		return "exhausted"
	case ShrincsKeyRecovered:
		return "recovered"
	default:
		return "unknown"
	}
}

// ShrincsCounterState returns the state of a key that is not a recovered one
// from the next unused state counter of the key and the number of stateful
// signatures it makes.
func ShrincsCounterState(counter, capacity uint64) ShrincsKeyState {
	switch {
	case counter >= capacity:
		return ShrincsKeyExhausted
	case counter == 0:
		return ShrincsKeyFresh
	default:
		return ShrincsKeyLive
	}
}

// ErrShrincsKeysNotReady is returned when a wallet can't hand out a new
// SHRINCS key yet: it first has to find out which keys a wallet of the same
// seed handed out before it, which takes a look at the chain.
var ErrShrincsKeysNotReady = errors.New("wallet is still looking for the " +
	"SHRINCS keys of earlier wallets of its seed")

// The index of the wallet key that a SHRINCS key is derived from holds two
// numbers: the epoch of the key in its upper bits, and the number of the key
// within its epoch and key family in its lower bits.
//
// A wallet picks its epoch once, when it is created, and never hands out a
// key of another epoch. A wallet that is created from the same seed later
// gets a later epoch. That makes its new keys different from every key of
// the wallets before it, whose state counters it doesn't have, and it tells
// the keys apart: a key of another epoch than the one of the wallet is a
// recovered key.
const (
	// shrincsKeyNumberBits is the number of bits of the number of a key
	// within its epoch.
	shrincsKeyNumberBits = 18

	// shrincsEpochBits is the number of bits of an epoch. The index of a
	// wallet key that is not hardened has 31 bits.
	shrincsEpochBits = 31 - shrincsKeyNumberBits

	// MaxShrincsEpoch is the last epoch.
	MaxShrincsEpoch = 1<<shrincsEpochBits - 1

	// MaxShrincsKeyNumber is the last number of a key within an epoch
	// and key family.
	MaxShrincsKeyNumber = 1<<shrincsKeyNumberBits - 1
)

// ShrincsKeyIndex returns the index of the wallet key of a SHRINCS key.
func ShrincsKeyIndex(epoch, number uint32) uint32 {
	return epoch<<shrincsKeyNumberBits | number&MaxShrincsKeyNumber
}

// ShrincsKeyEpoch returns the epoch of the SHRINCS key that is derived from
// the wallet key with the given index.
func ShrincsKeyEpoch(keyIndex uint32) uint32 {
	return keyIndex >> shrincsKeyNumberBits
}

// ShrincsKeyNumber returns the number within its epoch of the SHRINCS key
// that is derived from the wallet key with the given index.
func ShrincsKeyNumber(keyIndex uint32) uint32 {
	return keyIndex & MaxShrincsKeyNumber
}

// shrincsEpochZero is the day of epoch zero.
var shrincsEpochZero = time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)

// ShrincsEpochAt returns the epoch that a wallet which is created at the
// given time starts with: the number of the day. Two wallets of one seed that
// are created on different days have different epochs without knowing of
// each other. A wallet that finds keys of its own or of a later epoch on
// chain moves on to the epoch after them.
func ShrincsEpochAt(t time.Time) uint32 {
	if !t.After(shrincsEpochZero) {
		return 0
	}

	days := t.Sub(shrincsEpochZero) / (24 * time.Hour)

	return uint32(min(int64(days), MaxShrincsEpoch))
}

// StatelessShrincsWitnessType returns the witness type of the same spend
// with a stateless signature, for the witness types of spends that are
// signed with a stateful SHRINCS signature. It returns any other witness
// type as it is.
func StatelessShrincsWitnessType(witnessType WitnessType) WitnessType {
	switch witnessType {
	case ShrincsLocalCommitSpend:
		return ShrincsLocalCommitSpendStateless

	case ShrincsRemoteCommitSpend:
		return ShrincsRemoteCommitSpendStateless

	case ShrincsCommitmentRevoke:
		return ShrincsCommitmentRevokeStateless

	case ShrincsWalletSpend:
		return ShrincsWalletSpendStateless

	default:
		return witnessType
	}
}

// StatefulShrincsWitnessType is the reverse of StatelessShrincsWitnessType.
func StatefulShrincsWitnessType(witnessType WitnessType) WitnessType {
	switch witnessType {
	case ShrincsLocalCommitSpendStateless:
		return ShrincsLocalCommitSpend

	case ShrincsRemoteCommitSpendStateless:
		return ShrincsRemoteCommitSpend

	case ShrincsCommitmentRevokeStateless:
		return ShrincsCommitmentRevoke

	case ShrincsWalletSpendStateless:
		return ShrincsWalletSpend

	default:
		return witnessType
	}
}

// ShrincsWitnessType returns the witness type to estimate a spend with that
// is signed by a SHRINCS key whose counter the signer keeps: the given type
// if the key makes a stateful signature next, and the type of the same spend
// with a stateless signature if its stateful signatures are used up or it is
// a recovered key. The fee of a spend is estimated from its witness type, and
// a stateless signature is several times the size of a stateful one.
//
// The state is the one of the moment. A key that runs out of stateful
// signatures later still signs, with a signature that is larger than the
// estimate.
func ShrincsWitnessType(signer Signer, keyLoc keychain.KeyLocator,
	treeDepth uint8, witnessType StandardWitnessType) StandardWitnessType {

	shrincsSigner, ok := signer.(ShrincsSigner)
	if !ok {
		return witnessType
	}

	state, err := shrincsSigner.ShrincsKeyState(keyLoc, treeDepth)
	if err != nil || state.Stateful() {
		return witnessType
	}

	stateless, _ := StatelessShrincsWitnessType(
		witnessType,
	).(StandardWitnessType)

	return stateless
}
