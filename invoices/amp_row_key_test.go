package invoices_test

import (
	"encoding/hex"
	"testing"

	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/stretchr/testify/require"
)

// TestAMPRowKeyKnownAnswer pins the derivation of the row key of a
// spontaneous AMP invoice, since rows in existing databases are stored under
// it: SHA256("lnd/invoices/amp-row-key" || payAddr).
func TestAMPRowKeyKnownAnswer(t *testing.T) {
	t.Parallel()

	var counting [32]byte
	for i := range counting {
		counting[i] = byte(i + 1)
	}

	tests := []struct {
		name    string
		payAddr [32]byte
		want    string
	}{
		{
			name: "zero address",
			want: "24ae818644791acb321ab0311d759abb" +
				"acfc0bcb98803f3a9f6592c8b2c59046",
		},
		{
			name:    "counting address",
			payAddr: counting,
			want: "e2340a9be0b3a405532b533b81d25050" +
				"35d3035edbcd424f0facd204881b67d0",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			key := invpkg.AMPRowKey(tc.payAddr)
			require.Equal(t, tc.want, hex.EncodeToString(key[:]))
		})
	}

	// Different addresses give different keys.
	require.NotEqual(
		t, invpkg.AMPRowKey([32]byte{}), invpkg.AMPRowKey(counting),
	)
}
