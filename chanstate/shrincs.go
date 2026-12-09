package chanstate

import (
	"encoding/binary"
	"fmt"

	"github.com/btcsuite/btcd/shrincs"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/kvdb"
)

// shrincsFundingSize is the size of a serialized ShrincsFunding. For the
// funding keys: the key family (4), the key index (4), the local key (48),
// the remote key (48), the tree depth (1) and the next state counter (8).
// For the commitment keys: the key family (4), the key index (4), the local
// key (48) and the remote key (48).
const shrincsFundingSize = 4 + 4 + 2*shrincs.PublicKeySize + 1 + 8 +
	4 + 4 + 2*shrincs.PublicKeySize

// shrincsRevHashSize is the size of a revocation hash.
const shrincsRevHashSize = 32

// shrincsRevHashesKey stores the revocation hashes of the remote party of a
// channel: the one of its current commitment, followed by the one of its next
// commitment once that is known. It is written with the revocation state of
// the channel.
var shrincsRevHashesKey = []byte("shrincs-rev-hashes-key")

// shrincsCounterKey stores the next unused state counter of the local SHRINCS
// funding key of a channel. It is written in the same database transaction
// as every commitment signature that uses a counter.
var shrincsCounterKey = []byte("shrincs-counter-key")

// ShrincsFunding holds the SHRINCS keys of a channel whose funding output
// both parties spend with a SHRINCS signature each.
type ShrincsFunding struct {
	// LocalKeyLoc locates the wallet key that the seed of the local
	// SHRINCS key is derived from.
	LocalKeyLoc keychain.KeyLocator

	// LocalKey is the local SHRINCS public key.
	LocalKey [shrincs.PublicKeySize]byte

	// RemoteKey is the SHRINCS public key of the remote party.
	RemoteKey [shrincs.PublicKeySize]byte

	// TreeDepth is the depth of the balanced stateful tree of the local
	// key. The key makes 2^TreeDepth stateful signatures, and stateless
	// signatures after that.
	TreeDepth uint8

	// NextCounter is the next unused state counter of the local key. A
	// counter must never sign two different messages, so the counter is
	// persisted before a signature that uses it leaves the node.
	NextCounter uint64

	// LocalCommitKeyLoc locates the wallet key that the seed of the local
	// SHRINCS commitment key is derived from. The signer keeps the state
	// counter of that key.
	LocalCommitKeyLoc keychain.KeyLocator

	// LocalCommitKey is the local SHRINCS commitment key. Our outputs on
	// the commitment transactions of both parties pay to it, and it
	// spends the to_local output of a commitment that the remote party
	// has revoked.
	LocalCommitKey [shrincs.PublicKeySize]byte

	// RemoteCommitKey is the SHRINCS commitment key of the remote party.
	RemoteCommitKey [shrincs.PublicKeySize]byte

	// RemoteRevHash is the revocation hash of the current commitment of
	// the remote party: the hash of the per commitment secret that it
	// reveals to revoke that commitment. It goes with the
	// RemoteCurrentRevocation of the channel.
	RemoteRevHash [shrincsRevHashSize]byte

	// RemoteNextRevHash is the revocation hash of the next commitment of
	// the remote party. It goes with the RemoteNextRevocation of the
	// channel, and is unknown when that is.
	RemoteNextRevHash fn.Option[[shrincsRevHashSize]byte]
}

// Copy returns a copy of the SHRINCS funding state.
func (s *ShrincsFunding) Copy() *ShrincsFunding {
	if s == nil {
		return nil
	}
	clone := *s

	return &clone
}

// encodeShrincsFunding serializes the SHRINCS funding state.
func encodeShrincsFunding(s *ShrincsFunding) []byte {
	b := make([]byte, 0, shrincsFundingSize)
	b = binary.BigEndian.AppendUint32(b, uint32(s.LocalKeyLoc.Family))
	b = binary.BigEndian.AppendUint32(b, s.LocalKeyLoc.Index)
	b = append(b, s.LocalKey[:]...)
	b = append(b, s.RemoteKey[:]...)
	b = append(b, s.TreeDepth)
	b = binary.BigEndian.AppendUint64(b, s.NextCounter)
	b = binary.BigEndian.AppendUint32(
		b, uint32(s.LocalCommitKeyLoc.Family),
	)
	b = binary.BigEndian.AppendUint32(b, s.LocalCommitKeyLoc.Index)
	b = append(b, s.LocalCommitKey[:]...)

	return append(b, s.RemoteCommitKey[:]...)
}

// decodeShrincsFunding parses a serialized SHRINCS funding state.
func decodeShrincsFunding(b []byte) (*ShrincsFunding, error) {
	if len(b) != shrincsFundingSize {
		return nil, fmt.Errorf("invalid shrincs funding state of %d "+
			"bytes", len(b))
	}

	var s ShrincsFunding
	s.LocalKeyLoc.Family = keychain.KeyFamily(binary.BigEndian.Uint32(b))
	s.LocalKeyLoc.Index = binary.BigEndian.Uint32(b[4:])
	copy(s.LocalKey[:], b[8:])
	copy(s.RemoteKey[:], b[8+shrincs.PublicKeySize:])
	s.TreeDepth = b[8+2*shrincs.PublicKeySize]
	s.NextCounter = binary.BigEndian.Uint64(b[9+2*shrincs.PublicKeySize:])

	b = b[17+2*shrincs.PublicKeySize:]
	s.LocalCommitKeyLoc.Family = keychain.KeyFamily(
		binary.BigEndian.Uint32(b),
	)
	s.LocalCommitKeyLoc.Index = binary.BigEndian.Uint32(b[4:])
	copy(s.LocalCommitKey[:], b[8:])
	copy(s.RemoteCommitKey[:], b[8+shrincs.PublicKeySize:])

	return &s, nil
}

// putShrincsRevHashes stores the revocation hashes of the remote party of a
// channel with SHRINCS funding keys. It is called wherever the revocation
// state of the channel is written, in the same database transaction.
func putShrincsRevHashes(chanBucket kvdb.RwBucket, channel *OpenChannel) error {
	if channel.ShrincsFunding == nil {
		return nil
	}

	hashes := make([]byte, 0, 2*shrincsRevHashSize)
	hashes = append(hashes, channel.ShrincsFunding.RemoteRevHash[:]...)
	channel.ShrincsFunding.RemoteNextRevHash.WhenSome(
		func(next [shrincsRevHashSize]byte) {
			hashes = append(hashes, next[:]...)
		},
	)

	return chanBucket.Put(shrincsRevHashesKey, hashes)
}

// fetchShrincsRevHashes reads the revocation hashes of the remote party into
// a channel with SHRINCS funding keys.
func fetchShrincsRevHashes(chanBucket kvdb.RBucket,
	channel *OpenChannel) error {

	if channel.ShrincsFunding == nil {
		return nil
	}

	hashes := chanBucket.Get(shrincsRevHashesKey)
	switch len(hashes) {
	case shrincsRevHashSize:
		copy(channel.ShrincsFunding.RemoteRevHash[:], hashes)
		channel.ShrincsFunding.RemoteNextRevHash =
			fn.None[[shrincsRevHashSize]byte]()

	case 2 * shrincsRevHashSize:
		copy(channel.ShrincsFunding.RemoteRevHash[:], hashes)

		var next [shrincsRevHashSize]byte
		copy(next[:], hashes[shrincsRevHashSize:])
		channel.ShrincsFunding.RemoteNextRevHash = fn.Some(next)

	default:
		return fmt.Errorf("invalid shrincs revocation hashes of %d "+
			"bytes", len(hashes))
	}

	return nil
}

// Capacity returns the number of stateful signatures that the local SHRINCS
// funding key makes over its lifetime: one for every one-time key of its
// tree.
func (s *ShrincsFunding) Capacity() uint64 {
	return uint64(1) << s.TreeDepth
}

// ErrNoShrincsFunding is returned when a SHRINCS operation is attempted on a
// channel without SHRINCS funding keys.
var ErrNoShrincsFunding = fmt.Errorf("channel has no shrincs funding keys")

// storedShrincsCounter returns the state counter stored for a channel, and
// whether one is stored.
func storedShrincsCounter(chanBucket kvdb.RBucket) (uint64, bool) {
	counterBytes := chanBucket.Get(shrincsCounterKey)
	if len(counterBytes) != 8 {
		return 0, false
	}

	return binary.BigEndian.Uint64(counterBytes), true
}

// putShrincsCounter stores a state counter for a channel.
func putShrincsCounter(chanBucket kvdb.RwBucket, counter uint64) error {
	var counterBytes [8]byte
	binary.BigEndian.PutUint64(counterBytes[:], counter)

	return chanBucket.Put(shrincsCounterKey, counterBytes[:])
}

// PutShrincsCounter stores the next unused state counter of the local
// SHRINCS funding key of a channel, if the channel has one. The stored
// counter never moves backwards: the channel info is written from copies of
// the channel that may have an older counter than the database.
func PutShrincsCounter(chanBucket kvdb.RwBucket, channel *OpenChannel) error {
	if channel.ShrincsFunding == nil {
		return nil
	}

	counter := channel.ShrincsFunding.NextCounter
	if stored, ok := storedShrincsCounter(chanBucket); ok {
		if stored >= counter {
			channel.ShrincsFunding.NextCounter = stored
			return nil
		}
	}

	return putShrincsCounter(chanBucket, counter)
}

// ReserveShrincsCounter takes the next unused state counter of the local
// SHRINCS funding key of a channel, and stores the counter after it in the
// same database transaction. The stored counter is the one that counts: the
// copy of the channel in memory may be behind it.
func ReserveShrincsCounter(chanBucket kvdb.RwBucket,
	channel *OpenChannel) (uint64, error) {

	if channel.ShrincsFunding == nil {
		return 0, ErrNoShrincsFunding
	}

	counter := channel.ShrincsFunding.NextCounter
	if stored, ok := storedShrincsCounter(chanBucket); ok {
		counter = max(counter, stored)
	}

	if err := putShrincsCounter(chanBucket, counter+1); err != nil {
		return 0, err
	}
	channel.ShrincsFunding.NextCounter = counter + 1

	return counter, nil
}

// fetchShrincsCounter reads the stored state counter into the channel. The
// stored counter wins over the one in the channel info, which is not written
// with every signature. A counter never moves backwards.
func fetchShrincsCounter(chanBucket kvdb.RBucket, channel *OpenChannel) {
	if channel.ShrincsFunding == nil {
		return
	}

	stored, ok := storedShrincsCounter(chanBucket)
	if ok && stored > channel.ShrincsFunding.NextCounter {
		channel.ShrincsFunding.NextCounter = stored
	}
}
