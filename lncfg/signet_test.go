package lncfg_test

import (
	"bytes"
	"encoding/binary"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/stretchr/testify/require"
)

// TestSignetChallengeDigestSuccess verifies that SignetChallengeDigest returns
// the DoubleSHA256 length-prefixed digest matching CustomSignetParams network
// magic for both the 71-byte default challenge and a custom challenge >= 253
// bytes.
func TestSignetChallengeDigestSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Compute reference digests for both standard 71-byte and
	// 260-byte custom Signet challenges using single-byte length prefixes.
	defaultChallenge := chaincfg.DefaultSignetChallenge
	customChallenge := bytes.Repeat([]byte{0x51}, 260)

	expectedDigest := func(challenge []byte) []byte {
		payload := append([]byte{byte(len(challenge))}, challenge...)
		return chainhash.DoubleHashB(payload)
	}

	testCases := []struct {
		name      string
		challenge []byte
		expDigest []byte
	}{
		{
			name:      "default 71-byte signet challenge",
			challenge: defaultChallenge,
			expDigest: expectedDigest(defaultChallenge),
		},
		{
			name:      "custom 260-byte signet challenge",
			challenge: customChallenge,
			expDigest: expectedDigest(customChallenge),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Derive custom Signet parameters from test
			// challenge to compare the little-endian magic prefix.
			params := chaincfg.CustomSignetParams(tc.challenge, nil)

			// Act: Compute the normalized Signet challenge digest
			// for the test case challenge.
			digest := lncfg.SignetChallengeDigest(tc.challenge)

			// Assert: Verify 32-byte digest length, exact bytes,
			// and matching little-endian Signet network prefix.
			require.Len(t, digest, chainhash.HashSize)
			require.Equal(t, tc.expDigest, digest)
			require.Equal(
				t, uint32(params.Net),
				binary.LittleEndian.Uint32(digest[:4]),
			)
		})
	}
}
