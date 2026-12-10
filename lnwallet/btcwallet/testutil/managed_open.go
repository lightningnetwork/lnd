package testutil

import (
	"context"
	"errors"

	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/lnwallet"
)

// ManagedWalletConfig holds standalone test inputs needed to open or create a
// managed wallet before constructing a BtcWallet adapter.
type ManagedWalletConfig struct {
	// PrivatePass is the private passphrase used to encrypt seed material.
	PrivatePass []byte

	// HdSeed overrides random seed generation when initializing a wallet.
	HdSeed []byte
}

// resolveManagedOpenConfig validates and defaults cfg against mgrCfg before
// opening or creating a managed wallet in standalone test fixtures.
func resolveManagedOpenConfig(cfg ManagedWalletConfig,
	mgrCfg base.ManagerConfig) (base.ManagerConfig, []byte, error) {

	privPass := cfg.PrivatePass
	if len(privPass) == 0 {
		privPass = lnwallet.DefaultPrivatePassphrase
	}

	if mgrCfg.ChainParams.Name == "" {
		return base.ManagerConfig{}, nil,
			errors.New("missing wallet network parameters")
	}

	if mgrCfg.ChainSource == nil {
		return base.ManagerConfig{}, nil,
			errors.New("missing wallet chain source")
	}

	// TODO(yy): remove it once kvdb is deprecated.
	if mgrCfg.Backend == base.DBBackendKVDB &&
		len(mgrCfg.KVDBPubPassphrase) == 0 {

		mgrCfg.KVDBPubPassphrase = lnwallet.DefaultPublicPassphrase
	}

	return mgrCfg, privPass, nil
}

// OpenOrCreateManagedWallet starts the configured chain source, initializes a
// wallet.Manager, opens the existing wallet or creates a new one when absent,
// and returns the started Wallet and LIFO cleanup closure.
func OpenOrCreateManagedWallet(ctx context.Context, cfg ManagedWalletConfig,
	mgrCfg base.ManagerConfig) (*base.Wallet, func() error, error) {

	resolvedCfg, privPass, err := resolveManagedOpenConfig(cfg, mgrCfg)
	if err != nil {
		return nil, nil, err
	}

	chainSrc := resolvedCfg.ChainSource
	if err := chainSrc.Start(ctx); err != nil {
		return nil, nil, err
	}
	stopChain := func() {
		chainSrc.Stop()
		chainSrc.WaitForShutdown()
	}

	mgr, err := base.NewManager(ctx, resolvedCfg)
	if err != nil {
		stopChain()

		return nil, nil, err
	}

	wallets, err := mgr.Start(ctx)
	if err != nil {
		stopChain()

		return nil, nil, err
	}

	var w *base.Wallet
	if len(wallets) > 0 {
		w, err = lnwallet.SelectDefaultWallet(ctx, wallets)
		if err != nil {
			err = errors.Join(err, mgr.Stop())
			stopChain()

			return nil, nil, err
		}
	} else {
		createParams := base.CreateWalletParams{
			Name:              lnwallet.DefaultWalletName,
			Mode:              base.ModeGenSeed,
			PubPassphrase:     resolvedCfg.KVDBPubPassphrase,
			PrivatePassphrase: privPass,
		}
		if resolvedCfg.RecoveryWindow > 0 {
			recWin := resolvedCfg.RecoveryWindow
			createParams.RecoveryWindow = &recWin
		}
		if len(cfg.HdSeed) > 0 {
			createParams.Mode = base.ModeImportSeed
			createParams.Seed = cfg.HdSeed
		}

		w, err = mgr.Create(createParams)
		if err != nil {
			err = errors.Join(err, mgr.Stop())
			stopChain()

			return nil, nil, err
		}
	}

	cleanup := func() error {
		err := mgr.Stop()
		if err != nil && !errors.Is(err, base.ErrManagerStopped) {
			stopChain()

			return err
		}
		stopChain()

		return nil
	}

	return w, cleanup, nil
}
