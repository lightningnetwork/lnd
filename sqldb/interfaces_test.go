package sqldb

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/sqldb/sqlc"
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

// TestTxIsolationLevel tests that the isolation level of a transaction is only
// relaxed for read-only transactions on Postgres, and for read-write
// transactions on Postgres once the opt-in knob is set. Every other combination
// must remain fully serializable.
func TestTxIsolationLevel(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		backend  BackendType
		readOnly bool
		rrWrites bool
		expected sql.IsolationLevel
	}{
		{
			name:     "postgres read-only",
			backend:  BackendTypePostgres,
			readOnly: true,
			expected: sql.LevelRepeatableRead,
		},
		{
			name:     "postgres read-write",
			backend:  BackendTypePostgres,
			readOnly: false,
			expected: sql.LevelSerializable,
		},
		{
			name:     "postgres read-only, rr writes",
			backend:  BackendTypePostgres,
			readOnly: true,
			rrWrites: true,
			expected: sql.LevelRepeatableRead,
		},
		{
			name:     "postgres read-write, rr writes",
			backend:  BackendTypePostgres,
			readOnly: false,
			rrWrites: true,
			expected: sql.LevelRepeatableRead,
		},
		{
			name:     "sqlite read-only",
			backend:  BackendTypeSqlite,
			readOnly: true,
			expected: sql.LevelSerializable,
		},
		{
			name:     "sqlite read-write",
			backend:  BackendTypeSqlite,
			readOnly: false,
			expected: sql.LevelSerializable,
		},
		{
			name:     "sqlite read-write, rr writes",
			backend:  BackendTypeSqlite,
			readOnly: false,
			rrWrites: true,
			expected: sql.LevelSerializable,
		},
		{
			name:     "unknown read-only",
			backend:  BackendTypeUnknown,
			readOnly: true,
			expected: sql.LevelSerializable,
		},
		{
			name:     "unknown read-write, rr writes",
			backend:  BackendTypeUnknown,
			readOnly: false,
			rrWrites: true,
			expected: sql.LevelSerializable,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(
				t, test.expected, txIsolationLevel(
					test.backend, test.readOnly,
					test.rrWrites,
				),
			)
		})
	}
}

// TestBeginTxIsolationLevel asserts that the isolation level that the database
// itself reports for a transaction opened through BeginTx matches what we
// expect. On Postgres, read-only transactions run at repeatable read while
// read-write transactions remain serializable unless the opt-in knob moves
// them to repeatable read as well. We also assert the read-only flag that
// Postgres reports, so that dropping it from the tx options would be caught
// here as well.
func TestBeginTxIsolationLevel(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	db := NewTestDB(t).GetBaseDB()

	// The knob defaults to off, which is what the first two cases below
	// assert.
	require.False(t, db.WriteTxRepeatableRead)

	tests := []struct {
		name         string
		opts         TxOptions
		rrWrites     bool
		expected     string
		expectedFlag string
	}{
		{
			name:         "read-only",
			opts:         ReadTxOpt(),
			expected:     "repeatable read",
			expectedFlag: "on",
		},
		{
			name:         "read-write",
			opts:         WriteTxOpt(),
			expected:     "serializable",
			expectedFlag: "off",
		},
		{
			name:         "read-only, rr writes",
			opts:         ReadTxOpt(),
			rrWrites:     true,
			expected:     "repeatable read",
			expectedFlag: "on",
		},
		{
			name:         "read-write, rr writes",
			opts:         WriteTxOpt(),
			rrWrites:     true,
			expected:     "repeatable read",
			expectedFlag: "off",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Nothing else reads this field while a transaction is
			// being opened, and these sub tests are not run in
			// parallel, so it's safe to flip the knob in place
			// rather than to bring up a second database.
			db.WriteTxRepeatableRead = test.rrWrites

			tx, err := db.BeginTx(ctx, test.opts)

			// SQLite has no notion of a transaction isolation
			// level and its driver ignores the one we request
			// outright. All we can assert there is that opening
			// the transaction still succeeds, which is what would
			// break if the driver ever started rejecting the
			// levels we ask for.
			require.NoError(t, err)
			defer func() {
				require.NoError(t, tx.Rollback())
			}()

			if isSQLite {
				require.Equal(
					t, BackendTypeSqlite, db.Backend(),
				)

				return
			}

			require.Equal(t, BackendTypePostgres, db.Backend())

			var level string
			row := tx.QueryRowContext(
				ctx, "SHOW transaction_isolation",
			)
			require.NoError(t, row.Scan(&level))
			require.Equal(t, test.expected, level)

			var readOnly string
			row = tx.QueryRowContext(
				ctx, "SHOW transaction_read_only",
			)
			require.NoError(t, row.Scan(&readOnly))
			require.Equal(t, test.expectedFlag, readOnly)
		})
	}
}

// mockTx is a minimal Tx implementation used to drive the transaction retry
// loop without an actual database behind it.
type mockTx struct{}

// Commit always succeeds.
func (m *mockTx) Commit() error {
	return nil
}

// Rollback always succeeds.
func (m *mockTx) Rollback() error {
	return nil
}

// retryHarness bundles the callbacks the retry loop needs, along with a counter
// for the number of attempts that were made.
type retryHarness struct {
	attempts int

	// bodyErr is returned by the transaction body on every attempt. If it
	// is nil, the transaction is considered successful.
	bodyErr error
}

// run executes the retry loop with the harness' callbacks.
func (h *retryHarness) run(ctx context.Context,
	retryCfg RetryConfig) error {

	makeTx := func() (Tx, error) {
		return &mockTx{}, nil
	}

	txBody := func(Tx) error {
		h.attempts++

		return h.bodyErr
	}

	rollbackTx := func(Tx) error {
		return nil
	}

	onBackoff := func(int, time.Duration) {}

	return ExecuteSQLTransactionWithRetryConfig(
		ctx, makeTx, rollbackTx, txBody, onBackoff, retryCfg,
	)
}

// TestRetryConfigExhausted tests the two independent budgets that bound the
// transaction retry loop.
func TestRetryConfigExhausted(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		cfg      RetryConfig
		attempts int
		elapsed  time.Duration
		exp      bool
	}{
		{
			name:     "zero value falls back to default count",
			cfg:      RetryConfig{},
			attempts: DefaultNumTxRetries - 1,
			exp:      false,
		},
		{
			name:     "zero value is bounded by default count",
			cfg:      RetryConfig{},
			attempts: DefaultNumTxRetries,
			exp:      true,
		},
		{
			name:     "count budget not yet used up",
			cfg:      RetryConfig{MaxRetries: 3},
			attempts: 2,
			exp:      false,
		},
		{
			name:     "count budget used up",
			cfg:      RetryConfig{MaxRetries: 3},
			attempts: 3,
			exp:      true,
		},
		{
			name:     "time budget ignores the attempt count",
			cfg:      RetryConfig{MaxElapsed: time.Minute},
			attempts: 10_000,
			elapsed:  time.Second,
			exp:      false,
		},
		{
			name:     "time budget used up",
			cfg:      RetryConfig{MaxElapsed: time.Minute},
			attempts: 1,
			elapsed:  time.Minute,
			exp:      true,
		},
		{
			name: "either budget stops the loop",
			cfg: RetryConfig{
				MaxRetries: 3,
				MaxElapsed: time.Minute,
			},
			attempts: 3,
			exp:      true,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(t, test.exp, test.cfg.exhausted(
				test.attempts, test.elapsed,
			))
		})
	}
}

// TestExecuteSQLTransactionWithRetrySuccess tests that a transaction that
// commits on the first attempt isn't retried.
func TestExecuteSQLTransactionWithRetrySuccess(t *testing.T) {
	t.Parallel()

	h := &retryHarness{}
	err := h.run(t.Context(), NumRetriesConfig(5))
	require.NoError(t, err)
	require.Equal(t, 1, h.attempts)
}

// TestExecuteSQLTransactionWithRetryNonRetryable tests that an error that isn't
// a serialization error is returned as-is, without any retries.
func TestExecuteSQLTransactionWithRetryNonRetryable(t *testing.T) {
	t.Parallel()

	bodyErr := errors.New("not a serialization error")
	h := &retryHarness{bodyErr: bodyErr}

	err := h.run(t.Context(), NumRetriesConfig(5))
	require.ErrorIs(t, err, bodyErr)
	require.Equal(t, 1, h.attempts)
	require.False(t, IsInternalDBError(err))
}

// TestExecuteSQLTransactionWithRetryExceeded tests that once the attempt budget
// is used up, we return a labeled error that still carries the underlying
// database error along for diagnostics.
func TestExecuteSQLTransactionWithRetryExceeded(t *testing.T) {
	t.Parallel()

	h := &retryHarness{bodyErr: serializationErr()}

	err := h.run(t.Context(), NumRetriesConfig(3))
	require.Equal(t, 3, h.attempts)

	// The error must be recognizable both as an exhausted retry loop and as
	// the serialization error that caused it.
	require.ErrorIs(t, err, ErrRetriesExceeded)
	require.True(t, IsSerializationError(err))
	require.True(t, IsInternalDBError(err))

	// The raw postgres text alone is not a useful error message, so we make
	// sure our own label is part of it as well.
	require.Contains(t, err.Error(), ErrRetriesExceeded.Error())
	require.Contains(t, err.Error(), "SQLSTATE 40001")
}

// TestExecuteSQLTransactionWithRetryCanceled tests that a retry loop that is
// interrupted by a canceled context returns a labeled error instead of the bare
// database error.
func TestExecuteSQLTransactionWithRetryCanceled(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	h := &retryHarness{bodyErr: serializationErr()}

	// The attempt budget is generous here, we expect the canceled context
	// to stop the loop after the very first backoff.
	err := h.run(ctx, NumRetriesConfig(1000))
	require.Equal(t, 1, h.attempts)

	require.ErrorIs(t, err, ErrRetryCanceled)
	require.True(t, IsSerializationError(err))
	require.True(t, IsInternalDBError(err))

	// The bare serialization error used to leak out of here unlabeled,
	// which made it look like a protocol failure to the callers.
	require.Contains(t, err.Error(), ErrRetryCanceled.Error())
	require.Contains(t, err.Error(), "SQLSTATE 40001")
}

// TestExecuteSQLTransactionWithRetryBudget tests that a purely time based retry
// budget keeps retrying past any fixed attempt count, and still terminates.
func TestExecuteSQLTransactionWithRetryBudget(t *testing.T) {
	t.Parallel()

	const budget = 500 * time.Millisecond

	h := &retryHarness{bodyErr: serializationErr()}

	start := time.Now()
	err := h.run(t.Context(), RetryConfig{MaxElapsed: budget})
	elapsed := time.Since(start)

	require.ErrorIs(t, err, ErrRetriesExceeded)
	require.True(t, IsInternalDBError(err))

	// We should have spent at least the budget retrying, and we should not
	// have overshot it by more than a single capped backoff.
	require.GreaterOrEqual(t, elapsed, budget)
	require.Less(t, elapsed, budget+2*DefaultMaxRetryDelay)

	// More than one attempt must have been made, otherwise the budget
	// wasn't actually driving the loop.
	require.Greater(t, h.attempts, 1)
}

// TestExecuteSQLTransactionWithRetryQuit tests that closing the quit channel
// aborts the retry loop immediately, even though the retry budget is nowhere
// near used up. This is what keeps a generous time budget from holding up
// shutdown.
func TestExecuteSQLTransactionWithRetryQuit(t *testing.T) {
	t.Parallel()

	quit := make(chan struct{})
	close(quit)

	h := &retryHarness{bodyErr: serializationErr()}

	start := time.Now()
	err := h.run(t.Context(), RetryConfig{
		MaxElapsed: time.Hour,
		Quit:       quit,
	})
	elapsed := time.Since(start)

	// Exactly one attempt is made, and we don't wait out a single backoff.
	require.Equal(t, 1, h.attempts)
	require.Less(t, elapsed, time.Second)

	require.ErrorIs(t, err, ErrRetryCanceled)
	require.True(t, IsInternalDBError(err))
}

// TestExecuteSQLTransactionWithRetryCompat tests that the backwards compatible
// entry point still bounds the loop by the passed attempt count.
func TestExecuteSQLTransactionWithRetryCompat(t *testing.T) {
	t.Parallel()

	h := &retryHarness{bodyErr: serializationErr()}

	makeTx := func() (Tx, error) {
		return &mockTx{}, nil
	}
	txBody := func(Tx) error {
		h.attempts++

		return h.bodyErr
	}
	rollbackTx := func(Tx) error {
		return nil
	}

	err := ExecuteSQLTransactionWithRetry(
		t.Context(), makeTx, rollbackTx, txBody,
		func(int, time.Duration) {}, 2,
	)
	require.Equal(t, 2, h.attempts)
	require.ErrorIs(t, err, ErrRetriesExceeded)
}

// mockBatchedQuerier is a minimal BatchedQuerier whose BeginTx fails with a
// configured error while counting attempts.
type mockBatchedQuerier struct {
	sqlc.Querier

	attempts int
	beginErr error
}

// BeginTx records an attempt and returns the configured error.
func (m *mockBatchedQuerier) BeginTx(_ context.Context,
	_ TxOptions) (*sql.Tx, error) {

	m.attempts++

	return nil, m.beginErr
}

// TestTransactionExecutorWithTxRetryBudget verifies that WithTxRetryBudget
// lifts the default attempt cap when WithTxRetries is not explicitly supplied,
// while honoring both budgets when both options are provided.
func TestTransactionExecutorWithTxRetryBudget(t *testing.T) {
	t.Parallel()

	createQuery := func(_ *sql.Tx) struct{} {
		return struct{}{}
	}

	t.Run("default options preserve attempt cap", func(t *testing.T) {
		t.Parallel()

		exec := NewTransactionExecutor(
			&mockBatchedQuerier{}, createQuery,
		)
		require.Equal(t, RetryConfig{
			MaxRetries: DefaultNumTxRetries,
			MaxElapsed: 0,
		}, exec.opts.retryConfig())
	})

	t.Run("budget alone clears default retry cap", func(t *testing.T) {
		t.Parallel()

		const budget = 300 * time.Millisecond

		db := &mockBatchedQuerier{beginErr: serializationErr()}
		exec := NewTransactionExecutor(
			db, createQuery, WithTxRetryBudget(budget),
		)

		require.Equal(t, RetryConfig{
			MaxRetries: 0,
			MaxElapsed: budget,
		}, exec.opts.retryConfig())

		start := time.Now()
		err := exec.ExecTx(
			t.Context(), WriteTxOpt(),
			func(struct{}) error { return nil }, func() {},
		)
		elapsed := time.Since(start)

		require.ErrorIs(t, err, ErrRetriesExceeded)
		require.True(t, IsSerializationError(err))
		require.Greater(t, db.attempts, 1)
		require.GreaterOrEqual(t, elapsed, budget)
		require.Less(t, elapsed, budget+2*DefaultMaxRetryDelay)
	})

	t.Run("budget and explicit retries both apply", func(t *testing.T) {
		t.Parallel()

		// Test both option orders so the behavior does not depend on
		// which option is passed first.
		orders := [][]TxExecutorOption{
			{
				WithTxRetryBudget(time.Minute),
				WithTxRetries(2),
			},
			{
				WithTxRetries(2),
				WithTxRetryBudget(time.Minute),
			},
		}

		for _, opts := range orders {
			db := &mockBatchedQuerier{beginErr: serializationErr()}
			exec := NewTransactionExecutor(db, createQuery, opts...)

			require.Equal(t, RetryConfig{
				MaxRetries: 2,
				MaxElapsed: time.Minute,
			}, exec.opts.retryConfig())

			err := exec.ExecTx(
				t.Context(), WriteTxOpt(),
				func(struct{}) error { return nil }, func() {},
			)

			require.ErrorIs(t, err, ErrRetriesExceeded)
			require.Equal(t, 2, db.attempts)
		}
	})
}
