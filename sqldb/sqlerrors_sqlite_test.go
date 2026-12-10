//go:build !js && !(windows && (arm || 386)) && !(linux && (ppc64 || mips || mipsle || mips64))

package sqldb

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	sqlite3 "modernc.org/sqlite/lib"
)

// TestSQLiteInternalErrorCodes verifies that primary and extended SQLite
// infrastructure error codes are recognized, while data/constraint errors are
// not.
func TestSQLiteInternalErrorCodes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		code int
		exp  bool
	}{
		{
			name: "busy",
			code: sqlite3.SQLITE_BUSY,
			exp:  true,
		},
		{
			name: "busy snapshot extended code",
			code: sqlite3.SQLITE_BUSY_SNAPSHOT,
			exp:  true,
		},
		{
			name: "locked",
			code: sqlite3.SQLITE_LOCKED,
			exp:  true,
		},
		{
			name: "full",
			code: sqlite3.SQLITE_FULL,
			exp:  true,
		},
		{
			name: "ioerr",
			code: sqlite3.SQLITE_IOERR,
			exp:  true,
		},
		{
			name: "ioerr write extended code",
			code: sqlite3.SQLITE_IOERR_WRITE,
			exp:  true,
		},
		{
			name: "readonly",
			code: sqlite3.SQLITE_READONLY,
			exp:  true,
		},
		{
			name: "corrupt",
			code: sqlite3.SQLITE_CORRUPT,
			exp:  true,
		},
		{
			name: "unique constraint violation is not infra",
			code: sqlite3.SQLITE_CONSTRAINT_UNIQUE,
			exp:  false,
		},
		{
			name: "primary key constraint violation is not infra",
			code: sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY,
			exp:  false,
		},
		{
			name: "generic sql error is not infra",
			code: sqlite3.SQLITE_ERROR,
			exp:  false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(
				t, test.exp, isSQLiteInternalCode(test.code),
			)
		})
	}
}

// TestIsInternalDBErrorRealSQLite verifies that real *sqlite.Error values
// surfaced by the SQLite driver are classified accurately through
// IsInternalDBError and MapSQLError.
func TestIsInternalDBErrorRealSQLite(t *testing.T) {
	t.Parallel()

	dbPath := filepath.Join(t.TempDir(), "test.sqlite")
	rwDB, err := sql.Open("sqlite", dbPath)
	require.NoError(t, err)
	t.Cleanup(func() { _ = rwDB.Close() })

	_, err = rwDB.Exec(`CREATE TABLE kv (k TEXT PRIMARY KEY, v TEXT)`)
	require.NoError(t, err)
	_, err = rwDB.Exec(`INSERT INTO kv (k, v) VALUES ('a', '1')`)
	require.NoError(t, err)

	// A unique constraint violation is a data error, not an infrastructure
	// error.
	_, err = rwDB.Exec(`INSERT INTO kv (k, v) VALUES ('a', '2')`)
	require.Error(t, err)
	require.False(t, IsInternalDBError(err))
	require.False(t, IsInternalDBError(MapSQLError(err)))

	// Opening the database read-only and attempting a write yields a real
	// SQLITE_READONLY *sqlite.Error, which must be classified as an
	// internal DB error both directly and after MapSQLError.
	roDB, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	require.NoError(t, err)
	t.Cleanup(func() { _ = roDB.Close() })

	_, err = roDB.Exec(`INSERT INTO kv (k, v) VALUES ('b', '2')`)
	require.Error(t, err)
	require.True(t, IsInternalDBError(err))
	require.True(t, IsInternalDBError(MapSQLError(err)))
}
