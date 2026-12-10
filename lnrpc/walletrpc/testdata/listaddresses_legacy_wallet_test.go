//go:build walletrpc && kvdb_sqlite && kvdb_postgres

package walletrpc

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/lightningnetwork/lnd/blockcache"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/btcwallet"
	"github.com/stretchr/testify/require"
)

// openListAddressesWallet loads the saved wallet through lnd's legacy API.
// Each adapter receives the contents of the same private bbolt snapshot.
//
// TODO(yy): remove it once kvdb is deprecated.
func openListAddressesWallet(b *testing.B,
	fixtureDir, workload, backend string) lnwallet.WalletController {

	b.Helper()

	fixture := filepath.Join(fixtureDir, "kvdb", workload+".db")
	path := copyListAddressesFixture(b, fixture, lncfg.WalletDBName)
	boltCfg := lncfg.DefaultDB().Bolt

	// The local loader owns its database. For a SQL adapter, open and
	// seed the external database before handing it to the same loader.
	var option btcwallet.LoaderOption
	if backend == "kvdb" {
		option = btcwallet.LoaderWithLocalWalletDB(
			filepath.Dir(path), boltCfg.NoFreelistSync,
			boltCfg.DBTimeout,
		)
	} else {
		db := openLegacyListAddressesSQL(b, backend)
		seedLegacyListAddressesSQL(b, db, path)
		option = btcwallet.LoaderWithExternalWalletDB(db)
	}

	// OpenExistingWallet starts the legacy wallet's locker. Its loader
	// owns unloading it, which runs before the external handle closes.
	params := &chaincfg.RegressionNetParams
	loader, err := btcwallet.NewWalletLoader(params, 0, option)
	require.NoError(b, err)
	inner, err := loader.OpenExistingWallet([]byte("public"), false)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, loader.UnloadWallet()) })
	require.NoError(b, inner.Unlock([]byte("private"), nil))

	w, err := btcwallet.New(btcwallet.Config{
		Wallet:    inner,
		NetParams: params,
		CoinType:  params.HDCoinType,
	}, blockcache.NewBlockCache(1024))
	require.NoError(b, err)

	return w
}

// openLegacyListAddressesSQL opens the same KVDB adapter and wallet namespace
// that the baseline lnd uses for the selected SQL engine.
//
// TODO(yy): remove it once kvdb is deprecated.
func openLegacyListAddressesSQL(b *testing.B, backend string) kvdb.Backend {
	b.Helper()

	cfg := lncfg.DefaultDB()
	cfg.Backend = backend
	ctx := b.Context()

	// Use SQLite's temporary file or the runner's private PostgreSQL
	// database. Keep each engine's normal lnd wallet configuration.
	var openArgs []any
	if backend == "sqlite" {
		openArgs = []any{
			ctx, lncfg.GetSqliteConfigKVDB(cfg.Sqlite), b.TempDir(),
			lncfg.SqliteChainDBName, lncfg.NSWalletDB,
		}
	} else {
		cfg.Postgres.Dsn = os.Getenv("BTCWALLET_BENCH_POSTGRES_DSN")
		require.NotEmpty(b, cfg.Postgres.Dsn,
			"PostgreSQL requires BTCWALLET_BENCH_POSTGRES_DSN")
		pg := lncfg.GetPostgresConfigKVDB(cfg.Postgres)
		pg.WithGlobalLock = cfg.Postgres.WalletDBWithGlobalLock
		openArgs = []any{ctx, pg, lncfg.NSWalletDB}
	}

	require.NoError(b, cfg.Init(ctx, ""))
	db, err := kvdb.Open(backend, openArgs...)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, db.Close()) })

	return db
}

// seedLegacyListAddressesSQL copies the closed bbolt wallet into the selected
// SQL adapter before the RPC benchmark opens it.
//
// TODO(yy): remove it once kvdb is deprecated.
func seedLegacyListAddressesSQL(b *testing.B, dst kvdb.Backend, path string) {
	b.Helper()

	src, err := kvdb.Open(
		kvdb.BoltBackendName, path, false, kvdb.DefaultDBTimeout, true,
	)
	require.NoError(b, err)
	defer func() { require.NoError(b, src.Close()) }()

	// One destination transaction keeps a failed import from leaving a
	// partial wallet. Refuse to overlay data in a reused SQL namespace.
	err = kvdb.View(src, func(readTx kvdb.RTx) error {
		return kvdb.Update(dst, func(writeTx kvdb.RwTx) error {
			if err := writeTx.ForEachBucket(func([]byte) error {
				return errors.New("legacy SQL wallet fixture " +
					"must be empty")
			}); err != nil {
				return err
			}

			return readTx.ForEachBucket(func(key []byte) error {
				bucket, err := writeTx.CreateTopLevelBucket(key)
				if err != nil {
					return err
				}

				return copyListAddressesBucket(
					readTx.ReadBucket(key), bucket,
				)
			})
		}, func() {})
	}, func() {})
	require.NoError(b, err)
}

// copyListAddressesBucket copies a bucket's sequence and entries recursively.
// Values are written while their source read transaction is still open.
//
// TODO(yy): remove it once kvdb is deprecated.
func copyListAddressesBucket(src kvdb.RBucket, dst kvdb.RwBucket) error {
	if seq := src.Sequence(); seq != 0 {
		if err := dst.SetSequence(seq); err != nil {
			return err
		}
	}

	// The walletdb iterator identifies child buckets by their nil value.
	return src.ForEach(func(key, value []byte) error {
		if value != nil {
			return dst.Put(key, value)
		}

		child, err := dst.CreateBucket(key)
		if err != nil {
			return err
		}

		return copyListAddressesBucket(src.NestedReadBucket(key), child)
	})
}
