package lntest

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/integration/rpctest"
	"github.com/lightningnetwork/lnd/lntest/miner"
	"github.com/lightningnetwork/lnd/lntest/node"
	"github.com/lightningnetwork/lnd/lntest/wait"
	"github.com/stretchr/testify/require"
)

// SetupHarness creates a new HarnessTest with a series of setups such that the
// instance is ready for usage. The setups are,
// 1. create the directories to hold lnd files.
// 2. start a btcd miner.
// 3. start a chain backend(btcd, bitcoind, or neutrino).
// 4. connect the miner and the chain backend.
// 5. start the HarnessTest.
func SetupHarness(t *testing.T, binaryPath, dbBackendName string,
	nativeSQL bool, feeService WebFeeService) *HarnessTest {

	return SetupHarnessWithMinerConfig(
		t, binaryPath, dbBackendName, nativeSQL, feeService, nil,
	)
}

// SetupHarnessWithMinerConfig is identical to SetupHarness, but allows callers
// to supply a miner configuration. This can be used to select alternative miner
// backends (e.g. bitcoind) without relying on environment variables.
func SetupHarnessWithMinerConfig(t *testing.T, binaryPath,
	dbBackendName string, nativeSQL bool, feeService WebFeeService,
	minerCfg *miner.MinerConfig) *HarnessTest {

	t.Log("Setting up HarnessTest...")

	// Parse testing flags that influence our test execution.
	logDir := node.GetLogDir()
	require.NoError(t, os.MkdirAll(logDir, 0700), "create log dir failed")

	// Parse database backend
	dbBackend := prepareDBBackend(t, dbBackendName)

	// Create a new HarnessTest.
	ht := NewHarnessTest(t, binaryPath, feeService, dbBackend, nativeSQL)

	// Init the miner.
	t.Log("Prepare the miner and mine blocks to activate segwit...")
	miner := prepareMiner(ht.runCtx, ht.T, minerCfg)

	// Start a chain backend.
	chainBackend, cleanUp := prepareChainBackend(t, miner.P2PAddress())
	ht.stopChainBackend = cleanUp

	// Connect our chainBackend to our miner.
	t.Logf("Connecting the miner at %v with the chain backend...",
		miner.P2PAddress())

	// Give the chain backend some time to fully start up, re-trying if any
	// errors in connecting to the miner are encountered.
	err := wait.NoError(func() error {
		return chainBackend.ConnectMiner()
	}, DefaultTimeout)
	require.NoError(t, err, "connect miner")

	// A backend can connect while still downloading the prepared chain.
	// Finish that download before starting lnd nodes so initial history
	// cannot overflow live block-event buffers.
	tip, _ := miner.GetBestBlock()
	require.NotNil(t, tip, "miner best block")
	require.NoError(
		t, chainBackend.WaitForMinerTip(*tip),
		"sync chain backend to miner",
	)

	// Start the HarnessTest with the chainBackend and miner.
	ht.Start(chainBackend, miner)

	return ht
}

// waitForMinerTip polls getBestHash until backendName reaches tip or times out.
func waitForMinerTip(backendName string, tip chainhash.Hash,
	getBestHash func() (*chainhash.Hash, error)) error {

	return wait.NoError(func() error {
		hash, err := getBestHash()
		if err != nil {
			return err
		}
		if *hash != tip {
			return fmt.Errorf("%s tip %v differs from miner tip %v",
				backendName, hash, tip)
		}

		return nil
	}, DefaultTimeout)
}

// prepareMiner creates an instance of the miner that will act as the miner
// for all tests. This will be used to fund the wallets of the nodes within
// the test network and to drive blockchain related events within the network.
func prepareMiner(ctxt context.Context, t *testing.T,
	minerCfg *miner.MinerConfig) *miner.HarnessMiner {

	var m *miner.HarnessMiner
	switch {
	case minerCfg != nil:
		t.Logf("Using miner backend=%s", minerCfg.Backend)
		m = miner.NewMinerWithConfig(ctxt, t, minerCfg)

	default:
		// Default to btcd for backward compatibility.
		t.Log("Using miner backend=btcd")
		m = miner.NewMiner(ctxt, t)
	}

	// For btcd, we can optimize connection settings.
	//
	// Before we start anything, we want to overwrite some of the connection
	// settings to make the tests more robust. We might need to restart the
	// miner while there are already blocks present, which will take a bit
	// longer than the 1 second the default settings amount to. Doubling
	// both values will give us retries up to 4 seconds.
	m.SetBtcdConnectionRetryParams(
		rpctest.DefaultMaxConnectionRetries*2,
		rpctest.DefaultConnectionRetryTimeout*2,
	)

	// Start the miner.
	require.NoError(t, m.Start(true, 50))
	require.NoError(t, m.NotifyNewTransactions(false))

	// Mine two confirmation windows to activate SegWit and CSV.
	numBlocks := miner.HarnessNetParams.MinerConfirmationWindow * 2
	if m.BackendName() != "bitcoind" {
		m.GenerateBlocks(numBlocks)

		return m
	}

	// Parallel Bitcoin Core miners can exceed the HTTP timeout on a
	// single generation request. Split the setup work into batches of
	// at most a third of a regtest window. Check the tip as well as
	// the returned hashes, since a timed-out request may have mined
	// blocks before the RPC client retried it.
	const batchSize = 48
	_, startHeight := m.GetBestBlock()
	for remaining := numBlocks; remaining > 0; {
		n := min(remaining, batchSize)
		m.GenerateBlocks(n)
		remaining -= n
	}
	_, endHeight := m.GetBestBlock()
	require.Equal(t, int64(numBlocks), int64(endHeight)-int64(startHeight))

	return m
}

// prepareChainBackend creates a new chain backend.
func prepareChainBackend(t *testing.T,
	minerAddr string) (node.BackendConfig, func()) {

	chainBackend, cleanUp, err := NewBackend(
		minerAddr, miner.HarnessNetParams,
	)
	require.NoError(t, err, "new backend")

	return chainBackend, func() {
		require.NoError(t, cleanUp(), "cleanup")
	}
}

// prepareDBBackend parses a DatabaseBackend based on the name given.
func prepareDBBackend(t *testing.T,
	dbBackendName string) node.DatabaseBackend {

	var dbBackend node.DatabaseBackend
	switch dbBackendName {
	case "bbolt":
		dbBackend = node.BackendBbolt

	case "etcd":
		dbBackend = node.BackendEtcd

	case "postgres":
		dbBackend = node.BackendPostgres

	case "sqlite":
		dbBackend = node.BackendSqlite

	default:
		require.Fail(t, "unknown db backend")
	}

	return dbBackend
}
