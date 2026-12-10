package walletunlocker

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/macaroons"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// mockPassphraseWallet mocks the wallet passphrase rotation method while
// embedding wallet.Controller to satisfy the interface.
type mockPassphraseWallet struct {
	wallet.Controller

	mock.Mock
}

// ChangePassphrase forwards passphrase rotation calls to testify/mock.
func (m *mockPassphraseWallet) ChangePassphrase(ctx context.Context,
	req wallet.ChangePassphraseRequest) error {

	args := m.Called(ctx, req)

	return args.Error(0)
}

// newTestMacaroonBackend creates a bbolt-backed macaroon store unlocked
// under pw in dir and leaves the kvdb backend open until test cleanup.
func newTestMacaroonBackend(t *testing.T, dir string,
	pw []byte) kvdb.Backend {

	t.Helper()

	db, err := kvdb.Create(
		kvdb.BoltBackendName, filepath.Join(dir, "macaroons.db"),
		true, kvdb.DefaultDBTimeout, false,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = db.Close()
	})

	store, err := macaroons.NewRootKeyStorage(db)
	require.NoError(t, err)
	require.NoError(t, store.CreateUnlock(&pw))

	rootIDCtx := macaroons.ContextWithRootKeyID(
		t.Context(), macaroons.DefaultRootKeyID,
	)
	_, _, err = store.RootKey(rootIDCtx)
	require.NoError(t, err)
	require.NoError(t, store.Close())

	return db
}

// assertMacaroonStorePassword verifies whether pw currently unlocks the
// macaroon root key database.
func assertMacaroonStorePassword(t *testing.T, db kvdb.Backend, pw []byte,
	wantOK bool) {

	t.Helper()

	store, err := macaroons.NewRootKeyStorage(db)
	require.NoError(t, err)
	defer func() {
		require.NoError(t, store.Close())
	}()

	err = store.CreateUnlock(&pw)
	if !wantOK {
		require.Error(t, err)

		return
	}
	require.NoError(t, err)

	rootIDCtx := macaroons.ContextWithRootKeyID(
		t.Context(), macaroons.DefaultRootKeyID,
	)
	_, _, err = store.RootKey(rootIDCtx)
	require.NoError(t, err)
}

// TestRotatePassphrasesCanceledBeforeStartError verifies that a pre-canceled
// RPC context stops rotatePassphrases before deleting macaroon files or calling
// the wallet's passphrase rotation method.
func TestRotatePassphrasesCanceledBeforeStartError(t *testing.T) {
	t.Parallel()

	// Create a temporary macaroon file and database locked under oldPw, and
	// cancel the caller context before initiating passphrase rotation.
	testDir := t.TempDir()
	oldPw := []byte("old-password")
	newPw := []byte("new-password")

	macDB := newTestMacaroonBackend(t, testDir, oldPw)
	macFile := filepath.Join(testDir, "admin.macaroon")
	require.NoError(t, os.WriteFile(macFile, []byte("macaroon"), 0600))

	service := New(&chaincfg.MainNetParams, []string{macFile})
	service.SetMacaroonDB(macDB)

	cfg := wallet.ManagerConfig{
		Backend:           wallet.DBBackendKVDB,
		KVDBPubPassphrase: oldPw,
	}
	req := &lnrpc.ChangePasswordRequest{
		CurrentPassword:    oldPw,
		NewPassword:        newPw,
		NewMacaroonRootKey: true,
	}
	mockWallet := &mockPassphraseWallet{}
	t.Cleanup(func() {
		mockWallet.AssertExpectations(t)
	})

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	// Call rotatePassphrases with the pre-canceled context to confirm it
	// aborts prior to any store mutation.
	err := service.rotatePassphrases(
		ctx, mockWallet, false, &cfg, oldPw, oldPw, req,
	)

	// Confirm the cancellation error is surfaced while macaroon files,
	// KVDB config passphrase, and wallet/macaroon store state remain
	// untouched.
	require.ErrorIs(t, err, context.Canceled)
	_, statErr := os.Stat(macFile)
	require.NoError(t, statErr)
	require.Equal(t, oldPw, cfg.KVDBPubPassphrase)
	assertMacaroonStorePassword(t, macDB, oldPw, true)
	assertMacaroonStorePassword(t, macDB, newPw, false)
}

// TestRotatePassphrasesMidRotationCancelSuccess verifies that when the caller
// context cancels during wallet passphrase rotation, rotatePassphrases runs
// the rotation on a non-canceled context and finishes updating the macaroon
// database to the new password.
func TestRotatePassphrasesMidRotationCancelSuccess(t *testing.T) {
	t.Parallel()

	// Initialize an unlocker service backed by an existing macaroon DB and
	// configure the mock wallet to cancel the caller context inside
	// ChangePassphrase while asserting the context passed to the wallet has
	// not been canceled.
	testDir := t.TempDir()
	oldPw := []byte("old-password")
	newPw := []byte("new-password")

	macDB := newTestMacaroonBackend(t, testDir, oldPw)
	service := New(&chaincfg.MainNetParams, nil)
	service.SetMacaroonDB(macDB)

	cfg := wallet.ManagerConfig{
		Backend:           wallet.DBBackendKVDB,
		KVDBPubPassphrase: oldPw,
	}
	req := &lnrpc.ChangePasswordRequest{
		CurrentPassword: oldPw,
		NewPassword:     newPw,
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	mockWallet := &mockPassphraseWallet{}
	expectedWalletReq := wallet.ChangePassphraseRequest{
		ChangePublic:  true,
		ChangePrivate: true,
		PublicOld:     oldPw,
		PublicNew:     newPw,
		PrivateOld:    oldPw,
		PrivateNew:    newPw,
	}
	mockWallet.On(
		"ChangePassphrase",
		mock.Anything,
		expectedWalletReq,
	).Run(func(args mock.Arguments) {
		callCtx, ok := args.Get(0).(context.Context)
		require.True(t, ok)
		cancel()
		require.NoError(t, callCtx.Err())
	}).Return(nil).Once()

	// Execute rotatePassphrases and let the wallet mock simulate an RPC
	// disconnect during wallet re-encryption.
	err := service.rotatePassphrases(
		ctx, mockWallet, false, &cfg, oldPw, oldPw, req,
	)

	// Verify rotatePassphrases succeeds even though the caller context was
	// canceled mid-flight, keeping both the wallet config and macaroon DB
	// synchronized on the new password.
	require.NoError(t, err)
	require.ErrorIs(t, ctx.Err(), context.Canceled)
	mockWallet.AssertExpectations(t)
	require.Equal(t, newPw, cfg.KVDBPubPassphrase)
	assertMacaroonStorePassword(t, macDB, newPw, true)
	assertMacaroonStorePassword(t, macDB, oldPw, false)
}

// TestResolveManagerConfigSuccess verifies that resolveManagerConfig threads
// the legacy KVDB public passphrase from unlock callers, falls back to the
// default public passphrase when unset, preserves an already-configured KVDB
// passphrase when no override is supplied, and leaves native SQLite configs
// without a KVDB passphrase.
//
// TODO(yy): remove KVDB cases once kvdb is deprecated.
func TestResolveManagerConfigSuccess(t *testing.T) {
	t.Parallel()

	// Define distinct backend and passphrase combinations that exercise
	// every KVDB passphrase resolution branch alongside native SQLite.
	customPass := []byte("custom-pub-passphrase")
	presetPass := []byte("preset-pub-passphrase")

	testCases := []struct {
		// name identifies the subtest scenario.
		name string

		// mgrCfg is the initial wallet manager config injected into
		// the unlocker service.
		mgrCfg wallet.ManagerConfig

		// pubPass is the public passphrase supplied by the unlock or
		// wallet initialization caller.
		pubPass []byte

		// expectedPubPass is the KVDB public passphrase expected on
		// the resolved manager config.
		expectedPubPass []byte
	}{
		{
			name: "kvdb applies caller passphrase override",
			mgrCfg: wallet.ManagerConfig{
				Backend:           wallet.DBBackendKVDB,
				KVDBPubPassphrase: presetPass,
			},
			pubPass:         customPass,
			expectedPubPass: customPass,
		},
		{
			name: "kvdb falls back to default passphrase",
			mgrCfg: wallet.ManagerConfig{
				Backend: wallet.DBBackendKVDB,
			},
			pubPass:         nil,
			expectedPubPass: lnwallet.DefaultPublicPassphrase,
		},
		{
			name: "kvdb preserves preset passphrase",
			mgrCfg: wallet.ManagerConfig{
				Backend:           wallet.DBBackendKVDB,
				KVDBPubPassphrase: presetPass,
			},
			pubPass:         nil,
			expectedPubPass: presetPass,
		},
		{
			name: "sqlite ignores caller kvdb passphrase",
			mgrCfg: wallet.ManagerConfig{
				Backend: wallet.DBBackendSQLite,
			},
			pubPass:         customPass,
			expectedPubPass: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange an unlocker service populated with mainnet
			// parameters and the case-specific manager config.
			service := New(&chaincfg.MainNetParams, nil)
			service.SetManagerConfig(tc.mgrCfg, nil)

			// Resolve the manager config using the caller-supplied
			// public passphrase without changing the recovery
			// window.
			cfg, err := service.resolveManagerConfig(0, tc.pubPass)

			// Verify resolution succeeds with the expected KVDB
			// public passphrase and populated chain parameters,
			// while leaving the injected config untouched.
			require.NoError(t, err)
			require.Equal(
				t, tc.expectedPubPass, cfg.KVDBPubPassphrase,
			)
			require.Equal(
				t, chaincfg.MainNetParams, cfg.ChainParams,
			)
			require.Equal(
				t, tc.mgrCfg.KVDBPubPassphrase,
				service.mgrCfg.KVDBPubPassphrase,
			)
		})
	}
}
