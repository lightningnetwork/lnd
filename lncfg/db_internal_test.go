package lncfg

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btclog/v2"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/kvdb/sqlite"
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
