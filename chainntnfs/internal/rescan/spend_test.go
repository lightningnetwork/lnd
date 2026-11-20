package rescan

import (
	"encoding/hex"
	"testing"

	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/stretchr/testify/require"
)

// TestSpendStartHeight checks when the indexed creation height can replace the
// caller's height hint.
func TestSpendStartHeight(t *testing.T) {
	t.Parallel()

	watchedScript, err := hex.DecodeString("0014" +
		"7c9d0f5a5f4b1e8f2a2f0e39f9a1f2b3c4d5e6f7")
	require.NoError(t, err)

	// Use a second script for outputs outside the subscription.
	foreignScript, err := hex.DecodeString("0014" +
		"1111111111111111111111111111111111111111")
	require.NoError(t, err)

	indexedTx := func(scripts ...[]byte) *btcjson.TxRawResult {
		vouts := make([]btcjson.Vout, 0, len(scripts))
		for i, script := range scripts {
			vouts = append(vouts, btcjson.Vout{
				Value: 1,
				N:     uint32(i),
				ScriptPubKey: btcjson.ScriptPubKeyResult{
					Hex: hex.EncodeToString(script),
				},
			})
		}

		return &btcjson.TxRawResult{
			BlockHash: "00000000000000000001",
			Vout:      vouts,
		}
	}

	outpoint := &wire.OutPoint{
		Hash:  chainhash.Hash{1, 2, 3},
		Index: 0,
	}

	tests := []struct {
		name          string
		heightHint    uint32
		indexedHeight uint32
		rawTx         *btcjson.TxRawResult
		outpoint      *wire.OutPoint
		pkScript      []byte
		expected      uint32
	}{
		{
			// The optimization: a confirmed output that pays to
			// the watched script lets the rescan start at the
			// height the outpoint was created at.
			name:          "matching script lowers the hint",
			heightHint:    800_000,
			indexedHeight: 700_000,
			rawTx: indexedTx(
				foreignScript, watchedScript,
			),
			outpoint: &wire.OutPoint{
				Hash:  chainhash.Hash{1, 2, 3},
				Index: 1,
			},
			pkScript: watchedScript,
			expected: 700_000,
		},
		{
			// A matching output also lets the rescan skip blocks
			// before its creation.
			name:          "matching script raises the hint",
			heightHint:    600_000,
			indexedHeight: 700_000,
			rawTx:         indexedTx(watchedScript),
			outpoint:      outpoint,
			pkScript:      watchedScript,
			expected:      700_000,
		},
		{
			name:          "foreign script keeps the hint",
			heightHint:    800_000,
			indexedHeight: 100_000,
			rawTx:         indexedTx(foreignScript),
			outpoint:      outpoint,
			pkScript:      watchedScript,
			expected:      800_000,
		},
		{
			name:          "no index record keeps the hint",
			heightHint:    800_000,
			indexedHeight: 100_000,
			rawTx:         nil,
			outpoint:      outpoint,
			pkScript:      watchedScript,
			expected:      800_000,
		},
		{
			// A transaction with fewer outputs than the outpoint
			// index cannot be the output being watched.
			name:          "missing output keeps the hint",
			heightHint:    800_000,
			indexedHeight: 100_000,
			rawTx:         indexedTx(watchedScript),
			outpoint: &wire.OutPoint{
				Hash:  chainhash.Hash{1, 2, 3},
				Index: 7,
			},
			pkScript: watchedScript,
			expected: 800_000,
		},
		{
			name:          "no watched script keeps the hint",
			heightHint:    800_000,
			indexedHeight: 100_000,
			rawTx:         indexedTx(watchedScript),
			outpoint:      outpoint,
			pkScript:      nil,
			expected:      800_000,
		},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			require.Equal(
				t, test.expected,
				SpendStartHeight(
					test.heightHint, test.indexedHeight,
					test.rawTx, test.outpoint,
					test.pkScript,
				),
			)
		})
	}
}

// TestOutpointPaysToScriptUndecodable asserts that an output script the backend
// reports in a form we cannot decode is treated as a mismatch rather than as a
// match, so a malformed index answer cannot move the rescan either.
func TestOutpointPaysToScriptUndecodable(t *testing.T) {
	t.Parallel()

	watchedScript, err := hex.DecodeString("0014" +
		"7c9d0f5a5f4b1e8f2a2f0e39f9a1f2b3c4d5e6f7")
	require.NoError(t, err)

	rawTx := &btcjson.TxRawResult{
		Vout: []btcjson.Vout{{
			ScriptPubKey: btcjson.ScriptPubKeyResult{Hex: "zzzz"},
		}},
	}
	outpoint := &wire.OutPoint{Hash: chainhash.Hash{1}, Index: 0}

	require.False(t, outpointPaysToScript(rawTx, outpoint, watchedScript))
	require.Equal(
		t, uint32(800_000), SpendStartHeight(
			800_000, 100_000, rawTx, outpoint, watchedScript,
		),
	)
}
