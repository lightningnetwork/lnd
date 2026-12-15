//go:build kvdb_postgres

package sqlbase

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/lightningnetwork/lnd/sqldb"
	"github.com/stretchr/testify/require"
)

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
