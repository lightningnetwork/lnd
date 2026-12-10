package btcwallet

import (
	"context"
	"errors"
	"fmt"

	"github.com/btcsuite/btcwallet/waddrmgr"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightningnetwork/lnd/lnwallet"
)

// maxLightningKeyFamilyAccount is the highest purpose-1017 account index
// initialized for Lightning key families.
const maxLightningKeyFamilyAccount = uint32(255)

// ensureKVDBScope fetches or initializes a waddrmgr scoped key manager within
// an open read-write KVDB tx.
//
// TODO(yy): remove once KVDB is deprecated.
func ensureKVDBScope(ns walletdb.ReadWriteBucket, addrMgr *waddrmgr.Manager,
	scope waddrmgr.KeyScope, schema waddrmgr.ScopeAddrSchema) (
	waddrmgr.AccountStore, error) {

	scopedStore, err := addrMgr.FetchScopedKeyManager(scope)
	if waddrmgr.IsError(err, waddrmgr.ErrScopeNotFound) {
		scopedStore, err = addrMgr.NewScopedKeyManager(
			ns, scope, schema,
		)
	}

	return scopedStore, err
}

// ensureKVDBScopesAndAccounts derives any missing default scopes and
// purpose-1017 Lightning key-family accounts 0..255 inside the same KVDB tx
// before ConvertToWatchingOnly purges private key material.
//
// TODO(yy): remove once KVDB is deprecated.
func ensureKVDBScopesAndAccounts(ns walletdb.ReadWriteBucket,
	addrMgr *waddrmgr.Manager, privPass []byte,
	chainKeyScope waddrmgr.KeyScope) error {

	if err := addrMgr.Unlock(ns, privPass); err != nil {
		return err
	}

	for _, scope := range LndDefaultKeyScopes {
		schema := waddrmgr.ScopeAddrMap[scope]
		if _, err := ensureKVDBScope(
			ns, addrMgr, scope, schema,
		); err != nil {
			return err
		}
	}

	lnSchema := waddrmgr.ScopeAddrMap[waddrmgr.KeyScopeBIP0084]
	lnStore, err := ensureKVDBScope(ns, addrMgr, chainKeyScope, lnSchema)
	if err != nil {
		return err
	}

	lnScopedMgr, ok := lnStore.(*waddrmgr.ScopedKeyManager)
	if !ok {
		return fmt.Errorf("unexpected purpose-1017 scope store %T",
			lnStore)
	}

	for acct := uint32(1); acct <= maxLightningKeyFamilyAccount; acct++ {
		_, err := lnScopedMgr.AccountName(ns, acct)
		if err == nil {
			continue
		}
		if !waddrmgr.IsError(err, waddrmgr.ErrAccountNotFound) {
			return err
		}

		if err := lnScopedMgr.NewRawAccount(ns, acct); err != nil {
			return err
		}
	}

	return nil
}

// startMigratedWatchOnlyManager restarts Manager on mgrCfg after KVDB
// watch-only conversion and verifies a single watch-only wallet is loaded.
//
// TODO(yy): remove once KVDB is deprecated.
func startMigratedWatchOnlyManager(ctx context.Context,
	mgrCfg base.ManagerConfig) (*base.Manager, *base.Wallet, error) {

	newMgr, err := base.NewManager(ctx, mgrCfg)
	if err != nil {
		return nil, nil, err
	}

	wallets, err := newMgr.Start(ctx)
	if err != nil {
		return nil, nil, errors.Join(err, newMgr.Stop())
	}

	w, err := lnwallet.SelectDefaultWallet(ctx, wallets)
	if err != nil {
		return nil, nil, errors.Join(err, newMgr.Stop())
	}
	if !w.IsWatchOnly() {
		return nil, nil, errors.Join(
			errors.New("wallet remained spendable after "+
				"watch-only migration"),
			newMgr.Stop(),
		)
	}

	return newMgr, w, nil
}

// MigrateKVDBWalletToWatchOnly stops the active Manager, ensures default scopes
// and Lightning key-family accounts 0..255 exist inside a single KVDB tx while
// converting waddrmgr to watch-only, and restarts Manager. Native SQL wallets
// fix watch-only custody at creation time and cannot be converted in place.
//
// TODO(yy): remove once KVDB is deprecated.
func MigrateKVDBWalletToWatchOnly(ctx context.Context, mgr *base.Manager,
	mgrCfg base.ManagerConfig, privPass []byte,
	chainKeyScope waddrmgr.KeyScope) (*base.Manager, *base.Wallet, error) {

	// An injected wallet may lack the Manager and storage needed to release
	// its Bolt lock before converting it.
	if mgr == nil || mgrCfg.OpenKVDB == nil {
		return nil, nil, errors.New("watch-only migration requires " +
			"active KVDB manager and storage config")
	}

	if err := mgr.Stop(); err != nil {
		return nil, nil, fmt.Errorf("stop wallet manager before "+
			"watch-only migration: %w", err)
	}

	kvDB, err := mgrCfg.OpenKVDB(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("open kvdb for watch-only "+
			"migration: %w", err)
	}

	convErr := walletdb.Update(kvDB, func(tx walletdb.ReadWriteTx) error {
		ns := tx.ReadWriteBucket(waddrmgr.NamespaceKey)
		if ns == nil {
			return errors.New("waddrmgr namespace bucket missing")
		}

		addrMgr, err := waddrmgr.Open(
			ns, mgrCfg.KVDBPubPassphrase, &mgrCfg.ChainParams,
		)
		if err != nil {
			return err
		}
		defer addrMgr.Close()

		err = ensureKVDBScopesAndAccounts(
			ns, addrMgr, privPass, chainKeyScope,
		)
		if err != nil {
			return err
		}

		return addrMgr.ConvertToWatchingOnly(ns)
	})
	closeErr := kvDB.Close()
	if convErr != nil {
		return nil, nil, fmt.Errorf("convert kvdb wallet to "+
			"watch-only: %w", convErr)
	}
	if closeErr != nil {
		return nil, nil, fmt.Errorf("close kvdb after watch-only "+
			"migration: %w", closeErr)
	}

	return startMigratedWatchOnlyManager(ctx, mgrCfg)
}
