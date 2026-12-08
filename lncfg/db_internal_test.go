package lncfg

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btclog/v2"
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
		t.Context(), tmpDir, tmpDir, tmpDir, false, false,
		btclog.Disabled,
	)

	// Assert startup refuses with migration guidance instead of opening.
	require.ErrorContains(t, err, "automatic migration is not supported")
}
