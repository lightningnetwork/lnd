package record

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

// FuzzDecodeBlindedRouteData must never panic. For an accepted input that
// re-encodes, a second decode+encode must reproduce the first encoding (the
// encoder is canonical: sorted, known records only).
func FuzzDecodeBlindedRouteData(f *testing.F) {
	pathID := bytes.Repeat([]byte{0xab}, 32)
	seeds := []*BlindedRouteData{
		NewFinalHopBlindedRouteData(
			&PaymentConstraints{MaxCltvExpiry: 800000,
				HtlcMinimumMsat: 1000},
			pathID, []byte{1, 2, 3},
		),
		NewFinalHopBlindedRouteData(nil, pathID, nil),
		{},
	}
	for _, s := range seeds {
		b, err := EncodeBlindedRouteData(s)
		require.NoError(f, err)
		f.Add(b)
	}
	f.Add([]byte{0x06, 0x01, 0xaa})
	f.Add([]byte{0x06, 0x00})

	f.Fuzz(func(t *testing.T, in []byte) {
		d, err := DecodeBlindedRouteData(bytes.NewReader(in))
		if err != nil {
			return
		}

		enc, err := EncodeBlindedRouteData(d)
		if err != nil {
			return
		}

		d2, err := DecodeBlindedRouteData(bytes.NewReader(enc))
		require.NoError(t, err)
		enc2, err := EncodeBlindedRouteData(d2)
		require.NoError(t, err)
		require.Equal(t, enc, enc2)
	})
}
