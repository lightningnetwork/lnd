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
			witnessScript: func(t *testing.T, confirmed bool) []byte {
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
			witnessScript: func(t *testing.T, confirmed bool) []byte {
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
		testCase := testCase
		for _, confirmed := range []bool{false, true} {
			confirmed := confirmed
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
				generator := testCase.witnessType.WitnessGenerator(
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
