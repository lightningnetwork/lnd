//go:build kvdb_sqlite && !(windows && (arm || 386)) && !(linux && (ppc64 || mips || mipsle || mips64))

package sqlite

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/walletdb/walletdbtest"
	"github.com/lightningnetwork/lnd/kvdb/sqlbase"
	"github.com/stretchr/testify/require"
)

// TestInterface performs all interfaces tests for this database driver.
func TestInterface(t *testing.T) {
	// dbType is the database type name for this driver.
	dir := t.TempDir()
	ctx := t.Context()

	sqlbase.Init(0)

	cfg := &Config{
		BusyTimeout: time.Second * 5,
	}

	sqlDB, err := NewSqliteBackend(ctx, cfg, dir, "tmp.db", "table")
	require.NoError(t, err)

	// The regular SQLite backend must not expose migration-only
	// capabilities. Migration backends must be explicitly selected.
	_, ok := sqlDB.(sqlbase.MigrationBulkKVStore)
	require.False(t, ok)

	t.Cleanup(func() {
		require.NoError(t, sqlDB.Close())
	})

	walletdbtest.TestInterface(t, dbType, ctx, cfg, dir, "tmp.db", "temp")
}

// TestForAllPreservesEmptyValues verifies that ForAll distinguishes the SQL
// NULL used for nested buckets from empty leaf values.
func TestForAllPreservesEmptyValues(t *testing.T) {
	db := newTestDB(t, t.Context())

	err := db.Update(func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket([]byte("top"))
		if err != nil {
			return err
		}

		if _, err := bucket.CreateBucket([]byte("bucket")); err != nil {
			return err
		}

		return bucket.Put([]byte("empty"), []byte{})
	}, func() {})
	require.NoError(t, err)

	err = db.View(func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket([]byte("top"))
		forAllBucket, ok := bucket.(interface {
			ForAll(func(k, v []byte) error) error
		})
		require.True(t, ok)

		return forAllBucket.ForAll(func(key, value []byte) error {
			switch string(key) {
			case "bucket":
				require.Nil(t, value)

			case "empty":
				require.NotNil(t, value)
				require.Empty(t, value)
			}

			return nil
		})
	}, func() {})
	require.NoError(t, err)
}

// TestForAllReturnsIterationError verifies that a failure encountered after a
// query starts is returned instead of being mistaken for normal exhaustion.
func TestForAllReturnsIterationError(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	db := newTestDB(t, ctx)

	err := db.Update(func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket([]byte("top"))
		if err != nil {
			return err
		}

		for _, key := range []string{"one", "two", "three"} {
			err := bucket.Put([]byte(key), []byte("value"))
			if err != nil {
				return err
			}
		}

		return nil
	}, func() {})
	require.NoError(t, err)

	var count int
	err = db.View(func(tx walletdb.ReadTx) error {
		bucket := tx.ReadBucket([]byte("top"))
		forAllBucket, ok := bucket.(interface {
			ForAll(func(k, v []byte) error) error
		})
		require.True(t, ok)

		return forAllBucket.ForAll(func(_, _ []byte) error {
			count++
			cancel()
			time.Sleep(10 * time.Millisecond)

			return nil
		})
	}, func() {
		count = 0
	})
	require.ErrorIs(t, err, context.Canceled)
	require.Less(t, count, 3)
}

func newTestDB(t *testing.T, ctx context.Context) walletdb.DB {
	t.Helper()

	sqlbase.Init(0)
	db, err := NewSqliteBackend(ctx, &Config{
		BusyTimeout: 5 * time.Second,
	}, t.TempDir(), "test.db", "test")
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	return db
}

// TestHasRootBucketSuccess verifies that HasRootBucket detects top-level
// buckets without creating SQLite files or KV tables during negative probes.
func TestHasRootBucketSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Prepare a temporary directory, a SQLite backend config, and
	// the legacy address-manager bucket key.
	ctx := t.Context()
	dir := t.TempDir()
	fileName := "probe.sqlite"
	cfg := &Config{
		BusyTimeout: 5 * time.Second,
	}
	targetBucket := []byte("waddrmgr")

	// Act: Probe a non-existent SQLite file first, then initialize a
	// different table prefix and probe the absent wallet namespace.
	missingFileExists, err := HasRootBucket(
		ctx, cfg, dir, fileName, "wallet", targetBucket,
	)
	require.NoError(t, err)
	_, statErr := os.Stat(filepath.Join(dir, fileName))

	sqlbase.Init(0)
	otherDB, err := NewSqliteBackend(ctx, cfg, dir, fileName, "other")
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, otherDB.Close())
	})

	missingTableExists, err := HasRootBucket(
		ctx, cfg, dir, fileName, "wallet", targetBucket,
	)
	require.NoError(t, err)

	rawConn, err := sql.Open("sqlite", filepath.Join(dir, fileName))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, rawConn.Close())
	})

	var walletTableCreated bool
	err = rawConn.QueryRowContext(
		ctx,
		"SELECT EXISTS (SELECT 1 FROM sqlite_master "+
			"WHERE type = 'table' AND name = 'wallet_kv')",
	).Scan(&walletTableCreated)
	require.NoError(t, err)

	// Open the wallet namespace, create an unrelated bucket, probe again,
	// and finally create the target root bucket.
	walletDB, err := NewSqliteBackend(ctx, cfg, dir, fileName, "wallet")
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, walletDB.Close())
	})

	err = walletDB.Update(func(tx walletdb.ReadWriteTx) error {
		_, err := tx.CreateTopLevelBucket([]byte("meta"))
		return err
	}, func() {})
	require.NoError(t, err)

	otherBucketOnly, err := HasRootBucket(
		ctx, cfg, dir, fileName, "wallet", targetBucket,
	)
	require.NoError(t, err)

	err = walletDB.Update(func(tx walletdb.ReadWriteTx) error {
		_, err := tx.CreateTopLevelBucket(targetBucket)
		return err
	}, func() {})
	require.NoError(t, err)

	presentExists, err := HasRootBucket(
		ctx, cfg, dir, fileName, "wallet", targetBucket,
	)
	require.NoError(t, err)

	linkName := "chain.sqlite"
	require.NoError(
		t,
		os.Symlink(
			filepath.Join(dir, fileName),
			filepath.Join(dir, linkName),
		),
	)
	presentViaLink, err := HasRootBucket(
		ctx, cfg, dir, linkName, "wallet", targetBucket,
	)
	require.NoError(t, err)

	// Assert: Negative probes leave files and tables untouched and return
	// false until the exact root bucket is committed, while both direct and
	// symlinked paths detect the committed bucket on a live WAL database.
	require.False(t, missingFileExists)
	require.ErrorIs(t, statErr, os.ErrNotExist)
	require.False(t, missingTableExists)
	require.False(t, walletTableCreated)
	require.False(t, otherBucketOnly)
	require.True(t, presentExists)
	require.True(t, presentViaLink)
}

// TestHasRootBucketReadSnapshotSuccess verifies that HasRootBucket classifies
// closed WAL databases in writable and read-only directories without creating
// sidecar files and probes rollback-journal backups without mutating
// journal_mode or failing with SQLITE_BUSY during active read snapshots.
func TestHasRootBucketReadSnapshotSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Create a closed WAL SQLite KV database in a writable
	// directory, copy that closed WAL snapshot into a read-only directory,
	// and hold an open read transaction on a VACUUM INTO rollback-journal
	// backup.
	ctx := t.Context()
	dir := t.TempDir()
	writableDir := filepath.Join(dir, "writable")
	readOnlyDir := filepath.Join(dir, "readonly")
	require.NoError(t, os.MkdirAll(writableDir, 0o755))
	require.NoError(t, os.MkdirAll(readOnlyDir, 0o755))

	cfg := &Config{
		BusyTimeout: 25 * time.Millisecond,
	}
	targetBucket := []byte("waddrmgr")

	sqlbase.Init(0)
	sourceDB, err := NewSqliteBackend(
		ctx, cfg, writableDir, "source.sqlite", "wallet",
	)
	require.NoError(t, err)
	err = sourceDB.Update(func(tx walletdb.ReadWriteTx) error {
		_, err := tx.CreateTopLevelBucket(targetBucket)
		return err
	}, func() {})
	require.NoError(t, err)
	require.NoError(t, sourceDB.Close())

	writableSourcePath := filepath.Join(writableDir, "source.sqlite")
	sourceBytes, err := os.ReadFile(writableSourcePath)
	require.NoError(t, err)
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(readOnlyDir, "source.sqlite"),
			sourceBytes, 0o444,
		),
	)
	t.Cleanup(func() {
		_ = os.Chmod(readOnlyDir, 0o755)
	})
	require.NoError(t, os.Chmod(readOnlyDir, 0o555))

	backupPath := filepath.Join(dir, "chain.sqlite")
	sourceConn, err := sql.Open("sqlite", writableSourcePath)
	require.NoError(t, err)
	_, err = sourceConn.ExecContext(ctx, "VACUUM INTO ?", backupPath)
	require.NoError(t, err)
	require.NoError(t, sourceConn.Close())

	reader, err := sql.Open("sqlite", backupPath)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, reader.Close())
	})

	var modeBefore string
	require.NoError(
		t,
		reader.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(
			&modeBefore,
		),
	)
	require.Equal(t, "delete", modeBefore)

	snapshot, err := reader.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = snapshot.Rollback()
	})

	var rowCount int
	require.NoError(
		t,
		snapshot.QueryRowContext(
			ctx, "SELECT count(*) FROM wallet_kv",
		).Scan(&rowCount),
	)

	// Act: Probe the closed WAL database in both writable and read-only
	// directories, then probe the delete-mode backup while snapshot holds
	// its read lock and inspect journal_mode afterward.
	closedWALExists, closedWALErr := HasRootBucket(
		ctx, cfg, writableDir, "source.sqlite", "wallet", targetBucket,
	)
	closedWALReadOnlyExists, readOnlyErr := HasRootBucket(
		ctx, cfg, readOnlyDir, "source.sqlite", "wallet", targetBucket,
	)
	presentDuringRead, backupErr := HasRootBucket(
		ctx, cfg, dir, "chain.sqlite", "wallet", targetBucket,
	)

	var modeAfter string
	modeErr := snapshot.QueryRowContext(
		ctx, "PRAGMA journal_mode",
	).Scan(&modeAfter)

	// Assert: Verify all three probes find the committed root bucket, the
	// closed WAL probe creates neither -wal nor -shm sidecars, and the
	// rollback-journal backup retains delete mode.
	require.NoError(t, closedWALErr)
	require.True(t, closedWALExists)
	require.NoFileExists(t, writableSourcePath+"-wal")
	require.NoFileExists(t, writableSourcePath+"-shm")
	require.NoError(t, readOnlyErr)
	require.True(t, closedWALReadOnlyExists)
	require.NoError(t, backupErr)
	require.True(t, presentDuringRead)
	require.NoError(t, modeErr)
	require.Equal(t, "delete", modeAfter)
}
