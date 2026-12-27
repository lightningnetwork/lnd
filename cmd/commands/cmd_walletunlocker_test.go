package commands

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"github.com/urfave/cli"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// fakeClientStream implements grpc.ClientStream for tests.
type fakeClientStream struct{}

// Header returns empty metadata for the fake client stream.
func (fakeClientStream) Header() (metadata.MD, error) {
	return nil, nil
}

// Trailer returns empty metadata for the fake client stream.
func (fakeClientStream) Trailer() metadata.MD {
	return nil
}

// CloseSend is a no-op for the fake client stream.
func (fakeClientStream) CloseSend() error {
	return nil
}

// Context returns a background context for the fake client stream.
func (fakeClientStream) Context() context.Context {
	return context.Background()
}

// SendMsg is a no-op for the fake client stream.
func (fakeClientStream) SendMsg(interface{}) error {
	return nil
}

// RecvMsg is a no-op for the fake client stream.
func (fakeClientStream) RecvMsg(interface{}) error {
	return nil
}

// stateStreamSpec describes the scripted responses for a state stream.
type stateStreamSpec struct {
	states []lnrpc.WalletState
	err    error
}

// fakeStateStream implements State_SubscribeStateClient with scripted states.
type fakeStateStream struct {
	fakeClientStream
	states []lnrpc.WalletState
	err    error
	idx    int
}

// Recv returns the next scripted wallet state or the configured error.
func (f *fakeStateStream) Recv() (*lnrpc.SubscribeStateResponse, error) {
	if f.idx < len(f.states) {
		state := f.states[f.idx]
		f.idx++

		return &lnrpc.SubscribeStateResponse{
			State: state,
		}, nil
	}

	if f.err != nil {
		return nil, f.err
	}

	return nil, io.EOF
}

// fakeStateClient implements lnrpc.StateClient with scripted streams.
type fakeStateClient struct {
	streams         []stateStreamSpec
	subscribeCalls  int
	subscribeInputs []*lnrpc.SubscribeStateRequest
}

// SubscribeState returns a scripted stream for the fake state client.
func (f *fakeStateClient) SubscribeState(_ context.Context,
	in *lnrpc.SubscribeStateRequest,
	_ ...grpc.CallOption) (lnrpc.State_SubscribeStateClient, error) {

	f.subscribeCalls++
	f.subscribeInputs = append(f.subscribeInputs, in)

	if f.subscribeCalls > len(f.streams) {
		return nil, errors.New("unexpected SubscribeState call")
	}

	streamSpec := f.streams[f.subscribeCalls-1]

	return &fakeStateStream{
		states: streamSpec.states,
		err:    streamSpec.err,
	}, nil
}

// GetState is unused in tests and returns a sentinel error.
func (f *fakeStateClient) GetState(_ context.Context,
	_ *lnrpc.GetStateRequest,
	_ ...grpc.CallOption) (*lnrpc.GetStateResponse, error) {

	return nil, errors.New("not implemented")
}

// Ensure fakeStateClient satisfies the lnrpc.StateClient interface.
var _ lnrpc.StateClient = (*fakeStateClient)(nil)

// errNotImplemented is returned by fake methods that are unused in tests.
var errNotImplemented = errors.New("not implemented")

// fakeUnlockerClient implements lnrpc.WalletUnlockerClient for tests.
type fakeUnlockerClient struct {
	unlockCalls int
	lastReq     *lnrpc.UnlockWalletRequest
	unlockErr   error
}

// GenSeed is unused in tests and returns a sentinel error.
func (f *fakeUnlockerClient) GenSeed(_ context.Context, _ *lnrpc.GenSeedRequest,
	_ ...grpc.CallOption) (*lnrpc.GenSeedResponse, error) {

	return nil, errNotImplemented
}

// InitWallet is unused in tests and returns a sentinel error.
func (f *fakeUnlockerClient) InitWallet(_ context.Context,
	_ *lnrpc.InitWalletRequest,
	_ ...grpc.CallOption) (*lnrpc.InitWalletResponse, error) {

	return nil, errNotImplemented
}

// UnlockWallet records the request and returns the configured response.
func (f *fakeUnlockerClient) UnlockWallet(_ context.Context,
	in *lnrpc.UnlockWalletRequest,
	_ ...grpc.CallOption) (*lnrpc.UnlockWalletResponse, error) {

	f.unlockCalls++
	f.lastReq = in

	if f.unlockErr != nil {
		return nil, f.unlockErr
	}

	return &lnrpc.UnlockWalletResponse{}, nil
}

// ChangePassword is unused in tests and returns a sentinel error.
func (f *fakeUnlockerClient) ChangePassword(_ context.Context,
	_ *lnrpc.ChangePasswordRequest,
	_ ...grpc.CallOption) (*lnrpc.ChangePasswordResponse, error) {

	return nil, errNotImplemented
}

// Ensure fakeUnlockerClient satisfies the lnrpc.WalletUnlockerClient interface.
var _ lnrpc.WalletUnlockerClient = (*fakeUnlockerClient)(nil)

// newUnlockContext builds a cli.Context with unlock flags parsed.
func newUnlockContext(t *testing.T, args []string) *cli.Context {
	t.Helper()

	flagSet := flag.NewFlagSet("unlock", flag.ContinueOnError)
	flagSet.SetOutput(io.Discard)
	flagSet.Bool("stdin", false, "")
	flagSet.Int64("recovery_window", 0, "")
	flagSet.Bool("stateless_init", false, "")

	err := flagSet.Parse(args)
	require.NoError(t, err)

	app := cli.NewApp()

	return cli.NewContext(app, flagSet, nil)
}

// TestUnlock exercises wallet unlock command across success and error paths.
func TestUnlock(t *testing.T) {
	// Shortcut for a long name.
	const waitingToString = lnrpc.WalletState_WAITING_TO_START

	// Define table-driven cases for unlockWithDeps behavior and inputs.
	testCases := []struct {
		name                    string
		args                    []string
		stdinInput              string
		readPasswordRet         []byte
		readPasswordErr         error
		stateStreams            []stateStreamSpec
		unlockerErr             error
		expectErr               string
		expectReadPasswordCalls int
		expectUnlockCalls       int
		expectSubscribeCalls    int
		expectReq               *lnrpc.UnlockWalletRequest
	}{
		// Succeeds by waiting for locked then RPC active.
		{
			name:            "success_default",
			readPasswordRet: []byte("pw"),
			stateStreams: []stateStreamSpec{
				{
					states: []lnrpc.WalletState{
						waitingToString,
						lnrpc.WalletState_LOCKED,
					},
				},
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_RPC_ACTIVE,
					},
				},
			},
			expectReadPasswordCalls: 1,
			expectUnlockCalls:       1,
			expectSubscribeCalls:    2,
			expectReq: &lnrpc.UnlockWalletRequest{
				WalletPassword: []byte("pw"),
				RecoveryWindow: 0,
				StatelessInit:  false,
			},
		},

		// Uses stdin, stateless init, and recovery window flag.
		{
			name: "success_stdin_flag_recovery_stateless",
			args: []string{
				"--stdin", "--stateless_init",
				"--recovery_window=50",
			},
			stdinInput: "secret\n",
			stateStreams: []stateStreamSpec{
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_LOCKED,
					},
				},
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_UNLOCKED,
					},
				},
			},
			expectReadPasswordCalls: 0,
			expectUnlockCalls:       1,
			expectSubscribeCalls:    2,
			expectReq: &lnrpc.UnlockWalletRequest{
				WalletPassword: []byte("secret"),
				RecoveryWindow: 50,
				StatelessInit:  true,
			},
		},

		// A password containing a newline is read in full from stdin.
		{
			name:       "success_stdin_password_with_newline",
			args:       []string{"--stdin"},
			stdinInput: "pa\nss\n",
			stateStreams: []stateStreamSpec{
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_LOCKED,
					},
				},
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_UNLOCKED,
					},
				},
			},
			expectReadPasswordCalls: 0,
			expectUnlockCalls:       1,
			expectSubscribeCalls:    2,
			expectReq: &lnrpc.UnlockWalletRequest{
				WalletPassword: []byte("pa\nss"),
			},
		},

		// Uses positional recovery window argument.
		{
			name:            "success_arg_recovery_window",
			args:            []string{"25"},
			readPasswordRet: []byte("pw"),
			stateStreams: []stateStreamSpec{
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_LOCKED,
					},
				},
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_SERVER_ACTIVE,
					},
				},
			},
			expectReadPasswordCalls: 1,
			expectUnlockCalls:       1,
			expectSubscribeCalls:    2,
			expectReq: &lnrpc.UnlockWalletRequest{
				WalletPassword: []byte("pw"),
				RecoveryWindow: 25,
				StatelessInit:  false,
			},
		},

		// Propagates password read errors.
		{
			name:                    "read_password_error",
			readPasswordErr:         errors.New("read fail"),
			expectErr:               "read fail",
			expectReadPasswordCalls: 1,
		},

		// Fails when positional recovery window is not an int.
		{
			name:                    "bad_recovery_arg",
			args:                    []string{"not-int"},
			readPasswordRet:         []byte("pw"),
			expectErr:               "invalid syntax",
			expectReadPasswordCalls: 1,
		},

		// EOF while waiting for locked state returns a descriptive
		// error.
		{
			name:            "wait_locked_eof",
			readPasswordRet: []byte("pw"),
			stateStreams: []stateStreamSpec{
				{
					err: io.EOF,
				},
			},
			expectErr: "lnd shut down before reaching expected " +
				"wallet state",
			expectReadPasswordCalls: 1,
			expectSubscribeCalls:    1,
		},

		// Unimplemented StateService skips lock wait then succeeds.
		{
			name:            "wait_locked_unimplemented",
			readPasswordRet: []byte("pw"),
			stateStreams: []stateStreamSpec{
				{
					err: status.Error(
						codes.Unimplemented, "no state",
					),
				},
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_UNLOCKED,
					},
				},
			},
			expectReadPasswordCalls: 1,
			expectUnlockCalls:       1,
			expectSubscribeCalls:    2,
			expectReq: &lnrpc.UnlockWalletRequest{
				WalletPassword: []byte("pw"),
				RecoveryWindow: 0,
				StatelessInit:  false,
			},
		},

		// Unavailable StateService skips lock wait then succeeds.
		{
			name:            "wait_locked_unavailable",
			readPasswordRet: []byte("pw"),
			stateStreams: []stateStreamSpec{
				{
					err: status.Error(
						codes.Unavailable, "no state",
					),
				},
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_RPC_ACTIVE,
					},
				},
			},
			expectReadPasswordCalls: 1,
			expectUnlockCalls:       1,
			expectSubscribeCalls:    2,
			expectReq: &lnrpc.UnlockWalletRequest{
				WalletPassword: []byte("pw"),
				RecoveryWindow: 0,
				StatelessInit:  false,
			},
		},

		// NON_EXISTING during lock wait fails before unlock.
		{
			name:            "wait_locked_non_existing",
			readPasswordRet: []byte("pw"),
			stateStreams: []stateStreamSpec{
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_NON_EXISTING,
					},
				},
			},
			expectErr: "wallet is not initialized - please run " +
				"'lncli create'",
			expectReadPasswordCalls: 1,
			expectSubscribeCalls:    1,
		},

		// Already unlocked during lock wait fails before unlock.
		{
			name:            "wait_locked_already_unlocked",
			readPasswordRet: []byte("pw"),
			stateStreams: []stateStreamSpec{
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_UNLOCKED,
					},
				},
			},
			expectErr:               "wallet is already unlocked",
			expectReadPasswordCalls: 1,
			expectSubscribeCalls:    1,
		},

		// Unlock RPC error is returned after lock wait succeeds.
		{
			name:            "unlocker_error",
			readPasswordRet: []byte("pw"),
			stateStreams: []stateStreamSpec{
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_LOCKED,
					},
				},
			},
			unlockerErr:             errors.New("unlock failed"),
			expectErr:               "unlock failed",
			expectReadPasswordCalls: 1,
			expectUnlockCalls:       1,
			expectSubscribeCalls:    1,
			expectReq: &lnrpc.UnlockWalletRequest{
				WalletPassword: []byte("pw"),
				RecoveryWindow: 0,
				StatelessInit:  false,
			},
		},

		// EOF while waiting for unlocked state returns a descriptive
		// error.
		{
			name:            "wait_unlocked_eof",
			readPasswordRet: []byte("pw"),
			stateStreams: []stateStreamSpec{
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_LOCKED,
					},
				},
				{
					err: io.EOF,
				},
			},
			expectErr: "lnd shut down before reaching expected " +
				"wallet state",
			expectReadPasswordCalls: 1,
			expectUnlockCalls:       1,
			expectSubscribeCalls:    2,
			expectReq: &lnrpc.UnlockWalletRequest{
				WalletPassword: []byte("pw"),
				RecoveryWindow: 0,
				StatelessInit:  false,
			},
		},

		// NON_EXISTING during unlocked wait fails after unlock attempt.
		{
			name:            "wait_unlocked_non_existing",
			readPasswordRet: []byte("pw"),
			stateStreams: []stateStreamSpec{
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_LOCKED,
					},
				},
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_NON_EXISTING,
					},
				},
			},
			expectErr: "wallet is not initialized - please run " +
				"'lncli create'",
			expectReadPasswordCalls: 1,
			expectUnlockCalls:       1,
			expectSubscribeCalls:    2,
			expectReq: &lnrpc.UnlockWalletRequest{
				WalletPassword: []byte("pw"),
				RecoveryWindow: 0,
				StatelessInit:  false,
			},
		},

		// Unimplemented StateService skips unlock wait.
		{
			name:            "wait_unlocked_unimplemented",
			readPasswordRet: []byte("pw"),
			stateStreams: []stateStreamSpec{
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_LOCKED,
					},
				},
				{
					err: status.Error(
						codes.Unimplemented, "no state",
					),
				},
			},
			expectReadPasswordCalls: 1,
			expectUnlockCalls:       1,
			expectSubscribeCalls:    2,
			expectReq: &lnrpc.UnlockWalletRequest{
				WalletPassword: []byte("pw"),
				RecoveryWindow: 0,
				StatelessInit:  false,
			},
		},

		// Unavailable StateService skips unlock wait.
		{
			name:            "wait_unlocked_unavailable",
			readPasswordRet: []byte("pw"),
			stateStreams: []stateStreamSpec{
				{
					states: []lnrpc.WalletState{
						lnrpc.WalletState_LOCKED,
					},
				},
				{
					err: status.Error(
						codes.Unavailable, "no state",
					),
				},
			},
			expectReadPasswordCalls: 1,
			expectUnlockCalls:       1,
			expectSubscribeCalls:    2,
			expectReq: &lnrpc.UnlockWalletRequest{
				WalletPassword: []byte("pw"),
				RecoveryWindow: 0,
				StatelessInit:  false,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Build the CLI context with unlock flags and args.
			ctx := newUnlockContext(t, tc.args)

			// Create fake clients with scripted responses.
			unlocker := &fakeUnlockerClient{
				unlockErr: tc.unlockerErr,
			}
			stateClient := &fakeStateClient{
				streams: tc.stateStreams,
			}

			// Track cleanup for the unlocker client.
			unlockerCleaned := false
			getUnlockerClient := func(
				*cli.Context) (lnrpc.WalletUnlockerClient,
				func()) {

				return unlocker, func() {
					unlockerCleaned = true
				}
			}

			// Track cleanup for the state client.
			stateCleaned := false
			getStateClient := func(*cli.Context) (lnrpc.StateClient,
				func()) {

				return stateClient, func() {
					stateCleaned = true
				}
			}

			// Capture password prompt and inject return values.
			readPrompt := ""
			readCalls := 0
			readPasswordFn := func(prompt string) ([]byte, error) {
				readPrompt = prompt
				readCalls++

				return tc.readPasswordRet, tc.readPasswordErr
			}

			// Provide a deterministic context without signal
			// handling.
			contextCalls := 0
			getContextFn := func() context.Context {
				contextCalls++

				return t.Context()
			}

			// Provide stdin input via injected reader.
			stdin := strings.NewReader(tc.stdinInput)

			// Execute unlockWithDeps with injected dependencies.
			err := unlockWithDeps(
				ctx, readPasswordFn, getUnlockerClient,
				getStateClient, getContextFn, stdin,
			)

			// Assert error behavior.
			if tc.expectErr != "" {
				require.ErrorContains(t, err, tc.expectErr)
			} else {
				require.NoError(t, err)
			}

			// Verify password prompt usage.
			require.Equal(t, tc.expectReadPasswordCalls, readCalls)
			if readCalls > 0 {
				require.Equal(
					t, "Input wallet password: ",
					readPrompt,
				)
			}

			// Verify client usage and cleanup behavior.
			require.Equal(
				t, tc.expectUnlockCalls, unlocker.unlockCalls,
			)
			require.Equal(
				t, tc.expectSubscribeCalls,
				stateClient.subscribeCalls,
			)
			require.True(t, unlockerCleaned)
			require.True(t, stateCleaned)
			require.Equal(t, 1, contextCalls)

			// Verify the unlock request fields when applicable.
			if tc.expectReq != nil {
				require.NotNil(t, unlocker.lastReq)
				require.Equal(t, tc.expectReq.WalletPassword,
					unlocker.lastReq.WalletPassword)
				require.Equal(t, tc.expectReq.RecoveryWindow,
					unlocker.lastReq.RecoveryWindow)
				require.Equal(t, tc.expectReq.StatelessInit,
					unlocker.lastReq.StatelessInit)
			} else {
				require.Nil(t, unlocker.lastReq)
			}

			// Verify SubscribeState requests were well-formed.
			require.Len(
				t, stateClient.subscribeInputs,
				stateClient.subscribeCalls,
			)
			for _, req := range stateClient.subscribeInputs {
				require.NotNil(t, req)
				require.Equal(
					t, &lnrpc.SubscribeStateRequest{}, req,
				)
			}
		})
	}
}

// mockWalletUnlockerClient mocks lnrpc.WalletUnlockerClient using testify's
// mock.Mock so createwatchonly handoff tests can assert exact InitWallet
// requests.
type mockWalletUnlockerClient struct {
	lnrpc.WalletUnlockerClient
	mock.Mock
}

// InitWallet records an InitWallet RPC call and returns the mocked response.
func (m *mockWalletUnlockerClient) InitWallet(ctx context.Context,
	in *lnrpc.InitWalletRequest,
	opts ...grpc.CallOption) (*lnrpc.InitWalletResponse, error) {

	args := m.Called(ctx, in)
	resp, _ := args.Get(0).(*lnrpc.InitWalletResponse)

	return resp, args.Error(1)
}

// newCreateWatchOnlyContext builds a cli.Context with createwatchonly flags
// and positional arguments parsed.
func newCreateWatchOnlyContext(t *testing.T, args []string) *cli.Context {
	t.Helper()

	flagSet := flag.NewFlagSet("createwatchonly", flag.ContinueOnError)
	flagSet.SetOutput(io.Discard)
	flagSet.Bool(statelessInitFlag.Name, false, "")
	flagSet.String(saveToFlag.Name, "", "")
	flagSet.String(macRootKeyFlag.Name, "", "")

	err := flagSet.Parse(args)
	require.NoError(t, err)

	return cli.NewContext(cli.NewApp(), flagSet, nil)
}

// TestUnmarshalWatchOnlyAccountsSuccess verifies that watch-only account
// exports decode cleanly both when an export includes the birthday alongside
// unknown future fields and when an older export omits the birthday field.
func TestUnmarshalWatchOnlyAccountsSuccess(t *testing.T) {
	t.Parallel()

	const sampleXpub = "tpubDDWAWrSLRSFrG1KdqXMQQyTKYGSKLKaY7gxpvK7RdV3e3" +
		"DkhvuW2GgsFvsPN4RGmuoYtUgZ1LHZE8oftz7T4mzc1BxGt5rt8zJcVQiKTPPV"

	newExportJSON := `{"accounts":[{"name":"default",` +
		`"address_type":"WITNESS_PUBKEY_HASH",` +
		`"extended_public_key":"` + sampleXpub + `",` +
		`"derivation_path":"m/84'/0'/0'",` +
		`"future_account_field":"ignored"}],` +
		`"master_key_birthday_timestamp":"1719792000",` +
		`"future_top_level_field":true}`

	oldExportJSON := `{"accounts":[{"name":"default",` +
		`"address_type":"WITNESS_PUBKEY_HASH",` +
		`"extended_public_key":"` + sampleXpub + `",` +
		`"derivation_path":"m/84'/0'/0'"}]}`

	testCases := []struct {
		name             string
		rawJSON          string
		expectedBirthday uint64
		expectedName     string
	}{
		{
			// A newer export carrying master_key_birthday_timestamp
			// plus an unknown future field must succeed with
			// DiscardUnknown enabled and preserve both the account
			// entry and the birthday timestamp.
			name:             "populated birthday with extra field",
			rawJSON:          newExportJSON,
			expectedBirthday: 1719792000,
			expectedName:     "default",
		},
		{
			// An older export produced before this change omits
			// master_key_birthday_timestamp and must leave the
			// birthday at zero to preserve the unknown fallback.
			name:             "old export omitting birthday",
			rawJSON:          oldExportJSON,
			expectedBirthday: 0,
			expectedName:     "default",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(tt *testing.T) {
			tt.Parallel()

			// Arrange: Convert the JSON fixture string into raw
			// bytes matching what os.ReadFile returns for an
			// accounts export file.
			jsonBytes := []byte(tc.rawJSON)

			// Act: Decode the watch-only accounts payload using
			// unmarshalWatchOnlyAccounts.
			resp, err := unmarshalWatchOnlyAccounts(jsonBytes)

			// Assert: Confirm decoding succeeded and preserved the
			// expected account entry and master key birthday.
			require.NoError(tt, err)
			require.Len(tt, resp.Accounts, 1)
			require.Equal(
				tt, tc.expectedName, resp.Accounts[0].Name,
			)
			require.Equal(
				tt, tc.expectedBirthday,
				resp.MasterKeyBirthdayTimestamp,
			)
		})
	}
}

// TestUnmarshalWatchOnlyAccountsError verifies that enabling DiscardUnknown
// does not weaken rejection of malformed JSON or empty account lists.
func TestUnmarshalWatchOnlyAccountsError(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name      string
		rawJSON   string
		expectErr string
	}{
		{
			name:      "malformed json",
			rawJSON:   `{"accounts": [}`,
			expectErr: "error parsing JSON",
		},
		{
			name: "empty account list",
			rawJSON: `{"accounts":[],` +
				`"master_key_birthday_timestamp":"1719792000"}`,
			expectErr: "cannot import empty account list",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(tt *testing.T) {
			tt.Parallel()

			// Arrange: Prepare invalid or empty JSON bytes to feed
			// into the watch-only accounts decoder.
			jsonBytes := []byte(tc.rawJSON)

			// Act: Attempt to unmarshal the invalid watch-only
			// accounts JSON payload.
			resp, err := unmarshalWatchOnlyAccounts(jsonBytes)

			// Assert: Confirm a nil response and the expected
			// validation error are returned.
			require.Nil(tt, resp)
			require.ErrorContains(tt, err, tc.expectErr)
		})
	}
}

// TestAskBirthdayTimestampSuccess verifies default acceptance, prompt hint
// formatting, explicit operator overrides (including zero), and invalid input
// retry behavior in askBirthdayTimestamp.
func TestAskBirthdayTimestampSuccess(t *testing.T) {
	t.Parallel()

	const (
		defaultBirthday uint64 = 1719792000
		defaultHint            = "(default 1719792000, " +
			"which is 2024-07-01T00:00:00Z):"
	)

	testCases := []struct {
		name           string
		defaultTS      uint64
		input          string
		expectedTS     uint64
		expectedOutput string
	}{
		{
			// Pressing Enter with no default (old export or xprv)
			// must return zero and show bare 0 without a 1970 date.
			name:           "zero default accepted on empty input",
			defaultTS:      0,
			input:          "\n",
			expectedTS:     0,
			expectedOutput: "(default 0):",
		},
		{
			// Entering a numeric timestamp must override the
			// file-provided default.
			name:           "explicit timestamp overrides default",
			defaultTS:      defaultBirthday,
			input:          "1700000000\n",
			expectedTS:     1700000000,
			expectedOutput: defaultHint,
		},
		{
			// Entering explicit 0 must override a non-zero default
			// so an operator can force the unknown fallback.
			name:           "explicit zero overrides default",
			defaultTS:      defaultBirthday,
			input:          "0\n",
			expectedTS:     0,
			expectedOutput: defaultHint,
		},
		{
			// Non-numeric input must print a parse error and
			// re-prompt using the same buffered reader until a
			// valid timestamp is entered.
			name:           "invalid input retries until valid",
			defaultTS:      defaultBirthday,
			input:          "not-a-timestamp\n1700000000\n",
			expectedTS:     1700000000,
			expectedOutput: "Unable to parse birthday timestamp",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(tt *testing.T) {
			tt.Parallel()

			// Arrange: Create an in-memory buffered reader with the
			// scripted user response and a buffer to capture prompt
			// output.
			reader := bufio.NewReader(strings.NewReader(tc.input))
			var out bytes.Buffer

			// Act: Prompt for the wallet birthday with the case's
			// default timestamp.
			got, err := askBirthdayTimestamp(
				tc.defaultTS, reader, &out,
			)

			// Assert: Confirm the returned timestamp matches the
			// expected value and the prompt output contains the
			// expected hint or error feedback.
			require.NoError(tt, err)
			require.Equal(tt, tc.expectedTS, got)
			require.Contains(tt, out.String(), tc.expectedOutput)
		})
	}
}

// TestAskBirthdayTimestampError verifies that askBirthdayTimestamp propagates
// input stream read errors such as io.EOF instead of looping forever.
func TestAskBirthdayTimestampError(t *testing.T) {
	t.Parallel()

	// Arrange: Provide an empty reader that immediately returns io.EOF and
	// a buffer to discard prompt output.
	reader := bufio.NewReader(strings.NewReader(""))
	var out bytes.Buffer

	// Act: Call askBirthdayTimestamp against the EOF reader.
	got, err := askBirthdayTimestamp(1719792000, reader, &out)

	// Assert: Confirm io.EOF is returned with a zero timestamp.
	require.ErrorIs(t, err, io.EOF)
	require.Zero(t, got)
}

// TestCreateWatchOnlyBirthdayHandoff verifies the full CLI handoff from a
// ProtoJSON-marshaled ListAccountsResponse export file through default birthday
// acceptance in createWatchOnlyWithDeps to InitWalletRequest.WatchOnly.
func TestCreateWatchOnlyBirthdayHandoff(t *testing.T) {
	t.Parallel()

	// Arrange: Marshal a realistic ListAccountsResponse using lnrpc's
	// ProtoJSONMarshalOpts (the exact format emitted by lncli wallet
	// accounts list) and write it to a temporary accounts file.
	const expectedBirthday uint64 = 1719792000
	expectedFingerprint := []byte{0xde, 0xad, 0xbe, 0xef}
	const sampleXpub = "tpubDDWAWrSLRSFrG1KdqXMQQyTKYGSKLKaY7gxpvK7RdV3e3" +
		"DkhvuW2GgsFvsPN4RGmuoYtUgZ1LHZE8oftz7T4mzc1BxGt5rt8zJcVQiKTPPV"

	p2wkhAddrType := walletrpc.AddressType_WITNESS_PUBKEY_HASH
	exportResp := &walletrpc.ListAccountsResponse{
		Accounts: []*walletrpc.Account{
			{
				Name:                 "default",
				AddressType:          p2wkhAddrType,
				ExtendedPublicKey:    sampleXpub,
				MasterKeyFingerprint: expectedFingerprint,
				DerivationPath:       "m/84'/0'/0'",
			},
		},
		MasterKeyBirthdayTimestamp: expectedBirthday,
	}
	jsonBytes, err := lnrpc.ProtoJSONMarshalOpts.Marshal(exportResp)
	require.NoError(t, err)

	accountsPath := filepath.Join(t.TempDir(), "accounts-signer.json")
	err = os.WriteFile(accountsPath, jsonBytes, 0600)
	require.NoError(t, err)

	cliCtx := newCreateWatchOnlyContext(t, []string{accountsPath})
	expectedPassword := []byte("testpassword")

	unlockerMock := &mockWalletUnlockerClient{}
	defer unlockerMock.AssertExpectations(t)

	unlockerMock.On(
		"InitWallet", mock.Anything,
		mock.MatchedBy(func(req *lnrpc.InitWalletRequest) bool {
			return bytes.Equal(
				req.WalletPassword, expectedPassword,
			) &&
				req.RecoveryWindow == defaultRecoveryWindow &&
				req.WatchOnly != nil &&
				req.WatchOnly.MasterKeyBirthdayTimestamp ==
					expectedBirthday &&
				bytes.Equal(
					req.WatchOnly.MasterKeyFingerprint,
					expectedFingerprint,
				) &&
				len(req.WatchOnly.Accounts) == 1 &&
				req.WatchOnly.Accounts[0].Xpub == sampleXpub
		}),
	).Return(&lnrpc.InitWalletResponse{}, nil).Once()

	cleanedUp := false
	getClientFn := func(*cli.Context) (lnrpc.WalletUnlockerClient, func()) {
		return unlockerMock, func() {
			cleanedUp = true
		}
	}
	capturePasswordFn := func(string, bool,
		func([]byte) error) ([]byte, error) {

		return expectedPassword, nil
	}

	// Script two empty lines to accept both the exported birthday default
	// and the default recovery window.
	stdin := strings.NewReader("\n\n")
	var stdout bytes.Buffer

	// Act: Run createWatchOnlyWithDeps against the marshaled accounts file.
	err = createWatchOnlyWithDeps(
		t.Context(), cliCtx, capturePasswordFn, getClientFn, stdin,
		&stdout,
	)

	// Assert: Confirm InitWallet succeeded with the exported birthday, the
	// client cleanup callback ran, and the RFC3339 birthday hint was shown.
	require.NoError(t, err)
	require.True(t, cleanedUp)
	require.Contains(
		t, stdout.String(),
		"(default 1719792000, which is 2024-07-01T00:00:00Z):",
	)
}
