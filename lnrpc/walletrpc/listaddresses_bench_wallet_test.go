//go:build walletrpc

package walletrpc

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	bwmock "github.com/btcsuite/btcwallet/bwtest/mock"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/blockcache"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/btcwallet"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// openListAddressesWallet opens the selected managed wallet outside the RPC
// timer. The runner restores PostgreSQL before opening that wallet.
func openListAddressesWallet(b *testing.B,
	fixtureDir, workload, backend string) lnwallet.WalletController {

	b.Helper()

	// Copy file-backed snapshots before wallet startup. PostgreSQL uses
	// the restored database selected by the runner.
	var cfg wallet.ManagerConfig
	switch backend {
	// TODO(yy): remove it once kvdb is deprecated.
	case "kvdb":
		cfg.Backend = wallet.DBBackendKVDB
		cfg.KVDBPubPassphrase = lnwallet.DefaultPublicPassphrase
		cfg.DataSource = copyListAddressesFixture(
			b, filepath.Join(fixtureDir, "kvdb", workload+".db"),
			"wallet.db",
		)

	case "sqlite":
		cfg.Backend = wallet.DBBackendSQLite
		cfg.DataSource = copyListAddressesFixture(
			b, filepath.Join(fixtureDir, "sqlite", workload+".db"),
			"wallet.sqlite",
		)

	case "postgres":
		cfg.Backend = wallet.DBBackendPostgres
		cfg.DataSource = os.Getenv("BTCWALLET_BENCH_POSTGRES_DSN")
		require.NotEmpty(b, cfg.DataSource,
			"PostgreSQL requires BTCWALLET_BENCH_POSTGRES_DSN")
	}

	// Keep chain sync idle so the wallet reads the synthetic confirmed
	// history without competing writes.
	chain := bwmock.NewGenesisChain(b, false)
	chain.On("Start", mock.Anything).Return(nil).Once()
	chain.On("Stop").Return().Once()
	chain.On("WaitForShutdown").Return().Once()

	params := &chaincfg.RegressionNetParams
	cfg.ChainParams = *params
	cfg.ChainSource = chain

	// Start the idle chain source before opening the prepared fixture
	// manager so cleanup stops the wallet, manager, and chain in LIFO
	// order. Saved btcwallet SQL fixtures carry their own benchmark wallet
	// name rather than lnd's default name, so select the sole loaded
	// wallet directly.
	ctx := b.Context()
	require.NoError(b, chain.Start(ctx))
	b.Cleanup(func() {
		chain.Stop()
		chain.WaitForShutdown()
	})

	mgr, err := wallet.NewManager(ctx, cfg)
	require.NoError(b, err)
	wallets, err := mgr.Start(ctx)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, mgr.Stop()) })
	require.Len(b, wallets, 1)

	privPass := []byte("private")
	openedWallet := wallets[0]

	walletCfg := btcwallet.Config{
		PrivatePass: privPass,
		ChainSource: chain,
		NetParams:   params,
		CoinType:    params.HDCoinType,
		Wallet:      openedWallet,
		Backend:     cfg.Backend,
	}

	managedWallet, err := btcwallet.New(
		walletCfg, blockcache.NewBlockCache(1024),
	)
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, managedWallet.Stop()) })
	require.NoError(b, managedWallet.Start())

	return managedWallet
}
