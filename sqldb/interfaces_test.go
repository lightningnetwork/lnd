package sqldb

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestRandRetryDelay verifies that retry delays stay within their jitter range
// and are capped without overflowing for large retry settings.
func TestRandRetryDelay(t *testing.T) {
	t.Parallel()

	t.Run("initial jitter", func(t *testing.T) {
		delay := randRetryDelay(
			DefaultRetryDelay, DefaultMaxRetryDelay, 0,
		)

		require.GreaterOrEqual(
			t, delay, DefaultRetryDelay/2,
		)
		require.LessOrEqual(
			t, delay, DefaultRetryDelay*3/2,
		)
	})

	t.Run("uncapped exponential backoff", func(t *testing.T) {
		delay := randRetryDelay(
			DefaultRetryDelay, DefaultMaxRetryDelay, 2,
		)

		require.GreaterOrEqual(t, delay, DefaultRetryDelay*2)
		require.Less(t, delay, DefaultRetryDelay*6)
	})

	t.Run("exponential backoff reaches maximum", func(t *testing.T) {
		delay := randRetryDelay(
			DefaultRetryDelay, DefaultMaxRetryDelay, 6,
		)

		require.Equal(t, DefaultMaxRetryDelay, delay)
	})

	t.Run("large initial delay is capped", func(t *testing.T) {
		delay := randRetryDelay(
			DefaultMaxRetryDelay*4, DefaultMaxRetryDelay, 0,
		)

		require.Equal(t, DefaultMaxRetryDelay, delay)
	})

	t.Run("large retry count does not overflow", func(t *testing.T) {
		delay := randRetryDelay(
			DefaultMaxRetryDelay, DefaultMaxRetryDelay, 32,
		)

		require.Equal(t, DefaultMaxRetryDelay, delay)
	})

	t.Run("jitter addition does not overflow", func(t *testing.T) {
		delay := randRetryDelay(
			time.Duration(math.MaxInt64), DefaultMaxRetryDelay, 0,
		)

		require.Equal(t, DefaultMaxRetryDelay, delay)
	})
}

// errBodyFailed is a sentinel error used in tests to simulate a transaction
// body failure.
var errBodyFailed = errors.New("body failed: SQLITE_IOERR")

// errRollbackFailed is a sentinel error used in tests to simulate a rollback
// failure.
var errRollbackFailed = errors.New("rollback failed: no transaction is active")

// errCommitFailed is a sentinel error used in tests to simulate a commit
// failure.
var errCommitFailed = errors.New("commit failed: database is locked")

// mockTx implements the Tx interface for testing.
type mockTx struct {
	commitErr   error
	rollbackErr error
}

func (m *mockTx) Commit() error {
	return m.commitErr
}

func (m *mockTx) Rollback() error {
	return m.rollbackErr
}

// TestExecuteSQLTransactionPreservesBodyError verifies that when a transaction
// body fails and the subsequent rollback also fails, the original body error is
// returned (not the rollback error).
func TestExecuteSQLTransactionPreservesBodyError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		bodyErr     error
		rollbackErr error
		wantErr     error
	}{
		{
			name:        "body error preserved when rollback fails",
			bodyErr:     errBodyFailed,
			rollbackErr: errRollbackFailed,
			wantErr:     errBodyFailed,
		},
		{
			name: "body error returned when rollback " +
				"succeeds",
			bodyErr:     errBodyFailed,
			rollbackErr: nil,
			wantErr:     errBodyFailed,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			tx := &mockTx{
				rollbackErr: tc.rollbackErr,
			}

			makeTx := func() (Tx, error) {
				return tx, nil
			}

			rollbackTx := func(tx Tx) error {
				return tx.Rollback()
			}

			txBody := func(tx Tx) error {
				return tc.bodyErr
			}

			onBackoff := func(retry int, delay time.Duration) {
			}

			err := ExecuteSQLTransactionWithRetry(
				t.Context(), makeTx, rollbackTx, txBody,
				onBackoff, 1,
			)

			require.Error(t, err)

			// The original body error should be present, not
			// the rollback error.
			require.ErrorIs(t, err, tc.wantErr)
			require.NotErrorIs(t, err, errRollbackFailed)
		})
	}
}

// TestExecuteSQLTransactionPreservesCommitError verifies that when a commit
// fails and the subsequent rollback also fails, the original commit error is
// returned (not the rollback error).
func TestExecuteSQLTransactionPreservesCommitError(t *testing.T) {
	t.Parallel()

	var bodyCallCount int
	tx := &mockTx{
		commitErr:   errCommitFailed,
		rollbackErr: errRollbackFailed,
	}

	makeTx := func() (Tx, error) {
		return tx, nil
	}

	rollbackTx := func(tx Tx) error {
		return tx.Rollback()
	}

	txBody := func(tx Tx) error {
		bodyCallCount++
		return nil
	}

	onBackoff := func(retry int, delay time.Duration) {}

	err := ExecuteSQLTransactionWithRetry(
		t.Context(), makeTx, rollbackTx, txBody, onBackoff, 1,
	)

	require.Error(t, err)
	require.Equal(t, 1, bodyCallCount)

	// The original commit error should be present, not the rollback
	// error.
	require.ErrorIs(t, err, errCommitFailed)
	require.NotErrorIs(t, err, errRollbackFailed)
}

// TestExecuteSQLTransactionRetryAfterRollbackFailure verifies that a retryable
// serialization error still retries and succeeds even when the rollback on the
// failed attempt returns an error, and that exhausting retries wraps the last
// retryable error in ErrRetriesExceeded.
func TestExecuteSQLTransactionRetryAfterRollbackFailure(t *testing.T) {
	t.Parallel()

	t.Run("retry succeeds after rollback failure", func(t *testing.T) {
		t.Parallel()

		var (
			attempts      int
			rollbackCalls int
			backoffCalls  int
		)

		makeTx := func() (Tx, error) {
			return &mockTx{
				rollbackErr: errRollbackFailed,
			}, nil
		}

		rollbackTx := func(tx Tx) error {
			rollbackCalls++
			return tx.Rollback()
		}

		txBody := func(tx Tx) error {
			attempts++
			if attempts == 1 {
				return &ErrSerializationError{
					DBError: errBodyFailed,
				}
			}

			return nil
		}

		onBackoff := func(retry int, delay time.Duration) {
			backoffCalls++
		}

		err := ExecuteSQLTransactionWithRetry(
			t.Context(), makeTx, rollbackTx, txBody, onBackoff, 3,
		)

		require.NoError(t, err)
		require.Equal(t, 2, attempts)
		require.Equal(t, 1, rollbackCalls)
		require.Equal(t, 1, backoffCalls)
	})

	t.Run("retries exceeded wraps last error", func(t *testing.T) {
		t.Parallel()

		var attempts int

		makeTx := func() (Tx, error) {
			return &mockTx{
				rollbackErr: errRollbackFailed,
			}, nil
		}

		rollbackTx := func(tx Tx) error {
			return tx.Rollback()
		}

		txBody := func(tx Tx) error {
			attempts++
			return &ErrSerializationError{
				DBError: errBodyFailed,
			}
		}

		onBackoff := func(retry int, delay time.Duration) {}

		err := ExecuteSQLTransactionWithRetry(
			t.Context(), makeTx, rollbackTx, txBody, onBackoff, 2,
		)

		require.Equal(t, 2, attempts)
		require.ErrorIs(t, err, ErrRetriesExceeded)
		require.ErrorIs(t, err, errBodyFailed)
		require.True(t, IsSerializationError(err))
		require.NotErrorIs(t, err, errRollbackFailed)
	})
}
