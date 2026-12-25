package lncfg

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btclog/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/kvdb/etcd"
	"github.com/lightningnetwork/lnd/kvdb/postgres"
	"github.com/lightningnetwork/lnd/kvdb/sqlbase"
	"github.com/lightningnetwork/lnd/kvdb/sqlite"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/sqldb"
)

const (
	ChannelDBName     = "channel.db"
	MacaroonDBName    = "macaroons.db"
	DecayedLogDbName  = "sphinxreplay.db"
	TowerClientDBName = "wtclient.db"
	TowerServerDBName = "watchtower.db"
	WalletDBName      = "wallet.db"
	NeutrinoDBName    = "neutrino.db"

	SqliteChannelDBName  = "channel.sqlite"
	SqliteChainDBName    = "chain.sqlite"
	SqliteWalletDBName   = "wallet.sqlite"
	SqliteNeutrinoDBName = "neutrino.sqlite"
	SqliteTowerDBName    = "watchtower.sqlite"
	SqliteNativeDBName   = "lnd.sqlite"

	BoltBackend                = "bolt"
	EtcdBackend                = "etcd"
	PostgresBackend            = "postgres"
	SqliteBackend              = "sqlite"
	DefaultBatchCommitInterval = 500 * time.Millisecond

	defaultPostgresMaxConnections = 50

	// sqliteAutoVacuumIncremental is the value that SQLite's auto_vacuum
	// pragma reports for a database that tracks its free pages, but only
	// releases them when asked to with the incremental_vacuum pragma.
	sqliteAutoVacuumIncremental = 2

	// sqliteCompactBatchPages is the number of free pages that are released
	// per transaction when compacting a SQLite database. Using batches
	// allows the WAL file to be checkpointed in between, so it doesn't grow
	// with the total number of free pages.
	sqliteCompactBatchPages = 10_000

	// NSChannelDB is the namespace name that we use for the combined graph
	// and channel state DB.
	NSChannelDB = "channeldb"

	// NSMacaroonDB is the namespace name that we use for the macaroon DB.
	NSMacaroonDB = "macaroondb"

	// NSDecayedLogDB is the namespace name that we use for the sphinx
	// replay a.k.a. decayed log DB.
	NSDecayedLogDB = "decayedlogdb"

	// NSTowerClientDB is the namespace name that we use for the watchtower
	// client DB.
	NSTowerClientDB = "towerclientdb"

	// NSTowerServerDB is the namespace name that we use for the watchtower
	// server DB.
	NSTowerServerDB = "towerserverdb"

	// NSWalletDB is the namespace name that we use for the wallet DB.
	NSWalletDB = "walletdb"

	// NSNeutrinoDB is the namespace name that we use for the neutrino DB.
	NSNeutrinoDB = "neutrinodb"
)

// ErrDirtyNativeSQLWallet is returned when a native SQL wallet database has an
// interrupted dirty schema migration on startup.
var ErrDirtyNativeSQLWallet = errors.New("native SQL wallet database has " +
	"a dirty schema migration")

// DB holds database configuration for LND.
//
//nolint:ll
type DB struct {
	Backend string `long:"backend" description:"The selected database backend."`

	BatchCommitInterval time.Duration `long:"batch-commit-interval" description:"The maximum duration the channel graph batch schedulers will wait before attempting to commit a batch of pending updates. This can be tradeoff database contenion for commit latency."`

	Etcd *etcd.Config `group:"etcd" namespace:"etcd" description:"Etcd settings."`

	Bolt *kvdb.BoltConfig `group:"bolt" namespace:"bolt" description:"Bolt settings."`

	Postgres *sqldb.PostgresConfig `group:"postgres" namespace:"postgres" description:"Postgres settings."`

	Sqlite *sqldb.SqliteConfig `group:"sqlite" namespace:"sqlite" description:"Sqlite settings."`

	SqliteAutoCompact bool `long:"sqlite-auto-compact" description:"Whether the SQLite databases used within lnd should automatically be compacted on every startup. This returns the disk space of deleted data to the file system. Startup is blocked until the compaction is complete, which can take a long time if a lot of data was deleted. This option has no effect if the sqlite backend is not in use."`

	UseNativeSQL bool `long:"use-native-sql" description:"If set to true, native SQL will be used instead of KV emulation for tables that support it. Subsystems which support native SQL tables: Invoices, Graph."`

	UseNativeSQLWallet bool `long:"use-native-sql-wallet" description:"If set to true, native SQL wallet storage will be used for newly created wallets when using SQLite or Postgres backends. Automatic migration from existing KVDB wallets is not supported."`

	SkipNativeSQLMigration bool `long:"skip-native-sql-migration" description:"If set to true, the KV to native SQL migration will be skipped. Note that this option is intended for users who experience non-resolvable migration errors. Enabling after there is a non-resolvable migration error that resulted in an incomplete migration will cause that partial migration to be abandoned and ignored and an empty database will be used instead. Since invoices are currently the only native SQL database used, our channels will still work but the invoice history will be forgotten. This option has no effect if native SQL is not in use (db.use-native-sql=false)."`

	NoGraphCache bool `long:"no-graph-cache" description:"Don't use the in-memory graph cache for path finding. Much slower but uses less RAM. Can only be used with a bolt database backend."`

	SyncGraphCacheLoad bool `long:"sync-graph-cache-load" description:"Force synchronous loading of the graph cache. This will block the startup until the graph cache is fully loaded into memory. This is useful if any bugs appear with the new async loading feature of the graph cache."`

	PruneRevocation bool `long:"prune-revocation" description:"Run the optional migration that prunes the revocation logs to save disk space."`

	NoRevLogAmtData bool `long:"no-rev-log-amt-data" description:"If set, the to-local and to-remote output amounts of revoked commitment transactions will not be stored in the revocation log. Note that once this data is lost, a watchtower client will not be able to back up the revoked state."`

	NoGcDecayedLog bool `long:"no-gc-decayed-log" description:"Do not run the optional migration that garbage collects the decayed log to save disk space."`
}

// DefaultDB creates and returns a new default DB config.
func DefaultDB() *DB {
	return &DB{
		Backend:             BoltBackend,
		BatchCommitInterval: DefaultBatchCommitInterval,
		Bolt: &kvdb.BoltConfig{
			NoFreelistSync:    true,
			AutoCompactMinAge: kvdb.DefaultBoltAutoCompactMinAge,
			DBTimeout:         kvdb.DefaultDBTimeout,
		},
		Etcd: &etcd.Config{
			// Allow at most 32 MiB messages by default.
			MaxMsgSize: 32768 * 1024,
		},
		Postgres: &sqldb.PostgresConfig{
			MaxConnections: defaultPostgresMaxConnections,
			// Normally we don't use a global lock for channeldb
			// access, but if a user encounters huge concurrency
			// issues, they can enable this to use a global lock.
			ChannelDBWithGlobalLock: false,
			// Default to true to maintain safe single-writer
			// behavior until the wallet subsystem is upgraded to
			// a native sql schema.
			WalletDBWithGlobalLock: true,
			// Read-write transactions stay at SERIALIZABLE until
			// the relaxed level has had enough soak time on real
			// nodes.
			TxIsolation: sqldb.TxIsolationSerializable,
			QueryConfig: *sqldb.DefaultPostgresConfig(),
		},
		Sqlite: &sqldb.SqliteConfig{
			MaxConnections: sqldb.DefaultSqliteMaxConns,
			BusyTimeout:    sqldb.DefaultSqliteBusyTimeout,
			QueryConfig:    *sqldb.DefaultSQLiteConfig(),
		},
		UseNativeSQL:           false,
		UseNativeSQLWallet:     false,
		SkipNativeSQLMigration: false,
	}
}

// Validate validates the DB config.
func (db *DB) Validate() error {
	switch db.Backend {
	case BoltBackend:
		if db.UseNativeSQL {
			return fmt.Errorf("cannot use native SQL with bolt " +
				"backend")
		}
		if db.UseNativeSQLWallet {
			return fmt.Errorf("cannot use native SQL wallet " +
				"with bolt backend")
		}

	case SqliteBackend:
		if err := db.Sqlite.Validate(); err != nil {
			return err
		}
	case PostgresBackend:
		if err := db.Postgres.Validate(); err != nil {
			return err
		}

	case EtcdBackend:
		if db.UseNativeSQL {
			return fmt.Errorf("cannot use native SQL with etcd " +
				"backend")
		}
		if db.UseNativeSQLWallet {
			return fmt.Errorf("cannot use native SQL wallet " +
				"with etcd backend")
		}

		if !db.Etcd.Embedded && db.Etcd.Host == "" {
			return fmt.Errorf("etcd host must be set")
		}

	default:
		return fmt.Errorf("unknown backend, must be either '%v', "+
			"'%v', '%v' or '%v'", BoltBackend, EtcdBackend,
			PostgresBackend, SqliteBackend)
	}

	// The path finding uses a manual read transaction that's open for a
	// potentially long time. That works fine with the locking model of
	// bbolt but can lead to locks or rolled back transactions with etcd or
	// postgres. And since we already have a smaller memory footprint for
	// remote database setups (due to not needing to memory-map the bbolt DB
	// files), we can keep the graph in memory instead. But for mobile
	// devices the tradeoff between a smaller memory footprint and the
	// longer time needed for path finding might be a desirable one.
	if db.NoGraphCache && db.Backend != BoltBackend {
		return fmt.Errorf("cannot use no-graph-cache with database "+
			"backend '%v'", db.Backend)
	}

	return nil
}

// Init should be called upon start to pre-initialize database access dependent
// on configuration.
func (db *DB) Init(ctx context.Context, dbPath string) error {
	// Start embedded etcd server if requested.
	switch {
	case db.Backend == EtcdBackend && db.Etcd.Embedded:
		cfg, _, err := kvdb.StartEtcdTestBackend(
			dbPath, db.Etcd.EmbeddedClientPort,
			db.Etcd.EmbeddedPeerPort, db.Etcd.EmbeddedLogFile,
		)
		if err != nil {
			return err
		}

		// Override the original config with the config for
		// the embedded instance.
		db.Etcd = cfg

	case db.Backend == PostgresBackend:
		sqlbase.Init(db.Postgres.MaxConnections)

	case db.Backend == SqliteBackend:
		sqlbase.Init(db.Sqlite.MaxConns())
	}

	return nil
}

// DatabaseBackends is a two-tuple that holds the set of active database
// backends for the daemon. The two backends we expose are the graph database
// backend, and the channel state backend.
type DatabaseBackends struct {
	// GraphDB points to the database backend that contains the less
	// critical data that is accessed often, such as the channel graph and
	// chain height hints.
	GraphDB kvdb.Backend

	// ChanStateDB points to a possibly networked replicated backend that
	// contains the critical channel state related data.
	ChanStateDB kvdb.Backend

	// HeightHintDB points to a possibly networked replicated backend that
	// contains the chain height hint related data.
	HeightHintDB kvdb.Backend

	// MacaroonDB points to a database backend that stores the macaroon root
	// keys.
	MacaroonDB kvdb.Backend

	// DecayedLogDB points to a database backend that stores the decayed log
	// data.
	DecayedLogDB kvdb.Backend

	// TowerClientDB points to a database backend that stores the watchtower
	// client data. This might be nil if the watchtower client is disabled.
	TowerClientDB kvdb.Backend

	// TowerServerDB points to a database backend that stores the watchtower
	// server data. This might be nil if the watchtower server is disabled.
	TowerServerDB kvdb.Backend

	// WalletDBCfg configures the managed wallet's database backend.
	WalletDBCfg wallet.ManagerConfig

	// WalletDBProbe opens an existing legacy KVDB wallet database without
	// creating a new bbolt file. Separate from WalletDBCfg.OpenKVDB (which
	// creates wallet.db via kvdb.GetBoltBackend when absent), this probe
	// lets pre-unlock discovery check existence and must be closed by the
	// caller. Nil when native SQL wallet storage is selected.
	//
	// TODO(yy): remove it once kvdb is deprecated so NewManager + Start
	// handles wallet discovery directly.
	WalletDBProbe func(context.Context) (walletdb.DB, error)

	// NativeSQLStore holds a reference to the native SQL store that can
	// be used for native SQL queries for tables that already support it.
	// This may be nil if the use-native-sql flag was not set.
	NativeSQLStore sqldb.DB

	// Remote indicates whether the database backends are remote, possibly
	// replicated instances or local bbolt or sqlite backed databases.
	Remote bool

	// CloseFuncs is a map of close functions for each of the initialized
	// DB backends keyed by their namespace name.
	CloseFuncs map[string]func() error
}

// GetPostgresConfigKVDB converts a sqldb.PostgresConfig to a kvdb
// postgres.Config.
func GetPostgresConfigKVDB(cfg *sqldb.PostgresConfig) *postgres.Config {
	return &postgres.Config{
		Dsn:                   cfg.Dsn,
		Timeout:               cfg.Timeout,
		MaxConnections:        cfg.MaxConnections,
		WriteTxRepeatableRead: cfg.WriteTxRepeatableRead(),
	}
}

// GetSqliteConfigKVDB converts a sqldb.SqliteConfig to a kvdb sqlite.Config.
func GetSqliteConfigKVDB(cfg *sqldb.SqliteConfig) *sqlite.Config {
	return &sqlite.Config{
		Timeout:        cfg.Timeout,
		BusyTimeout:    cfg.BusyTimeout,
		MaxConnections: cfg.MaxConnections,
		PragmaOptions:  cfg.PragmaOptions,
	}
}

// GetBackends returns a set of kvdb.Backends as set in the DB config.
//
// The quit channel is closed once the daemon starts shutting down. The SQL
// backed kv stores use it to abort a transaction retry loop, so that a
// transaction which keeps hitting serialization errors can't delay shutdown for
// the length of its retry budget. It may be nil, in which case the retry loops
// are only bound by their own budgets.
//
//nolint:funlen
func (db *DB) GetBackends(ctx context.Context, quit <-chan struct{}, chanDBPath,
	walletDBPath, towerServerDBPath string, towerClientEnabled,
	towerServerEnabled bool, logger btclog.Logger) (*DatabaseBackends,
	error) {

	// Native SQL opt-in must not hide a local legacy wallet on either
	// SQL database backend.
	//
	// TODO(yy): remove it once kvdb is deprecated.
	if db.UseNativeSQLWallet &&
		(db.Backend == PostgresBackend || db.Backend == SqliteBackend) {

		boltWalletPath := filepath.Join(walletDBPath, WalletDBName)
		if lnrpc.FileExists(boltWalletPath) {
			return nil, fmt.Errorf("cannot enable "+
				"--db.use-native-sql-wallet: legacy bbolt "+
				"wallet database %q exists; automatic "+
				"migration is not supported, remove "+
				"--db.use-native-sql-wallet to open the "+
				"existing wallet", boltWalletPath)
		}
	}

	// We keep track of all the kvdb backends we actually open and return a
	// reference to their close function so they can be cleaned up properly
	// on error or shutdown.
	closeFuncs := make(map[string]func() error)

	// If we need to return early because of an error, we invoke any close
	// function that has been initialized so far.
	returnEarly := true
	defer func() {
		if !returnEarly {
			return
		}

		for _, closeFunc := range closeFuncs {
			_ = closeFunc()
		}
	}()

	switch db.Backend {
	case EtcdBackend:
		// As long as the graph data, channel state and height hint
		// cache are all still in the channel.db file in bolt, we
		// replicate the same behavior here and use the same etcd
		// backend for those three sub DBs. But we namespace it properly
		// to make such a split even easier in the future. This will
		// break lnd for users that ran on etcd with 0.13.x since that
		// code used the root namespace. We assume that nobody used etcd
		// for mainnet just yet since that feature was clearly marked as
		// experimental in 0.13.x.
		etcdBackend, err := kvdb.Open(
			kvdb.EtcdBackendName, ctx,
			db.Etcd.CloneWithSubNamespace(NSChannelDB),
		)
		if err != nil {
			return nil, fmt.Errorf("error opening etcd DB: %w", err)
		}
		closeFuncs[NSChannelDB] = etcdBackend.Close

		etcdMacaroonBackend, err := kvdb.Open(
			kvdb.EtcdBackendName, ctx,
			db.Etcd.CloneWithSubNamespace(NSMacaroonDB),
		)
		if err != nil {
			return nil, fmt.Errorf("error opening etcd macaroon "+
				"DB: %v", err)
		}
		closeFuncs[NSMacaroonDB] = etcdMacaroonBackend.Close

		etcdDecayedLogBackend, err := kvdb.Open(
			kvdb.EtcdBackendName, ctx,
			db.Etcd.CloneWithSubNamespace(NSDecayedLogDB),
		)
		if err != nil {
			return nil, fmt.Errorf("error opening etcd decayed "+
				"log DB: %v", err)
		}
		closeFuncs[NSDecayedLogDB] = etcdDecayedLogBackend.Close

		etcdTowerClientBackend, err := kvdb.Open(
			kvdb.EtcdBackendName, ctx,
			db.Etcd.CloneWithSubNamespace(NSTowerClientDB),
		)
		if err != nil {
			return nil, fmt.Errorf("error opening etcd tower "+
				"client DB: %v", err)
		}
		closeFuncs[NSTowerClientDB] = etcdTowerClientBackend.Close

		etcdTowerServerBackend, err := kvdb.Open(
			kvdb.EtcdBackendName, ctx,
			db.Etcd.CloneWithSubNamespace(NSTowerServerDB),
		)
		if err != nil {
			return nil, fmt.Errorf("error opening etcd tower "+
				"server DB: %v", err)
		}
		closeFuncs[NSTowerServerDB] = etcdTowerServerBackend.Close

		// Configure a lazy KVDB opener using the daemon lifetime
		// context because kvdb/etcd retains the context passed to Open
		// across the lifetime of the opened walletdb.DB handle.
		//
		// TODO(yy): remove it once kvdb is deprecated.
		etcdWalletCfg := db.Etcd.
			CloneWithSubNamespace(NSWalletDB).
			CloneWithSingleWriter()
		walletDBCfg := newKVDBManagerConfig(
			func() (walletdb.DB, error) {
				return kvdb.Open(
					kvdb.EtcdBackendName, ctx,
					etcdWalletCfg,
				)
			},
		)

		returnEarly = false

		return &DatabaseBackends{
			GraphDB:       etcdBackend,
			ChanStateDB:   etcdBackend,
			HeightHintDB:  etcdBackend,
			MacaroonDB:    etcdMacaroonBackend,
			DecayedLogDB:  etcdDecayedLogBackend,
			TowerClientDB: etcdTowerClientBackend,
			TowerServerDB: etcdTowerServerBackend,
			WalletDBCfg:   walletDBCfg,
			WalletDBProbe: walletDBCfg.OpenKVDB,
			Remote:        true,
			CloseFuncs:    closeFuncs,
		}, nil

	case PostgresBackend:
		// Convert the sqldb PostgresConfig to a kvdb postgres.Config.
		// This is a temporary measure until we migrate all kvdb SQL
		// users to native SQL.
		postgresConfig := GetPostgresConfigKVDB(db.Postgres)
		postgresConfig.Quit = quit

		// Create a separate config for channeldb with the global lock
		// setting if configured.
		postgresConfigChannelDB := GetPostgresConfigKVDB(db.Postgres)
		postgresConfigChannelDB.WithGlobalLock = db.Postgres.
			ChannelDBWithGlobalLock
		postgresConfigChannelDB.Quit = quit

		postgresBackend, err := kvdb.Open(
			kvdb.PostgresBackendName, ctx,
			postgresConfigChannelDB, NSChannelDB,
		)
		if err != nil {
			return nil, fmt.Errorf("error opening postgres graph "+
				"DB: %v", err)
		}
		closeFuncs[NSChannelDB] = postgresBackend.Close

		postgresMacaroonBackend, err := kvdb.Open(
			kvdb.PostgresBackendName, ctx,
			postgresConfig, NSMacaroonDB,
		)
		if err != nil {
			return nil, fmt.Errorf("error opening postgres "+
				"macaroon DB: %v", err)
		}
		closeFuncs[NSMacaroonDB] = postgresMacaroonBackend.Close

		postgresDecayedLogBackend, err := kvdb.Open(
			kvdb.PostgresBackendName, ctx,
			postgresConfig, NSDecayedLogDB,
		)
		if err != nil {
			return nil, fmt.Errorf("error opening postgres "+
				"decayed log DB: %v", err)
		}
		closeFuncs[NSDecayedLogDB] = postgresDecayedLogBackend.Close

		postgresTowerClientBackend, err := kvdb.Open(
			kvdb.PostgresBackendName, ctx,
			postgresConfig, NSTowerClientDB,
		)
		if err != nil {
			return nil, fmt.Errorf("error opening postgres tower "+
				"client DB: %v", err)
		}
		closeFuncs[NSTowerClientDB] = postgresTowerClientBackend.Close

		postgresTowerServerBackend, err := kvdb.Open(
			kvdb.PostgresBackendName, ctx,
			postgresConfig, NSTowerServerDB,
		)
		if err != nil {
			return nil, fmt.Errorf("error opening postgres tower "+
				"server DB: %v", err)
		}
		closeFuncs[NSTowerServerDB] = postgresTowerServerBackend.Close

		walletDBCfg, err := resolvePostgresWalletConfig(
			ctx, quit, db.Postgres, db.UseNativeSQLWallet,
		)
		if err != nil {
			return nil, err
		}

		var nativeSQLStore sqldb.DB
		if db.UseNativeSQL {
			nativePostgresStore, err := sqldb.NewPostgresStore(
				db.Postgres,
			)
			if err != nil {
				return nil, fmt.Errorf("error opening "+
					"native postgres store: %v", err)
			}

			nativeSQLStore = nativePostgresStore
			closeFuncs[PostgresBackend] = nativePostgresStore.Close
		}

		// Warn if the user is trying to switch over to a Postgres DB
		// while there is a wallet or channel bbolt DB still present.
		warnExistingBoltDBs(
			logger, "postgres", walletDBPath, WalletDBName,
		)
		warnExistingBoltDBs(
			logger, "postgres", chanDBPath, ChannelDBName,
		)

		returnEarly = false

		return &DatabaseBackends{
			GraphDB:        postgresBackend,
			ChanStateDB:    postgresBackend,
			HeightHintDB:   postgresBackend,
			MacaroonDB:     postgresMacaroonBackend,
			DecayedLogDB:   postgresDecayedLogBackend,
			TowerClientDB:  postgresTowerClientBackend,
			TowerServerDB:  postgresTowerServerBackend,
			WalletDBCfg:    walletDBCfg,
			WalletDBProbe:  walletDBCfg.OpenKVDB,
			NativeSQLStore: nativeSQLStore,
			Remote:         true,
			CloseFuncs:     closeFuncs,
		}, nil

	case SqliteBackend:
		// Convert the sqldb SqliteConfig to a kvdb sqlite.Config.
		// This is a temporary measure until we migrate all kvdb SQL
		// users to native SQL.
		sqliteConfig := GetSqliteConfigKVDB(db.Sqlite)
		sqliteConfig.Quit = quit

		// Compact the database files before opening any of the
		// backends below, so that there are no other connections that
		// compete for the write lock.
		if db.SqliteAutoCompact {
			dbPaths := []string{
				filepath.Join(chanDBPath, SqliteChannelDBName),
				filepath.Join(chanDBPath, SqliteNativeDBName),
				filepath.Join(walletDBPath, SqliteChainDBName),
				filepath.Join(
					towerServerDBPath, SqliteTowerDBName,
				),
			}
			for _, dbPath := range dbPaths {
				err := compactSqliteDB(
					ctx, quit, dbPath,
					db.Sqlite.BusyTimeout, logger,
				)
				if err != nil {
					return nil, fmt.Errorf("error "+
						"compacting sqlite DB %s: %w",
						dbPath, err)
				}
			}
		}

		// Note that for sqlite, we put kv tables for the channel.db,
		// wtclient.db and sphinxreplay.db all in the channel.sqlite db.
		// The tables for wallet.db and macaroon.db are in the
		// chain.sqlite db and watchtower.db tables are in the
		// watchtower.sqlite db. The reason for the multiple sqlite dbs
		// is twofold. The first reason is that it maintains the file
		// structure that users are used to. The second reason is the
		// fact that sqlite only supports one writer at a time which
		// would cause deadlocks in the code due to the wallet db often
		// being accessed during a write to another db.
		sqliteBackend, err := kvdb.Open(
			kvdb.SqliteBackendName, ctx, sqliteConfig, chanDBPath,
			SqliteChannelDBName, NSChannelDB,
		)
		if err != nil {
			return nil, fmt.Errorf("error opening sqlite graph "+
				"DB: %v", err)
		}
		closeFuncs[NSChannelDB] = sqliteBackend.Close

		sqliteMacaroonBackend, err := kvdb.Open(
			kvdb.SqliteBackendName, ctx, sqliteConfig, walletDBPath,
			SqliteChainDBName, NSMacaroonDB,
		)
		if err != nil {
			return nil, fmt.Errorf("error opening sqlite "+
				"macaroon DB: %v", err)
		}
		closeFuncs[NSMacaroonDB] = sqliteMacaroonBackend.Close

		sqliteDecayedLogBackend, err := kvdb.Open(
			kvdb.SqliteBackendName, ctx, sqliteConfig, chanDBPath,
			SqliteChannelDBName, NSDecayedLogDB,
		)
		if err != nil {
			return nil, fmt.Errorf("error opening sqlite decayed "+
				"log DB: %v", err)
		}
		closeFuncs[NSDecayedLogDB] = sqliteDecayedLogBackend.Close

		sqliteTowerClientBackend, err := kvdb.Open(
			kvdb.SqliteBackendName, ctx, sqliteConfig, chanDBPath,
			SqliteChannelDBName, NSTowerClientDB,
		)
		if err != nil {
			return nil, fmt.Errorf("error opening sqlite tower "+
				"client DB: %v", err)
		}
		closeFuncs[NSTowerClientDB] = sqliteTowerClientBackend.Close

		sqliteTowerServerBackend, err := kvdb.Open(
			kvdb.SqliteBackendName, ctx, sqliteConfig,
			towerServerDBPath, SqliteTowerDBName, NSTowerServerDB,
		)
		if err != nil {
			return nil, fmt.Errorf("error opening sqlite tower "+
				"server DB: %v", err)
		}
		closeFuncs[NSTowerServerDB] = sqliteTowerServerBackend.Close

		walletDBCfg, err := resolveSqliteWalletConfig(
			ctx, sqliteConfig, walletDBPath, db.UseNativeSQLWallet,
		)
		if err != nil {
			return nil, err
		}

		var nativeSQLStore sqldb.DB
		if db.UseNativeSQL {
			nativeSQLiteStore, err := sqldb.NewSqliteStore(
				db.Sqlite,
				path.Join(chanDBPath, SqliteNativeDBName),
			)
			if err != nil {
				return nil, fmt.Errorf("error opening "+
					"native SQLite store: %v", err)
			}

			nativeSQLStore = nativeSQLiteStore
			closeFuncs[SqliteBackend] = nativeSQLiteStore.Close
		}

		// Warn if the user is trying to switch over to a sqlite DB
		// while there is a wallet or channel bbolt DB still present.
		warnExistingBoltDBs(
			logger, "sqlite", walletDBPath, WalletDBName,
		)
		warnExistingBoltDBs(
			logger, "sqlite", chanDBPath, ChannelDBName,
		)

		returnEarly = false

		return &DatabaseBackends{
			GraphDB:        sqliteBackend,
			ChanStateDB:    sqliteBackend,
			HeightHintDB:   sqliteBackend,
			MacaroonDB:     sqliteMacaroonBackend,
			DecayedLogDB:   sqliteDecayedLogBackend,
			TowerClientDB:  sqliteTowerClientBackend,
			TowerServerDB:  sqliteTowerServerBackend,
			WalletDBCfg:    walletDBCfg,
			WalletDBProbe:  walletDBCfg.OpenKVDB,
			NativeSQLStore: nativeSQLStore,
			CloseFuncs:     closeFuncs,
		}, nil
	}

	// We're using all bbolt based databases by default.
	boltBackend, err := kvdb.GetBoltBackend(&kvdb.BoltBackendConfig{
		DBPath:            chanDBPath,
		DBFileName:        ChannelDBName,
		DBTimeout:         db.Bolt.DBTimeout,
		NoFreelistSync:    db.Bolt.NoFreelistSync,
		AutoCompact:       db.Bolt.AutoCompact,
		AutoCompactMinAge: db.Bolt.AutoCompactMinAge,
	})
	if err != nil {
		return nil, fmt.Errorf("error opening bolt DB: %w", err)
	}
	closeFuncs[NSChannelDB] = boltBackend.Close

	macaroonBackend, err := kvdb.GetBoltBackend(&kvdb.BoltBackendConfig{
		DBPath:            walletDBPath,
		DBFileName:        MacaroonDBName,
		DBTimeout:         db.Bolt.DBTimeout,
		NoFreelistSync:    db.Bolt.NoFreelistSync,
		AutoCompact:       db.Bolt.AutoCompact,
		AutoCompactMinAge: db.Bolt.AutoCompactMinAge,
	})
	if err != nil {
		return nil, fmt.Errorf("error opening macaroon DB: %w", err)
	}
	closeFuncs[NSMacaroonDB] = macaroonBackend.Close

	decayedLogBackend, err := kvdb.GetBoltBackend(&kvdb.BoltBackendConfig{
		DBPath:            chanDBPath,
		DBFileName:        DecayedLogDbName,
		DBTimeout:         db.Bolt.DBTimeout,
		NoFreelistSync:    db.Bolt.NoFreelistSync,
		AutoCompact:       db.Bolt.AutoCompact,
		AutoCompactMinAge: db.Bolt.AutoCompactMinAge,
	})
	if err != nil {
		return nil, fmt.Errorf("error opening decayed log DB: %w", err)
	}
	closeFuncs[NSDecayedLogDB] = decayedLogBackend.Close

	// The tower client is optional and might not be enabled by the user. We
	// handle it being nil properly in the main server.
	var towerClientBackend kvdb.Backend
	if towerClientEnabled {
		towerClientBackend, err = kvdb.GetBoltBackend(
			&kvdb.BoltBackendConfig{
				DBPath:            chanDBPath,
				DBFileName:        TowerClientDBName,
				DBTimeout:         db.Bolt.DBTimeout,
				NoFreelistSync:    db.Bolt.NoFreelistSync,
				AutoCompact:       db.Bolt.AutoCompact,
				AutoCompactMinAge: db.Bolt.AutoCompactMinAge,
			},
		)
		if err != nil {
			return nil, fmt.Errorf("error opening tower client "+
				"DB: %v", err)
		}
		closeFuncs[NSTowerClientDB] = towerClientBackend.Close
	}

	// The tower server is optional and might not be enabled by the user. We
	// handle it being nil properly in the main server.
	var towerServerBackend kvdb.Backend
	if towerServerEnabled {
		towerServerBackend, err = kvdb.GetBoltBackend(
			&kvdb.BoltBackendConfig{
				DBPath:            towerServerDBPath,
				DBFileName:        TowerServerDBName,
				DBTimeout:         db.Bolt.DBTimeout,
				NoFreelistSync:    db.Bolt.NoFreelistSync,
				AutoCompact:       db.Bolt.AutoCompact,
				AutoCompactMinAge: db.Bolt.AutoCompactMinAge,
			},
		)
		if err != nil {
			return nil, fmt.Errorf("error opening tower server "+
				"DB: %v", err)
		}
		closeFuncs[NSTowerServerDB] = towerServerBackend.Close
	}

	walletDBCfg, probe, err := resolveLocalWalletConfig(
		ctx, walletDBPath, db.Bolt,
	)
	if err != nil {
		return nil, err
	}

	returnEarly = false

	return &DatabaseBackends{
		GraphDB:       boltBackend,
		ChanStateDB:   boltBackend,
		HeightHintDB:  boltBackend,
		MacaroonDB:    macaroonBackend,
		DecayedLogDB:  decayedLogBackend,
		TowerClientDB: towerClientBackend,
		TowerServerDB: towerServerBackend,
		WalletDBCfg:   walletDBCfg,
		WalletDBProbe: probe,
		CloseFuncs:    closeFuncs,
	}, nil
}

// newKVDBManagerConfig wraps openDB in a context-aware wallet.ManagerConfig
// opener for a KVDB-backed wallet store.
//
// TODO(yy): remove it once kvdb is deprecated.
func newKVDBManagerConfig(
	openDB func() (walletdb.DB, error)) wallet.ManagerConfig {

	return wallet.ManagerConfig{
		Backend: wallet.DBBackendKVDB,
		OpenKVDB: func(openCtx context.Context) (walletdb.DB, error) {
			if err := openCtx.Err(); err != nil {
				return nil, err
			}

			return openDB()
		},
	}
}

// NewBoltWalletProbe returns a non-creating Bolt opener for pre-unlock wallet
// discovery at dataSource. Unlike Manager's OpenKVDB opener (which calls
// kvdb.GetBoltBackend and creates wallet.db when absent), this probe opens an
// existing Bolt file without creating or compacting it and must be closed by
// the caller.
//
// TODO(yy): temporary KVDB coexistence guard; remove once KVDB is deprecated so
// NewManager + Start handles wallet discovery directly.
func NewBoltWalletProbe(dataSource string, noFreelistSync bool,
	dbTimeout time.Duration) func(context.Context) (walletdb.DB, error) {

	if dbTimeout == 0 {
		dbTimeout = kvdb.DefaultDBTimeout
	}

	return func(ctx context.Context) (walletdb.DB, error) {
		// Check cancellation before acquiring Bolt's file lock.
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		return kvdb.Open(
			kvdb.BoltBackendName, dataSource, noFreelistSync,
			dbTimeout, true,
		)
	}
}

// nativeWalletProbe describes how to inspect a native SQL wallet store without
// creating schemas or tables, and how to name it in errors.
type nativeWalletProbe struct {
	// location names the wallet store in errors, e.g. the SQLite file path
	// or the PostgreSQL schema.
	location string

	// removeHint tells the operator how to remove an incomplete wallet
	// store that holds no wallet yet.
	removeHint string

	// migrationsTableQuery reports whether the schema_migrations table of
	// the wallet store exists.
	migrationsTableQuery string

	// migrationsQuery returns the version and dirty flag recorded in the
	// schema_migrations table of the wallet store.
	migrationsQuery string

	// tableQuery reports whether the wallets table exists.
	tableQuery string

	// walletQuery reports whether the wallets table has at least one row.
	walletQuery string
}

// nativeWalletSchemaDirty reports whether a native SQL wallet's
// schema_migrations table exists and records a dirty migration state, along
// with the recorded version. A missing or empty schema_migrations table is
// treated as clean.
func nativeWalletSchemaDirty(ctx context.Context, db *sql.DB,
	probe *nativeWalletProbe) (bool, int64, error) {

	var hasMigrationsTable bool
	err := db.QueryRowContext(ctx, probe.migrationsTableQuery).Scan(
		&hasMigrationsTable,
	)
	if err != nil || !hasMigrationsTable {
		return false, 0, err
	}

	var (
		version int64
		dirty   bool
	)
	err = db.QueryRowContext(ctx, probe.migrationsQuery).Scan(
		&version, &dirty,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return false, 0, nil
	}
	if err != nil {
		return false, 0, err
	}

	return dirty, version, nil
}

// nativeWalletRowExists reports whether the wallets table exists and contains
// at least one wallet row.
func nativeWalletRowExists(ctx context.Context, db *sql.DB,
	probe *nativeWalletProbe) (bool, error) {

	var exists bool
	err := db.QueryRowContext(ctx, probe.tableQuery).Scan(&exists)
	if err != nil || !exists {
		return false, err
	}

	err = db.QueryRowContext(ctx, probe.walletQuery).Scan(&exists)

	return exists, err
}

// dirtyNativeWalletError builds the error returned for a dirty native SQL
// wallet schema. Removal is only suggested when the store is known to hold no
// wallet, because a populated store contains the wallet's keys.
func dirtyNativeWalletError(probe *nativeWalletProbe, version int64,
	hasWallet bool, rowErr error) error {

	switch {
	case rowErr != nil:
		return fmt.Errorf("%w at version %d in %s; could not check "+
			"for wallet data (%v), so do not remove it and "+
			"repair the interrupted migration manually before "+
			"restarting", ErrDirtyNativeSQLWallet, version,
			probe.location, rowErr)

	case hasWallet:
		return fmt.Errorf("%w at version %d in %s; it contains "+
			"wallet data, so do not remove it and repair the "+
			"interrupted migration manually before restarting",
			ErrDirtyNativeSQLWallet, version, probe.location)

	default:
		return fmt.Errorf("%w at version %d in %s; it holds no "+
			"wallet yet because wallet creation was "+
			"interrupted, %s before restarting to create the "+
			"wallet again", ErrDirtyNativeSQLWallet, version,
			probe.location, probe.removeHint)
	}
}

// probeNativeWalletRow checks whether a native SQL wallet schema is clean and
// whether its wallet table exists and contains at least one wallet row without
// creating schemas or tables. It returns ErrDirtyNativeSQLWallet when the
// schema records an interrupted migration, so that an interrupted first-time
// creation does not report a non-existing wallet and fail again on the next
// wallet creation attempt.
func probeNativeWalletRow(ctx context.Context, db *sql.DB,
	probe *nativeWalletProbe) (bool, error) {

	dirty, version, err := nativeWalletSchemaDirty(ctx, db, probe)
	if err != nil {
		return false, err
	}

	hasWallet, err := nativeWalletRowExists(ctx, db, probe)
	if dirty {
		return false, dirtyNativeWalletError(
			probe, version, hasWallet, err,
		)
	}

	return hasWallet, err
}

// hasNativeSQLiteWallet reports whether a native SQLite wallet database at
// sqlitePath exists on disk and contains at least one wallet row, without
// creating or modifying database files. It returns ErrDirtyNativeSQLWallet if
// the database records an interrupted schema migration.
//
// TODO(yy): temporary KVDB coexistence guard; remove once KVDB is deprecated so
// NewManager + Start handles wallet discovery directly.
func hasNativeSQLiteWallet(ctx context.Context,
	sqlitePath string) (bool, error) {

	_, err := os.Stat(sqlitePath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	absPath, err := filepath.Abs(sqlitePath)
	if err != nil {
		return false, err
	}

	uriPath := filepath.ToSlash(absPath)
	if !strings.HasPrefix(uriPath, "/") {
		uriPath = "/" + uriPath
	}
	dsn := (&url.URL{
		Scheme:   "file",
		Path:     uriPath,
		RawQuery: "mode=ro",
	}).String()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return false, err
	}
	defer func() {
		_ = db.Close()
	}()

	return probeNativeWalletRow(ctx, db, &nativeWalletProbe{
		location: fmt.Sprintf("native SQLite wallet database %q",
			sqlitePath),
		removeHint: "delete that file",
		migrationsTableQuery: "SELECT EXISTS (SELECT 1 FROM " +
			"sqlite_schema WHERE type = 'table' AND " +
			"name = 'schema_migrations')",
		migrationsQuery: "SELECT version, dirty FROM " +
			"schema_migrations LIMIT 1",
		tableQuery: "SELECT EXISTS (SELECT 1 FROM sqlite_schema " +
			"WHERE type = 'table' AND name = 'wallets')",
		walletQuery: "SELECT EXISTS (SELECT 1 FROM wallets)",
	})
}

// hasNativePostgresWalletDSN reports whether a native PostgreSQL wallet
// database exists on the target DSN with at least one wallet row, without
// creating schemas or tables. It returns ErrDirtyNativeSQLWallet if the wallet
// schema records an interrupted schema migration.
//
// TODO(yy): temporary KVDB coexistence and pre-unlock discovery guard; remove
// once KVDB is deprecated so NewManager + Start handles wallet discovery
// directly.
func hasNativePostgresWalletDSN(ctx context.Context,
	dsn string) (bool, error) {

	db, err := sql.Open("pgx", dsn)
	if err != nil {
		return false, err
	}
	defer func() {
		_ = db.Close()
	}()

	return probeNativeWalletRow(ctx, db, &nativeWalletProbe{
		location: "native PostgreSQL wallet schema \"btcwallet\"",
		removeHint: "drop only that schema (DROP SCHEMA btcwallet " +
			"CASCADE), never the whole database, which also " +
			"holds lnd's channel state,",
		migrationsTableQuery: "SELECT " +
			"to_regclass('btcwallet.schema_migrations') " +
			"IS NOT NULL",
		migrationsQuery: "SELECT version, dirty FROM " +
			"btcwallet.schema_migrations LIMIT 1",
		tableQuery: "SELECT to_regclass('btcwallet.wallets') " +
			"IS NOT NULL",
		walletQuery: "SELECT EXISTS (SELECT 1 FROM btcwallet.wallets)",
	})
}

// hasNativePostgresWallet reports whether a native PostgreSQL wallet database
// exists on the configured DSN with at least one wallet row, bounded by
// pgCfg.Timeout and without creating schemas or tables.
//
// TODO(yy): temporary KVDB coexistence guard; remove once KVDB is deprecated so
// NewManager + Start handles wallet discovery directly.
func hasNativePostgresWallet(ctx context.Context,
	pgCfg *sqldb.PostgresConfig) (bool, error) {

	probeCtx := ctx
	if pgCfg.Timeout > 0 {
		var cancel context.CancelFunc
		probeCtx, cancel = context.WithTimeout(ctx, pgCfg.Timeout)
		defer cancel()
	}

	return hasNativePostgresWalletDSN(probeCtx, pgCfg.Dsn)
}

// HasNativeSQLWallet reports whether a native SQL wallet exists on backend and
// dataSource with at least one wallet row, without creating database files or
// schemas. It returns ErrDirtyNativeSQLWallet if the wallet store records an
// interrupted schema migration, because such a store can neither be opened nor
// used to create a new wallet until it is repaired or removed.
//
// TODO(yy): temporary KVDB coexistence and pre-unlock discovery guard; remove
// once KVDB is deprecated so NewManager + Start handles wallet discovery
// directly.
func HasNativeSQLWallet(ctx context.Context, backend wallet.DBBackend,
	dataSource string) (bool, error) {

	switch backend {
	case wallet.DBBackendSQLite:
		return hasNativeSQLiteWallet(ctx, dataSource)

	case wallet.DBBackendPostgres:
		return hasNativePostgresWalletDSN(ctx, dataSource)

	default:
		return false, fmt.Errorf("unknown wallet backend %v", backend)
	}
}

// resolvePostgresWalletConfig selects either opt-in native PostgreSQL wallet
// storage or the default PostgreSQL KVDB adapter after checking for existing
// legacy KV or native PostgreSQL wallets.
func resolvePostgresWalletConfig(ctx context.Context, quit <-chan struct{},
	pgCfg *sqldb.PostgresConfig, useNativeSQLWallet bool) (
	wallet.ManagerConfig, error) {

	// TODO(yy): remove it once kvdb is deprecated.
	postgresConfigWalletDB := GetPostgresConfigKVDB(pgCfg)
	postgresConfigWalletDB.WithGlobalLock = pgCfg.WalletDBWithGlobalLock
	postgresConfigWalletDB.Quit = quit

	kvWalletCfg := newKVDBManagerConfig(func() (walletdb.DB, error) {
		return kvdb.Open(
			kvdb.PostgresBackendName, ctx,
			postgresConfigWalletDB, NSWalletDB,
		)
	})

	// TODO(yy): remove it once kvdb is deprecated.
	if !useNativeSQLWallet {
		hasNativeWallet, err := hasNativePostgresWallet(ctx, pgCfg)
		if err != nil {
			return wallet.ManagerConfig{}, fmt.Errorf("error "+
				"probing native postgres wallet DB: %w", err)
		}
		if hasNativeWallet {
			return wallet.ManagerConfig{}, fmt.Errorf("found " +
				"existing native postgres wallet database; " +
				"enable --db.use-native-sql-wallet to open it")
		}

		return kvWalletCfg, nil
	}

	// TODO(yy): remove it once kvdb is deprecated.
	hasKVWallet, err := kvdb.HasPostgresRootBucket(
		ctx, postgresConfigWalletDB, NSWalletDB, waddrmgr.NamespaceKey,
	)
	if err != nil {
		return wallet.ManagerConfig{}, fmt.Errorf("error probing "+
			"postgres wallet DB: %w", err)
	}
	if hasKVWallet {
		return wallet.ManagerConfig{}, fmt.Errorf("cannot enable " +
			"--db.use-native-sql-wallet: legacy postgres KV " +
			"wallet already exists; automatic migration is not " +
			"supported, remove --db.use-native-sql-wallet to " +
			"open the existing wallet")
	}

	return wallet.ManagerConfig{
		Backend:        wallet.DBBackendPostgres,
		DataSource:     pgCfg.Dsn,
		MaxConnections: pgCfg.MaxConnections,
	}, nil
}

// resolveSqliteWalletConfig selects either opt-in native SQLite wallet storage
// or the default SQLite KVDB adapter while rejecting conflicting legacy KV or
// existing native SQLite wallet files.
func resolveSqliteWalletConfig(ctx context.Context, sqliteConfig *sqlite.Config,
	walletDBPath string, useNativeSQLWallet bool) (
	wallet.ManagerConfig, error) {

	nativeWalletPath := filepath.Join(walletDBPath, SqliteWalletDBName)

	// TODO(yy): remove it once kvdb is deprecated.
	if !useNativeSQLWallet {
		hasNativeWallet, err := hasNativeSQLiteWallet(
			ctx, nativeWalletPath,
		)
		if err != nil {
			return wallet.ManagerConfig{}, fmt.Errorf("error "+
				"probing native sqlite wallet DB: %w", err)
		}
		if hasNativeWallet {
			return wallet.ManagerConfig{}, fmt.Errorf("found "+
				"existing native SQLite wallet database %q; "+
				"enable --db.use-native-sql-wallet to open it",
				nativeWalletPath)
		}

		return newKVDBManagerConfig(func() (walletdb.DB, error) {
			return kvdb.Open(
				kvdb.SqliteBackendName, ctx,
				sqliteConfig, walletDBPath,
				SqliteChainDBName, NSWalletDB,
			)
		}), nil
	}

	// TODO(yy): remove it once kvdb is deprecated.
	hasKVWallet, err := kvdb.HasSqliteRootBucket(
		ctx, sqliteConfig, walletDBPath, SqliteChainDBName,
		NSWalletDB, waddrmgr.NamespaceKey,
	)
	if err != nil {
		return wallet.ManagerConfig{}, fmt.Errorf("error probing "+
			"sqlite wallet DB: %w", err)
	}
	if hasKVWallet {
		return wallet.ManagerConfig{}, fmt.Errorf("cannot enable "+
			"--db.use-native-sql-wallet: legacy sqlite KV wallet "+
			"already exists in %s; automatic migration is not "+
			"supported, remove --db.use-native-sql-wallet to "+
			"open the existing wallet", SqliteChainDBName)
	}

	return wallet.ManagerConfig{
		Backend:    wallet.DBBackendSQLite,
		DataSource: nativeWalletPath,
	}, nil
}

// resolveLocalWalletConfig resolves a local bbolt wallet directory, failing
// fast when a native SQLite wallet database already exists in walletDBPath.
//
// TODO(yy): remove it once kvdb is deprecated.
func resolveLocalWalletConfig(ctx context.Context, walletDBPath string,
	boltCfg *kvdb.BoltConfig) (wallet.ManagerConfig,
	func(context.Context) (walletdb.DB, error), error) {

	nativeWalletPath := filepath.Join(walletDBPath, SqliteWalletDBName)
	hasNativeWallet, err := hasNativeSQLiteWallet(ctx, nativeWalletPath)
	if err != nil {
		return wallet.ManagerConfig{}, nil, fmt.Errorf("error probing "+
			"native sqlite wallet DB: %w", err)
	}
	if hasNativeWallet {
		return wallet.ManagerConfig{}, nil, fmt.Errorf("found "+
			"existing native SQLite wallet database %q; run with "+
			"--db.backend=sqlite --db.use-native-sql-wallet",
			nativeWalletPath)
	}

	mgrCfg, openExisting := ResolveBoltWalletConfig(walletDBPath, boltCfg)

	return mgrCfg, openExisting, nil
}

// ResolveBoltWalletConfig configures wallet storage for a local bbolt
// directory and its non-creating discovery opener.
//
// TODO(yy): remove it once kvdb is deprecated.
func ResolveBoltWalletConfig(walletDBPath string,
	boltCfg *kvdb.BoltConfig) (wallet.ManagerConfig,
	func(context.Context) (walletdb.DB, error)) {

	var (
		dbTimeout         = kvdb.DefaultDBTimeout
		noFreelistSync    bool
		autoCompact       bool
		autoCompactMinAge time.Duration
	)
	if boltCfg != nil {
		if boltCfg.DBTimeout != 0 {
			dbTimeout = boltCfg.DBTimeout
		}
		noFreelistSync = boltCfg.NoFreelistSync
		autoCompact = boltCfg.AutoCompact
		autoCompactMinAge = boltCfg.AutoCompactMinAge
	}

	boltWalletCfg := &kvdb.BoltBackendConfig{
		DBPath:            walletDBPath,
		DBFileName:        WalletDBName,
		DBTimeout:         dbTimeout,
		NoFreelistSync:    noFreelistSync,
		AutoCompact:       autoCompact,
		AutoCompactMinAge: autoCompactMinAge,
	}

	probe := NewBoltWalletProbe(
		filepath.Join(walletDBPath, WalletDBName), noFreelistSync,
		dbTimeout,
	)
	mgrCfg := newKVDBManagerConfig(func() (walletdb.DB, error) {
		return kvdb.GetBoltBackend(boltWalletCfg)
	})

	return mgrCfg, probe
}

// SignetChallengeDigest returns the double SHA-256 of the CompactSize-prefixed
// challenge. The wallet requires the first four bytes to match the network
// magic derived by chaincfg.CustomSignetParams.
func SignetChallengeDigest(challenge []byte) []byte {
	// A bytes.Buffer write cannot return an error.
	var buf bytes.Buffer
	_ = wire.WriteVarBytes(&buf, 0, challenge)

	return chainhash.DoubleHashB(buf.Bytes())
}

// compactSqliteDB returns the free pages of the SQLite database at dbPath to
// the file system. SQLite keeps the pages of deleted data in the database file
// for later reuse, so without this the file never shrinks. A database file that
// doesn't exist is skipped.
func compactSqliteDB(ctx context.Context, quit <-chan struct{}, dbPath string,
	busyTimeout time.Duration, logger btclog.Logger) error {

	if !lnrpc.FileExists(dbPath) {
		return nil
	}

	// Use the same durability settings that lnd uses by default for its
	// SQLite databases.
	sqliteOptions := make(url.Values)
	for _, option := range []string{
		fmt.Sprintf("busy_timeout=%d", busyTimeout.Milliseconds()),
		"synchronous=full",
		"fullfsync=true",
	} {
		sqliteOptions.Add("_pragma", option)
	}

	db, err := sql.Open("sqlite", dbPath+"?"+sqliteOptions.Encode())
	if err != nil {
		return err
	}
	defer func() {
		_ = db.Close()
	}()
	db.SetMaxOpenConns(1)

	queryPragma := func(name string) (int64, error) {
		var value int64
		err := db.QueryRowContext(ctx, "PRAGMA "+name).Scan(&value)

		return value, err
	}

	freePages, err := queryPragma("freelist_count")
	if err != nil {
		return err
	}
	if freePages == 0 {
		return nil
	}

	// The auto_vacuum mode of a database is fixed once it has tables. If it
	// isn't incremental, then incremental_vacuum is a no-op.
	autoVacuum, err := queryPragma("auto_vacuum")
	if err != nil {
		return err
	}
	if autoVacuum != sqliteAutoVacuumIncremental {
		logger.Warnf("Skipping compaction of %s, which wasn't created "+
			"with auto_vacuum=incremental", dbPath)

		return nil
	}

	pageSize, err := queryPragma("page_size")
	if err != nil {
		return err
	}

	logger.Infof("Compacting %s, releasing %d bytes of free space", dbPath,
		freePages*pageSize)

	start := time.Now()
	for freePages > 0 {
		// Every batch is its own transaction, so it is safe to stop in
		// between. The next startup continues where we left off.
		select {
		case <-quit:
			return errors.New("shutting down")
		default:
		}

		_, err := db.ExecContext(ctx, fmt.Sprintf(
			"PRAGMA incremental_vacuum(%d)",
			sqliteCompactBatchPages,
		))
		if err != nil {
			return err
		}

		remaining, err := queryPragma("freelist_count")
		if err != nil {
			return err
		}
		if remaining >= freePages {
			return fmt.Errorf("no progress with %d free pages left",
				remaining)
		}
		freePages = remaining

		logger.Debugf("Compacting %s, %d free pages left", dbPath,
			freePages)
	}

	logger.Infof("Compacted %s in %v", dbPath, time.Since(start))

	return nil
}

// warnExistingBoltDBs checks if there is an existing bbolt database in the
// given location and logs a warning if so.
func warnExistingBoltDBs(log btclog.Logger, dbType, dir, fileName string) {
	if lnrpc.FileExists(filepath.Join(dir, fileName)) {
		log.Warnf("Found existing bbolt database file in %s/%s while "+
			"using database type %s. Existing data will NOT be "+
			"migrated to %s automatically!", dir, fileName, dbType,
			dbType)
	}
}

// Compile-time constraint to ensure Workers implements the Validator interface.
var _ Validator = (*DB)(nil)
