package btcwallet

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcjson"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/pkg/btcunit"
	"github.com/btcsuite/btcwallet/waddrmgr"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/wallet/txauthor"
	"github.com/btcsuite/btcwallet/wallet/txrules"
	"github.com/btcsuite/btcwallet/wtxmgr"
	"github.com/lightninglabs/neutrino"
	"github.com/lightningnetwork/lnd/blockcache"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
)

const (
	// dryRunImportAccountNumAddrs represents the number of addresses we'll
	// derive for an imported account's external and internal branch when a
	// dry run is attempted.
	dryRunImportAccountNumAddrs = 5

	// UnconfirmedHeight is the special case end height that is used to
	// obtain unconfirmed transactions from ListTransactionDetails.
	UnconfirmedHeight int32 = -1

	// NoExpiryLeaseConfs is the single positive confirmation depth
	// supported by btcwallet's persisted no-expiry output leases, which
	// release once a spending tx reaches one confirmation.
	NoExpiryLeaseConfs uint32 = 1

	// walletSyncTipMaxAge is lnd's freshness limit for a synced chain tip.
	walletSyncTipMaxAge = 2 * time.Hour

	// walletBlockSyncInitialPollInterval is the starting wait interval
	// between local Store tip checks when WaitForBlock waits for a lagging
	// wallet commit.
	walletBlockSyncInitialPollInterval = 100 * time.Millisecond

	// walletBlockSyncMaxPollInterval caps exponential backoff during
	// WaitForBlock polling.
	walletBlockSyncMaxPollInterval = time.Second
)

var (
	// LndDefaultKeyScopes is the list of default key scopes that lnd adds
	// to its wallet.
	LndDefaultKeyScopes = []waddrmgr.KeyScope{
		waddrmgr.KeyScopeBIP0049Plus,
		waddrmgr.KeyScopeBIP0084,
		waddrmgr.KeyScopeBIP0086,
	}

	// ErrUnsupportedLeaseSpendConfs is returned when a caller requests a
	// ReleaseAfterSpendConfs depth other than NoExpiryLeaseConfs.
	ErrUnsupportedLeaseSpendConfs = errors.New(
		"unsupported release-after-spend confirmation depth",
	)
)

// ManagedWallet is the wallet used by BtcWallet and its internal callers.
//
//nolint:interfacebloat // One seam composes the roles of the adapter's wallet.
type ManagedWallet interface {
	base.Controller
	base.AccountManager
	base.AddressManager
	base.UtxoManager
	base.TxCreator
	base.TxReader
	base.TxWriter
	base.TxSubscriber

	base.TxPublisher
	base.PsbtManager
	base.UnsafeSigner

	IsWatchOnly() bool
}

var _ ManagedWallet = (*base.Wallet)(nil)

// BtcWallet is an implementation of the lnwallet.WalletController interface
// backed by a managed btcwallet instance.
type BtcWallet struct {
	// wallet provides the btcwallet operations used by this adapter.
	wallet ManagedWallet

	chain chain.Interface

	cfg *Config

	netParams *chaincfg.Params

	chainKeyScope waddrmgr.KeyScope

	// accountMtx serialises the calls that add a named account, meaning
	// CreateAccount and ImportAccount. Both do the same check-then-act
	// against the same invariant — a name must exist in at most one key
	// scope — and both need two database transactions to do it, since
	// btcwallet exposes no way to check and create in one. Without a lock
	// covering both, two concurrent calls (in either combination) can pass
	// their duplicate checks and then each create the name under a
	// different scope, which is precisely the ambiguity the checks exist
	// to prevent.
	accountMtx sync.Mutex

	// unusedAddrMtx serializes legacy KVDB external address allocations and
	// oldest-unused address lookup/fallback allocation so concurrent
	// callers always observe and reuse the lowest uncredited child index.
	//
	// TODO(yy): remove once KVDB is deprecated.
	unusedAddrMtx sync.Mutex

	blockCache *blockcache.BlockCache

	*input.MusigSessionManager
}

// A compile time check to ensure that BtcWallet implements the
// WalletController and BlockChainIO interfaces.
var _ lnwallet.WalletController = (*BtcWallet)(nil)
var _ lnwallet.BlockChainIO = (*BtcWallet)(nil)

// New returns a new initialized instance of BtcWallet given a valid
// configuration struct with a started managed Wallet.
func New(cfg Config, blockCache *blockcache.BlockCache) (*BtcWallet, error) {
	if cfg.Wallet == nil {
		return nil, errors.New("missing managed wallet")
	}
	if cfg.NetParams == nil {
		return nil, errors.New("missing wallet network parameters")
	}
	if cfg.ChainSource == nil {
		return nil, errors.New("missing wallet chain source")
	}
	if cfg.Wallet.IsWatchOnly() && !cfg.WatchOnly {
		return nil, errors.New("wallet is watch-only but we expect " +
			"it not to be; check if remote signing was disabled " +
			"by accident")
	}

	if len(cfg.PrivatePass) == 0 {
		cfg.PrivatePass = lnwallet.DefaultPrivatePassphrase
	}

	// TODO(yy): remove it once kvdb is deprecated.
	if cfg.Backend == "" {
		cfg.Backend = base.DBBackendKVDB
	}

	// Create the key scope for the coin type being managed by this wallet.
	chainKeyScope := waddrmgr.KeyScope{
		Purpose: keychain.BIP0043Purpose,
		Coin:    cfg.CoinType,
	}

	finalWallet := &BtcWallet{
		cfg:           &cfg,
		wallet:        cfg.Wallet,
		chain:         cfg.ChainSource,
		netParams:     cfg.NetParams,
		chainKeyScope: chainKeyScope,
		blockCache:    blockCache,
	}

	finalWallet.MusigSessionManager = input.NewMusigSessionManager(
		finalWallet.fetchPrivKey,
	)

	return finalWallet, nil
}

// BackEnd returns the underlying ChainService's name as a string.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) BackEnd() string {
	if b.chain != nil {
		return b.chain.BackEnd()
	}

	return ""
}

// InternalWallet returns the internal managed wallet interface.
func (b *BtcWallet) InternalWallet() ManagedWallet {
	return b.wallet
}

// ensureDefaultScopes ensures that each default on-chain key scope has its
// account-0 "default" account initialized on legacy KVDB spendable wallets.
// Native SQL wallets seed the default scopes at genesis, whereas existing KVDB
// wallets created before newer default scopes (such as BIP-0086) existed need
// startup backfill.
//
// TODO(yy): remove it once kvdb is deprecated.
func ensureDefaultScopes(ctx context.Context, w base.AccountManager) error {
	acctZero := base.AccountNumber(waddrmgr.DefaultAccountNum)
	for _, scope := range LndDefaultKeyScopes {
		_, err := w.GetAccount(
			ctx, base.NewAccountSelectorByName(
				scope, lnwallet.DefaultAccountName,
			),
		)
		if err == nil {
			continue
		}
		if !keychain.IsAccountNotFoundErr(err) {
			return err
		}

		schema := waddrmgr.ScopeAddrMap[scope]
		_, err = w.NewAccount(ctx, base.NewAccountParams{
			Scope:         scope,
			AddrSchema:    &schema,
			Name:          lnwallet.DefaultAccountName,
			AccountNumber: &acctZero,
		})
		if err != nil && !errors.Is(err, base.ErrAccountAlreadyExists) {
			return err
		}
	}

	return nil
}

// Start unlocks spendable wallets and initializes default on-chain key scopes
// along with purpose-1017 Lightning key-family accounts 0..255 upfront in a
// single batched write.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) Start() error {
	ctx := context.Background()

	if !b.wallet.IsWatchOnly() {
		err := b.wallet.Unlock(ctx, base.UnlockRequest{
			Passphrase: b.cfg.PrivatePass,
			Timeout:    -1,
		})
		if err != nil && !errors.Is(err, base.ErrVaultUnlocked) {
			return err
		}

		if b.cfg.WatchOnly {
			log.Warnf("Wallet is expected to be in watch-only " +
				"mode but hasn't been migrated to watch-only " +
				"yet, it still contains private keys; " +
				"consider turning on the watch-only wallet " +
				"migration in remote signing mode")
		}

		// Native SQL wallets initialize all default key scopes at
		// genesis; only legacy KVDB wallets require startup backfill.
		//
		// TODO(yy): remove it once kvdb is deprecated.
		if b.isKVDBBackend() {
			err := ensureDefaultScopes(ctx, b.wallet)
			if err != nil {
				return err
			}
		}

		err = keychain.EnsureLightningAccounts(
			ctx, b.wallet, b.chainKeyScope,
			maxLightningKeyFamilyAccount,
		)
		if err != nil {
			return err
		}
	}

	return nil
}

// Stop implements the WalletController interface. Managed wallet and chain
// source lifecycles are owned by the caller that constructed them.
func (b *BtcWallet) Stop() error {
	return nil
}

// ReadySignal currently signals that the wallet is ready instantly.
func (b *BtcWallet) ReadySignal(_ context.Context) chan error {
	readyChan := make(chan error, 1)
	readyChan <- nil

	return readyChan
}

// ConfirmedBalance returns the sum of all the wallet's unspent outputs that
// have at least confs confirmations. If confs is set to zero, then all unspent
// outputs, including those currently in the mempool will be included in the
// final sum. The account parameter serves as a filter to retrieve the balance
// for a specific account. When empty, the confirmed balance of all wallet
// accounts is returned.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ConfirmedBalance(confs int32,
	accountFilter string) (btcutil.Amount, error) {

	var balance btcutil.Amount

	witnessOutputs, err := b.ListUnspentWitness(
		confs, math.MaxInt32, accountFilter,
	)
	if err != nil {
		return 0, err
	}

	for _, witnessOutput := range witnessOutputs {
		balance += witnessOutput.Value
	}

	return balance, nil
}

// keyScopeForAccountAddr selects the wallet key scope and account selector for
// the requested account name and address type.
func (b *BtcWallet) keyScopeForAccountAddr(ctx context.Context,
	accountName string, addrType lnwallet.AddressType) (waddrmgr.KeyScope,
	base.AccountSelector, error) {

	// Preserve the pre-existing error for the reserved import bucket before
	// SQL or KVDB named-account resolution.
	if accountName == waddrmgr.ImportedAddrAccountName {
		return waddrmgr.KeyScope{}, base.AccountSelector{},
			base.ErrImportedAccountNoAddrGen
	}

	var addrKeyScope waddrmgr.KeyScope
	switch addrType {
	case lnwallet.WitnessPubKey:
		addrKeyScope = waddrmgr.KeyScopeBIP0084
	case lnwallet.NestedWitnessPubKey:
		addrKeyScope = waddrmgr.KeyScopeBIP0049Plus
	case lnwallet.TaprootPubkey:
		addrKeyScope = waddrmgr.KeyScopeBIP0086
	default:
		return waddrmgr.KeyScope{}, base.AccountSelector{},
			fmt.Errorf("unknown address type")
	}

	if accountName == lnwallet.DefaultAccountName {
		return addrKeyScope, base.NewAccountSelectorByName(
			addrKeyScope, lnwallet.DefaultAccountName,
		), nil
	}

	selector := base.NewAccountSelectorByName(addrKeyScope, accountName)
	_, err := b.wallet.GetAccount(ctx, selector)
	if err == nil {
		return addrKeyScope, selector, nil
	}

	// A custom account lives in exactly one key scope — one of
	// BIP-0049Plus, BIP-0084 or BIP-0086, fixed when it was created — so
	// asking for an address type that maps elsewhere reports the account
	// as missing even though it exists. That bare "not found" says nothing
	// about which scope to ask for, so check whether the name resolves
	// anywhere before passing it on.
	if keychain.IsAccountNotFoundErr(err) {
		account, lookupErr := b.lookupCustomAccountInfo(
			ctx, accountName,
		)
		if lookupErr == nil {
			return waddrmgr.KeyScope{}, base.AccountSelector{},
				fmt.Errorf(
					"account %v exists under key scope "+
						"%v, not %v; request the "+
						"address type belonging to "+
						"that scope instead",
					accountName, account.KeyScope,
					addrKeyScope,
				)
		}
	}

	return waddrmgr.KeyScope{}, base.AccountSelector{}, err
}

// isKVDBBackend reports whether the managed wallet uses the legacy KVDB
// backend, whose behavior differs from native SQL on address allocation and
// imported account metadata.
//
// TODO(yy): remove it once kvdb is deprecated.
func (b *BtcWallet) isKVDBBackend() bool {
	return b.cfg.Backend == base.DBBackendKVDB
}

// NewAddress returns the next external or internal address for the wallet
// dictated by the value of the `change` parameter. If change is true, then an
// internal address will be returned, otherwise an external address should be
// returned. The account parameter must be non-empty as it determines which
// account the address should be generated from.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) NewAddress(t lnwallet.AddressType, change bool,
	accountName string) (address.Address, error) {

	ctx := context.Background()
	_, selector, err := b.keyScopeForAccountAddr(ctx, accountName, t)
	if err != nil {
		return nil, err
	}

	// Serialize legacy KVDB external allocations with LastUnusedAddress so
	// a concurrent NewAddress cannot allocate index 0 between an empty
	// oldest-unused scan and its fallback allocation.
	//
	// TODO(yy): remove once KVDB is deprecated.
	if !change && b.isKVDBBackend() {
		b.unusedAddrMtx.Lock()
		defer b.unusedAddrMtx.Unlock()
	}

	// Use NewBulkAddresses(1) to keep always-fresh allocation; native SQL
	// NewAddress reuses the oldest unused child.
	addrs, err := b.wallet.NewBulkAddresses(ctx, selector, change, 1)
	if err != nil {
		return nil, err
	}

	return addrs[0].Addr, nil
}

// oldestUnusedKVDBAddress returns the lowest-index unused external address on
// legacy KVDB backends, because btcwallet's NewAddress always allocates a new
// child on KVDB instead of reusing an uncredited address.
//
// TODO(yy): remove once KVDB is deprecated.
func (b *BtcWallet) oldestUnusedKVDBAddress(ctx context.Context,
	scope waddrmgr.KeyScope, accountName string) (address.Address, bool,
	error) {

	addrs, err := b.wallet.ListAddresses(ctx, base.AddressQuery{
		IncludeDetails: true,
		Scope:          &scope,
		AccountName:    accountName,
	})
	if err != nil {
		return nil, false, err
	}

	var (
		bestAddr  address.Address
		bestIndex uint32
		found     bool
	)
	for i := range addrs {
		info := &addrs[i]
		if info.Internal || info.Imported || info.Used {
			continue
		}

		if info.Derivation == nil ||
			(found && info.Derivation.Index >= bestIndex) {

			continue
		}

		bestAddr = info.Addr
		bestIndex = info.Derivation.Index
		found = true
	}

	return bestAddr, found, nil
}

// LastUnusedAddress returns the oldest unused external address known by the
// wallet, allocating a fresh one when every external address has already been
// credited.
func (b *BtcWallet) LastUnusedAddress(addrType lnwallet.AddressType,
	accountName string) (address.Address, error) {

	ctx := context.Background()
	scope, selector, err := b.keyScopeForAccountAddr(
		ctx, accountName, addrType,
	)
	if err != nil {
		return nil, err
	}

	// KVDB's NewAddress always allocates a fresh child instead of reusing
	// uncredited addresses, so check existing external addresses first.
	//
	// TODO(yy): remove it once kvdb is deprecated.
	if b.isKVDBBackend() {
		b.unusedAddrMtx.Lock()
		defer b.unusedAddrMtx.Unlock()

		addr, found, err := b.oldestUnusedKVDBAddress(
			ctx, scope, accountName,
		)
		if err != nil {
			return nil, err
		}
		if found {
			return addr, nil
		}
	}

	info, err := b.wallet.NewAddress(ctx, selector, false)
	if err != nil {
		return nil, err
	}

	return info.Addr, nil
}

// isKVDBInternalScope reports whether an address belongs to a non-default
// protocol key scope on KVDB. Unlike SQL, which isolates NoChainSync accounts
// at the store layer, KVDB waddrmgr indexes purpose-1017 keys as P2WPKH
// addresses and can mark them IsOurs on txns touching default scopes.
//
// TODO(yy): remove once KVDB is deprecated.
func (b *BtcWallet) isKVDBInternalScope(info *base.AddressInfo) bool {
	// Raw imported keys have nil Derivation and remain eligible here.
	return info.Derivation != nil &&
		!waddrmgr.IsDefaultScope(info.Derivation.KeyScope)
}

// IsOurAddress checks if the passed address belongs to this wallet.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) IsOurAddress(a address.Address) bool {
	ctx := context.Background()
	info, err := b.wallet.GetAddressInfo(ctx, base.GetAddressInfoQuery{
		Addr:        a,
		SkipBalance: true,
	})
	if err != nil {
		return false
	}

	// TODO(yy): remove KVDB internal-scope filter once KVDB is deprecated.
	return !b.isKVDBBackend() || !b.isKVDBInternalScope(&info)
}

// AddressInfo returns the information about an address, if it's known to this
// wallet.
//
// NOTE: This is a part of the WalletController interface.
func (b *BtcWallet) AddressInfo(a address.Address) (*base.AddressInfo, error) {
	ctx := context.Background()
	info, err := b.wallet.GetAddressInfo(ctx, base.GetAddressInfoQuery{
		Addr:        a,
		SkipBalance: true,
	})
	if err != nil {
		return nil, err
	}

	return &info, nil
}

// importedAddrTypesForScope maps a default BIP key scope to the raw imported
// address types stored under SQL synthetic "imported" aliases.
func importedAddrTypesForScope(
	scope waddrmgr.KeyScope) []waddrmgr.AddressType {

	schema, ok := waddrmgr.ScopeAddrMap[scope]
	if !ok {
		return nil
	}

	if scope == waddrmgr.KeyScopeBIP0086 {
		return []waddrmgr.AddressType{
			schema.ExternalAddrType, waddrmgr.TaprootScript,
		}
	}

	return []waddrmgr.AddressType{schema.ExternalAddrType}
}

// syntheticSQLImportedAccounts synthesizes AccountInfo entries for the reserved
// "imported" alias on SQL backends, where raw imported keys and tapscripts are
// stored as standalone address rows rather than account rows.
func (b *BtcWallet) syntheticSQLImportedAccounts(ctx context.Context,
	scopeFilter *waddrmgr.KeyScope) ([]*base.AccountInfo, error) {

	var scopes []waddrmgr.KeyScope
	if scopeFilter != nil {
		scopes = []waddrmgr.KeyScope{*scopeFilter}
	} else {
		scopes = LndDefaultKeyScopes
	}

	importedName := waddrmgr.ImportedAddrAccountName

	var out []*base.AccountInfo
	for _, scope := range scopes {
		addrTypes := importedAddrTypesForScope(scope)
		if len(addrTypes) == 0 {
			continue
		}

		var importedCount uint32
		for _, addrType := range addrTypes {
			at := addrType
			listed, err := b.wallet.ListAddresses(
				ctx, base.AddressQuery{
					AccountName: importedName,
					AddrType:    &at,
				},
			)
			if err != nil {
				return nil, err
			}
			importedCount += uint32(len(listed))
		}
		if importedCount == 0 {
			continue
		}

		out = append(out, &base.AccountInfo{
			AccountName:      importedName,
			IsImported:       true,
			IsWatchOnly:      true,
			ImportedKeyCount: importedCount,
			KeyScope:         scope,
			AddrSchema:       waddrmgr.ScopeAddrMap[scope],
		})
	}

	return out, nil
}

// kvdbImportedAccounts queries each default key scope's "imported" account
// deterministically on KVDB wallets so per-scope ImportedKeyCount values are
// never dropped by map-ordered ListAccountsByName short-circuiting.
//
// TODO(yy): remove once KVDB is deprecated.
func (b *BtcWallet) kvdbImportedAccounts(
	ctx context.Context) ([]*base.AccountInfo, error) {

	var out []*base.AccountInfo
	for _, scope := range LndDefaultKeyScopes {
		selector := base.NewAccountSelectorByName(
			scope, waddrmgr.ImportedAddrAccountName,
		)
		acct, err := b.wallet.GetAccount(ctx, selector)
		if keychain.IsAccountNotFoundErr(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		out = append(out, acct)
	}

	return out, nil
}

// allImportedAccounts returns imported accounts across default key scopes for
// either legacy KVDB stores or native SQL synthetic "imported" aliases.
func (b *BtcWallet) allImportedAccounts(
	ctx context.Context) ([]*base.AccountInfo, error) {

	// TODO(yy): remove KVDB branch once KVDB is deprecated.
	if b.isKVDBBackend() {
		return b.kvdbImportedAccounts(ctx)
	}

	return b.syntheticSQLImportedAccounts(ctx, nil)
}

// listAccountByNameAndScope fetches a single named account in keyScope.
func (b *BtcWallet) listAccountByNameAndScope(ctx context.Context, name string,
	keyScope waddrmgr.KeyScope) ([]*base.AccountInfo, error) {

	// TODO(yy): simplify "!b.isKVDBBackend()" guard once KVDB is
	// deprecated.
	if name == waddrmgr.ImportedAddrAccountName && !b.isKVDBBackend() {
		return b.syntheticSQLImportedAccounts(ctx, &keyScope)
	}

	selector := base.NewAccountSelectorByName(keyScope, name)
	account, err := b.wallet.GetAccount(ctx, selector)
	if err != nil {
		return nil, err
	}

	return []*base.AccountInfo{account}, nil
}

// listAccountsByScope returns all accounts in keyScope.
func (b *BtcWallet) listAccountsByScope(ctx context.Context,
	keyScope waddrmgr.KeyScope) ([]*base.AccountInfo, error) {

	accounts, err := b.wallet.ListAccountsByScope(ctx, keyScope)
	if err != nil {
		return nil, err
	}

	res := make([]*base.AccountInfo, 0, len(accounts)+1)
	for i := range accounts {
		acctCopy := accounts[i]
		res = append(res, &acctCopy)
	}

	// TODO(yy): remove KVDB branch once KVDB is deprecated.
	if b.isKVDBBackend() {
		selector := base.NewAccountSelectorByName(
			keyScope, waddrmgr.ImportedAddrAccountName,
		)
		importedAcct, err := b.wallet.GetAccount(ctx, selector)
		if err != nil && !keychain.IsAccountNotFoundErr(err) {
			return nil, err
		}
		if importedAcct != nil {
			res = append(res, importedAcct)
		}

		return res, nil
	}

	synthImported, err := b.syntheticSQLImportedAccounts(ctx, &keyScope)
	if err != nil {
		return nil, err
	}

	return append(res, synthImported...), nil
}

// ListAccounts retrieves all accounts belonging to the wallet by default. A
// name and key scope filter can be provided to filter through all of the wallet
// accounts and return only those matching.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ListAccounts(name string,
	keyScope *waddrmgr.KeyScope) ([]*base.AccountInfo, error) {

	ctx := context.Background()

	switch {
	case name != "" && keyScope != nil:
		return b.listAccountByNameAndScope(ctx, name, *keyScope)

	case name != "" && keyScope == nil:
		return b.listAccountsByName(ctx, name)

	case name == "" && keyScope != nil:
		return b.listAccountsByScope(ctx, *keyScope)

	default:
		return b.listAllAccounts(ctx)
	}
}

// listAccountsByName retrieves accounts matching name across all applicable key
// scopes when no explicit keyScope filter is supplied.
func (b *BtcWallet) listAccountsByName(ctx context.Context,
	name string) ([]*base.AccountInfo, error) {

	if name == waddrmgr.ImportedAddrAccountName {
		return b.allImportedAccounts(ctx)
	}

	accounts, err := b.wallet.ListAccountsByName(ctx, name)
	if err != nil {
		return nil, err
	}

	allowedScopes := waddrmgr.DefaultKeyScopes
	if name == lnwallet.DefaultAccountName {
		allowedScopes = LndDefaultKeyScopes
	}

	res := make([]*base.AccountInfo, 0, len(allowedScopes))
	for _, scope := range allowedScopes {
		for i := range accounts {
			if accounts[i].KeyScope == scope {
				acctCopy := accounts[i]
				res = append(res, &acctCopy)
			}
		}
	}
	if len(res) == 0 {
		return nil, newAccountNotFoundError(name)
	}

	return res, nil
}

// listAllAccounts returns the default, imported, and
// purpose-1017 accounts across the wallet.
func (b *BtcWallet) listAllAccounts(
	ctx context.Context) ([]*base.AccountInfo, error) {

	allAccounts, err := b.wallet.ListAccounts(ctx)
	if err != nil {
		return nil, err
	}

	var res []*base.AccountInfo
	for i := range allAccounts {
		scope := allAccounts[i].KeyScope
		if slices.Contains(LndDefaultKeyScopes, scope) {
			res = append(res, &allAccounts[i])
		}
	}

	importedAccts, err := b.allImportedAccounts(ctx)
	if err != nil {
		return nil, err
	}
	res = append(res, importedAccts...)

	for i := range allAccounts {
		if allAccounts[i].KeyScope == b.chainKeyScope {
			res = append(res, &allAccounts[i])
		}
	}

	return res, nil
}

// newAccountNotFoundError returns an error matching both
// base.ErrAccountNotFound and legacy waddrmgr.ErrAccountNotFound.
//
// TODO(yy): remove the legacy waddrmgr.ManagerError wrapper once kvdb is
// deprecated and keep base.ErrAccountNotFound.
func newAccountNotFoundError(name string) error {
	str := fmt.Sprintf("account name '%s' not found", name)

	return fmt.Errorf("%w: %w", base.ErrAccountNotFound,
		waddrmgr.ManagerError{
			ErrorCode:   waddrmgr.ErrAccountNotFound,
			Description: str,
		})
}

// RequiredReserve returns the minimum amount of satoshis that should be
// kept in the wallet in order to fee bump anchor channels if necessary.
// The value scales with the number of public anchor channels but is
// capped at a maximum.
func (b *BtcWallet) RequiredReserve(
	numAnchorChans uint32) btcutil.Amount {

	anchorChanReservedValue := lnwallet.AnchorChanReservedValue
	reserved := btcutil.Amount(numAnchorChans) * anchorChanReservedValue
	if reserved > lnwallet.MaxAnchorChanReservedValue {
		reserved = lnwallet.MaxAnchorChanReservedValue
	}

	return reserved
}

// toWalletAddressProperties converts btcwallet AddressInfo entries into
// lnwallet AddressProperty entries, formatting custom purpose-1017 keys as
// hex-encoded compressed public keys with zero on-chain balance.
func toWalletAddressProperties(listed []base.AddressInfo,
	isLndCustom bool) []lnwallet.AddressProperty {

	props := make([]lnwallet.AddressProperty, len(listed))
	for idx := range listed {
		info := listed[idx]
		addressString := info.Addr.String()
		balance := info.Balance
		if isLndCustom && info.PubKey != nil {
			addressString = hex.EncodeToString(
				info.PubKey.SerializeCompressed(),
			)
			balance = 0
		}

		_, _, derivationPath, _ := Bip32DerivationFromAddress(&info)
		props[idx] = lnwallet.AddressProperty{
			Address:        addressString,
			Internal:       info.Internal,
			Balance:        balance,
			PublicKey:      info.PubKey,
			DerivationPath: derivationPath,
		}
	}

	return props
}

// ListAddresses retrieves all the addresses along with their balance. An
// account name filter can be provided to filter through all of the
// wallet accounts and return the addresses of only those matching.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ListAddresses(name string,
	showCustomAccounts bool) (lnwallet.AccountAddressMap, error) {

	ctx := context.Background()

	accounts, err := b.ListAccounts(name, nil)
	if err != nil {
		return nil, err
	}

	addresses := make(lnwallet.AccountAddressMap)
	for _, accntDetails := range accounts {
		accntScope := accntDetails.KeyScope
		isLndCustom := accntScope.Purpose == keychain.BIP0043Purpose
		if isLndCustom && !showCustomAccounts {
			continue
		}

		// Imported raw keys on SQL can span multiple address types
		// under the synthetic "imported" account name.
		isImported := accntDetails.AccountName ==
			waddrmgr.ImportedAddrAccountName
		if isImported {
			props, err := b.listImportedAccountAddresses(
				ctx, accntScope, accntDetails.AccountName,
			)
			if err != nil {
				return nil, err
			}
			if len(props) > 0 {
				addresses[accntDetails] = props
			}

			continue
		}

		listedAddrs, err := b.wallet.ListAddresses(
			ctx, base.AddressQuery{
				IncludeDetails: true,
				Scope:          &accntScope,
				AccountName:    accntDetails.AccountName,
			},
		)
		if err != nil {
			return nil, err
		}
		if len(listedAddrs) == 0 {
			continue
		}

		addresses[accntDetails] = toWalletAddressProperties(
			listedAddrs, isLndCustom,
		)
	}

	return addresses, nil
}

// listImportedAccountAddresses lists addresses under the "imported" account for
// accntScope across all supported raw imported address types (including both
// TaprootPubKey and TaprootScript under BIP-0086).
func (b *BtcWallet) listImportedAccountAddresses(ctx context.Context,
	accntScope waddrmgr.KeyScope,
	accountName string) ([]lnwallet.AddressProperty, error) {

	var allProps []base.AddressInfo
	for _, addrType := range importedAddrTypesForScope(accntScope) {
		at := addrType
		listed, err := b.wallet.ListAddresses(ctx, base.AddressQuery{
			IncludeDetails: true,
			AccountName:    accountName,
			AddrType:       &at,
		})
		if err != nil {
			return nil, err
		}
		allProps = append(allProps, listed...)
	}
	if len(allProps) == 0 {
		return nil, nil
	}

	return toWalletAddressProperties(allProps, false), nil
}

// CreateAccount creates a new account within the given key scope, deriving the
// account's keys from the wallet's master key.
//
// In contrast to ImportAccount, which registers a watch-only account from an
// externally supplied extended public key, the account created here is fully
// owned by the wallet: it derives its own addresses and can sign for its own
// outputs. That makes it usable as an isolated pocket of funds inside a single
// wallet, because coin selection, change, balance and address derivation can
// all be scoped to it by name.
//
// NOTE: The wallet must be unlocked, as deriving the account key requires
// access to the master private key.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) CreateAccount(keyScope waddrmgr.KeyScope,
	name string) (*base.AccountInfo, error) {

	if name == "" {
		return nil, errors.New("account name is required")
	}

	// The wallet creates both of these accounts itself, in every key scope,
	// and neither is backed by a derived account key we could recreate
	// here.
	if name == lnwallet.DefaultAccountName ||
		name == waddrmgr.ImportedAddrAccountName {

		return nil, fmt.Errorf("account name %v is reserved by the "+
			"wallet", name)
	}

	// Everything below reads and then mutates the account namespace, and
	// btcwallet cannot do that in one database tx, so hold the lock across
	// both. It only serialises callers within this process; nothing stops
	// a second process driving the same wallet, but lnd is the sole writer
	// of its own.
	b.accountMtx.Lock()
	defer b.accountMtx.Unlock()

	// Reject a duplicate name in *any* key scope, not just the requested
	// one. Coin selection resolves a custom account name across key
	// scopes and picks whichever scope matches first, so the same name
	// existing under two scopes would make later funding calls for that
	// name ambiguous. btcwallet's own duplicate check is per-scope, so it
	// would not catch that.
	_, err := b.ListAccounts(name, nil)
	switch {
	case err == nil:
		return nil, fmt.Errorf("account %v already exists", name)

	// The name is free in every scope, which is what we want.
	case keychain.IsAccountNotFoundErr(err):

	default:
		return nil, err
	}

	acctInfo, err := b.wallet.NewAccount(
		context.Background(), base.NewAccountParams{
			Scope: keyScope,
			Name:  name,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("unable to create account %v: %w",
			name, err)
	}

	return acctInfo, nil
}

// deriveDryRunBranchAddrs derives the first count addresses along branch for an
// account extended public key using addrType and netParams without mutating
// wallet state.
func deriveDryRunBranchAddrs(accountPubKey *hdkeychain.ExtendedKey,
	branch uint32, count uint32, addrType waddrmgr.AddressType,
	netParams *chaincfg.Params) ([]address.Address, error) {

	switch addrType {
	case waddrmgr.WitnessPubKey, waddrmgr.NestedWitnessPubKey,
		waddrmgr.TaprootPubKey:

	default:
		return nil, fmt.Errorf("unsupported dry-run address type %v",
			addrType)
	}

	branchKey, err := accountPubKey.Derive(branch)
	if err != nil {
		return nil, err
	}

	addrs := make([]address.Address, 0, count)
	for i := range count {
		childKey, err := branchKey.Derive(i)
		if err != nil {
			if errors.Is(err, hdkeychain.ErrInvalidChild) {
				continue
			}

			return nil, err
		}
		pubKey, err := childKey.ECPubKey()
		if err != nil {
			return nil, err
		}

		addr, err := addrType.AddrFromPubKeyBytes(
			pubKey.SerializeCompressed(), netParams,
		)
		if err != nil {
			return nil, err
		}

		addrs = append(addrs, addr)
	}

	return addrs, nil
}

// ImportAccount imports an account backed by an account extended public key.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ImportAccount(name string,
	accountPubKey *hdkeychain.ExtendedKey, masterKeyFingerprint uint32,
	addrType *waddrmgr.AddressType, dryRun bool) (*base.AccountInfo,
	[]address.Address, []address.Address, error) {

	if addrType == nil {
		return nil, nil, nil, errors.New(
			"address type must be specified",
		)
	}

	b.accountMtx.Lock()
	defer b.accountMtx.Unlock()

	if name != lnwallet.DefaultAccountName &&
		name != waddrmgr.ImportedAddrAccountName {

		_, err := b.ListAccounts(name, nil)
		if err == nil {
			return nil, nil, nil,
				fmt.Errorf("account '%s' already exists", name)
		}
		if !keychain.IsAccountNotFoundErr(err) {
			return nil, nil, nil, err
		}
	}

	ctx := context.Background()
	fp := base.MasterFingerprint(masterKeyFingerprint)
	importParams := base.ImportAccountParams{
		XPub:                 accountPubKey,
		MasterKeyFingerprint: &fp,
		Name:                 name,
		AddrType:             *addrType,
	}

	accountInfo, err := b.wallet.ImportAccount(ctx, importParams, dryRun)
	if err != nil {
		return nil, nil, nil, err
	}

	if !dryRun {
		return accountInfo, nil, nil, nil
	}

	externalAddrs, err := deriveDryRunBranchAddrs(
		accountPubKey, 0, dryRunImportAccountNumAddrs,
		accountInfo.AddrSchema.ExternalAddrType, b.netParams,
	)
	if err != nil {
		return nil, nil, nil, err
	}
	internalAddrs, err := deriveDryRunBranchAddrs(
		accountPubKey, 1, dryRunImportAccountNumAddrs,
		accountInfo.AddrSchema.InternalAddrType, b.netParams,
	)
	if err != nil {
		return nil, nil, nil, err
	}

	return accountInfo, externalAddrs, internalAddrs, nil
}

// ImportPublicKey imports a single derived public key into the wallet. The
// address type can usually be inferred from the key's version, but in the case
// of legacy versions (xpub, tpub), an address type must be specified as we
// intend to not support importing BIP-44 keys into the wallet using the legacy
// pay-to-pubkey-hash (P2PKH) scheme.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ImportPublicKey(pubKey *btcec.PublicKey,
	addrType waddrmgr.AddressType) error {

	return b.wallet.ImportPublicKey(context.Background(), pubKey, addrType)
}

// ImportTaprootScript imports a user-provided taproot script into the address
// manager. The imported script will act as a pay-to-taproot address.
func (b *BtcWallet) ImportTaprootScript(
	tapscript *waddrmgr.Tapscript) (*base.AddressInfo, error) {

	if tapscript == nil {
		return nil, errors.New("tapscript cannot be nil")
	}

	info, err := b.wallet.ImportTaprootScript(
		context.Background(), *tapscript,
	)
	if err != nil {
		return nil, err
	}

	return &info, nil
}

// insufficientFundsError implements txauthor.InputSourceError when a wallet
// account has no eligible UTXOs available for coin selection.
type insufficientFundsError struct{}

// Compile-time check that insufficientFundsError implements
// txauthor.InputSourceError.
var _ txauthor.InputSourceError = insufficientFundsError{}

// InputSourceError marks insufficientFundsError as a txauthor.InputSourceError.
func (insufficientFundsError) InputSourceError() {}

// Error returns the canonical insufficient-funds message.
func (insufficientFundsError) Error() string {
	return "insufficient funds available to construct transaction"
}

// isImmatureCoinbase reports whether utxo was created by a coinbase tx that has
// not yet reached CoinbaseMaturity confirmations.
func (b *BtcWallet) isImmatureCoinbase(utxo *base.Utxo) bool {
	return utxo.IsCoinbase &&
		utxo.Confirmations < int32(b.netParams.CoinbaseMaturity)
}

// isInternalScopeKVDBAddr reports whether addr belongs to a non-default
// internal key scope (such as purpose 1017) on a legacy KVDB backend. Native
// SQL backends exclude NoChainSync accounts at the store layer, whereas
// waddrmgr-backed KVDB stores index derived internal-scope keys as P2WPKH
// addresses and can record credits when a relevant tx also touches a default
// wallet scope.
//
// TODO(yy): remove it once kvdb is deprecated.
func (b *BtcWallet) isInternalScopeKVDBAddr(ctx context.Context,
	addr address.Address) bool {

	if !b.isKVDBBackend() {
		return false
	}
	if _, ok := addr.(*address.AddressWitnessPubKeyHash); !ok {
		return false
	}

	info, err := b.wallet.GetAddressInfo(ctx, base.GetAddressInfoQuery{
		Addr:        addr,
		SkipBalance: true,
	})
	if err != nil {
		return false
	}

	return b.isKVDBInternalScope(&info)
}

// isEligibleAutoCoin reports whether utxo satisfies the wallet-wide eligibility
// rules shared by automatic coin selection in SendOutputs, CreateSimpleTx,
// FundPsbt, and ListUnspentWitness.
func (b *BtcWallet) isEligibleAutoCoin(ctx context.Context,
	utxo *base.Utxo) bool {

	// Filter out KVDB internal-scope UTXOs via isInternalScopeKVDBAddr.
	// TODO(yy): remove it once kvdb is deprecated.
	return !utxo.Locked && !utxo.HasConflictingTx &&
		!b.isImmatureCoinbase(utxo) &&
		!b.isInternalScopeKVDBAddr(ctx, utxo.Address) &&
		witnessAddressType(utxo.PkScript) != lnwallet.UnknownAddressType
}

// validateManualSimpleTxUtxo preserves legacy findEligibleOutputs parity for
// explicitly selected outpoints by enforcing default-account ownership,
// minConfs, and KVDB internal-scope exclusion. Managed InputsManual already
// validates UTXO existence, locks, coinbase maturity, and conflicts.
func (b *BtcWallet) validateManualSimpleTxUtxo(ctx context.Context,
	op wire.OutPoint, minConfs int32) error {

	utxo, err := b.wallet.GetUtxo(ctx, op)
	if err != nil {
		return err
	}
	// Enforce KVDB internal-scope exclusion via isInternalScopeKVDBAddr.
	// TODO(yy): remove it once kvdb is deprecated.
	if utxo.Account != lnwallet.DefaultAccountName ||
		utxo.Confirmations < minConfs ||
		b.isInternalScopeKVDBAddr(ctx, utxo.Address) {

		return base.ErrUtxoNotEligible
	}

	return nil
}

// buildTxIntent constructs a wallet.TxIntent for SendOutputs and
// CreateSimpleTx calls.
func (b *BtcWallet) buildTxIntent(ctx context.Context,
	inputs fn.Set[wire.OutPoint], outputs []*wire.TxOut,
	feeRate chainfee.SatPerKWeight, minConfs int32, label string,
	strategy base.CoinSelectionStrategy,
	dryRun bool) (*base.TxIntent, error) {

	valOutputs := make([]wire.TxOut, len(outputs))
	for i, out := range outputs {
		valOutputs[i] = *out
	}

	feeSatPerKB := btcunit.NewSatPerKVByte(
		btcutil.Amount(feeRate.FeePerKVByte()),
	)
	changeSource := &base.ScopedAccount{
		KeyScope:    waddrmgr.KeyScopeBIP0086,
		AccountName: lnwallet.DefaultAccountName,
	}

	if len(inputs) > 0 {
		selected := inputs.ToSlice()
		for _, op := range selected {
			err := b.validateManualSimpleTxUtxo(
				ctx, op, minConfs,
			)
			if err != nil {
				return nil, err
			}
		}

		return &base.TxIntent{
			Outputs:      valOutputs,
			Inputs:       &base.InputsManual{UTXOs: selected},
			ChangeSource: changeSource,
			FeeRate:      feeSatPerKB,
			Label:        label,
			DryRun:       dryRun,
		}, nil
	}

	utxos, err := b.wallet.ListUnspent(ctx, base.UtxoQuery{
		Account:  lnwallet.DefaultAccountName,
		MinConfs: minConfs,
		MaxConfs: math.MaxInt32,
	})
	if err != nil {
		return nil, err
	}

	eligible := make([]wire.OutPoint, 0, len(utxos))
	for _, u := range utxos {
		if !b.isEligibleAutoCoin(ctx, u) {
			continue
		}
		eligible = append(eligible, u.OutPoint)
	}
	if len(eligible) == 0 {
		return nil, insufficientFundsError{}
	}

	return &base.TxIntent{
		Outputs: valOutputs,
		Inputs: &base.InputsPolicy{
			Strategy: strategy,
			MinConfs: uint32(minConfs),
			Source:   &base.CoinSourceUTXOs{UTXOs: eligible},
		},
		ChangeSource: changeSource,
		FeeRate:      feeSatPerKB,
		Label:        label,
		DryRun:       dryRun,
	}, nil
}

// signAuthoredTx populates witness and signature scripts on every input of an
// authored wallet tx using the wallet's spendable key vault.
func (b *BtcWallet) signAuthoredTx(ctx context.Context,
	authoredTx *txauthor.AuthoredTx) error {

	tx := authoredTx.Tx

	// Build a shared prevout map from authored prevout metadata before
	// signing any input because BIP-0341 Taproot sighash calculation
	// commits to the amounts and pkScripts of all tx inputs.
	prevOutputs := make(map[wire.OutPoint]*wire.TxOut, len(tx.TxIn))
	for i, txIn := range tx.TxIn {
		prevOutputs[txIn.PreviousOutPoint] = &wire.TxOut{
			Value:    int64(authoredTx.PrevInputValues[i]),
			PkScript: authoredTx.PrevScripts[i],
		}
	}

	sigHashes := txscript.NewTxSigHashes(
		tx, txscript.NewMultiPrevOutFetcher(prevOutputs),
	)
	for i, txIn := range tx.TxIn {
		prevOutput := prevOutputs[txIn.PreviousOutPoint]

		// Wallet-owned P2TR outputs are BIP-0086 key spends, so we
		// sign them with SIGHASH_DEFAULT. It commits to the same data
		// as SIGHASH_ALL but gives a 64-byte signature without the
		// trailing sighash byte. SIGHASH_DEFAULT isn't valid for v0
		// inputs, which keep SIGHASH_ALL.
		hashType := txscript.SigHashAll
		if txscript.IsPayToTaproot(prevOutput.PkScript) {
			hashType = txscript.SigHashDefault
		}

		unlockScript, err := b.wallet.ComputeUnlockingScript(
			ctx, &base.UnlockingScriptParams{
				Tx:         tx,
				InputIndex: i,
				Output:     prevOutput,
				SigHashes:  sigHashes,
				HashType:   hashType,
			},
		)
		if err != nil {
			return err
		}
		txIn.Witness = unlockScript.Witness
		txIn.SignatureScript = unlockScript.SigScript
	}

	return nil
}

// createTransaction builds and authors an unsigned wallet tx from the caller's
// outputs, fee rate, confirmation policy, and coin selection strategy.
func (b *BtcWallet) createTransaction(ctx context.Context,
	inputs fn.Set[wire.OutPoint], outputs []*wire.TxOut,
	feeRate chainfee.SatPerKWeight, minConfs int32, label string,
	strategy base.CoinSelectionStrategy,
	dryRun bool) (*txauthor.AuthoredTx, error) {

	// Validate the shared authoring inputs before wallet coin selection
	// so both transaction paths preserve the same public errors.
	if len(outputs) == 0 {
		return nil, lnwallet.ErrNoOutputs
	}
	if minConfs < 0 {
		return nil, lnwallet.ErrInvalidMinconf
	}
	for _, output := range outputs {
		// When checking an output for things like dusty-ness, we'll
		// use the default mempool relay fee rather than the target
		// effective fee rate to ensure accuracy. Otherwise, we may
		// mistakenly mark small-ish, but not quite dust output as
		// dust.
		err := txrules.CheckOutput(output, txrules.DefaultRelayFeePerKb)
		if err != nil {
			return nil, err
		}
	}

	intent, err := b.buildTxIntent(
		ctx, inputs, outputs, feeRate, minConfs, label, strategy,
		dryRun,
	)
	if err != nil {
		return nil, err
	}

	return b.wallet.CreateTransaction(ctx, intent)
}

// SendOutputs funds, signs, and broadcasts a Bitcoin transaction paying out to
// the specified outputs.
//
// NOTE: This method requires the global coin selection lock to be held.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) SendOutputs(inputs fn.Set[wire.OutPoint],
	outputs []*wire.TxOut, feeRate chainfee.SatPerKWeight,
	minConfs int32, label string,
	strategy base.CoinSelectionStrategy) (*wire.MsgTx, error) {

	ctx := context.Background()
	authoredTx, err := b.createTransaction(
		ctx, inputs, outputs, feeRate, minConfs, label, strategy, false,
	)
	if err != nil {
		return nil, err
	}

	// Watch-only wallets hold no private keys for local signing; return the
	// funded unsigned tx with ErrTxUnsigned so RPCKeyRing can sign each
	// input via the remote signer before broadcasting.
	if b.wallet.IsWatchOnly() {
		return authoredTx.Tx, base.ErrTxUnsigned
	}

	if err := b.signAuthoredTx(ctx, authoredTx); err != nil {
		return nil, err
	}

	// Compute txHash after signing because P2SH-NP2WPKH SignatureScript
	// updates mutate the legacy txid.
	txHash := authoredTx.Tx.TxHash()
	err = b.wallet.Broadcast(ctx, authoredTx.Tx, label)
	if err != nil {
		b.cleanupRejectedBroadcast(ctx, txHash, err)

		return nil, mapRpcclientError(err)
	}

	return authoredTx.Tx, nil
}

// CreateSimpleTx creates a Bitcoin transaction paying to the specified
// outputs. The transaction is not broadcasted to the network, but a new change
// address might be created in the wallet database unless dryRun is true.
//
// NOTE: This method requires the global coin selection lock to be held.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) CreateSimpleTx(inputs fn.Set[wire.OutPoint],
	outputs []*wire.TxOut, feeRate chainfee.SatPerKWeight, minConfs int32,
	strategy base.CoinSelectionStrategy, dryRun bool) (
	*txauthor.AuthoredTx, error) {

	ctx := context.Background()
	authoredTx, err := b.createTransaction(
		ctx, inputs, outputs, feeRate, minConfs, "", strategy, dryRun,
	)
	if err != nil {
		return nil, err
	}

	if dryRun || b.wallet.IsWatchOnly() {
		return authoredTx, nil
	}

	if err := b.signAuthoredTx(ctx, authoredTx); err != nil {
		return nil, err
	}

	return authoredTx, nil
}

// mapLeaseError translates public wallet lease sentinel errors onto the legacy
// wtxmgr sentinels expected by lnwallet and walletrpc callers.
func mapLeaseError(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, base.ErrUnknownOutput):
		return fmt.Errorf("%w: %w", wtxmgr.ErrUnknownOutput, err)
	case errors.Is(err, base.ErrOutputAlreadyLocked):
		return fmt.Errorf("%w: %w", wtxmgr.ErrOutputAlreadyLocked, err)
	case errors.Is(err, base.ErrOutputUnlockNotAllowed):
		return fmt.Errorf(
			"%w: %w", wtxmgr.ErrOutputUnlockNotAllowed, err,
		)
	default:
		return err
	}
}

// LeaseOutput locks an output to the given ID, preventing it from being
// available for any future coin selection attempts.
//
// NOTE: This method requires the global coin selection lock to be held.
func (b *BtcWallet) LeaseOutput(id wtxmgr.LockID, op wire.OutPoint,
	duration time.Duration) (time.Time, error) {

	expiration, err := b.wallet.LeaseOutput(
		context.Background(), id, op, duration,
	)

	return expiration, mapLeaseError(err)
}

// LeaseOutputWithOptions locks an output and applies optional persisted lease
// behavior supported by btcwallet.
//
// NOTE: This method requires the global coin selection lock to be held.
func (b *BtcWallet) LeaseOutputWithOptions(id wtxmgr.LockID,
	op wire.OutPoint, duration time.Duration,
	opts lnwallet.LeaseOutputOptions) (time.Time, error) {

	if opts.ReleaseAfterSpendConfs > 0 {
		if opts.ReleaseAfterSpendConfs != NoExpiryLeaseConfs {
			return time.Time{}, fmt.Errorf(
				"%w: got %d, want %d",
				ErrUnsupportedLeaseSpendConfs,
				opts.ReleaseAfterSpendConfs, NoExpiryLeaseConfs,
			)
		}

		expiration, err := b.wallet.LeaseOutput(
			context.Background(), id, op, 0, base.WithNoExpiry(),
		)

		return expiration, mapLeaseError(err)
	}

	return b.LeaseOutput(id, op, duration)
}

// ListLeasedOutputs returns a list of all currently locked outputs.
func (b *BtcWallet) ListLeasedOutputs() ([]*base.ListLeasedOutputResult,
	error) {

	ctx := context.Background()
	leases, err := b.wallet.ListLeasedOutputs(ctx)
	if err != nil {
		return nil, err
	}

	results := make([]*base.ListLeasedOutputResult, 0, len(leases))
	for _, lease := range leases {
		// Enrich each active lease with PkScript and Value from tx
		// history; btcwallet omits outputs already claimed by eligible
		// confirmed or unconfirmed spends from ListLeasedOutputs while
		// retaining the underlying lease until confirmation.
		//
		// TODO(yy): remove these per-lease lookups once btcwallet's
		// ListLeasedOutputs returns PkScript/Value or accepts a query
		// filter.
		utxo, err := b.FetchOutpointInfo(&lease.OutPoint)
		if errors.Is(err, base.ErrNotMine) ||
			errors.Is(err, lnwallet.ErrNotMine) {

			continue
		}
		if err != nil {
			return nil, err
		}

		var releaseConfs uint32
		if lease.NoExpiry {
			releaseConfs = NoExpiryLeaseConfs
		}

		lockedOut := &wtxmgr.LockedOutput{
			LockID:                 lease.LockID,
			Outpoint:               lease.OutPoint,
			Expiration:             lease.Expiration,
			ReleaseAfterSpendConfs: releaseConfs,
		}
		results = append(results, &base.ListLeasedOutputResult{
			LockedOutput: lockedOut,
			PkScript:     utxo.PkScript,
			Value:        int64(utxo.Value),
		})
	}

	return results, nil
}

// ReleaseOutput unlocks an output, allowing it to be available for coin
// selection if it remains unspent.
//
// NOTE: This method requires the global coin selection lock to be held.
func (b *BtcWallet) ReleaseOutput(id wtxmgr.LockID, op wire.OutPoint) error {
	err := b.wallet.ReleaseOutput(context.Background(), id, op)
	return mapLeaseError(err)
}

// witnessAddressType maps a standard witness output script to its
// lnwallet.AddressType or UnknownAddressType.
func witnessAddressType(pkScript []byte) lnwallet.AddressType {
	switch {
	case txscript.IsPayToWitnessPubKeyHash(pkScript):
		return lnwallet.WitnessPubKey
	case txscript.IsPayToScriptHash(pkScript):
		return lnwallet.NestedWitnessPubKey
	case txscript.IsPayToTaproot(pkScript):
		return lnwallet.TaprootPubkey
	default:
		return lnwallet.UnknownAddressType
	}
}

// ListUnspentWitness returns all unspent witness outputs matching the
// confirmation bounds and optional account filter.
//
// NOTE: This method requires the global coin selection lock to be held.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ListUnspentWitness(minConfs, maxConfs int32,
	accountFilter string) ([]*lnwallet.Utxo, error) {

	ctx := context.Background()
	unspentOutputs, err := b.wallet.ListUnspent(ctx, base.UtxoQuery{
		Account:  accountFilter,
		MinConfs: minConfs,
		MaxConfs: maxConfs,
	})
	if err != nil {
		return nil, err
	}

	witnessOutputs := make([]*lnwallet.Utxo, 0, len(unspentOutputs))
	for _, output := range unspentOutputs {
		if !b.isEligibleAutoCoin(ctx, output) {
			continue
		}

		pkScript := output.PkScript
		witnessOutputs = append(witnessOutputs, &lnwallet.Utxo{
			AddressType:   witnessAddressType(pkScript),
			Value:         output.Amount,
			PkScript:      pkScript,
			OutPoint:      output.OutPoint,
			Confirmations: int64(output.Confirmations),
		})
	}

	return witnessOutputs, nil
}

// mapRpcclientError maps an error from the `btcwallet/chain` package to
// defined error in this package.
//
// NOTE: we are mapping the errors returned from `sendrawtransaction` RPC or
// the reject reason from `testmempoolaccept` RPC.
func mapRpcclientError(err error) error {
	// If we failed to publish the tx, check whether we got an error of
	// known type.
	switch {
	// If the wallet reports a double spend, convert it to our internal
	// ErrDoubleSpend and return.
	case errors.Is(err, chain.ErrMempoolConflict),
		errors.Is(err, chain.ErrMissingInputs),
		errors.Is(err, chain.ErrTxAlreadyKnown),
		errors.Is(err, chain.ErrTxAlreadyConfirmed):

		return lnwallet.ErrDoubleSpend

	// If the wallet reports that fee requirements for accepting the tx
	// into mempool are not met, convert it to our internal ErrMempoolFee
	// and return.
	case errors.Is(err, chain.ErrMempoolMinFeeNotMet),
		errors.Is(err, chain.ErrMinRelayFeeNotMet):

		return fmt.Errorf("%w: %v", lnwallet.ErrMempoolFee, err.Error())
	}

	return err
}

// isDefinitiveBroadcastRejection reports whether err represents a definitive
// mempool or relay rejection rather than a transient transport, disabled
// mempool, already-accepted, or readback failure where retained wallet tx
// history should be preserved.
func isDefinitiveBroadcastRejection(err error) bool {
	var rpcErr chain.RPCErr
	if !errors.As(err, &rpcErr) {
		return false
	}

	switch rpcErr {
	case chain.ErrNoMemPool,
		chain.ErrTxAlreadyInMempool,
		chain.ErrTxAlreadyKnown,
		chain.ErrTxAlreadyConfirmed:

		return false
	default:
		return true
	}
}

// cleanupRejectedBroadcast deletes an unconfirmed tx retained by a definitively
// rejected Broadcast attempt, ignoring not-found or already-confirmed states.
func (b *BtcWallet) cleanupRejectedBroadcast(ctx context.Context,
	txHash chainhash.Hash, broadcastErr error) {

	// Gate retained-tx cleanup to definitive relay/mempool rejections
	// rather than transient, disabled-mempool, or already-known errors.
	if !errors.Is(broadcastErr, base.ErrTxRetained) ||
		!isDefinitiveBroadcastRejection(broadcastErr) {

		return
	}

	err := b.wallet.DeleteUnconfirmedTx(ctx, txHash)
	if err != nil && !errors.Is(err, base.ErrTxNotFound) &&
		!errors.Is(err, base.ErrTxNotUnconfirmed) {

		log.Errorf("Unable to delete unconfirmed tx %v: %v", txHash,
			err)
	}
}

// PublishTransaction performs cursory validation (dust checks, etc), then
// finally broadcasts the passed transaction to the Bitcoin network.
func (b *BtcWallet) PublishTransaction(tx *wire.MsgTx, label string) error {
	ctx := context.Background()
	txHash := tx.TxHash()

	// Snapshot whether the wallet already tracks this tx as published and
	// unmined before Broadcast, because Broadcast persists the tx first
	// and returns ErrTxRetained on relay rejection; rollback cleanup must
	// delete only records newly created by this attempt.
	existing, getErr := b.wallet.GetTx(ctx, txHash)
	if getErr != nil && !errors.Is(getErr, base.ErrTxNotFound) {
		return getErr
	}

	hadTrackedUnminedTx := getErr == nil && existing.Block == nil &&
		existing.Status == base.TxStatusPublished

	err := b.wallet.Broadcast(ctx, tx, label)
	if err != nil {
		if !hadTrackedUnminedTx {
			b.cleanupRejectedBroadcast(ctx, txHash, err)
		}

		return mapRpcclientError(err)
	}

	// Preserve master's label persistence when mempool preflight reported
	// the tx already known or already confirmed and Broadcast returned
	// early before storing the label.
	if label != "" {
		detail, getErr := b.wallet.GetTx(ctx, txHash)
		if getErr != nil {
			if errors.Is(getErr, base.ErrTxNotFound) {
				return nil
			}

			return getErr
		}
		if detail.Label != label {
			err := b.wallet.LabelTx(ctx, txHash, label)
			if err != nil && !errors.Is(err, base.ErrTxNotFound) {
				return err
			}
		}
	}

	return nil
}

// neutrinoBroadcastMsg is the PackageMsg returned by the neutrino best-effort
// path. It is deliberately not "success": a neutrino light client has no
// mempool, so it cannot confirm the package was accepted. It broadcasts the
// txns and reports them as broadcast-but-unverified, which callers must treat
// as an unverified relay attempt, not a package-accept verdict.
const neutrinoBroadcastMsg = "broadcast-unverified"

// SubmitPackage submits a package of related transactions (topologically
// sorted, parents first and child last) for atomic validation and acceptance.
//
// Only the bitcoind backend performs real package submission, via the node's
// submitpackage RPC, which lets a zero-fee v3/TRUC parent be accepted via its
// fee-paying CPFP child (which sendrawtransaction rejects on its own). The
// btcd backend has no submitpackage handler and returns ErrUnimplemented.
//
// A neutrino light client has no mempool and cannot validate or atomically
// accept a package. As a best effort it broadcasts each transaction
// individually over the P2P network and relies on a peer's 1p1c package relay
// to assemble them. The returned PackageMsg is deliberately not "success": a
// light client cannot confirm acceptance, so callers must treat the result as
// an unverified broadcast rather than a package-accept verdict.
func (b *BtcWallet) SubmitPackage(txns []*wire.MsgTx,
	maxFeeRate *chainfee.SatPerVByte) (*btcjson.SubmitPackageResult,
	error) {

	if b.chain.BackEnd() == "neutrino" {
		// The best-effort neutrino broadcast goes through plain
		// SendRawTransaction, which cannot enforce a fee-rate ceiling,
		// so reject a caller-provided limit rather than silently
		// ignoring it and giving a false sense of protection.
		if maxFeeRate != nil {
			return nil, fmt.Errorf("max fee rate is not " +
				"supported for neutrino package broadcast")
		}

		for i, tx := range txns {
			if err := b.PublishTransaction(tx, ""); err != nil {
				return nil, fmt.Errorf("unable to "+
					"broadcast package tx %d (%v): %w",
					i, tx.TxHash(), err)
			}
		}

		results := make(
			map[string]btcjson.SubmitPackageTxResult, len(txns),
		)
		for _, tx := range txns {
			results[tx.WitnessHash().String()] =
				btcjson.SubmitPackageTxResult{TxID: tx.TxHash()}
		}

		return &btcjson.SubmitPackageResult{
			PackageMsg: neutrinoBroadcastMsg,
			TxResults:  results,
		}, nil
	}

	// bitcoind's submitpackage maxfeerate is expressed in BTC/kvB, so map
	// the optional sat/vByte ceiling onto it. A nil ceiling leaves the node
	// default unchanged; an explicit 0 disables the limit.
	var maxFeeRateBTCPerKvB *float64
	if maxFeeRate != nil {
		btcPerKvB := satPerVByteToBTCPerKvB(*maxFeeRate)
		maxFeeRateBTCPerKvB = &btcPerKvB
	}

	return b.chain.SubmitPackage(txns, maxFeeRateBTCPerKvB)
}

// vBytesPerKvB is the number of virtual bytes in a kilo-virtual-byte, used to
// convert a sat/vByte fee rate into the per-kvB unit bitcoind expects.
const vBytesPerKvB = 1000

// satPerVByteToBTCPerKvB converts a sat/vByte fee rate into the BTC/kvB unit
// expected by bitcoind's submitpackage maxfeerate argument: 1 sat/vByte is
// 1000 sat/kvB, and SatoshiPerBitcoin sats make a BTC, so
// BTC/kvB = sat/vByte * 1000 / SatoshiPerBitcoin.
//
// NOTE: the sat/vByte input is integer, so only whole-sat/vByte ceilings are
// expressible, and very large values lose precision once the float64 product
// exceeds 2^53.
func satPerVByteToBTCPerKvB(rate chainfee.SatPerVByte) float64 {
	return float64(rate) * vBytesPerKvB / btcutil.SatoshiPerBitcoin
}

// LabelTransaction adds a label to a transaction. If the tx already
// has a label, this call will fail unless the overwrite parameter
// is set. Labels must not be empty, and they are limited to 500 chars.
//
// Note: it is part of the WalletController interface.
func (b *BtcWallet) LabelTransaction(hash chainhash.Hash, label string,
	overwrite bool) error {

	if len(label) == 0 {
		return wtxmgr.ErrEmptyLabel
	}

	ctx := context.Background()
	if !overwrite {
		detail, err := b.wallet.GetTx(ctx, hash)
		if err != nil {
			if errors.Is(err, base.ErrTxNotFound) {
				return base.ErrUnknownTransaction
			}

			return err
		}
		if detail.Label != "" {
			return base.ErrTxLabelExists
		}
	}

	err := b.wallet.LabelTx(ctx, hash, label)
	if errors.Is(err, base.ErrTxNotFound) {
		return base.ErrUnknownTransaction
	}

	return err
}

// walletTxDetailToLnwallet converts a managed wallet.TxDetail into an
// lnwallet.TransactionDetail.
func walletTxDetailToLnwallet(
	detail *base.TxDetail) *lnwallet.TransactionDetail {

	outputs := make([]lnwallet.OutputDetail, len(detail.Outputs))
	for i, o := range detail.Outputs {
		outputs[i] = lnwallet.OutputDetail{
			OutputType:   o.Type,
			Addresses:    o.Addresses,
			PkScript:     o.PkScript,
			OutputIndex:  o.Index,
			Value:        o.Amount,
			IsOurAddress: o.IsOurs,
		}
	}

	prevOuts := make([]lnwallet.PreviousOutPoint, len(detail.PrevOuts))
	for i, p := range detail.PrevOuts {
		prevOuts[i] = lnwallet.PreviousOutPoint{
			OutPoint:    p.OutPoint.String(),
			IsOurOutput: p.IsOurs,
		}
	}

	res := &lnwallet.TransactionDetail{
		Hash:              detail.Hash,
		Value:             detail.Value,
		NumConfirmations:  detail.Confirmations,
		TotalFees:         int64(detail.Fee),
		Timestamp:         detail.ReceivedTime.Unix(),
		OutputDetails:     outputs,
		RawTx:             detail.RawTx,
		Label:             detail.Label,
		PreviousOutpoints: prevOuts,
	}
	if detail.Block != nil {
		hashCopy := detail.Block.Hash
		res.BlockHash = &hashCopy
		res.BlockHeight = detail.Block.Height
		res.Timestamp = detail.Block.Timestamp
	}

	return res
}

// GetTransactionDetails returns details of a transaction given its
// transaction hash.
func (b *BtcWallet) GetTransactionDetails(
	txHash *chainhash.Hash) (*lnwallet.TransactionDetail, error) {

	detail, err := b.wallet.GetTx(context.Background(), *txHash)
	if err != nil {
		if errors.Is(err, base.ErrTxNotFound) {
			return nil, fmt.Errorf("%w: txid %v", base.ErrNoTx,
				txHash)
		}

		return nil, err
	}

	return walletTxDetailToLnwallet(detail), nil
}

// transactionDetailsPage applies the requested offset and limit to a set of
// transaction details. A zero limit means that all remaining transactions are
// returned.
func transactionDetailsPage(txDetails []*lnwallet.TransactionDetail,
	indexOffset, maxTransactions uint32) ([]*lnwallet.TransactionDetail,
	uint64, uint64) {

	total := uint64(len(txDetails))
	first := uint64(indexOffset)
	if first >= total {
		return []*lnwallet.TransactionDetail{}, 0, 0
	}

	end := total
	if maxTransactions != 0 {
		// Compare the limit to the remaining count. This avoids adding
		// caller-controlled values before deciding whether to clamp the
		// requested end.
		limit := uint64(maxTransactions)
		remaining := total - first
		if limit < remaining {
			end = first + limit
		}
	}

	// Both bounds are no greater than len(txDetails), so these conversions
	// are safe on both 32-bit and 64-bit platforms.
	page := txDetails[int(first):int(end)]

	return page, first, end - 1
}

// ListTransactionDetails returns a list of all transactions which are relevant
// to the wallet over [startHeight;endHeight].
//
// This is a part of the WalletController interface.
func (b *BtcWallet) ListTransactionDetails(startHeight, endHeight int32,
	accountFilter string, indexOffset uint32,
	maxTransactions uint32) ([]*lnwallet.TransactionDetail, uint64, uint64,
	error) {

	ctx := context.Background()
	txns, err := b.wallet.ListTxns(ctx, base.TxQuery{
		StartHeight: startHeight,
		EndHeight:   endHeight,
		Account:     accountFilter,
	})
	if err != nil {
		return nil, 0, 0, err
	}

	txDetails := make([]*lnwallet.TransactionDetail, 0, len(txns))
	for _, tx := range txns {
		if tx.Status != base.TxStatusPublished {
			continue
		}
		txDetails = append(txDetails, walletTxDetailToLnwallet(tx))
	}

	page, firstIndex, lastIndex := transactionDetailsPage(
		txDetails, indexOffset, maxTransactions,
	)

	return page, firstIndex, lastIndex, nil
}

// txSubscriptionClient adapts Wallet.SubscribeTxns events to the two-channel
// lnwallet.TransactionSubscription interface.
type txSubscriptionClient struct {
	events       <-chan *base.TxEvent
	cancelStream func()

	confirmed   chan *lnwallet.TransactionDetail
	unconfirmed chan *lnwallet.TransactionDetail

	wg   sync.WaitGroup
	quit chan struct{}
	once sync.Once
}

// ConfirmedTransactions returns a channel which will be sent on as new
// relevant transactions are confirmed.
func (t *txSubscriptionClient) ConfirmedTransactions() chan *lnwallet.
	TransactionDetail {

	return t.confirmed
}

// UnconfirmedTransactions returns a channel which will be sent on as
// new relevant transactions are seen within the network.
func (t *txSubscriptionClient) UnconfirmedTransactions() chan *lnwallet.
	TransactionDetail {

	return t.unconfirmed
}

// Cancel finalizes the subscription, cleaning up any resources allocated.
func (t *txSubscriptionClient) Cancel() {
	t.once.Do(func() {
		close(t.quit)
		t.cancelStream()
		t.wg.Wait()
	})
}

// forwardTxDetail deduplicates repeated Wallet.SubscribeTxns observations for
// the same unconfirmed or block-confirmed state and forwards state transitions
// onto the subscription channels. It returns false when t.quit closes.
func (t *txSubscriptionClient) forwardTxDetail(
	detail *lnwallet.TransactionDetail,
	seenUnconfirmed map[chainhash.Hash]struct{},
	seenConfirmed map[chainhash.Hash]chainhash.Hash) bool {

	if detail.BlockHash != nil {
		// Defer confirmed delivery if a block-attached observation was
		// recorded above the wallet's current synced checkpoint; it has
		// zero confirmations until the checkpoint catches up.
		if detail.NumConfirmations <= 0 {
			return true
		}

		prevBlock, seen := seenConfirmed[detail.Hash]
		if seen && prevBlock == *detail.BlockHash {
			return true
		}

		delete(seenUnconfirmed, detail.Hash)
		seenConfirmed[detail.Hash] = *detail.BlockHash

		select {
		case t.confirmed <- detail:
			return true
		case <-t.quit:
			return false
		}
	}

	if _, seen := seenUnconfirmed[detail.Hash]; seen {
		return true
	}

	delete(seenConfirmed, detail.Hash)
	seenUnconfirmed[detail.Hash] = struct{}{}

	select {
	case t.unconfirmed <- detail:
		return true
	case <-t.quit:
		return false
	}
}

// notificationProxier forwards Wallet.SubscribeTxns events onto the confirmed
// and unconfirmed notification channels while deduplicating repeated
// observations of the same tx state.
func (t *txSubscriptionClient) notificationProxier() {
	defer t.wg.Done()

	seenUnconfirmed := make(map[chainhash.Hash]struct{})
	seenConfirmed := make(map[chainhash.Hash]chainhash.Hash)

	for {
		select {
		case txEvent, ok := <-t.events:
			if !ok {
				return
			}

			detail := walletTxDetailToLnwallet(txEvent.Detail)
			if !t.forwardTxDetail(
				detail, seenUnconfirmed, seenConfirmed,
			) {

				return
			}

		case <-t.quit:
			return
		}
	}
}

// SubscribeTransactions returns a TransactionSubscription client which
// is capable of receiving async notifications as new transactions
// related to the wallet are seen within the network, or found in
// blocks.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) SubscribeTransactions() (lnwallet.TransactionSubscription,
	error) {

	events, cancel, err := b.wallet.SubscribeTxns(context.Background())
	if err != nil {
		return nil, err
	}

	txClient := &txSubscriptionClient{
		events:       events,
		cancelStream: cancel,
		confirmed:    make(chan *lnwallet.TransactionDetail, 64),
		unconfirmed:  make(chan *lnwallet.TransactionDetail, 64),
		quit:         make(chan struct{}),
	}
	txClient.wg.Add(1)
	go txClient.notificationProxier()

	return txClient, nil
}

// checkWalletSynced evaluates whether a wallet sync snapshot reports live tip
// sync within the 2-hour freshness window. When the wallet already has a
// committed block timestamp it uses that directly without issuing redundant
// chain RPCs, falling back to querying the chain backend only when the wallet
// has not yet recorded a valid block timestamp.
//
// The returned timestamp is therefore that of the wallet's last committed
// block whenever there is one. The snapshot doesn't tell a wallet that lags
// behind a synced chain backend apart from one whose chain backend is still
// syncing itself, so the wallet's timestamp is reported in both cases.
func checkWalletSynced(info *base.SyncInfo,
	chainSrc chain.Interface) (bool, int64, error) {

	// The wallet commits the timestamp of the block header along with its
	// sync tip. That timestamp can be missing, for instance while no block
	// has been committed yet. It's then either the zero time, whose Unix
	// time is negative, or the Unix epoch.
	syncState := info.SyncedTo
	hasTimestamp := syncState.Timestamp.Unix() > 0

	if !info.Synced {
		if hasTimestamp {
			return false, syncState.Timestamp.Unix(), nil
		}

		// Without a committed block, the chain tip is all we can report
		// progress with. Unlike the wallet's own timestamp, this needs
		// two consecutive calls to observe the same chain tip, which
		// isn't guaranteed if the backend is a set of nodes behind a
		// load balancer. This is only reachable until the wallet has
		// committed its first block.
		bestHash, _, err := chainSrc.GetBestBlock()
		if err != nil {
			return false, 0, err
		}
		bestHeader, err := chainSrc.GetBlockHeader(bestHash)
		if err != nil {
			return false, 0, err
		}

		return false, bestHeader.Timestamp.Unix(), nil
	}

	tipTimestamp := syncState.Timestamp
	if !hasTimestamp {
		blockHeader, err := chainSrc.GetBlockHeader(&syncState.Hash)
		if err != nil {
			return false, 0, err
		}
		tipTimestamp = blockHeader.Timestamp
	}

	bestTimestamp := tipTimestamp.Unix()
	if tipTimestamp.Before(time.Now().Add(-walletSyncTipMaxAge)) {
		return false, bestTimestamp, nil
	}

	return true, bestTimestamp, nil
}

// IsSynced returns a boolean indicating if from the PoV of the wallet, it has
// fully synced to the current best block in the main chain.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) IsSynced() (bool, int64, error) {
	// Use non-blocking SyncInfo plus the 2-hour freshness check instead of
	// WaitForSync, which blocks until ready and returns neither tip status
	// nor timestamp.
	info, err := b.wallet.SyncInfo(context.Background())
	if err != nil {
		return false, 0, err
	}

	return checkWalletSynced(info, b.chain)
}

// WaitForSync waits for the managed wallet's live readiness. Neutrino also
// needs lnd's stricter freshness gate before daemon startup can continue.
// Live-ready wallets apply newly arriving blocks asynchronously.
func (b *BtcWallet) WaitForSync(ctx context.Context) error {
	client, ok := b.chain.(*chain.NeutrinoClient)
	if !ok {
		return b.wallet.WaitForSync(ctx)
	}

	// NewNeutrinoClient installs the active service. A custom client may
	// supply an interface implementation without this block feed.
	service, ok := client.CS.(*neutrino.ChainService)
	if !ok {
		return errors.New("Neutrino tip feed unavailable")
	}

	source := &neutrino.RescanChainSource{ChainService: service}

	// A wallet can stop while Neutrino continues serving a stale tip.
	// Use the transaction stream's closure to observe wallet shutdown.
	txs, cancel, err := b.wallet.SubscribeTxns(ctx)
	if err != nil {
		return err
	}
	defer cancel()

	return waitForNeutrinoSync(ctx, source, b.wallet.WaitForSync, txs)
}

// hasCommittedBlock reports whether the managed wallet's local tip has
// committed target block (height, hash). Strictly higher heights pass
// immediately so back-to-back blocks do not stall waiting on historical
// chain lookups.
func (b *BtcWallet) hasCommittedBlock(ctx context.Context, height int32,
	hash chainhash.Hash) (bool, error) {

	info, err := b.wallet.Info(ctx)
	if err != nil {
		return false, err
	}

	tip := info.SyncedTo
	if tip.Height > height {
		return true, nil
	}

	return tip.Height == height && tip.Hash == hash, nil
}

// WaitForBlock blocks until the managed wallet's synced tip reaches
// (height, hash) or advances past height, or until ctx is canceled.
//
// TODO(yy): remove this temporary polling workaround once the unified wallet
// chain-notifier reader lands (btcwallet-sql-roadmap task 496).
//
// This is a part of the WalletController interface.
func (b *BtcWallet) WaitForBlock(ctx context.Context, height int32,
	hash chainhash.Hash) error {

	if err := ctx.Err(); err != nil {
		return err
	}

	// Check immediately before allocating a timer when the wallet has
	// already committed the block.
	committed, err := b.hasCommittedBlock(ctx, height, hash)
	if err != nil {
		return err
	}
	if committed {
		return nil
	}

	pollInterval := walletBlockSyncInitialPollInterval
	timer := time.NewTimer(pollInterval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()

		case <-timer.C:
			committed, err := b.hasCommittedBlock(ctx, height, hash)
			if err != nil {
				return err
			}
			if committed {
				return nil
			}

			pollInterval = min(
				pollInterval*2, walletBlockSyncMaxPollInterval,
			)
			timer.Reset(pollInterval)
		}
	}
}

// waitForNeutrinoSync waits for a fresh filter-ready tip and live wallet
// readiness. The chain notifier starts later, so use Neutrino's own feed.
func waitForNeutrinoSync(ctx context.Context, source neutrino.ChainSource,
	waitForWallet func(context.Context) error,
	txs <-chan *base.TxEvent) error {

	// Subscribe before taking the snapshot so a fresh tip arriving while
	// we read it will also be delivered by the subscription.
	sub, err := source.Subscribe(0)
	if err != nil {
		return fmt.Errorf("subscribe to Neutrino tip: %w", err)
	}
	defer sub.Cancel()

	tip, err := source.BestBlock()
	if err != nil {
		return fmt.Errorf("read Neutrino tip: %w", err)
	}

	for {
		if time.Since(tip.Timestamp) <= walletSyncTipMaxAge {
			// Ask for wallet readiness after the freshness wait.
			if err = waitForWallet(ctx); err != nil {
				return err
			}

			// A disconnect during readiness can restore a stale
			// parent before startup can resume.
			tip, err = source.BestBlock()
			if err != nil {
				return fmt.Errorf("read Neutrino tip: %w", err)
			}
			if time.Since(tip.Timestamp) <= walletSyncTipMaxAge {
				return nil
			}
		}

		select {
		case <-ctx.Done():
			return ctx.Err()

		case _, ok := <-txs:
			if !ok {
				// Context cancellation also closes the stream.
				if err := ctx.Err(); err != nil {
					return err
				}

				return base.ErrWalletStopped
			}

		case event, ok := <-sub.Notifications:
			if !ok {
				return errors.New("Neutrino tip stream closed")
			}

			// A buffered connect can outlive its block, so read
			// the current tip when a notification appears fresh.
			tipAge := time.Since(event.ChainTip().Timestamp)
			if tipAge > walletSyncTipMaxAge {
				continue
			}
			tip, err = source.BestBlock()
			if err != nil {
				return fmt.Errorf("read Neutrino tip: %w", err)
			}
		}
	}
}

// GetRecoveryInfo returns a boolean indicating whether the wallet is started
// in recovery mode and a progress ratio in [0, 1].
//
// This is a part of the WalletController interface.
func (b *BtcWallet) GetRecoveryInfo() (bool, float64, error) {
	isRecoveryMode := true
	progress := float64(0)

	// A zero value in RecoveryWindow indicates there is no trigger of
	// recovery mode.
	if b.cfg.RecoveryWindow == 0 {
		return false, progress, nil
	}

	info, err := b.wallet.Info(context.Background())
	if err != nil {
		return isRecoveryMode, progress, err
	}

	birthdayBlock := info.BirthdayBlock
	syncState := info.SyncedTo

	_, bestHeight, err := b.chain.GetBestBlock()
	if err != nil {
		return isRecoveryMode, progress, err
	}

	// The birthday block height might be greater than the current synced
	// height in a newly restored wallet, and might be greater than the
	// chain tip if a rollback happens. In that case, we will return zero
	// progress here.
	if syncState.Height < birthdayBlock.Height ||
		bestHeight < birthdayBlock.Height {

		return isRecoveryMode, progress, nil
	}

	// progress is the ratio of the [number of blocks processed] over the
	// [total number of blocks] needed in a recovery mode, ranging from 0
	// to 1, where:
	// - total number of blocks is the current chain's best height minus
	//   the wallet's birthday height plus 1.
	// - number of blocks processed is the wallet's synced height minus its
	//   birthday height plus 1.
	// - If the wallet is born very recently, bestHeight can equal
	//   birthdayBlock.Height, and recovery finishes immediately.
	progress = float64(syncState.Height-birthdayBlock.Height+1) /
		float64(bestHeight-birthdayBlock.Height+1)

	return isRecoveryMode, progress, nil
}

// Birthday returns the birthday of the wallet's master key, meaning the
// earliest time at which keys derived from that master key could have been
// used.
//
// This is a part of the WalletController interface.
func (b *BtcWallet) Birthday() time.Time {
	info, err := b.wallet.Info(context.Background())
	if err != nil {
		log.Warnf("Unable to fetch wallet info for birthday: %v", err)

		return time.Time{}
	}

	return info.Birthday
}

// FetchTx attempts to fetch a transaction in the wallet's database identified
// by the passed transaction hash. If the transaction can't be found, then a
// nil pointer is returned.
func (b *BtcWallet) FetchTx(txHash chainhash.Hash) (*wire.MsgTx, error) {
	detail, err := b.wallet.GetTx(context.Background(), txHash)
	if err != nil {
		// Honor the WalletController.FetchTx contract by mapping a
		// missing wallet tx record to (nil, nil) instead of surfacing
		// btcwallet's ErrTxNotFound sentinel.
		if errors.Is(err, base.ErrTxNotFound) {
			return nil, nil
		}

		return nil, err
	}

	msgTx := wire.NewMsgTx(2)
	if err := msgTx.Deserialize(bytes.NewReader(detail.RawTx)); err != nil {
		return nil, err
	}

	return msgTx, nil
}

// RemoveDescendants attempts to remove any transaction from the wallet's tx
// store (that may be unconfirmed) that spends outputs created by the passed
// transaction.
func (b *BtcWallet) RemoveDescendants(tx *wire.MsgTx) error {
	err := b.wallet.DeleteUnconfirmedTx(context.Background(), tx.TxHash())
	if errors.Is(err, base.ErrTxNotFound) ||
		errors.Is(err, base.ErrTxNotUnconfirmed) {

		return nil
	}

	return err
}

// CheckMempoolAcceptance checks the mempool acceptance of a tx via the managed
// wallet's chain backend.
func (b *BtcWallet) CheckMempoolAcceptance(tx *wire.MsgTx) error {
	return b.wallet.CheckMempoolAcceptance(context.Background(), tx)
}
