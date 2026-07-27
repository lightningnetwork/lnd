//go:build kvdb_postgres || (kvdb_sqlite && !(windows && (arm || 386)) && !(linux && (ppc64 || mips || mipsle || mips64)))

package sqlbase

import (
	"context"
	"database/sql"
	"sync"

	"github.com/btcsuite/btcwallet/walletdb"
)

// readWriteTx holds a reference to an open postgres transaction.
type readWriteTx struct {
	db *db
	tx *sql.Tx

	// onCommit holds the callbacks to run, in order, upon commit.
	onCommit []func()

	// active is true if the transaction hasn't been committed yet.
	active bool

	// locker is a pointer to the global db lock.
	locker sync.Locker

	// bucketIDs caches the ids of nested buckets looked up within this
	// transaction.
	bucketIDs *bucketIDCache
}

// txIsolationLevel returns the isolation level that a transaction against the
// given database should be opened with.
//
// Read-only transactions on Postgres are opened at REPEATABLE READ, which in
// Postgres is snapshot isolation: the transaction reads from a single
// consistent snapshot for its whole lifetime, taken when its first statement
// runs rather than at BEGIN.
//
// That is a real, if modest, weakening. Snapshot isolation is not
// serializability, so the reader is no longer guaranteed to observe a state
// that corresponds to some serial ordering of the writers running alongside it.
// The read-only transaction anomaly described by Fekete and O'Neil is once
// again permitted. We accept that here because our read paths only ever consume
// a point-in-time view of the database, much like bbolt's View transactions do,
// and never depended on being ordered against writers in other transactions. A
// read that feeds a later write in a separate transaction was never protected
// across that boundary at any isolation level.
//
// In exchange, a read-only REPEATABLE READ transaction takes no part in
// Postgres' serializable snapshot isolation conflict graph. It acquires no
// SIRead predicate locks, is not itself subject to SSI serialization failures,
// and can no longer cause a concurrent writer to be aborted as a pivot. Since
// lnd is extremely read heavy, this removes a large amount of needless abort
// pressure from the system.
//
// Read-write transactions run at SERIALIZABLE by default, since that is the
// level the kvdb abstraction has always promised for writers, but they can be
// moved to REPEATABLE READ with the db.postgres.tx-isolation option. REPEATABLE
// READ on Postgres is snapshot isolation, which still rules out dirty reads,
// non-repeatable reads, phantom reads and lost updates: a transaction that
// writes a row another in-flight transaction has already written is aborted
// with a serialization failure. The one anomaly class that remains is write
// skew, where two transactions each read what the other writes but write
// disjoint sets of rows, so neither conflicts and both commit. Every write path
// that was known to be exposed to that has been hardened to either touch a
// shared row or to serialize in process, which is what makes offering this at
// all defensible. It nonetheless stays opt-in until it has accumulated soak
// time on real nodes.
//
// SQLite is always effectively serializable because it only ever admits a
// single writer, so there is nothing to gain there and we leave it alone.
func txIsolationLevel(db *db, readOnly bool) sql.IsolationLevel {
	if !db.isPostgres() {
		return sql.LevelSerializable
	}

	if readOnly || db.cfg.WriteTxRepeatableRead {
		return sql.LevelRepeatableRead
	}

	return sql.LevelSerializable
}

// newReadWriteTx creates an rw transaction using a connection from the
// specified pool.
func newReadWriteTx(db *db, readOnly bool) (*readWriteTx, error) {
	locker := newNoopLocker()
	if db.cfg.WithTxLevelLock {
		// Obtain the global lock instance. An alternative here is to
		// obtain a database lock from Postgres. Unfortunately there is
		// no database-level lock in Postgres, meaning that each table
		// would need to be locked individually. Perhaps an advisory
		// lock could perform this function too.
		locker = &db.lock
		if readOnly {
			locker = db.lock.RLocker()
		}
	}
	locker.Lock()

	// Start the transaction. Don't use the timeout context because it would
	// be applied to the transaction as a whole. If possible, mark the
	// transaction as read-only to make sure that potential programming
	// errors cannot cause changes to the database.
	//
	// NOTE: Positive and negative bucket id cache entries only remain
	// valid if all reads of the transaction observe one snapshot. Any
	// isolation level used here must provide a stable snapshot for the
	// lifetime of the transaction, as serializable and, in Postgres,
	// repeatable read do.
	tx, err := db.db.BeginTx(
		context.Background(),
		&sql.TxOptions{
			ReadOnly:  readOnly,
			Isolation: txIsolationLevel(db, readOnly),
		},
	)
	if err != nil {
		locker.Unlock()
		return nil, err
	}

	return &readWriteTx{
		db:        db,
		tx:        tx,
		active:    true,
		locker:    locker,
		bucketIDs: newBucketIDCache(),
	}, nil
}

// ReadBucket opens the root bucket for read only access.  If the bucket
// described by the key does not exist, nil is returned.
func (tx *readWriteTx) ReadBucket(key []byte) walletdb.ReadBucket {
	return tx.ReadWriteBucket(key)
}

// ForEachBucket iterates through all top level buckets.
func (tx *readWriteTx) ForEachBucket(fn func(key []byte) error) error {
	// Fetch binary top level buckets.
	bucket := newReadWriteBucket(tx, nil)
	err := bucket.ForEach(func(k, _ []byte) error {
		return fn(k)
	})
	return err
}

// Rollback closes the transaction, discarding changes (if any) if the
// database was modified by a write transaction.
func (tx *readWriteTx) Rollback() error {
	// If the transaction has been closed roolback will fail.
	if !tx.active {
		return walletdb.ErrTxClosed
	}

	err := tx.tx.Rollback()

	// Unlock the transaction regardless of the error result.
	tx.active = false
	tx.locker.Unlock()
	return err
}

// ReadWriteBucket opens the root bucket for read/write access.  If the
// bucket described by the key does not exist, nil is returned.
func (tx *readWriteTx) ReadWriteBucket(key []byte) walletdb.ReadWriteBucket {
	if len(key) == 0 {
		return nil
	}

	bucket := newReadWriteBucket(tx, nil)
	return bucket.NestedReadWriteBucket(key)
}

// CreateTopLevelBucket creates the top level bucket for a key if it
// does not exist.  The newly-created bucket it returned.
func (tx *readWriteTx) CreateTopLevelBucket(key []byte) (
	walletdb.ReadWriteBucket, error) {

	if len(key) == 0 {
		return nil, walletdb.ErrBucketNameRequired
	}

	bucket := newReadWriteBucket(tx, nil)
	return bucket.CreateBucketIfNotExists(key)
}

// DeleteTopLevelBucket deletes the top level bucket for a key.  This
// errors if the bucket can not be found or the key keys a single value
// instead of a bucket.
func (tx *readWriteTx) DeleteTopLevelBucket(key []byte) error {
	// The delete cascades to all sub-buckets, so cached ids of any of them
	// are no longer valid.
	tx.bucketIDs.clear()

	// Execute a cascading delete on the key.
	result, err := tx.Exec(
		"DELETE FROM "+tx.db.table+" WHERE key=$1 "+
			"AND parent_id IS NULL",
		key,
	)
	if err != nil {
		return err
	}

	rows, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rows == 0 {
		return walletdb.ErrBucketNotFound
	}

	return nil
}

// Commit commits the transaction if not already committed.
func (tx *readWriteTx) Commit() error {
	// Commit will fail if the transaction is already committed.
	if !tx.active {
		return walletdb.ErrTxClosed
	}

	// Try committing the transaction.
	err := tx.tx.Commit()
	if err == nil {
		for _, cb := range tx.onCommit {
			cb()
		}
	}

	// Unlock the transaction regardless of the error result.
	tx.active = false
	tx.locker.Unlock()

	return err
}

// OnCommit adds a callback that's run once the transaction commits. Callbacks
// run in the order they were added.
func (tx *readWriteTx) OnCommit(cb func()) {
	tx.onCommit = append(tx.onCommit, cb)
}

// QueryRow executes a QueryRow call with a timeout context.
func (tx *readWriteTx) QueryRow(query string, args ...interface{}) (*sql.Row,
	func()) {

	ctx, cancel := tx.db.getTimeoutCtx()
	return tx.tx.QueryRowContext(ctx, query, args...), cancel
}

// Query executes a multi-row query call with a timeout context.
func (tx *readWriteTx) Query(query string, args ...interface{}) (*sql.Rows,
	func(), error) {

	ctx, cancel := tx.db.getTimeoutCtx()
	rows, err := tx.tx.QueryContext(ctx, query, args...)
	if err != nil {
		cancel()

		return nil, func() {}, err
	}

	return rows, cancel, nil
}

// Exec executes a Exec call with a timeout context.
func (tx *readWriteTx) Exec(query string, args ...interface{}) (sql.Result,
	error) {

	ctx, cancel := tx.db.getTimeoutCtx()
	defer cancel()

	return tx.tx.ExecContext(ctx, query, args...)
}

// noopLocker is an implementation of a no-op sync.Locker.
type noopLocker struct{}

// newNoopLocker creates a new noopLocker.
func newNoopLocker() sync.Locker {
	return &noopLocker{}
}

// Lock is a noop.
//
// NOTE: this is part of the sync.Locker interface.
func (n *noopLocker) Lock() {
}

// Unlock is a noop.
//
// NOTE: this is part of the sync.Locker interface.
func (n *noopLocker) Unlock() {
}

var _ sync.Locker = (*noopLocker)(nil)
