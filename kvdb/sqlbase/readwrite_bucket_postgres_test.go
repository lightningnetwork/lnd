//go:build kvdb_postgres

package sqlbase

import (
	"database/sql"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lightningnetwork/lnd/sqldb"
	"github.com/stretchr/testify/require"
)

const (
	// numRacers is the number of transactions that concurrently attempt to
	// create the same bucket.
	numRacers = 8

	// uniqueViolationCode is the SQLSTATE of a unique constraint violation,
	// which the transaction retry loop does not retry.
	uniqueViolationCode = "SQLSTATE 23505"

	// serializationFailureCode is the SQLSTATE of a serialization failure,
	// which the transaction retry loop does retry.
	serializationFailureCode = "SQLSTATE 40001"
)

// TestPostgresConcurrentBucketCreation asserts that transactions racing to
// create the very same bucket all end up succeeding, with only a single row
// created for the bucket. The bucket creation path used to do a select followed
// by a bare insert, which leaves the loser of such a race with a unique
// constraint violation. That error is not retried by the transaction retry
// loop, so it would surface as a hard failure to the caller.
func TestPostgresConcurrentBucketCreation(t *testing.T) {
	backend := newPostgresTestBackend(t)

	// raceCreate runs the given bucket creation function in numRacers
	// concurrent transactions, none of which start creating before every
	// last one of them has its transaction open. It returns the error of
	// each of the transactions.
	raceCreate := func(create func(walletdb.ReadWriteTx) error) []error {
		var (
			ready   sync.WaitGroup
			arrived = make([]sync.Once, numRacers)
			errs    = make([]error, numRacers)
			wg      sync.WaitGroup
		)
		ready.Add(numRacers)

		for i := range numRacers {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()

				errs[i] = backend.Update(
					func(tx walletdb.ReadWriteTx) error {
						// Only stall on the very first
						// attempt, a retry must not
						// wait for the others.
						arrived[i].Do(ready.Done)
						ready.Wait()

						return create(tx)
					}, func() {},
				)
			}(i)
		}

		wg.Wait()

		return errs
	}

	// countRows returns the number of rows with the given key that either
	// are or aren't top level rows.
	countRows := func(t *testing.T, key string, topLevel bool) int {
		conn, err := sql.Open(
			postgresDriverName,
			fmt.Sprintf(testPgDsnTemplate, testPgPort),
		)
		require.NoError(t, err)
		defer func() {
			require.NoError(t, conn.Close())
		}()

		parent := "parent_id IS NOT NULL"
		if topLevel {
			parent = "parent_id IS NULL"
		}

		var count int
		row := conn.QueryRow(
			"SELECT count(*) FROM "+backend.table+" WHERE key=$1 "+
				"AND "+parent, key,
		)
		require.NoError(t, row.Scan(&count))

		return count
	}

	// A racing CreateBucketIfNotExists must succeed everywhere, both for
	// the top level bucket and for the nested one.
	t.Run("create bucket if not exists", func(t *testing.T) {
		top, nested := "apple", "banana"

		errs := raceCreate(func(tx walletdb.ReadWriteTx) error {
			bkt, err := tx.CreateTopLevelBucket([]byte(top))
			if err != nil {
				return err
			}

			_, err = bkt.CreateBucketIfNotExists([]byte(nested))

			return err
		})

		for _, err := range errs {
			require.NoError(t, err)
		}

		require.Equal(t, 1, countRows(t, top, true))
		require.Equal(t, 1, countRows(t, nested, false))
	})

	// A racing CreateBucket must hand the bucket to exactly one caller and
	// report ErrBucketExists to all the others. Crucially, the losers must
	// not see a unique constraint violation.
	t.Run("create bucket", func(t *testing.T) {
		top, nested := "cherry", "date"

		errs := raceCreate(func(tx walletdb.ReadWriteTx) error {
			bkt, err := tx.CreateTopLevelBucket([]byte(top))
			if err != nil {
				return err
			}

			_, err = bkt.CreateBucket([]byte(nested))

			return err
		})

		var created int
		for _, err := range errs {
			if err == nil {
				created++

				continue
			}

			require.ErrorIs(t, err, walletdb.ErrBucketExists)
		}

		require.Equal(t, 1, created)
		require.Equal(t, 1, countRows(t, top, true))
		require.Equal(t, 1, countRows(t, nested, false))
	})
}

// TestPostgresBucketCreationConflict asserts that the statement used to create
// a bucket reports a concurrent creation of that same bucket as a retryable
// serialization failure and not as a unique constraint violation, at both of
// the isolation levels that write transactions may be run at. The bare insert
// that this statement replaced is exercised alongside it to show why it can't
// be used once write transactions move to repeatable read.
func TestPostgresBucketCreationConflict(t *testing.T) {
	backend := newPostgresTestBackend(t)

	conn, err := sql.Open(
		postgresDriverName, fmt.Sprintf(testPgDsnTemplate, testPgPort),
	)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, conn.Close())
	}()

	ctx := t.Context()
	table := backend.table

	// Create a bucket that the nested test cases can be parented to.
	var parentID int64
	row := conn.QueryRowContext(
		ctx, "INSERT INTO "+table+" (key) VALUES('parent') "+
			"RETURNING id",
	)
	require.NoError(t, row.Scan(&parentID))

	// race opens two transactions at the given isolation level, has both of
	// them take their snapshot, and then has both of them run the given
	// statement for the same key. The error of the transaction that loses
	// the race is returned.
	race := func(t *testing.T, level sql.IsolationLevel, stmt string,
		args ...interface{}) error {

		opts := &sql.TxOptions{Isolation: level}

		tx1, err := conn.BeginTx(ctx, opts)
		require.NoError(t, err)
		defer tx1.Rollback() //nolint:errcheck

		tx2, err := conn.BeginTx(ctx, opts)
		require.NoError(t, err)
		defer tx2.Rollback() //nolint:errcheck

		// A snapshot is only taken once the first statement of a
		// transaction runs, so we make sure that both transactions have
		// one that predates the inserts below.
		var count int
		for _, tx := range []*sql.Tx{tx1, tx2} {
			row := tx.QueryRowContext(
				ctx, "SELECT count(*) FROM "+table+
					" WHERE key=$1", args[0],
			)
			require.NoError(t, row.Scan(&count))
			require.Zero(t, count)
		}

		_, err = tx1.ExecContext(ctx, stmt, args...)
		require.NoError(t, err)

		// The second transaction blocks on the first one until it
		// commits, so it has to be run separately.
		loser := make(chan error, 1)
		go func() {
			_, err := tx2.ExecContext(ctx, stmt, args...)
			loser <- err
		}()

		select {
		case err := <-loser:
			t.Fatalf("second insert did not block: %v", err)

		case <-time.After(250 * time.Millisecond):
		}

		require.NoError(t, tx1.Commit())

		select {
		case err := <-loser:
			require.Error(t, err)

			return err

		case <-time.After(time.Minute):
			t.Fatal("second insert never returned")

			return nil
		}
	}

	levels := []struct {
		name  string
		level sql.IsolationLevel
	}{
		{
			name:  "serializable",
			level: sql.LevelSerializable,
		},
		{
			name:  "repeatable_read",
			level: sql.LevelRepeatableRead,
		},
	}

	// The statements below are the top level and the nested flavour of both
	// the old and the new bucket creation statement. Each has to line up
	// with the partial unique index that covers the row it inserts:
	// <table>_unp for top level rows and <table>_up for nested ones.
	stmts := []struct {
		name   string
		legacy bool
		stmt   string
		args   []interface{}
	}{
		{
			name: "upsert_top_level",
			stmt: "INSERT INTO " + table + " (key) VALUES($1) " +
				"ON CONFLICT (key) WHERE parent_id IS NULL " +
				"DO UPDATE SET key=$1 RETURNING id, value",
		},
		{
			name: "upsert_nested",
			stmt: "INSERT INTO " + table + " (key, parent_id) " +
				"VALUES($1, $2) ON CONFLICT (key, parent_id) " +
				"WHERE parent_id IS NOT NULL " +
				"DO UPDATE SET key=$1 RETURNING id, value",
			args: []interface{}{parentID},
		},
		{
			name:   "legacy_top_level",
			legacy: true,
			stmt: "INSERT INTO " + table + " (parent_id, key) " +
				"VALUES(NULL, $1) RETURNING id",
		},
		{
			name:   "legacy_nested",
			legacy: true,
			stmt: "INSERT INTO " + table + " (parent_id, key) " +
				"VALUES($2, $1) RETURNING id",
			args: []interface{}{parentID},
		},
	}

	for _, level := range levels {
		for _, stmt := range stmts {
			name := level.name + "/" + stmt.name
			t.Run(name, func(t *testing.T) {
				args := append(
					[]interface{}{"key-" + name},
					stmt.args...,
				)
				err := race(t, level.level, stmt.stmt, args...)

				// The bare insert is only kept around to
				// demonstrate the failure mode that the upsert
				// avoids under snapshot isolation.
				if stmt.legacy &&
					level.level == sql.LevelRepeatableRead {

					require.Contains(
						t, err.Error(),
						uniqueViolationCode,
					)

					return
				}

				// Everything else must fail in a way that the
				// transaction retry loop knows how to handle.
				require.Contains(
					t, err.Error(),
					serializationFailureCode,
				)

				var serErr *sqldb.ErrSerializationError
				require.ErrorAs(
					t, sqldb.MapSQLError(err), &serErr,
					"want serialization failure, got %v",
					err,
				)
			})
		}
	}
}

// TestBucketInsertErr checks that a Postgres unique violation from a bucket
// insert is retried as a serialization error, and that other errors are left
// alone. The retry loop maps every body error with sqldb.MapSQLError, so the
// check runs the converted error through it too.
func TestBucketInsertErr(t *testing.T) {
	t.Parallel()

	unique := fmt.Errorf("scan: %w", &pgconn.PgError{
		Code: "23505", // unique_violation
	})
	converted := bucketInsertErr(unique)
	mapped := sqldb.MapSQLError(converted)
	require.True(t, sqldb.IsSerializationError(mapped), "got %v", mapped)

	// The driver error must not stay reachable, or a sqldb release that
	// recognizes it maps the error back to a unique violation.
	var pgErr *pgconn.PgError
	require.False(t, errors.As(converted, &pgErr))

	other := &pgconn.PgError{Code: "23503"} // foreign_key_violation
	require.Same(t, other, bucketInsertErr(other))

	plain := errors.New("connection reset")
	require.Same(t, plain, bucketInsertErr(plain))
}

// TestPostgresPutAfterDelete checks that a Put can't reinsert a key that
// another transaction deleted after the writer took its snapshot.
func TestPostgresPutAfterDelete(t *testing.T) {
	startPostgresTestServer(t)
	backend := openPostgresTestBackend(t, true)

	t.Run("own writes", func(t *testing.T) {
		tx, err := newReadWriteTx(backend, false)
		require.NoError(t, err)
		defer func() {
			require.NoError(t, tx.Rollback())
		}()

		b, err := tx.CreateTopLevelBucket([]byte("own"))
		require.NoError(t, err)

		// A delete by this transaction must still allow reinsertion.
		key := []byte("key")
		require.NoError(t, b.Put(key, nil))
		require.Equal(t, []byte{}, b.Get(key))
		require.NoError(t, b.Put(key, []byte("overwrite")))
		require.Equal(t, []byte("overwrite"), b.Get(key))
		require.NoError(t, b.Delete(key))
		require.NoError(t, b.Put(key, []byte("new")))
		require.Equal(t, []byte("new"), b.Get(key))

		// A bucket has a SQL NULL value and must remain a bucket.
		child := []byte("child")
		_, err = b.CreateBucket(child)
		require.NoError(t, err)
		err = b.Put(child, nil)
		require.ErrorIs(t, err, walletdb.ErrIncompatibleValue)
		require.NotNil(t, b.NestedReadBucket(child))
		require.Nil(t, b.Get(child))
	})

	// A deleted value and a cascade-deleted bucket must both make the
	// upsert fail, under both partial unique indexes.
	tests := []struct {
		name   string
		root   bool
		bucket bool
	}{
		{name: "nested value"},
		{name: "root value", root: true},
		{name: "nested bucket", bucket: true},
		{name: "root bucket", root: true, bucket: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			key := []byte(test.name)
			parent := []byte("parent")
			before := []byte("before")

			// Exercise both partial unique indexes. The public
			// transaction API only exposes buckets at the root.
			get := func(tx *readWriteTx) walletdb.ReadWriteBucket {
				if test.root {
					return newReadWriteBucket(tx, nil)
				}

				return tx.ReadWriteBucket(parent)
			}

			seed, err := newReadWriteTx(backend, false)
			require.NoError(t, err)
			_, err = seed.CreateTopLevelBucket(parent)
			require.NoError(t, err)
			if test.bucket {
				_, err = get(seed).CreateBucket(key)
				require.NoError(t, err)
			} else {
				require.NoError(t, get(seed).Put(key, before))
			}
			require.NoError(t, seed.Commit())

			writer, err := newReadWriteTx(backend, false)
			require.NoError(t, err)
			defer func() {
				require.NoError(t, writer.Rollback())
			}()

			// Take the writer's snapshot while the row still
			// exists.
			b := get(writer)
			if test.bucket {
				require.NotNil(t, b.NestedReadBucket(key))
			} else {
				require.Equal(t, before, b.Get(key))
			}

			// Commit the deletion before Put checks the unique
			// index. There is no live row left to conflict with.
			deleter, err := newReadWriteTx(backend, false)
			require.NoError(t, err)
			if test.bucket {
				err = get(deleter).DeleteNestedBucket(key)
			} else {
				err = get(deleter).Delete(key)
			}
			require.NoError(t, err)
			require.NoError(t, deleter.Commit())

			err = b.Put(key, []byte("after"))
			var pgErr *pgconn.PgError
			require.ErrorAs(t, err, &pgErr)
			require.Equal(t, "40001", pgErr.Code)
		})
	}
}

// TestPostgresPutRetry verifies that a managed read-modify-write sees the
// deletion on retry and leaves the key absent.
func TestPostgresPutRetry(t *testing.T) {
	startPostgresTestServer(t)
	backend := openPostgresTestBackend(t, true)

	parent := []byte("parent")
	key := []byte("key")
	err := backend.Update(func(tx walletdb.ReadWriteTx) error {
		b, err := tx.CreateTopLevelBucket(parent)
		if err != nil {
			return err
		}

		return b.Put(key, []byte("before"))
	}, func() {})
	require.NoError(t, err)

	deleteKey := func(other walletdb.ReadWriteTx) error {
		return other.ReadWriteBucket(parent).Delete(key)
	}

	var attempts int
	err = backend.Update(func(tx walletdb.ReadWriteTx) error {
		attempts++
		b := tx.ReadWriteBucket(parent)
		if b.Get(key) == nil {
			return nil
		}

		if attempts == 1 {
			err := backend.Update(deleteKey, func() {})
			if err != nil {
				return err
			}
		}

		return b.Put(key, []byte("after"))
	}, func() {})
	require.NoError(t, err)
	require.Equal(t, 2, attempts)

	err = backend.View(func(tx walletdb.ReadTx) error {
		require.Nil(t, tx.ReadBucket(parent).Get(key))

		return nil
	}, func() {})
	require.NoError(t, err)
}
