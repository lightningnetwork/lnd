//go:build !js && !(windows && (arm || 386)) && !(linux && (ppc64 || mips || mipsle || mips64))

package sqldb

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	sqlite3 "modernc.org/sqlite/lib"
)

// TestParseSqliteErrorCode verifies that parseSqliteErrorCode classifies
// retryable SQLite base error codes and constraint violations as expected.
func TestParseSqliteErrorCode(t *testing.T) {
	t.Parallel()

	baseErr := errors.New("sqlite test error")

	tests := []struct {
		name            string
		code            int
		isSerialization bool
		isUnique        bool
	}{
		{
			name:            "SQLITE_BUSY",
			code:            sqlite3.SQLITE_BUSY,
			isSerialization: true,
		},
		{
			name:            "SQLITE_IOERR",
			code:            sqlite3.SQLITE_IOERR,
			isSerialization: true,
		},
		{
			name:            "SQLITE_FULL",
			code:            sqlite3.SQLITE_FULL,
			isSerialization: true,
		},
		{
			name:            "SQLITE_LOCKED",
			code:            sqlite3.SQLITE_LOCKED,
			isSerialization: true,
		},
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
			name: "SQLITE_CORRUPT is not retryable",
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

			if !tc.isUnique {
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
