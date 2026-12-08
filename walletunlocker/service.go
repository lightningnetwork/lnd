package walletunlocker

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightningnetwork/lnd/aezeed"
	"github.com/lightningnetwork/lnd/chanbackup"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/macaroons"
)

var (
	// ErrUnlockTimeout signals that we did not get the expected unlock
	// message before the timeout occurred.
	ErrUnlockTimeout = errors.New("got no unlock message before timeout")
)

// WalletUnlockParams holds the variables used to parameterize the unlocking of
// lnd's wallet after it has already been created.
type WalletUnlockParams struct {
	// Password is the public and private wallet passphrase.
	Password []byte

	// Birthday specifies the approximate time that this wallet was created.
	// This is used to bound any rescans on startup.
	Birthday time.Time

	// RecoveryWindow specifies the address lookahead when entering recovery
	// mode. A recovery will be attempted if this value is non-zero.
	RecoveryWindow uint32

	// Wallet is the loaded and unlocked Wallet. This is returned
	// from the unlocker service to avoid it being unlocked twice (once in
	// the unlocker service to check if the password is correct and again
	// later when lnd actually uses it). Because unlocking involves scrypt
	// which is resource intensive, we want to avoid doing it twice.
	Wallet *wallet.Wallet

	// ResetWalletTransactions indicates that startup must rewind wallet
	// sync state back to the wallet birthday block after initial sync.
	ResetWalletTransactions bool

	// ChansToRestore a set of static channel backups that should be
	// restored before the main server instance starts up.
	ChansToRestore ChannelsToRecover

	// StatelessInit signals that the user requested the daemon to be
	// initialized stateless, which means no unencrypted macaroons should be
	// written to disk.
	StatelessInit bool

	// MacResponseChan is the channel for sending back the admin macaroon to
	// the WalletUnlocker service.
	MacResponseChan chan []byte

	// MacRootKey is the 32 byte macaroon root key specified by the user
	// during wallet initialization.
	MacRootKey []byte
}

// ChannelsToRecover wraps any set of packed (serialized+encrypted) channel
// back ups together. These can be passed in when unlocking the wallet, or
// creating a new wallet for the first time with an existing seed.
type ChannelsToRecover struct {
	// PackedMultiChanBackup is an encrypted and serialized multi-channel
	// backup.
	PackedMultiChanBackup chanbackup.PackedMulti

	// PackedSingleChanBackups is a series of encrypted and serialized
	// single-channel backup for one or more channels.
	PackedSingleChanBackups chanbackup.PackedSingles
}

// WalletInitMsg is a message sent by the UnlockerService when a user wishes to
// set up the internal wallet for the first time. The user MUST provide a
// passphrase, but is also able to provide their own source of entropy. If
// provided, then this source of entropy will be used to generate the wallet's
// HD seed. Otherwise, the wallet will generate one itself.
type WalletInitMsg struct {
	// Passphrase is the passphrase that will be used to encrypt the wallet
	// itself. This MUST be at least 8 characters.
	Passphrase []byte

	// WalletSeed is the deciphered cipher seed that the wallet should use
	// to initialize itself. The seed might be nil if the wallet should be
	// created from an extended master root key instead.
	WalletSeed *aezeed.CipherSeed

	// WalletExtendedKey is the wallet's extended master root key that
	// should be used instead of the seed, if non-nil. The extended key is
	// mutually exclusive to the wallet seed, but one of both is always set.
	WalletExtendedKey *hdkeychain.ExtendedKey

	// ExtendedKeyBirthday is the birthday of a wallet that's being restored
	// through an extended key instead of an aezeed.
	ExtendedKeyBirthday time.Time

	// WatchOnlyAccounts is a map of scoped account extended public keys
	// that should be imported to create a watch-only wallet.
	WatchOnlyAccounts map[waddrmgr.ScopedIndex]*hdkeychain.ExtendedKey

	// WatchOnlyBirthday is the birthday of the master root key the above
	// watch-only account xpubs were derived from.
	WatchOnlyBirthday time.Time

	// WatchOnlyMasterFingerprint is the fingerprint of the master root key
	// the above watch-only account xpubs were derived from.
	WatchOnlyMasterFingerprint uint32

	// RecoveryWindow is the address look-ahead used when restoring a seed
	// with existing funds. A recovery window zero indicates that no
	// recovery should be attempted, such as after the wallet's initial
	// creation.
	RecoveryWindow uint32

	// ChanBackups a set of static channel backups that should be received
	// after the wallet has been initialized.
	ChanBackups ChannelsToRecover

	// StatelessInit signals that the user requested the daemon to be
	// initialized stateless, which means no unencrypted macaroons should be
	// written to disk.
	StatelessInit bool

	// MacRootKey is the 32 byte macaroon root key specified by the user
	// during wallet initialization.
	MacRootKey []byte
}

// WalletUnlockMsg is a message sent by the UnlockerService when a user wishes
// to unlock the internal wallet after initial setup. The user can optionally
// specify a recovery window, which will resume an interrupted rescan for used
// addresses.
type WalletUnlockMsg struct {
	// Passphrase is the passphrase that will be used to encrypt the wallet
	// itself. This MUST be at least 8 characters.
	Passphrase []byte

	// RecoveryWindow is the address look-ahead used when restoring a seed
	// with existing funds. A recovery window zero indicates that no
	// recovery should be attempted, such as after the wallet's initial
	// creation, but before any addresses have been created.
	RecoveryWindow uint32

	// Wallet is the loaded and unlocked Wallet. This is returned through
	// the channel to avoid it being unlocked twice (once to check if the
	// password is correct, here in the WalletUnlocker and again later when
	// lnd actually uses it). Because unlocking involves scrypt which is
	// resource intensive, we want to avoid doing it twice.
	Wallet *wallet.Wallet

	// Manager is the active wallet.Manager owning Wallet.
	Manager *wallet.Manager

	// ManagerConfig holds the resolved manager configuration used to open
	// or create Wallet so custody replacements reuse the same overrides.
	ManagerConfig wallet.ManagerConfig

	// ChanBackups a set of static channel backups that should be received
	// after the wallet has been unlocked.
	ChanBackups ChannelsToRecover

	// StatelessInit signals that the user requested the daemon to be
	// initialized stateless, which means no unencrypted macaroons should be
	// written to disk.
	StatelessInit bool
}

// UnlockerService implements the WalletUnlocker service used to provide lnd
// with a password for wallet encryption at startup. Additionally, during
// initial setup, users can provide their own source of entropy which will be
// used to generate the seed that's ultimately used within the wallet.
type UnlockerService struct {
	// Required by the grpc-gateway/v2 library for forward compatibility.
	lnrpc.UnimplementedWalletUnlockerServer

	// InitMsgs is a channel that carries all wallet init messages.
	InitMsgs chan *WalletInitMsg

	// UnlockMsgs is a channel where unlock parameters provided by the rpc
	// client to be used to unlock and decrypt an existing wallet will be
	// sent.
	UnlockMsgs chan *WalletUnlockMsg

	// MacResponseChan is the channel for sending back the admin macaroon to
	// the WalletUnlocker service.
	MacResponseChan chan []byte

	netParams *chaincfg.Params

	// macaroonFiles is the path to the three generated macaroons with
	// different access permissions. These might not exist in a stateless
	// initialization of lnd.
	macaroonFiles []string

	// mgrCfg holds the resolved wallet.ManagerConfig injected by startup or
	// tests.
	mgrCfg *wallet.ManagerConfig

	// openExistingKVDB probes the selected legacy wallet database.
	//
	// TODO(yy): remove it once kvdb is deprecated.
	openExistingKVDB func(context.Context) (walletdb.DB, error)

	// initChainSource lazily creates and starts the wallet manager's chain
	// source only when unlock, creation, or password change needs a live
	// Manager.
	initChainSource func() (chain.Interface, error)

	// mtx guards wallet configuration and single-owner handoff state across
	// RPC calls.
	mtx sync.Mutex

	// handoffActive tracks an in-flight RPC init, unlock, or password
	// change handoff so concurrent requests cannot start a second Manager.
	handoffActive bool

	// handoffDelivered records that startup accepted a wallet handoff so no
	// subsequent RPC can open another Manager on the store.
	handoffDelivered bool

	// macaroonDB is an instance of a database backend that stores all
	// macaroon root keys. This will be nil on initialization and must be
	// set using the SetMacaroonDB method as soon as it's available.
	macaroonDB kvdb.Backend
}

// New creates and returns a new UnlockerService.
func New(params *chaincfg.Params, macaroonFiles []string) *UnlockerService {
	return &UnlockerService{
		InitMsgs:   make(chan *WalletInitMsg, 1),
		UnlockMsgs: make(chan *WalletUnlockMsg, 1),

		// Make sure we buffer the channel is buffered so the main lnd
		// goroutine isn't blocking on writing to it.
		MacResponseChan: make(chan []byte, 1),
		netParams:       params,
		macaroonFiles:   macaroonFiles,
	}
}

// SetManagerConfig sets the managed wallet config and the KVDB existence probe.
// Legacy KVDB backends require openExisting to probe without creating files;
// native SQL backends pass nil.
func (u *UnlockerService) SetManagerConfig(mgrCfg wallet.ManagerConfig,
	openExisting func(context.Context) (walletdb.DB, error)) {

	u.mtx.Lock()
	defer u.mtx.Unlock()

	u.mgrCfg = &mgrCfg
	u.openExistingKVDB = openExisting
}

// SetChainSourceStarter registers a callback used to create and start the
// wallet manager's chain source lazily on demand during unlock, creation, or
// password change.
func (u *UnlockerService) SetChainSourceStarter(
	starter func() (chain.Interface, error)) {

	u.mtx.Lock()
	defer u.mtx.Unlock()

	u.initChainSource = starter
}

// ensureChainSource initializes cfg.ChainSource via initChainSource when no
// chain source has been started yet.
func (u *UnlockerService) ensureChainSource(cfg *wallet.ManagerConfig) error {
	if cfg.ChainSource != nil || u.initChainSource == nil {
		return nil
	}

	src, err := u.initChainSource()
	if err != nil {
		return err
	}

	cfg.ChainSource = src

	return nil
}

// SetMacaroonDB can be used to inject the macaroon database after the unlocker
// service has been hooked to the main RPC server.
func (u *UnlockerService) SetMacaroonDB(macaroonDB kvdb.Backend) {
	u.macaroonDB = macaroonDB
}

// claimHandoff reserves the single startup handoff slot so only one RPC call
// can open an owning Manager at a time.
func (u *UnlockerService) claimHandoff() error {
	u.mtx.Lock()
	defer u.mtx.Unlock()

	if u.handoffActive || u.handoffDelivered {
		return errors.New("wallet unlock already in progress or " +
			"completed")
	}

	u.handoffActive = true

	return nil
}

// finishHandoff releases the in-flight reservation and permanently marks the
// handoff completed once startup has accepted ownership.
func (u *UnlockerService) finishHandoff(delivered bool) {
	u.mtx.Lock()
	defer u.mtx.Unlock()

	u.handoffActive = false
	if delivered {
		u.handoffDelivered = true
	}
}

// ReserveAutoUnlock disables RPC wallet handoffs before automatic startup
// exposes locked or uninitialized interceptor states so RPC calls cannot open
// a second owning Manager on the same store.
func (u *UnlockerService) ReserveAutoUnlock() {
	u.mtx.Lock()
	defer u.mtx.Unlock()

	u.handoffDelivered = true
}

// handoffInitMsg delivers a wallet initialization message to startup or
// reclaims it on cancellation so subsequent retries remain possible.
func (u *UnlockerService) handoffInitMsg(ctx context.Context,
	msg *WalletInitMsg) ([]byte, error) {

	if err := u.claimHandoff(); err != nil {
		return nil, err
	}

	delivered := false
	defer func() {
		u.finishHandoff(delivered)
	}()

	if err := ctx.Err(); err != nil {
		return nil, ErrUnlockTimeout
	}

	select {
	case u.InitMsgs <- msg:
		select {
		case adminMac := <-u.MacResponseChan:
			delivered = true

			return adminMac, nil

		case <-ctx.Done():
			// Reclaim an unread init message so callers can retry
			// if startup has not popped it yet.
			select {
			case <-u.InitMsgs:
			default:
				delivered = true
			}

			return nil, ErrUnlockTimeout
		}

	case <-ctx.Done():
		return nil, ErrUnlockTimeout
	}
}

// handoffUnlockMsg transfers Manager ownership to startup over UnlockMsgs,
// stopping any unconsumed Manager if the request is canceled first.
func (u *UnlockerService) handoffUnlockMsg(ctx context.Context,
	msg *WalletUnlockMsg) ([]byte, bool, error) {

	if err := ctx.Err(); err != nil {
		return nil, false, errors.Join(
			ErrUnlockTimeout, msg.Manager.Stop(),
		)
	}

	select {
	case u.UnlockMsgs <- msg:
		select {
		case adminMac := <-u.MacResponseChan:
			return adminMac, true, nil

		case <-ctx.Done():
			// Reclaim and stop any unconsumed Manager before
			// reporting timeout so canceled attempts do not leak.
			select {
			case unconsumed := <-u.UnlockMsgs:
				return nil, false, errors.Join(
					ErrUnlockTimeout,
					unconsumed.Manager.Stop(),
				)
			default:
				return nil, true, ErrUnlockTimeout
			}
		}

	case <-ctx.Done():
		return nil, false, errors.Join(
			ErrUnlockTimeout, msg.Manager.Stop(),
		)
	}
}

// resolveManagerConfig returns a copy of the injected wallet.ManagerConfig
// populated with the active chain parameters, optional recovery window, and
// legacy KVDB public passphrase.
func (u *UnlockerService) resolveManagerConfig(recoveryWindow uint32,
	pubPass []byte) (wallet.ManagerConfig, error) {

	if u.mgrCfg == nil {
		return wallet.ManagerConfig{}, errors.New(
			"wallet manager config is not configured",
		)
	}

	cfg := *u.mgrCfg
	if cfg.ChainParams.Name == "" && u.netParams != nil {
		cfg.ChainParams = *u.netParams
	}
	if recoveryWindow > 0 {
		cfg.RecoveryWindow = recoveryWindow
	}
	// TODO(yy): remove it once kvdb is deprecated.
	if cfg.Backend == wallet.DBBackendKVDB {
		if len(pubPass) > 0 {
			cfg.KVDBPubPassphrase = pubPass
		} else if len(cfg.KVDBPubPassphrase) == 0 {
			cfg.KVDBPubPassphrase = lnwallet.DefaultPublicPassphrase
		}
	}

	return cfg, nil
}

// walletExists checks for a wallet without opening a native SQL manager.
// Legacy KVDB retains its existing read transaction on the wallet bucket.
func (u *UnlockerService) walletExists(ctx context.Context,
	cfg wallet.ManagerConfig) (bool, error) {

	// TODO(yy): remove it once kvdb is deprecated.
	if cfg.Backend == wallet.DBBackendKVDB {
		if u.openExistingKVDB == nil {
			return false, errors.New(
				"missing legacy KVDB wallet probe",
			)
		}

		db, err := u.openExistingKVDB(ctx)
		if err != nil {
			if os.IsNotExist(err) ||
				errors.Is(err, walletdb.ErrDbDoesNotExist) {

				return false, nil
			}

			return false, err
		}
		defer func() {
			_ = db.Close()
		}()

		exists := false
		err = walletdb.View(db, func(tx walletdb.ReadTx) error {
			exists = tx.ReadBucket(waddrmgr.NamespaceKey) != nil

			return nil
		})

		return exists, err
	}

	return lncfg.HasNativeSQLWallet(ctx, cfg.Backend, cfg.DataSource)
}

// WalletExists returns whether a wallet exists on the configured storage
// backend.
func (u *UnlockerService) WalletExists() (bool, error) {
	u.mtx.Lock()
	defer u.mtx.Unlock()

	cfg, err := u.resolveManagerConfig(0, nil)
	if err != nil {
		return false, err
	}

	return u.walletExists(context.Background(), cfg)
}

// GenSeed is the first method that should be used to instantiate a new lnd
// instance. This method allows a caller to generate a new aezeed cipher seed
// given an optional passphrase. If provided, the passphrase will be necessary
// to decrypt the cipherseed to expose the internal wallet seed.
//
// Once the cipherseed is obtained and verified by the user, the InitWallet
// method should be used to commit the newly generated seed, and create the
// wallet.
func (u *UnlockerService) GenSeed(_ context.Context,
	in *lnrpc.GenSeedRequest) (*lnrpc.GenSeedResponse, error) {

	// Before we start, we'll ensure that the wallet hasn't already created
	// so we don't show a *new* seed to the user if one already exists.
	walletExists, err := u.WalletExists()
	if err != nil {
		return nil, err
	}
	if walletExists {
		return nil, fmt.Errorf("wallet already exists")
	}

	var entropy [aezeed.EntropySize]byte

	switch {
	// If the user provided any entropy, then we'll make sure it's sized
	// properly.
	case len(in.SeedEntropy) != 0 && len(in.SeedEntropy) != aezeed.EntropySize:
		return nil, fmt.Errorf("incorrect entropy length: expected "+
			"16 bytes, instead got %v bytes", len(in.SeedEntropy))

	// If the user provided the correct number of bytes, then we'll copy it
	// over into our buffer for usage.
	case len(in.SeedEntropy) == aezeed.EntropySize:
		copy(entropy[:], in.SeedEntropy[:])

	// Otherwise, we'll generate a fresh new set of bytes to use as entropy
	// to generate the seed.
	default:
		if _, err := rand.Read(entropy[:]); err != nil {
			return nil, err
		}
	}

	// Now that we have our set of entropy, we'll create a new cipher seed
	// instance.
	//
	cipherSeed, err := aezeed.New(
		keychain.CurrentKeyDerivationVersion, &entropy, time.Now(),
	)
	if err != nil {
		return nil, err
	}

	// With our raw cipher seed obtained, we'll convert it into an encoded
	// mnemonic using the user specified pass phrase.
	mnemonic, err := cipherSeed.ToMnemonic(in.AezeedPassphrase)
	if err != nil {
		return nil, err
	}

	// Additionally, we'll also obtain the raw enciphered cipher seed as
	// well to return to the user.
	encipheredSeed, err := cipherSeed.Encipher(in.AezeedPassphrase)
	if err != nil {
		return nil, err
	}

	return &lnrpc.GenSeedResponse{
		CipherSeedMnemonic: mnemonic[:],
		EncipheredSeed:     encipheredSeed[:],
	}, nil
}

// extractChanBackups is a helper function that extracts the set of channel
// backups from the proto into a format that we'll pass to higher level
// sub-systems.
func extractChanBackups(chanBackups *lnrpc.ChanBackupSnapshot) *ChannelsToRecover {
	// If there aren't any populated channel backups, then we can exit
	// early as there's nothing to extract.
	if chanBackups == nil || (chanBackups.SingleChanBackups == nil &&
		chanBackups.MultiChanBackup == nil) {
		return nil
	}

	// Now that we know there's at least a single back up populated, we'll
	// extract the multi-chan backup (if it's there).
	var backups ChannelsToRecover
	if chanBackups.MultiChanBackup != nil {
		multiBackup := chanBackups.MultiChanBackup
		backups.PackedMultiChanBackup = multiBackup.MultiChanBackup
	}

	if chanBackups.SingleChanBackups == nil {
		return &backups
	}

	// Finally, we can extract all the single chan backups as well.
	for _, backup := range chanBackups.SingleChanBackups.ChanBackups {
		singleChanBackup := backup.ChanBackup

		backups.PackedSingleChanBackups = append(
			backups.PackedSingleChanBackups, singleChanBackup,
		)
	}

	return &backups
}

// InitWallet is used when lnd is starting up for the first time to fully
// initialize the daemon and its internal wallet. At the very least a wallet
// password must be provided. This will be used to encrypt sensitive material
// on disk.
//
// In the case of a recovery scenario, the user can also specify their aezeed
// mnemonic and passphrase. If set, then the daemon will use this prior state
// to initialize its internal wallet.
//
// Alternatively, this can be used along with the GenSeed RPC to obtain a
// seed, then present it to the user. Once it has been verified by the user,
// the seed can be fed into this RPC in order to commit the new wallet.
func (u *UnlockerService) InitWallet(ctx context.Context,
	in *lnrpc.InitWalletRequest) (*lnrpc.InitWalletResponse, error) {

	// Make sure the password meets our constraints.
	password := in.WalletPassword
	if err := ValidatePassword(password); err != nil {
		return nil, err
	}

	// Require that the recovery window be non-negative.
	recoveryWindow := in.RecoveryWindow
	if recoveryWindow < 0 {
		return nil, fmt.Errorf("recovery window %d must be "+
			"non-negative", recoveryWindow)
	}

	// Ensure that the macaroon root key is *exactly* 32-bytes.
	macaroonRootKey := in.MacaroonRootKey
	if len(macaroonRootKey) > 0 &&
		len(macaroonRootKey) != macaroons.RootKeyLen {

		return nil, fmt.Errorf("macaroon root key must be exactly "+
			"%v bytes, is instead %v",
			macaroons.RootKeyLen, len(macaroonRootKey),
		)
	}

	// Check whether a wallet already exists before accepting initialization
	// parameters.
	walletExists, err := u.WalletExists()
	if err != nil {
		return nil, err
	}

	// If the wallet already exists, then we'll exit early as we can't
	// create the wallet if it already exists!
	if walletExists {
		return nil, fmt.Errorf("wallet already exists")
	}

	// At this point, we know the wallet doesn't already exist so we can
	// prepare the message that we'll send over the channel later.
	initMsg := &WalletInitMsg{
		Passphrase:     password,
		RecoveryWindow: uint32(recoveryWindow),
		StatelessInit:  in.StatelessInit,
		MacRootKey:     macaroonRootKey,
	}

	// There are two supported ways to initialize the wallet. Either from
	// the aezeed or the final extended master key directly.
	switch {
	// Don't allow the user to specify both as that would be ambiguous.
	case len(in.CipherSeedMnemonic) > 0 && len(in.ExtendedMasterKey) > 0:
		return nil, fmt.Errorf("cannot specify both the cipher " +
			"seed mnemonic and the extended master key")

	// The aezeed is the preferred and default way of initializing a wallet.
	case len(in.CipherSeedMnemonic) > 0:
		// We'll map the user provided aezeed and passphrase into a
		// decoded cipher seed instance.
		var mnemonic aezeed.Mnemonic
		copy(mnemonic[:], in.CipherSeedMnemonic)

		// If we're unable to map it back into the ciphertext, then
		// either the mnemonic is wrong, or the passphrase is wrong.
		cipherSeed, err := mnemonic.ToCipherSeed(in.AezeedPassphrase)
		if err != nil {
			return nil, err
		}

		initMsg.WalletSeed = cipherSeed

	// To support restoring a wallet where the seed isn't known or a wallet
	// created externally to lnd, we also allow the extended master key
	// (xprv) to be imported directly. This is what'll be stored in the
	// btcwallet database anyway.
	case len(in.ExtendedMasterKey) > 0:
		extendedKey, err := hdkeychain.NewKeyFromString(
			in.ExtendedMasterKey,
		)
		if err != nil {
			return nil, err
		}

		// The on-chain wallet of lnd is going to derive keys based on
		// the BIP49/84 key derivation paths from this root key. To make
		// sure we use default derivation paths, we want to avoid
		// deriving keys from something other than the master key (at
		// depth 0, denoted with "m/" in BIP32 notation).
		if extendedKey.Depth() != 0 {
			return nil, fmt.Errorf("extended master key must " +
				"be at depth 0 not a child key")
		}

		// Because we need the master key (at depth 0), it must be an
		// extended private key as the first levels of BIP49/84
		// derivation paths are hardened, which isn't possible with
		// extended public keys.
		if !extendedKey.IsPrivate() {
			return nil, fmt.Errorf("extended master key must " +
				"contain private keys")
		}

		// To avoid using the wrong master key, we check that it was
		// issued for the correct network. This will cause problems if
		// someone tries to import a "new" BIP84 zprv key because with
		// this we only support the "legacy" zprv prefix. But it is
		// trivial to convert between those formats, as long as the user
		// knows what they're doing.
		if !extendedKey.IsForNet(u.netParams) {
			return nil, fmt.Errorf("extended master key must be "+
				"for network %s", u.netParams.Name)
		}

		// When importing a wallet from its extended private key we
		// don't know the birthday as that information is not encoded in
		// that format. We therefore must set an arbitrary date to start
		// rescanning at if the user doesn't provide an explicit value
		// for it. Since lnd only uses SegWit addresses, we pick the
		// date of the first block that contained SegWit transactions
		// (481824).
		initMsg.ExtendedKeyBirthday = time.Date(
			2017, time.August, 24, 1, 57, 37, 0, time.UTC,
		)
		if in.ExtendedMasterKeyBirthdayTimestamp != 0 {
			initMsg.ExtendedKeyBirthday = time.Unix(
				int64(in.ExtendedMasterKeyBirthdayTimestamp), 0,
			)
		}

		initMsg.WalletExtendedKey = extendedKey

	// The third option for creating a wallet is the watch-only mode:
	// Instead of providing the master root key directly, each individual
	// account is passed as an extended public key only. Because of the
	// hardened derivation path up to the account (depth 3), it is not
	// possible to create a master root extended _public_ key. Therefore, an
	// xpub must be derived and passed into the unlocker for _every_ account
	// lnd expects.
	case in.WatchOnly != nil && len(in.WatchOnly.Accounts) > 0:
		initMsg.WatchOnlyAccounts = make(
			map[waddrmgr.ScopedIndex]*hdkeychain.ExtendedKey,
			len(in.WatchOnly.Accounts),
		)

		for _, acct := range in.WatchOnly.Accounts {
			scopedIndex := waddrmgr.ScopedIndex{
				Scope: waddrmgr.KeyScope{
					Purpose: acct.Purpose,
					Coin:    acct.CoinType,
				},
				Index: acct.Account,
			}
			acctKey, err := hdkeychain.NewKeyFromString(acct.Xpub)
			if err != nil {
				return nil, fmt.Errorf("error parsing xpub "+
					"%v: %v", acct.Xpub, err)
			}

			// Just to make sure the user is doing the right thing,
			// we expect the public key to be at derivation depth
			// three (which is the account level) and the key not to
			// contain any private key material.
			if acctKey.Depth() != 3 {
				return nil, fmt.Errorf("xpub must be at " +
					"depth 3")
			}
			if acctKey.IsPrivate() {
				return nil, fmt.Errorf("xpub is not really " +
					"an xpub, contains private key")
			}

			initMsg.WatchOnlyAccounts[scopedIndex] = acctKey
		}

		// An empty fingerprint is omitted. A supplied BIP32 master key
		// fingerprint is four bytes in network byte order.
		const masterFingerprintSize = 4
		switch len(in.WatchOnly.MasterKeyFingerprint) {
		case 0:
		case masterFingerprintSize:
			initMsg.WatchOnlyMasterFingerprint =
				binary.BigEndian.Uint32(
					in.WatchOnly.MasterKeyFingerprint,
				)
		default:
			return nil, errors.New("master key fingerprint must " +
				"be exactly 4 bytes")
		}

		// When importing a wallet from its extended public keys we
		// don't know the birthday as that information is not encoded in
		// that format. We therefore must set an arbitrary date to start
		// rescanning at if the user doesn't provide an explicit value
		// for it. Since lnd only uses SegWit addresses, we pick the
		// date of the first block that contained SegWit transactions
		// (481824).
		initMsg.WatchOnlyBirthday = time.Date(
			2017, time.August, 24, 1, 57, 37, 0, time.UTC,
		)
		if in.WatchOnly.MasterKeyBirthdayTimestamp != 0 {
			initMsg.WatchOnlyBirthday = time.Unix(
				int64(in.WatchOnly.MasterKeyBirthdayTimestamp),
				0,
			)
		}

	// No key material was set, no wallet can be created.
	default:
		return nil, fmt.Errorf("must either specify cipher seed " +
			"mnemonic or the extended master key")
	}

	// Before we return the unlock payload, we'll check if we can extract
	// any channel backups to pass up to the higher level sub-system.
	chansToRestore := extractChanBackups(in.ChannelBackups)
	if chansToRestore != nil {
		initMsg.ChanBackups = *chansToRestore
	}

	// Deliver the initialization message back to the main daemon.
	adminMac, err := u.handoffInitMsg(ctx, initMsg)
	if err != nil {
		return nil, err
	}

	return &lnrpc.InitWalletResponse{
		AdminMacaroon: adminMac,
	}, nil
}

// CreateDefaultWallet creates and unlocks a fresh random-seed wallet using the
// configured storage backend and distinct public/private passphrases. This is
// used when starting with --noseedbackup on an uninitialized database.
func (u *UnlockerService) CreateDefaultWallet(ctx context.Context, publicPw,
	privatePw []byte, birthday time.Time) (*wallet.Manager, *wallet.Wallet,
	wallet.ManagerConfig, error) {

	u.mtx.Lock()
	defer u.mtx.Unlock()

	cfg, err := u.resolveManagerConfig(0, publicPw)
	if err != nil {
		return nil, nil, wallet.ManagerConfig{}, err
	}

	if err := u.ensureChainSource(&cfg); err != nil {
		return nil, nil, wallet.ManagerConfig{}, err
	}

	mgr, err := wallet.NewManager(ctx, cfg)
	if err != nil {
		return nil, nil, wallet.ManagerConfig{}, err
	}
	if _, err := mgr.Start(ctx); err != nil {
		return nil, nil, wallet.ManagerConfig{}, err
	}

	recWin := uint32(0)
	w, err := mgr.Create(wallet.CreateWalletParams{
		Name:              lnwallet.DefaultWalletName,
		Mode:              wallet.ModeGenSeed,
		RecoveryWindow:    &recWin,
		Birthday:          birthday,
		PubPassphrase:     publicPw,
		PrivatePassphrase: privatePw,
	})
	if err != nil {
		_ = mgr.Stop()

		return nil, nil, wallet.ManagerConfig{}, err
	}

	err = w.Unlock(ctx, wallet.UnlockRequest{
		Passphrase: privatePw,
		Timeout:    -1,
	})
	if err != nil {
		_ = mgr.Stop()

		return nil, nil, wallet.ManagerConfig{}, err
	}

	return mgr, w, cfg, nil
}

// buildWatchOnlyInitialAccounts converts RPC watch-only account xpubs into
// deterministic wallet.ImportAccountParams entries for ModeShell creation.
func buildWatchOnlyInitialAccounts(
	initMsg *WalletInitMsg) ([]wallet.ImportAccountParams, error) {

	scopes := make(
		[]waddrmgr.ScopedIndex, 0, len(initMsg.WatchOnlyAccounts),
	)
	for scope := range initMsg.WatchOnlyAccounts {
		scopes = append(scopes, scope)
	}

	sort.Slice(scopes, func(i, j int) bool {
		if scopes[i].Scope.Purpose == scopes[j].Scope.Purpose {
			if scopes[i].Scope.Coin == scopes[j].Scope.Coin {
				return scopes[i].Index < scopes[j].Index
			}

			return scopes[i].Scope.Coin < scopes[j].Scope.Coin
		}

		return scopes[i].Scope.Purpose < scopes[j].Scope.Purpose
	})

	fp := wallet.MasterFingerprint(initMsg.WatchOnlyMasterFingerprint)
	params := make([]wallet.ImportAccountParams, 0, len(scopes))
	for _, scopedIdx := range scopes {
		xpub := initMsg.WatchOnlyAccounts[scopedIdx]
		if xpub.ChildIndex() < hdkeychain.HardenedKeyStart {
			return nil, fmt.Errorf("watch-only xpub for %v/%d' "+
				"must be hardened", scopedIdx.Scope,
				scopedIdx.Index)
		}
		derivedAcct := xpub.ChildIndex() - hdkeychain.HardenedKeyStart
		if derivedAcct != scopedIdx.Index {
			return nil, fmt.Errorf("watch-only xpub child index "+
				"%d does not match declared account %d",
				derivedAcct, scopedIdx.Index)
		}

		addrSchema := waddrmgr.ScopeAddrMap[waddrmgr.KeyScopeBIP0084]
		switch scopedIdx.Scope.Purpose {
		case waddrmgr.KeyScopeBIP0049Plus.Purpose,
			waddrmgr.KeyScopeBIP0086.Purpose:

			addrSchema = waddrmgr.ScopeAddrMap[scopedIdx.Scope]
		}

		name := keychain.WatchOnlyAccountName(
			scopedIdx.Scope, scopedIdx.Index,
		)

		scopeCopy := scopedIdx.Scope
		schemaCopy := addrSchema
		fpCopy := fp
		params = append(params, wallet.ImportAccountParams{
			Scope:                &scopeCopy,
			AddrSchema:           &schemaCopy,
			XPub:                 xpub,
			MasterKeyFingerprint: &fpCopy,
			Name:                 name,
			NoChainSync: scopeCopy.Purpose ==
				keychain.BIP0043Purpose,
		})
	}

	return params, nil
}

// buildCreateWalletParams validates an initialization request and builds the
// corresponding wallet.CreateWalletParams without touching wallet storage.
func buildCreateWalletParams(initMsg *WalletInitMsg,
	remoteSignerEnabled bool) (wallet.CreateWalletParams, time.Time,
	error) {

	password := initMsg.Passphrase
	recWin := initMsg.RecoveryWindow

	var (
		birthday     time.Time
		createParams = wallet.CreateWalletParams{
			Name:              lnwallet.DefaultWalletName,
			RecoveryWindow:    &recWin,
			PubPassphrase:     password,
			PrivatePassphrase: password,
		}
	)

	switch {
	case initMsg.WalletSeed != nil:
		birthday = initMsg.WalletSeed.BirthdayTime()
		createParams.Mode = wallet.ModeImportSeed
		createParams.Seed = initMsg.WalletSeed.Entropy[:]
		createParams.Birthday = birthday

	case initMsg.WalletExtendedKey != nil:
		birthday = initMsg.ExtendedKeyBirthday
		createParams.Mode = wallet.ModeImportExtKey
		createParams.RootKey = initMsg.WalletExtendedKey
		createParams.Birthday = birthday

	case initMsg.WatchOnlyAccounts != nil:
		if !remoteSignerEnabled {
			return wallet.CreateWalletParams{}, time.Time{},
				fmt.Errorf("cannot initialize watch only " +
					"wallet with remote signer config " +
					"disabled")
		}

		initialAccounts, err := buildWatchOnlyInitialAccounts(initMsg)
		if err != nil {
			return wallet.CreateWalletParams{}, time.Time{}, err
		}

		birthday = initMsg.WatchOnlyBirthday
		createParams.Mode = wallet.ModeShell
		createParams.WatchOnly = true
		createParams.InitialAccounts = initialAccounts
		createParams.Birthday = birthday

	default:
		return wallet.CreateWalletParams{}, time.Time{},
			fmt.Errorf("cannot create wallet, neither seed " +
				"nor extended key was given")
	}

	return createParams, birthday, nil
}

// CreateInitializedWallet creates and unlocks a new wallet from an InitWallet
// RPC message.
func (u *UnlockerService) CreateInitializedWallet(ctx context.Context,
	initMsg *WalletInitMsg, remoteSignerEnabled bool) (*wallet.Manager,
	*wallet.Wallet, wallet.ManagerConfig, time.Time, error) {

	createParams, birthday, err := buildCreateWalletParams(
		initMsg, remoteSignerEnabled,
	)
	if err != nil {
		return nil, nil, wallet.ManagerConfig{}, time.Time{}, err
	}

	u.mtx.Lock()
	defer u.mtx.Unlock()

	password := initMsg.Passphrase
	recWin := initMsg.RecoveryWindow

	cfg, err := u.resolveManagerConfig(recWin, password)
	if err != nil {
		return nil, nil, wallet.ManagerConfig{}, time.Time{}, err
	}

	if err := u.ensureChainSource(&cfg); err != nil {
		return nil, nil, wallet.ManagerConfig{}, time.Time{}, err
	}

	mgr, err := wallet.NewManager(ctx, cfg)
	if err != nil {
		return nil, nil, wallet.ManagerConfig{}, time.Time{}, err
	}
	if _, err := mgr.Start(ctx); err != nil {
		return nil, nil, wallet.ManagerConfig{}, time.Time{}, err
	}

	newWallet, err := mgr.Create(createParams)
	if err != nil {
		_ = mgr.Stop()

		return nil, nil, wallet.ManagerConfig{}, time.Time{}, err
	}

	// TODO(yy): drop the KVDB watch-only bypass and always call Unlock
	// once KVDB is deprecated.
	if cfg.Backend != wallet.DBBackendKVDB || !newWallet.IsWatchOnly() {
		err = newWallet.Unlock(ctx, wallet.UnlockRequest{
			Passphrase: password,
			Timeout:    -1,
		})
		if err != nil {
			_ = mgr.Stop()

			return nil, nil, wallet.ManagerConfig{},
				time.Time{}, err
		}
	}

	return mgr, newWallet, cfg, birthday, nil
}

// LoadAndUnlockManaged opens an existing wallet using the supplied public and
// private passphrases and returns the owning Manager, unlocked Wallet,
// resolved ManagerConfig, and an error.
func (u *UnlockerService) LoadAndUnlockManaged(publicPw, privatePw []byte,
	recoveryWindow uint32) (*wallet.Manager, *wallet.Wallet,
	wallet.ManagerConfig, error) {

	u.mtx.Lock()
	defer u.mtx.Unlock()

	ctx := context.Background()

	cfg, err := u.resolveManagerConfig(recoveryWindow, publicPw)
	if err != nil {
		return nil, nil, wallet.ManagerConfig{}, err
	}

	mgr, w, err := u.openAndUnlockWallet(ctx, &cfg, privatePw)
	if err != nil {
		return nil, nil, wallet.ManagerConfig{}, err
	}

	return mgr, w, cfg, nil
}

// openAndUnlockWallet starts the request's Manager, checks for a wallet, and
// authenticates its passphrase. Native SQL watch-only wallets still have
// encrypted vault material and need the private passphrase.
func (u *UnlockerService) openAndUnlockWallet(ctx context.Context,
	cfg *wallet.ManagerConfig, password []byte) (*wallet.Manager,
	*wallet.Wallet, error) {

	// Only explicit wallet creation may initialize an absent store.
	exists, err := u.walletExists(ctx, *cfg)
	if err != nil {
		return nil, nil, err
	}
	if !exists {
		return nil, nil, errors.New("wallet not found")
	}

	if err := u.ensureChainSource(cfg); err != nil {
		return nil, nil, err
	}

	mgr, err := wallet.NewManager(ctx, *cfg)
	if err != nil {
		return nil, nil, err
	}

	wallets, err := mgr.Start(ctx)
	if err != nil {
		return nil, nil, err
	}

	w, err := lnwallet.SelectDefaultWallet(ctx, wallets)
	if err != nil {
		return nil, nil, errors.Join(err, mgr.Stop())
	}

	// TODO(yy): drop the KVDB watch-only bypass and always call Unlock
	// once KVDB is deprecated.
	if cfg.Backend != wallet.DBBackendKVDB || !w.IsWatchOnly() {
		err = w.Unlock(ctx, wallet.UnlockRequest{
			Passphrase: password,
			Timeout:    -1,
		})
		if err != nil {
			_ = mgr.Stop()

			return nil, nil, err
		}
	}

	return mgr, w, nil
}

// UnlockWallet sends the password provided by the incoming UnlockWalletRequest
// over the UnlockMsgs channel in case it successfully decrypts an existing
// wallet found in the chain's wallet database directory.
func (u *UnlockerService) UnlockWallet(ctx context.Context,
	in *lnrpc.UnlockWalletRequest) (*lnrpc.UnlockWalletResponse, error) {

	if err := u.claimHandoff(); err != nil {
		return nil, err
	}

	delivered := false
	defer func() {
		u.finishHandoff(delivered)
	}()

	password := in.WalletPassword
	recoveryWindow := uint32(in.RecoveryWindow)

	mgr, unlockedWallet, resolvedCfg, err := u.LoadAndUnlockManaged(
		password, password, recoveryWindow,
	)
	if err != nil {
		return nil, err
	}

	// We successfully opened the wallet and pass the instance back to
	// avoid it needing to be unlocked again.
	walletUnlockMsg := &WalletUnlockMsg{
		Passphrase:     password,
		RecoveryWindow: recoveryWindow,
		Wallet:         unlockedWallet,
		Manager:        mgr,
		ManagerConfig:  resolvedCfg,
		StatelessInit:  in.StatelessInit,
	}

	// Before we return the unlock payload, we'll check if we can extract
	// any channel backups to pass up to the higher level sub-system.
	chansToRestore := extractChanBackups(in.ChannelBackups)
	if chansToRestore != nil {
		walletUnlockMsg.ChanBackups = *chansToRestore
	}

	// Hand off ownership of mgr to lnd over UnlockMsgs.
	_, delivered, err = u.handoffUnlockMsg(ctx, walletUnlockMsg)
	if err != nil {
		return nil, err
	}

	return &lnrpc.UnlockWalletResponse{}, nil
}

// ChangePassword changes the password of the wallet and sends the new password
// across the UnlockPasswords channel to automatically unlock the wallet if
// successful.
func (u *UnlockerService) ChangePassword(ctx context.Context,
	in *lnrpc.ChangePasswordRequest) (*lnrpc.ChangePasswordResponse, error) {

	publicPw := in.CurrentPassword
	privatePw := in.CurrentPassword

	// If the current password is blank, we'll assume the user is coming
	// from a --noseedbackup state, so we'll use the default passwords.
	if len(in.CurrentPassword) == 0 {
		publicPw = lnwallet.DefaultPublicPassphrase
		privatePw = lnwallet.DefaultPrivatePassphrase
	}

	// Reject an invalid replacement before claiming handoff or opening.
	if err := ValidatePassword(in.NewPassword); err != nil {
		return nil, err
	}

	if err := u.claimHandoff(); err != nil {
		return nil, err
	}

	delivered := false
	defer func() {
		u.finishHandoff(delivered)
	}()

	u.mtx.Lock()
	cfg, err := u.resolveManagerConfig(0, publicPw)
	if err != nil {
		u.mtx.Unlock()

		return nil, err
	}

	mgr, w, err := u.openAndUnlockWallet(ctx, &cfg, privatePw)
	u.mtx.Unlock()
	if err != nil {
		return nil, err
	}

	mgrOwned := true
	defer func() {
		if mgrOwned {
			_ = mgr.Stop()
		}
	}()

	err = u.rotatePassphrases(
		ctx, w, w.IsWatchOnly(), &cfg, publicPw, privatePw, in,
	)
	if err != nil {
		return nil, err
	}

	// Finally, send the new password across the UnlockMsgs channel to
	// automatically unlock the wallet.
	walletUnlockMsg := &WalletUnlockMsg{
		Passphrase:    in.NewPassword,
		Wallet:        w,
		Manager:       mgr,
		ManagerConfig: cfg,
		StatelessInit: in.StatelessInit,
	}
	// Transfer mgr ownership to handoffUnlockMsg (and on to lnd).
	mgrOwned = false
	var adminMac []byte
	adminMac, delivered, err = u.handoffUnlockMsg(ctx, walletUnlockMsg)
	if err != nil {
		return nil, err
	}

	return &lnrpc.ChangePasswordResponse{
		AdminMacaroon: adminMac,
	}, nil
}

// rotatePassphrases verifies the caller context is still active, removes
// stale macaroon files if requested, rotates the wallet passphrase on an
// uncanceled context so an admitted rotation runs to completion, and then
// rotates the macaroon store passphrase to keep both stores synchronized.
func (u *UnlockerService) rotatePassphrases(ctx context.Context,
	w wallet.Controller, watchOnly bool, cfg *wallet.ManagerConfig,
	publicPw, privatePw []byte, in *lnrpc.ChangePasswordRequest) error {

	// Abort before removing macaroon files or rotating the wallet
	// passphrase if the caller has already canceled the request.
	if err := ctx.Err(); err != nil {
		return err
	}

	// Before we actually change the password, we need to check if all flags
	// were set correctly. The content of the previously generated macaroon
	// files will become invalid after we generate a new root key. So we try
	// to delete them here and they will be recreated during normal startup
	// later. If they are missing, this is only an error if the
	// stateless_init flag was not set.
	if in.NewMacaroonRootKey || in.StatelessInit {
		for _, file := range u.macaroonFiles {
			err := os.Remove(file)
			if err != nil && !in.StatelessInit {
				return fmt.Errorf("could not remove "+
					"macaroon file: %v. if the wallet "+
					"was initialized stateless please "+
					"add the --stateless_init "+
					"flag", err)
			}
		}
	}

	// Rotate passphrases according to the active storage backend: KVDB
	// rotates both public and private passphrases atomically, whereas SQL
	// wallets have only the private passphrase.
	changeReq := wallet.ChangePassphraseRequest{
		ChangePrivate: !watchOnly ||
			cfg.Backend != wallet.DBBackendKVDB,
		PrivateOld: privatePw,
		PrivateNew: in.NewPassword,
	}

	// TODO(yy): simplify ChangePrivate to true and remove this KVDB public
	// passphrase rotation block once kvdb is deprecated.
	if cfg.Backend == wallet.DBBackendKVDB {
		changeReq.ChangePublic = true
		changeReq.PublicOld = publicPw
		changeReq.PublicNew = in.NewPassword
	}

	// Detach caller cancellation so an admitted passphrase rotation runs to
	// completion and proceeds into rotating the macaroon store rather than
	// leaving the wallet and macaroon DB on different passphrases.
	err := w.ChangePassphrase(context.WithoutCancel(ctx), changeReq)
	if err != nil {
		return fmt.Errorf("unable to change wallet passphrase: "+
			"%v", err)
	}
	// TODO(yy): remove it once kvdb is deprecated.
	if cfg.Backend == wallet.DBBackendKVDB {
		cfg.KVDBPubPassphrase = in.NewPassword
	}

	// The next step is to load the macaroon database, change the password
	// then close it again.
	// Attempt to open the macaroon DB, unlock it and then change
	// the passphrase.
	rootKeyStore, err := macaroons.NewRootKeyStorage(u.macaroonDB)
	if err != nil {
		return err
	}
	macaroonService, err := macaroons.NewService(
		rootKeyStore, "lnd", in.StatelessInit,
	)
	if err != nil {
		return err
	}

	err = macaroonService.CreateUnlock(&privatePw)
	if err != nil {
		closeErr := macaroonService.Close()
		if closeErr != nil {
			return fmt.Errorf("could not create unlock: %v "+
				"--> follow-up error when closing: %v", err,
				closeErr)
		}

		return err
	}
	err = macaroonService.ChangePassword(privatePw, in.NewPassword)
	if err != nil {
		closeErr := macaroonService.Close()
		if closeErr != nil {
			return fmt.Errorf("could not change password: %v "+
				"--> follow-up error when closing: %v", err,
				closeErr)
		}

		return err
	}

	// If requested by the user, attempt to replace the existing
	// macaroon root key with a new one.
	if in.NewMacaroonRootKey {
		err = macaroonService.GenerateNewRootKey()
		if err != nil {
			closeErr := macaroonService.Close()
			if closeErr != nil {
				return fmt.Errorf("could not generate "+
					"new root key: %v --> follow-up error "+
					"when closing: %v", err, closeErr)
			}

			return err
		}
	}

	err = macaroonService.Close()
	if err != nil {
		return fmt.Errorf("could not close macaroon service: %w",
			err)
	}

	return nil
}

// ValidatePassword assures the password meets all of our constraints.
func ValidatePassword(password []byte) error {
	// Passwords should have a length of at least 8 characters.
	if len(password) < 8 {
		return errors.New("password must have at least 8 characters")
	}

	return nil
}
