package input_test

import (
	"testing"

	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/stretchr/testify/require"
)

// TestRevokedHtlcWitnessSizeUpperBounds verifies that the revoke witness
// bounds cover the script form used by WitnessGenerator for both HTLC
// directions and channel types.
func TestRevokedHtlcWitnessSizeUpperBounds(t *testing.T) {
	testCases := []struct {
		name          string
		witnessType   input.WitnessType
		witnessScript func(*testing.T, bool) []byte
	}{
		{
			name:        "offered",
			witnessType: input.HtlcOfferedRevoke,
			witnessScript: func(t *testing.T,
				confirmed bool) []byte {

				witScript, err := input.ReceiverHTLCScript(
					testCLTVExpiry, testPubkey, testPubkey,
					testPubkey, testHash160, confirmed,
				)
				require.NoError(t, err)

				return witScript
			},
		},
		{
			name:        "accepted",
			witnessType: input.HtlcAcceptedRevoke,
			witnessScript: func(t *testing.T,
				confirmed bool) []byte {

				witScript, err := input.SenderHTLCScript(
					testPubkey, testPubkey, testPubkey,
					testHash160, confirmed,
				)
				require.NoError(t, err)

				return witScript
			},
		},
	}

	for _, testCase := range testCases {
		for _, confirmed := range []bool{false, true} {
			name := testCase.name + "/legacy"
			if confirmed {
				name = testCase.name + "/anchors"
			}

			t.Run(name, func(t *testing.T) {
				estimate, _, err :=
					testCase.witnessType.SizeUpperBound()
				require.NoError(t, err)

				signDesc := &input.SignDescriptor{
					WitnessScript: testCase.witnessScript(
						t, confirmed,
					),
					KeyDesc: keychain.KeyDescriptor{
						PubKey: testPubkey,
					},
					DoubleTweak: testPrivkey,
				}
				witness := testCase.witnessType
				generator := witness.WitnessGenerator(
					&dummySigner{}, signDesc,
				)
				script, err := generator(testTx, nil, 0)
				require.NoError(t, err)

				actual := script.Witness.SerializeSize()
				require.GreaterOrEqual(t, int(estimate), actual)
			})
		}
	}
}

// TestRevokedCommitWitnessSizeUpperBounds verifies that SizeUpperBound covers
// both standard and script-enforced lease witness scripts for CommitmentRevoke
// and HtlcSecondLevelRevoke outputs.
func TestRevokedCommitWitnessSizeUpperBounds(t *testing.T) {
	t.Parallel()

	// Arrange worst-case standard and script-enforced lease to-self
	// scripts using maximum-width CSV and CLTV script numbers.
	standardScript, err := input.CommitScriptToSelf(
		testCSVDelay, testPubkey, testPubkey,
	)
	require.NoError(t, err)

	leaseScript, err := input.LeaseCommitScriptToSelf(
		testPubkey, testPubkey, testCSVDelay, testCLTVExpiry,
	)
	require.NoError(t, err)

	testCases := []struct {
		name          string
		witnessType   input.WitnessType
		witnessScript []byte
	}{
		{
			name:          "commitment_revoke/standard",
			witnessType:   input.CommitmentRevoke,
			witnessScript: standardScript,
		},
		{
			name:          "commitment_revoke/lease",
			witnessType:   input.CommitmentRevoke,
			witnessScript: leaseScript,
		},
		{
			name:          "htlc_second_level_revoke/standard",
			witnessType:   input.HtlcSecondLevelRevoke,
			witnessScript: standardScript,
		},
		{
			name:          "htlc_second_level_revoke/lease",
			witnessType:   input.HtlcSecondLevelRevoke,
			witnessScript: leaseScript,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Query the static upper bound and generate a signed
			// revocation witness for the target script.
			estimate, isNestedP2SH, err :=
				tc.witnessType.SizeUpperBound()
			require.NoError(t, err)
			require.False(t, isNestedP2SH)

			signDesc := &input.SignDescriptor{
				WitnessScript: tc.witnessScript,
				KeyDesc: keychain.KeyDescriptor{
					PubKey: testPubkey,
				},
				DoubleTweak: testPrivkey,
			}
			generator := tc.witnessType.WitnessGenerator(
				&dummySigner{}, signDesc,
			)
			script, err := generator(testTx, nil, 0)
			require.NoError(t, err)

			// Assert the static bound covers the serialized
			// revocation witness so sweeper fee sizing never
			// underestimates lease revocation weights.
			actual := script.Witness.SerializeSize()
			require.GreaterOrEqual(t, int(estimate), actual)
		})
	}
}
