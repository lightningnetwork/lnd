package keychain

import (
	"context"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
)

const (
	// CoinTypeBitcoin specifies the BIP44 coin type for Bitcoin key
	// derivation.
	CoinTypeBitcoin uint32 = 0

	// CoinTypeTestnet specifies the BIP44 coin type for all testnet key
	// derivation.
	CoinTypeTestnet = 1
)

var (
	// lightningAddrSchema is the scope addr schema for all keys that we
	// derive. We'll treat them all as p2wkh addresses, as atm we must
	// specify a particular type.
	lightningAddrSchema = waddrmgr.ScopeAddrSchema{
		ExternalAddrType: waddrmgr.WitnessPubKey,
		InternalAddrType: waddrmgr.WitnessPubKey,
	}
)

// safeKeyRingWallet defines the non-key-exporting wallet capabilities needed
// by BtcWalletKeyRing.
type safeKeyRingWallet interface {
	wallet.AccountManager
	wallet.Signer

	AllocateNextKey(ctx context.Context, selector wallet.AccountSelector,
		internal bool) (*wallet.AllocatedKey, error)
	IsWatchOnly() bool
}

// KeyRingWallet defines the managed wallet capabilities required by
// BtcWalletKeyRing, separating standard signing from raw private-key export.
type KeyRingWallet interface {
	safeKeyRingWallet
	wallet.UnsafeSigner
}

// BtcWalletKeyRing is an implementation of both the KeyRing and SecretKeyRing
// interfaces backed by a managed btcwallet Wallet instance. All derivations
// use purpose 1017 under the wallet's root seed or imported account XPubs.
type BtcWalletKeyRing struct {
	// wallet is the safe subset of the managed btcwallet instance used for
	// public derivation, account creation, ECDH, and digest signing.
	wallet safeKeyRingWallet

	// unsafeSigner isolates raw private-key export strictly for
	// DerivePrivKey callers.
	unsafeSigner wallet.UnsafeSigner

	// chainKeyScope defines the purpose and coin type to be used when
	// generating keys for this keyring.
	chainKeyScope waddrmgr.KeyScope
}

// NewBtcWalletKeyRing creates a new implementation of the
// keychain.SecretKeyRing interface backed by a managed btcwallet Wallet.
//
// NOTE: Spendable wallets MUST be unlocked before invoking private-key
// operations on the returned key ring.
func NewBtcWalletKeyRing(w KeyRingWallet, coinType uint32) SecretKeyRing {
	chainKeyScope := waddrmgr.KeyScope{
		Purpose: BIP0043Purpose,
		Coin:    coinType,
	}

	return &BtcWalletKeyRing{
		wallet:        w,
		unsafeSigner:  w,
		chainKeyScope: chainKeyScope,
	}
}

// lightningAccountName returns the canonical wallet account name for a
// purpose-1017 Lightning key-family account number. Account 0
// (KeyFamilyMultiSig) uses waddrmgr.DefaultAccountName ("default") and all
// higher families use "act:<account>".
func lightningAccountName(account uint32) string {
	if account == uint32(KeyFamilyMultiSig) {
		return waddrmgr.DefaultAccountName
	}

	return fmt.Sprintf("act:%v", account)
}

// IsAccountNotFoundErr reports whether err indicates a missing account or key
// scope across managed wallet and legacy waddrmgr sentinels.
//
// TODO(yy): remove the legacy waddrmgr sentinel checks once kvdb is deprecated
// and keep wallet.ErrAccountNotFound.
func IsAccountNotFoundErr(err error) bool {
	return errors.Is(err, wallet.ErrAccountNotFound) ||
		waddrmgr.IsError(err, waddrmgr.ErrAccountNotFound) ||
		waddrmgr.IsError(err, waddrmgr.ErrScopeNotFound)
}

// EnsureLightningAccount idempotently creates the purpose-1017 Lightning
// key-family account on w with NoChainSync enabled, ignoring duplicate-account
// errors across SQL and legacy KVDB backends.
func EnsureLightningAccount(ctx context.Context, w wallet.AccountManager,
	chainKeyScope waddrmgr.KeyScope, account uint32) error {

	acctNum := wallet.AccountNumber(account)
	schema := lightningAddrSchema
	_, err := w.NewAccount(ctx, wallet.NewAccountParams{
		Scope:         chainKeyScope,
		AddrSchema:    &schema,
		Name:          lightningAccountName(account),
		AccountNumber: &acctNum,
		NoChainSync:   true,
	})
	// Check the legacy waddrmgr duplicate sentinel for KVDB.
	// TODO(yy): remove it once kvdb is deprecated.
	if err != nil && !errors.Is(err, wallet.ErrAccountAlreadyExists) &&
		!waddrmgr.IsError(err, waddrmgr.ErrDuplicateAccount) {

		return err
	}

	return nil
}

// EnsureLightningAccounts idempotently creates purpose-1017 Lightning
// key-family accounts 0..maxAccount on w with NoChainSync enabled in a single
// batched call.
func EnsureLightningAccounts(ctx context.Context, w wallet.AccountManager,
	chainKeyScope waddrmgr.KeyScope, maxAccount uint32) error {

	accounts := make([]wallet.BatchAccount, 0, maxAccount+1)
	for acct := uint32(0); acct <= maxAccount; acct++ {
		accounts = append(accounts, wallet.BatchAccount{
			Name:          lightningAccountName(acct),
			AccountNumber: wallet.AccountNumber(acct),
		})
	}

	schema := lightningAddrSchema
	_, err := w.NewBatchAccounts(ctx, wallet.NewBatchAccountsParams{
		Scope:       chainKeyScope,
		AddrSchema:  &schema,
		Accounts:    accounts,
		NoChainSync: true,
	})

	return err
}

// accountSelector returns the portable account selector for keyFam under the
// Lightning key scope.
func (b *BtcWalletKeyRing) accountSelector(
	keyFam KeyFamily) wallet.AccountSelector {

	return wallet.NewAccountSelectorByNumber(
		b.chainKeyScope, wallet.AccountNumber(keyFam),
	)
}

// WatchOnlyAccountName returns the persisted legacy watch-only account name
// for account under scope. Pre-upgrade watch-only wallets store account zero
// as "default" and higher accounts as "<scope>/<index>'".
func WatchOnlyAccountName(scope waddrmgr.KeyScope, account uint32) string {
	if account == 0 {
		return waddrmgr.DefaultAccountName
	}

	return fmt.Sprintf("%s/%d'", scope.String(), account)
}

// watchOnlyAccountSelector returns the legacy watch-only account selector for
// keyFam by name. Pre-upgrade watch-only wallets import purpose-1017 accounts
// as "default" (family 0) or "<scope>/<index>'" without recording a managed
// AccountNumber.
func (b *BtcWalletKeyRing) watchOnlyAccountSelector(
	keyFam KeyFamily) wallet.AccountSelector {

	name := WatchOnlyAccountName(b.chainKeyScope, uint32(keyFam))
	return wallet.NewAccountSelectorByName(b.chainKeyScope, name)
}

// LightningBIP32Path constructs the full BIP-32 path for keyLoc under
// chainKeyScope.
func LightningBIP32Path(chainKeyScope waddrmgr.KeyScope,
	keyLoc KeyLocator) wallet.BIP32Path {

	return wallet.BIP32Path{
		KeyScope: chainKeyScope,
		DerivationPath: waddrmgr.DerivationPath{
			InternalAccount: uint32(keyLoc.Family),
			Account:         uint32(keyLoc.Family),
			Branch:          0,
			Index:           keyLoc.Index,
		},
	}
}

// bip32Path constructs the full BIP-32 path for keyLoc under the Lightning key
// scope.
func (b *BtcWalletKeyRing) bip32Path(keyLoc KeyLocator) wallet.BIP32Path {
	return LightningBIP32Path(b.chainKeyScope, keyLoc)
}

// derivePubKey derives the external public key at (keyFam, index) by numbered
// account lookup, falling back to legacy watch-only account names on watch-only
// wallets or creating the purpose-1017 account on demand when createMissing is
// true.
func (b *BtcWalletKeyRing) derivePubKey(ctx context.Context, keyFam KeyFamily,
	index uint32, createMissing bool) (*btcec.PublicKey, error) {

	params := wallet.DerivePubKeyParams{
		Account: b.accountSelector(keyFam),
		Branch:  0,
		Index:   index,
	}
	pubKey, err := b.wallet.DerivePubKey(ctx, params)

	// Startup creates purpose-1017 families 0..255; this create-on-miss
	// path only provisions custom families above
	// maxLightningKeyFamilyAccount (matching master's
	// createAccountIfNotExists), while watch-only wallets fall back to
	// legacy names.
	if IsAccountNotFoundErr(err) {
		if b.wallet.IsWatchOnly() {
			params.Account = b.watchOnlyAccountSelector(keyFam)
			return b.wallet.DerivePubKey(ctx, params)
		}
		if !createMissing {
			return nil, err
		}

		ensureErr := EnsureLightningAccount(
			ctx, b.wallet, b.chainKeyScope, uint32(keyFam),
		)
		if ensureErr != nil {
			return nil, ensureErr
		}

		pubKey, err = b.wallet.DerivePubKey(ctx, params)
	}

	return pubKey, err
}

// DeriveNextKey attempts to derive the *next* key within the key family
// (account in BIP43) specified. This method should return the next external
// child within this branch.
//
// NOTE: This is part of the keychain.KeyRing interface.
func (b *BtcWalletKeyRing) DeriveNextKey(
	keyFam KeyFamily) (KeyDescriptor, error) {

	ctx := context.Background()
	selector := b.accountSelector(keyFam)
	alloc, err := b.wallet.AllocateNextKey(ctx, selector, false)

	// Startup creates purpose-1017 families 0..255; this create-on-miss
	// path only provisions custom families above
	// maxLightningKeyFamilyAccount (matching master's
	// createAccountIfNotExists), while watch-only wallets fall back to
	// legacy names.
	if IsAccountNotFoundErr(err) {
		switch {
		case b.wallet.IsWatchOnly():
			selector = b.watchOnlyAccountSelector(keyFam)

		default:
			ensureErr := EnsureLightningAccount(
				ctx, b.wallet, b.chainKeyScope, uint32(keyFam),
			)
			if ensureErr != nil {
				return KeyDescriptor{}, ensureErr
			}
		}

		alloc, err = b.wallet.AllocateNextKey(ctx, selector, false)
	}
	if err != nil {
		return KeyDescriptor{}, err
	}

	return KeyDescriptor{
		PubKey: alloc.PubKey,
		KeyLocator: KeyLocator{
			Family: keyFam,
			Index:  alloc.Index,
		},
	}, nil
}

// DeriveKey attempts to derive an arbitrary key specified by the passed
// KeyLocator. This may be used in several recovery scenarios, or when manually
// rotating something like our current default node key.
//
// NOTE: This is part of the keychain.KeyRing interface.
func (b *BtcWalletKeyRing) DeriveKey(
	keyLoc KeyLocator) (KeyDescriptor, error) {

	pubKey, err := b.derivePubKey(
		context.Background(), keyLoc.Family, keyLoc.Index, true,
	)
	if err != nil {
		return KeyDescriptor{}, err
	}

	return KeyDescriptor{
		KeyLocator: keyLoc,
		PubKey:     pubKey,
	}, nil
}

// resolveKeyLocator resolves the target KeyLocator for keyDesc, scanning the
// family's external branch up to MaxKeyRangeScan when only a target PubKey and
// family are supplied.
func (b *BtcWalletKeyRing) resolveKeyLocator(ctx context.Context,
	keyDesc KeyDescriptor, createMissing bool) (KeyLocator, error) {

	if keyDesc.PubKey == nil || keyDesc.Index > 0 {
		return keyDesc.KeyLocator, nil
	}

	for i := range MaxKeyRangeScan {
		idx := uint32(i)
		pubKey, err := b.derivePubKey(
			ctx, keyDesc.Family, idx, createMissing,
		)
		if err != nil {
			return KeyLocator{}, err
		}

		if pubKey.IsEqual(keyDesc.PubKey) {
			return KeyLocator{
				Family: keyDesc.Family,
				Index:  idx,
			}, nil
		}
	}

	return KeyLocator{}, ErrCannotDerivePrivKey
}

// DerivePrivKey attempts to derive the private key that corresponds to the
// passed key descriptor.
//
// NOTE: This is part of the keychain.SecretKeyRing interface.
func (b *BtcWalletKeyRing) DerivePrivKey(keyDesc KeyDescriptor) (
	*btcec.PrivateKey, error) {

	ctx := context.Background()
	keyLoc, err := b.resolveKeyLocator(ctx, keyDesc, true)
	if err != nil {
		return nil, err
	}

	path := b.bip32Path(keyLoc)
	privKey, err := b.unsafeSigner.DerivePrivKey(ctx, path)

	// Startup creates purpose-1017 families 0..255; this create-on-miss
	// path only provisions custom families above
	// maxLightningKeyFamilyAccount on spendable wallets. Watch-only wallets
	// import accounts upfront and cannot derive locally.
	if IsAccountNotFoundErr(err) && !b.wallet.IsWatchOnly() {
		ensureErr := EnsureLightningAccount(
			ctx, b.wallet, b.chainKeyScope, uint32(keyLoc.Family),
		)
		if ensureErr != nil {
			return nil, ensureErr
		}

		privKey, err = b.unsafeSigner.DerivePrivKey(ctx, path)
	}

	return privKey, err
}

// ECDH performs a scalar multiplication (ECDH-like operation) between the
// target key descriptor and remote public key. The output returned will be
// the sha256 of the resulting shared point serialized in compressed format. If
// k is our private key, and P is the public key, we perform the following
// operation:
//
//	sx := k*P s := sha256(sx.SerializeCompressed())
//
// NOTE: This is part of the keychain.ECDHRing interface.
func (b *BtcWalletKeyRing) ECDH(keyDesc KeyDescriptor,
	pub *btcec.PublicKey) ([32]byte, error) {

	ctx := context.Background()
	keyLoc, err := b.resolveKeyLocator(ctx, keyDesc, false)
	if err != nil {
		return [32]byte{}, err
	}

	return b.wallet.ECDH(ctx, b.bip32Path(keyLoc), pub)
}

// SignMessage signs the given message, single or double SHA256 hashing it
// first, with the private key described in the key locator.
//
// NOTE: This is part of the keychain.MessageSignerRing interface.
func (b *BtcWalletKeyRing) SignMessage(keyLoc KeyLocator,
	msg []byte, doubleHash bool) (*ecdsa.Signature, error) {

	ctx := context.Background()

	var digest []byte
	if doubleHash {
		digest = chainhash.DoubleHashB(msg)
	} else {
		digest = chainhash.HashB(msg)
	}

	sig, err := b.wallet.SignDigest(
		ctx, b.bip32Path(keyLoc), &wallet.SignDigestIntent{
			Digest:  digest,
			SigType: wallet.SigTypeECDSA,
		},
	)
	if err != nil {
		return nil, err
	}

	ecdsaSig, ok := sig.(wallet.ECDSASignature)
	if !ok {
		return nil, fmt.Errorf("unexpected signature type %T", sig)
	}

	return ecdsaSig.Signature, nil
}

// SignMessageCompact signs the given message, single or double SHA256 hashing
// it first, with the private key described in the key locator and returns
// the signature in the compact, public key recoverable format.
//
// NOTE: This is part of the keychain.MessageSignerRing interface.
func (b *BtcWalletKeyRing) SignMessageCompact(keyLoc KeyLocator,
	msg []byte, doubleHash bool) ([]byte, error) {

	ctx := context.Background()

	var digest []byte
	if doubleHash {
		digest = chainhash.DoubleHashB(msg)
	} else {
		digest = chainhash.HashB(msg)
	}

	sig, err := b.wallet.SignDigest(
		ctx, b.bip32Path(keyLoc), &wallet.SignDigestIntent{
			Digest:     digest,
			SigType:    wallet.SigTypeECDSA,
			CompactSig: true,
		},
	)
	if err != nil {
		return nil, err
	}

	compactSig, ok := sig.(wallet.CompactSignature)
	if !ok {
		return nil, fmt.Errorf("unexpected signature type %T", sig)
	}

	return []byte(compactSig), nil
}

// SignMessageSchnorr uses the Schnorr signature algorithm to sign the given
// message, single or double SHA256 hashing it first, with the private key
// described in the key locator and the optional tweak applied to the private
// key.
//
// NOTE: This is part of the keychain.MessageSignerRing interface.
func (b *BtcWalletKeyRing) SignMessageSchnorr(keyLoc KeyLocator,
	msg []byte, doubleHash bool, taprootTweak []byte, mulTweak []byte,
	tag []byte) (*schnorr.Signature, error) {

	ctx := context.Background()

	// Validate the slice length before converting to the vault's fixed
	// scalar representation. The constructor validates the scalar range.
	var keyTweak wallet.KeyTweak
	if len(mulTweak) > 0 {
		if len(mulTweak) != 32 {
			return nil, ErrInvalidMulTweak
		}

		mul, err := wallet.NewMulAddTweak(
			[32]byte(mulTweak), [32]byte{},
		)
		if err != nil {
			return nil, fmt.Errorf(
				"%w: %w", ErrInvalidMulTweak, err,
			)
		}
		keyTweak = mul
	}

	// Normalize empty non-nil tweak slices to nil so BIP-341 tweaking is
	// applied only when an explicit tweak was provided.
	var tweak []byte
	if len(taprootTweak) > 0 {
		tweak = taprootTweak
	}

	var digest []byte
	switch {
	case len(tag) > 0:
		taggedHash := chainhash.TaggedHash(tag, msg)
		digest = taggedHash[:]
	case doubleHash:
		digest = chainhash.DoubleHashB(msg)
	default:
		digest = chainhash.HashB(msg)
	}

	sig, err := b.wallet.SignDigest(
		ctx, b.bip32Path(keyLoc), &wallet.SignDigestIntent{
			Digest:       digest,
			SigType:      wallet.SigTypeSchnorr,
			TaprootTweak: tweak,
			Tweak:        keyTweak,
		},
	)
	if err != nil {
		return nil, err
	}

	schnorrSig, ok := sig.(wallet.SchnorrSignature)
	if !ok {
		return nil, fmt.Errorf("unexpected signature type %T", sig)
	}

	return schnorrSig.Signature, nil
}
