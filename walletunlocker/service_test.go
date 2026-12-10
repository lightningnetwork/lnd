package walletunlocker_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2/hdkeychain"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/btcsuite/btcwallet/snacl"
	"github.com/btcsuite/btcwallet/waddrmgr"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightningnetwork/lnd/aezeed"
	"github.com/lightningnetwork/lnd/chainreg"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/btcwallet"
	"github.com/lightningnetwork/lnd/macaroons"
	"github.com/lightningnetwork/lnd/walletunlocker"
	"github.com/stretchr/testify/require"
)

var (
	testPassword = []byte("test-password")
	testSeed     = []byte("test-seed-123456789")
	testMac      = []byte("fakemacaroon")

	testEntropy = [aezeed.EntropySize]byte{
		0x81, 0xb6, 0x37, 0xd8,
		0x63, 0x59, 0xe6, 0x96,
		0x0d, 0xe7, 0x95, 0xe4,
		0x1e, 0x0b, 0x4c, 0xfd,
	}

	testNetParams = &chaincfg.MainNetParams

	testRecoveryWindow uint32 = 150

	defaultTestTimeout = 30 * time.Second

	defaultRootKeyIDContext = macaroons.ContextWithRootKeyID(
		context.Background(), macaroons.DefaultRootKeyID,
	)
)

// testManagerConfig resolves a local native SQLite wallet.ManagerConfig for
// testDir.
func testManagerConfig(t *testing.T, testDir string) (wallet.ManagerConfig,
	func(context.Context) (walletdb.DB, error)) {

	t.Helper()

	dbDir := btcwallet.NetworkDir(testDir, testNetParams)
	require.NoError(t, os.MkdirAll(dbDir, 0700))

	mgrCfg := wallet.ManagerConfig{
		Backend:     wallet.DBBackendSQLite,
		DataSource:  filepath.Join(dbDir, lncfg.SqliteWalletDBName),
		ChainParams: *testNetParams,
		ChainSource: &chainreg.NoChainSource{
			BestBlockTime: time.Now(),
			GenesisHash:   testNetParams.GenesisHash,
		},
	}

	return mgrCfg, nil
}

// testBoltManagerConfig resolves a legacy Bolt KVDB wallet.ManagerConfig for
// testDir.
//
// TODO(yy): remove it once kvdb is deprecated.
func testBoltManagerConfig(t *testing.T,
	testDir string) (wallet.ManagerConfig,
	func(context.Context) (walletdb.DB, error)) {

	t.Helper()

	dbDir := btcwallet.NetworkDir(testDir, testNetParams)
	require.NoError(t, os.MkdirAll(dbDir, 0700))

	mgrCfg, probe := lncfg.ResolveBoltWalletConfig(dbDir, &kvdb.BoltConfig{
		NoFreelistSync: true,
		DBTimeout:      time.Minute,
	})
	mgrCfg.ChainParams = *testNetParams
	mgrCfg.ChainSource = &chainreg.NoChainSource{
		BestBlockTime: time.Now(),
		GenesisHash:   testNetParams.GenesisHash,
	}

	return mgrCfg, probe
}

// newTestUnlockerService creates an UnlockerService configured for testDir via
// SetManagerConfig.
func newTestUnlockerService(t *testing.T, testDir string,
	macFiles []string) *walletunlocker.UnlockerService {

	t.Helper()

	mgrCfg, probe := testManagerConfig(t, testDir)
	service := walletunlocker.New(testNetParams, macFiles)
	service.SetManagerConfig(mgrCfg, probe)

	return service
}

func createTestWallet(t *testing.T, dir string, netParams *chaincfg.Params) {
	createTestWalletWithPw(t, testPassword, testPassword, dir, netParams)
}

// init sets the fast KDF options before parallel wallet fixtures start.
// SQL wallet creation reads the shared waddrmgr defaults directly.
func init() {
	fastScrypt := waddrmgr.FastScryptOptions
	waddrmgr.SetSecretKeyGen(func(passphrase *[]byte,
		_ *waddrmgr.ScryptOptions) (*snacl.SecretKey, error) {

		return snacl.NewSecretKey(
			passphrase, fastScrypt.N, fastScrypt.R, fastScrypt.P,
		)
	})
	waddrmgr.DefaultScryptOptions = fastScrypt
}

// createTestWalletWithPw creates a new native SQLite test wallet on disk.
func createTestWalletWithPw(t *testing.T, pubPw, privPw []byte, dir string,
	netParams *chaincfg.Params) {

	// Create a new native SQLite test wallet on disk at
	// <netDir>/wallet.sqlite.
	netDir := btcwallet.NetworkDir(dir, netParams)
	require.NoError(t, os.MkdirAll(netDir, 0700))

	mgrCfg := wallet.ManagerConfig{
		Backend:     wallet.DBBackendSQLite,
		DataSource:  filepath.Join(netDir, lncfg.SqliteWalletDBName),
		ChainParams: *netParams,
		ChainSource: &chainreg.NoChainSource{
			BestBlockTime: time.Now(),
			GenesisHash:   netParams.GenesisHash,
		},
	}

	ctx := t.Context()
	mgr, err := wallet.NewManager(ctx, mgrCfg)
	require.NoError(t, err)

	_, err = mgr.Start(ctx)
	require.NoError(t, err)

	recWin := uint32(0)
	_, err = mgr.Create(wallet.CreateWalletParams{
		Name:              lnwallet.DefaultWalletName,
		Mode:              wallet.ModeImportSeed,
		Seed:              testSeed,
		RecoveryWindow:    &recWin,
		Birthday:          time.Time{},
		PubPassphrase:     pubPw,
		PrivatePassphrase: privPw,
	})
	require.NoError(t, err)
	require.NoError(t, mgr.Stop())
}

func createSeedAndMnemonic(t *testing.T,
	pass []byte) (*aezeed.CipherSeed, aezeed.Mnemonic) {

	cipherSeed, err := aezeed.New(
		keychain.CurrentKeyDerivationVersion, &testEntropy, time.Now(),
	)
	require.NoError(t, err)

	// With the new seed created, we'll convert it into a mnemonic phrase
	// that we'll send over to initialize the wallet.
	mnemonic, err := cipherSeed.ToMnemonic(pass)
	require.NoError(t, err)
	return cipherSeed, mnemonic
}

// openOrCreateTestMacStore opens or creates a bbolt DB and then initializes a
// root key storage for that DB and then unlocks it, creating a root key in the
// process.
func openOrCreateTestMacStore(tempDir string, pw *[]byte,
	netParams *chaincfg.Params) (*macaroons.RootKeyStorage, error) {

	netDir := btcwallet.NetworkDir(tempDir, netParams)
	err := os.MkdirAll(netDir, 0700)
	if err != nil {
		return nil, err
	}
	db, err := kvdb.Create(
		kvdb.BoltBackendName, path.Join(netDir, "macaroons.db"),
		true, kvdb.DefaultDBTimeout, false,
	)
	if err != nil {
		return nil, err
	}

	store, err := macaroons.NewRootKeyStorage(db)
	if err != nil {
		_ = db.Close()
		return nil, err
	}

	err = store.CreateUnlock(pw)
	if err != nil {
		_ = store.Close()
		return nil, err
	}
	_, _, err = store.RootKey(defaultRootKeyIDContext)
	if err != nil {
		_ = store.Close()
		return nil, err
	}

	return store, nil
}

// TestGenSeed tests that the gen seed method generates a valid
// cipher seed mnemonic phrase and user provided source of entropy.
func TestGenSeed(t *testing.T) {
	t.Parallel()

	// First, we'll create a new test directory and unlocker service for
	// that directory.
	testDir := t.TempDir()

	service := newTestUnlockerService(t, testDir, nil)

	// Now that the service has been created, we'll ask it to generate a
	// new seed for us given a test passphrase.
	aezeedPass := []byte("kek")
	genSeedReq := &lnrpc.GenSeedRequest{
		AezeedPassphrase: aezeedPass,
		SeedEntropy:      testEntropy[:],
	}

	ctx := t.Context()
	seedResp, err := service.GenSeed(ctx, genSeedReq)
	require.NoError(t, err)

	// We should then be able to take the generated mnemonic, and properly
	// decipher both it.
	var mnemonic aezeed.Mnemonic
	copy(mnemonic[:], seedResp.CipherSeedMnemonic[:])
	_, err = mnemonic.ToCipherSeed(aezeedPass)
	require.NoError(t, err)
}

// TestGenSeedGenerateEntropy tests that the gen seed method generates a valid
// cipher seed mnemonic passphrase even when the user doesn't provide its own
// source of entropy.
func TestGenSeedGenerateEntropy(t *testing.T) {
	t.Parallel()

	// First, we'll create a new test directory and unlocker service for
	// that directory.
	testDir := t.TempDir()
	service := newTestUnlockerService(t, testDir, nil)

	// Now that the service has been created, we'll ask it to generate a
	// new seed for us given a test passphrase. Note that we don't actually
	aezeedPass := []byte("kek")
	genSeedReq := &lnrpc.GenSeedRequest{
		AezeedPassphrase: aezeedPass,
	}

	ctx := t.Context()
	seedResp, err := service.GenSeed(ctx, genSeedReq)
	require.NoError(t, err)

	// We should then be able to take the generated mnemonic, and properly
	// decipher both it.
	var mnemonic aezeed.Mnemonic
	copy(mnemonic[:], seedResp.CipherSeedMnemonic[:])
	_, err = mnemonic.ToCipherSeed(aezeedPass)
	require.NoError(t, err)
}

// TestGenSeedInvalidEntropy tests that if a user attempt to create a seed with
// the wrong number of bytes for the initial entropy, then the proper error is
// returned.
func TestGenSeedInvalidEntropy(t *testing.T) {
	t.Parallel()

	// First, we'll create a new test directory and unlocker service for
	// that directory.
	testDir := t.TempDir()
	service := newTestUnlockerService(t, testDir, nil)

	// Now that the service has been created, we'll ask it to generate a
	// new seed for us given a test passphrase. However, we'll be using an
	// invalid set of entropy that's 55 bytes, instead of 15 bytes.
	aezeedPass := []byte("kek")
	genSeedReq := &lnrpc.GenSeedRequest{
		AezeedPassphrase: aezeedPass,
		SeedEntropy:      bytes.Repeat([]byte("a"), 55),
	}

	// We should get an error now since the entropy source was invalid.
	ctx := t.Context()
	_, err := service.GenSeed(ctx, genSeedReq)
	require.Error(t, err)
	require.Contains(t, err.Error(), "incorrect entropy length")
}

// TestInitWallet tests that the user is able to properly initialize the wallet
// given an existing cipher seed passphrase.
func TestInitWallet(t *testing.T) {
	t.Parallel()

	// testDir is empty, meaning wallet was not created from before.
	testDir := t.TempDir()

	// Create new UnlockerService.
	service := newTestUnlockerService(t, testDir, nil)

	// Once we have the unlocker service created, we'll now instantiate a
	// new cipher seed and its mnemonic.
	pass := []byte("test")
	cipherSeed, mnemonic := createSeedAndMnemonic(t, pass)

	// Now that we have all the necessary items, we'll now issue the Init
	// command to the wallet. This should check the validity of the cipher
	// seed, then send over the initialization information over the init
	// channel.
	ctx := t.Context()
	req := &lnrpc.InitWalletRequest{
		WalletPassword:     testPassword,
		CipherSeedMnemonic: mnemonic[:],
		AezeedPassphrase:   pass,
		RecoveryWindow:     int32(testRecoveryWindow),
		StatelessInit:      true,
	}
	errChan := make(chan error, 1)
	go func() {
		response, err := service.InitWallet(ctx, req)
		if err != nil {
			errChan <- err
			return
		}

		if !bytes.Equal(response.AdminMacaroon, testMac) {
			errChan <- fmt.Errorf("mismatched macaroon: "+
				"expected %x, got %x", testMac,
				response.AdminMacaroon)
		}
	}()

	// The same user passphrase, and also the plaintext cipher seed
	// should be sent over and match exactly.
	select {
	case err := <-errChan:
		require.NoError(t, err, "InitWallet call failed")

	case msg := <-service.InitMsgs:
		msgSeed := msg.WalletSeed
		require.Equal(t, testPassword, msg.Passphrase)
		require.Equal(
			t, cipherSeed.InternalVersion, msgSeed.InternalVersion,
		)
		require.Equal(t, cipherSeed.Birthday, msgSeed.Birthday)
		require.Equal(t, cipherSeed.Entropy, msgSeed.Entropy)
		require.Equal(t, testRecoveryWindow, msg.RecoveryWindow)
		require.Equal(t, true, msg.StatelessInit)

		// Send a fake macaroon that should be returned in the response
		// in the async code above.
		service.MacResponseChan <- testMac

	case <-time.After(defaultTestTimeout):
		require.FailNow(t, "password not received")
	}

	// Create a wallet in testDir.
	createTestWallet(t, testDir, testNetParams)

	// Now calling InitWallet should fail, since a wallet already exists in
	// the directory.
	_, err := service.InitWallet(ctx, req)
	require.Error(t, err)

	// Similarly, if we try to do GenSeed again, we should get an error as
	// the wallet already exists.
	_, err = service.GenSeed(ctx, &lnrpc.GenSeedRequest{})
	require.Error(t, err)
}

// TestCreateWalletInvalidEntropy tests that if we attempt to create a wallet
// with an invalid cipher seed, then we'll receive an error.
func TestCreateWalletInvalidEntropy(t *testing.T) {
	t.Parallel()

	// testDir is empty, meaning wallet was not created from before.
	testDir := t.TempDir()

	// Create new UnlockerService.
	service := newTestUnlockerService(t, testDir, nil)

	// We'll attempt to init the wallet with an invalid cipher seed and
	// passphrase.
	req := &lnrpc.InitWalletRequest{
		WalletPassword:     testPassword,
		CipherSeedMnemonic: []string{"invalid", "seed"},
		AezeedPassphrase:   []byte("fake pass"),
	}

	ctx := t.Context()
	_, err := service.InitWallet(ctx, req)
	require.Error(t, err)
}

// TestUnlockWallet checks that trying to unlock non-existing wallet fails, that
// unlocking existing wallet with wrong passphrase fails, and that unlocking
// existing wallet with correct passphrase succeeds.
func TestUnlockWallet(t *testing.T) {
	t.Parallel()

	// testDir is empty, meaning wallet was not created from before.
	testDir := t.TempDir()

	// Create an UnlockerService for the test directory.
	service := newTestUnlockerService(t, testDir, nil)

	ctx := t.Context()
	req := &lnrpc.UnlockWalletRequest{
		WalletPassword: testPassword,
		RecoveryWindow: int32(testRecoveryWindow),
		StatelessInit:  true,
	}

	// Should fail to unlock non-existing wallet.
	_, err := service.UnlockWallet(ctx, req)
	require.Error(t, err)

	// Create a wallet we can try to unlock.
	createTestWallet(t, testDir, testNetParams)

	// Try unlocking this wallet with the wrong passphrase.
	wrongReq := &lnrpc.UnlockWalletRequest{
		WalletPassword: []byte("wrong-ofc"),
	}
	_, err = service.UnlockWallet(ctx, wrongReq)
	require.Error(t, err)

	// With the correct password, we should be able to unlock the wallet.
	errChan := make(chan error, 1)
	go func() {
		// With the correct password, we should be able to unlock the
		// wallet.
		_, err := service.UnlockWallet(ctx, req)
		if err != nil {
			errChan <- err
		}
	}()

	// Password and recovery window should be sent over the channel.
	select {
	case err := <-errChan:
		require.NoError(t, err, "UnlockWallet call failed")

	case unlockMsg := <-service.UnlockMsgs:
		require.Equal(t, testPassword, unlockMsg.Passphrase)
		require.Equal(t, testRecoveryWindow, unlockMsg.RecoveryWindow)
		require.Equal(t, true, unlockMsg.StatelessInit)
		require.Equal(
			t, testRecoveryWindow,
			unlockMsg.ManagerConfig.RecoveryWindow,
		)
		require.Equal(
			t, wallet.DBBackendSQLite,
			unlockMsg.ManagerConfig.Backend,
		)
		require.Empty(t, unlockMsg.ManagerConfig.KVDBPubPassphrase)
		require.Equal(
			t, testNetParams.Name,
			unlockMsg.ManagerConfig.ChainParams.Name,
		)

		// Send a fake macaroon that should be returned in the response
		// in the async code above.
		service.MacResponseChan <- testMac
		require.NoError(t, unlockMsg.Manager.Stop())

	case <-time.After(defaultTestTimeout):
		require.FailNow(t, "password not received")
	}
}

// TestChangeWalletPasswordNewRootKey tests that we can successfully change the
// wallet's password needed to unlock it and rotate the root key for the
// macaroons in the same process.
func TestChangeWalletPasswordNewRootKey(t *testing.T) {
	t.Parallel()

	// testDir is empty, meaning wallet was not created from before.
	testDir := t.TempDir()

	// Changing the password of the wallet will also try to change the
	// password of the macaroon DB. We create a default DB here but close it
	// immediately so the service does not fail when trying to open it.
	store, err := openOrCreateTestMacStore(
		testDir, &testPassword, testNetParams,
	)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	// Create some files that will act as macaroon files that should be
	// deleted after a password change is successful with a new root key
	// requested.
	var tempFiles []string
	for i := 0; i < 3; i++ {
		file, err := os.CreateTemp(testDir, "")
		require.NoError(t, err, "unable to create temp file")
		tempFiles = append(tempFiles, file.Name())
		require.NoError(t, file.Close())
	}

	// Create a new UnlockerService with the temp macaroon files.
	service := newTestUnlockerService(t, testDir, tempFiles)
	service.SetMacaroonDB(store.Backend)

	ctx := t.Context()
	newPassword := []byte("hunter2???")

	req := &lnrpc.ChangePasswordRequest{
		CurrentPassword:    testPassword,
		NewPassword:        newPassword,
		NewMacaroonRootKey: true,
	}

	// Changing the password to a non-existing wallet should fail.
	_, err = service.ChangePassword(ctx, req)
	require.Error(t, err)

	// Create a wallet to test changing the password.
	createTestWallet(t, testDir, testNetParams)

	// Attempting to change the wallet's password using an incorrect
	// current password should fail.
	wrongReq := &lnrpc.ChangePasswordRequest{
		CurrentPassword: []byte("wrong-ofc"),
		NewPassword:     newPassword,
	}
	_, err = service.ChangePassword(ctx, wrongReq)
	require.Error(t, err)

	// The files should still exist after an unsuccessful attempt to change
	// the wallet's password.
	for _, tempFile := range tempFiles {
		_, err := os.Stat(tempFile)
		require.False(t, os.IsNotExist(err))
	}

	// Attempting to change the wallet's password using an invalid
	// new password should fail.
	wrongReq.NewPassword = []byte("8")
	_, err = service.ChangePassword(ctx, wrongReq)
	require.Error(t, err)

	// When providing the correct wallet's current password and a new
	// password that meets the length requirement, the password change
	// should succeed.
	errChan := make(chan error, 1)
	go doChangePassword(service, req, errChan)

	// The new password should be sent over the channel.
	select {
	case err := <-errChan:
		require.NoError(t, err, "ChangePassword call failed")

	case unlockMsg := <-service.UnlockMsgs:
		require.Equal(t, newPassword, unlockMsg.Passphrase)
		require.Equal(
			t, wallet.DBBackendSQLite,
			unlockMsg.ManagerConfig.Backend,
		)
		require.Empty(t, unlockMsg.ManagerConfig.KVDBPubPassphrase)
		require.Equal(
			t, testNetParams.Name,
			unlockMsg.ManagerConfig.ChainParams.Name,
		)

		// Send a fake macaroon that should be returned in the response
		// in the async code above.
		service.MacResponseChan <- testMac
		require.NoError(t, unlockMsg.Manager.Stop())

	case <-time.After(defaultTestTimeout):
		require.FailNow(t, "password not received")
	}

	// Wait for the doChangePassword goroutine to finish.
	select {
	case err := <-errChan:
		require.NoError(t, err, "ChangePassword call failed")

	case <-time.After(defaultTestTimeout):
		require.FailNow(t, "ChangePassword timed out")
	}

	// The files should no longer exist.
	for _, tempFile := range tempFiles {
		f, err := os.Open(tempFile)
		if err == nil {
			_ = f.Close()
		}
		require.Error(t, err)
	}

	// Close the old db first.
	require.NoError(t, store.Backend.Close())

	// Check that the new password can be used to open the db.
	assertPasswordChanged(t, testDir, req.NewPassword)
}

// TestChangeWalletPasswordStateless checks that trying to change the password
// of an existing wallet that was initialized stateless works when the
// --stateless_init flag is set. Also checks that if no password is given,
// the default password is used.
func TestChangeWalletPasswordStateless(t *testing.T) {
	t.Parallel()

	// testDir is empty, meaning wallet was not created from before.
	testDir := t.TempDir()

	// Changing the password of the wallet will also try to change the
	// password of the macaroon DB. We create a default DB here but close it
	// immediately so the service does not fail when trying to open it.
	store, err := openOrCreateTestMacStore(
		testDir, &lnwallet.DefaultPrivatePassphrase, testNetParams,
	)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	// Create a temp file that will act as the macaroon DB file that will
	// be deleted by changing the password.
	tmpFile, err := os.CreateTemp(testDir, "")
	require.NoError(t, err)
	tempMacFile := tmpFile.Name()
	err = tmpFile.Close()
	require.NoError(t, err)

	// Create a file name that does not exist that will be used as a
	// macaroon file reference. The fact that the file does not exist should
	// not throw an error when --stateless_init is used.
	nonExistingFile := path.Join(testDir, "does-not-exist")

	// Create a new UnlockerService with our temp files.
	service := newTestUnlockerService(
		t, testDir, []string{tempMacFile, nonExistingFile},
	)
	service.SetMacaroonDB(store.Backend)

	// Create a wallet we can try to unlock. We use the default password
	// so we can check that the unlocker service defaults to this when
	// we give it an empty CurrentPassword to indicate we come from a
	// --noencryptwallet state.
	createTestWalletWithPw(
		t, lnwallet.DefaultPublicPassphrase,
		lnwallet.DefaultPrivatePassphrase, testDir, testNetParams,
	)

	// We make sure that we get a proper error message if we forget to
	// add the --stateless_init flag but the macaroon files don't exist.
	badReq := &lnrpc.ChangePasswordRequest{
		NewPassword:        testPassword,
		NewMacaroonRootKey: true,
	}
	ctx := t.Context()
	_, err = service.ChangePassword(ctx, badReq)
	require.Error(t, err)

	// Prepare the correct request we are going to send to the unlocker
	// service. We don't provide a current password to indicate there
	// was none set before.
	req := &lnrpc.ChangePasswordRequest{
		NewPassword:        testPassword,
		StatelessInit:      true,
		NewMacaroonRootKey: true,
	}

	// Since we indicated the wallet was initialized stateless, the service
	// will block until it receives the macaroon through the channel
	// provided in the message in UnlockMsgs. So we need to call the service
	// async and then wait for the unlock message to arrive so we can send
	// back a fake macaroon.
	errChan := make(chan error, 1)
	go doChangePassword(service, req, errChan)

	// Password and recovery window should be sent over the channel.
	select {
	case err := <-errChan:
		require.NoError(t, err, "ChangePassword call failed")

	case unlockMsg := <-service.UnlockMsgs:
		require.Equal(t, testPassword, unlockMsg.Passphrase)
		require.Equal(
			t, wallet.DBBackendSQLite,
			unlockMsg.ManagerConfig.Backend,
		)
		require.Empty(t, unlockMsg.ManagerConfig.KVDBPubPassphrase)

		// Send a fake macaroon that should be returned in the response
		// in the async code above.
		service.MacResponseChan <- testMac
		require.NoError(t, unlockMsg.Manager.Stop())

	case <-time.After(defaultTestTimeout):
		require.FailNow(t, "password not received")
	}

	// Wait for the doChangePassword goroutine to finish.
	select {
	case err := <-errChan:
		require.NoError(t, err, "ChangePassword call failed")

	case <-time.After(defaultTestTimeout):
		require.FailNow(t, "ChangePassword timed out")
	}

	// Close the old db first.
	require.NoError(t, store.Backend.Close())

	// Check that the new password can be used to open the db.
	assertPasswordChanged(t, testDir, req.NewPassword)
}

func doChangePassword(service *walletunlocker.UnlockerService,
	req *lnrpc.ChangePasswordRequest, errChan chan error) {

	// When providing the correct wallet's current password and a new
	// password that meets the length requirement, the password change
	// should succeed.
	ctx := context.Background()
	response, err := service.ChangePassword(ctx, req)
	if err != nil {
		errChan <- fmt.Errorf("could not change password: %w", err)
		return
	}

	if !bytes.Equal(response.AdminMacaroon, testMac) {
		errChan <- fmt.Errorf("mismatched macaroon: expected %x, got "+
			"%x", testMac, response.AdminMacaroon)
		return
	}

	close(errChan)
}

// assertPasswordChanged asserts that the new password can be used to open the
// store.
func assertPasswordChanged(t *testing.T, testDir string, newPassword []byte) {
	// Open it and read the root key with the new password.
	store, err := openOrCreateTestMacStore(
		testDir, &newPassword, testNetParams,
	)
	require.NoError(t, err)

	// Assert that we can read the root key.
	_, _, err = store.RootKey(defaultRootKeyIDContext)
	require.NoError(t, err)

	// Close the db once done.
	require.NoError(t, store.Close())
	require.NoError(t, store.Backend.Close())
}

// TestWalletExistsNilProbeDoesNotCreateBoltWallet verifies that configuring a
// Bolt KVDB UnlockerService with a nil probe makes WalletExists return an error
// without implicitly opening or creating a wallet.db file on disk.
//
// TODO(yy): remove it once kvdb is deprecated.
func TestWalletExistsNilProbeDoesNotCreateBoltWallet(t *testing.T) {
	t.Parallel()

	// Arrange: Resolve a Bolt wallet config inside a fresh directory and
	// inject it with a nil KVDB probe.
	testDir := t.TempDir()
	mgrCfg, _ := testBoltManagerConfig(t, testDir)
	walletPath := filepath.Join(
		btcwallet.NetworkDir(testDir, testNetParams),
		lncfg.WalletDBName,
	)

	service := walletunlocker.New(testNetParams, nil)
	service.SetManagerConfig(mgrCfg, nil)

	// Act: Probe wallet existence without an injected KVDB probe.
	exists, err := service.WalletExists()

	// Assert: WalletExists rejects the missing probe and leaves no
	// wallet.db file on disk.
	require.ErrorContains(t, err, "missing legacy KVDB wallet probe")
	require.False(t, exists)
	require.NoFileExists(t, walletPath)
}

// TestWalletExistsOfflineWithoutChainStarter verifies that WalletExists runs
// offline without invoking SetChainSourceStarter when determining whether a
// wallet exists before unlock.
func TestWalletExistsOfflineWithoutChainStarter(t *testing.T) {
	t.Parallel()

	// Arrange a native SQLite wallet config without a pre-started
	// ChainSource and a starter callback that must never execute during
	// WalletExists.
	testDir := t.TempDir()
	mgrCfg, probe := testManagerConfig(t, testDir)
	mgrCfg.ChainSource = nil

	starterCalls := 0
	service := walletunlocker.New(testNetParams, nil)
	service.SetManagerConfig(mgrCfg, probe)
	service.SetChainSourceStarter(func() (chain.Interface, error) {
		starterCalls++

		return nil, errors.New("backend unreachable")
	})

	// Query wallet existence on an uninitialized database.
	exists, err := service.WalletExists()

	// Assert offline discovery reports absent without touching the backend.
	require.NoError(t, err)
	require.False(t, exists)
	require.Zero(t, starterCalls)
}

// TestChainSourceStarterRetrySuccess verifies that a transient backend startup
// error during unlock does not break subsequent unlock retries once the chain
// backend becomes reachable.
func TestChainSourceStarterRetrySuccess(t *testing.T) {
	t.Parallel()

	// Arrange an existing test wallet without ChainSource so unlock runs
	// the registered lazy starter.
	testDir := t.TempDir()
	createTestWallet(t, testDir, testNetParams)

	mgrCfg, probe := testManagerConfig(t, testDir)
	mgrCfg.ChainSource = nil

	expectedSource := &chainreg.NoChainSource{
		BestBlockTime: time.Now(),
		GenesisHash:   testNetParams.GenesisHash,
	}

	starterCalls := 0
	service := walletunlocker.New(testNetParams, nil)
	service.SetManagerConfig(mgrCfg, probe)
	service.SetChainSourceStarter(func() (chain.Interface, error) {
		starterCalls++
		if starterCalls == 1 {
			return nil, errors.New("bitcoind connection refused")
		}

		return expectedSource, nil
	})

	// Attempt unlock while the chain backend is still unreachable.
	_, _, _, err := service.LoadAndUnlockManaged(
		testPassword, testPassword, 0,
	)
	require.ErrorContains(t, err, "bitcoind connection refused")

	// Retry unlock once the chain backend starter succeeds.
	mgr, unlockedWallet, resolvedCfg, err := service.LoadAndUnlockManaged(
		testPassword, testPassword, 0,
	)

	// Assert the retry succeeds and propagates the started chain source.
	require.NoError(t, err)
	require.NotNil(t, unlockedWallet)
	require.NotNil(t, mgr)
	require.Equal(t, expectedSource, resolvedCfg.ChainSource)
	require.Equal(t, 2, starterCalls)
	require.NoError(t, mgr.Stop())
}

// TestCreateInitializedWalletInvalidWatchOnlyNoSQLFile verifies that an
// invalid watch-only InitWallet request is rejected before opening wallet
// storage so no empty wallet.sqlite file is left on disk.
func TestCreateInitializedWalletInvalidWatchOnlyNoSQLFile(t *testing.T) {
	t.Parallel()

	// Arrange a native SQLite wallet config and a depth-3 watch-only xpub
	// submitted while remote signing is disabled.
	testDir := t.TempDir()
	sqlitePath := filepath.Join(testDir, lncfg.SqliteWalletDBName)

	masterKey, err := hdkeychain.NewMaster(testEntropy[:], testNetParams)
	require.NoError(t, err)
	purposeKey, err := masterKey.Derive(
		hdkeychain.HardenedKeyStart + 84,
	)
	require.NoError(t, err)
	coinKey, err := purposeKey.Derive(hdkeychain.HardenedKeyStart)
	require.NoError(t, err)
	acctKey, err := coinKey.Derive(hdkeychain.HardenedKeyStart)
	require.NoError(t, err)
	acctXPub, err := acctKey.Neuter()
	require.NoError(t, err)

	service := walletunlocker.New(testNetParams, nil)
	service.SetManagerConfig(wallet.ManagerConfig{
		Backend:     wallet.DBBackendSQLite,
		DataSource:  sqlitePath,
		ChainParams: *testNetParams,
	}, nil)

	watchOnlyAccounts := map[waddrmgr.ScopedIndex]*hdkeychain.ExtendedKey{
		{
			Scope: waddrmgr.KeyScopeBIP0084,
			Index: 0,
		}: acctXPub,
	}
	initMsg := &walletunlocker.WalletInitMsg{
		Passphrase:        testPassword,
		WatchOnlyAccounts: watchOnlyAccounts,
	}

	// Attempt initialization with remote signer disabled.
	_, _, _, _, err = service.CreateInitializedWallet(
		t.Context(), initMsg, false,
	)

	// Assert the request fails before creating any SQLite database file.
	require.ErrorContains(t, err, "remote signer config disabled")
	require.NoFileExists(t, sqlitePath)
}
