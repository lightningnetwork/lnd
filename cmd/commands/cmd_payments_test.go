package commands

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestPaymentDisplayText checks that untrusted descriptions and route
// aliases cannot insert extra lines or terminal controls into lncli output.
func TestPaymentDisplayText(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		input string
		want  string
	}{
		{"コーヒー ☕", "コーヒー ☕"},
		{"cafe\u0301", "cafe\u0301"},
		{"a\n\rb", `"a\n\rb"`},
		{"a\x1bb", `"a\x1bb"`},
		{"a\u202eb", `"a\u202eb"`},
		{"a\u2028b", `"a\u2028b"`},
		{"👩\u200d💻", `"👩\u200d💻"`},
	} {
		require.Equal(t, tc.want, paymentDisplayText(tc.input))
	}
}
