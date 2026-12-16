package commands

import (
	"encoding/hex"
	"flag"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lightningnetwork/lnd/macaroons"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"
	"google.golang.org/grpc/peer"
	macaroon "gopkg.in/macaroon.v2"
)

// newMacaroonTestApp creates a minimal cli.App wired with the macaroon CLI
// commands for offline flag and execution testing.
func newMacaroonTestApp() *cli.App {
	app := cli.NewApp()
	app.Writer = io.Discard
	app.ErrWriter = io.Discard
	app.Commands = []cli.Command{
		bakeMacaroonCommand,
		constrainMacaroonCommand,
	}

	return app
}

// newMacaroonConstraintContext constructs a cli.Context with macaroon
// constraint flags parsed from args.
func newMacaroonConstraintContext(t *testing.T, args []string) *cli.Context {
	flagSet := flag.NewFlagSet("macaroon", flag.ContinueOnError)
	flagSet.SetOutput(io.Discard)

	flags := []cli.Flag{
		macTimeoutFlag,
		macIPAddressFlag,
		macIPRangeFlag,
		macCustomCaveatNameFlag,
		macCustomCaveatConditionFlag,
	}
	for _, f := range flags {
		f.Apply(flagSet)
	}
	require.NoError(t, flagSet.Parse(args))

	return cli.NewContext(newMacaroonTestApp(), flagSet, nil)
}

// readMacaroonFile unmarshals a binary macaroon from path.
func readMacaroonFile(t *testing.T, path string) *macaroon.Macaroon {
	raw, err := os.ReadFile(path)
	require.NoError(t, err)

	mac := &macaroon.Macaroon{}
	require.NoError(t, mac.UnmarshalBinary(raw))

	return mac
}

// caveatStrings extracts all first-party caveat condition strings from mac.
func caveatStrings(mac *macaroon.Macaroon) []string {
	caveats := mac.Caveats()
	out := make([]string, 0, len(caveats))
	for _, c := range caveats {
		out = append(out, string(c.Id))
	}

	return out
}

// TestBakeAndConstrainMacaroonIPRange tests that both bakemacaroon and
// constrainmacaroon expose the --ip_range flag and produce valid iprange
// caveats enforced by IPRangeLockChecker.
func TestBakeAndConstrainMacaroonIPRange(t *testing.T) {
	t.Parallel()

	tmpDir := t.TempDir()
	rootKey := make([]byte, 32)
	for i := range rootKey {
		rootKey[i] = byte(i + 1)
	}
	rootKeyHex := hex.EncodeToString(rootKey)

	bakedPath := filepath.Join(tmpDir, "baked.macaroon")
	constrainedPath := filepath.Join(tmpDir, "constrained.macaroon")
	ipv6Path := filepath.Join(tmpDir, "ipv6.macaroon")

	// Baking with --ip_range using a non-canonical CIDR should canonicalize
	// the network prefix into an iprange caveat.
	app := newMacaroonTestApp()
	err := app.Run([]string{
		"lncli", "bakemacaroon",
		"--root_key", rootKeyHex,
		"--ip_range", "10.0.0.42/24",
		"--save_to", bakedPath,
		"info:read",
	})
	require.NoError(t, err)

	bakedMac := readMacaroonFile(t, bakedPath)
	bakedCaveats := caveatStrings(bakedMac)
	require.Equal(t, []string{"iprange 10.0.0.0/24"}, bakedCaveats)

	// Verify the generated iprange caveat works with IPRangeLockChecker.
	condName, checkFunc := macaroons.IPRangeLockChecker()
	require.Equal(t, macaroons.CondIPRange, condName)
	caveatArg := strings.TrimPrefix(bakedCaveats[0], condName+" ")

	inRangeAddr, err := net.ResolveTCPAddr("tcp", "10.0.0.99:10009")
	require.NoError(t, err)
	inRangeCtx := peer.NewContext(
		t.Context(), &peer.Peer{Addr: inRangeAddr},
	)
	require.NoError(t, checkFunc(inRangeCtx, condName, caveatArg))

	outRangeAddr, err := net.ResolveTCPAddr("tcp", "192.168.1.5:10009")
	require.NoError(t, err)
	outRangeCtx := peer.NewContext(
		t.Context(), &peer.Peer{Addr: outRangeAddr},
	)
	require.ErrorContains(
		t, checkFunc(outRangeCtx, condName, caveatArg),
		"different IP range",
	)

	// Constraining an existing macaroon with both --ip_address and
	// --ip_range should preserve existing caveats and append both.
	err = app.Run([]string{
		"lncli", "constrainmacaroon",
		"--ip_address", "127.0.0.1",
		"--ip_range", "192.168.1.0/24",
		bakedPath,
		constrainedPath,
	})
	require.NoError(t, err)

	constrainedMac := readMacaroonFile(t, constrainedPath)
	require.Equal(t, []string{
		"iprange 10.0.0.0/24",
		"ipaddr 127.0.0.1",
		"iprange 192.168.1.0/24",
	}, caveatStrings(constrainedMac))

	// Constraining with an IPv6 CIDR should succeed too.
	err = app.Run([]string{
		"lncli", "constrainmacaroon",
		"--ip_range", "2001:db8::1/32",
		bakedPath,
		ipv6Path,
	})
	require.NoError(t, err)

	ipv6Mac := readMacaroonFile(t, ipv6Path)
	require.Equal(t, []string{
		"iprange 10.0.0.0/24",
		"iprange 2001:db8::/32",
	}, caveatStrings(ipv6Mac))

	// Invalid CIDR values must be rejected on constrainmacaroon.
	err = app.Run([]string{
		"lncli", "constrainmacaroon",
		"--ip_range", "10.0.0.0/99",
		bakedPath,
		filepath.Join(tmpDir, "err.macaroon"),
	})
	require.ErrorContains(t, err, "unable to parse ip_range")
}

// TestApplyMacaroonConstraintsIPRange verifies applyMacaroonConstraints calls
// IPRangeLockConstraint (not IPLockConstraint) for valid and invalid CIDRs.
func TestApplyMacaroonConstraintsIPRange(t *testing.T) {
	t.Parallel()

	baseMac, err := macaroon.New(
		[]byte("root"), []byte("id"), "lnd", macaroon.LatestVersion,
	)
	require.NoError(t, err)

	testCases := []struct {
		name            string
		args            []string
		expectedCaveats []string
		errSubstr       string
	}{
		{
			name: "valid IPv4 CIDR",
			args: []string{"--ip_range", "10.0.0.0/24"},
			expectedCaveats: []string{
				"iprange 10.0.0.0/24",
			},
		},
		{
			name: "valid IPv6 CIDR",
			args: []string{"--ip_range", "fd00::/8"},
			expectedCaveats: []string{
				"iprange fd00::/8",
			},
		},
		{
			name:      "empty ip_range",
			args:      []string{"--ip_range", ""},
			errSubstr: "unable to parse ip_range",
		},
		{
			name:      "invalid CIDR",
			args:      []string{"--ip_range", "10.0.0.1"},
			errSubstr: "unable to parse ip_range",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ctx := newMacaroonConstraintContext(t, tc.args)
			outMac, err := applyMacaroonConstraints(ctx, baseMac)
			if tc.errSubstr != "" {
				require.ErrorContains(t, err, tc.errSubstr)
				require.Nil(t, outMac)

				return
			}

			require.NoError(t, err)
			require.Equal(
				t, tc.expectedCaveats, caveatStrings(outMac),
			)
		})
	}
}
