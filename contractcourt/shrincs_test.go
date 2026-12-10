package contractcourt

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/require"
)

// TestCommitSweepResolverShrincsWitnessType checks that the resolver of a
// commitment output of a channel with SHRINCS funding keys picks the witness
// type of the output from its leaf script, also after the resolution went
// through the encoding it is stored with.
func TestCommitSweepResolverShrincsWitnessType(t *testing.T) {
	t.Parallel()

	const shrincsChanType = channeldb.SingleFunderTweaklessBit |
		channeldb.AnchorOutputsBit | channeldb.ZeroHtlcTxFeeBit |
		channeldb.ShrincsFundingBit

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	signer := input.NewMockSigner(
		[]*btcec.PrivateKey{priv}, &chaincfg.RegressionNetParams,
	)
	keyLoc := keychain.KeyLocator{Family: keychain.KeyFamilyShrincsCommit}
	ourKey, err := signer.ShrincsPubKey(
		keyLoc, input.ShrincsCommitTreeDepth,
	)
	require.NoError(t, err)
	theirKey := input.ShrincsPubKey{1}

	// A second signer has the same key as a recovered key, which only
	// signs statelessly.
	recoveredSigner := input.NewMockSigner(
		[]*btcec.PrivateKey{priv}, &chaincfg.RegressionNetParams,
	)
	recoveredSigner.SetShrincsKeyRecovered(keyLoc)

	const csvDelay = 144
	toLocal, err := input.NewShrincsLocalCommitScript(
		csvDelay, ourKey, theirKey, [32]byte{2},
	)
	require.NoError(t, err)
	toRemote, err := input.NewShrincsRemoteCommitScript(ourKey)
	require.NoError(t, err)

	tests := []struct {
		name          string
		script        *input.ShrincsCommitScript
		path          input.ScriptPath
		maturityDelay uint32
		signer        input.Signer
		witnessType   input.WitnessType
	}{{
		name:          "our commitment",
		script:        toLocal,
		path:          input.ScriptPathDelay,
		maturityDelay: csvDelay,
		witnessType:   input.ShrincsLocalCommitSpend,
	}, {
		name:          "their commitment",
		script:        toRemote,
		path:          input.ScriptPathSuccess,
		maturityDelay: 1,
		witnessType:   input.ShrincsRemoteCommitSpend,
	}, {
		// A delay of one block on our own commitment is still our
		// delayed output: the script decides, not the delay.
		name:          "our commitment with a delay of one",
		script:        toLocal,
		path:          input.ScriptPathDelay,
		maturityDelay: 1,
		witnessType:   input.ShrincsLocalCommitSpend,
	}, {
		// A key with stateful signatures left sweeps with the usual
		// witness type.
		name:          "their commitment, key of the wallet",
		script:        toRemote,
		path:          input.ScriptPathSuccess,
		maturityDelay: 1,
		signer:        signer,
		witnessType:   input.ShrincsRemoteCommitSpend,
	}, {
		// A recovered key signs statelessly, as after the restore of
		// a channel backup. The sweep must pay for that witness.
		name:          "their commitment, recovered key",
		script:        toRemote,
		path:          input.ScriptPathSuccess,
		maturityDelay: 1,
		signer:        recoveredSigner,
		witnessType:   input.ShrincsRemoteCommitSpendStateless,
	}, {
		name:          "our commitment, recovered key",
		script:        toLocal,
		path:          input.ScriptPathDelay,
		maturityDelay: csvDelay,
		signer:        recoveredSigner,
		witnessType:   input.ShrincsLocalCommitSpendStateless,
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			signDesc, err := input.ShrincsCommitSignDesc(
				test.script, test.path, keyLoc, 500_000,
			)
			require.NoError(t, err)

			resolution := &lnwallet.CommitOutputResolution{
				SelfOutPoint:       wire.OutPoint{Index: 2},
				SelfOutputSignDesc: *signDesc,
				MaturityDelay:      test.maturityDelay,
			}
			ctx := newCommitSweepResolverTestContext(
				t, resolution, 100,
			)
			ctx.resolver.chanType = shrincsChanType
			ctx.resolver.Signer = test.signer

			witnessType, err := ctx.resolver.decideWitnessType()
			require.NoError(t, err)
			require.Equal(t, test.witnessType, witnessType)

			// The resolver is stored, and read back after a
			// restart.
			var b bytes.Buffer
			require.NoError(t, ctx.resolver.Encode(&b))
			restored, err := newCommitSweepResolverFromReader(
				&b, ctx.resolver.contractResolverKit.
					ResolverConfig,
			)
			require.NoError(t, err)
			restored.chanType = shrincsChanType
			restored.Signer = test.signer
			require.Equal(
				t, signDesc.WitnessScript,
				restored.commitResolution.SelfOutputSignDesc.
					WitnessScript,
			)

			witnessType, err = restored.decideWitnessType()
			require.NoError(t, err)
			require.Equal(t, test.witnessType, witnessType)
		})
	}
}
