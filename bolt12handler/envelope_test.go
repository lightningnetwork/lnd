package bolt12handler

import (
	"bytes"
	"testing"

	"github.com/lightningnetwork/lnd/bolt12handler/envelope"
	"github.com/stretchr/testify/require"
)

// TestEnvelopeBinding verifies that a change of any envelope byte changes the
// binding.
func TestEnvelopeBinding(t *testing.T) {
	t.Parallel()

	encoded, err := envelope.Encode(&envelope.Data{
		CreatedAt: 1, Amount: 2, Quantity: 3,
	})
	require.NoError(t, err)

	binding := EnvelopeBinding(encoded)
	for i := range encoded {
		changed := bytes.Clone(encoded)
		changed[i] ^= 1
		require.NotEqual(t, binding, EnvelopeBinding(changed))
	}
}

// FuzzEnvelopeBinding checks that the binding is a deterministic function of
// the raw bytes: equal bytes bind equally, a one-bit flip binds differently,
// and Decode never panics on the same input.
func FuzzEnvelopeBinding(f *testing.F) {
	seed, err := envelope.Encode(&envelope.Data{
		CreatedAt: 1, Amount: 2, Quantity: 3,
	})
	require.NoError(f, err)
	f.Add(seed, uint(0))
	f.Add([]byte{}, uint(0))

	f.Fuzz(func(t *testing.T, in []byte, bit uint) {
		_, _ = envelope.Decode(in)

		b1 := EnvelopeBinding(in)
		require.Equal(t, b1, EnvelopeBinding(bytes.Clone(in)))
		if len(in) == 0 {
			return
		}

		flipped := bytes.Clone(in)
		flipped[(bit/8)%uint(len(in))] ^= 1 << (bit % 8)
		require.NotEqual(t, b1, EnvelopeBinding(flipped))
	})
}
