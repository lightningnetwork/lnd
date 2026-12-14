package lncfg_test

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/stretchr/testify/require"
)

// TestSignetChallengeDigestSuccess checks the entire digest against explicit
// CompactSize encodings and its network prefix against chaincfg.
func TestSignetChallengeDigestSuccess(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		challenge []byte
		prefix    []byte
	}{
		{
			name:      "default 71-byte signet challenge",
			challenge: chaincfg.DefaultSignetChallenge,
			prefix:    []byte{0x47},
		},
		{
			name:      "last single-byte length",
			challenge: bytes.Repeat([]byte{0x51}, 252),
			prefix:    []byte{0xfc},
		},
		{
			name:      "first three-byte length",
			challenge: bytes.Repeat([]byte{0x51}, 253),
			prefix:    []byte{0xfd, 0xfd, 0x00},
		},
		{
			name:      "custom 260-byte signet challenge",
			challenge: bytes.Repeat([]byte{0x51}, 260),
			prefix:    []byte{0xfd, 0x04, 0x01},
		},
		{
			name:      "first five-byte length",
			challenge: bytes.Repeat([]byte{0x51}, 65536),
			prefix:    []byte{0xfe, 0x00, 0x00, 0x01, 0x00},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			params := chaincfg.CustomSignetParams(tc.challenge, nil)
			payload := slices.Concat(tc.prefix, tc.challenge)
			expected := chainhash.DoubleHashB(payload)

			digest := lncfg.SignetChallengeDigest(tc.challenge)

			require.Len(t, digest, chainhash.HashSize)
			require.Equal(t, expected, digest)
			require.Equal(
				t, uint32(params.Net),
				binary.LittleEndian.Uint32(digest[:4]),
			)
		})
	}
}
