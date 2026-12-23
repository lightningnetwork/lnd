package htlcswitch

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/htlcswitch/hop"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

const (
	cltv uint32 = 100000
)

// startup sets up the DecayedLog and possibly the garbage collector.
func startup(dbPath string, notifier bool) (sphinx.ReplayLog,
	*mock.ChainNotifier, *sphinx.HashPrefix, func(), error) {

	cfg := &kvdb.BoltConfig{
		DBTimeout: time.Second,
	}
	backend, err := NewBoltBackendCreator(dbPath, "sphinxreplay.db")(cfg)
	if err != nil {
		return nil, nil, nil, nil, fmt.Errorf("unable to create temporary "+
			"decayed log db: %v", err)
	}

	var log sphinx.ReplayLog
	var chainNotifier *mock.ChainNotifier
	if notifier {

		// Create the MockNotifier which triggers the garbage collector
		chainNotifier = &mock.ChainNotifier{
			SpendChan: make(chan *chainntnfs.SpendDetail),
			EpochChan: make(chan *chainntnfs.BlockEpoch, 1),
			ConfChan:  make(chan *chainntnfs.TxConfirmation),
		}

		// Initialize the DecayedLog object
		log = NewDecayedLog(backend, chainNotifier)
	} else {
		// Initialize the DecayedLog object
		log = NewDecayedLog(backend, nil)
	}

	// Open the channeldb (start the garbage collector)
	err = log.Start()
	if err != nil {
		return nil, nil, nil, nil, err
	}

	// Create a HashPrefix identifier for a packet. Instead of actually
	// generating an ECDH secret and hashing it, simulate with random bytes.
	// This is used as a key to retrieve the cltv value.
	var hashedSecret sphinx.HashPrefix
	_, err = rand.Read(hashedSecret[:])
	if err != nil {
		return nil, nil, nil, nil, err
	}

	stop := func() {
		_ = log.Stop()
		backend.Close()
	}

	return log, chainNotifier, &hashedSecret, stop, nil
}

// waitForGC blocks until the garbage collector has finished processing every
// block epoch sent on the notifier before the call. The garbage collector takes
// one epoch at a time from EpochChan, which buffers a single epoch. The second
// send below therefore only completes once the garbage collector has taken the
// first extra epoch, which it does only after the pass for the given height
// has returned.
func waitForGC(notifier *mock.ChainNotifier, height int32) {
	notifier.EpochChan <- &chainntnfs.BlockEpoch{Height: height + 1}
	notifier.EpochChan <- &chainntnfs.BlockEpoch{Height: height + 2}
}

// TestDecayedLogGarbageCollector tests the ability of the garbage collector
// to delete expired cltv values every time a block is received. Expired cltv
// values are cltv values that are < current block height.
func TestDecayedLogGarbageCollector(t *testing.T) {
	t.Parallel()

	dbPath := t.TempDir()

	d, notifier, hashedSecret, _, err := startup(dbPath, true)
	require.NoError(t, err, "Unable to start up DecayedLog")
	t.Cleanup(func() {
		require.NoError(t, d.Stop())
	})

	// Store <hashedSecret, cltv> in the sharedHashBucket.
	err = d.Put(hashedSecret, cltv)
	require.NoError(t, err, "Unable to store in channeldb")

	// Send block notifications to garbage collector. The garbage collector
	// should remove the entry by block 100001.

	// Send block 100000
	notifier.EpochChan <- &chainntnfs.BlockEpoch{
		Height: 100000,
	}

	// Assert that hashedSecret is still in the sharedHashBucket
	val, err := d.Get(hashedSecret)
	require.NoError(t, err, "Get failed - received an error upon Get")

	if val != cltv {
		t.Fatalf("GC incorrectly deleted CLTV")
	}

	// Send block 100001 (expiry block)
	notifier.EpochChan <- &chainntnfs.BlockEpoch{
		Height: 100001,
	}

	// Wait for the garbage collector to finish processing the block.
	waitForGC(notifier, 100001)

	// Assert that hashedSecret is not in the sharedHashBucket
	_, err = d.Get(hashedSecret)
	if err == nil {
		t.Fatalf("CLTV was not deleted")
	}
	if err != sphinx.ErrLogEntryNotFound {
		t.Fatalf("Get failed - received unexpected error upon Get: %v", err)
	}
}

// TestDecayedLogPersistentGarbageCollector tests the persistence property of
// the garbage collector. The garbage collector will be restarted immediately and
// a block that expires the stored CLTV value will be sent to the ChainNotifier.
// We test that this causes the <hashedSecret, CLTV> pair to be deleted even
// on GC restarts.
func TestDecayedLogPersistentGarbageCollector(t *testing.T) {
	t.Parallel()

	dbPath := t.TempDir()

	d, _, hashedSecret, stop, err := startup(dbPath, true)
	require.NoError(t, err, "Unable to start up DecayedLog")
	t.Cleanup(func() {
		require.NoError(t, d.Stop())
	})

	// Store <hashedSecret, cltv> in the sharedHashBucket
	if err = d.Put(hashedSecret, cltv); err != nil {
		t.Fatalf("Unable to store in channeldb: %v", err)
	}

	// The hash prefix should be retrievable from the decayed log.
	_, err = d.Get(hashedSecret)
	if err != nil {
		t.Fatalf("Get failed - received unexpected error upon Get: %v", err)
	}

	// Shut down DecayedLog and the garbage collector along with it.
	stop()

	d2, notifier2, _, _, err := startup(dbPath, true)
	require.NoError(t, err, "Unable to restart DecayedLog")
	t.Cleanup(func() {
		require.NoError(t, d2.Stop())
	})

	// Check that the hash prefix still exists in the new db instance.
	_, err = d2.Get(hashedSecret)
	if err != nil {
		t.Fatalf("Get failed - received unexpected error upon Get: %v", err)
	}

	// Send a block notification to the garbage collector that expires
	// the stored CLTV.
	notifier2.EpochChan <- &chainntnfs.BlockEpoch{
		Height: int32(100001),
	}

	// Wait for the garbage collector to finish processing the block.
	waitForGC(notifier2, 100001)

	// Assert that hashedSecret is not in the sharedHashBucket
	_, err = d2.Get(hashedSecret)
	if err != sphinx.ErrLogEntryNotFound {
		t.Fatalf("Get failed - received unexpected error upon Get: %v", err)
	}
}

// TestDecayedLogInsertionAndRetrieval inserts a cltv value into the
// sharedHashBucket and then deletes it and finally asserts that we can no
// longer retrieve it.
func TestDecayedLogInsertionAndDeletion(t *testing.T) {
	t.Parallel()

	dbPath := t.TempDir()

	d, _, hashedSecret, _, err := startup(dbPath, false)
	require.NoError(t, err, "Unable to start up DecayedLog")
	t.Cleanup(func() {
		require.NoError(t, d.Stop())
	})

	// Store <hashedSecret, cltv> in the sharedHashBucket.
	err = d.Put(hashedSecret, cltv)
	require.NoError(t, err, "Unable to store in channeldb")

	// Delete hashedSecret from the sharedHashBucket.
	err = d.Delete(hashedSecret)
	require.NoError(t, err, "Unable to delete from channeldb")

	// Assert that hashedSecret is not in the sharedHashBucket
	_, err = d.Get(hashedSecret)
	if err == nil {
		t.Fatalf("CLTV was not deleted")
	}
	if err != sphinx.ErrLogEntryNotFound {
		t.Fatalf("Get failed - received unexpected error upon Get: %v", err)
	}
}

// TestDecayedLogStartAndStop tests for persistence. The DecayedLog is started,
// a cltv value is stored in the sharedHashBucket, and then it the DecayedLog
// is stopped. The DecayedLog is then started up again and we test that the
// cltv value is indeed still stored in the sharedHashBucket. We then delete
// the cltv value and check that it persists upon startup.
func TestDecayedLogStartAndStop(t *testing.T) {
	t.Parallel()

	dbPath := t.TempDir()

	d, _, hashedSecret, stop, err := startup(dbPath, false)
	require.NoError(t, err, "Unable to start up DecayedLog")
	t.Cleanup(func() {
		require.NoError(t, d.Stop())
	})

	// Store <hashedSecret, cltv> in the sharedHashBucket.
	err = d.Put(hashedSecret, cltv)
	require.NoError(t, err, "Unable to store in channeldb")

	// Shutdown the DecayedLog's channeldb
	stop()

	d2, _, hashedSecret2, stop, err := startup(dbPath, false)
	require.NoError(t, err, "Unable to restart DecayedLog")
	t.Cleanup(func() {
		require.NoError(t, d2.Stop())
	})

	// Retrieve the stored cltv value given the hashedSecret key.
	value, err := d2.Get(hashedSecret)
	require.NoError(t, err, "Unable to retrieve from channeldb")

	// Check that the original cltv value matches the retrieved cltv
	// value.
	if cltv != value {
		t.Fatalf("Value retrieved doesn't match value stored")
	}

	// Delete hashedSecret from sharedHashBucket
	err = d2.Delete(hashedSecret2)
	require.NoError(t, err, "Unable to delete from channeldb")

	// Shutdown the DecayedLog's channeldb
	stop()

	d3, _, hashedSecret3, _, err := startup(dbPath, false)
	require.NoError(t, err, "Unable to restart DecayedLog")
	t.Cleanup(func() {
		require.NoError(t, d3.Stop())
	})

	// Assert that hashedSecret is not in the sharedHashBucket
	_, err = d3.Get(hashedSecret3)
	if err == nil {
		t.Fatalf("CLTV was not deleted")
	}
	if err != sphinx.ErrLogEntryNotFound {
		t.Fatalf("Get failed - received unexpected error upon Get: %v", err)
	}
}

// TestDecayedLogStorageAndRetrieval stores a cltv value and then retrieves it
// via the nested sharedHashBucket and finally asserts that the original stored
// and retrieved cltv values are equal.
func TestDecayedLogStorageAndRetrieval(t *testing.T) {
	t.Parallel()

	dbPath := t.TempDir()

	d, _, hashedSecret, _, err := startup(dbPath, false)
	require.NoError(t, err, "Unable to start up DecayedLog")
	t.Cleanup(func() {
		require.NoError(t, d.Stop())
	})

	// Store <hashedSecret, cltv> in the sharedHashBucket
	err = d.Put(hashedSecret, cltv)
	require.NoError(t, err, "Unable to store in channeldb")

	// Retrieve the stored cltv value given the hashedSecret key.
	value, err := d.Get(hashedSecret)
	require.NoError(t, err, "Unable to retrieve from channeldb")

	// If the original cltv value does not match the value retrieved,
	// then the test failed.
	if cltv != value {
		t.Fatalf("Value retrieved doesn't match value stored")
	}
}

// TestDecayedLogPutBatchIdempotent asserts that writing the same batch again
// after a restart doesn't report its own entries as replays, while entries that
// were written by anything else are still detected.
func TestDecayedLogPutBatchIdempotent(t *testing.T) {
	t.Parallel()

	dbPath := t.TempDir()

	d, _, legacyHash, stop, err := startup(dbPath, false)
	require.NoError(t, err)

	// putBatch writes the hashes as a single batch and returns the replays.
	putBatch := func(log sphinx.ReplayLog, id []byte,
		hashes ...*sphinx.HashPrefix) *sphinx.ReplaySet {

		batch := sphinx.NewBatch(id)
		for i, hash := range hashes {
			err := batch.Put(uint16(i), hash, cltv+uint32(i))
			require.NoError(t, err)
		}

		replays, err := log.PutBatch(batch)
		require.NoError(t, err)

		return replays
	}

	var (
		id1, id2 = []byte("batch-1"), []byte("batch-2")
		hash1    = &sphinx.HashPrefix{1}
		hash2    = &sphinx.HashPrefix{2}
		hash3    = &sphinx.HashPrefix{3}
	)

	// Entries without a batch ID have the format of older versions.
	require.NoError(t, d.Put(legacyHash, cltv))

	// The first batch contains a replay of the legacy entry, and a
	// duplicate of its own first entry.
	assertFirstBatch := func(log sphinx.ReplayLog) {
		replays := putBatch(log, id1, hash1, hash2, legacyHash, hash1)
		require.Equal(t, 2, replays.Size())
		require.True(t, replays.Contains(2))
		require.True(t, replays.Contains(3))
	}
	assertFirstBatch(d)

	// Restart the log and write the same batch again. The result must not
	// change.
	stop()
	d, _, _, stop, err = startup(dbPath, false)
	require.NoError(t, err)
	t.Cleanup(stop)
	assertFirstBatch(d)

	// Each entry must have kept its own CLTV.
	for i, hash := range []*sphinx.HashPrefix{hash1, hash2} {
		value, err := d.Get(hash)
		require.NoError(t, err)
		require.Equal(t, cltv+uint32(i), value)
	}

	// The same hash in a different batch is a replay, also when that batch
	// is written twice.
	for range 2 {
		replays := putBatch(d, id2, hash3, hash1)
		require.Equal(t, 1, replays.Size())
		require.True(t, replays.Contains(1))
	}

	// A batch without an ID must not match entries without a batch ID.
	replays := putBatch(d, nil, legacyHash)
	require.True(t, replays.Contains(0))
}

// TestChannelLinkRestartAfterReplayLogCommit asserts that a link forwards an
// HTLC if lnd stopped after the HTLC's onion was committed to the replay log,
// but before its forwarding package was marked as processed. The same onion in
// another forwarding package must still be rejected.
func TestChannelLinkRestartAfterReplayLogCommit(t *testing.T) {
	t.Parallel()

	harness, err := newSingleLinkTestHarness(
		t, btcutil.SatoshiPerBitcoin*5, 0,
	)
	require.NoError(t, err)
	require.IsType(t, &channelLink{}, harness.aliceLink)
	//nolint:forcetypeassert
	link := harness.aliceLink.(*channelLink)
	t.Cleanup(func() { link.cg.Quit() })
	link.mailBox = newMemoryMailBox(&mailBoxConfig{})

	// Create a real onion that asks our node to forward the HTLC.
	nodeKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	nextKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	sessionKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	hopData := &sphinx.HopData{
		ForwardAmount: 10000,
		OutgoingCltv:  testStartingHeight + 30,
	}
	binary.BigEndian.PutUint64(hopData.NextAddress[:], 1)
	payload, err := sphinx.NewLegacyHopPayload(hopData)
	require.NoError(t, err)
	finalPayload, err := sphinx.NewLegacyHopPayload(&sphinx.HopData{})
	require.NoError(t, err)

	path := sphinx.PaymentPath{
		{NodePub: *nodeKey.PubKey(), HopPayload: payload},
		{NodePub: *nextKey.PubKey(), HopPayload: finalPayload},
	}
	add := &lnwire.UpdateAddHTLC{
		Amount:      11000,
		Expiry:      testStartingHeight + 40,
		PaymentHash: [32]byte{1},
	}
	packet, err := sphinx.NewOnionPacket(
		&path, sessionKey, add.PaymentHash[:],
		sphinx.DeterministicPacketFiller,
	)
	require.NoError(t, err)
	var onion bytes.Buffer
	require.NoError(t, packet.Encode(&onion))
	copy(add.OnionBlob[:], onion.Bytes())

	// Store the onion in two locked-in forwarding packages.
	db := testChannelStateDB(t, link.channel).GetParentDB()
	packager := channeldb.NewChannelPackager(link.ShortChanID())
	for height := uint64(1); height <= 2; height++ {
		pkg := channeldb.NewFwdPkg(
			link.ShortChanID(), height,
			[]channeldb.LogUpdate{{UpdateMsg: add}}, nil,
		)
		require.NoError(t, kvdb.Update(db, func(tx kvdb.RwTx) error {
			return packager.AddFwdPkg(tx, pkg)
		}, func() {}))
	}
	pkgs, err := link.channel.LoadFwdPkgs()
	require.NoError(t, err)
	require.Len(t, pkgs, 2)

	// newProcessor opens the replay log, as done on startup.
	dbPath := t.TempDir()
	newProcessor := func() (*hop.OnionProcessor, func()) {
		replayLog, _, _, stop, err := startup(dbPath, false)
		require.NoError(t, err)

		return hop.NewOnionProcessor(sphinx.NewRouter(
			&sphinx.PrivKeyECDH{PrivKey: nodeKey}, replayLog,
		)), stop
	}

	// Commit the onion of the first package to the replay log, and stop
	// before the package is marked as processed.
	processor, stop := newProcessor()
	resps, err := processor.DecodeHopIterators(
		pkgs[0].ID(), []hop.DecodeHopIteratorRequest{{
			OnionReader:    bytes.NewReader(add.OnionBlob[:]),
			RHash:          add.PaymentHash[:],
			IncomingCltv:   add.Expiry,
			IncomingAmount: add.Amount,
		}}, false,
	)
	require.NoError(t, err)
	require.Len(t, resps, 1)
	require.Equal(t, lnwire.CodeNone, resps[0].FailCode)
	stop()

	// After the restart, only the first package must be forwarded.
	processor, stop = newProcessor()
	t.Cleanup(stop)
	link.cfg.DecodeHopIterators = processor.DecodeHopIterators

	var packets []*htlcPacket
	link.cfg.ForwardPackets = func(_ <-chan struct{}, _ bool,
		batch ...*htlcPacket) error {

		packets = append(packets, batch...)

		return nil
	}

	require.Equal(t, channeldb.FwdStateLockedIn, pkgs[0].State)
	link.processRemoteAdds(pkgs[0])
	require.Len(t, packets, 1)
	require.True(t, pkgs[0].FwdFilter.Contains(0))

	link.processRemoteAdds(pkgs[1])
	require.Len(t, packets, 1)
	require.False(t, pkgs[1].FwdFilter.Contains(0))
}
