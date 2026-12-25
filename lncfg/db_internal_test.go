package lncfg

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/kvdb/sqlite"
	"github.com/lightningnetwork/lnd/sqldb"
	"github.com/stretchr/testify/require"
)

// TestSQLiteWalletProbeIgnoresEmptyStoreSuccess verifies that an empty or
// table-only wallet.sqlite file left behind before wallet row creation does not
// block starting without --db.use-native-sql-wallet.
func TestSQLiteWalletProbeIgnoresEmptyStoreSuccess(t *testing.T) {
	t.Parallel()

	// Arrange an empty wallet.sqlite with an empty wallets table (no rows).
	tmpDir := t.TempDir()
	walletPath := filepath.Join(tmpDir, SqliteWalletDBName)
	sqlDB, err := sql.Open("sqlite", walletPath)
	require.NoError(t, err)
	_, err = sqlDB.Exec("CREATE TABLE wallets (id INTEGER PRIMARY KEY)")
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	// Probe both SQLite KVDB and local bbolt resolution paths without
	// enabling the native SQL wallet flag.
	_, err = resolveSqliteWalletConfig(
		t.Context(), &sqlite.Config{}, tmpDir, false,
	)
	require.NoError(t, err)

	_, _, err = resolveLocalWalletConfig(t.Context(), tmpDir, nil)
	require.NoError(t, err)
}

// createMigrationsTableSQL is the schema_migrations definition that
// golang-migrate's SQLite driver creates for the native SQL wallet.
const createMigrationsTableSQL = "CREATE TABLE schema_migrations " +
	"(version uint64, dirty bool); CREATE UNIQUE INDEX version_unique " +
	"ON schema_migrations (version)"

// createWalletsTableSQL creates a minimal wallets table for wallet probes.
const createWalletsTableSQL = "CREATE TABLE wallets (id INTEGER PRIMARY KEY)"

// writeSQLiteWalletFixture creates a wallet.sqlite in a new temporary
// directory by running stmts, and returns the directory and the file path.
func writeSQLiteWalletFixture(t testing.TB, stmts ...string) (string,
	string) {

	t.Helper()

	tmpDir := t.TempDir()
	walletPath := filepath.Join(tmpDir, SqliteWalletDBName)
	sqlDB, err := sql.Open("sqlite", walletPath)
	require.NoError(t, err)

	for _, stmt := range stmts {
		_, err = sqlDB.Exec(stmt)
		require.NoError(t, err)
	}
	require.NoError(t, sqlDB.Close())

	return tmpDir, walletPath
}

// TestSQLiteWalletProbeAllowsCleanSchemaSuccess verifies that a wallet.sqlite
// without a dirty migration and without any wallet row reports non-existing
// rather than failing.
func TestSQLiteWalletProbeAllowsCleanSchemaSuccess(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		stmts []string
	}{
		{
			// A clean schema at version 9 has a recorded
			// migration row that is not dirty.
			name: "clean version 9",
			stmts: []string{
				createMigrationsTableSQL,
				"INSERT INTO schema_migrations " +
					"(version, dirty) VALUES (9, false)",
				createWalletsTableSQL,
			},
		},
		{
			// An empty schema_migrations table records no
			// migration yet, so it cannot be dirty.
			name: "empty schema_migrations table",
			stmts: []string{
				createMigrationsTableSQL,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange a wallet.sqlite without a dirty migration
			// and without wallet rows.
			_, walletPath := writeSQLiteWalletFixture(
				t, tc.stmts...,
			)

			// Act: probe wallet existence.
			exists, err := HasNativeSQLWallet(
				t.Context(), wallet.DBBackendSQLite, walletPath,
			)

			// Assert: the store reports non-existing cleanly.
			require.NoError(t, err)
			require.False(t, exists)
		})
	}
}

// TestSQLiteWalletProbeRejectsDirtySchemaError verifies that a wallet.sqlite
// left in a dirty schema migration state fails fast across wallet probes
// instead of reporting non-existing, and that the error names the file and
// only suggests removing it when it holds no wallet.
func TestSQLiteWalletProbeRejectsDirtySchemaError(t *testing.T) {
	t.Parallel()

	t.Run("dirty version 4 with empty wallets table", func(t *testing.T) {
		t.Parallel()

		// Arrange a wallet.sqlite left at version 4 (dirty) with an
		// empty wallets table, matching a crash during initial DDL.
		tmpDir, walletPath := writeSQLiteWalletFixture(
			t, createMigrationsTableSQL,
			"INSERT INTO schema_migrations (version, dirty) "+
				"VALUES (4, true)",
			createWalletsTableSQL,
		)

		// Probe native existence and backend resolution paths so each
		// rejects the dirty migration state immediately, naming the
		// file to delete.
		_, err := HasNativeSQLWallet(
			t.Context(), wallet.DBBackendSQLite, walletPath,
		)
		require.ErrorIs(t, err, ErrDirtyNativeSQLWallet)
		require.ErrorContains(t, err, walletPath)
		require.ErrorContains(t, err, "delete that file")

		_, err = resolveSqliteWalletConfig(
			t.Context(), &sqlite.Config{}, tmpDir, false,
		)
		require.ErrorIs(t, err, ErrDirtyNativeSQLWallet)

		_, _, err = resolveLocalWalletConfig(t.Context(), tmpDir, nil)
		require.ErrorIs(t, err, ErrDirtyNativeSQLWallet)
	})

	t.Run("dirty version 1 without wallets table", func(t *testing.T) {
		t.Parallel()

		// Arrange a wallet.sqlite left at dirty version 1 before the
		// wallets table exists.
		_, walletPath := writeSQLiteWalletFixture(
			t, createMigrationsTableSQL,
			"INSERT INTO schema_migrations (version, dirty) "+
				"VALUES (1, true)",
		)

		// Act: probe native SQL wallet existence.
		_, err := HasNativeSQLWallet(
			t.Context(), wallet.DBBackendSQLite, walletPath,
		)

		// Assert: fails fast with ErrDirtyNativeSQLWallet.
		require.ErrorIs(t, err, ErrDirtyNativeSQLWallet)
	})

	t.Run("dirty version 10 with wallet rows", func(t *testing.T) {
		t.Parallel()

		// Arrange a wallet.sqlite holding a wallet whose later schema
		// migration was interrupted.
		_, walletPath := writeSQLiteWalletFixture(
			t, createMigrationsTableSQL,
			"INSERT INTO schema_migrations (version, dirty) "+
				"VALUES (10, true)",
			createWalletsTableSQL,
			"INSERT INTO wallets (id) VALUES (1)",
		)

		// Act: probe native SQL wallet existence.
		_, err := HasNativeSQLWallet(
			t.Context(), wallet.DBBackendSQLite, walletPath,
		)

		// Assert: fails fast and warns against removing the wallet
		// data instead of suggesting deletion.
		require.ErrorIs(t, err, ErrDirtyNativeSQLWallet)
		require.ErrorContains(t, err, "contains wallet data")
		require.NotContains(t, err.Error(), "delete that file")
	})
}

// TestSQLiteWalletProbeRejectsPopulatedStoreError verifies that a populated
// wallet.sqlite blocks starting without --db.use-native-sql-wallet across both
// SQLite and bbolt database resolution paths.
func TestSQLiteWalletProbeRejectsPopulatedStoreError(t *testing.T) {
	t.Parallel()

	// Arrange a wallet.sqlite database containing a populated wallet row.
	tmpDir := t.TempDir()
	walletPath := filepath.Join(tmpDir, SqliteWalletDBName)
	sqlDB, err := sql.Open("sqlite", walletPath)
	require.NoError(t, err)
	_, err = sqlDB.Exec("CREATE TABLE wallets (id INTEGER PRIMARY KEY)")
	require.NoError(t, err)
	_, err = sqlDB.Exec("INSERT INTO wallets (id) VALUES (1)")
	require.NoError(t, err)
	require.NoError(t, sqlDB.Close())

	// Attempt SQLite wallet resolution without the native SQL flag.
	_, err = resolveSqliteWalletConfig(
		t.Context(), &sqlite.Config{}, tmpDir, false,
	)
	require.ErrorContains(t, err, "enable --db.use-native-sql-wallet")

	// Attempt local bbolt wallet resolution alongside populated SQLite.
	_, _, err = resolveLocalWalletConfig(t.Context(), tmpDir, nil)
	require.ErrorContains(t, err, "--db.backend=sqlite")
}

// TestNativeSQLWalletRejectsLegacyBoltError verifies that enabling
// --db.use-native-sql-wallet on a SQL database backend rejects an existing
// legacy bbolt wallet with migration guidance.
func TestNativeSQLWalletRejectsLegacyBoltError(t *testing.T) {
	t.Parallel()

	// Arrange an isolated directory containing an existing legacy wallet.db
	// and a SQLite DB config with native SQL wallet opt-in enabled.
	tmpDir := t.TempDir()
	boltPath := filepath.Join(tmpDir, WalletDBName)
	require.NoError(t, os.WriteFile(boltPath, nil, 0600))

	sqliteCfg := DefaultDB()
	sqliteCfg.Backend = SqliteBackend
	sqliteCfg.UseNativeSQLWallet = true

	// Attempt backend resolution with --db.use-native-sql-wallet enabled.
	_, err := sqliteCfg.GetBackends(
		t.Context(), nil, tmpDir, tmpDir, tmpDir, false, false,
		btclog.Disabled,
	)

	// Assert startup refuses with migration guidance instead of opening.
	require.ErrorContains(t, err, "automatic migration is not supported")
}

// TestCompactSqliteDB verifies that compacting a SQLite database shrinks its
// file after data was deleted, and that databases which can't be compacted are
// left alone.
func TestCompactSqliteDB(t *testing.T) {
	t.Parallel()

	const (
		numRows = 2 * sqliteCompactBatchPages
		numKept = 10
	)

	// createDB creates a database with the given auto_vacuum mode and
	// deletes all but a few of its rows, then returns the path of the file.
	createDB := func(t *testing.T, autoVacuum string) string {
		dbPath := filepath.Join(t.TempDir(), SqliteChannelDBName)
		db, err := sql.Open("sqlite", fmt.Sprintf(
			"%s?_pragma=auto_vacuum=%s&_pragma=journal_mode=WAL&"+
				"_pragma=synchronous=off", dbPath, autoVacuum,
		))
		require.NoError(t, err)

		_, err = db.Exec("CREATE TABLE kv (id INTEGER PRIMARY KEY, " +
			"value BLOB)")
		require.NoError(t, err)

		// Only a single row of this size fits on a page, so more than
		// one batch is needed to release all of them.
		_, err = db.Exec("WITH RECURSIVE c(i) AS (SELECT 1 UNION ALL "+
			"SELECT i+1 FROM c WHERE i < ?) INSERT INTO kv "+
			"SELECT i, zeroblob(3000) FROM c", numRows)
		require.NoError(t, err)

		// Keep the last rows, so that used pages must be moved before
		// the file can be truncated.
		_, err = db.Exec(
			"DELETE FROM kv WHERE id <= ?", numRows-numKept,
		)
		require.NoError(t, err)
		require.NoError(t, db.Close())

		return dbPath
	}

	fileSize := func(t *testing.T, dbPath string) int64 {
		info, err := os.Stat(dbPath)
		require.NoError(t, err)

		return info.Size()
	}

	t.Run("incremental", func(t *testing.T) {
		t.Parallel()

		dbPath := createDB(t, "incremental")
		sizeBefore := fileSize(t, dbPath)

		err := compactSqliteDB(
			t.Context(), nil, dbPath, time.Second, btclog.Disabled,
		)
		require.NoError(t, err)
		require.Less(t, fileSize(t, dbPath), sizeBefore/100)

		// The remaining data must be intact.
		db, err := sql.Open("sqlite", dbPath)
		require.NoError(t, err)
		defer db.Close()

		var numLeft int
		err = db.QueryRow(
			"SELECT COUNT(*) FROM kv WHERE value = zeroblob(3000)",
		).Scan(&numLeft)
		require.NoError(t, err)
		require.Equal(t, numKept, numLeft)

		var integrity string
		err = db.QueryRow("PRAGMA integrity_check").Scan(&integrity)
		require.NoError(t, err)
		require.Equal(t, "ok", integrity)
	})

	t.Run("no auto vacuum", func(t *testing.T) {
		t.Parallel()

		dbPath := createDB(t, "none")
		sizeBefore := fileSize(t, dbPath)

		err := compactSqliteDB(
			t.Context(), nil, dbPath, time.Second, btclog.Disabled,
		)
		require.NoError(t, err)
		require.Equal(t, sizeBefore, fileSize(t, dbPath))
	})

	t.Run("shutdown", func(t *testing.T) {
		t.Parallel()

		dbPath := createDB(t, "incremental")
		sizeBefore := fileSize(t, dbPath)

		quit := make(chan struct{})
		close(quit)
		err := compactSqliteDB(
			t.Context(), quit, dbPath, time.Second, btclog.Disabled,
		)
		require.ErrorContains(t, err, "shutting down")
		require.Equal(t, sizeBefore, fileSize(t, dbPath))
	})

	t.Run("missing file", func(t *testing.T) {
		t.Parallel()

		dbPath := filepath.Join(t.TempDir(), SqliteChannelDBName)
		err := compactSqliteDB(
			t.Context(), nil, dbPath, time.Second, btclog.Disabled,
		)
		require.NoError(t, err)
		require.NoFileExists(t, dbPath)
	})
}

// TestGetBackendsSqliteAutoCompact verifies that opening the SQLite backends
// only compacts the database files if db.sqlite-auto-compact is set.
func TestGetBackendsSqliteAutoCompact(t *testing.T) {
	t.Parallel()

	if !kvdb.SqliteBackend {
		t.Skip("kvdb_sqlite build tag not set")
	}

	for _, autoCompact := range []bool{false, true} {
		t.Run(fmt.Sprintf("%v", autoCompact), func(t *testing.T) {
			t.Parallel()

			cfg := DefaultDB()
			cfg.Backend = SqliteBackend
			cfg.UseNativeSQL = true
			cfg.SqliteAutoCompact = autoCompact

			// Leave free pages behind in the native SQL database,
			// which is created with lnd's own settings.
			tmpDir := t.TempDir()
			require.NoError(t, cfg.Init(t.Context(), tmpDir))
			store, err := sqldb.NewSqliteStore(
				cfg.Sqlite,
				filepath.Join(tmpDir, SqliteNativeDBName),
			)
			require.NoError(t, err)
			for _, stmt := range []string{
				"CREATE TABLE test (value BLOB)",
				"INSERT INTO test VALUES (zeroblob(1000000))",
				"DELETE FROM test",
			} {
				_, err := store.DB.Exec(stmt)
				require.NoError(t, err)
			}
			require.NoError(t, store.DB.Close())

			backends, err := cfg.GetBackends(
				t.Context(), nil, tmpDir, tmpDir, tmpDir, false,
				false, btclog.Disabled,
			)
			require.NoError(t, err)
			defer func() {
				for _, closeFunc := range backends.CloseFuncs {
					require.NoError(t, closeFunc())
				}
			}()

			var freePages int
			err = backends.NativeSQLStore.GetBaseDB().QueryRow(
				"PRAGMA freelist_count",
			).Scan(&freePages)
			require.NoError(t, err)
			require.Equal(t, autoCompact, freePages == 0)
		})
	}
}
