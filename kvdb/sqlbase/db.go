//go:build kvdb_postgres || (kvdb_sqlite && !(windows && (arm || 386)) && !(linux && (ppc64 || mips || mipsle || mips64)))

package sqlbase

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"

	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightningnetwork/lnd/sqldb"
)

const (
	// kvTableName is the name of the table that will contain all the kv
	// pairs.
	kvTableName = "kv"

	// DefaultNumTxRetries is the default number of times we'll retry a
	// transaction if it fails with an error that permits transaction
	// repetition.
	//
	// NOTE: This is no longer the primary bound of the retry loop, see
	// DefaultTxRetryBudget below. It is kept around because it is part of
	// the exported API of this package.
	DefaultNumTxRetries = 50

	// postgresDriverName is the name of the registered SQL driver that is
	// used whenever the shared SQL backend is backed by Postgres. It is
	// used to select behavior that only applies to Postgres.
	postgresDriverName = "pgx"

	// DefaultTxRetryBudget is the total amount of wall clock time we're
	// willing to spend retrying a single kv transaction that keeps failing
	// with a serialization error.
	//
	// This backend holds the channel state, so surfacing a serialization
	// error to the caller is expensive: the link that was trying to persist
	// a state transition has to be failed and the connection to the peer
	// recycled. Blocking for a while longer is strictly cheaper than that,
	// which is why we bound the retry loop by a generous amount of elapsed
	// time instead of by a fixed attempt count. With the backoff capped at
	// one second, the old count of 50 attempts gave up after roughly 46
	// seconds, which is not much of a contention burst to ride out.
	//
	// Note that the retry loop also aborts immediately once the quit
	// channel of the backend is closed, so this budget can never delay
	// shutdown.
	DefaultTxRetryBudget = 2 * time.Minute
)

// Config holds a set of configuration options of a sql database connection.
type Config struct {
	// DriverName is the string that defines the registered sql driver that
	// is to be used.
	DriverName string

	// Dsn is the database connection string that will be used to connect
	// to the db.
	Dsn string

	// Timeout is the time after which a query to the db will be canceled if
	// it has not yet completed.
	Timeout time.Duration

	// Schema is the name of the schema under which the sql tables should be
	// created. It should be left empty for backends like sqlite that do not
	// support having more than one schema.
	Schema string

	// TableNamePrefix is the name that should be used as a table name
	// prefix when constructing the KV style table.
	TableNamePrefix string

	// SQLiteCmdReplacements define a one-to-one string mapping of sql
	// keywords to the strings that should replace those keywords in any
	// commands. Note that the sqlite keywords to be replaced are
	// case-sensitive.
	SQLiteCmdReplacements SQLiteCmdReplacements

	// WithTxLevelLock when set will ensure that there is a transaction
	// level lock.
	//
	// NOTE: Temporary, should be removed when all parts of the LND code
	// are more resilient against concurrent db access..
	WithTxLevelLock bool

	// WriteTxRepeatableRead indicates that read-write transactions should
	// be opened at REPEATABLE READ instead of SERIALIZABLE. This only has
	// an effect on Postgres.
	WriteTxRepeatableRead bool

	// Quit is an optional channel that is closed once the daemon starts
	// shutting down. We only use it to abort an in-flight transaction retry
	// loop, never to abort a query that is already running, so that the
	// writes we still make while shutting down are given a fair chance to
	// land.
	Quit <-chan struct{}
}

// db holds a reference to the sql db connection.
type db struct {
	// Keep a copy so the transaction isolation level always matches the
	// Put statements built when we open the backend.
	cfg Config

	// prefix is the table name prefix that is used to simulate namespaces.
	// We don't use schemas because at least sqlite does not support that.
	prefix string

	// ctx is the overall context for the database driver.
	//
	// TODO: This is an anti-pattern that is in place until the kvdb
	// interface supports a context.
	ctx context.Context

	// db is the underlying database connection instance.
	db *sql.DB

	// table is the name of the table that contains the data for all
	// top-level buckets that have keys that cannot be mapped to a distinct
	// sql table.
	table string

	// put and putRoot are the two upserts for the backend's write
	// isolation level and partial unique indexes.
	put     string
	putRoot string

	// lock is the global write lock that ensures single writer. This is
	// only used if cfg.WithTxLevelLock is set.
	lock sync.RWMutex

	// quit is closed once the daemon starts shutting down. See the
	// documentation of Config.Quit for the details.
	quit <-chan struct{}
}

// Enforce db implements the walletdb.DB interface.
var _ walletdb.DB = (*db)(nil)

// isPostgres returns true if the backend is backed by a Postgres database. The
// shared SQL backend is also used for SQLite, so any Postgres specific behavior
// needs to be gated on this.
func (d *db) isPostgres() bool {
	return d.cfg.DriverName == postgresDriverName
}

var (
	// dbConns is a global set of database connections.
	dbConns   *dbConnSet
	dbConnsMu sync.Mutex
)

// Init initializes the global set of database connections.
func Init(maxConnections int) {
	dbConnsMu.Lock()
	defer dbConnsMu.Unlock()

	if dbConns != nil {
		return
	}

	dbConns = newDbConnSet(maxConnections)
}

// NewSqlBackend returns a db object initialized with the passed backend
// config. If database connection cannot be established, then returns error.
func NewSqlBackend(ctx context.Context, cfg *Config) (*db, error) {
	dbConnsMu.Lock()
	defer dbConnsMu.Unlock()

	if dbConns == nil {
		return nil, errors.New("db connection set not initialized")
	}

	if cfg.TableNamePrefix == "" {
		return nil, errors.New("empty table name prefix")
	}

	table := fmt.Sprintf("%s_%s", cfg.TableNamePrefix, kvTableName)

	query := newKVSchemaCreationCmd(
		table, cfg.Schema, cfg.SQLiteCmdReplacements,
	)

	dbConn, err := dbConns.Open(cfg.DriverName, cfg.Dsn)
	if err != nil {
		return nil, err
	}

	_, err = dbConn.ExecContext(ctx, query)
	if err != nil {
		_ = dbConn.Close()

		return nil, err
	}

	backend := &db{
		cfg:    *cfg,
		ctx:    ctx,
		db:     dbConn,
		table:  table,
		prefix: cfg.TableNamePrefix,
		quit:   cfg.Quit,
	}
	lockRow := txIsolationLevel(backend, false) == sql.LevelRepeatableRead
	backend.put = newPutStatement(table, false, lockRow)
	backend.putRoot = newPutStatement(table, true, lockRow)

	return backend, nil
}

// HasRootBucket reports whether the SQL KV table for cfg.TableNamePrefix
// already exists and contains a top-level bucket with bucketKey. It performs
// catalog and row lookups without executing schema-creation DDL so probing a
// fresh database leaves no empty KV table behind. On PostgreSQL, table
// existence is checked via pg_catalog.pg_tables so an existing table whose
// SELECT privilege was revoked fails the row lookup with a permission error
// rather than reporting the namespace absent.
func HasRootBucket(ctx context.Context, cfg *Config,
	bucketKey []byte) (bool, error) {

	if cfg.TableNamePrefix == "" {
		return false, errors.New("empty table name prefix")
	}
	if len(bucketKey) == 0 {
		return false, nil
	}

	queryCtx := ctx
	if cfg.Timeout > 0 {
		var cancel context.CancelFunc
		queryCtx, cancel = context.WithTimeout(ctx, cfg.Timeout)
		defer cancel()
	}

	dbConn, err := sql.Open(cfg.DriverName, cfg.Dsn)
	if err != nil {
		return false, err
	}
	defer func() {
		_ = dbConn.Close()
	}()

	table := fmt.Sprintf("%s_%s", cfg.TableNamePrefix, kvTableName)

	// Check catalog metadata first so probing an uninitialized namespace
	// returns false instead of failing on a missing table or creating DDL.
	var tableExists bool
	if cfg.Schema == "" {
		err = dbConn.QueryRowContext(
			queryCtx,
			"SELECT EXISTS (SELECT 1 FROM sqlite_master "+
				"WHERE type = 'table' AND name = $1)",
			table,
		).Scan(&tableExists)
	} else {
		// Query pg_catalog.pg_tables rather than
		// information_schema.tables so an existing table remains
		// visible even if SELECT privileges were revoked, allowing the
		// subsequent row lookup to surface a permission error instead
		// of falsely reporting the namespace absent.
		err = dbConn.QueryRowContext(
			queryCtx,
			"SELECT EXISTS (SELECT 1 FROM pg_catalog.pg_tables "+
				"WHERE schemaname = $1 AND tablename = $2)",
			cfg.Schema, table,
		).Scan(&tableExists)
	}
	if err != nil || !tableExists {
		return false, err
	}

	tableInSchema := table
	if cfg.Schema != "" {
		tableInSchema = fmt.Sprintf("%s.%s", cfg.Schema, table)
	}

	// Top-level buckets are stored with a NULL parent_id and a NULL value.
	var bucketExists bool
	err = dbConn.QueryRowContext(
		queryCtx,
		"SELECT EXISTS (SELECT 1 FROM "+tableInSchema+" WHERE "+
			parentSelector(nil)+" AND key = $1 AND value IS NULL)",
		bucketKey,
	).Scan(&bucketExists)
	if err != nil {
		return false, err
	}

	return bucketExists, nil
}

// getTimeoutCtx gets a timeout context for database requests.
func (db *db) getTimeoutCtx() (context.Context, func()) {
	if db.cfg.Timeout == time.Duration(0) {
		return db.ctx, func() {}
	}

	return context.WithTimeout(db.ctx, db.cfg.Timeout)
}

// getPrefixedTableName returns a table name for this prefix (namespace).
func (db *db) getPrefixedTableName(table string) string {
	return fmt.Sprintf("%s_%s", db.prefix, table)
}

// catchPanic executes the specified function. If a panic occurs, it is returned
// as an error value.
func catchPanic(f func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			switch data := r.(type) {
			case error:
				err = data

			default:
				err = errors.New(fmt.Sprintf("%v", data))
			}

			// Before we issue a critical log which'll cause the
			// daemon to shut down, we'll first check if this is a
			// DB serialization error. If so, then we don't need to
			// log as we can retry safely and avoid tearing
			// everything down.
			if sqldb.IsSerializationError(sqldb.MapSQLError(err)) {
				log.Tracef("Detected db serialization error "+
					"via panic: %v", err)
			} else {
				log.Criticalf("Caught unhandled error: %v", r)
			}
		}
	}()

	err = f()

	return
}

// View opens a database read transaction and executes the function f with the
// transaction passed as a parameter. After f exits, the transaction is rolled
// back. If f errors, its error is returned, not a rollback error (if any
// occur). The passed reset function is called before the start of the
// transaction and can be used to reset intermediate state. As callers may
// expect retries of the f closure (depending on the database backend used), the
// reset function will be called before each retry respectively.
func (db *db) View(f func(tx walletdb.ReadTx) error, reset func()) error {
	return db.executeTransaction(
		func(tx walletdb.ReadWriteTx) error {
			return f(tx.(walletdb.ReadTx))
		},
		reset, true,
	)
}

// Update opens a database read/write transaction and executes the function f
// with the transaction passed as a parameter. After f exits, if f did not
// error, the transaction is committed. Otherwise, if f did error, the
// transaction is rolled back. If the rollback fails, the original error
// returned by f is still returned. If the commit fails, the commit error is
// returned. As callers may expect retries of the f closure, the reset function
// will be called before each retry respectively.
func (db *db) Update(f func(tx walletdb.ReadWriteTx) error,
	reset func()) error {

	return db.executeTransaction(f, reset, false)
}

// executeTransaction creates a new read-only or read-write transaction and
// executes the given function within it.
func (db *db) executeTransaction(f func(tx walletdb.ReadWriteTx) error,
	reset func(), readOnly bool) error {

	makeTx := func() (sqldb.Tx, error) {
		return newReadWriteTx(db, readOnly)
	}

	execTxBody := func(tx sqldb.Tx) error {
		kvTx, ok := tx.(*readWriteTx)
		if !ok {
			return fmt.Errorf("expected *readWriteTx, got %T", tx)
		}

		reset()
		return catchPanic(func() error { return f(kvTx) })
	}

	onBackoff := func(retry int, delay time.Duration) {
		log.Tracef("Retrying transaction due to tx serialization "+
			"error, attempt_number=%v, delay=%v", retry, delay)
	}

	rollbackTx := func(tx sqldb.Tx) error {
		kvTx, ok := tx.(*readWriteTx)
		if !ok {
			return fmt.Errorf("expected *readWriteTx, got %T", tx)
		}

		return attemptRollback(kvTx)
	}

	// We deliberately leave the attempt count unbounded here and rely on
	// the elapsed time budget instead, so that a long lived contention
	// burst doesn't cost us a channel link. The quit channel keeps that
	// budget from holding up shutdown.
	return sqldb.ExecuteSQLTransactionWithRetryConfig(
		db.ctx, makeTx, rollbackTx, execTxBody, onBackoff,
		sqldb.RetryConfig{
			MaxElapsed: DefaultTxRetryBudget,
			Quit:       db.quit,
		},
	)
}

// PrintStats returns all collected stats pretty printed into a string.
func (db *db) PrintStats() string {
	return "stats not supported by SQL driver"
}

// BeginReadWriteTx opens a database read+write transaction.
func (db *db) BeginReadWriteTx() (walletdb.ReadWriteTx, error) {
	return newReadWriteTx(db, false)
}

// BeginReadTx opens a database read transaction.
func (db *db) BeginReadTx() (walletdb.ReadTx, error) {
	return newReadWriteTx(db, true)
}

// Copy writes a copy of the database to the provided writer. This call will
// start a read-only transaction to perform all operations.
// This function is part of the walletdb.Db interface implementation.
func (db *db) Copy(w io.Writer) error {
	return errors.New("not implemented")
}

// Close cleanly shuts down the database and syncs all data.
// This function is part of the walletdb.Db interface implementation.
func (db *db) Close() error {
	dbConnsMu.Lock()
	defer dbConnsMu.Unlock()

	log.Infof("Closing database %v", db.prefix)

	return dbConns.Close(db.cfg.Dsn)
}

// attemptRollback attempts to roll back the transaction, and if it fails, it
// will return the error. If the transaction was already closed, it will return
// nil.
func attemptRollback(tx *readWriteTx) error {
	rollbackErr := tx.Rollback()
	if rollbackErr != nil &&
		!errors.Is(rollbackErr, walletdb.ErrTxClosed) &&
		!strings.Contains(rollbackErr.Error(), "conn closed") {

		return fmt.Errorf("error rolling back tx: %w", rollbackErr)
	}

	return nil
}
