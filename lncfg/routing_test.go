package lncfg

import (
	"math"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBlindedPathMultiplierValidate asserts that the blinded path policy
// multiplier config values are rejected at startup when they are out of range,
// NaN or infinite, and accepted when they are valid.
func TestBlindedPathMultiplierValidate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		inc  float64
		dec  float64
		err  string
	}{
		{
			name: "valid multipliers",
			inc:  1.1,
			dec:  0.9,
		},
		{
			name: "increase multiplier too small",
			inc:  0.5,
			dec:  0.9,
			err:  "increase",
		},
		{
			name: "increase multiplier NaN",
			inc:  math.NaN(),
			dec:  0.9,
			err:  "increase",
		},
		{
			name: "increase multiplier infinity",
			inc:  math.Inf(1),
			dec:  0.9,
			err:  "increase",
		},
		{
			name: "decrease multiplier negative",
			inc:  1.1,
			dec:  -0.1,
			err:  "decrease",
		},
		{
			name: "decrease multiplier NaN",
			inc:  1.1,
			dec:  math.NaN(),
			err:  "decrease",
		},
		{
			name: "decrease multiplier infinity",
			inc:  1.1,
			dec:  math.Inf(1),
			err:  "decrease",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cfg := &Routing{
				BlindedPaths: BlindedPaths{
					MinNumRealHops:           1,
					NumHops:                  2,
					MaxNumPaths:              3,
					PolicyIncreaseMultiplier: test.inc,
					PolicyDecreaseMultiplier: test.dec,
				},
			}

			err := cfg.Validate()
			if test.err == "" {
				require.NoError(t, err)

				return
			}

			require.ErrorContains(t, err, test.err)
		})
	}
}
