package invoices

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestRetryDelay checks that the delay between two tries of a failed htlc
// release doubles from htlcReleaseRetryMin and stays at htlcReleaseRetryMax.
func TestRetryDelay(t *testing.T) {
	t.Parallel()

	require.Equal(t, time.Second, retryDelay(1))
	require.Equal(t, 2*time.Second, retryDelay(2))
	require.Equal(t, 32*time.Second, retryDelay(6))
	require.Equal(t, htlcReleaseRetryMax, retryDelay(7))
	require.Equal(t, htlcReleaseRetryMax, retryDelay(1000))
}

// TestRetryRelease checks that a release is tried again after a store
// error, but not when the invoice does not hold the htlc.
func TestRetryRelease(t *testing.T) {
	t.Parallel()

	require.True(t, retryRelease(errors.New("store unavailable")))

	notOnInvoice := fmt.Errorf("%w: htlc", errHtlcNotOnInvoice)
	require.False(t, retryRelease(notOnInvoice))
}
