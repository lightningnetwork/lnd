//go:build !js && !(windows && (arm || 386)) && !(linux && (ppc64 || mips || mipsle || mips64))

package sqldb

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	sqlite3 "modernc.org/sqlite/lib"
)

// TestSqliteErrBaseCode verifies that sqliteErrBaseCode correctly extracts the
// primary error code from SQLite extended error codes by masking the lower 8
// bits.
func TestSqliteErrBaseCode(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		code     int
		baseCode int
	}{
		{
			// Base code returns itself.
			name:     "SQLITE_IOERR base",
			code:     sqlite3.SQLITE_IOERR,
			baseCode: sqlite3.SQLITE_IOERR,
		},
		{
			// SQLITE_IOERR_READ = SQLITE_IOERR | (1<<8) = 266.
			name:     "SQLITE_IOERR_READ extended",
			code:     sqlite3.SQLITE_IOERR_READ,
			baseCode: sqlite3.SQLITE_IOERR,
		},
		{
			// SQLITE_IOERR_WRITE = SQLITE_IOERR | (3<<8) = 778.
			name:     "SQLITE_IOERR_WRITE extended",
			code:     sqlite3.SQLITE_IOERR_WRITE,
			baseCode: sqlite3.SQLITE_IOERR,
		},
		{
			// SQLITE_IOERR_GETTEMPPATH = 6410, the code from
			// the original Android bug report.
			name:     "SQLITE_IOERR_GETTEMPPATH extended (6410)",
			code:     sqlite3.SQLITE_IOERR_GETTEMPPATH,
			baseCode: sqlite3.SQLITE_IOERR,
		},
		{
			// SQLITE_BUSY_SNAPSHOT = SQLITE_BUSY | (2<<8) = 517.
			name:     "SQLITE_BUSY_SNAPSHOT extended",
			code:     sqlite3.SQLITE_BUSY_SNAPSHOT,
			baseCode: sqlite3.SQLITE_BUSY,
		},
		{
			// SQLITE_LOCKED_SHAREDCACHE = SQLITE_LOCKED |
			// (1<<8) = 262.
			name:     "SQLITE_LOCKED_SHAREDCACHE extended",
			code:     sqlite3.SQLITE_LOCKED_SHAREDCACHE,
			baseCode: sqlite3.SQLITE_LOCKED,
		},
		{
			// Base code returns itself.
			name:     "SQLITE_FULL base",
			code:     sqlite3.SQLITE_FULL,
			baseCode: sqlite3.SQLITE_FULL,
		},
		{
			// Constraint violations use exact extended codes,
			// but the base extraction should still work.
			name:     "SQLITE_CONSTRAINT_UNIQUE base extraction",
			code:     sqlite3.SQLITE_CONSTRAINT_UNIQUE,
			baseCode: sqlite3.SQLITE_CONSTRAINT,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(
				t, tc.baseCode, sqliteErrBaseCode(tc.code),
			)
		})
	}
}

// TestSqliteErrorCodeConstants verifies that the SQLite library constants used
// in parseSqliteErrorCode have the expected integer values. This guards
// against silent changes in the upstream sqlite library that could break our
// error classification.
func TestSqliteErrorCodeConstants(t *testing.T) {
	t.Parallel()

	// Verify base error codes used for retryable classification.
	require.Equal(t, 5, sqlite3.SQLITE_BUSY)
	require.Equal(t, 10, sqlite3.SQLITE_IOERR)
	require.Equal(t, 13, sqlite3.SQLITE_FULL)
	require.Equal(t, 6, sqlite3.SQLITE_LOCKED)

	// Verify constraint violation extended codes.
	require.Equal(t, 2067, sqlite3.SQLITE_CONSTRAINT_UNIQUE)
	require.Equal(t, 1555, sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY)

	// Verify that known extended codes have the expected base code.
	require.Equal(
		t, sqlite3.SQLITE_IOERR,
		sqliteErrBaseCode(sqlite3.SQLITE_IOERR_WRITE),
	)
	require.Equal(
		t, sqlite3.SQLITE_BUSY,
		sqliteErrBaseCode(sqlite3.SQLITE_BUSY_SNAPSHOT),
	)
	require.Equal(
		t, sqlite3.SQLITE_LOCKED,
		sqliteErrBaseCode(sqlite3.SQLITE_LOCKED_SHAREDCACHE),
	)
}

// TestParseSqliteErrorCode verifies that parseSqliteErrorCode retries
// transient SQLite extended error codes, rejects permanent/corruption
// SQLITE_IOERR variants, and maps constraint violations accurately.
func TestParseSqliteErrorCode(t *testing.T) {
	t.Parallel()

	baseErr := errors.New("sqlite test error")

	tests := []struct {
		name            string
		code            int
		isSerialization bool
		isUnique        bool
	}{
		// Retryable SQLITE_BUSY base and extended codes.
		{
			name:            "SQLITE_BUSY",
			code:            sqlite3.SQLITE_BUSY,
			isSerialization: true,
		},
		{
			name:            "SQLITE_BUSY_RECOVERY",
			code:            sqlite3.SQLITE_BUSY_RECOVERY,
			isSerialization: true,
		},
		{
			name:            "SQLITE_BUSY_SNAPSHOT",
			code:            sqlite3.SQLITE_BUSY_SNAPSHOT,
			isSerialization: true,
		},
		{
			name:            "SQLITE_BUSY_TIMEOUT",
			code:            sqlite3.SQLITE_BUSY_TIMEOUT,
			isSerialization: true,
		},

		// Retryable SQLITE_LOCKED base and extended codes.
		{
			name:            "SQLITE_LOCKED",
			code:            sqlite3.SQLITE_LOCKED,
			isSerialization: true,
		},
		{
			name:            "SQLITE_LOCKED_SHAREDCACHE",
			code:            sqlite3.SQLITE_LOCKED_SHAREDCACHE,
			isSerialization: true,
		},
		{
			name:            "SQLITE_LOCKED_VTAB",
			code:            sqlite3.SQLITE_LOCKED_VTAB,
			isSerialization: true,
		},

		// Retryable SQLITE_FULL code.
		{
			name:            "SQLITE_FULL",
			code:            sqlite3.SQLITE_FULL,
			isSerialization: true,
		},

		// Retryable transient SQLITE_IOERR base and extended codes.
		{
			name:            "SQLITE_IOERR",
			code:            sqlite3.SQLITE_IOERR,
			isSerialization: true,
		},
		{
			name:            "SQLITE_IOERR_READ",
			code:            sqlite3.SQLITE_IOERR_READ,
			isSerialization: true,
		},
		{
			name:            "SQLITE_IOERR_WRITE",
			code:            sqlite3.SQLITE_IOERR_WRITE,
			isSerialization: true,
		},
		{
			name:            "SQLITE_IOERR_FSYNC",
			code:            sqlite3.SQLITE_IOERR_FSYNC,
			isSerialization: true,
		},
		{
			name:            "SQLITE_IOERR_LOCK",
			code:            sqlite3.SQLITE_IOERR_LOCK,
			isSerialization: true,
		},
		{
			name:            "SQLITE_IOERR_RDLOCK",
			code:            sqlite3.SQLITE_IOERR_RDLOCK,
			isSerialization: true,
		},
		{
			name:            "SQLITE_IOERR_SHMOPEN",
			code:            sqlite3.SQLITE_IOERR_SHMOPEN,
			isSerialization: true,
		},
		{
			name:            "SQLITE_IOERR_SHMLOCK",
			code:            sqlite3.SQLITE_IOERR_SHMLOCK,
			isSerialization: true,
		},
		{
			name:            "SQLITE_IOERR_GETTEMPPATH",
			code:            sqlite3.SQLITE_IOERR_GETTEMPPATH,
			isSerialization: true,
		},
		{
			name:            "SQLITE_IOERR_NOMEM",
			code:            sqlite3.SQLITE_IOERR_NOMEM,
			isSerialization: true,
		},

		// Non-retryable permanent/corruption/deterministic IOERR codes.
		{
			name: "SQLITE_IOERR_CORRUPTFS not retryable",
			code: sqlite3.SQLITE_IOERR_CORRUPTFS,
		},
		{
			name: "SQLITE_IOERR_DATA not retryable",
			code: sqlite3.SQLITE_IOERR_DATA,
		},
		{
			name: "SQLITE_IOERR_SHORT_READ not retryable",
			code: sqlite3.SQLITE_IOERR_SHORT_READ,
		},
		{
			name: "SQLITE_IOERR_BADKEY not retryable",
			code: sqlite3.SQLITE_IOERR_BADKEY,
		},
		{
			name: "SQLITE_IOERR_CODEC not retryable",
			code: sqlite3.SQLITE_IOERR_CODEC,
		},
		{
			name: "SQLITE_IOERR_AUTH not retryable",
			code: sqlite3.SQLITE_IOERR_AUTH,
		},
		{
			name: "SQLITE_IOERR_CONVPATH not retryable",
			code: sqlite3.SQLITE_IOERR_CONVPATH,
		},
		{
			name: "unknown extended SQLITE_IOERR not retryable",
			code: sqlite3.SQLITE_IOERR | (99 << 8),
		},

		// Constraint violation codes.
		{
			name:     "SQLITE_CONSTRAINT_UNIQUE",
			code:     sqlite3.SQLITE_CONSTRAINT_UNIQUE,
			isUnique: true,
		},
		{
			name:     "SQLITE_CONSTRAINT_PRIMARYKEY",
			code:     sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY,
			isUnique: true,
		},
		{
			name: "SQLITE_CONSTRAINT_FOREIGNKEY not unique",
			code: sqlite3.SQLITE_CONSTRAINT_FOREIGNKEY,
		},

		// Unrelated error code.
		{
			name: "SQLITE_CORRUPT not retryable",
			code: sqlite3.SQLITE_CORRUPT,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mapped := parseSqliteErrorCode(tc.code, baseErr)
			require.Equal(
				t, tc.isSerialization,
				IsSerializationError(mapped),
			)

			var uniqueErr *ErrSQLUniqueConstraintViolation
			require.Equal(
				t, tc.isUnique, errors.As(mapped, &uniqueErr),
			)

			if tc.isUnique {
				require.Equal(t, baseErr, uniqueErr.DBError)
			} else {
				require.ErrorIs(t, mapped, baseErr)
			}
		})
	}
}

// TestMapSQLErrorStringFallback verifies that the string-based error detection
// works for errors that don't wrap sqlite.Error or pgconn.PgError directly.
func TestMapSQLErrorStringFallback(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		err             error
		isSerialization bool
	}{
		{
			name: "SQLITE_BUSY string match",
			err: errors.New(
				"SQLITE_BUSY: database table is locked",
			),
			isSerialization: true,
		},
		{
			name: "unrelated error is not serialization",
			err: errors.New(
				"some other database error",
			),
			isSerialization: false,
		},
		{
			name:            "nil error",
			err:             nil,
			isSerialization: false,
		},
		{
			name: "wrapped generic error passes through",
			err: fmt.Errorf(
				"operation failed: %w",
				errors.New("timeout"),
			),
			isSerialization: false,
		},
		{
			name: "postgres serialization string match",
			err: errors.New(
				"could not serialize access",
			),
			isSerialization: true,
		},
		{
			name:            "postgres deadlock string match",
			err:             errors.New("deadlock detected"),
			isSerialization: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mapped := MapSQLError(tc.err)
			result := IsSerializationError(mapped)
			require.Equal(t, tc.isSerialization, result)
		})
	}
}
