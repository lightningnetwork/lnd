package btcwallet

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcwallet/waddrmgr"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// createAccountWallet is a mock ManagedWallet covering only the calls
// CreateAccount makes. The embedded wallet is deliberately left nil so any
// unexpected call fails loudly rather than returning zero values.
type createAccountWallet struct {
	*base.Wallet

	mock.Mock
}

// ListAccountsByName delegates cross-scope account lookup to mock.Mock.
func (w *createAccountWallet) ListAccountsByName(ctx context.Context,
	name string) ([]base.AccountInfo, error) {

	args := w.Called(ctx, name)
	accounts, _ := args.Get(0).([]base.AccountInfo)

	return accounts, args.Error(1)
}

// NewAccount delegates custom account creation to mock.Mock.
func (w *createAccountWallet) NewAccount(ctx context.Context,
	params base.NewAccountParams) (*base.AccountInfo, error) {

	args := w.Called(ctx, params)
	info, _ := args.Get(0).(*base.AccountInfo)

	return info, args.Error(1)
}

// newMockCreateAccountWallet constructs a BtcWallet backed by a strict mock
// managed wallet whose expectations are asserted on test cleanup.
func newMockCreateAccountWallet(
	t *testing.T) (*BtcWallet, *createAccountWallet) {

	t.Helper()

	walletMock := &createAccountWallet{}
	t.Cleanup(func() {
		walletMock.AssertExpectations(t)
	})

	w := &BtcWallet{
		wallet: walletMock,
		cfg:    &Config{Backend: base.DBBackendSQLite},
	}

	return w, walletMock
}

// TestCreateAccountSuccess verifies that valid custom accounts are created in
// the requested key scope with the expected AccountInfo metadata.
func TestCreateAccountSuccess(t *testing.T) {
	t.Parallel()

	const accountName = "custom"
	acctNum := base.AccountNumber(7)

	tests := []struct {
		name        string
		accountName string
		keyScope    waddrmgr.KeyScope
	}{
		{
			name:        "taproot account created",
			accountName: accountName,
			keyScope:    waddrmgr.KeyScopeBIP0086,
		},
		{
			name:        "witness pubkey account created",
			accountName: accountName,
			keyScope:    waddrmgr.KeyScopeBIP0084,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			// Arrange a mock managed wallet expecting the
			// duplicate-name lookup and NewAccount creation call.
			w, walletMock := newMockCreateAccountWallet(t)

			walletMock.On("ListAccountsByName",
				mock.Anything, test.accountName,
			).Return(nil, nil).Once()

			schema := waddrmgr.ScopeAddrMap[test.keyScope]
			newParams := base.NewAccountParams{
				Scope: test.keyScope,
				Name:  test.accountName,
			}
			retInfo := &base.AccountInfo{
				AccountNumber: &acctNum,
				AccountName:   test.accountName,
				KeyScope:      test.keyScope,
				AddrSchema:    schema,
			}
			walletMock.On("NewAccount",
				mock.Anything, newParams,
			).Return(retInfo, nil).Once()

			// Act by creating the custom account under test.
			props, err := w.CreateAccount(
				test.keyScope, test.accountName,
			)

			// Assert the created account info matches the returned
			// wallet metadata and all mock calls occurred once.
			require.NoError(t, err)
			require.Equal(t, retInfo, props)
		})
	}
}

// TestCreateAccountInvalidNameError verifies that empty and reserved account
// names are rejected before any wallet lookup or creation call is issued.
func TestCreateAccountInvalidNameError(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		accountName string
		expectedErr string
	}{
		{
			name:        "empty name rejected",
			accountName: "",
			expectedErr: "account name is required",
		},
		{
			name:        "default account name reserved",
			accountName: lnwallet.DefaultAccountName,
			expectedErr: "reserved by the wallet",
		},
		{
			name:        "imported account name reserved",
			accountName: waddrmgr.ImportedAddrAccountName,
			expectedErr: "reserved by the wallet",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			// Arrange a strict mock wallet with no expected calls
			// so validation failures cannot touch the store.
			w, _ := newMockCreateAccountWallet(t)

			// Act by attempting to create the disallowed account
			// name.
			props, err := w.CreateAccount(
				waddrmgr.KeyScopeBIP0086, test.accountName,
			)

			// Assert the validation error is returned and no wallet
			// calls were invoked.
			require.ErrorContains(t, err, test.expectedErr)
			require.Nil(t, props)
		})
	}
}

// TestCreateAccountDuplicateNameError verifies that account names already used
// in the requested scope or another key scope are rejected without calling
// NewAccount.
func TestCreateAccountDuplicateNameError(t *testing.T) {
	t.Parallel()

	const accountName = "custom"

	tests := []struct {
		name          string
		existingScope waddrmgr.KeyScope
	}{
		{
			name:          "duplicate in requested scope rejected",
			existingScope: waddrmgr.KeyScopeBIP0086,
		},
		{
			// Reject names already used in another key scope so
			// later coin selection never becomes ambiguous.
			name:          "duplicate in other scope rejected",
			existingScope: waddrmgr.KeyScopeBIP0084,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			// Arrange a mock wallet that returns the existing
			// account and expects no NewAccount calls.
			w, walletMock := newMockCreateAccountWallet(t)

			schema := waddrmgr.ScopeAddrMap[test.existingScope]
			existingAcctNum := base.AccountNumber(1)
			existing := []base.AccountInfo{
				{
					AccountNumber: &existingAcctNum,
					AccountName:   accountName,
					KeyScope:      test.existingScope,
					AddrSchema:    schema,
				},
			}
			walletMock.On("ListAccountsByName",
				mock.Anything, accountName,
			).Return(existing, nil).Once()

			// Act by attempting to create the conflicting account.
			props, err := w.CreateAccount(
				waddrmgr.KeyScopeBIP0086, accountName,
			)

			// Assert duplicate rejection without invoking
			// NewAccount.
			require.ErrorContains(t, err, "already exists")
			require.Nil(t, props)
		})
	}
}

// TestCreateAccountWalletError asserts that a failure from the underlying
// managed wallet is surfaced with the account name attached.
func TestCreateAccountWalletError(t *testing.T) {
	t.Parallel()

	// Arrange a mock wallet whose NewAccount call returns walletErr after
	// confirming no conflicting account name exists.
	walletErr := errors.New("wallet is locked")
	w, walletMock := newMockCreateAccountWallet(t)

	walletMock.On("ListAccountsByName", mock.Anything, "custom").
		Return(nil, nil).Once()
	newParams := base.NewAccountParams{
		Scope: waddrmgr.KeyScopeBIP0086,
		Name:  "custom",
	}
	walletMock.On("NewAccount", mock.Anything, newParams).
		Return(nil, walletErr).Once()

	// Act by calling CreateAccount for "custom".
	_, err := w.CreateAccount(waddrmgr.KeyScopeBIP0086, "custom")

	// Assert walletErr is wrapped with the requested account name.
	require.ErrorIs(t, err, walletErr)
	require.ErrorContains(t, err, "custom")
}

// TestCreateAccountSerialisesCallers asserts that concurrent CreateAccount
// calls do not overlap.
//
// The duplicate-name check and account creation run in separate database
// transactions, so CreateAccount must serialize callers to keep the same name
// from being created in two scopes concurrently.
func TestCreateAccountSerialisesCallers(t *testing.T) {
	t.Parallel()

	const callers = 8

	// Arrange a fake wallet that measures maximum concurrent callers.
	fake := &serialisingWallet{}
	w := &BtcWallet{
		wallet: fake,
		cfg:    &Config{Backend: base.DBBackendSQLite},
	}

	// Act by launching concurrent CreateAccount calls with distinct names.
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()

			_, _ = w.CreateAccount(
				waddrmgr.KeyScopeBIP0086,
				fmt.Sprintf("custom-%d", i),
			)
		}()
	}
	wg.Wait()

	// Assert that only one caller entered the check-then-create critical
	// section at a time and all accounts were created.
	require.Equal(
		t, 1, fake.maxInFlight(),
		"CreateAccount calls must not overlap",
	)
	require.Equal(t, callers, fake.created)
}

// serialisingWallet records created accounts and tracks how many callers are
// ever inside CreateAccount's check-then-create section at once.
type serialisingWallet struct {
	*base.Wallet

	mtx      sync.Mutex
	names    []string
	created  int
	inFlight int
	maxSeen  int
}

// ListAccountsByName marks the caller as in-flight, pauses long enough for any
// unsynchronised peer to overlap with it, and reports whether name exists.
func (w *serialisingWallet) ListAccountsByName(_ context.Context,
	name string) ([]base.AccountInfo, error) {

	w.enter()
	defer w.exit()

	time.Sleep(time.Millisecond)

	w.mtx.Lock()
	defer w.mtx.Unlock()

	if slices.Contains(w.names, name) {
		return []base.AccountInfo{
			{
				AccountName: name,
				KeyScope:    waddrmgr.KeyScopeBIP0086,
			},
		}, nil
	}

	return nil, nil
}

// enter records one more caller inside the section.
func (w *serialisingWallet) enter() {
	w.mtx.Lock()
	defer w.mtx.Unlock()

	w.inFlight++
	if w.inFlight > w.maxSeen {
		w.maxSeen = w.inFlight
	}
}

// exit records one fewer caller inside the section.
func (w *serialisingWallet) exit() {
	w.mtx.Lock()
	defer w.mtx.Unlock()

	w.inFlight--
}

// maxInFlight reports the greatest overlap observed.
func (w *serialisingWallet) maxInFlight() int {
	w.mtx.Lock()
	defer w.mtx.Unlock()

	return w.maxSeen
}

// NewAccount records the new account while holding the same instrumentation as
// ListAccountsByName so the test observes the full check-then-create window.
func (w *serialisingWallet) NewAccount(_ context.Context,
	params base.NewAccountParams) (*base.AccountInfo, error) {

	w.enter()
	defer w.exit()

	time.Sleep(time.Millisecond)

	w.mtx.Lock()
	defer w.mtx.Unlock()

	w.names = append(w.names, params.Name)
	w.created++

	acctNum := base.AccountNumber(w.created)

	return &base.AccountInfo{
		AccountNumber: &acctNum,
		AccountName:   params.Name,
		KeyScope:      params.Scope,
	}, nil
}
