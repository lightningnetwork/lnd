//go:build integration && walletstartupbench

package itest

import (
	"time"

	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntest"
	"github.com/stretchr/testify/require"
)

// init registers the timing case only in opt-in integration builds.
func init() {
	allTestCases = append(allTestCases, &lntest.TestCase{
		Name:     "wallet startup benchmark",
		TestFunc: testWalletStartupBenchmark,
	})
}

// testWalletStartupBenchmark measures a seeded node's process startup,
// unlock, and catch-up to a known chain tip with a ten-block backlog.
func testWalletStartupBenchmark(ht *lntest.HarnessTest) {
	const backlog = 10
	password := []byte("wallet-benchmark")

	// Arrange a funded wallet with a persisted tip. Mine the backlog
	// directly through the miner because the stopped node cannot sync.
	hn, _, _ := ht.NewNodeWithSeed("wallet-startup", nil, password, false)
	ht.FundCoins(100_000, hn)
	priorTip, priorHeight := ht.GetBestBlock()
	ht.WaitForBlockchainSyncTo(hn, *priorTip)
	require.NoError(ht, hn.Stop())
	ht.Miner().MineEmptyBlocks(backlog)
	targetTip, targetHeight := ht.GetBestBlock()
	require.EqualValues(ht, backlog, targetHeight-priorHeight)

	// Act by starting the same process and unlocking the existing wallet.
	// Use the normal harness clients so the sample includes RPC readiness.
	start := time.Now()
	require.NoError(ht, hn.StartWithNoAuth(ht.Context()))
	require.NoError(ht, hn.Unlock(&lnrpc.UnlockWalletRequest{
		WalletPassword: password,
	}))

	// Assert the daemon reports itself synced to the exact new tip. Take
	// the timestamp on that observation before harness cleanup begins.
	ht.WaitForBlockchainSyncTo(hn, *targetTip)
	elapsed := time.Since(start)
	ht.Logf(
		"start_to_synced_ns=%d duration=%s start_height=%d "+
			"target_height=%d gap=%d target_tip=%s",
		elapsed.Nanoseconds(), elapsed, priorHeight, targetHeight,
		backlog, targetTip,
	)
}
