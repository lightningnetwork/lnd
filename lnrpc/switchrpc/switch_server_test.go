//go:build switchrpc
// +build switchrpc

package switchrpc

import (
	"bytes"
	"context"
	"errors"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/htlcswitch"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/routing"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// strictAttemptStoreMock asserts expected AttemptStore mutations via testify
// mock expectations.
type strictAttemptStoreMock struct {
	mock.Mock
	htlcswitch.AttemptStore
}

var _ htlcswitch.AttemptStore = (*strictAttemptStoreMock)(nil)

// InitAttempt delegates attempt initialization to mock.Mock so tests can verify
// exact call expectations.
func (m *strictAttemptStoreMock) InitAttempt(attemptID uint64) error {
	args := m.Called(attemptID)

	return args.Error(0)
}

// FailPendingAttempt delegates pending-attempt rollback to mock.Mock so tests
// can verify pre-initialization failures never mutate the store.
func (m *strictAttemptStoreMock) FailPendingAttempt(attemptID uint64,
	reason *htlcswitch.LinkError) error {

	args := m.Called(attemptID, reason)

	return args.Error(0)
}

// HasAttempt delegates attempt existence checks to mock.Mock.
func (m *strictAttemptStoreMock) HasAttempt(attemptID uint64) (bool, error) {
	args := m.Called(attemptID)

	return args.Bool(0), args.Error(1)
}

// strictHtlcDispatcherMock asserts exact arguments on PaymentAttemptDispatcher
// calls.
type strictHtlcDispatcherMock struct {
	mock.Mock
	routing.PaymentAttemptDispatcher
}

var _ routing.PaymentAttemptDispatcher = (*strictHtlcDispatcherMock)(nil)

// SendHTLC delegates HTLC dispatch to mock.Mock so tests can verify whether
// an HTLC was dispatched.
func (m *strictHtlcDispatcherMock) SendHTLC(firstHop lnwire.ShortChannelID,
	attemptID uint64, htlcAdd *lnwire.UpdateAddHTLC) error {

	args := m.Called(firstHop, attemptID, htlcAdd)

	return args.Error(0)
}

// mockChannelInfoAccessor asserts expected ChannelInfoAccessor lookups via
// testify mock expectations.
type mockChannelInfoAccessor struct {
	mock.Mock
}

var _ ChannelInfoAccessor = (*mockChannelInfoAccessor)(nil)

// GetLinksByPubkey delegates link lookups to mock.Mock so tests can verify the
// queried peer key and return configured links or errors.
func (m *mockChannelInfoAccessor) GetLinksByPubkey(
	pubKey [33]byte) ([]htlcswitch.ChannelInfoProvider, error) {

	args := m.Called(pubKey)
	links, _ := args.Get(0).([]htlcswitch.ChannelInfoProvider)

	return links, args.Error(1)
}

// TestSendOnion is a unit test that rigorously verifies the behavior of the
// SendOnion RPC handler in isolation. It ensures that the server correctly
// implements its side of the RPC contract by sending the correct signals back
// to the client under various conditions. The test guarantees:
//  1. Correct translation of internal htlcswitch errors (e.g., ErrDuplicateAdd)
//     into the specific error codes defined in the protobuf contract.
//  2. Robust validation of incoming requests, ensuring malformed requests are
//     rejected with the appropriate gRPC status code.
//  3. Correct propagation of success signals when the underlying dispatcher
//     succeeds.
func TestSendOnion(t *testing.T) {
	t.Parallel()

	// Create a valid request that can be used as a template for tests.
	makeValidRequest := func() *SendOnionRequest {
		return &SendOnionRequest{
			OnionBlob:      make([]byte, lnwire.OnionPacketSize),
			PaymentHash:    make([]byte, 32),
			AttemptId:      1,
			Amount:         1000,
			FirstHopChanId: 12345,
		}
	}

	//nolint:ll
	testCases := []struct {
		name string

		// setup is a function that modifies the server or request for a
		// specific test case.
		setup func(*testing.T, *Server, *SendOnionRequest)

		// expectedErrCode is the gRPC error code we expect from the
		// call.
		expectedErrCode codes.Code

		// checkFailureDetails is a function that asserts the contents
		// of the SendOnionFailureDetails message.
		checkFailureDetails func(*testing.T, *SendOnionFailureDetails)
	}{
		{
			name: "valid request",
			setup: func(t *testing.T, s *Server,
				req *SendOnionRequest) {

				// Mock a successful dispatch.
				payer, ok := s.cfg.HtlcDispatcher.(*mockPayer)
				require.True(t, ok)
				payer.sendErr = nil
			},
			expectedErrCode: codes.OK,
		},
		{
			name: "missing onion blob",
			setup: func(t *testing.T, s *Server,
				req *SendOnionRequest) {

				req.OnionBlob = nil
			},
			expectedErrCode: codes.InvalidArgument,
		},
		{
			name: "invalid onion blob size",
			setup: func(t *testing.T, s *Server,
				req *SendOnionRequest) {

				req.OnionBlob = make([]byte, 1)
			},
			expectedErrCode: codes.InvalidArgument,
		},
		{
			name: "missing payment hash",
			setup: func(t *testing.T, s *Server,
				req *SendOnionRequest) {

				req.PaymentHash = nil
			},
			expectedErrCode: codes.InvalidArgument,
		},
		{
			name: "dispatcher internal error",
			setup: func(t *testing.T, s *Server,
				req *SendOnionRequest) {

				// Mock a generic error from the dispatcher.
				payer, ok := s.cfg.HtlcDispatcher.(*mockPayer)
				require.True(t, ok)
				payer.sendErr = errors.New("internal error")
			},
			expectedErrCode: codes.Unavailable,
			checkFailureDetails: func(t *testing.T,
				details *SendOnionFailureDetails) {

				require.Contains(t, details.ErrorMessage,
					"internal error")
			},
		},
		{
			// The ErrPaymentIDAlreadyExists error is the means by
			// which an rpc client is safe to retry the SendOnion
			// RPC until an explicit acknowledgement of HTLC
			// dispatch can be received from the server. The
			// acknowledgement is expected to be signalled by a
			// AlreadyExists grpc status code.
			name: "duplicate attempt initialization",
			setup: func(t *testing.T, s *Server,
				req *SendOnionRequest) {

				// Mock a duplicate error from the attempt
				// store.
				store, ok := s.cfg.AttemptStore.(*mockAttemptStore)
				require.True(t, ok)
				store.initErr = htlcswitch.ErrPaymentIDAlreadyExists
			},
			expectedErrCode: codes.AlreadyExists,
		},
		{
			// ErrDuplicateAdd from the switch/dispatcher is a
			// last line of defense against duplicate htlc attempts.
			// Under normal operation, InitAttempt catches
			// duplicates first and we never reach SendHTLC. This
			// path could be reached if the InitAttempt record were
			// removed (e.g., via a future DeleteAttempts RPC) while
			// the circuit is still registered.
			name: "dispatcher duplicate htlc error",
			setup: func(t *testing.T, s *Server,
				req *SendOnionRequest) {

				payer, ok := s.cfg.HtlcDispatcher.(*mockPayer)
				require.True(t, ok)
				payer.sendErr = htlcswitch.ErrDuplicateAdd
			},
			expectedErrCode: codes.AlreadyExists,
		},
		{
			name: "ambiguous attempt init error",
			setup: func(t *testing.T, s *Server,
				req *SendOnionRequest) {

				store, ok := s.cfg.AttemptStore.(*mockAttemptStore)
				require.True(t, ok)
				store.initErr = htlcswitch.ErrAmbiguousAttemptInit
			},
			expectedErrCode: codes.Unavailable,
			checkFailureDetails: func(t *testing.T,
				details *SendOnionFailureDetails) {

				indefinite := details.GetIndefiniteFailure()
				require.NotNil(t, indefinite)
				require.Equal(t,
					IndefiniteFailureCode_HTLC_INIT_FAILED,
					indefinite.Reason,
				)
			},
		},
		{
			name: "attempt init returns generic internal error",
			setup: func(t *testing.T, s *Server,
				req *SendOnionRequest) {

				// Mock a generic, unexpected error from
				// InitAttempt to test the defensive fallback
				// error path.
				store, ok := s.cfg.AttemptStore.(*mockAttemptStore)
				require.True(t, ok)
				store.initErr = errors.New("unexpected DB error")
			},
			expectedErrCode: codes.Unavailable,
			checkFailureDetails: func(t *testing.T,
				details *SendOnionFailureDetails) {

				indefinite := details.GetIndefiniteFailure()
				require.NotNil(t, indefinite)
				require.Equal(t,
					IndefiniteFailureCode_REASON_UNKNOWN,
					indefinite.Reason,
				)
			},
		},
		{
			name: "clear text error",
			setup: func(t *testing.T, s *Server,
				req *SendOnionRequest) {

				wireMsg := lnwire.NewTemporaryChannelFailure(nil)
				linkErr := htlcswitch.NewDetailedLinkError(
					wireMsg,
					htlcswitch.OutgoingFailureInsufficientBalance,
				)

				payer, ok := s.cfg.HtlcDispatcher.(*mockPayer)
				require.True(t, ok)
				payer.sendErr = linkErr
			},
			expectedErrCode: codes.FailedPrecondition,
			checkFailureDetails: func(t *testing.T,
				details *SendOnionFailureDetails) {

				definite := details.GetDefiniteFailure()
				require.NotNil(t, definite)

				failure := definite.GetLocalFailure()
				require.NotNil(t, failure)

				_, err := UnmarshallFailureMessage(
					failure.WireMessage,
				)
				require.NoError(t, err)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Create a new server for each test case to ensure
			// isolation. The outer mockAttemptStore supplies each
			// case's init and failure behavior, while the embedded
			// strictAttemptStoreMock verifies one HasAttempt lookup
			// for the request ID after case setup.
			lookupStore := &strictAttemptStoreMock{}
			server, _, err := New(&Config{
				HtlcDispatcher: &mockPayer{},
				AttemptStore: &mockAttemptStore{
					AttemptStore: lookupStore,
				},
			})
			require.NoError(t, err)

			req := makeValidRequest()

			// Apply the test-specific setup.
			if tc.setup != nil {
				tc.setup(t, server, req)
			}

			// Arrange: expect SendOnion to check HasAttempt once
			// for the request's attempt ID before running
			// validation or dispatch.
			lookupStore.On("HasAttempt", req.AttemptId).Return(
				false, nil,
			).Once()
			t.Cleanup(func() { lookupStore.AssertExpectations(t) })

			// Act: invoke SendOnion with the configured request so
			// it performs the existence lookup before request
			// validation, attempt initialization, and HTLC
			// dispatch.
			resp, err := server.SendOnion(t.Context(), req)

			// If we expected OK, assert a nil error and non-nil
			// response.
			if tc.expectedErrCode == codes.OK {
				require.NoError(t, err)
				require.NotNil(t, resp)
				return
			}

			// Otherwise, we expect a gRPC status error.
			require.Error(t, err)

			// If we don't need to check details, we're done.
			if tc.checkFailureDetails == nil {
				s, ok := status.FromError(err)
				require.True(t, ok)
				require.Equal(t, tc.expectedErrCode, s.Code())

				return
			}

			// Otherwise confirm the failure details are as
			// expected.
			details := requireSendOnionFailureDetails(
				t, err, tc.expectedErrCode,
			)
			tc.checkFailureDetails(t, details)
		})
	}
}

// requireSendOnionFailureDetails is a test helper that asserts a SendOnion call
// failed with a specific gRPC status code and extracts the embedded
// SendOnionFailureDetails message.
func requireSendOnionFailureDetails(t *testing.T, err error,
	expectedRPCCode codes.Code) *SendOnionFailureDetails {

	s, ok := status.FromError(err)
	require.True(t, ok, "expected gRPC status error")
	require.Equal(t, expectedRPCCode, s.Code(),
		"unexpected gRPC status code")

	details := s.Details()
	require.Len(t, details, 1, "expected one failure detail")

	failureDetails, ok := details[0].(*SendOnionFailureDetails)
	require.True(t, ok, "expected SendOnionFailureDetails")

	return failureDetails
}

// TestTrackOnion is a unit test that rigorously verifies the behavior of the
// TrackOnion RPC handler in isolation.
func TestTrackOnion(t *testing.T) {
	t.Parallel()

	preimage := lntypes.Preimage{1, 2, 3}
	preimageBytes := preimage[:]

	// Create a valid request that can be used as a template for tests.
	makeValidRequest := func() *TrackOnionRequest {
		return &TrackOnionRequest{
			PaymentHash: make([]byte, 32),
			AttemptId:   1,
		}
	}

	//nolint:ll
	testCases := []struct {
		name string

		// setup is a function that modifies the server or request for a
		// specific test case.
		setup func(*testing.T, *mockPayer, *TrackOnionRequest)

		// getCtx is a function that returns the context to use for the
		// RPC call.
		getCtx func() context.Context

		// expectedErrCode is the gRPC error code we expect from the
		// call.
		expectedErrCode codes.Code

		// checkResponse is a function that asserts the response from the
		// RPC call.
		checkResponse func(*testing.T, *TrackOnionResponse)
	}{
		{
			name: "payment success",
			setup: func(t *testing.T, m *mockPayer,
				req *TrackOnionRequest) {

				m.getResultResult = &htlcswitch.PaymentResult{
					Preimage: preimage,
				}
			},
			getCtx: t.Context,
			checkResponse: func(t *testing.T, resp *TrackOnionResponse) {
				require.Equal(t, preimageBytes, resp.GetPreimage())
			},
		},
		{
			name: "payment failed with generic internal error",
			setup: func(t *testing.T, m *mockPayer,
				req *TrackOnionRequest) {

				m.getResultResult = &htlcswitch.PaymentResult{
					Error: errors.New("test error"),
				}
			},
			getCtx: t.Context,
			checkResponse: func(t *testing.T, resp *TrackOnionResponse) {
				details := resp.GetFailureDetails()
				require.NotNil(t, details)
				require.NotNil(t, details.GetSwitchError())
				require.Contains(t, details.ErrorMessage, "test error")
			},
		},
		{
			name: "payment failed with clear text error",
			setup: func(t *testing.T, m *mockPayer,
				req *TrackOnionRequest) {

				wireMsg := lnwire.NewTemporaryChannelFailure(nil)
				linkErr := htlcswitch.NewLinkError(wireMsg)
				m.getResultResult = &htlcswitch.PaymentResult{
					Error: linkErr,
				}
			},
			getCtx: t.Context,
			checkResponse: func(t *testing.T, resp *TrackOnionResponse) {
				details := resp.GetFailureDetails()
				require.NotNil(t, details)
				require.NotNil(t, details.GetLocalFailure())
				require.Empty(t, details.GetForwardingFailure())
			},
		},
		{
			name: "payment failed with forwarding error",
			setup: func(t *testing.T, m *mockPayer,
				req *TrackOnionRequest) {

				wireMsg := lnwire.NewTemporaryChannelFailure(nil)
				fwdErr := htlcswitch.NewForwardingError(wireMsg, 1)
				m.getResultResult = &htlcswitch.PaymentResult{
					Error: fwdErr,
				}
			},
			getCtx: t.Context,
			checkResponse: func(t *testing.T, resp *TrackOnionResponse) {
				details := resp.GetFailureDetails()
				require.NotNil(t, details)
				require.NotNil(t, details.GetForwardingFailure())
				require.Empty(t, details.GetLocalFailure())
				require.Equal(t, uint32(1),
					details.GetForwardingFailure().FailureSourceIndex)
			},
		},
		{
			name: "payment failed with unknown forwarding error",
			setup: func(t *testing.T, m *mockPayer,
				req *TrackOnionRequest) {

				// NewUnknownForwardingError has a nil wire
				// message. Without the nil guard in
				// marshallFailureDetails this would panic.
				fwdErr := htlcswitch.NewUnknownForwardingError(2)
				m.getResultResult = &htlcswitch.PaymentResult{
					Error: fwdErr,
				}
			},
			getCtx: t.Context,
			checkResponse: func(t *testing.T, resp *TrackOnionResponse) {
				details := resp.GetFailureDetails()
				require.NotNil(t, details)
				require.NotNil(t, details.GetForwardingFailure())
				require.Equal(t, uint32(2),
					details.GetForwardingFailure().FailureSourceIndex)
				require.Empty(t,
					details.GetForwardingFailure().WireMessage)
			},
		},
		{
			name: "payment not found",
			setup: func(t *testing.T, m *mockPayer,
				req *TrackOnionRequest) {

				m.getResultErr = htlcswitch.ErrPaymentIDNotFound
			},
			getCtx:          t.Context,
			expectedErrCode: codes.NotFound,
		},
		{
			name: "invalid payment hash",
			setup: func(t *testing.T, m *mockPayer,
				req *TrackOnionRequest) {

				req.PaymentHash = []byte{1, 2, 3}
			},
			getCtx:          t.Context,
			expectedErrCode: codes.InvalidArgument,
		},
		{
			name:  "context canceled",
			setup: nil, // No setup needed, mock will block.
			getCtx: func() context.Context {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx
			},
			expectedErrCode: codes.Canceled,
		},
		{
			name: "invalid decryptor args",
			setup: func(t *testing.T, m *mockPayer,
				req *TrackOnionRequest) {

				// Provide an invalid session key and a valid
				// hop public key to trigger an error in
				// buildErrorDecryptor.
				req.SessionKey = []byte{1, 2, 3}
				req.HopPubkeys = [][]byte{{
					2, 153, 44, 150, 184, 220, 236, 177, 70, 240, 51,
					88, 154, 232, 72, 158, 23, 39, 58, 18, 201, 79, 200, 164, 48,
					103, 208, 148, 27, 216, 153, 206, 77,
				}}
			},
			getCtx:          t.Context,
			expectedErrCode: codes.InvalidArgument,
		},
		{
			name: "encrypted error",
			setup: func(t *testing.T, m *mockPayer,
				req *TrackOnionRequest) {

				m.getResultResult = &htlcswitch.PaymentResult{
					EncryptedError: []byte("encrypted error"),
				}
			},
			getCtx: t.Context,
			checkResponse: func(t *testing.T, resp *TrackOnionResponse) {
				details := resp.GetFailureDetails()
				require.NotNil(t, details)
				require.Equal(t, []byte("encrypted error"),
					details.GetEncryptedErrorData())
			},
		},
		{
			name: "switch exiting",
			setup: func(t *testing.T, m *mockPayer,
				req *TrackOnionRequest) {

				// To simulate the switch exiting, we'll
				// provide a result channel that is already
				// closed.
				closedChan := make(chan *htlcswitch.PaymentResult)
				close(closedChan)
				m.resultChan = closedChan
			},
			getCtx:          t.Context,
			expectedErrCode: codes.Unavailable,
		},
		{
			name: "ambiguous result",
			setup: func(t *testing.T, m *mockPayer,
				req *TrackOnionRequest) {

				m.getResultResult = &htlcswitch.PaymentResult{
					// A result with no error and a zero-value
					// preimage.
					Error:    nil,
					Preimage: lntypes.Preimage{},
				}
			},
			getCtx:          t.Context,
			expectedErrCode: codes.Internal,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mockPayer := &mockPayer{}

			// Create a new server for each test case to ensure
			// isolation.
			server, _, err := New(&Config{
				HtlcDispatcher: mockPayer,
			})
			require.NoError(t, err)

			req := makeValidRequest()

			// Apply the test-specific setup.
			if tc.setup != nil {
				tc.setup(t, mockPayer, req)
			}

			resp, err := server.TrackOnion(tc.getCtx(), req)

			// Check for gRPC level errors.
			if tc.expectedErrCode != codes.OK {
				require.Error(t, err)
				s, ok := status.FromError(err)
				require.True(t, ok)
				require.Equal(t, tc.expectedErrCode, s.Code())

				return
			}

			// If no gRPC error was expected, check the response.
			require.NoError(t, err)
			tc.checkResponse(t, resp)
		})
	}
}

// TestBuildOnion is a unit test that verifies the behavior of the BuildOnion
// RPC handler, ensuring that it correctly validates inputs, handles dependency
// failures, and constructs a valid response upon success.
func TestBuildOnion(t *testing.T) {
	t.Parallel()

	// Create a valid session key for the "provided key" test case.
	validSessionKeyBytes := []byte{
		1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16,
		17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30, 31, 32,
	}

	// Create a mock route to be returned by the processor.
	// We need to generate some mock public keys for the hops.
	privKey1, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pubKey1 := privKey1.PubKey()

	privKey2, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pubKey2 := privKey2.PubKey()

	// The mock route needs to have realistic values for amounts,
	// timelocks, and channel IDs, otherwise sphinx packet construction
	// will fail.
	paymentAmt := lnwire.MilliSatoshi(10000)
	finalCltv := uint32(40)

	mockRoute := &route.Route{
		TotalAmount: paymentAmt,
		Hops: []*route.Hop{
			{
				PubKeyBytes:      route.NewVertex(pubKey1),
				AmtToForward:     paymentAmt,
				OutgoingTimeLock: finalCltv + 10,
				ChannelID:        1,
			},
			{
				PubKeyBytes:      route.NewVertex(pubKey2),
				AmtToForward:     paymentAmt,
				OutgoingTimeLock: finalCltv,
				ChannelID:        2,
			},
		},
	}

	//nolint:ll
	testCases := []struct {
		name string

		// setup is a function that modifies the server or request for a
		// specific test case.
		setup func(*testing.T, *mockRouteProcessor, *BuildOnionRequest)

		// expectedErrCode is the gRPC error code we expect.
		expectedErrCode codes.Code

		// checkResponse is a function that validates the response on
		// success.
		checkResponse func(*testing.T, *BuildOnionResponse)
	}{
		{
			name: "success new session key",
			setup: func(t *testing.T, m *mockRouteProcessor,
				req *BuildOnionRequest) {

				m.unmarshallRoute = mockRoute
			},
			checkResponse: func(t *testing.T, resp *BuildOnionResponse) {
				require.Len(t, resp.OnionBlob, lnwire.OnionPacketSize)
				require.Len(t, resp.SessionKey, 32)
				require.Len(t, resp.HopPubkeys, len(mockRoute.Hops))

				// Check that expected route is constructed.
				for i, hop := range mockRoute.Hops {
					require.Equal(t, hop.PubKeyBytes[:],
						resp.HopPubkeys[i])
				}
			},
		},
		{
			name: "success with provided session key",
			setup: func(t *testing.T, m *mockRouteProcessor,
				req *BuildOnionRequest) {

				m.unmarshallRoute = mockRoute
				req.SessionKey = validSessionKeyBytes
			},
			checkResponse: func(t *testing.T, resp *BuildOnionResponse) {
				require.Len(t, resp.OnionBlob, lnwire.OnionPacketSize)
				require.Equal(t, validSessionKeyBytes, resp.SessionKey)
				require.Len(t, resp.HopPubkeys, len(mockRoute.Hops))

				// Check that expected route is constructed.
				for i, hop := range mockRoute.Hops {
					require.Equal(t, hop.PubKeyBytes[:],
						resp.HopPubkeys[i])
				}
			},
		},
		{
			name: "missing route",
			setup: func(t *testing.T, m *mockRouteProcessor,
				req *BuildOnionRequest) {

				req.Route = nil
			},
			expectedErrCode: codes.InvalidArgument,
		},
		{
			name: "missing payment hash",
			setup: func(t *testing.T, m *mockRouteProcessor,
				req *BuildOnionRequest) {

				req.PaymentHash = nil
			},
			expectedErrCode: codes.InvalidArgument,
		},
		{
			name: "invalid session key",
			setup: func(t *testing.T, m *mockRouteProcessor,
				req *BuildOnionRequest) {

				req.SessionKey = []byte{1, 2, 3}
			},
			expectedErrCode: codes.InvalidArgument,
		},
		{
			name: "route unmarshall fails",
			setup: func(t *testing.T, m *mockRouteProcessor,
				req *BuildOnionRequest) {

				m.unmarshallErr = errors.New("unmarshall error")
			},
			expectedErrCode: codes.InvalidArgument,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mockProcessor := &mockRouteProcessor{}
			server := &Server{
				cfg: &Config{RouteProcessor: mockProcessor},
			}

			req := &BuildOnionRequest{
				Route:       &lnrpc.Route{},
				PaymentHash: make([]byte, 32),
			}

			if tc.setup != nil {
				tc.setup(t, mockProcessor, req)
			}

			resp, err := server.BuildOnion(t.Context(), req)

			if tc.expectedErrCode != codes.OK {
				require.Error(t, err)
				s, ok := status.FromError(err)
				require.True(t, ok)
				require.Equal(t, tc.expectedErrCode, s.Code())

				return
			}

			require.NoError(t, err)
			if tc.checkResponse != nil {
				tc.checkResponse(t, resp)
			}
		})
	}
}

// TestDeleteAttempts is a unit test that verifies the behavior of the
// DeleteAttempts RPC handler in isolation. It ensures correct translation of
// store-level deletion results into the proto response, proper ordering of
// results to match the request, and correct gRPC error handling when the
// store fails.
func TestDeleteAttempts(t *testing.T) {
	t.Parallel()

	//nolint:ll
	testCases := []struct {
		name string

		// setup configures the mock store and returns the request.
		setup func(*testing.T, *mockAttemptStore) *DeleteAttemptsRequest

		// expectedErrCode is the gRPC error code we expect from the
		// call. codes.OK means we expect a successful response.
		expectedErrCode codes.Code

		// checkResponse validates the response on success.
		checkResponse func(*testing.T, *DeleteAttemptsResponse)
	}{
		{
			name: "successful batch delete with mixed results",
			setup: func(t *testing.T,
				store *mockAttemptStore) *DeleteAttemptsRequest {

				store.deleteResp = map[uint64]htlcswitch.DeletionStatus{
					1: htlcswitch.DeletionOK,
					2: htlcswitch.DeletionPending,
					3: htlcswitch.DeletionNotFound,
					4: htlcswitch.DeletionFailed,
				}

				return &DeleteAttemptsRequest{
					AttemptIds: []uint64{1, 2, 3, 4},
				}
			},
			expectedErrCode: codes.OK,
			checkResponse: func(t *testing.T,
				resp *DeleteAttemptsResponse) {

				require.Len(t, resp.Results, 4)

				// Verify results preserve request order.
				require.Equal(t, uint64(1),
					resp.Results[0].AttemptId)
				require.Equal(t,
					AttemptDeletionStatus_DELETION_OK,
					resp.Results[0].Status,
				)

				require.Equal(t, uint64(2),
					resp.Results[1].AttemptId)
				require.Equal(t,
					AttemptDeletionStatus_DELETION_PENDING,
					resp.Results[1].Status,
				)

				require.Equal(t, uint64(3),
					resp.Results[2].AttemptId)
				require.Equal(t,
					AttemptDeletionStatus_DELETION_NOT_FOUND,
					resp.Results[2].Status,
				)

				require.Equal(t, uint64(4),
					resp.Results[3].AttemptId)
				require.Equal(t,
					AttemptDeletionStatus_DELETION_FAILED,
					resp.Results[3].Status,
				)
			},
		},
		{
			name: "empty request returns empty results",
			setup: func(t *testing.T,
				store *mockAttemptStore) *DeleteAttemptsRequest {

				store.deleteResp = map[uint64]htlcswitch.DeletionStatus{}

				return &DeleteAttemptsRequest{
					AttemptIds: []uint64{},
				}
			},
			expectedErrCode: codes.OK,
			checkResponse: func(t *testing.T,
				resp *DeleteAttemptsResponse) {

				require.Empty(t, resp.Results)
			},
		},
		{
			name: "duplicate IDs deduplicated",
			setup: func(t *testing.T,
				store *mockAttemptStore) *DeleteAttemptsRequest {

				store.deleteResp = map[uint64]htlcswitch.DeletionStatus{
					1: htlcswitch.DeletionOK,
					2: htlcswitch.DeletionOK,
				}

				return &DeleteAttemptsRequest{
					AttemptIds: []uint64{1, 2, 1},
				}
			},
			expectedErrCode: codes.OK,
			checkResponse: func(t *testing.T,
				resp *DeleteAttemptsResponse) {

				// Duplicates are silently collapsed.
				require.Len(t, resp.Results, 2)
			},
		},
		{
			name: "store error returns internal gRPC error",
			setup: func(t *testing.T,
				store *mockAttemptStore) *DeleteAttemptsRequest {

				store.deleteErr = errors.New("db failure")

				return &DeleteAttemptsRequest{
					AttemptIds: []uint64{1},
				}
			},
			expectedErrCode: codes.Internal,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			mockStore := &mockAttemptStore{}

			server, _, err := New(&Config{
				HtlcDispatcher: &mockPayer{},
				AttemptStore:   mockStore,
			})
			require.NoError(t, err)

			req := tc.setup(t, mockStore)

			resp, err := server.DeleteAttempts(
				t.Context(), req,
			)

			if tc.expectedErrCode != codes.OK {
				require.Error(t, err)
				s, ok := status.FromError(err)
				require.True(t, ok)
				require.Equal(t,
					tc.expectedErrCode, s.Code(),
				)

				return
			}

			require.NoError(t, err)
			require.NotNil(t, resp)

			if tc.checkResponse != nil {
				tc.checkResponse(t, resp)
			}
		})
	}
}

// TestDeletionStatusToProto verifies the mapping from internal DeletionStatus
// values to their proto enum counterparts.
func TestDeletionStatusToProto(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name     string
		input    htlcswitch.DeletionStatus
		expected AttemptDeletionStatus
	}{
		{
			name:     "OK",
			input:    htlcswitch.DeletionOK,
			expected: AttemptDeletionStatus_DELETION_OK,
		},
		{
			name:     "Pending",
			input:    htlcswitch.DeletionPending,
			expected: AttemptDeletionStatus_DELETION_PENDING,
		},
		{
			name:     "NotFound",
			input:    htlcswitch.DeletionNotFound,
			expected: AttemptDeletionStatus_DELETION_NOT_FOUND,
		},
		{
			name:     "Failed",
			input:    htlcswitch.DeletionFailed,
			expected: AttemptDeletionStatus_DELETION_FAILED,
		},
		{
			name:     "unknown defaults to NotFound",
			input:    htlcswitch.DeletionStatus(99),
			expected: AttemptDeletionStatus_DELETION_NOT_FOUND,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result := deletionStatusToProto(tc.input)
			require.Equal(t, tc.expected, result)
		})
	}
}

// TestMarshallFailureDetails tests the conversion of internal errors types
// produced by the Switch into the wire/rpc representation.
func TestMarshallFailureDetails(t *testing.T) {
	t.Parallel()

	mockWireMsg := lnwire.NewTemporaryChannelFailure(nil)
	mockLinkErr := htlcswitch.NewLinkError(mockWireMsg)
	mockFwdErr := htlcswitch.NewForwardingError(mockWireMsg, 1)

	//nolint:ll
	testCases := []struct {
		name            string
		err             error
		expectedDetails *FailureDetails
	}{
		{
			name: "unreadable",
			err:  htlcswitch.ErrUnreadableFailureMessage,
			expectedDetails: &FailureDetails{
				ErrorMessage: htlcswitch.ErrUnreadableFailureMessage.Error(),
				Failure: &FailureDetails_UnreadableFailure{
					UnreadableFailure: &UnreadableFailure{},
				},
			},
		},

		{
			name: "clear text error",
			err:  mockLinkErr,
			expectedDetails: &FailureDetails{
				ErrorMessage: mockLinkErr.Error(),
				Failure: &FailureDetails_LocalFailure{
					LocalFailure: &LocalFailure{},
				},
			},
		},
		{
			name: "forwarding error",
			err:  mockFwdErr,
			expectedDetails: &FailureDetails{
				ErrorMessage: mockFwdErr.Error(),
				Failure: &FailureDetails_ForwardingFailure{
					ForwardingFailure: &ForwardingFailure{
						FailureSourceIndex: 1,
					},
				},
			},
		},
		{
			name: "internal error",
			err:  errors.New("some unexpected error"),
			expectedDetails: &FailureDetails{
				ErrorMessage: "some unexpected error",
				Failure: &FailureDetails_SwitchError{
					SwitchError: &SwitchError{},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			details := marshallFailureDetails(tc.err)

			require.Contains(t, details.ErrorMessage,
				tc.expectedDetails.ErrorMessage)

			if tc.expectedDetails.Failure == nil {
				require.Nil(t, details.Failure)
				return
			}

			// For clear text and forwarding errors, we expect the
			// wire message to be encoded correctly.
			switch failure := details.Failure.(type) {
			case *FailureDetails_ForwardingFailure:
				require.NotNil(t, failure.ForwardingFailure)
				require.Equal(
					t,
					tc.expectedDetails.
						GetForwardingFailure().
						FailureSourceIndex,
					failure.ForwardingFailure.
						FailureSourceIndex,
				)

				decoded, err := UnmarshallFailureMessage(
					failure.ForwardingFailure.WireMessage,
				)
				require.NoError(t, err)
				require.Equal(t, mockWireMsg, decoded)

			case *FailureDetails_LocalFailure:
				require.NotNil(t, failure.LocalFailure)

				decoded, err := UnmarshallFailureMessage(
					failure.LocalFailure.WireMessage,
				)
				require.NoError(t, err)
				require.Equal(t, mockWireMsg, decoded)

			case *FailureDetails_UnreadableFailure:
				require.NotNil(t, failure.UnreadableFailure)

			case *FailureDetails_SwitchError:
				require.NotNil(t, failure.SwitchError)

			default:
				t.Fatalf("unexpected failure type: %T",
					details.Failure)
			}
		})
	}
}

// TestUnmarshallFailureDetails tests the client helper for unmarshalling a
// TrackOnion FailureDetails message. This is a round-trip test that ensures the
// client helper can correctly decode the exact message that the server-side
// logic produces.
func TestUnmarshallFailureDetails(t *testing.T) {
	t.Parallel()

	// Create mock errors to be marshalled.
	wireMsg := lnwire.NewTemporaryChannelFailure(nil)
	linkErr := htlcswitch.NewLinkError(wireMsg)
	fwdErr := htlcswitch.NewForwardingError(wireMsg, 1)

	testCases := []struct {
		name        string
		originalErr error
	}{
		{
			name:        "forwarding failure",
			originalErr: fwdErr,
		},
		{
			name:        "clear text failure",
			originalErr: linkErr,
		},
		{
			name:        "unreadable failure",
			originalErr: htlcswitch.ErrUnreadableFailureMessage,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Use the server-side helper to create the
			// FailureDetails message.
			details := marshallFailureDetails(tc.originalErr)

			// Use the client-side helper to translate it back to a
			// Go error.
			translatedErr, err := UnmarshallFailureDetails(
				details, nil,
			)
			require.NoError(t, err)

			// Confirm that the final error is of the same type as
			// the original.
			require.IsType(t, tc.originalErr, translatedErr)
			require.ErrorContains(
				t, translatedErr, tc.originalErr.Error(),
			)
		})
	}

	// Test the fallback case where the oneof is not populated. This
	// simulates a backward-compatibility scenario or a server-side bug.
	// We expect the unmarshaller to return an error in this case which
	// more clearly indicates to the rpc client that the htlc status is
	// unknown.
	t.Run("empty failure oneof", func(t *testing.T) {
		details := &FailureDetails{
			ErrorMessage: "simulated server bug",
			Failure:      nil,
		}

		translatedErr, err := UnmarshallFailureDetails(details, nil)
		require.Error(t, err)
		require.Nil(t, translatedErr)
	})

	// Add a test case for nil FailureDetails input.
	t.Run("nil failure details", func(t *testing.T) {
		t.Parallel()

		_, err := UnmarshallFailureDetails(nil, nil)
		require.Error(t, err)
		require.EqualError(t, err,
			"cannot unmarshall nil FailureDetails")
	})

	t.Run("generic error message fallback", func(t *testing.T) {
		t.Parallel()

		expectedMsg := "some generic error"
		details := &FailureDetails{
			Failure: &FailureDetails_SwitchError{
				SwitchError: &SwitchError{},
			},
			ErrorMessage: expectedMsg,
		}

		translatedErr, err := UnmarshallFailureDetails(details, nil)
		require.NoError(t, err)
		require.EqualError(t, translatedErr, expectedMsg)
	})

	t.Run("encrypted error with decryptor", func(t *testing.T) {
		t.Parallel()

		expectedEncryptedData := []byte("some encrypted data")
		details := &FailureDetails{
			Failure: &FailureDetails_EncryptedErrorData{
				EncryptedErrorData: expectedEncryptedData,
			},
		}

		// Create a forwarding error to be returned by the mock
		// decrypter. Mock error decrypter that always returns a
		// specific error.
		mockErrorDecrypter := &mockErrorDecrypter{
			decryptedErr: *fwdErr,
		}

		translatedErr, err := UnmarshallFailureDetails(
			details, mockErrorDecrypter,
		)
		require.NoError(t, err)
		require.Equal(t, fwdErr, translatedErr)

		// Assert that the original encrypted data was passed to the
		// decryptor.
		require.Equal(
			t,
			expectedEncryptedData,
			[]byte(mockErrorDecrypter.receivedData),
			"decryptor did not receive the expected encrypted data",
		)
	})
}

// TestBuildErrorDecryptor tests the buildErrorDecryptor function.
func TestBuildErrorDecryptor(t *testing.T) {
	t.Parallel()

	validSessionKey := []byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14,
		15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30,
		31, 32}
	validPubKey := []byte{2, 153, 44, 150, 184, 220, 236, 177, 70, 240, 51,
		88, 154, 232, 72, 158, 23, 39, 58, 18, 201, 79, 200, 164, 48,
		103, 208, 148, 27, 216, 153, 206, 77}
	invalidSessionKey := []byte{1, 2, 3}
	invalidPubKey := []byte{1, 2, 3}

	tests := []struct {
		name           string
		sessionKey     []byte
		hopPubkeys     [][]byte
		expectsError   bool
		expectsDecrypt bool
	}{
		{
			name:           "Valid session key and pubkeys",
			sessionKey:     validSessionKey,
			hopPubkeys:     [][]byte{validPubKey, validPubKey},
			expectsError:   false,
			expectsDecrypt: true,
		},
		{
			name:           "Empty session key",
			sessionKey:     []byte{},
			hopPubkeys:     [][]byte{validPubKey},
			expectsError:   true,
			expectsDecrypt: false,
		},
		{
			name:           "Empty pubkeys",
			sessionKey:     validSessionKey,
			hopPubkeys:     [][]byte{},
			expectsError:   true,
			expectsDecrypt: false,
		},
		{
			name:           "Empty session key and pubkeys",
			sessionKey:     []byte{},
			hopPubkeys:     [][]byte{},
			expectsError:   false,
			expectsDecrypt: false,
		},
		{
			name:           "Invalid pubkey format",
			sessionKey:     validSessionKey,
			hopPubkeys:     [][]byte{invalidPubKey},
			expectsError:   true,
			expectsDecrypt: false,
		},
		{
			name:           "Invalid session key format",
			sessionKey:     invalidSessionKey,
			hopPubkeys:     [][]byte{validPubKey},
			expectsError:   true,
			expectsDecrypt: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			decryptor, err := buildErrorDecryptor(
				tt.sessionKey, tt.hopPubkeys,
			)

			if tt.expectsError {
				require.Error(t, err)
				require.Nil(t, decryptor)
				return
			}

			require.NoError(t, err)
			if tt.expectsDecrypt {
				require.NotNil(t, decryptor)
			} else {
				require.Nil(t, decryptor)
			}
		})
	}
}

// TestMarshallDispatchFailure tests that the server-side marshalling of
// internal htlcswitch errors into gRPC status errors with rich,
// structurally-classified details is correct.
func TestMarshallDispatchFailure(t *testing.T) {
	t.Parallel()

	wireMsg := lnwire.NewTemporaryChannelFailure(nil)
	linkErr := htlcswitch.NewLinkError(wireMsg)

	//nolint:ll
	testCases := []struct {
		name             string
		err              error
		expectedGRPCCode codes.Code
		checkDetails     func(*testing.T, *SendOnionFailureDetails)
	}{
		{
			name:             "clear text error",
			err:              linkErr,
			expectedGRPCCode: codes.FailedPrecondition,
			checkDetails: func(t *testing.T, d *SendOnionFailureDetails) {
				definite := d.GetDefiniteFailure()
				require.NotNil(t, definite)
				require.Nil(t, d.GetIndefiniteFailure())

				ctf := definite.GetLocalFailure()
				require.NotNil(t, ctf)

				decoded, err := UnmarshallFailureMessage(
					ctf.WireMessage,
				)
				require.NoError(t, err)
				require.Equal(t, wireMsg, decoded)
			},
		},
		{
			name:             "switch exiting",
			err:              htlcswitch.ErrSwitchExiting,
			expectedGRPCCode: codes.Unavailable,
			checkDetails: func(t *testing.T, d *SendOnionFailureDetails) {
				indefinite := d.GetIndefiniteFailure()
				require.NotNil(t, indefinite)
				require.Nil(t, d.GetDefiniteFailure())
				require.Equal(t,
					IndefiniteFailureCode_SWITCH_EXITING,
					indefinite.Reason,
				)
			},
		},
		{
			name:             "ambiguous init",
			err:              htlcswitch.ErrAmbiguousAttemptInit,
			expectedGRPCCode: codes.Unavailable,
			checkDetails: func(t *testing.T, d *SendOnionFailureDetails) {
				indefinite := d.GetIndefiniteFailure()
				require.NotNil(t, indefinite)
				require.Nil(t, d.GetDefiniteFailure())
				require.Equal(t,
					IndefiniteFailureCode_HTLC_INIT_FAILED,
					indefinite.Reason,
				)
			},
		},
		{
			name:             "generic internal error",
			err:              errors.New("generic error"),
			expectedGRPCCode: codes.Unavailable,
			checkDetails: func(t *testing.T, d *SendOnionFailureDetails) {
				indefinite := d.GetIndefiniteFailure()
				require.NotNil(t, indefinite)
				require.Nil(t, d.GetDefiniteFailure())
				require.Equal(t,
					IndefiniteFailureCode_REASON_UNKNOWN,
					indefinite.Reason,
				)
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Marshall the error into a gRPC status error.
			rpcErr := marshallDispatchFailure(tc.err)

			// Assert the gRPC status code and extract the
			// structured failure details.
			details := requireSendOnionFailureDetails(
				t, rpcErr, tc.expectedGRPCCode,
			)
			tc.checkDetails(t, details)
		})
	}
}

// TestGetSendOnionFailureDetails verifies the behavior of the
// GetSendOnionFailureDetails helper.
func TestGetSendOnionFailureDetails(t *testing.T) {
	t.Parallel()

	// Create a mock wire message and encode it.
	wireMsg := lnwire.NewTemporaryChannelFailure(nil)
	var buf bytes.Buffer
	err := lnwire.EncodeFailure(&buf, wireMsg, 0)
	require.NoError(t, err)

	// Create mock SendOnionFailureDetails structs for expected outputs.
	mockDefiniteDetails := &SendOnionFailureDetails{
		ErrorMessage: "mock clear text error",
		FailureClass: &SendOnionFailureDetails_DefiniteFailure{
			DefiniteFailure: &DefiniteFailure{
				LocalFailure: &LocalFailure{
					WireMessage: buf.Bytes(),
				},
			},
		},
	}

	mockIndefiniteDetails := &SendOnionFailureDetails{
		ErrorMessage: "mock indefinite error",
		FailureClass: &SendOnionFailureDetails_IndefiniteFailure{
			IndefiniteFailure: &IndefiniteFailure{
				Reason: IndefiniteFailureCode_REASON_UNKNOWN,
			},
		},
	}

	// Create gRPC status errors with the new mock details.
	gRPCErrorWithDefiniteDetails, err := status.New(
		codes.FailedPrecondition, "test error",
	).WithDetails(mockDefiniteDetails)
	require.NoError(t, err)

	gRPCErrorWithIndefiniteDetails, err := status.New(
		codes.Internal, "test error",
	).WithDetails(mockIndefiniteDetails)
	require.NoError(t, err)

	// Create a gRPC status error without any details.
	gRPCErrorWithoutDetails := status.Error(codes.Unavailable,
		"generic gRPC error")

	// Create a non-gRPC error.
	nonGrpcError := errors.New("plain old error")

	testCases := []struct {
		name            string
		err             error
		expectedDetails *SendOnionFailureDetails
	}{
		{
			name:            "gRPC error with definite details",
			err:             gRPCErrorWithDefiniteDetails.Err(),
			expectedDetails: mockDefiniteDetails,
		},
		{
			name:            "gRPC error with indefinite details",
			err:             gRPCErrorWithIndefiniteDetails.Err(),
			expectedDetails: mockIndefiniteDetails,
		},
		{
			name:            "gRPC error without details",
			err:             gRPCErrorWithoutDetails,
			expectedDetails: nil,
		},
		{
			name:            "non-gRPC error",
			err:             nonGrpcError,
			expectedDetails: nil,
		},
		{
			name:            "nil error",
			err:             nil,
			expectedDetails: nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := GetSendOnionFailureDetails(tc.err)

			// If no details were expected, assert nil and return.
			if tc.expectedDetails == nil {
				require.Nil(t, result)
				return
			}

			// Otherwise, confirm the top-level error message.
			require.NotNil(t, result)
			require.Equal(t, tc.expectedDetails.ErrorMessage,
				result.ErrorMessage)

			// Now, validate the oneof FailureClass field.
			switch expectedClass := tc.expectedDetails.
				FailureClass.(type) {
			case *SendOnionFailureDetails_DefiniteFailure:
				actualDefinite := result.GetDefiniteFailure()
				require.NotNil(t, actualDefinite)
				require.Nil(t, result.GetIndefiniteFailure())

				// Validate nested LocalFailure.
				expectedErr := expectedClass.DefiniteFailure.
					GetLocalFailure()
				actualErr := actualDefinite.
					GetLocalFailure()

				require.NotNil(t, actualErr)
				require.Equal(t, expectedErr.WireMessage,
					actualErr.WireMessage)

			case *SendOnionFailureDetails_IndefiniteFailure:
				actualIndefinite := result.
					GetIndefiniteFailure()

				require.NotNil(t, actualIndefinite)
				require.Nil(t, result.GetDefiniteFailure())

				// Validate nested IndefiniteFailureCode reason.
				require.Equal(t, expectedClass.
					IndefiniteFailure.Reason,
					actualIndefinite.Reason)

			default:
				t.Fatalf("unexpected failure class type: %T",
					expectedClass)
			}
		})
	}
}

// TestSendOnionStatelessValidationSkipsInitAttempt verifies that stateless
// SendOnionRequest validation rejects malformed amounts, malformed TLV data,
// and oversized wire payloads before calling InitAttempt or FailPendingAttempt.
func TestSendOnionStatelessValidationSkipsInitAttempt(t *testing.T) {
	t.Parallel()

	// Encode a valid blinding-point TLV record into ExtraData so pairing
	// it with the explicit req.BlindingPoint field isolates duplicate-TLV
	// type rejection inside lnwire.WriteMessage rather than parse errors.
	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	blindingRec := tlv.NewPrimitiveRecord[lnwire.BlindingPointTlvType](
		privKey.PubKey(),
	)
	var collidingExtra lnwire.ExtraOpaqueData
	require.NoError(t, collidingExtra.PackRecords(&blindingRec))

	testCases := []struct {
		name          string
		amount        int64
		blindingPoint []byte
		extraData     []byte
		customRecords map[uint64][]byte
	}{
		{
			name:   "zero amount",
			amount: 0,
		},
		{
			name:          "colliding blinding point in extra data",
			amount:        1000,
			blindingPoint: privKey.PubKey().SerializeCompressed(),
			extraData:     collidingExtra,
		},
		{
			name:   "oversized custom record payload",
			amount: 1000,
			customRecords: map[uint64][]byte{
				lnwire.MinCustomRecordsTlvType: make(
					[]byte, lnwire.MaxMsgBody,
				),
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange: build a server whose attempt store reports
			// no prior attempt and expects no InitAttempt or
			// FailPendingAttempt calls, paired with invalid
			// stateless fields.
			store := &strictAttemptStoreMock{}
			store.On("HasAttempt", uint64(55)).Return(
				false, nil,
			).Once()
			server, _, err := New(&Config{
				AttemptStore: store,
			})
			require.NoError(t, err)

			onionBlob := make([]byte, lnwire.OnionPacketSize)
			req := &SendOnionRequest{
				OnionBlob:      onionBlob,
				PaymentHash:    make([]byte, 32),
				AttemptId:      55,
				Amount:         tc.amount,
				FirstHopChanId: 12345,
				BlindingPoint:  tc.blindingPoint,
				ExtraData:      tc.extraData,
				CustomRecords:  tc.customRecords,
			}

			// Act: submit the malformed request with a fresh
			// attempt ID so SendOnion performs a negative
			// HasAttempt lookup and runs stateless validation
			// before any durable store write.
			resp, err := server.SendOnion(t.Context(), req)

			// Assert: SendOnion returns InvalidArgument after
			// checking HasAttempt without calling InitAttempt or
			// FailPendingAttempt.
			require.Nil(t, resp)
			require.Equal(
				t, codes.InvalidArgument, status.Code(err),
			)
			store.AssertExpectations(t)
		})
	}
}

// TestSendOnionAttemptLookupError verifies that SendOnion runs HasAttempt
// before stateless request validation and wraps database read errors as an
// ambiguous initiation failure.
func TestSendOnionAttemptLookupError(t *testing.T) {
	t.Parallel()

	// Arrange: configure an attempt store whose HasAttempt lookup fails,
	// paired with a zero-amount request so we prove lookup precedes
	// stateless validation.
	const attemptID = uint64(54)
	store := &strictAttemptStoreMock{}
	store.On("HasAttempt", attemptID).Return(
		false, errors.New("db read err"),
	).Once()

	server, _, err := New(&Config{
		AttemptStore: store,
	})
	require.NoError(t, err)

	req := &SendOnionRequest{
		OnionBlob:      make([]byte, lnwire.OnionPacketSize),
		PaymentHash:    make([]byte, 32),
		AttemptId:      attemptID,
		Amount:         0,
		FirstHopChanId: 12345,
	}

	// Act: invoke SendOnion with a failing HasAttempt lookup.
	resp, err := server.SendOnion(t.Context(), req)

	// Assert: SendOnion returns Unavailable with HTLC_INIT_FAILED before
	// stateless validation or any attempt-store mutation.
	require.Nil(t, resp)
	details := requireSendOnionFailureDetails(t, err, codes.Unavailable)
	indefinite := details.GetIndefiniteFailure()
	require.NotNil(t, indefinite)
	require.Equal(
		t, IndefiniteFailureCode_HTLC_INIT_FAILED, indefinite.Reason,
	)
	require.Contains(t, details.ErrorMessage, "db read err")
	store.AssertExpectations(t)
}

// TestSendOnionDuplicateAttemptPrecedesValidation verifies that SendOnion
// checks HasAttempt before stateless request validation so retries of
// previously dispatched attempts return AlreadyExists even when request
// validation fails.
func TestSendOnionDuplicateAttemptPrecedesValidation(t *testing.T) {
	t.Parallel()

	// Arrange: build a server whose attempt store reports attempt 55
	// already exists and expects no InitAttempt or FailPendingAttempt
	// calls, paired with an invalid zero-amount request.
	const attemptID = uint64(55)
	store := &strictAttemptStoreMock{}
	store.On("HasAttempt", attemptID).Return(true, nil).Once()

	server, _, err := New(&Config{
		AttemptStore: store,
	})
	require.NoError(t, err)

	req := &SendOnionRequest{
		OnionBlob:      make([]byte, lnwire.OnionPacketSize),
		PaymentHash:    make([]byte, 32),
		AttemptId:      attemptID,
		Amount:         0,
		FirstHopChanId: 12345,
	}

	// Act: retry the existing attempt ID with a request that would fail
	// stateless validation.
	resp, err := server.SendOnion(t.Context(), req)

	// Assert: SendOnion returns AlreadyExists before running validation or
	// calling InitAttempt or FailPendingAttempt.
	require.Nil(t, resp)
	require.Equal(t, codes.AlreadyExists, status.Code(err))
	store.AssertExpectations(t)
}

// TestSendOnionFirstHopSelectionFailureFailsAttempt verifies that when no
// channel to first_hop_pubkey can carry the HTLC, SendOnion fails the attempt
// it already initialized and does not dispatch an HTLC.
func TestSendOnionFirstHopSelectionFailureFailsAttempt(t *testing.T) {
	t.Parallel()

	// Arrange: a server whose first hop peer lookup returns no channel
	// links, an attempt store that accepts the attempt and rolls it back,
	// and a dispatcher that expects no SendHTLC calls.
	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	compressedPubKey := privKey.PubKey().SerializeCompressed()
	var peerKey [33]byte
	copy(peerKey[:], compressedPubKey)

	const attemptID = uint64(56)
	store := &strictAttemptStoreMock{}
	store.On("HasAttempt", attemptID).Return(false, nil).Once()
	store.On("InitAttempt", attemptID).Return(nil).Once()
	store.On("FailPendingAttempt", attemptID, mock.Anything).Return(
		nil,
	).Once()

	dispatcher := &strictHtlcDispatcherMock{}

	linksAccessor := &mockChannelInfoAccessor{}
	linksAccessor.On("GetLinksByPubkey", peerKey).Return(
		[]htlcswitch.ChannelInfoProvider(nil),
		htlcswitch.ErrNoLinksFound,
	).Once()

	server, _, err := New(&Config{
		HtlcDispatcher:      dispatcher,
		AttemptStore:        store,
		ChannelInfoAccessor: linksAccessor,
	})
	require.NoError(t, err)

	req := &SendOnionRequest{
		OnionBlob:      make([]byte, lnwire.OnionPacketSize),
		PaymentHash:    make([]byte, 32),
		AttemptId:      attemptID,
		Amount:         1000,
		FirstHopPubkey: compressedPubKey,
	}

	// Act: invoke SendOnion with a first hop that has no eligible link.
	resp, err := server.SendOnion(t.Context(), req)

	// Assert: SendOnion returns FailedPrecondition, fails the pending
	// attempt exactly once, queries the requested peer, and dispatches no
	// HTLC.
	require.Nil(t, resp)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	store.AssertExpectations(t)
	dispatcher.AssertExpectations(t)
	linksAccessor.AssertExpectations(t)
}

// TestSendOnionRemoteRouterDisabled verifies that SendOnion rejects new
// attempts with FailedPrecondition without dispatching an HTLC when
// InitAttempt returns ErrRemoteRouterDisabled.
func TestSendOnionRemoteRouterDisabled(t *testing.T) {
	t.Parallel()

	// Arrange: configure an attempt store that reports no prior attempt
	// and rejects InitAttempt with ErrRemoteRouterDisabled, paired with a
	// dispatcher that expects no SendHTLC calls.
	const attemptID = uint64(57)
	store := &strictAttemptStoreMock{}
	store.On("HasAttempt", attemptID).Return(false, nil).Once()
	store.On("InitAttempt", attemptID).Return(
		htlcswitch.ErrRemoteRouterDisabled,
	).Once()

	dispatcher := &strictHtlcDispatcherMock{}

	server, _, err := New(&Config{
		HtlcDispatcher: dispatcher,
		AttemptStore:   store,
	})
	require.NoError(t, err)

	req := &SendOnionRequest{
		OnionBlob:      make([]byte, lnwire.OnionPacketSize),
		PaymentHash:    make([]byte, 32),
		AttemptId:      attemptID,
		Amount:         1000,
		FirstHopChanId: 12345,
	}

	// Act: invoke SendOnion after DisableRemoteRouter has been called.
	resp, err := server.SendOnion(t.Context(), req)

	// Assert: SendOnion returns FailedPrecondition and never rolls back
	// an uninitialized attempt or dispatches an HTLC.
	require.Nil(t, resp)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	store.AssertExpectations(t)
	dispatcher.AssertExpectations(t)
}
