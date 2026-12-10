//go:build !js && !(windows && (arm || 386)) && !(linux && (ppc64 || mips || mipsle || mips64))

package sqldb

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

var (
	// ErrRetriesExceeded is returned when a transaction is retried more
	// than the max allowed valued without a success.
	ErrRetriesExceeded = errors.New("db tx retries exceeded")

	// postgresErrMsgs are strings that signify retriable errors resulting
	// from serialization failures.
	postgresErrMsgs = []string{
		"could not serialize access",
		"current transaction is aborted",
		"not enough elements in RWConflictPool",
		"deadlock detected",
		"commit unexpectedly resulted in rollback",
	}
)

// MapSQLError attempts to interpret a given error as a database agnostic SQL
// error.
func MapSQLError(err error) error {
	if err == nil {
		return nil
	}

	// Attempt to interpret the error as a sqlite error.
	var sqliteErr *sqlite.Error
	if errors.As(err, &sqliteErr) {
		return parseSqliteError(sqliteErr)
	}

	// Attempt to interpret the error as a postgres error.
	var pqErr *pgconn.PgError
	if errors.As(err, &pqErr) {
		return parsePostgresError(pqErr)
	}

	// Sometimes the error won't be properly wrapped, so we'll need to
	// inspect raw error itself to detect something we can wrap properly.
	// This handles a postgres variant of the error.
	for _, postgresErrMsg := range postgresErrMsgs {
		if strings.Contains(err.Error(), postgresErrMsg) {
			return &ErrSerializationError{
				DBError: err,
			}
		}
	}

	// We'll also attempt to catch this for sqlite, that uses a slightly
	// different error message. This is taken from:
	// https://gitlab.com/cznic/sqlite/-/blob/v1.25.0/sqlite.go#L75.
	const sqliteErrMsg = "SQLITE_BUSY"
	if strings.Contains(err.Error(), sqliteErrMsg) {
		return &ErrSerializationError{
			DBError: err,
		}
	}

	// Return original error if it could not be classified as a database
	// specific error.
	return err
}

// sqliteErrBaseCode extracts the primary error code from a SQLite extended
// error code. SQLite extended error codes encode the base category in the
// lower 8 bits and the extended subtype in the upper bits. For example,
// SQLITE_IOERR_GETTEMPPATH (6410) has base code SQLITE_IOERR (10).
func sqliteErrBaseCode(code int) int {
	return code & 0xFF
}

// isRetryableSqliteIOErr reports whether a SQLite IOERR code represents a
// genuinely transient I/O condition (such as temporary lock, SHM/WAL,
// temp-path, or mobile read/write pressure) that is safe to retry. Permanent,
// corruption, or deterministic IOERR extended codes (such as
// SQLITE_IOERR_CORRUPTFS, SQLITE_IOERR_DATA, SQLITE_IOERR_SHORT_READ,
// SQLITE_IOERR_BADKEY, SQLITE_IOERR_CODEC, SQLITE_IOERR_AUTH, and
// SQLITE_IOERR_CONVPATH) intentionally return false so they fail fast.
func isRetryableSqliteIOErr(code int) bool {
	switch code {
	case sqlite3.SQLITE_IOERR,
		sqlite3.SQLITE_IOERR_READ,
		sqlite3.SQLITE_IOERR_WRITE,
		sqlite3.SQLITE_IOERR_FSYNC,
		sqlite3.SQLITE_IOERR_DIR_FSYNC,
		sqlite3.SQLITE_IOERR_TRUNCATE,
		sqlite3.SQLITE_IOERR_FSTAT,
		sqlite3.SQLITE_IOERR_UNLOCK,
		sqlite3.SQLITE_IOERR_RDLOCK,
		sqlite3.SQLITE_IOERR_DELETE,
		sqlite3.SQLITE_IOERR_BLOCKED,
		sqlite3.SQLITE_IOERR_NOMEM,
		sqlite3.SQLITE_IOERR_ACCESS,
		sqlite3.SQLITE_IOERR_CHECKRESERVEDLOCK,
		sqlite3.SQLITE_IOERR_LOCK,
		sqlite3.SQLITE_IOERR_CLOSE,
		sqlite3.SQLITE_IOERR_DIR_CLOSE,
		sqlite3.SQLITE_IOERR_SHMOPEN,
		sqlite3.SQLITE_IOERR_SHMSIZE,
		sqlite3.SQLITE_IOERR_SHMLOCK,
		sqlite3.SQLITE_IOERR_SHMMAP,
		sqlite3.SQLITE_IOERR_SEEK,
		sqlite3.SQLITE_IOERR_DELETE_NOENT,
		sqlite3.SQLITE_IOERR_MMAP,
		sqlite3.SQLITE_IOERR_GETTEMPPATH:
		return true

	default:
		return false
	}
}

// parseSqliteError attempts to parse a sqlite error as a database agnostic
// SQL error.
func parseSqliteError(sqliteErr *sqlite.Error) error {
	return parseSqliteErrorCode(sqliteErr.Code(), sqliteErr)
}

// parseSqliteErrorCode classifies a SQLite error given its numeric result code
// and underlying error value.
func parseSqliteErrorCode(code int, err error) error {
	// First check exact extended error codes for constraint violations,
	// since these use specific extended codes by definition.
	switch code {
	case sqlite3.SQLITE_CONSTRAINT_UNIQUE,
		sqlite3.SQLITE_CONSTRAINT_PRIMARYKEY:
		return &ErrSQLUniqueConstraintViolation{
			DBError: err,
		}
	}

	// Only classify explicitly transient SQLITE_IOERR codes as retryable
	// serialization errors. Permanent, corruption, or deterministic I/O
	// extended codes fail fast instead of exhausting the retry budget.
	if isRetryableSqliteIOErr(code) {
		return &ErrSerializationError{
			DBError: err,
		}
	}

	// For busy, full, and locked errors, match on the base error code
	// (lower 8 bits) so extended variants like SQLITE_BUSY_SNAPSHOT (517)
	// and SQLITE_LOCKED_SHAREDCACHE (262) are retried consistently.
	switch sqliteErrBaseCode(code) {
	// Database is currently busy, so we'll need to try again. This also
	// covers SQLITE_BUSY_RECOVERY (261), SQLITE_BUSY_SNAPSHOT (517), and
	// SQLITE_BUSY_TIMEOUT (773).
	case sqlite3.SQLITE_BUSY:
		return &ErrSerializationError{
			DBError: err,
		}

	// The database disk or temp/WAL storage is full. On mobile devices
	// this can be a transient condition (e.g., temporary directory or WAL
	// pressure) that resolves after the OS frees up space or a checkpoint
	// completes. On desktop/server deployments where the disk is genuinely
	// full, ExecuteSQLTransactionWithRetry wraps the last error inside
	// ErrRetriesExceeded so the root SQLITE_FULL cause is preserved.
	case sqlite3.SQLITE_FULL:
		return &ErrSerializationError{
			DBError: err,
		}

	// The database table is locked by another transaction on the same
	// connection, which is a form of serialization conflict. This also
	// covers SQLITE_LOCKED_SHAREDCACHE (262) and SQLITE_LOCKED_VTAB (518).
	case sqlite3.SQLITE_LOCKED:
		return &ErrSerializationError{
			DBError: err,
		}

	default:
		return fmt.Errorf("unknown sqlite error: %w", err)
	}
}

// parsePostgresError attempts to parse a postgres error as a database agnostic
// SQL error.
func parsePostgresError(pqErr *pgconn.PgError) error {
	switch pqErr.Code {
	// Handle unique constraint violation error.
	case pgerrcode.UniqueViolation:
		return &ErrSQLUniqueConstraintViolation{
			DBError: pqErr,
		}

	// Unable to serialize the transaction, so we'll need to try again.
	case pgerrcode.SerializationFailure:
		return &ErrSerializationError{
			DBError: pqErr,
		}

	// In failed SQL transaction because we didn't catch a previous
	// serialization error, so return this one as a serialization error.
	case pgerrcode.InFailedSQLTransaction:
		return &ErrSerializationError{
			DBError: pqErr,
		}

	// Deadlock detedted because of a serialization error, so return this
	// one as a serialization error.
	case pgerrcode.DeadlockDetected:
		return &ErrSerializationError{
			DBError: pqErr,
		}

	default:
		return fmt.Errorf("unknown postgres error: %w", pqErr)
	}
}

// ErrSQLUniqueConstraintViolation is an error type which represents a database
// agnostic SQL unique constraint violation.
type ErrSQLUniqueConstraintViolation struct {
	DBError error
}

func (e ErrSQLUniqueConstraintViolation) Error() string {
	return fmt.Sprintf("sql unique constraint violation: %v", e.DBError)
}

// ErrSerializationError is an error type which represents a database agnostic
// error that a transaction couldn't be serialized with other concurrent db
// transactions.
type ErrSerializationError struct {
	DBError error
}

// Unwrap returns the wrapped error.
func (e ErrSerializationError) Unwrap() error {
	return e.DBError
}

// Error returns the error message.
func (e ErrSerializationError) Error() string {
	return e.DBError.Error()
}

// IsSerializationError returns true if the given error is a serialization
// error.
func IsSerializationError(err error) bool {
	var serializationError *ErrSerializationError
	return errors.As(err, &serializationError)
}
