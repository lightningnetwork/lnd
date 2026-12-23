package invoices

import (
	"testing"

	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/stretchr/testify/require"
)

// TestReleasedPreimage checks that no preimage leaves the registry for an HTLC
// that the row doesn't release.
func TestReleasedPreimage(t *testing.T) {
	t.Parallel()

	key := CircuitKey{HtlcID: 1}
	root, child := lntypes.Preimage{1}, lntypes.Preimage{2}
	part := &InvoiceHtlcAMPData{Preimage: &child}

	tests := []struct {
		name  string
		root  *lntypes.Preimage
		state HtlcState
		amp   *InvoiceHtlcAMPData
		want  *lntypes.Preimage
	}{
		{"released", &root, HtlcStatePendingSettle, nil, &root},
		{"settled", &root, HtlcStateSettled, nil, &root},
		{"held", &root, HtlcStateAccepted, nil, nil},
		{"failed", &root, HtlcStateCanceled, nil, nil},
		{"unknown", nil, HtlcStateSettled, nil, nil},
		{"part", &root, HtlcStateSettled, part, &child},
		{"held part", &root, HtlcStateAccepted, part, nil},
		{"unknown part", &root, HtlcStateSettled,
			&InvoiceHtlcAMPData{}, nil},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			invoice := &Invoice{
				Terms: ContractTerm{PaymentPreimage: test.root},
				Htlcs: map[CircuitKey]*InvoiceHTLC{
					key: {State: test.state, AMP: test.amp},
				},
			}
			preimage, err := releasedPreimage(invoice, key)
			if test.want == nil {
				require.Error(t, err)
				require.Zero(t, preimage)

				return
			}
			require.NoError(t, err)
			require.Equal(t, *test.want, preimage)

			_, err = releasedPreimage(invoice, CircuitKey{})
			require.Error(t, err)
		})
	}
}
