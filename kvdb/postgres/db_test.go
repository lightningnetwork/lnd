//go:build kvdb_postgres

package postgres

import (
	"database/sql"
	"testing"
	"time"

	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/walletdb/walletdbtest"
	"github.com/lightningnetwork/lnd/kvdb/sqlbase"
	"github.com/stretchr/testify/require"
)

// TestInterface performs all interfaces tests for this database driver.
func TestInterface(t *testing.T) {
	stop, err := StartEmbeddedPostgres()
	require.NoError(t, err)
	defer stop()

	f, err := NewFixture("")
	require.NoError(t, err)

	// The regular Postgres backend must not expose migration-only
	// capabilities. Callers must opt in through NewMigrationBackend.
	_, ok := f.Db.(sqlbase.MigrationBulkKVStore)
	require.False(t, ok)

	// dbType is the database type name for this driver.
	const dbType = "postgres"

	ctx := t.Context()
	cfg := &Config{
		Dsn: f.Dsn,
	}

	walletdbtest.TestInterface(t, dbType, ctx, cfg, prefix)
}

// TestPanic tests recovery from panic conditions.
func TestPanic(t *testing.T) {
	stop, err := StartEmbeddedPostgres()
	require.NoError(t, err)
	defer stop()

	f, err := NewFixture("")
	require.NoError(t, err)

	err = f.Db.Update(func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket([]byte("test"))
		require.NoError(t, err)

		// Stop database server.
		stop()

		// Keep trying to get data until Get panics because the
		// connection is lost.
		for i := 0; i < 50; i++ {
			bucket.Get([]byte("key"))
			time.Sleep(100 * time.Millisecond)
		}

		return nil
	}, func() {})

	require.Contains(t, err.Error(), "terminating connection")
}

// TestHasRootBucketSuccess verifies that HasRootBucket detects top-level
// buckets in PostgreSQL without creating KV tables during negative probes.
func TestHasRootBucketSuccess(t *testing.T) {
	// Arrange: Start embedded PostgreSQL and open a fresh fixture whose
	// database only contains the default test_kv table, not wallet_kv.
	stop, err := StartEmbeddedPostgres()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, stop())
	})

	f, err := NewFixture("")
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, f.Db.Close())
	})

	ctx := t.Context()
	cfg := &Config{
		Dsn: f.Dsn,
	}
	targetBucket := []byte("waddrmgr")

	// Act: Probe the absent wallet_kv namespace first, verify catalog
	// cleanliness, then populate unrelated and target root buckets.
	missingTableExists, err := HasRootBucket(
		ctx, cfg, "wallet", targetBucket,
	)
	require.NoError(t, err)

	rawConn, err := sql.Open("pgx", f.Dsn)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, rawConn.Close())
	})

	var walletTableCreated bool
	err = rawConn.QueryRowContext(
		ctx,
		"SELECT EXISTS (SELECT 1 FROM information_schema.tables "+
			"WHERE table_schema = 'public' "+
			"AND table_name = 'wallet_kv')",
	).Scan(&walletTableCreated)
	require.NoError(t, err)

	walletDB, err := newPostgresBackend(ctx, cfg, "wallet")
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
		ctx, cfg, "wallet", targetBucket,
	)
	require.NoError(t, err)

	err = walletDB.Update(func(tx walletdb.ReadWriteTx) error {
		_, err := tx.CreateTopLevelBucket(targetBucket)
		return err
	}, func() {})
	require.NoError(t, err)

	presentExists, err := HasRootBucket(
		ctx, cfg, "wallet", targetBucket,
	)
	require.NoError(t, err)

	// Assert: Probing an absent namespace does not create wallet_kv and
	// returns false until targetBucket is created as a root bucket.
	require.False(t, missingTableExists)
	require.False(t, walletTableCreated)
	require.False(t, otherBucketOnly)
	require.True(t, presentExists)
}
