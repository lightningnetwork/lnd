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
