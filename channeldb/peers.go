package channeldb

import (
	"bytes"
	"errors"
	"fmt"
	"time"

	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/routing/route"
)

var (
	// peersBucket is the name of a top level bucket in which we store
	// information about our peers. Information for different peers is
	// stored in buckets keyed by their public key.
	//
	//
	// peers-bucket
	//      |
	//      |-- <peer-pubkey>
	//      |        |--flap-count-key: <ts><flap count>
	//      |        |--peer-storage-key: <blob>
	//      |
	//      |-- <peer-pubkey>
	//      |        |--flap-count-key: <ts><flap count>
	peersBucket = []byte("peers-bucket")

	// flapCountKey is a key used in the peer pubkey sub-bucket that stores
	// the timestamp of a peer's last flap count and its all time flap
	// count.
	flapCountKey = []byte("flap-count")

	// peerStorageKey is a key used in the peer pubkey sub-bucket that
	// stores the latest blob the peer asked us to keep for it with a
	// peer_storage message.
	peerStorageKey = []byte("peer-storage")
)

var (
	// ErrNoPeerBucket is returned when we try to read entries for a peer
	// that is not tracked.
	ErrNoPeerBucket = errors.New("peer bucket not found")

	// ErrNoPeerStorage is returned when we don't hold a blob for a peer.
	ErrNoPeerStorage = errors.New("no peer storage blob")
)

// FlapCount contains information about a peer's flap count.
type FlapCount struct {
	// Count provides the total flap count for a peer.
	Count uint32

	// LastFlap is the timestamp of the last flap recorded for a peer.
	LastFlap time.Time
}

// WriteFlapCounts writes the flap count for a set of peers to disk, creating a
// bucket for the peer's pubkey if necessary. Note that this function overwrites
// the current value.
func (d *DB) WriteFlapCounts(flapCounts map[route.Vertex]*FlapCount) error {
	// Exit early if there are no updates.
	if len(flapCounts) == 0 {
		log.Debugf("No flap counts to write, skipped db update")
		return nil
	}

	return kvdb.Update(d, func(tx kvdb.RwTx) error {
		// Run through our set of flap counts and record them for
		// each peer, creating a bucket for the peer pubkey if required.
		for peer, flapCount := range flapCounts {
			peers := tx.ReadWriteBucket(peersBucket)

			peerBucket, err := peers.CreateBucketIfNotExists(
				peer[:],
			)
			if err != nil {
				return err
			}

			var b bytes.Buffer
			err = serializeTime(&b, flapCount.LastFlap)
			if err != nil {
				return err
			}

			if err = WriteElement(&b, flapCount.Count); err != nil {
				return err
			}

			err = peerBucket.Put(flapCountKey, b.Bytes())
			if err != nil {
				return err
			}
		}

		return nil
	}, func() {})
}

// ReadFlapCount attempts to read the flap count for a peer, failing if the
// peer is not found or we do not have flap count stored.
func (d *DB) ReadFlapCount(pubkey route.Vertex) (*FlapCount, error) {
	var flapCount FlapCount

	if err := kvdb.View(d, func(tx kvdb.RTx) error {
		peers := tx.ReadBucket(peersBucket)

		peerBucket := peers.NestedReadBucket(pubkey[:])
		if peerBucket == nil {
			return ErrNoPeerBucket
		}

		flapBytes := peerBucket.Get(flapCountKey)
		if flapBytes == nil {
			return fmt.Errorf("flap count not recorded for: %v",
				pubkey)
		}

		var (
			err error
			r   = bytes.NewReader(flapBytes)
		)

		flapCount.LastFlap, err = deserializeTime(r)
		if err != nil {
			return err
		}

		return ReadElements(r, &flapCount.Count)
	}, func() {
		flapCount = FlapCount{}
	}); err != nil {
		return nil, err
	}

	return &flapCount, nil
}

// StorePeerStorage stores the blob a peer asked us to keep for it, replacing
// any blob we already hold for that peer.
func (d *DB) StorePeerStorage(pubkey route.Vertex, blob []byte) error {
	return kvdb.Update(d, func(tx kvdb.RwTx) error {
		peers := tx.ReadWriteBucket(peersBucket)

		peerBucket, err := peers.CreateBucketIfNotExists(pubkey[:])
		if err != nil {
			return err
		}

		return peerBucket.Put(peerStorageKey, blob)
	}, func() {})
}

// FetchPeerStorage returns the blob we keep for a peer. ErrNoPeerStorage is
// returned if we don't hold one.
func (d *DB) FetchPeerStorage(pubkey route.Vertex) ([]byte, error) {
	var blob []byte

	err := kvdb.View(d, func(tx kvdb.RTx) error {
		peers := tx.ReadBucket(peersBucket)

		peerBucket := peers.NestedReadBucket(pubkey[:])
		if peerBucket == nil {
			return ErrNoPeerStorage
		}

		stored := peerBucket.Get(peerStorageKey)
		if stored == nil {
			return ErrNoPeerStorage
		}

		blob = bytes.Clone(stored)

		return nil
	}, func() {
		blob = nil
	})
	if err != nil {
		return nil, err
	}

	return blob, nil
}

// DeletePeerStorage removes the blob we keep for a peer. It is not an error if
// we don't hold one.
func (d *DB) DeletePeerStorage(pubkey route.Vertex) error {
	return kvdb.Update(d, func(tx kvdb.RwTx) error {
		peers := tx.ReadWriteBucket(peersBucket)

		peerBucket := peers.NestedReadWriteBucket(pubkey[:])
		if peerBucket == nil {
			return nil
		}

		return peerBucket.Delete(peerStorageKey)
	}, func() {})
}

// FetchPeerStorageOwners returns the peers we keep a blob for.
func (d *DB) FetchPeerStorageOwners() ([]route.Vertex, error) {
	var owners []route.Vertex

	err := kvdb.View(d, func(tx kvdb.RTx) error {
		peers := tx.ReadBucket(peersBucket)

		return peers.ForEach(func(k, v []byte) error {
			// Every peer is a nested bucket, so its value is nil.
			if v != nil || len(k) != len(route.Vertex{}) {
				return nil
			}

			peerBucket := peers.NestedReadBucket(k)
			if peerBucket == nil ||
				peerBucket.Get(peerStorageKey) == nil {

				return nil
			}

			var owner route.Vertex
			copy(owner[:], k)
			owners = append(owners, owner)

			return nil
		})
	}, func() {
		owners = nil
	})
	if err != nil {
		return nil, err
	}

	return owners, nil
}
