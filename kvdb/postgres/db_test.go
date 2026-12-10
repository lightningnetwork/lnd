//go:build kvdb_postgres

package postgres

import (
	"database/sql"
	"net/url"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/btcsuite/btcwallet/walletdb/walletdbtest"
	"github.com/jackc/pgx/v5/pgconn"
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

// TestHasRootBucketError verifies that probing an existing PostgreSQL KV table
// with a role lacking SELECT privileges fails with SQLSTATE 42501 instead of
// falsely reporting the namespace absent.
func TestHasRootBucketError(t *testing.T) {
	// Arrange: Start embedded PostgreSQL, populate wallet_kv with the
	// target root bucket as admin, then create a restricted login role
	// with no table privileges on public.wallet_kv.
	stop, err := StartEmbeddedPostgres()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, stop())
	})

	f, err := newFixture("", "wallet", false, newPostgresBackend)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, f.Db.Close())
	})

	ctx := t.Context()
	targetBucket := []byte("waddrmgr")

	err = f.Db.Update(func(tx walletdb.ReadWriteTx) error {
		_, err := tx.CreateTopLevelBucket(targetBucket)

		return err
	}, func() {})
	require.NoError(t, err)

	adminConn, err := sql.Open("pgx", f.Dsn)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, adminConn.Close())
	})

	_, err = adminConn.ExecContext(
		ctx,
		"CREATE ROLE probe_restricted LOGIN PASSWORD 'probe_pass'",
	)
	require.NoError(t, err)

	_, err = adminConn.ExecContext(
		ctx,
		"REVOKE ALL ON TABLE public.wallet_kv FROM PUBLIC, "+
			"probe_restricted",
	)
	require.NoError(t, err)

	dsnURL, err := url.Parse(f.Dsn)
	require.NoError(t, err)
	dsnURL.User = url.UserPassword("probe_restricted", "probe_pass")

	restrictedCfg := &Config{
		Dsn: dsnURL.String(),
	}

	// Act: Probe the existing wallet_kv namespace using the restricted
	// role that cannot read rows from public.wallet_kv.
	exists, err := HasRootBucket(ctx, restrictedCfg, "wallet", targetBucket)

	// Assert: Verify the probe fails loudly with PostgreSQL insufficient
	// privilege (SQLSTATE 42501) rather than returning (false, nil).
	require.False(t, exists)
	require.Error(t, err)

	var pgErr *pgconn.PgError
	require.ErrorAs(t, err, &pgErr)
	require.Equal(t, "42501", pgErr.Code)
}

// TestStartEmbeddedPostgresIsolated verifies that concurrent embedded Postgres
// instances bind distinct ephemeral ports, recover from a real port bind
// conflict by retrying with clean per-attempt runtime directories, and remove
// their runtime directories when stopped.
func TestStartEmbeddedPostgresIsolated(t *testing.T) {
	// Arrange: Isolate TMPDIR so we can count lnd-embedded-postgres-*
	// runtime directories created and cleaned up by this test alone.
	tmpDir := t.TempDir()
	t.Setenv("TMPDIR", tmpDir)
	runtimeGlob := filepath.Join(tmpDir, "lnd-embedded-postgres-*")

	// Start the first embedded Postgres instance and record its live port.
	stop1, err := StartEmbeddedPostgres()
	require.NoError(t, err)
	port1 := testPostgresPort.Load()

	var stopped1, stopped2 bool
	t.Cleanup(func() {
		if !stopped1 {
			_ = stop1()
		}
	})

	// Configure the second instance's allocator to return port1 once to
	// force a real bind collision against the live server before falling
	// back to a fresh ephemeral port.
	var attempts int
	conflictThenFree := func() (uint32, error) {
		attempts++
		if attempts == 1 {
			return port1, nil
		}

		return allocateFreePort()
	}

	// Act: Start the second instance alongside the first so it must retry
	// past the occupied port, then inspect active runtime directories and
	// stop both servers.
	stop2, err := startEmbeddedPostgres(conflictThenFree)
	require.NoError(t, err)
	port2 := testPostgresPort.Load()
	t.Cleanup(func() {
		if !stopped2 {
			_ = stop2()
		}
	})

	activeDirs, err := filepath.Glob(runtimeGlob)
	require.NoError(t, err)

	stopped2 = true
	stopErr2 := stop2()
	stopped1 = true
	stopErr1 := stop1()

	remainingDirs, err := filepath.Glob(runtimeGlob)
	require.NoError(t, err)

	// Assert: Verify retry recovery onto a distinct port, cleanup of the
	// failed conflict attempt's temp dir (leaving exactly two live runtime
	// dirs), clean shutdown, and full temp-dir removal afterward.
	require.Equal(t, 2, attempts)
	require.NotZero(t, port1)
	require.NotZero(t, port2)
	require.NotEqual(t, port1, port2)
	require.Len(t, activeDirs, 2)
	require.NoError(t, stopErr2)
	require.NoError(t, stopErr1)
	require.Empty(t, remainingDirs)
}
