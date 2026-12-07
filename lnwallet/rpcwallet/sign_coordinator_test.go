package rpcwallet

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"github.com/btcsuite/btcd/btcec/v2/schnorr/musig2"
	"github.com/lightningnetwork/lnd/build"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lnrpc/signrpc"
	"github.com/lightningnetwork/lnd/lnrpc/watchonlyrpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// mockSCStream is a mock implementation of the
// watchonlyrpc.WatchOnly_SignCoordinatorStreamsServer stream interface.
type mockSCStream struct {
	mock.Mock

	// sendChan is used to simulate requests sent over the stream from the
	// sign coordinator to the remote signer.
	sendChan chan *watchonlyrpc.SignCoordinatorRequest

	// recvChan is used to simulate responses sent over the stream from the
	// remote signer to the sign coordinator.
	recvChan chan *watchonlyrpc.SignCoordinatorResponse

	// cancelChan is used to simulate a canceled stream.
	cancelChan chan struct{}

	// cancel ensures cancelChan is closed strictly once across handlers.
	cancel sync.Once

	// sendStarted exposes the mock Send entry boundary to tests.
	sendStarted chan *watchonlyrpc.SignCoordinatorRequest

	// sendGate optionally blocks Send before writing to sendChan.
	sendGate <-chan struct{}
}

// newMockSCStream arranges one serialized reader and writer with the exact
// signing traffic required by the test.
func newMockSCStream(t *testing.T, sends, responses int) *mockSCStream {
	t.Helper()

	tlsCtx, _ := remoteSignerTLSContexts(t)
	serverCtx, cancel := context.WithCancel(tlsCtx)
	t.Cleanup(cancel)

	stream := &mockSCStream{
		sendChan:    make(chan *watchonlyrpc.SignCoordinatorRequest),
		recvChan:    make(chan *watchonlyrpc.SignCoordinatorResponse),
		cancelChan:  make(chan struct{}),
		sendStarted: make(chan *watchonlyrpc.SignCoordinatorRequest, 1),
	}
	t.Cleanup(func() {
		stream.AssertExpectations(t)
	})

	// Context is an immutable transport accessor, read throughout Run and
	// by the test. Its call count is not a signing/lifecycle contract.
	stream.On("Context").Return(serverCtx)
	if sends > 0 {
		call := stream.On("Send", mock.Anything).Return(nil)
		if sends == 1 {
			call.Once()
		} else {
			call.Times(sends)
		}
		call.Run(func(args mock.Arguments) {
			req, _ := args.Get(0).(*watchonlyrpc.
				SignCoordinatorRequest)

			// Expose the old writer's entry while retaining
			// cancellation after the test releases a deliberately
			// stalled send.
			if req.GetRequestId() > handshakeRequestID {
				select {
				case stream.sendStarted <- req:

				default:
				}
				if stream.sendGate != nil {
					<-stream.sendGate
				}
			}
			var err error
			select {
			case <-stream.cancelChan:
				err = status.Error(codes.Unavailable,
					"stream closed before send")

			case <-serverCtx.Done():
				err = serverCtx.Err()

			case stream.sendChan <- req:
			}

			// This stream has one writer. Publish the selected
			// transport result through the expectation before
			// Called returns it.
			call.Return(err)
		})

		// A failed Send can reach the owner before the reader reports
		// disconnect, allowing a safe retry on this cancelled stream.
		// Only observed traffic has an exact count; these writes fail
		// immediately without reaching the simulated wire.
		cancelled := mock.MatchedBy(func(
			_ *watchonlyrpc.SignCoordinatorRequest) bool {

			select {
			case <-stream.cancelChan:
				return true

			default:
				return false
			}
		})
		stream.On("Send", cancelled).Return(status.Error(
			codes.Unavailable, "stream closed before send",
		)).Maybe()
	}
	if responses > 0 {
		call := stream.On("Recv").Return(nil, nil)
		if responses == 1 {
			call.Once()
		} else {
			call.Times(responses)
		}
		call.Run(func(mock.Arguments) {
			var response *RSResponse
			var err error
			select {
			case response = <-stream.recvChan:

			case <-serverCtx.Done():
				err = serverCtx.Err()

			case <-stream.cancelChan:
				err = ErrStreamCanceled
			}

			// Handshake and response reads are serialized, so each
			// invocation returns its own observed channel result.
			call.Return(response, err)
		})
	}

	return stream
}

// Send returns the transport result selected by the arranged wire behavior.
func (ms *mockSCStream) Send(req *watchonlyrpc.SignCoordinatorRequest) error {
	args := ms.Called(req)

	return args.Error(0)
}

// Recv returns the next arranged signer message or transport failure.
func (ms *mockSCStream) Recv() (*watchonlyrpc.SignCoordinatorResponse,
	error) {

	args := ms.Called()
	response, _ := args.Get(0).(*watchonlyrpc.SignCoordinatorResponse)

	return response, args.Error(1)
}

// RecvMsg rejects unexpected use of the generic gRPC receive path.
func (ms *mockSCStream) RecvMsg(msg any) error {
	args := ms.Called(msg)

	return args.Error(0)
}

// SendHeader requires an explicit expectation if a test uses gRPC headers.
func (ms *mockSCStream) SendHeader(header metadata.MD) error {
	args := ms.Called(header)

	return args.Error(0)
}

// SendMsg rejects unexpected use of the generic gRPC send path.
func (ms *mockSCStream) SendMsg(msg any) error {
	args := ms.Called(msg)

	return args.Error(0)
}

// SetHeader requires an explicit expectation if a test configures headers.
func (ms *mockSCStream) SetHeader(header metadata.MD) error {
	args := ms.Called(header)

	return args.Error(0)
}

// SetTrailer records trailer changes instead of silently accepting them.
func (ms *mockSCStream) SetTrailer(trailer metadata.MD) {
	ms.Called(trailer)
}

// Context returns the immutable transport context from Arrange.
func (ms *mockSCStream) Context() context.Context {
	args := ms.Called()
	ctx, _ := args.Get(0).(context.Context)

	return ctx
}

// Compile-time checking keeps the fixture on the public stream interface.
var _ StreamServer = (*mockSCStream)(nil)

// Cancel closes the cancelChan to simulate a canceled stream.
func (ms *mockSCStream) Cancel() {
	ms.cancel.Do(func() { close(ms.cancelChan) })
}

// sendResponse injects a mock response over the simulated stream.
func (ms *mockSCStream) sendResponse(
	resp *watchonlyrpc.SignCoordinatorResponse) {

	ms.recvChan <- resp
}

// setupSignCoordinator sets up a new SignCoordinator instance with a mock
// stream to simulate communication with a remote signer. It also simulates the
// handshake between the sign coordinator and the remote signer.
func setupSignCoordinator(t *testing.T, sends, responses int) (*SignCoordinator,
	*mockSCStream, chan error) {

	coordinator := NewSignCoordinator(2*time.Second, 3*time.Second)

	// One owner joins the coordinator after test-owned gates are released.
	// Replacement streams must never register another shutdown callback.
	t.Cleanup(coordinator.Stop)
	stream, errChan := setupNewStream(t, coordinator, sends, responses)

	return coordinator, stream, errChan
}

// setupNewStream sets up a new mock stream to simulate a communication with a
// remote signer. It also simulates the handshake between the passed sign
// coordinator and the remote signer.
func setupNewStream(t *testing.T,
	coordinator *SignCoordinator, sends, responses int) (*mockSCStream,
	chan error) {

	stream := newMockSCStream(t, sends+1, responses+2)

	runDone := make(chan struct{})
	t.Cleanup(func() {
		stream.Cancel()
		<-runDone
	})

	errChan := make(chan error, 1)
	go func() {
		defer close(runDone)

		err := coordinator.Run(stream)

		// Returning from the real gRPC handler cancels its stream;
		// model that lifecycle so Stop can join reader/writer IO.
		stream.Cancel()
		if err != nil {
			errChan <- err
		}
	}()

	signReg := &watchonlyrpc.SignerRegistration{
		RegistrationChallenge: make([]byte, 32),
		RegistrationInfo:      RegistrationVersion,
	}

	regType := &watchonlyrpc.SignCoordinatorResponse_SignerRegistration{
		SignerRegistration: signReg,
	}

	registrationMsg := &watchonlyrpc.SignCoordinatorResponse{
		// Request ID is always 1 for registration.
		RefRequestId:     handshakeRequestID,
		SignResponseType: regType,
	}

	stream.sendResponse(registrationMsg)

	// Ensure that the sign coordinator responds with a registration
	// complete message.
	select {
	case req := <-stream.sendChan:
		require.Equal(t, uint64(1), req.GetRequestId())

		comp := req.GetRegistrationResponse().GetRegistrationComplete()
		require.NotNil(t, comp)
		require.Equal(t, build.Version(), comp.GetLndVersion())

	case <-time.After(time.Second):
		require.Fail(
			t, "registration complete message not received",
		)
	}

	// Reply only after receiving the readiness Ping so Run cannot publish
	// readiness until the client confirms registration.
	ping, err := getRequest(stream)
	require.NoError(t, err)
	require.Equal(t, handshakeRequestID, ping.GetRequestId())
	require.True(t, ping.GetPing())
	stream.pong(ping.GetRequestId())

	require.NoError(t, coordinator.WaitUntilConnected(t.Context()))

	return stream, errChan
}

// getRequest is a helper function to get a request that has been sent from
// the sign coordinator over the mock stream.
func getRequest(s *mockSCStream) (*watchonlyrpc.SignCoordinatorRequest,
	error) {

	select {
	case req := <-s.sendChan:
		return req, nil

	case <-time.After(time.Second):
		return nil, ErrRequestTimeout
	}
}

// pong completes a specific observed request, keeping response correlation
// visible at the transport boundary rather than inspecting pending maps.
func (ms *mockSCStream) pong(id uint64) {
	ms.sendResponse(&watchonlyrpc.SignCoordinatorResponse{
		RefRequestId: id,
		SignResponseType: &watchonlyrpc.SignCoordinatorResponse_Pong{
			Pong: true,
		},
	})
}

// TestPingRequests verifies an observed request completes through its response.
func TestPingRequests(t *testing.T) {
	t.Parallel()

	// Arrange an authenticated stream and one waiting public RPC.
	coordinator, stream, _ := setupSignCoordinator(t, 2, 2)

	// Send Ping asynchronously so this test can drive its stream.
	result := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), time.Second)
		result <- fn.NewT2(pong, err)
	}()
	request, err := getRequest(stream)
	require.NoError(t, err)

	// Return a pong for the observed request ID.
	stream.pong(request.GetRequestId())

	// Assert the public result and the reserved handshake ID boundary.
	require.Equal(t, uint64(2), request.GetRequestId())
	require.True(t, request.GetPing())
	resultPong, err := (<-result).Unpack()
	require.NoError(t, err)
	require.True(t, resultPong)
}

// TestConcurrentPingRequests verifies independent response correlation when the
// signer replies in a different order from request submission.
func TestConcurrentPingRequests(t *testing.T) {
	t.Parallel()

	// Arrange two requests with distinct observed IDs on one stream.
	coordinator, stream, _ := setupSignCoordinator(t, 3, 3)

	// Send the first Ping asynchronously so this test can drive it.
	first := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), time.Second)
		first <- fn.NewT2(pong, err)
	}()
	request1, err := getRequest(stream)
	require.NoError(t, err)

	// Send the second Ping asynchronously so both requests are in flight.
	second := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), time.Second)
		second <- fn.NewT2(pong, err)
	}()
	request2, err := getRequest(stream)
	require.NoError(t, err)

	// Answer the second request before the first.
	stream.pong(request2.GetRequestId())

	// Assert only the second caller completes, then finish the first.
	secondPong, err := (<-second).Unpack()
	require.NoError(t, err)
	require.True(t, secondPong)
	select {
	case err := <-first:
		require.FailNowf(
			t, "unanswered request completed", "%v", err,
		)

	default:
	}
	stream.pong(request1.GetRequestId())
	firstPong, err := (<-first).Unpack()
	require.NoError(t, err)
	require.True(t, firstPong)
}

// TestPingTimeout preserves the caller deadline while late responses are
// ignored.
func TestPingTimeout(t *testing.T) {
	t.Parallel()

	// Arrange a caller deadline shorter than the configured request
	// timeout.
	coordinator, stream, _ := setupSignCoordinator(t, 2, 2)

	// Send Ping asynchronously so this test can drive its stream.
	result := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), 50*time.Millisecond)
		result <- fn.NewT2(pong, err)
	}()
	request, err := getRequest(stream)
	require.NoError(t, err)

	// Withhold the response until the caller's deadline expires.
	resultPong, err := (<-result).Unpack()
	stream.pong(request.GetRequestId())

	// Assert the caller deadline remains distinguishable from RPC timeout.
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.False(t, resultPong)
}

// TestConcurrentPingTimeout verifies one expired caller does not cancel
// another.
func TestConcurrentPingTimeout(t *testing.T) {
	t.Parallel()

	// Arrange one short caller and an independent outstanding request.
	coordinator, stream, _ := setupSignCoordinator(t, 3, 2)

	// Send the first Ping with a short deadline that will expire.
	first := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), 50*time.Millisecond)
		first <- fn.NewT2(pong, err)
	}()
	_, err := getRequest(stream)
	require.NoError(t, err)

	// Send the second Ping with a longer deadline that stays alive.
	second := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), time.Second)
		second <- fn.NewT2(pong, err)
	}()
	request, err := getRequest(stream)
	require.NoError(t, err)

	// Let the first expire before answering the second.
	firstPong, firstErr := (<-first).Unpack()
	stream.pong(request.GetRequestId())

	// Assert only the intended caller expired and the other still succeeds.
	require.ErrorIs(t, firstErr, context.DeadlineExceeded)
	require.False(t, firstPong)
	secondPong, err := (<-second).Unpack()
	require.NoError(t, err)
	require.True(t, secondPong)
}

// TestIncorrectResponseRequestId verifies unknown responses cannot settle an
// RPC.
func TestIncorrectResponseRequestId(t *testing.T) {
	t.Parallel()

	// Arrange a caller that outlives the configured round-trip timeout.
	coordinator, stream, _ := setupSignCoordinator(t, 2, 2)

	// Send Ping asynchronously so this test can inject a mismatched reply.
	result := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), 3*time.Second)
		result <- fn.NewT2(pong, err)
	}()
	_, err := getRequest(stream)
	require.NoError(t, err)

	// Supply a response for a request that was never submitted.
	stream.pong(999)

	// Assert the real request times out rather than accepting that
	// response.
	resultPong, err := (<-result).Unpack()
	require.ErrorIs(t, err, ErrRequestTimeout)
	require.False(t, resultPong)
}

// TestSignerErrorResponse preserves signer-side application errors.
func TestSignerErrorResponse(t *testing.T) {
	t.Parallel()

	// Arrange an observed request whose backend will reject it.
	coordinator, stream, _ := setupSignCoordinator(t, 2, 2)

	// Send Ping asynchronously so this test can return a signer error.
	result := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), time.Second)
		result <- fn.NewT2(pong, err)
	}()
	request, err := getRequest(stream)
	require.NoError(t, err)

	// Deliver the wire error variant instead of a Pong response.
	stream.sendResponse(&watchonlyrpc.SignCoordinatorResponse{
		RefRequestId: request.GetRequestId(),
		SignResponseType: &watchonlyrpc.
			SignCoordinatorResponse_SignerError{
			SignerError: &watchonlyrpc.SignerError{
				Error: "mock error",
			},
		},
	})

	// Assert the caller sees the application error unchanged.
	resultPong, err := (<-result).Unpack()
	require.EqualError(t, err, "mock error")
	require.False(t, resultPong)
}

// TestStopCoordinator settles all outstanding requests and closes admission.
func TestStopCoordinator(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		// Arrange one active gated Send and a second caller blocked in
		// writer handoff so overlapping Stop calls test concurrent
		// shutdown and wake before the blocked writer returns.
		coordinator := NewSignCoordinator(2*time.Second, 3*time.Second)
		stream, runErr := setupNewStream(t, coordinator, 2, 1)
		gate := make(chan struct{})
		release := sync.OnceFunc(func() { close(gate) })
		defer release()
		stream.sendGate = gate

		first := make(chan fn.T2[bool, error], 1)
		go func() {
			pong, err := coordinator.Ping(
				t.Context(), 3*time.Second,
			)
			first <- fn.NewT2(pong, err)
		}()
		<-stream.sendStarted

		// Queue a second caller behind the blocked writer and wait
		// until it settles on conn.pending before starting Stop.
		second := make(chan fn.T2[bool, error], 1)
		go func() {
			pong, err := coordinator.Ping(
				t.Context(), 3*time.Second,
			)
			second <- fn.NewT2(pong, err)
		}()
		synctest.Wait()

		// Invoke two overlapping Stop calls concurrently while Send
		// stays held, then wait until both block on shutdown teardown.
		stop1 := make(chan struct{})
		go func() {
			defer close(stop1)
			coordinator.Stop()
		}()
		stop2 := make(chan struct{})
		go func() {
			defer close(stop2)
			coordinator.Stop()
		}()
		synctest.Wait()

		// Assert both callers and Run fail with ErrShuttingDown before
		// sendGate opens, and neither Stop returns while writeLoop is
		// blocked.
		require.ErrorIs(t, <-runErr, ErrShuttingDown)
		firstPong, err := (<-first).Unpack()
		require.ErrorIs(t, err, ErrShuttingDown)
		require.False(t, firstPong)
		secondPong, err := (<-second).Unpack()
		require.ErrorIs(t, err, ErrShuttingDown)
		require.False(t, secondPong)
		select {
		case <-stop1:
			require.FailNow(
				t, "first Stop returned before sendGate "+
					"opened",
			)

		case <-stop2:
			require.FailNow(
				t, "second Stop returned before sendGate "+
					"opened",
			)

		default:
		}

		// Open sendGate so writeLoop finishes and both Stop calls
		// return.
		release()
		<-stop1
		<-stop2

		pong, err := coordinator.Ping(t.Context(), time.Second)
		require.ErrorIs(t, err, ErrShuttingDown)
		require.False(t, pong)
	})
}

// TestRemoteSignerDisconnects preserves the configured reconnect wait timeout.
func TestRemoteSignerDisconnects(t *testing.T) {
	t.Parallel()

	// Arrange an in-flight safe RPC with a caller timeout beyond reconnect
	// waiting.
	coordinator, stream, runErr := setupSignCoordinator(t, 2, 1)

	// Send Ping asynchronously and observe it on the active stream.
	result := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), 5*time.Second)
		result <- fn.NewT2(pong, err)
	}()
	_, err := getRequest(stream)
	require.NoError(t, err)

	// Disconnect without providing a replacement signer.
	stream.Cancel()

	// Assert the stream closes and the caller reports connection timeout.
	require.ErrorIs(t, <-runErr, ErrStreamCanceled)
	resultPong, err := (<-result).Unpack()
	require.ErrorIs(t, err, ErrConnectTimeout)
	require.False(t, resultPong)
}

// TestWaitUntilConnectedNoTimeout preserves indefinite startup waiting at zero.
func TestWaitUntilConnectedNoTimeout(t *testing.T) {
	t.Parallel()

	// Arrange a disconnected coordinator with no internal connection
	// deadline.
	coordinator := NewSignCoordinator(time.Second, 0)
	t.Cleanup(coordinator.Stop)
	ctx, cancel := context.WithCancel(t.Context())
	result := make(chan error, 1)
	go func() {
		result <- coordinator.WaitUntilConnected(ctx)
	}()

	// Leave startup pending briefly, then explicitly cancel the caller.
	select {
	case err := <-result:
		require.FailNowf(
			t, "startup returned before connection or cancellation",
			"%v", err,
		)

	case <-time.After(50 * time.Millisecond):
	}
	cancel()

	// Assert zero startup timeout still honors explicit cancellation.
	require.ErrorIs(t, <-result, context.Canceled)
}

// TestRemoteSignerReconnectsDuringResponseWait retries a safe outstanding RPC.
func TestRemoteSignerReconnectsDuringResponseWait(t *testing.T) {
	t.Parallel()

	// Arrange a request already sent but not yet answered by the signer.
	coordinator, stream, runErr := setupSignCoordinator(t, 2, 1)

	// Send Ping asynchronously and wait for it to reach the stream.
	result := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), 3*time.Second)
		result <- fn.NewT2(pong, err)
	}()
	original, err := getRequest(stream)
	require.NoError(t, err)

	// Close the first stream and complete the retry on its replacement.
	stream.Cancel()
	require.ErrorIs(t, <-runErr, ErrStreamCanceled)
	replacement, _ := setupNewStream(t, coordinator, 2, 2)
	resent, err := getRequest(replacement)
	require.NoError(t, err)
	replacement.pong(resent.GetRequestId())

	// Assert retry gets a new ID and the original caller receives its
	// response.
	require.Equal(t, original.GetRequestId()+1, resent.GetRequestId())
	require.True(t, resent.GetPing())
	resultPong, err := (<-result).Unpack()
	require.NoError(t, err)
	require.True(t, resultPong)
}

// TestMuSig2RequestDoesNotRetryOnReconnect preserves stateful single-attempt
// calls.
func TestMuSig2RequestDoesNotRetryOnReconnect(t *testing.T) {
	t.Parallel()

	// Arrange a stateful MuSig2 call whose signer response will be lost.
	coordinator, stream, runErr := setupSignCoordinator(t, 2, 1)
	result := make(chan error, 1)
	go func() {
		_, err := coordinator.MuSig2CreateSession(
			t.Context(), &signrpc.MuSig2SessionRequest{},
		)
		result <- err
	}()
	request, err := getRequest(stream)
	require.NoError(t, err)
	require.NotNil(t, request.GetMuSig2SessionRequest())

	// Disconnect the first stream, then bring a new signer stream online.
	stream.Cancel()
	require.ErrorIs(t, <-runErr, ErrStreamCanceled)
	replacement, _ := setupNewStream(t, coordinator, 2, 2)

	// Assert the original call failed without replay; a control Ping must
	// be the next request the new signer observes.
	require.ErrorIs(t, <-result, ErrNotConnected)

	// Send a control Ping to verify the replacement stream is healthy.
	control := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), time.Second)
		control <- fn.NewT2(pong, err)
	}()
	request, err = getRequest(replacement)
	require.NoError(t, err)
	require.True(t, request.GetPing())
	replacement.pong(request.GetRequestId())
	controlPong, err := (<-control).Unpack()
	require.NoError(t, err)
	require.True(t, controlPong)
}

// TestRemoteSignerDisconnectsMidSend covers cancellation while Send is blocked.
func TestRemoteSignerDisconnectsMidSend(t *testing.T) {
	t.Parallel()

	// Arrange a stream whose transport Send has started but cannot yet
	// write.
	coordinator, stream, runErr := setupSignCoordinator(t, 2, 1)

	// Send Ping asynchronously so this test can cancel mid-Send.
	result := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), 3*time.Second)
		result <- fn.NewT2(pong, err)
	}()
	original := <-stream.sendStarted

	// Interrupt that Send and reconnect before answering the RPC.
	stream.Cancel()
	require.ErrorIs(t, <-runErr, ErrStreamCanceled)
	replacement, _ := setupNewStream(t, coordinator, 2, 2)
	resent, err := getRequest(replacement)
	require.NoError(t, err)
	replacement.pong(resent.GetRequestId())

	// Assert the safe request is retried on a fresh generation and ID.
	require.Greater(t, resent.GetRequestId(), original.GetRequestId())
	resultPong, err := (<-result).Unpack()
	require.NoError(t, err)
	require.True(t, resultPong)
}

// TestRemoteSignerReconnectsBeforeSend ignores late sends from an old
// generation.
func TestRemoteSignerReconnectsBeforeSend(t *testing.T) {
	t.Parallel()

	// Arrange a gate before bytes leave the old stream. Cleanup releases it
	// before joining the coordinator if any assertion aborts the test.
	coordinator, stream, runErr := setupSignCoordinator(t, 2, 1)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	stream.sendGate = gate

	// Send Ping asynchronously until the old writer blocks on the gate.
	result := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), 3*time.Second)
		result <- fn.NewT2(pong, err)
	}()
	original := <-stream.sendStarted

	// Cancel the old stream and replace the signer generation while the old
	// writer's sendGate remains blocked.
	stream.Cancel()
	require.ErrorIs(t, <-runErr, ErrStreamCanceled)
	replacement, _ := setupNewStream(t, coordinator, 3, 3)
	resent, err := getRequest(replacement)
	require.NoError(t, err)
	replacement.pong(resent.GetRequestId())
	release()

	// Assert the old completion cannot corrupt the replacement's request
	// state.
	require.Greater(t, resent.GetRequestId(), original.GetRequestId())
	resultPong, err := (<-result).Unpack()
	require.NoError(t, err)
	require.True(t, resultPong)

	// Send a follow-up control Ping on the replacement stream.
	control := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), time.Second)
		control <- fn.NewT2(pong, err)
	}()
	request, err := getRequest(replacement)
	require.NoError(t, err)
	replacement.pong(request.GetRequestId())
	controlPong, err := (<-control).Unpack()
	require.NoError(t, err)
	require.True(t, controlPong)
}

// mockDoneContext mocks Context.Done so concurrency tests can coordinate
// select entry points through testify expectations without storing a
// context.Context struct field.
type mockDoneContext struct {
	mock.Mock
}

// Deadline returns the arranged deadline for the mocked context.
func (c *mockDoneContext) Deadline() (time.Time, bool) {
	args := c.Called()
	deadline, _ := args.Get(0).(time.Time)

	return deadline, args.Bool(1)
}

// Done returns the arranged cancellation channel for this poll.
func (c *mockDoneContext) Done() <-chan struct{} {
	args := c.Called()
	ch, _ := args.Get(0).(<-chan struct{})

	return ch
}

// Err returns the arranged cancellation error for the mocked context.
func (c *mockDoneContext) Err() error {
	args := c.Called()

	return args.Error(0)
}

// Value returns the arranged value for key.
func (c *mockDoneContext) Value(key any) any {
	args := c.Called(key)

	return args.Get(0)
}

// TestDeliveredResponseSurvivesDisconnect verifies a valid response delivered
// just before stream closure still reaches the caller intact.
func TestDeliveredResponseSurvivesDisconnect(t *testing.T) {
	t.Parallel()

	// Arrange a coordinator and a valid MuSig2 session request paused right
	// before selecting on its response channel.
	coordinator, stream, runErr := setupSignCoordinator(t, 2, 2)
	priv1, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	priv2, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	allKeys := [][]byte{
		priv1.PubKey().SerializeCompressed(),
		priv2.PubKey().SerializeCompressed(),
	}
	combined, err := input.MuSig2CombineKeys(
		input.MuSig2Version100RC2,
		[]*btcec.PublicKey{priv1.PubKey(), priv2.PubKey()}, true,
		&input.MuSig2Tweaks{},
	)
	require.NoError(t, err)
	nonces, err := musig2.GenNonces(musig2.WithPublicKey(priv1.PubKey()))
	require.NoError(t, err)

	reqMsg := &signrpc.MuSig2SessionRequest{
		Version: signrpc.MuSig2Version_MUSIG2_VERSION_V100RC2,
		KeyLoc: &signrpc.KeyLocator{
			KeyFamily: 6,
			KeyIndex:  0,
		},
		AllSignerPubkeys: allKeys,
	}
	pausedBeforeResp := make(chan struct{})
	releaseCaller := make(chan struct{})
	release := sync.OnceFunc(func() { close(releaseCaller) })
	t.Cleanup(release)
	callCtx := &mockDoneContext{}
	t.Cleanup(func() {
		callCtx.AssertExpectations(t)
	})
	callCtx.On("Done").Return(t.Context().Done()).Times(3)
	callCtx.On("Done").Run(func(mock.Arguments) {
		close(pausedBeforeResp)
		<-releaseCaller
	}).Return(t.Context().Done()).Once()

	result := make(chan fn.T2[*signrpc.MuSig2SessionResponse, error], 1)
	go func() {
		resp, err := coordinator.MuSig2CreateSession(callCtx, reqMsg)
		result <- fn.NewT2(resp, err)
	}()
	req, err := getRequest(stream)
	require.NoError(t, err)
	<-pausedBeforeResp

	// Act by delivering a valid MuSig2 session reply and immediately
	// cancelling the stream before releasing the paused caller.
	sessionID := input.NewMuSig2SessionID(
		combined.FinalKey, nonces.PubNonce,
	)
	expectedResp := &signrpc.MuSig2SessionResponse{
		SessionId:         sessionID[:],
		CombinedKey:       schnorr.SerializePubKey(combined.FinalKey),
		LocalPublicNonces: nonces.PubNonce[:],
		Version:           signrpc.MuSig2Version_MUSIG2_VERSION_V100RC2,
	}
	stream.sendResponse(&watchonlyrpc.SignCoordinatorResponse{
		RefRequestId: req.GetRequestId(),
		SignResponseType: &watchonlyrpc.
			SignCoordinatorResponse_MuSig2SessionResponse{
			MuSig2SessionResponse: expectedResp,
		},
	})
	stream.Cancel()
	require.ErrorIs(t, <-runErr, ErrStreamCanceled)
	release()

	// Assert the resumed caller receives the pre-delivered session reply
	// intact rather than disconnect failure.
	resp, err := (<-result).Unpack()
	require.NoError(t, err)
	require.Equal(t, expectedResp.SessionId, resp.SessionId)
	require.Equal(t, expectedResp.CombinedKey, resp.CombinedKey)
	require.Equal(
		t, expectedResp.LocalPublicNonces, resp.LocalPublicNonces,
	)
	require.Equal(t, expectedResp.Version, resp.Version)
}

// TestDuplicateResponseIgnored verifies duplicate replies for a settled request
// are dropped cleanly and do not affect subsequent requests.
func TestDuplicateResponseIgnored(t *testing.T) {
	t.Parallel()

	// Arrange a stream for handshake, two Pings, and a duplicate.
	coordinator, stream, _ := setupSignCoordinator(t, 3, 4)

	first := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), time.Second)
		first <- fn.NewT2(pong, err)
	}()
	req1, err := getRequest(stream)
	require.NoError(t, err)
	stream.pong(req1.GetRequestId())
	firstPong, err := (<-first).Unpack()
	require.NoError(t, err)
	require.True(t, firstPong)

	// Act by injecting a duplicate reply for the already settled first ID,
	// then issuing a second Ping request.
	stream.pong(req1.GetRequestId())

	second := make(chan fn.T2[bool, error], 1)
	go func() {
		pong, err := coordinator.Ping(t.Context(), time.Second)
		second <- fn.NewT2(pong, err)
	}()
	req2, err := getRequest(stream)
	require.NoError(t, err)
	stream.pong(req2.GetRequestId())

	// Assert the duplicate did not block or interfere with the second Ping.
	secondPong, err := (<-second).Unpack()
	require.NoError(t, err)
	require.True(t, secondPong)
}

// TestCanceledCallKeepsWirePayload verifies that reusing a caller's request
// slice after cancellation cannot mutate an already-queued wire payload.
func TestCanceledCallKeepsWirePayload(t *testing.T) {
	t.Parallel()

	// Arrange a ready stream whose transport Send blocks behind a gate so
	// the caller cancels after writer handoff completes.
	coordinator, stream, _ := setupSignCoordinator(t, 2, 1)
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(release)
	stream.sendGate = gate
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	req := &signrpc.SignMessageReq{
		Msg: []byte("original"),
		KeyLoc: &signrpc.KeyLocator{
			KeyFamily: 6,
		},
	}
	result := make(chan error, 1)

	// Act by cancelling the caller after writer handoff, mutating req.Msg,
	// and letting the writer serialize the queued wire payload.
	go func() {
		_, err := coordinator.SignMessage(ctx, req)
		result <- err
	}()
	<-stream.sendStarted
	cancel()
	require.ErrorIs(t, <-result, context.Canceled)
	copy(req.Msg, "modified")
	release()

	message, err := getRequest(stream)
	require.NoError(t, err)
	encoded, err := proto.Marshal(message)
	require.NoError(t, err)

	// Assert that the serialized payload still holds the original bytes.
	var decoded watchonlyrpc.SignCoordinatorRequest
	require.NoError(t, proto.Unmarshal(encoded, &decoded))
	require.Equal(
		t, "original", string(decoded.GetSignMessageReq().GetMsg()),
	)
}

// TestRemoteSignerSecondRun verifies a competing Run is rejected during
// handshake while the first stream remains attached.
func TestRemoteSignerSecondRun(t *testing.T) {
	t.Parallel()

	// Arrange an admitted stream held before its registration Send.
	coordinator := NewSignCoordinator(time.Second, time.Second)
	t.Cleanup(coordinator.Stop)
	stream := newMockSCStream(t, 2, 3)
	firstErr := make(chan error, 1)
	go func() {
		firstErr <- coordinator.Run(stream)
		stream.Cancel()
	}()
	stream.sendResponse(&watchonlyrpc.SignCoordinatorResponse{
		RefRequestId: handshakeRequestID,
		SignResponseType: &watchonlyrpc.
			SignCoordinatorResponse_SignerRegistration{
			SignerRegistration: &watchonlyrpc.SignerRegistration{
				RegistrationChallenge: make([]byte, 32),
				RegistrationInfo:      RegistrationVersion,
			},
		},
	})

	// Act by launching a competing Run while the first stream is attached.
	competing := &mockSCStream{}
	t.Cleanup(func() {
		competing.AssertExpectations(t)
	})
	err := coordinator.Run(competing)

	// Assert exclusive admission and then finish the original stream.
	require.ErrorIs(t, err, ErrMultipleConnections)
	_, err = getRequest(stream)
	require.NoError(t, err)
	ping, err := getRequest(stream)
	require.NoError(t, err)
	require.True(t, ping.GetPing())
	stream.pong(ping.GetRequestId())
	require.NoError(t, coordinator.WaitUntilConnected(t.Context()))
	stream.Cancel()
	require.ErrorIs(t, <-firstErr, ErrStreamCanceled)
}

// TestWaitUntilConnectedSurvivesFailedHandshake verifies pre-registered
// startup waiters remain open across a failed handshake and succeed on the next
// valid stream.
func TestWaitUntilConnectedSurvivesFailedHandshake(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		// Arrange a coordinator and park a public WaitUntilConnected
		// call on its readiness select before any stream connects.
		coordinator := NewSignCoordinator(
			50*time.Millisecond, 2*time.Second,
		)
		t.Cleanup(coordinator.Stop)
		waitErr := make(chan error, 1)
		go func() {
			waitErr <- coordinator.WaitUntilConnected(t.Context())
		}()
		synctest.Wait()

		// Act by running a stalled stream 1 until handshake timeout
		// expires without ever closing readiness.
		stream1 := newMockSCStream(t, 0, 1)
		err := coordinator.Run(stream1)
		stream1.Cancel()
		synctest.Wait()

		// Assert handshake fails with DeadlineExceeded while the same
		// pre-registered WaitUntilConnected waiter stays blocked.
		require.ErrorIs(t, err, context.DeadlineExceeded)
		select {
		case err := <-waitErr:
			require.FailNowf(
				t, "WaitUntilConnected settled early",
				"%v", err,
			)

		default:
		}

		// Act by connecting a valid replacement stream through the
		// public handshake sequence.
		stream2, _ := setupNewStream(t, coordinator, 1, 1)

		// Assert the original pre-registered waiter resolves cleanly
		// once stream 2 publishes readiness.
		require.NoError(t, <-waitErr)
		stream2.Cancel()
	})
}

// TestStalledSendTimeout verifies both caller deadline and coordinator request
// timeout expire pre-handoff while the writer is blocked on an active stream.
func TestStalledSendTimeout(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name           string
		requestTimeout time.Duration
		callTimeout    time.Duration
		wantErr        error
	}{
		{
			name:           "caller deadline shorter than timeout",
			requestTimeout: time.Second,
			callTimeout:    40 * time.Millisecond,
			wantErr:        context.DeadlineExceeded,
		},
		{
			name:           "request timeout shorter than deadline",
			requestTimeout: 40 * time.Millisecond,
			callTimeout:    time.Second,
			wantErr:        ErrRequestTimeout,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange a stream whose writer is gated on a prior
			// request before submitting the timed call.
			coordinator := NewSignCoordinator(
				tc.requestTimeout, time.Second,
			)
			t.Cleanup(coordinator.Stop)
			stream, _ := setupNewStream(t, coordinator, 2, 1)
			gate := make(chan struct{})
			release := sync.OnceFunc(func() { close(gate) })
			t.Cleanup(release)
			stream.sendGate = gate

			go func() {
				_, _ = coordinator.Ping(
					t.Context(), time.Second,
				)
			}()
			<-stream.sendStarted

			// Act while the writer stays blocked on gate.
			pong, err := coordinator.Ping(
				t.Context(), tc.callTimeout,
			)

			// Assert the expected deadline source while gated.
			require.ErrorIs(t, err, tc.wantErr)
			require.False(t, pong)
		})
	}
}

// TestSignCoordinatorIgnoreStaleMarkStreamReady verifies stale or nil
// markStreamReadyReq requests do not open readiness or panic after readiness.
func TestSignCoordinatorIgnoreStaleMarkStreamReady(t *testing.T) {
	t.Parallel()

	// Arrange a coordinator with no active stream and a detached streamConn
	// representing a stale connection.
	coordinator := NewSignCoordinator(time.Second, time.Second)
	t.Cleanup(coordinator.Stop)
	staleConn := &streamConn{
		done: make(chan struct{}),
	}

	// Act by sending a readiness mark for the detached connection before
	// any active stream is registered.
	readyDone := make(chan struct{})
	err := coordinator.sendReq(t.Context(), markStreamReadyReq{
		conn: staleConn,
		done: readyDone,
	})
	require.NoError(t, err)
	<-readyDone

	// Assert readiness remains unclosed when WaitUntilConnected is polled.
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	require.ErrorIs(
		t, coordinator.WaitUntilConnected(ctx),
		context.DeadlineExceeded,
	)

	// Arrange an active stream through setupNewStream so readiness opens.
	stream, _ := setupNewStream(t, coordinator, 1, 1)
	require.NoError(t, coordinator.WaitUntilConnected(t.Context()))

	// Act by sending additional stale and nil markStreamReadyReq requests
	// after the active stream is already ready.
	for _, conn := range []*streamConn{staleConn, nil} {
		done := make(chan struct{})
		err := coordinator.sendReq(t.Context(), markStreamReadyReq{
			conn: conn,
			done: done,
		})
		require.NoError(t, err)
		<-done
	}

	// Assert readiness remains open and stream cancellation exits cleanly.
	require.NoError(t, coordinator.WaitUntilConnected(t.Context()))
	stream.Cancel()
}

// TestRemoteSignerReadinessConfirmation verifies WaitUntilConnected stays
// blocked after registration complete until the signer answers the readiness
// Ping.
func TestRemoteSignerReadinessConfirmation(t *testing.T) {
	t.Parallel()

	// Arrange an admitted stream whose handshake completes registration but
	// initially withholds the readiness Pong.
	coordinator := NewSignCoordinator(time.Second, time.Second)
	t.Cleanup(coordinator.Stop)
	stream := newMockSCStream(t, 2, 3)
	runErr := make(chan error, 1)
	go func() {
		runErr <- coordinator.Run(stream)
		stream.Cancel()
	}()
	stream.sendResponse(&watchonlyrpc.SignCoordinatorResponse{
		RefRequestId: handshakeRequestID,
		SignResponseType: &watchonlyrpc.
			SignCoordinatorResponse_SignerRegistration{
			SignerRegistration: &watchonlyrpc.SignerRegistration{
				RegistrationChallenge: make([]byte, 32),
				RegistrationInfo:      RegistrationVersion,
			},
		},
	})

	// Act by consuming registration complete and readiness Ping, then
	// polling WaitUntilConnected before sending Pong.
	registration, err := getRequest(stream)
	require.NoError(t, err)
	require.NotNil(t, registration.GetRegistrationResponse())
	ping, err := getRequest(stream)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	err = coordinator.WaitUntilConnected(ctx)

	// Assert readiness remains closed until the matching Pong arrives.
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.Equal(t, handshakeRequestID, ping.GetRequestId())
	require.True(t, ping.GetPing())
	stream.pong(ping.GetRequestId())
	require.NoError(t, coordinator.WaitUntilConnected(t.Context()))
	stream.Cancel()
	require.ErrorIs(t, <-runErr, ErrStreamCanceled)
}

// TestRemoteSignerRegistrationExchangesLndVersion verifies the coordinator
// accepts a compatible registration carrying a differing peer lnd_version and
// returns its own build version in RegistrationComplete.
func TestRemoteSignerRegistrationExchangesLndVersion(t *testing.T) {
	t.Parallel()

	// Arrange an incoming stream presenting a differing lnd_version under
	// the supported protocol version.
	coordinator := NewSignCoordinator(time.Second, time.Second)
	t.Cleanup(coordinator.Stop)
	stream := newMockSCStream(t, 2, 3)
	runErr := make(chan error, 1)
	go func() {
		runErr <- coordinator.Run(stream)
		stream.Cancel()
	}()
	stream.sendResponse(&watchonlyrpc.SignCoordinatorResponse{
		RefRequestId: handshakeRequestID,
		SignResponseType: &watchonlyrpc.
			SignCoordinatorResponse_SignerRegistration{
			SignerRegistration: &watchonlyrpc.SignerRegistration{
				RegistrationChallenge: make([]byte, 32),
				RegistrationInfo:      RegistrationVersion,
				LndVersion:            "0.20.0-beta",
			},
		},
	})

	// Act by verifying the coordinator's RegistrationComplete carries its
	// build version and answering the readiness Ping.
	registration, err := getRequest(stream)
	require.NoError(t, err)
	complete := registration.GetRegistrationResponse().
		GetRegistrationComplete()
	require.NotNil(t, complete)
	require.Equal(t, build.Version(), complete.GetLndVersion())

	ping, err := getRequest(stream)
	require.NoError(t, err)
	require.True(t, ping.GetPing())
	stream.pong(ping.GetRequestId())

	// Assert readiness publishes cleanly without failing on binary version.
	require.NoError(t, coordinator.WaitUntilConnected(t.Context()))
	stream.Cancel()
	require.ErrorIs(t, <-runErr, ErrStreamCanceled)
}
