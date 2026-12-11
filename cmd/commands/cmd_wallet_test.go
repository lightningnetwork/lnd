//go:build walletrpc
// +build walletrpc

package commands

import (
	"flag"
	"io"
	"testing"

	"github.com/lightningnetwork/lnd"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lnwallet/chanfunding"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"
)

// TestParseReleaseOutputRequestSuccess verifies that parseReleaseOutputRequest
// accepts both positional and flag-based outpoints with optional custom lock
// IDs.
func TestParseReleaseOutputRequestSuccess(t *testing.T) {
	t.Parallel()

	// Arrange: Build a valid outpoint string and decode its proto
	// representation alongside a custom 32-byte lock ID for table cases.
	outpointStr := "010101010101010101010101010101010101010101010101" +
		"0101010101010101:1"
	expectedOutpoint, err := lnd.NewProtoOutPoint(outpointStr)
	require.NoError(t, err)

	customLockIDHex := "abcdef0123456789"
	customLockID := []byte{
		0xab, 0xcd, 0xef, 0x01, 0x23, 0x45, 0x67, 0x89,
	}

	tests := []struct {
		name string

		args []string

		expectedReq *walletrpc.ReleaseOutputRequest
	}{
		{
			name: "positional outpoint with default lock ID",
			args: []string{outpointStr},
			expectedReq: &walletrpc.ReleaseOutputRequest{
				Outpoint: expectedOutpoint,
				Id:       chanfunding.LndInternalLockID[:],
			},
		},
		{
			name: "outpoint flag with default lock ID",
			args: []string{"--outpoint", outpointStr},
			expectedReq: &walletrpc.ReleaseOutputRequest{
				Outpoint: expectedOutpoint,
				Id:       chanfunding.LndInternalLockID[:],
			},
		},
		{
			name: "positional outpoint with explicit lockid flag",
			args: []string{"--lockid", customLockIDHex, outpointStr},
			expectedReq: &walletrpc.ReleaseOutputRequest{
				Outpoint: expectedOutpoint,
				Id:       customLockID,
			},
		},
		{
			name: "outpoint flag with explicit lockid flag",
			args: []string{
				"--outpoint", outpointStr,
				"--lockid", customLockIDHex,
			},
			expectedReq: &walletrpc.ReleaseOutputRequest{
				Outpoint: expectedOutpoint,
				Id:       customLockID,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Parse the CLI arguments into a cli.Context
			// configured with releaseOutputCommand flags.
			ctx := newReleaseOutputContext(t, tc.args)

			// Act: Parse the CLI context into a ReleaseOutputRequest
			// to verify both flags and positional arguments work.
			req, err := parseReleaseOutputRequest(ctx)

			// Assert: Confirm parsing succeeded with the exact
			// expected outpoint and lock ID.
			require.NoError(t, err)
			require.Equal(t, tc.expectedReq, req)
		})
	}
}

// TestParseReleaseOutputRequestError verifies that parseReleaseOutputRequest
// rejects missing, conflicting, or malformed outpoint and lockid inputs.
func TestParseReleaseOutputRequestError(t *testing.T) {
	t.Parallel()

	// Arrange: Construct a valid outpoint string for conflict and extra
	// argument error cases.
	outpointStr := "010101010101010101010101010101010101010101010101" +
		"0101010101010101:0"

	tests := []struct {
		name string

		args []string

		errSubstr string
	}{
		{
			name:      "lockid without outpoint",
			args:      []string{"--lockid", "abcd"},
			errSubstr: "outpoint argument missing",
		},
		{
			name: "both outpoint flag and positional outpoint",
			args: []string{
				"--outpoint", outpointStr, outpointStr,
			},
			errSubstr: "cannot specify both --outpoint",
		},
		{
			name:      "extra positional arguments",
			args:      []string{outpointStr, outpointStr},
			errSubstr: "expected at most 1 positional argument",
		},
		{
			name:      "invalid outpoint format",
			args:      []string{"--outpoint", "not-an-outpoint"},
			errSubstr: "error parsing outpoint",
		},
		{
			name: "invalid hex lockid",
			args: []string{
				"--outpoint", outpointStr,
				"--lockid", "zzzz",
			},
			errSubstr: "error parsing lockid",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: Parse the invalid CLI argument combination
			// into a cli.Context for releaseOutputCommand.
			ctx := newReleaseOutputContext(t, tc.args)

			// Act: Parse the invalid CLI context to verify input
			// validation rejects malformed invocations.
			req, err := parseReleaseOutputRequest(ctx)

			// Assert: Confirm an informative error is returned and
			// no partial request struct is produced.
			require.ErrorContains(t, err, tc.errSubstr)
			require.Nil(t, req)
		})
	}
}

// newReleaseOutputContext parses args using the flags defined by
// releaseOutputCommand.
func newReleaseOutputContext(t *testing.T, args []string) *cli.Context {
	t.Helper()

	flagSet := flag.NewFlagSet("releaseoutput", flag.ContinueOnError)
	flagSet.SetOutput(io.Discard)
	for _, f := range releaseOutputCommand.Flags {
		f.Apply(flagSet)
	}
	require.NoError(t, flagSet.Parse(args))

	return cli.NewContext(cli.NewApp(), flagSet, nil)
}
