package wtdb

import (
	"encoding/binary"
	"errors"
	"sync"
	"testing"

	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/watchtower/blob"
	"github.com/lightningnetwork/lnd/watchtower/wtpolicy"
	"github.com/stretchr/testify/require"
)

func openReservationBackend(t *testing.T, dbDir string) kvdb.Backend {
	t.Helper()

	bdb, err := NewBoltBackendCreator(
		true, dbDir, "watchtower.db",
	)(&kvdb.BoltConfig{DBTimeout: kvdb.DefaultDBTimeout})
	require.NoError(t, err)

	return bdb
}

func reservationSession(id uint32, maxUpdates uint16) *SessionInfo {
	var sessionID SessionID
	binary.BigEndian.PutUint32(sessionID[len(sessionID)-4:], id)

	return &SessionInfo{
		ID: sessionID,
		Policy: wtpolicy.Policy{
			TxPolicy: wtpolicy.TxPolicy{
				BlobType:     blob.TypeAltruistAnchorCommit,
				SweepFeeRate: wtpolicy.DefaultSweepFeeRate,
			},
			MaxUpdates: maxUpdates,
		},
	}
}

func assertReservedUpdates(t *testing.T, db *TowerDB, expected uint64) {
	t.Helper()

	var reserved uint64
	err := kvdb.View(db.db, func(tx kvdb.RTx) error {
		var err error
		reserved, err = getReservedUpdates(tx)
		return err
	}, func() {
		reserved = 0
	})
	require.NoError(t, err)
	require.Equal(t, expected, reserved)
}

func setReservedUpdates(t *testing.T, db *TowerDB, reserved uint64) {
	t.Helper()

	err := kvdb.Update(db.db, func(tx kvdb.RwTx) error {
		return putReservedUpdates(tx, reserved)
	}, func() {})
	require.NoError(t, err)
}

func reservationBlob(t *testing.T, session *SessionInfo) []byte {
	t.Helper()

	commitType, err := session.Policy.BlobType.CommitmentType(nil)
	require.NoError(t, err)
	kit, err := commitType.EmptyJusticeKit()
	require.NoError(t, err)

	return make([]byte, blob.Size(kit))
}

// TestTowerDBDefaultReservationBudget verifies that the default reservation
// budget rejects a session that would exceed the global limit.
func TestTowerDBDefaultReservationBudget(t *testing.T) {
	t.Parallel()

	bdb := openReservationBackend(t, t.TempDir())
	db, err := OpenTowerDB(bdb)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	const maxUpdates = ^uint16(0)
	const maxSessions = DefaultMaxReservedUpdates / uint64(maxUpdates)
	for i := range maxSessions {
		require.NoError(t, db.InsertSessionInfo(
			reservationSession(uint32(i), maxUpdates),
		))
	}

	err = db.InsertSessionInfo(
		reservationSession(uint32(maxSessions), maxUpdates),
	)
	require.ErrorIs(t, err, ErrSessionReservationExhausted)
}

// TestTowerDBReservationOptionRejectsZero verifies that the configurable
// reservation budget has no unlimited zero sentinel.
func TestTowerDBReservationOptionRejectsZero(t *testing.T) {
	t.Parallel()

	bdb := openReservationBackend(t, t.TempDir())
	_, err := OpenTowerDB(bdb, WithMaxReservedUpdates(0))
	require.ErrorIs(t, err, ErrInvalidMaxReservedUpdates)
}

// TestTowerDBReservationBudget verifies exact-cap admission and that a session
// admitted at capacity can still consume its promised updates.
func TestTowerDBReservationBudget(t *testing.T) {
	t.Parallel()

	bdb := openReservationBackend(t, t.TempDir())
	db, err := OpenTowerDB(
		bdb, WithMaxReservedUpdates(MinSessionReservedUpdates),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	session := reservationSession(1, 1)
	require.NoError(t, db.InsertSessionInfo(session))
	assertReservedUpdates(t, db, MinSessionReservedUpdates)

	err = db.InsertSessionInfo(reservationSession(2, 1))
	require.ErrorIs(t, err, ErrSessionReservationExhausted)

	lastApplied, err := db.InsertStateUpdate(&SessionStateUpdate{
		ID:            session.ID,
		SeqNum:        1,
		EncryptedBlob: reservationBlob(t, session),
	})
	require.NoError(t, err)
	require.Equal(t, uint16(1), lastApplied)
}

// TestTowerDBReservationRecommit verifies that equal and decreasing unused
// session recommits succeed above the configured budget while increases fail.
func TestTowerDBReservationRecommit(t *testing.T) {
	t.Parallel()

	dbDir := t.TempDir()
	db, err := OpenTowerDB(
		openReservationBackend(t, dbDir),
		WithMaxReservedUpdates(4096),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		if db != nil {
			_ = db.Close()
		}
	})

	require.NoError(t, db.InsertSessionInfo(reservationSession(1, 2048)))
	require.NoError(t, db.InsertSessionInfo(reservationSession(2, 2048)))
	assertReservedUpdates(t, db, 4096)
	require.NoError(t, db.Close())
	db = nil

	db, err = OpenTowerDB(
		openReservationBackend(t, dbDir),
		WithMaxReservedUpdates(1024),
	)
	require.NoError(t, err)

	require.NoError(t, db.InsertSessionInfo(reservationSession(1, 2048)))
	assertReservedUpdates(t, db, 4096)

	require.NoError(t, db.InsertSessionInfo(reservationSession(1, 1024)))
	assertReservedUpdates(t, db, 3072)

	err = db.InsertSessionInfo(reservationSession(1, 2048))
	require.ErrorIs(t, err, ErrSessionReservationExhausted)
	assertReservedUpdates(t, db, 3072)

	storedID := reservationSession(1, 1).ID
	stored, err := db.GetSessionInfo(&storedID)
	require.NoError(t, err)
	require.Equal(t, uint16(1024), stored.Policy.MaxUpdates)
}

// TestTowerDBReservationDelete verifies that deletion releases exactly the
// target session's reservation in the same transaction.
func TestTowerDBReservationDelete(t *testing.T) {
	t.Parallel()

	bdb := openReservationBackend(t, t.TempDir())
	db, err := OpenTowerDB(bdb, WithMaxReservedUpdates(3072))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	first := reservationSession(1, 2048)
	second := reservationSession(2, 1)
	third := reservationSession(3, 2048)
	require.NoError(t, db.InsertSessionInfo(first))
	require.NoError(t, db.InsertSessionInfo(second))
	assertReservedUpdates(t, db, 3072)
	require.ErrorIs(t, db.InsertSessionInfo(third),
		ErrSessionReservationExhausted)

	require.NoError(t, db.DeleteSession(first.ID))
	assertReservedUpdates(t, db, MinSessionReservedUpdates)
	require.NoError(t, db.InsertSessionInfo(third))
	assertReservedUpdates(t, db, 3072)
}

// TestTowerDBReservationInsertRollback verifies that a later index failure
// rolls back both the staged session and its reservation charge.
func TestTowerDBReservationInsertRollback(t *testing.T) {
	t.Parallel()

	bdb := openReservationBackend(t, t.TempDir())
	db, err := OpenTowerDB(bdb)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	session := reservationSession(1, 1)
	err = kvdb.Update(db.db, func(tx kvdb.RwTx) error {
		updateIndex := tx.ReadWriteBucket(updateIndexBkt)
		require.NotNil(t, updateIndex)

		return updateIndex.Put(session.ID[:], []byte{1})
	}, func() {})
	require.NoError(t, err)

	require.Error(t, db.InsertSessionInfo(session))
	_, err = db.GetSessionInfo(&session.ID)
	require.ErrorIs(t, err, ErrSessionNotFound)
	assertReservedUpdates(t, db, 0)
}

// TestTowerDBReservationConcurrentLastSlot verifies that concurrent admission
// cannot oversubscribe the final reservation slot.
func TestTowerDBReservationConcurrentLastSlot(t *testing.T) {
	t.Parallel()

	bdb := openReservationBackend(t, t.TempDir())
	db, err := OpenTowerDB(
		bdb, WithMaxReservedUpdates(MinSessionReservedUpdates),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	start := make(chan struct{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for i := uint32(1); i <= 2; i++ {
		wg.Add(1)
		go func(id uint32) {
			defer wg.Done()
			<-start
			errs <- db.InsertSessionInfo(reservationSession(id, 1))
		}(i)
	}

	close(start)
	wg.Wait()
	close(errs)

	var successes, exhausted int
	for err := range errs {
		switch {
		case err == nil:
			successes++
		case errors.Is(err, ErrSessionReservationExhausted):
			exhausted++
		default:
			require.NoError(t, err)
		}
	}

	require.Equal(t, 1, successes)
	require.Equal(t, 1, exhausted)
	assertReservedUpdates(t, db, MinSessionReservedUpdates)
}

// TestTowerDBReservationMigration verifies atomic reconstruction, grandfathered
// over-budget sessions, and persistence across reopen.
func TestTowerDBReservationMigration(t *testing.T) {
	t.Parallel()

	dbDir := t.TempDir()
	bdb := openReservationBackend(t, dbDir)
	err := kvdb.Update(bdb, func(tx kvdb.RwTx) error {
		if err := initDBVersion(tx, 0); err != nil {
			return err
		}
		if err := initTowerDBBuckets(tx, false); err != nil {
			return err
		}

		sessions := tx.ReadWriteBucket(sessionsBkt)
		updateIndex := tx.ReadWriteBucket(updateIndexBkt)
		first := reservationSession(1, 1)
		if err := putSession(sessions, first); err != nil {
			return err
		}
		if err := touchSessionHintBkt(updateIndex,
			&first.ID); err != nil {
			return err
		}

		second := reservationSession(2, 2048)
		if err := putSession(sessions, second); err != nil {
			return err
		}

		return touchSessionHintBkt(updateIndex, &second.ID)
	}, func() {})
	require.NoError(t, err)
	require.NoError(t, bdb.Close())

	db, err := OpenTowerDB(
		openReservationBackend(t, dbDir),
		WithMaxReservedUpdates(1024),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		if db != nil {
			_ = db.Close()
		}
	})

	version, err := db.Version()
	require.NoError(t, err)
	require.Equal(t, uint32(1), version)
	assertReservedUpdates(t, db, 3072)
	require.ErrorIs(
		t, db.InsertSessionInfo(reservationSession(3, 1)),
		ErrSessionReservationExhausted,
	)

	migratedSession := reservationSession(1, 1)
	lastApplied, err := db.InsertStateUpdate(&SessionStateUpdate{
		ID:            migratedSession.ID,
		SeqNum:        1,
		EncryptedBlob: reservationBlob(t, migratedSession),
	})
	require.NoError(t, err)
	require.Equal(t, uint16(1), lastApplied)

	require.NoError(t, db.Close())
	db = nil
	db, err = OpenTowerDB(
		openReservationBackend(t, dbDir),
		WithMaxReservedUpdates(1024),
	)
	require.NoError(t, err)
	assertReservedUpdates(t, db, 3072)
}

// TestTowerDBReservationMigrationRollback verifies that reconstruction and the
// schema version remain unchanged if a legacy session cannot be decoded.
func TestTowerDBReservationMigrationRollback(t *testing.T) {
	t.Parallel()

	dbDir := t.TempDir()
	bdb := openReservationBackend(t, dbDir)
	err := kvdb.Update(bdb, func(tx kvdb.RwTx) error {
		if err := initDBVersion(tx, 0); err != nil {
			return err
		}
		if err := initTowerDBBuckets(tx, false); err != nil {
			return err
		}

		sessions := tx.ReadWriteBucket(sessionsBkt)
		session := reservationSession(1, 1)

		return sessions.Put(session.ID[:], []byte{1})
	}, func() {})
	require.NoError(t, err)
	require.NoError(t, bdb.Close())

	_, err = OpenTowerDB(openReservationBackend(t, dbDir))
	require.Error(t, err)

	bdb = openReservationBackend(t, dbDir)
	t.Cleanup(func() {
		require.NoError(t, bdb.Close())
	})
	err = kvdb.View(bdb, func(tx kvdb.RTx) error {
		version, err := getDBVersion(tx)
		require.NoError(t, err)
		require.Equal(t, uint32(0), version)

		metadata := tx.ReadBucket(metadataBkt)
		require.NotNil(t, metadata)
		require.Nil(t, metadata.Get(reservedUpdatesKey))

		return nil
	}, func() {})
	require.NoError(t, err)
}

// TestTowerDBFreshInitializationAtomic verifies that aborting fresh database
// initialization cannot persist a current version without its buckets and
// reservation aggregate.
func TestTowerDBFreshInitializationAtomic(t *testing.T) {
	t.Parallel()

	bdb := openReservationBackend(t, t.TempDir())
	initErr := errors.New("fresh initialization interrupted")
	err := kvdb.Update(bdb, func(tx kvdb.RwTx) error {
		if err := initTowerDB(tx); err != nil {
			return err
		}

		// Returning an error models interruption before the atomic
		// transaction commits.
		return initErr
	}, func() {})
	require.ErrorIs(t, err, initErr)

	var bucketCount int
	err = kvdb.View(bdb, func(tx kvdb.RTx) error {
		return tx.ForEachBucket(func(_ []byte) error {
			bucketCount++
			return nil
		})
	}, func() {
		bucketCount = 0
	})
	require.NoError(t, err)
	require.Zero(t, bucketCount)

	db, err := OpenTowerDB(bdb)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	version, err := db.Version()
	require.NoError(t, err)
	require.Equal(t, uint32(1), version)
	assertReservedUpdates(t, db, 0)
}

// TestTowerDBPartialInitializationFailsClosed verifies that a database with a
// committed current version but no reservation aggregate is never repaired as
// a fresh database.
func TestTowerDBPartialInitializationFailsClosed(t *testing.T) {
	t.Parallel()

	bdb := openReservationBackend(t, t.TempDir())
	err := kvdb.Update(bdb, func(tx kvdb.RwTx) error {
		return initDBVersion(tx, getLatestDBVersion(towerDBVersions))
	}, func() {})
	require.NoError(t, err)

	_, err = OpenTowerDB(bdb)
	require.ErrorIs(t, err, ErrNoSessionReservation)
}

// TestTowerDBMissingMetadataFailsClosed verifies that deleting metadata from a
// populated tower database cannot cause the surviving namespace to be treated
// as a fresh database.
func TestTowerDBMissingMetadataFailsClosed(t *testing.T) {
	t.Parallel()

	dbDir := t.TempDir()
	db, err := OpenTowerDB(openReservationBackend(t, dbDir))
	require.NoError(t, err)
	require.NoError(t, db.InsertSessionInfo(reservationSession(1, 1)))

	err = kvdb.Update(db.db, func(tx kvdb.RwTx) error {
		return tx.DeleteTopLevelBucket(metadataBkt)
	}, func() {})
	require.NoError(t, err)
	require.NoError(t, db.Close())

	_, err = OpenTowerDB(openReservationBackend(t, dbDir))
	require.ErrorIs(t, err, ErrUninitializedDB)
}

// TestTowerDBMissingReservationAccounting verifies that a current-schema
// database fails closed when its reservation aggregate is missing.
func TestTowerDBMissingReservationAccounting(t *testing.T) {
	t.Parallel()

	dbDir := t.TempDir()
	db, err := OpenTowerDB(openReservationBackend(t, dbDir))
	require.NoError(t, err)

	err = kvdb.Update(db.db, func(tx kvdb.RwTx) error {
		metadata := tx.ReadWriteBucket(metadataBkt)
		require.NotNil(t, metadata)

		return metadata.Delete(reservedUpdatesKey)
	}, func() {})
	require.NoError(t, err)
	require.NoError(t, db.Close())

	_, err = OpenTowerDB(openReservationBackend(t, dbDir))
	require.ErrorIs(t, err, ErrNoSessionReservation)
}

// TestTowerDBMalformedReservationAccounting verifies that a current-schema
// database fails closed when its reservation aggregate is malformed.
func TestTowerDBMalformedReservationAccounting(t *testing.T) {
	t.Parallel()

	dbDir := t.TempDir()
	db, err := OpenTowerDB(openReservationBackend(t, dbDir))
	require.NoError(t, err)

	err = kvdb.Update(db.db, func(tx kvdb.RwTx) error {
		metadata := tx.ReadWriteBucket(metadataBkt)
		require.NotNil(t, metadata)

		return metadata.Put(reservedUpdatesKey, []byte{1})
	}, func() {})
	require.NoError(t, err)
	require.NoError(t, db.Close())

	_, err = OpenTowerDB(openReservationBackend(t, dbDir))
	require.ErrorIs(t, err, ErrInvalidSessionReservation)
}

// TestTowerDBReservationUnderflow verifies that corrupt accounting cannot
// release a session reservation or mutate the stored session.
func TestTowerDBReservationUnderflow(t *testing.T) {
	t.Parallel()

	bdb := openReservationBackend(t, t.TempDir())
	db, err := OpenTowerDB(bdb, WithMaxReservedUpdates(4096))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	session := reservationSession(1, 2048)
	require.NoError(t, db.InsertSessionInfo(session))
	setReservedUpdates(t, db, 1024)

	err = db.DeleteSession(session.ID)
	require.ErrorIs(t, err, ErrInvalidSessionReservation)
	_, err = db.GetSessionInfo(&session.ID)
	require.NoError(t, err)
	assertReservedUpdates(t, db, 1024)

	err = db.InsertSessionInfo(reservationSession(1, 1024))
	require.ErrorIs(t, err, ErrInvalidSessionReservation)
	stored, err := db.GetSessionInfo(&session.ID)
	require.NoError(t, err)
	require.Equal(t, uint16(2048), stored.Policy.MaxUpdates)
	assertReservedUpdates(t, db, 1024)
}
