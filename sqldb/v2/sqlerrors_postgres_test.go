package sqldb

import (
	"errors"
	"testing"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/require"
)

// TestMapSQLErrorPostgresDetail asserts that MapSQLError surfaces PgError
// Detail for Postgres transaction conflict codes (40001, 25P02, 40P01) while
// omitting Detail for non-conflict errors such as unique constraint violations
// (23505) where the detail can expose sensitive column values.
func TestMapSQLErrorPostgresDetail(t *testing.T) {
	t.Parallel()

	conflictCases := []struct {
		name   string
		code   string
		detail string
	}{
		{
			name: "serialization failure with detail",
			code: pgerrcode.SerializationFailure,
			detail: "Reason code: Canceled on identification as " +
				"a pivot.",
		},
		{
			name:   "in failed sql transaction with detail",
			code:   pgerrcode.InFailedSQLTransaction,
			detail: "Current transaction is aborted.",
		},
		{
			name: "deadlock detected with detail",
			code: pgerrcode.DeadlockDetected,
			detail: "Process 123 waits for ShareLock on " +
				"transaction 456.",
		},
	}

	for _, tc := range conflictCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			pgErr := &pgconn.PgError{
				Severity: "ERROR",
				Code:     tc.code,
				Message:  "could not serialize access",
				Detail:   tc.detail,
			}

			mapped := MapSQLError(pgErr)
			require.True(t, IsSerializationError(mapped))
			require.Contains(t, mapped.Error(), tc.detail)

			var unwrapped *pgconn.PgError
			require.ErrorAs(t, mapped, &unwrapped)
			require.Equal(t, pgErr, unwrapped)
		})
	}

	t.Run("serialization failure without detail", func(t *testing.T) {
		t.Parallel()

		pgErr := &pgconn.PgError{
			Severity: "ERROR",
			Code:     pgerrcode.SerializationFailure,
			Message:  "could not serialize access",
		}

		mapped := MapSQLError(pgErr)
		require.True(t, IsSerializationError(mapped))
		require.NotContains(t, mapped.Error(), "(detail:")

		var unwrapped *pgconn.PgError
		require.True(t, errors.As(mapped, &unwrapped))
		require.Equal(t, pgErr, unwrapped)
	})

	t.Run("unique violation omits detail", func(t *testing.T) {
		t.Parallel()

		const detail = "Key (hash)=(\xdeadbeef) already exists."
		pgErr := &pgconn.PgError{
			Severity: "ERROR",
			Code:     pgerrcode.UniqueViolation,
			Message:  "duplicate key value violates constraint",
			Detail:   detail,
		}

		mapped := MapSQLError(pgErr)
		var uniqueErr *ErrSQLUniqueConstraintViolation
		require.ErrorAs(t, mapped, &uniqueErr)
		require.NotContains(t, mapped.Error(), detail)
		require.NotContains(t, mapped.Error(), "(detail:")
	})

	t.Run("other postgres error omits detail", func(t *testing.T) {
		t.Parallel()

		const detail = "Key (node_id)=(42) is not present."
		pgErr := &pgconn.PgError{
			Severity: "ERROR",
			Code:     pgerrcode.ForeignKeyViolation,
			Message:  "violates foreign key constraint",
			Detail:   detail,
		}

		mapped := MapSQLError(pgErr)
		require.False(t, IsSerializationError(mapped))
		require.NotContains(t, mapped.Error(), detail)
		require.NotContains(t, mapped.Error(), "(detail:")
	})
}
