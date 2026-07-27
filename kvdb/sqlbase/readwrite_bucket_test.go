//go:build kvdb_postgres || (kvdb_sqlite && !(windows && (arm || 386)) && !(linux && (ppc64 || mips || mipsle || mips64)))

package sqlbase

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lightningnetwork/lnd/sqldb"
	"github.com/stretchr/testify/require"
)

type stubSQLTx struct{}

func (stubSQLTx) Commit() error   { return nil }
func (stubSQLTx) Rollback() error { return nil }

// TestMapParentBucketDeleteErr verifies that Postgres SQLSTATE 23503 errors
// are mapped into retryable sqldb.ErrSerializationError values that survive
// sqldb.MapSQLError and trigger ExecuteSQLTransactionWithRetry, while all
// other errors are returned unchanged.
func TestMapParentBucketDeleteErr(t *testing.T) {
	t.Parallel()

	t.Run("23503 maps to serialization error", func(t *testing.T) {
		t.Parallel()

		pgErr := &pgconn.PgError{
			Code:           pgForeignKeyViolationCode,
			Message:        "insert or update on table violates fk",
			ConstraintName: "test_kv_parent",
		}

		for _, err := range []error{
			pgErr,
			fmt.Errorf("wrapped: %w", pgErr),
		} {
			mapped := mapParentBucketDeleteErr(err)
			require.True(t, sqldb.IsSerializationError(mapped))

			// ExecuteSQLTransactionWithRetry passes bodyErr
			// through sqldb.MapSQLError before calling
			// IsSerializationError. Verify the serialization error
			// classification survives MapSQLError even when
			// wrapped by a caller.
			callerWrapped := fmt.Errorf("put failed: %w", mapped)
			dbErr := sqldb.MapSQLError(callerWrapped)
			require.True(t, sqldb.IsSerializationError(dbErr))
			require.Contains(t, dbErr.Error(), "23503")
		}
	})

	t.Run("retry loop retries mapped 23503", func(t *testing.T) {
		t.Parallel()

		pgErr := &pgconn.PgError{
			Code:           pgForeignKeyViolationCode,
			Message:        "insert or update on table violates fk",
			ConstraintName: "test_kv_parent",
		}

		var attempts int
		err := sqldb.ExecuteSQLTransactionWithRetry(
			t.Context(),
			func() (sqldb.Tx, error) {
				return stubSQLTx{}, nil
			},
			func(sqldb.Tx) error { return nil },
			func(sqldb.Tx) error {
				attempts++
				if attempts == 1 {
					return fmt.Errorf(
						"caller wrap: %w",
						mapParentBucketDeleteErr(pgErr),
					)
				}

				return nil
			},
			func(int, time.Duration) {},
			3,
		)
		require.NoError(t, err)
		require.Equal(t, 2, attempts)
	})

	t.Run("non-23503 errors are unchanged", func(t *testing.T) {
		t.Parallel()

		cases := []error{
			nil,
			sql.ErrNoRows,
			errors.New("unrelated error"),
			&pgconn.PgError{Code: "23505", Message: "unique"},
			&pgconn.PgError{
				Code:    "40001",
				Message: "serialization",
			},
			&pgconn.PgError{
				Code:    "22001",
				Message: "value too long",
			},
		}

		for _, err := range cases {
			require.Equal(t, err, mapParentBucketDeleteErr(err))
		}
	})
}

// TestBucketIDCacheInvalidateOnValuePut asserts that invalidateOnValuePut
// leaves the cache untouched for uncached or negative-cached keys, and clears
// descendant entries while marking the key absent when it held a cached
// bucket id.
func TestBucketIDCacheInvalidateOnValuePut(t *testing.T) {
	t.Parallel()

	cache := newBucketIDCache()

	var (
		parentID int64 = 1
		childID  int64 = 2
		subID    int64 = 3
	)

	cache.put(nil, []byte("parent"), &parentID)
	cache.put(&parentID, []byte("child"), &childID)
	cache.put(&childID, []byte("sub"), &subID)
	cache.put(&parentID, []byte("absent"), nil)

	// Putting a normal leaf key that is not cached must not pollute or
	// disturb the cache.
	cache.invalidateOnValuePut(&parentID, []byte("leaf"))
	_, ok := cache.get(&parentID, []byte("leaf"))
	require.False(t, ok)
	require.Len(t, cache.ids, 4)

	// Putting a key already cached as absent must leave the cache intact.
	cache.invalidateOnValuePut(&parentID, []byte("absent"))
	require.Len(t, cache.ids, 4)

	// Putting a key cached with a positive bucket id must clear stale
	// descendant ids and record nil for that key.
	cache.invalidateOnValuePut(&parentID, []byte("child"))
	require.Len(t, cache.ids, 1)

	cachedID, ok := cache.get(&parentID, []byte("child"))
	require.True(t, ok)
	require.Nil(t, cachedID)

	_, ok = cache.get(&childID, []byte("sub"))
	require.False(t, ok)
}
