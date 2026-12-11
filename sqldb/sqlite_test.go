//go:build !test_db_postgres
// +build !test_db_postgres

package sqldb

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// isSQLite is true if the build tag is set to test_db_sqlite. It is used in
// tests that compile for both SQLite and Postgres databases to determine
// which database implementation is being used.
//
// TODO(elle): once we've updated to using sqldbv2, we can remove this since
// then we will have access to the DatabaseType on the BaseDB struct at runtime.
//
// NOTE: The only users of this constant are built with the test_db_sqlite or
// test_db_postgres build tags, so it appears unused in the default build.
//
//nolint:unused
const isSQLite = true

// NewTestDB is a helper function that creates an SQLite database for testing.
func NewTestDB(t *testing.T) *SqliteStore {
	return NewTestSqliteDB(t)
}

// NewTestDBWithVersion is a helper function that creates an SQLite database
// for testing and migrates it to the given version.
func NewTestDBWithVersion(t *testing.T, version uint) *SqliteStore {
	return NewTestSqliteDBWithVersion(t, version)
}

// TestSqliteTestDBSynchronousOff verifies that NewTestSqliteDB disables SQLite
// fsyncs despite modernc.org/sqlite's lexical pragma sorting.
func TestSqliteTestDBSynchronousOff(t *testing.T) {
	t.Parallel()

	// Create a cloned SQLite test database using the test fixture helper.
	store := NewTestSqliteDB(t)

	// Query the active PRAGMA synchronous level on the opened connection.
	var syncMode int
	err := store.DB.QueryRowContext(
		t.Context(), "PRAGMA synchronous",
	).Scan(&syncMode)
	require.NoError(t, err)

	// Verify that synchronous=off (0) overrides the default
	// synchronous=full pragma so ephemeral SQLite test databases avoid
	// per-commit fsyncs.
	require.Equal(t, 0, syncMode)
}
