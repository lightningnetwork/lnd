package funding

import (
	"testing"

	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestCommitmentTypeNegotiation tests all of the possible paths of a channel
// commitment type negotiation.
func TestCommitmentTypeNegotiation(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name              string
		channelFeatures   *lnwire.RawFeatureVector
		localFeatures     *lnwire.RawFeatureVector
		remoteFeatures    *lnwire.RawFeatureVector
		expectsCommitType lnwallet.CommitmentType
		expectsChanType   *lnwire.ChannelType
		zeroConf          bool
		scidAlias         bool
		expectsErr        error

		// allowStaticRemoteKey mirrors the dev config option that
		// lets integration tests open static remote key channels.
		allowStaticRemoteKey bool
	}{
		{
			name: "explicit type without remote negotiation bit",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			expectsCommitType: lnwallet.CommitmentTypeAnchorsZeroFeeHtlcTx,
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.StaticRemoteKeyRequired,
					lnwire.AnchorsZeroFeeHtlcTxRequired,
				),
			),
			expectsErr: nil,
		},
		{
			name: "explicit missing remote commitment feature",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
			),
			expectsErr: errUnsupportedChannelType,
		},
		{
			name: "explicit zero-conf script enforced",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.ZeroConfRequired,
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxRequired,
				lnwire.ScriptEnforcedLeaseRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.ZeroConfOptional,
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
				lnwire.ScriptEnforcedLeaseOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.ZeroConfOptional,
				lnwire.StaticRemoteKeyOptional,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
				lnwire.ScriptEnforcedLeaseOptional,
			),
			expectsCommitType: lnwallet.CommitmentTypeScriptEnforcedLease,
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.ZeroConfRequired,
					lnwire.StaticRemoteKeyRequired,
					lnwire.AnchorsZeroFeeHtlcTxRequired,
					lnwire.ScriptEnforcedLeaseRequired,
				),
			),
			zeroConf:   true,
			expectsErr: nil,
		},
		{
			name: "explicit zero-conf anchors",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.ZeroConfRequired,
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.ZeroConfOptional,
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.ZeroConfOptional,
				lnwire.StaticRemoteKeyOptional,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			expectsCommitType: lnwallet.CommitmentTypeAnchorsZeroFeeHtlcTx,
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.ZeroConfRequired,
					lnwire.StaticRemoteKeyRequired,
					lnwire.AnchorsZeroFeeHtlcTxRequired,
				),
			),
			zeroConf:   true,
			expectsErr: nil,
		},
		{
			name: "explicit scid-alias script enforced",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.ScidAliasRequired,
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxRequired,
				lnwire.ScriptEnforcedLeaseRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.ScidAliasOptional,
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
				lnwire.ScriptEnforcedLeaseOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.ScidAliasOptional,
				lnwire.StaticRemoteKeyOptional,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
				lnwire.ScriptEnforcedLeaseOptional,
			),
			expectsCommitType: lnwallet.CommitmentTypeScriptEnforcedLease,
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.ScidAliasRequired,
					lnwire.StaticRemoteKeyRequired,
					lnwire.AnchorsZeroFeeHtlcTxRequired,
					lnwire.ScriptEnforcedLeaseRequired,
				),
			),
			scidAlias:  true,
			expectsErr: nil,
		},
		{
			name: "explicit scid-alias anchors",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.ScidAliasRequired,
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.ScidAliasOptional,
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.ScidAliasOptional,
				lnwire.StaticRemoteKeyOptional,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			expectsCommitType: lnwallet.CommitmentTypeAnchorsZeroFeeHtlcTx,
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.ScidAliasRequired,
					lnwire.StaticRemoteKeyRequired,
					lnwire.AnchorsZeroFeeHtlcTxRequired,
				),
			),
			scidAlias:  true,
			expectsErr: nil,
		},
		{
			name: "explicit anchors",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			expectsCommitType: lnwallet.CommitmentTypeAnchorsZeroFeeHtlcTx,
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.StaticRemoteKeyRequired,
					lnwire.AnchorsZeroFeeHtlcTxRequired,
				),
			),
			expectsErr: nil,
		},
		{
			name: "explicit tweakless rejected",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			expectsErr: lnwire.ErrChanTypeDeprecated,
		},
		{
			name: "explicit tweakless allowed by dev config",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			allowStaticRemoteKey: true,
			expectsCommitType:    lnwallet.CommitmentTypeTweakless,
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.StaticRemoteKeyRequired,
				),
			),
			expectsErr: nil,
		},
		{
			// The dev config only permits an explicit request, so
			// a peer without static remote key support is still
			// refused.
			name: "explicit tweakless allowed but unsupported",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
			),
			remoteFeatures:       lnwire.NewRawFeatureVector(),
			allowStaticRemoteKey: true,
			expectsErr:           errUnsupportedChannelType,
		},
		{
			// An empty channel type asks for the legacy commitment
			// type, which we no longer open. Note that this used to
			// be accepted with no feature check at all.
			name:            "explicit legacy rejected",
			channelFeatures: lnwire.NewRawFeatureVector(),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			expectsErr: lnwire.ErrChanTypeDeprecated,
		},
		// No desired channel type is set, so we expect the default
		// selection to return the corresponding chan type feature bits,
		// which are then signaled on the wire.
		{
			name:            "default anchors",
			channelFeatures: nil,
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			expectsCommitType: lnwallet.CommitmentTypeAnchorsZeroFeeHtlcTx, //nolint:ll
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.StaticRemoteKeyRequired,
					lnwire.AnchorsZeroFeeHtlcTxRequired,
				),
			),
			expectsErr: nil,
		},
		{
			name:            "default tweakless rejected",
			channelFeatures: nil,
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyRequired,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
			),
			expectsErr: ErrNoAnchorSupport,
		},
		{
			// Without mutual anchor support there is no acceptable
			// fallback type. The test runs both peer orderings.
			name:            "default legacy rejected",
			channelFeatures: nil,
			localFeatures:   lnwire.NewRawFeatureVector(),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			expectsErr: ErrNoAnchorSupport,
		},

		// Test cases for final taproot channels with explicit
		// negotiation.
		{
			name: "explicit simple taproot final only",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsRequiredFinal,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsOptionalFinal,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsOptionalFinal,
			),
			expectsCommitType: lnwallet.CommitmentTypeSimpleTaprootFinal, //nolint:ll
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.SimpleTaprootChannelsRequiredFinal, //nolint:ll
				),
			),
			expectsErr: nil,
		},
		{
			name: "explicit simple taproot final with scid alias",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsRequiredFinal,
				lnwire.ScidAliasRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsOptionalFinal,
				lnwire.ScidAliasOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsOptionalFinal,
				lnwire.ScidAliasOptional,
			),
			expectsCommitType: lnwallet.CommitmentTypeSimpleTaprootFinal, //nolint:ll
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.SimpleTaprootChannelsRequiredFinal, //nolint:ll
					lnwire.ScidAliasRequired,
				),
			),
			scidAlias:  true,
			expectsErr: nil,
		},
		{
			name: "explicit simple taproot final with zero conf",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsRequiredFinal,
				lnwire.ZeroConfRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsOptionalFinal,
				lnwire.ZeroConfOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsOptionalFinal,
				lnwire.ZeroConfOptional,
			),
			expectsCommitType: lnwallet.CommitmentTypeSimpleTaprootFinal, //nolint:ll
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.SimpleTaprootChannelsRequiredFinal, //nolint:ll
					lnwire.ZeroConfRequired,
				),
			),
			zeroConf:   true,
			expectsErr: nil,
		},
		{
			name: "explicit simple taproot final with scid alias " +
				"and zero conf",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsRequiredFinal,
				lnwire.ScidAliasRequired,
				lnwire.ZeroConfRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsOptionalFinal,
				lnwire.ScidAliasOptional,
				lnwire.ZeroConfOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsOptionalFinal,
				lnwire.ScidAliasOptional,
				lnwire.ZeroConfOptional,
			),
			expectsCommitType: lnwallet.CommitmentTypeSimpleTaprootFinal, //nolint:ll
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.SimpleTaprootChannelsRequiredFinal, //nolint:ll
					lnwire.ScidAliasRequired,
					lnwire.ZeroConfRequired,
				),
			),
			scidAlias:  true,
			zeroConf:   true,
			expectsErr: nil,
		},
		{
			name: "explicit simple taproot final missing " +
				"remote support",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsRequiredFinal,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsOptionalFinal,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.SimpleTaprootChannelsOptionalStaging,
			),
			expectsErr: errUnsupportedChannelType,
		},

		// Test cases for channels with SHRINCS funding keys, which
		// need an explicit channel type and the feature bit on both
		// sides.
		{
			name: "explicit shrincs funding",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.ShrincsFundingChansRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.AnchorsZeroFeeHtlcTxOptional,
				lnwire.ShrincsFundingChansOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.AnchorsZeroFeeHtlcTxOptional,
				lnwire.ShrincsFundingChansOptional,
			),
			expectsCommitType: lnwallet.CommitmentTypeShrincs,
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.ShrincsFundingChansRequired,
				),
			),
			expectsErr: nil,
		},
		{
			name: "explicit shrincs funding missing remote " +
				"support",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.ShrincsFundingChansRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.AnchorsZeroFeeHtlcTxOptional,
				lnwire.ShrincsFundingChansOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			expectsErr: errUnsupportedChannelType,
		},
		{
			name: "explicit shrincs funding missing local " +
				"support",
			channelFeatures: lnwire.NewRawFeatureVector(
				lnwire.ShrincsFundingChansRequired,
			),
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.AnchorsZeroFeeHtlcTxOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.AnchorsZeroFeeHtlcTxOptional,
				lnwire.ShrincsFundingChansOptional,
			),
			expectsErr: errUnsupportedChannelType,
		},
		{
			// The channel type is never picked without an
			// explicit request, also when both sides support it.
			name: "shrincs funding is not the default",
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
				lnwire.SimpleTaprootChannelsOptionalFinal,
				lnwire.ShrincsFundingChansOptional,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
				lnwire.AnchorsZeroFeeHtlcTxOptional,
				lnwire.SimpleTaprootChannelsOptionalFinal,
				lnwire.ShrincsFundingChansOptional,
			),
			expectsCommitType: lnwallet.CommitmentTypeAnchorsZeroFeeHtlcTx, //nolint:ll
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.StaticRemoteKeyRequired,
					lnwire.AnchorsZeroFeeHtlcTxRequired,
				),
			),
			expectsErr: nil,
		},

		// Test cases for default negotiation ignoring taproot feature
		// bits. Taproot channels require an explicit channel type.
		{
			//nolint:ll
			name:            "default anchors preferred over taproot",
			channelFeatures: nil,
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.AnchorsZeroFeeHtlcTxOptional,
				lnwire.SimpleTaprootChannelsOptionalFinal,
				lnwire.SimpleTaprootChannelsOptionalStaging,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.AnchorsZeroFeeHtlcTxOptional,
				lnwire.SimpleTaprootChannelsOptionalFinal,
				lnwire.SimpleTaprootChannelsOptionalStaging,
			),
			expectsCommitType: lnwallet.CommitmentTypeAnchorsZeroFeeHtlcTx, //nolint:ll
			expectsChanType: (*lnwire.ChannelType)(
				lnwire.NewRawFeatureVector(
					lnwire.StaticRemoteKeyRequired,
					lnwire.AnchorsZeroFeeHtlcTxRequired,
				),
			),
			expectsErr: nil,
		},
		{
			//nolint:ll
			name:            "default ignores staging taproot without anchors",
			channelFeatures: nil,
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
				lnwire.SimpleTaprootChannelsOptionalFinal,
				lnwire.SimpleTaprootChannelsOptionalStaging,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
				lnwire.SimpleTaprootChannelsOptionalStaging,
			),
			expectsErr: ErrNoAnchorSupport,
		},
		{
			//nolint:ll
			name:            "default ignores final taproot without anchors",
			channelFeatures: nil,
			localFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
				lnwire.SimpleTaprootChannelsOptionalFinal,
			),
			remoteFeatures: lnwire.NewRawFeatureVector(
				lnwire.StaticRemoteKeyOptional,
				lnwire.SimpleTaprootChannelsOptionalFinal,
			),
			expectsErr: ErrNoAnchorSupport,
		},
	}

	for _, testCase := range testCases {
		ok := t.Run(testCase.name, func(t *testing.T) {
			localFeatures := lnwire.NewFeatureVector(
				testCase.localFeatures, lnwire.Features,
			)
			remoteFeatures := lnwire.NewFeatureVector(
				testCase.remoteFeatures, lnwire.Features,
			)

			var channelType *lnwire.ChannelType
			if testCase.channelFeatures != nil {
				channelType = new(lnwire.ChannelType)
				*channelType = lnwire.ChannelType(
					*testCase.channelFeatures,
				)
			}

			lChan, lCommit, err := negotiateCommitmentType(
				channelType, localFeatures, remoteFeatures,
				testCase.allowStaticRemoteKey,
			)

			var (
				localZc    bool
				localScid  bool
				remoteZc   bool
				remoteScid bool
			)

			if lChan != nil {
				localFv := lnwire.RawFeatureVector(*lChan)
				localZc = localFv.IsSet(
					lnwire.ZeroConfRequired,
				)
				localScid = localFv.IsSet(
					lnwire.ScidAliasRequired,
				)
			}

			require.Equal(t, testCase.zeroConf, localZc)
			require.Equal(t, testCase.scidAlias, localScid)
			require.Equal(t, testCase.expectsErr, err)

			rChan, rCommit, err := negotiateCommitmentType(
				channelType, remoteFeatures, localFeatures,
				testCase.allowStaticRemoteKey,
			)

			if rChan != nil {
				remoteFv := lnwire.RawFeatureVector(*rChan)
				remoteZc = remoteFv.IsSet(
					lnwire.ZeroConfRequired,
				)
				remoteScid = remoteFv.IsSet(
					lnwire.ScidAliasRequired,
				)
			}

			require.Equal(t, testCase.zeroConf, remoteZc)
			require.Equal(t, testCase.scidAlias, remoteScid)
			require.Equal(t, testCase.expectsErr, err)

			if testCase.expectsErr != nil {
				return
			}

			require.Equal(
				t, testCase.expectsCommitType, lCommit,
				testCase.name,
			)
			require.Equal(
				t, testCase.expectsCommitType, rCommit,
				testCase.name,
			)

			require.Equal(
				t, testCase.expectsChanType, lChan,
				testCase.name,
			)
			require.Equal(
				t, testCase.expectsChanType, rChan,
				testCase.name,
			)
		})
		if !ok {
			return
		}
	}
}
