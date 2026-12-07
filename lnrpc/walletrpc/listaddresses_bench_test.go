//go:build walletrpc

package walletrpc

import (
	"crypto/sha256"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
)

// BenchmarkListAddressesRPC measures WalletKit address listing over loopback
// gRPC with the same request and receipt on each wallet fixture.
func BenchmarkListAddressesRPC(b *testing.B) {
	fixtureDir := os.Getenv("BTCWALLET_BENCH_FIXTURE_DIR")
	if fixtureDir == "" {
		b.Skip("run with the btcwallet benchmark fixture directory")
	}

	cases := []struct {
		name string
		rows int
	}{
		{
			name: "small-node",
			rows: 203,
		},
		{
			name: "medium-node",
			rows: 2030,
		},
		{
			name: "large-node",
			rows: 20300,
		},
	}
	for _, tc := range cases {
		// Each runner invocation selects one leaf and supplies its
		// matching fixture or DSN.
		//
		// TODO(yy): drop the "kvdb" entry once kvdb is deprecated.
		for _, backend := range []string{"kvdb", "sqlite", "postgres"} {
			b.Run(tc.name+"/"+backend, func(b *testing.B) {
				client := openWalletListRPC(
					b, fixtureDir, tc.name, backend,
				)
				request := &ListAddressesRequest{}

				// Warm the connection and store, then record
				// the visible rows for the backend comparison.
				res, err := client.ListAddresses(
					b.Context(), request,
				)
				require.NoError(b, err)
				count, balance, digest := addressListDigest(res)
				require.Equal(b, tc.rows, count)
				b.Logf(
					"rows=%d balance_sat=%d sha256=%x",
					count, balance, digest,
				)

				// Time the RPC client, handler, and serialized
				// reply together, including on-chain balances.
				b.ReportAllocs()
				for b.Loop() {
					res, err = client.ListAddresses(
						b.Context(), request,
					)
					require.NoError(b, err)
				}

				// Check that the last timed reply describes
				// the same wallet contents as the warm reply.
				gotCount, gotBalance, gotDigest :=
					addressListDigest(res)
				require.Equal(b, count, gotCount)
				require.Equal(b, balance, gotBalance)
				require.Equal(b, digest, gotDigest)
			})
		}
	}
}

// addressListDigest fingerprints the visible response without relying on
// the order in which the stores return individual address rows.
func addressListDigest(response *ListAddressesResponse) (
	int, int64, [32]byte) {

	var rows []string
	var total int64
	for _, account := range response.AccountWithAddresses {
		for _, row := range account.Addresses {
			total += row.Balance
			rows = append(rows, fmt.Sprintf(
				"%s %d", row.Address, row.Balance,
			))
		}
	}

	slices.Sort(rows)

	return len(rows), total, sha256.Sum256([]byte(strings.Join(rows, "\n")))
}

// openWalletListRPC wraps the selected wallet in the same loopback RPC
// server and client on both revisions.
func openWalletListRPC(b *testing.B,
	fixtureDir, workload, backend string) WalletKitClient {

	b.Helper()

	params := &chaincfg.RegressionNetParams
	wallet := openListAddressesWallet(b, fixtureDir, workload, backend)
	kit, _, err := New(&Config{
		Wallet:              wallet,
		ChainParams:         params,
		CoinSelectionLocker: &lnwallet.LightningWallet{},
	})
	require.NoError(b, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(b, err)
	server := grpc.NewServer()
	RegisterWalletKitServer(server, kit)

	// Shutdown joins the serving goroutine before closing the wallet.
	served := make(chan error, 1)
	go func() { served <- server.Serve(listener) }()
	b.Cleanup(func() {
		server.Stop()
		require.NoError(b, <-served)
	})

	connection, err := grpc.NewClient(
		listener.Addr().String(),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, connection.Close()) })

	return NewWalletKitClient(connection)
}

// copyListAddressesFixture gives each wallet a private writable copy of its
// closed file snapshot.
func copyListAddressesFixture(b *testing.B, fixture, name string) string {
	b.Helper()

	data, err := os.ReadFile(fixture)
	require.NoError(b, err)

	path := filepath.Join(b.TempDir(), name)
	require.NoError(b, os.WriteFile(path, data, 0o600))

	return path
}
