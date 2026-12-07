package rpcwallet

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"math"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/build"
	"github.com/lightningnetwork/lnd/cert"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/signrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lnrpc/watchonlyrpc"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
)

var (
	// ErrStreamCanceled is returned when the mock stream is canceled by the
	// remote signer client.
	ErrStreamCanceled = errors.New("stream canceled")

	// ErrMockResponseErr is a mock error that is returned by the mock
	// signer server.
	ErrMockResponseErr = errors.New("mock response error")

	// ErrStreamError is returned when the mock stream creation fails.
	ErrStreamError = errors.New("stream creation error")
)

// mockStreamFeeder arranges each connection attempt before the client starts.
// streamCreated publishes the current stream to the owning test goroutine.
type mockStreamFeeder struct {
	mock.Mock
	stream        *mockStream
	streamCreated chan error
	quit          chan struct{}
}

// newMockStreamFeeder gives the test one expectation check and one Stop call.
func newMockStreamFeeder(t *testing.T) *mockStreamFeeder {
	t.Helper()
	feeder := &mockStreamFeeder{
		streamCreated: make(chan error),
		quit:          make(chan struct{}),
	}
	feeder.On("Stop").Run(func(mock.Arguments) {
		close(feeder.quit)
	}).Return().Once()
	t.Cleanup(func() {
		feeder.AssertExpectations(t)
	})

	return feeder
}

// expectStream arranges one successful connection and its bounded wire calls.
// Preparing the stream here keeps expectations in Arrange, including
// reconnects. The returned mock allows additional expectations before Start.
func (msf *mockStreamFeeder) expectStream(t *testing.T,
	sends, requests int) *mockStream {

	t.Helper()
	_, tlsCtx := remoteSignerTLSContexts(t)
	ctx, cancel := context.WithCancel(tlsCtx)
	t.Cleanup(cancel)
	stream := newMockStream(t, ctx, sends, requests)
	connection := NewStream(stream, func() error {
		cancel()

		return nil
	})
	msf.On("GetStream", mock.Anything).Run(func(args mock.Arguments) {
		caller, _ := args.Get(0).(context.Context)
		// The rendezvous publishes this generation before the test uses
		// its channels. Client cancellation always releases the
		// callback.
		msf.stream = stream
		select {
		case msf.streamCreated <- nil:

		case <-caller.Done():

		case <-msf.quit:
		}
	}).Return(connection, nil).Once()

	return stream
}

// expectStreamFailures arranges the exact failed attempts in the backoff test.
func (msf *mockStreamFeeder) expectStreamFailures(attempts int) {
	msf.On("GetStream", mock.Anything).Run(func(args mock.Arguments) {
		ctx, _ := args.Get(0).(context.Context)
		select {
		case msf.streamCreated <- ErrStreamError:

		case <-ctx.Done():

		case <-msf.quit:
		}
	}).Return((*Stream)(nil), ErrStreamError).Times(attempts)
}

// GetStream returns the generation selected by the test's Arrange expectations.
func (msf *mockStreamFeeder) GetStream(ctx context.Context) (*Stream, error) {
	args := msf.Called(ctx)
	stream, _ := args.Get(0).(*Stream)

	return stream, args.Error(1)
}

// Stop records the single client shutdown before releasing fixture waiters.
func (msf *mockStreamFeeder) Stop() {
	msf.Called()
}

// Compile-time checks keep the fixtures on the actual transport interfaces.
var _ SignCoordinatorStreamFeeder = (*mockStreamFeeder)(nil)
var _ StreamClient = (*mockStream)(nil)

// mockStream keeps channel rendezvous in Arrange callbacks, with one reader and
// one writer returning only their mock expectation results.
type mockStream struct {
	mock.Mock
	sendChan    chan *watchonlyrpc.SignCoordinatorResponse
	recvChan    chan *watchonlyrpc.SignCoordinatorRequest
	recvErrChan chan error
	sendEntered chan struct{}
	recvEntered chan struct{}
	done        <-chan struct{}
}

// newMockStream arranges the exact Send and Recv call counts the test drives.
func newMockStream(t *testing.T, ctx context.Context,
	sends, requests int) *mockStream {

	t.Helper()
	stream := &mockStream{
		sendChan:    make(chan *watchonlyrpc.SignCoordinatorResponse),
		recvChan:    make(chan *watchonlyrpc.SignCoordinatorRequest),
		recvErrChan: make(chan error),
		sendEntered: make(chan struct{}, max(sends, 1)),
		recvEntered: make(chan struct{}, max(requests, 1)),
		done:        ctx.Done(),
	}
	t.Cleanup(func() {
		stream.AssertExpectations(t)
	})
	// Context reads are immutable transport access, not a business-call
	// count. Send/Recv expectations enforce the exact protocol traffic.
	stream.On("Context").Return(ctx).Maybe()
	if sends > 0 {
		send := stream.On("Send", mock.Anything).Return(nil)
		if sends == 1 {
			send.Once()
		} else {
			send.Times(sends)
		}
		send.Run(func(args mock.Arguments) {
			stream.sendEntered <- struct{}{}
			response, _ := args.Get(0).(*watchonlyrpc.
				SignCoordinatorResponse)
			var err error
			select {
			case <-ctx.Done():
				err = ErrStreamCanceled

			case stream.sendChan <- response:
			}
			// Writes are serialized, so Called returns this
			// invocation's result through the existing mock.Call
			// return mechanism.
			send.Return(err)
		})
	}
	if requests > 0 {
		recv := stream.On("Recv").Return(nil, nil)
		if requests == 1 {
			recv.Once()
		} else {
			recv.Times(requests)
		}
		recv.Run(func(mock.Arguments) {
			stream.recvEntered <- struct{}{}
			var request *watchonlyrpc.SignCoordinatorRequest
			var err error
			select {
			case request = <-stream.recvChan:

			case err = <-stream.recvErrChan:

			case <-ctx.Done():
				err = ErrStreamCanceled
			}
			// One stream reader owns these dynamic channel results;
			// they remain mock return values rather than fake
			// methods.
			recv.Return(request, err)
		})
	}

	return stream
}

// waitSend blocks until at least one Send call enters the mock transport.
func (ms *mockStream) waitSend(t *testing.T) {
	t.Helper()

	select {
	case <-ms.sendEntered:

	case <-time.After(2 * time.Second):
		require.FailNow(t, "timed out waiting for mock stream Send")
	}
}

// waitRecv blocks until count Recv calls have entered the mock transport.
func (ms *mockStream) waitRecv(t *testing.T, count int) {
	t.Helper()

	for range count {
		select {
		case <-ms.recvEntered:

		case <-time.After(2 * time.Second):
			require.FailNow(
				t, "timed out waiting for mock stream Recv",
			)
		}
	}
}

// Send returns the arranged result of writing this response to the peer.
func (ms *mockStream) Send(
	response *watchonlyrpc.SignCoordinatorResponse) error {

	args := ms.Called(response)

	return args.Error(0)
}

// Recv returns the arranged request or stream error from the peer.
func (ms *mockStream) Recv() (*watchonlyrpc.SignCoordinatorRequest, error) {
	args := ms.Called()
	request, _ := args.Get(0).(*watchonlyrpc.SignCoordinatorRequest)

	return request, args.Error(1)
}

// recvRequest delivers peer traffic without bypassing the arranged Recv call.
func (ms *mockStream) recvRequest(
	req *watchonlyrpc.SignCoordinatorRequest) error {

	select {
	case ms.recvChan <- req:
		return nil

	case <-ms.done:
		return ErrStreamCanceled
	}
}

// recvErr fails the waiting transport read without calling the client directly.
func (ms *mockStream) recvErr(err error) error {
	select {
	case ms.recvErrChan <- err:
		return nil

	case <-ms.done:
		return ErrStreamCanceled
	}
}

// handleHandshake simulates the handshake procedure between the remote signer
// client and the watch-only node.
func (ms *mockStream) handleHandshake(t *testing.T) error {
	var resp *watchonlyrpc.SignCoordinatorResponse

	// Wait for the handshake init from the remote signer client.
	select {
	case <-ms.done:
		// If the context is canceled, we return an error to indicate
		// that the stream has been canceled.
		return ErrStreamCanceled
	case resp = <-ms.sendChan:
	}

	require.Equal(t, handshakeRequestID, resp.GetRefRequestId())
	require.NotEmpty(t, resp.GetSignerRegistration())
	require.Equal(
		t, build.Version(),
		resp.GetSignerRegistration().GetLndVersion(),
	)

	proof, err := RegistrationProof(
		ms.Context(),
		resp.GetSignerRegistration().GetRegistrationChallenge(),
		RegistrationVersion,
	)
	require.NoError(t, err)

	complete := &watchonlyrpc.RegistrationResponse_RegistrationComplete{
		RegistrationComplete: &watchonlyrpc.RegistrationComplete{
			Signature:        proof,
			RegistrationInfo: RegistrationVersion,
			LndVersion:       build.Version(),
		},
	}

	rType := &watchonlyrpc.SignCoordinatorRequest_RegistrationResponse{
		RegistrationResponse: &watchonlyrpc.RegistrationResponse{
			RegistrationResponseType: complete,
		},
	}

	// Send a message to the client to simulate that the watch-only node has
	// accepted the registration and that it's completed.
	regCompleteMsg := &watchonlyrpc.SignCoordinatorRequest{
		RequestId:       handshakeRequestID,
		SignRequestType: rType,
	}

	return ms.recvRequest(regCompleteMsg)
}

// Header requires an explicit expectation for gRPC metadata access.
func (ms *mockStream) Header() (metadata.MD, error) {
	args := ms.Called()
	header, _ := args.Get(0).(metadata.MD)

	return header, args.Error(1)
}

// SendMsg rejects an unexpected generic gRPC write.
func (ms *mockStream) SendMsg(msg any) error {
	args := ms.Called(msg)

	return args.Error(0)
}

// Trailer returns metadata only when the test has arranged it.
func (ms *mockStream) Trailer() metadata.MD {
	args := ms.Called()
	trailer, _ := args.Get(0).(metadata.MD)

	return trailer
}

// CloseSend requires an explicit expectation for a half-close.
func (ms *mockStream) CloseSend() error {
	args := ms.Called()

	return args.Error(0)
}

// RecvMsg rejects an unexpected generic gRPC read.
func (ms *mockStream) RecvMsg(msg any) error {
	args := ms.Called(msg)

	return args.Error(0)
}

// Context returns the immutable transport context prepared in Arrange.
func (ms *mockStream) Context() context.Context {
	args := ms.Called()
	ctx, _ := args.Get(0).(context.Context)

	return ctx
}

// newTestRemoteSignerClient creates a new outbound remote signer client
// instance for testing purposes, and inserts the passed streamFeeder together
// with a mock sub-servers into the created instance.
func newTestRemoteSignerClient(t *testing.T,
	streamFeeder *mockStreamFeeder, handshake bool) *OutboundClient {

	return newTestRemoteSignerClientWithTimeout(
		t, streamFeeder, handshake, 1*time.Second,
	)
}

// newTestRemoteSignerClientWithTimeout creates a test OutboundClient with an
// explicit requestTimeout and optional initial handshake completion.
func newTestRemoteSignerClientWithTimeout(t *testing.T,
	streamFeeder *mockStreamFeeder, handshake bool,
	requestTimeout time.Duration) *OutboundClient {

	wallet := &mockWalletKitServer{}
	signer := &mockSignerServer{}
	// The fixture owns verification so callers never duplicate
	// expectations.
	t.Cleanup(func() {
		signer.AssertExpectations(t)
	})
	client, err := NewOutboundClient(
		wallet, signer, streamFeeder,
		requestTimeout,
	)
	require.NoError(t, err)
	require.NoError(t, client.Start(t.Context()))

	// We expect the remote signer client attempt to create a stream during
	// the start up. So if the stream feeder is configured to succeed, we
	// need to handle the handshake procedure to finalize the stream set up.
	if handshake {
		// Wait for the stream to be created.
		err := <-streamFeeder.streamCreated
		require.NoError(t, err)

		err = streamFeeder.stream.handleHandshake(t)
		require.NoError(t, err)
	}

	return client
}

// TestPingResponse tests that we can send a ping request to the remote signer
// client, and that it will respond with a pong.
func TestPingResponse(t *testing.T) {
	t.Parallel()

	// Arrange the exact connection and wire traffic before starting the
	// client; fixture cleanup verifies each mock once after shutdown.
	mockFeeder := newMockStreamFeeder(t)
	mockFeeder.expectStream(t, 2, 3)

	client := newTestRemoteSignerClient(t, mockFeeder, true)
	defer func() {
		// Ensure that the remote signer client is stopped successfully
		// after the test.
		require.NoError(t, client.Stop())
	}()

	// create the ping request.
	pingReq := &watchonlyrpc.SignCoordinatorRequest_Ping{
		Ping: true,
	}

	requestID := uint64(2)

	req := &watchonlyrpc.SignCoordinatorRequest{
		RequestId:       requestID,
		SignRequestType: pingReq,
	}

	// Act by delivering one Ping through the arranged transport reader.
	err := mockFeeder.stream.recvRequest(req)
	require.NoError(t, err)

	// Wait for the response from the remote signer client.
	resp := <-mockFeeder.stream.sendChan

	// Assert the serialized writer returns a Pong for that request ID, and
	// wait until the reader enters its terminal Recv before Stop.
	require.Equal(t, requestID, resp.GetRefRequestId())
	require.True(t, resp.GetPong())
	mockFeeder.stream.waitRecv(t, 3)
}

// TestMultiplePingResponses tests that we can send multiple ping requests to
// the remote signer client, and that it will respond with a pong for each
// request.
func TestMultiplePingResponses(t *testing.T) {
	t.Parallel()

	// Arrange the exact connection and wire traffic before starting the
	// client; fixture cleanup verifies each mock once after shutdown.
	mockFeeder := newMockStreamFeeder(t)
	mockFeeder.expectStream(t, 3, 4)

	client := newTestRemoteSignerClient(t, mockFeeder, true)
	defer func() {
		// Ensure that the remote signer client is stopped successfully
		// after the test.
		require.NoError(t, client.Stop())
	}()

	// Create the first ping request.
	pingReq := &watchonlyrpc.SignCoordinatorRequest_Ping{
		Ping: true,
	}

	requestID1 := uint64(2)

	req1 := &watchonlyrpc.SignCoordinatorRequest{
		RequestId:       requestID1,
		SignRequestType: pingReq,
	}

	// Act by delivering Pings sequentially through the transport reader.
	err := mockFeeder.stream.recvRequest(req1)
	require.NoError(t, err)

	// Wait for the first response from the remote signer client.
	resp1 := <-mockFeeder.stream.sendChan

	// Ensure that the response contains the correct request ID and that
	// it's a pong response.
	require.Equal(t, requestID1, resp1.GetRefRequestId())
	require.True(t, resp1.GetPong())

	// Create the second ping request.
	requestID2 := uint64(3)

	req2 := &watchonlyrpc.SignCoordinatorRequest{
		RequestId:       requestID2,
		SignRequestType: pingReq,
	}

	// Send the second request to the remote signer client.
	err = mockFeeder.stream.recvRequest(req2)
	require.NoError(t, err)

	// Wait for the second response from the remote signer client.
	resp2 := <-mockFeeder.stream.sendChan

	// Assert the second Pong preserves its distinct ID, and wait until
	// the reader enters its terminal Recv before Stop.
	require.Equal(t, requestID2, resp2.GetRefRequestId())
	require.True(t, resp2.GetPong())
	mockFeeder.stream.waitRecv(t, 4)
}

// TestStreamRecvErrorHandling tests that the remote signer client will cancel
// the stream if an error is received over the stream.Recv() method.
// The remote signer client should then proceed to retry to create a new stream.
func TestStreamRecvErrorHandling(t *testing.T) {
	t.Parallel()

	// Arrange the exact connection and wire traffic before starting the
	// client; fixture cleanup verifies each mock once after shutdown.
	msf := newMockStreamFeeder(t)
	msf.expectStream(t, 1, 2)
	next := msf.expectStream(t, 1, 0)

	client := newTestRemoteSignerClient(t, msf, true)
	defer func() {
		// Ensure that the remote signer client is stopped successfully
		// after the test.
		require.NoError(t, client.Stop())
	}()

	// Fetch the stream context before the stream is canceled.
	streamCtx := msf.stream.Context()

	// Act by failing the entered transport read, without calling client
	// reconnect internals or changing the already arranged replacement.
	err := msf.stream.recvErr(ErrStreamCanceled)
	require.NoError(t, err)

	// Assert the old stream is cancelled and the prearranged replacement is
	// requested, exposing reconnect only through the transport boundary.
	<-streamCtx.Done()

	// Now we expect the remote signer client to retry to create a new
	// stream. We therefore ensure that the stream creation has been
	// attempted successfully and entered handshake Send before Stop.
	err = <-msf.streamCreated
	require.NoError(t, err)
	next.waitSend(t)
}

// TestResponseError tests that the remote signer client will return a
// SignerError if it cannot process a received request.
func TestResponseError(t *testing.T) {
	t.Parallel()

	// Arrange the exact connection and wire traffic before starting the
	// client; fixture cleanup verifies each mock once after shutdown.
	msf := newMockStreamFeeder(t)
	msf.expectStream(t, 2, 3)

	client := newTestRemoteSignerClient(t, msf, true)
	defer func() {
		// Ensure that the remote signer client is stopped successfully
		// after the test.
		require.NoError(t, client.Stop())
	}()

	// Create a SignMessage request. As the remote signer client has an
	// mockSignerServer instance as the signrpc server, this request will
	// thrown an error when the signer server processes it.
	signMessageReq := &watchonlyrpc.SignCoordinatorRequest_SignMessageReq{
		SignMessageReq: &signrpc.SignMessageReq{},
	}

	requestID := uint64(2)

	req := &watchonlyrpc.SignCoordinatorRequest{
		RequestId:       requestID,
		SignRequestType: signMessageReq,
	}

	// Arrange the one backend failure that the stream must report to its
	// peer.
	backend, ok := client.signerServer.(*mockSignerServer)
	require.True(t, ok)
	backend.On(
		"SignMessage", mock.Anything, signMessageReq.SignMessageReq,
	).Return((*signrpc.SignMessageResp)(nil), ErrMockResponseErr).Once()

	// Act by sending the request through the running stream, not the
	// backend.
	err := msf.stream.recvRequest(req)
	require.NoError(t, err)

	// Wait for the response from the remote signer client.
	resp := <-msf.stream.sendChan

	// Assert the wire error retains its request ID and backend failure
	// text.
	require.Equal(t, requestID, resp.GetRefRequestId())

	// The response should be a SignerError, as the request could not be
	// processed.
	signErr := resp.GetSignerError()
	require.NotNil(t, signErr)

	// The error should contain the error message that was returned by the
	// mock signer server. Wait for the reader's terminal Recv before Stop.
	require.Contains(t, signErr.GetError(), ErrMockResponseErr.Error())
	msf.stream.waitRecv(t, 3)
}

// TestStreamCreationBackoff tests that the client will retry to create a stream
// if the stream creation fails, and that the backoff duration before retrying
// to set up the stream again increases with each failed attempt.
func TestStreamCreationBackoff(t *testing.T) {
	t.Parallel()

	// Arrange the exact connection and wire traffic before starting the
	// client; fixture cleanup verifies each mock once after shutdown.
	msf := newMockStreamFeeder(t)
	msf.expectStreamFailures(4)
	msf.expectStream(t, 1, 2)
	next := msf.expectStream(t, 1, 0)

	client := newTestRemoteSignerClient(t, msf, false)
	defer func() {
		// Ensure that the remote signer client is stopped successfully
		// after the test.
		require.NoError(t, client.Stop())
	}()

	// For testing purposes, we set the max retry timeout to a value that
	// ensures that the retry timeout will be capped on the fourth backoff.
	client.maxRetryTimeout = defaultRetryTimeout * 3

	// Act by observing the four arranged connection failures. Their
	// timestamps expose the public retry backoff before either success.
	err := <-msf.streamCreated
	require.Equal(t, ErrStreamError, err)

	lastStreamCreationAttempt := time.Now()

	// The first time the client fails to set up a stream, we expect that
	// the client will retry to create the stream after the default retry
	// timeout, without any multiplied backoff. Once that happens, the
	// streamCreated channel should receive the ErrStreamError.
	err = <-msf.streamCreated
	require.Equal(t, ErrStreamError, err)

	// Assert each measured interval follows the configured backoff. We
	// allow a small margin of error (100ms) on the range bound to account
	// for the time it takes to execute the test code. We also allow a small
	// margin of error (10ms) on the lower bound to account for the time the
	// code execution takes between the creation of the stream, and when
	// retryBackoff is set.
	retryBackoff := time.Since(lastStreamCreationAttempt)
	expectedBackoff := time.Duration(float64(defaultRetryTimeout) *
		math.Pow(float64(retryMultiplier), 0))
	require.GreaterOrEqual(
		t, retryBackoff, expectedBackoff-10*time.Millisecond,
	)
	require.LessOrEqual(
		t, retryBackoff, expectedBackoff+100*time.Millisecond,
	)

	// Reset the last attempt time, so we can check the next retry.
	lastStreamCreationAttempt = time.Now()

	// Now let's wait until the client retries to create the stream again.
	// This time we expect that a multiplier of retryMultiplier^1 has been
	// applied to the backoff duration.
	err = <-msf.streamCreated
	require.Equal(t, ErrStreamError, err)

	// Verify that the retry backoff is within the expected range, with the
	// multiplier applied.
	retryBackoff = time.Since(lastStreamCreationAttempt)

	// The second backoff should have the multiplier applied once, therefore
	// the multiplier raised to the power of 1.
	expectedBackoff = time.Duration(float64(defaultRetryTimeout) *
		math.Pow(float64(retryMultiplier), 1))

	// Verify that the retry backoff is within the expected range.
	require.GreaterOrEqual(
		t, retryBackoff, expectedBackoff-10*time.Millisecond,
	)
	require.LessOrEqual(
		t, retryBackoff, expectedBackoff+100*time.Millisecond,
	)

	// Reset the last attempt time, so that we can check that the retry
	// timeout correctly gets multiplied again.
	lastStreamCreationAttempt = time.Now()

	// Now let's wait until the client retries to create the stream again.
	// This time we expect that a multiplier of retryMultiplier^2 has been
	// applied to the backoff duration.
	err = <-msf.streamCreated
	require.Equal(t, ErrStreamError, err)

	// Verify that the retry backoff is within the expected range, with the
	// multiplier applied.
	retryBackoff = time.Since(lastStreamCreationAttempt)

	// The third backoff should have the multiplier applied twice, therefore
	// the multiplier raised to the power of 2.
	expectedBackoff = time.Duration(float64(defaultRetryTimeout) *
		math.Pow(float64(retryMultiplier), 2))

	// Verify that the retry backoff is within the expected range.
	require.GreaterOrEqual(
		t, retryBackoff, expectedBackoff-10*time.Millisecond,
	)
	require.LessOrEqual(
		t, retryBackoff, expectedBackoff+100*time.Millisecond,
	)

	// The next arranged attempt succeeds. Completing its handshake resets
	// the retry delay without changing any expectations during Act.

	// Reset the last attempt time, so we can check the next retry.
	lastStreamCreationAttempt = time.Now()

	// Now let's wait until the client retries to create the stream again.
	// Even though the creation will succeed, it'll still take the expected
	// backoff time before the client attempts to make the successful stream
	// creation. However, since we capped the maximum retry timeout, and
	// this was the third time the retry timeout was multiplied, the maximum
	// retry timeout should have been reached. Therefore, we expect the
	// retry timeout to be set to client.maxRetryTimeout.
	err = <-msf.streamCreated

	// We expect the stream creation to succeed this time.
	require.NoError(t, err)

	// Verify that the retry backoff is within the expected range, with the
	// multiplier applied.
	retryBackoff = time.Since(lastStreamCreationAttempt)

	// The fourth backoff should have the multiplier applied three times,
	// which would result in a backoff larger than the client’s
	// maxRetryTimeout. Therefore, the backoff should have been capped at
	// the client’s maxRetryTimeout.
	expectedBackoff = client.maxRetryTimeout

	// Verify that the retry backoff was capped.
	require.GreaterOrEqual(
		t, retryBackoff, expectedBackoff-10*time.Millisecond,
	)
	require.LessOrEqual(
		t, retryBackoff, expectedBackoff+100*time.Millisecond,
	)

	// As the steam creation was successful, the client will proceed with
	// the handshake procedure before the stream creation is considered
	// successful. We therefore need to simulate the handshake procedure.
	err = msf.stream.handleHandshake(t)
	require.NoError(t, err)

	// Now let's cause the stream to fail again, to verify that the client
	// reset the backoff to the default value, as the last stream creation
	// attempt was successful.
	err = msf.stream.recvErr(ErrStreamCanceled)
	require.NoError(t, err)

	// Reset the last attempt time, so we can check the next retry.
	lastStreamCreationAttempt = time.Now()

	// Now let's wait till the client retries to create the stream again.
	err = <-msf.streamCreated
	// We expect the stream creation to also succeed this time.
	require.NoError(t, err)

	// As the backoff is reset to the default value, we expect that no
	// multiplier has been applied to the backoff duration.
	retryBackoff = time.Since(lastStreamCreationAttempt)
	expectedBackoff = time.Duration(float64(defaultRetryTimeout) *
		math.Pow(float64(retryMultiplier), 0))

	// Verify that the retry backoff is within the expected range.
	require.GreaterOrEqual(
		t, retryBackoff, expectedBackoff-10*time.Millisecond,
	)
	require.LessOrEqual(
		t, retryBackoff, expectedBackoff+100*time.Millisecond,
	)
	next.waitSend(t)
}

// mockWalletKitServer is a mock walletrpc.WalletKitServer implementation that
// panics for all request methods.
type mockWalletKitServer struct {
	walletrpc.UnimplementedWalletKitServer
}

var _ walletrpc.WalletKitServer = (*mockWalletKitServer)(nil)

// Name returns a unique string representation of the sub-server. This
// can be used to identify the sub-server and also de-duplicate them.
func (m *mockWalletKitServer) Name() string { return walletrpc.SubServerName }

// Start starts the sub-server and all goroutines it needs to operate.
func (m *mockWalletKitServer) Start() error { return nil }

// Stop signals that the sub-server should wrap up any lingering
// requests, and being a graceful shutdown.
func (m *mockWalletKitServer) Stop() error { return nil }

// InjectDependencies populates the sub-server's dependencies. If the
// finalizeDependencies boolean is true, then the sub-server will finalize its
// dependencies and return an error if any required dependencies are missing.
func (m *mockWalletKitServer) InjectDependencies(
	_ lnrpc.SubServerConfigDispatcher, _ bool) error {

	return nil
}

// mockSignerServer is a mock signrpc.SignerServer implementation that panics
// for all request methods except SignMessage.
type mockSignerServer struct {
	mock.Mock
	signrpc.UnimplementedSignerServer
}

var _ signrpc.SignerServer = (*mockSignerServer)(nil)

// SignMessage delegates signing behavior to the test's explicit expectation.
func (m *mockSignerServer) SignMessage(ctx context.Context,
	req *signrpc.SignMessageReq) (*signrpc.SignMessageResp, error) {

	args := m.Called(ctx, req)
	resp, _ := args.Get(0).(*signrpc.SignMessageResp)

	return resp, args.Error(1)
}

// Name returns a unique string representation of the sub-server. This
// can be used to identify the sub-server and also de-duplicate them.
func (m *mockSignerServer) Name() string { return "SignRPC" }

// Start starts the sub-server and all goroutines it needs to operate.
func (m *mockSignerServer) Start() error { return nil }

// Stop signals that the sub-server should wrap up any lingering
// requests, and being a graceful shutdown.
func (m *mockSignerServer) Stop() error { return nil }

// InjectDependencies populates the sub-server's dependencies. If the
// finalizeDependencies boolean is true, then the sub-server will finalize its
// dependencies and return an error if any required dependencies are missing.
func (m *mockSignerServer) InjectDependencies(
	_ lnrpc.SubServerConfigDispatcher, _ bool) error {

	return nil
}

// TestRemoteSignerClientBuilder tests that the RemoteSignerClientBuilder
// returns the correct client for every combination of the watch-only node
// configuration and the availability of the sub-servers that are required to
// service signing requests.
//
// The case that matters most is a node that has been configured to act as a
// remote signer while the required sub-servers are unavailable, i.e. lnd was
// built without the signrpc and/or walletrpc build tags. That must be a loud
// error, as a NoOpClient would leave the signer node running and reporting
// healthy while never connecting to the watch-only node.
func TestRemoteSignerClientBuilder(t *testing.T) {
	t.Parallel()

	var (
		walletKitServer = &mockWalletKitServer{}
		signerServer    = &mockSignerServer{}
	)

	tests := []struct {
		name string

		// isSignerNode indicates if the node has been configured to act
		// as a remote signer node.
		isSignerNode bool

		// subServers are the sub-servers that are passed to the
		// builder.
		subServers []lnrpc.SubServer

		// expectedClient is the type of client we expect the builder to
		// return. It is nil if we expect the builder to error out.
		expectedClient RemoteSignerClient

		// expectedErr is the error we expect the builder to return. It
		// is nil if we expect no error.
		expectedErr error

		// expectedErrContains are substrings that the returned error
		// must additionally contain, to check that it names the
		// missing build tags.
		expectedErrContains []string
	}{
		{
			name:         "not a signer node, no sub-servers",
			isSignerNode: false,
			subServers:   nil,

			// A node that isn't acting as a remote signer has no
			// use for the sub-servers, so their absence is
			// expected and must remain a no-op.
			expectedClient: &NoOpClient{},
		},
		{
			name:         "not a signer node, all sub-servers",
			isSignerNode: false,
			subServers: []lnrpc.SubServer{
				walletKitServer, signerServer,
			},
			expectedClient: &NoOpClient{},
		},
		{
			name:         "signer node, no sub-servers",
			isSignerNode: true,
			subServers:   nil,

			// Both sub-servers are missing, so both build tags
			// should be named in the error.
			expectedErr: ErrSignerSubServersMissing,
			expectedErrContains: []string{
				walletBuildTag,
				signerBuildTag,
			},
		},
		{
			name:         "signer node, only the walletkit server",
			isSignerNode: true,
			subServers:   []lnrpc.SubServer{walletKitServer},

			// Only the signer sub-server is missing, so only that
			// build tag should be reported as missing.
			expectedErr: ErrSignerSubServersMissing,
			expectedErrContains: []string{
				"lnd was built without the " + signerBuildTag +
					" sub-server(s)",
			},
		},
		{
			name:         "signer node, only the signer server",
			isSignerNode: true,
			subServers:   []lnrpc.SubServer{signerServer},
			expectedErr:  ErrSignerSubServersMissing,
			expectedErrContains: []string{
				"lnd was built without the " + walletBuildTag +
					" sub-server(s)",
			},
		},
		{
			name:         "signer node, all sub-servers",
			isSignerNode: true,
			subServers: []lnrpc.SubServer{
				walletKitServer, signerServer,
			},
			expectedClient: &OutboundClient{},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			cfg := lncfg.DefaultWatchOnlyNodeCfg()
			cfg.ExperimentalEnable = test.isSignerNode

			builder := NewRemoteSignerClientBuilder(cfg)

			client, err := builder.Build(test.subServers)

			if test.expectedErr != nil {
				require.ErrorIs(t, err, test.expectedErr)
				require.Nil(t, client)

				for _, sub := range test.expectedErrContains {
					require.ErrorContains(t, err, sub)
				}

				return
			}

			require.NoError(t, err)
			require.IsType(t, test.expectedClient, client)
		})
	}
}

// TestRemoteSignerClientBuilderErrorNamesBuildInstructions tests that the error
// returned when a signer node is missing its sub-servers tells the operator how
// to fix it. The root cause is a missing build tag, which an operator has no
// way of inferring from a bare "sub-server unavailable" message.
func TestRemoteSignerClientBuilderErrorNamesBuildInstructions(t *testing.T) {
	t.Parallel()

	cfg := lncfg.DefaultWatchOnlyNodeCfg()
	cfg.ExperimentalEnable = true

	_, err := NewRemoteSignerClientBuilder(cfg).Build(nil)
	require.ErrorIs(t, err, ErrSignerSubServersMissing)

	// The error must name the build tags to enable, and point at a concrete
	// way of producing a binary that has them.
	require.ErrorContains(t, err, "build tags enabled")
	require.ErrorContains(t, err, "make build with-rpc=1")
	require.ErrorContains(t, err, "official release build")
}

// newTestTLSCredentials builds an ephemeral TLS keypair and root pool for
// remote signer tests.
func newTestTLSCredentials(t *testing.T) (tls.Certificate, *x509.CertPool) {
	t.Helper()

	certBytes, keyBytes, err := cert.GenCertPair(
		"remote signer test", nil, nil, false, time.Hour,
	)
	require.NoError(t, err)

	pair, err := tls.X509KeyPair(certBytes, keyBytes)
	require.NoError(t, err)

	roots := x509.NewCertPool()
	require.True(t, roots.AppendCertsFromPEM(certBytes))

	return pair, roots
}

// remoteSignerTLSContexts provides real exporter state to existing stream
// fixtures, so their handshake success never bypasses production validation.
func remoteSignerTLSContexts(t *testing.T) (context.Context, context.Context) {
	t.Helper()
	pair, roots := newTestTLSCredentials(t)
	left, right := net.Pipe()
	t.Cleanup(func() {
		_ = left.Close()
		_ = right.Close()
	})
	require.NoError(t, left.SetDeadline(time.Now().Add(5*time.Second)))
	require.NoError(t, right.SetDeadline(time.Now().Add(5*time.Second)))
	server := tls.Server(left, cert.TLSConfFromCert(pair))
	client := tls.Client(right, &tls.Config{
		RootCAs:    roots,
		ServerName: "localhost",
		MinVersion: tls.VersionTLS12,
	})
	// Progress both TLS endpoints together and return errors to the owning
	// test goroutine. Raw connection cleanup also releases a failed
	// handshake.
	done := make(chan error, 1)
	go func() {
		done <- server.HandshakeContext(t.Context())
	}()
	require.NoError(t, client.HandshakeContext(t.Context()))
	require.NoError(t, <-done)

	return peer.NewContext(t.Context(), &peer.Peer{
			AuthInfo: credentials.TLSInfo{
				State: server.ConnectionState(),
			},
		}), peer.NewContext(t.Context(), &peer.Peer{
			AuthInfo: credentials.TLSInfo{
				State: client.ConnectionState(),
			},
		})
}

// TestRegistrationProofSuccess verifies that a valid protocol version and
// 32-byte challenge over a completed TLS connection produce a proof accepted by
// VerifyRegistrationProof on the peer endpoint.
func TestRegistrationProofSuccess(t *testing.T) {
	t.Parallel()

	// Arrange a completed TLS connection pair and a valid 32-byte
	// challenge for the current registration version.
	serverCtx, clientCtx := remoteSignerTLSContexts(t)
	challenge := make([]byte, 32)

	// Act by deriving the registration proof on the server context and
	// verifying it on the peer client context of the same TLS connection.
	proof, err := RegistrationProof(
		serverCtx, challenge, RegistrationVersion,
	)

	// Assert the derived proof is non-empty and passes verification on the
	// matching peer endpoint.
	require.NoError(t, err)
	require.NotEmpty(t, proof)
	require.NoError(t, VerifyRegistrationProof(
		clientCtx, challenge, RegistrationVersion, proof,
	))
}

// TestRegistrationProofInvalidInputs exercises protocol guards with a usable
// TLS exporter so transport failure cannot mask either rejected input.
func TestRegistrationProofInvalidInputs(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name      string
		version   string
		challenge []byte
		wantCode  codes.Code
	}{
		{
			name:      "unsupported version",
			version:   "unsupported",
			challenge: make([]byte, 32),
			wantCode:  codes.InvalidArgument,
		},
		{
			name:      "truncated challenge",
			version:   RegistrationVersion,
			challenge: make([]byte, 31),
			wantCode:  codes.InvalidArgument,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Arrange a real TLS exporter for each case so
			// transport failure cannot mask input validation.
			ctx, _ := remoteSignerTLSContexts(t)

			// Act through the public proof producer with an
			// invalid protocol version or challenge length.
			proof, err := RegistrationProof(
				ctx, tc.challenge, tc.version,
			)

			// Assert the expected gRPC status code is returned and
			// no proof material is produced.
			require.Equal(t, tc.wantCode, status.Code(err))
			require.Empty(t, proof)
		})
	}
}

// TestVerifyRegistrationProofInvalid exercises proof verification failure paths
// directly over a completed TLS connection for missing proofs, mismatched
// challenges, and incompatible protocol versions.
func TestVerifyRegistrationProofInvalid(t *testing.T) {
	t.Parallel()

	// Arrange a completed TLS connection pair and a valid reference proof
	// derived for a 32-byte challenge.
	serverCtx, clientCtx := remoteSignerTLSContexts(t)
	challenge := make([]byte, 32)
	validProof, err := RegistrationProof(
		serverCtx, challenge, RegistrationVersion,
	)
	require.NoError(t, err)

	wrongChallenge := append([]byte(nil), challenge...)
	wrongChallenge[0] ^= 1

	cases := []struct {
		name      string
		challenge []byte
		version   string
		proof     string
		wantCode  codes.Code
	}{
		{
			name:      "missing proof",
			challenge: challenge,
			version:   RegistrationVersion,
			proof:     "",
			wantCode:  codes.Unauthenticated,
		},
		{
			name:      "wrong challenge",
			challenge: wrongChallenge,
			version:   RegistrationVersion,
			proof:     validProof,
			wantCode:  codes.Unauthenticated,
		},
		{
			name:      "unsupported version",
			challenge: challenge,
			version:   "unsupported",
			proof:     validProof,
			wantCode:  codes.InvalidArgument,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			// Act by verifying the case's credentials against the
			// active client TLS exporter context.
			err := VerifyRegistrationProof(
				clientCtx, tc.challenge, tc.version,
				tc.proof,
			)

			// Assert verification fails with the expected gRPC
			// status code.
			require.Equal(t, tc.wantCode, status.Code(err))
		})
	}
}

// TestRemoteSignerRegistrationRejectsForeignTLSProof verifies that a stream
// whose registration proof belongs to another TLS connection is closed before
// admitting signing requests.
func TestRemoteSignerRegistrationRejectsForeignTLSProof(t *testing.T) {
	t.Parallel()

	// Arrange an authenticated stream awaiting registration completion
	// alongside a proof exported from a second TLS connection.
	feeder := newMockStreamFeeder(t)
	feeder.expectStream(t, 1, 1)
	client := newTestRemoteSignerClient(t, feeder, false)
	t.Cleanup(func() {
		require.NoError(t, client.Stop())
	})

	require.NoError(t, <-feeder.streamCreated)
	stream := feeder.stream
	registration := <-stream.sendChan
	challenge := registration.GetSignerRegistration().
		GetRegistrationChallenge()

	otherCtx, _ := remoteSignerTLSContexts(t)
	proof, err := RegistrationProof(
		otherCtx, challenge, RegistrationVersion,
	)
	require.NoError(t, err)

	complete := &RSRegistrationComplete{
		RegistrationComplete: &watchonlyrpc.RegistrationComplete{
			Signature:        proof,
			RegistrationInfo: RegistrationVersion,
		},
	}
	regResp := &watchonlyrpc.RegistrationResponse{
		RegistrationResponseType: complete,
	}
	reply := &watchonlyrpc.SignCoordinatorRequest{
		RequestId: handshakeRequestID,
		SignRequestType: &RSRegistrationResponse{
			RegistrationResponse: regResp,
		},
	}

	// Act by delivering the foreign-connection proof over the stream.
	require.NoError(t, stream.recvRequest(reply))

	// Assert the stream closes before any signing request is admitted.
	select {
	case <-stream.Context().Done():

	case <-time.After(2 * time.Second):
		require.FailNow(t, "invalid registration stayed active")
	}
}

// TestRemoteSignerClientAcceptsPeerLndVersion verifies a peer reporting a
// different lnd_version is still admitted when protocol version and TLS proof
// match.
func TestRemoteSignerClientAcceptsPeerLndVersion(t *testing.T) {
	t.Parallel()

	// Arrange an outbound client waiting to register over an authenticated
	// stream that will answer with a differing peer binary version.
	feeder := newMockStreamFeeder(t)
	feeder.expectStream(t, 2, 3)
	client := newTestRemoteSignerClient(t, feeder, false)
	t.Cleanup(func() {
		require.NoError(t, client.Stop())
	})

	require.NoError(t, <-feeder.streamCreated)
	stream := feeder.stream
	registration := <-stream.sendChan
	signerReg := registration.GetSignerRegistration()
	require.Equal(t, build.Version(), signerReg.GetLndVersion())

	proof, err := RegistrationProof(
		stream.Context(), signerReg.GetRegistrationChallenge(),
		RegistrationVersion,
	)
	require.NoError(t, err)

	complete := &RSRegistrationComplete{
		RegistrationComplete: &watchonlyrpc.RegistrationComplete{
			Signature:        proof,
			RegistrationInfo: RegistrationVersion,
			LndVersion:       "0.20.0-beta",
		},
	}
	regResp := &watchonlyrpc.RegistrationResponse{
		RegistrationResponseType: complete,
	}
	reply := &watchonlyrpc.SignCoordinatorRequest{
		RequestId: handshakeRequestID,
		SignRequestType: &RSRegistrationResponse{
			RegistrationResponse: regResp,
		},
	}

	// Act by completing registration with a differing peer binary version
	// and sending an initial ping request.
	require.NoError(t, stream.recvRequest(reply))
	pingReq := &watchonlyrpc.SignCoordinatorRequest{
		RequestId: 2,
		SignRequestType: &watchonlyrpc.SignCoordinatorRequest_Ping{
			Ping: true,
		},
	}
	require.NoError(t, stream.recvRequest(pingReq))

	// Assert the stream admits requests and returns the matching pong.
	resp := <-stream.sendChan
	require.Equal(t, uint64(2), resp.GetRefRequestId())
	require.True(t, resp.GetPong())
	stream.waitRecv(t, 3)
}

// newTestPingReq builds a wire Ping request with the given request ID.
func newTestPingReq(id uint64) *watchonlyrpc.SignCoordinatorRequest {
	return &watchonlyrpc.SignCoordinatorRequest{
		RequestId: id,
		SignRequestType: &watchonlyrpc.SignCoordinatorRequest_Ping{
			Ping: true,
		},
	}
}

// TestRemoteSignerWriteTimeout reconnects when an unread response writer
// fills routing capacity, preventing blocked writes from wedging the loop.
func TestRemoteSignerWriteTimeout(t *testing.T) {
	t.Parallel()

	// Arrange enough Pings to fill Send, the 1-slot response buffer,
	// router handoff, and reader handoff behind an unread first write.
	const pings = 4
	feeder := newMockStreamFeeder(t)
	feeder.expectStream(t, 2, pings+1)
	feeder.expectStream(t, 2, 3)
	client := newTestRemoteSignerClientWithTimeout(
		t, feeder, true, 500*time.Millisecond,
	)
	t.Cleanup(func() {
		require.NoError(t, client.Stop())
	})
	old := feeder.stream

	// Act through wire Pings without draining sendChan so write timeout
	// closes the stalled stream.
	for index := range pings {
		id := uint64(index) + handshakeRequestID + 1
		require.NoError(t, old.recvRequest(newTestPingReq(id)))
	}

	// Assert a replacement stream is opened and handles a subsequent Ping.
	select {
	case err := <-feeder.streamCreated:
		require.NoError(t, err)

	case <-time.After(4 * time.Second):
		require.FailNow(
			t, "write timeout failed to release backpressure",
		)
	}
	require.NoError(t, feeder.stream.handleHandshake(t))
	require.NoError(t, feeder.stream.recvRequest(newTestPingReq(2)))
	pong := <-feeder.stream.sendChan
	require.Equal(t, uint64(2), pong.GetRefRequestId())
	require.True(t, pong.GetPong())
	feeder.stream.waitRecv(t, 3)
}

// TestRemoteSignerSendFailure releases full response routing when Send fails
// before its write deadline, permitting reconnect without client Stop.
func TestRemoteSignerSendFailure(t *testing.T) {
	t.Parallel()

	// Arrange one registration Send followed by one gated Send error.
	const pings = 4
	feeder := newMockStreamFeeder(t)
	old := feeder.expectStream(t, 1, pings+1)
	next := feeder.expectStream(t, 1, 0)
	failSend := make(chan struct{})
	release := sync.OnceFunc(func() { close(failSend) })
	old.On("Send", mock.Anything).Run(func(mock.Arguments) {
		<-failSend
	}).Return(ErrMockResponseErr).Once()
	client := newTestRemoteSignerClientWithTimeout(
		t, feeder, true, 10*time.Second,
	)
	t.Cleanup(func() {
		release()
		require.NoError(t, client.Stop())
	})

	// Act by filling the response backlog while Send is held, then trigger
	// the Send error.
	for index := range pings {
		id := handshakeRequestID + uint64(index) + 1
		require.NoError(t, old.recvRequest(newTestPingReq(id)))
	}
	release()

	// Assert Send failure closes the old transport and triggers reconnect
	// promptly.
	select {
	case err := <-feeder.streamCreated:
		require.NoError(t, err)

	case <-time.After(4 * time.Second):
		require.FailNow(
			t, "Send error did not release response backpressure",
		)
	}
	require.ErrorIs(t, old.Context().Err(), context.Canceled)
	next.waitSend(t)
}

// peerStatusWatchOnlyServer completes the production handshake and fails an
// otherwise idle stream with a terminal gRPC status on demand.
type peerStatusWatchOnlyServer struct {
	watchonlyrpc.UnimplementedWatchOnlyServer

	coordinator *SignCoordinator

	fail <-chan struct{}
}

// SignCoordinatorStreams completes registration and returns Unavailable when
// fail is closed.
func (s *peerStatusWatchOnlyServer) SignCoordinatorStreams(
	wire watchonlyrpc.WatchOnly_SignCoordinatorStreamsServer) error {

	err := s.coordinator.handshake(wire)
	if err != nil {
		return err
	}

	select {
	case <-s.fail:
		return status.Error(codes.Unavailable, "watch-only stopping")

	case <-wire.Context().Done():
		return wire.Context().Err()
	}
}

// TestRemoteSignerPeerStatusPreserved verifies an idle peer's terminal gRPC
// error is returned instead of context.Canceled when Recv cancels stream ctx.
func TestRemoteSignerPeerStatusPreserved(t *testing.T) {
	t.Parallel()

	// Arrange a real TLS gRPC stream and pause the third Recv right after
	// gRPC decodes the peer's Unavailable trailers and cancels raw ctx.
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	t.Cleanup(cancel)

	pair, roots := newTestTLSCredentials(t)
	listener := bufconn.Listen(1 << 20)
	t.Cleanup(func() {
		_ = listener.Close()
	})

	coordinator := NewSignCoordinator(time.Second, time.Second)
	server := grpc.NewServer(
		grpc.Creds(credentials.NewTLS(cert.TLSConfFromCert(pair))),
	)
	t.Cleanup(func() {
		server.Stop()
		coordinator.Stop()
	})

	fail := make(chan struct{})
	watchonlyrpc.RegisterWatchOnlyServer(
		server, &peerStatusWatchOnlyServer{
			coordinator: coordinator,
			fail:        fail,
		},
	)
	go func() {
		_ = server.Serve(listener)
	}()

	conn, err := grpc.NewClient(
		"passthrough:///localhost",
		grpc.WithTransportCredentials(
			credentials.NewClientTLSFromCert(roots, "localhost"),
		),
		grpc.WithContextDialer(
			func(ctx context.Context, _ string) (net.Conn, error) {
				return listener.DialContext(ctx)
			},
		),
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = conn.Close()
	})

	raw, err := watchonlyrpc.NewWatchOnlyClient(conn).
		SignCoordinatorStreams(ctx)
	require.NoError(t, err)

	wire := newMockStream(t, raw.Context(), 0, 0)
	for range 2 {
		send := wire.On("Send", mock.Anything).Return(nil).Once()
		send.Run(func(args mock.Arguments) {
			resp, _ := args.Get(0).(*RSResponse)
			send.Return(raw.Send(resp))
		})
		read := wire.On("Recv").Return(
			(*watchonlyrpc.SignCoordinatorRequest)(nil), nil,
		).Once()
		read.Run(func(mock.Arguments) {
			req, recvErr := raw.Recv()
			read.Return(req, recvErr)
		})
	}

	reading := make(chan struct{})
	actualStatus := make(chan error, 1)
	unblock := make(chan struct{})
	release := sync.OnceFunc(func() { close(unblock) })
	recv := wire.On("Recv").Return(
		(*watchonlyrpc.SignCoordinatorRequest)(nil), nil,
	).Once()
	recv.Run(func(mock.Arguments) {
		close(reading)
		req, recvErr := raw.Recv()
		actualStatus <- recvErr
		<-unblock
		recv.Return(req, recvErr)
	})

	feeder := newMockStreamFeeder(t)
	feeder.On("GetStream", mock.Anything).Return(
		NewStream(wire, conn.Close), nil,
	).Once()
	client, err := NewOutboundClient(
		&mockWalletKitServer{}, &mockSignerServer{}, feeder,
		time.Second,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		release()
		require.NoError(t, client.Stop())
	})

	// Act by triggering peer shutdown while the third Recv is paused, then
	// confirming runOnce waits for readLoop instead of racing ctx cancel.
	type result struct {
		connected bool
		err       error
	}
	outcome := make(chan result, 1)
	go func() {
		connected, runErr := client.runOnce(ctx)
		outcome <- result{connected: connected, err: runErr}
	}()

	<-reading
	close(fail)
	require.Equal(t, codes.Unavailable, status.Code(<-actualStatus))
	require.ErrorIs(t, raw.Context().Err(), context.Canceled)

	select {
	case res := <-outcome:
		require.FailNowf(
			t, "runOnce exited before readLoop failed",
			"err=%v", res.err,
		)

	case <-time.After(50 * time.Millisecond):
	}
	release()

	// Assert runOnce surfaces Unavailable rather than context.Canceled.
	res := <-outcome
	require.True(t, res.connected)
	require.Equal(t, codes.Unavailable, status.Code(res.err))
}

// newTestSignMsgReq builds a wire SignMessage request with the given ID.
func newTestSignMsgReq(id uint64,
	req *signrpc.SignMessageReq) *watchonlyrpc.SignCoordinatorRequest {

	return &watchonlyrpc.SignCoordinatorRequest{
		RequestId: id,
		SignRequestType: &watchonlyrpc.
			SignCoordinatorRequest_SignMessageReq{
			SignMessageReq: req,
		},
	}
}

// newTestSignMessageReq builds a test SignMessage payload for KeyFamily 6.
func newTestSignMessageReq(msg string) *signrpc.SignMessageReq {
	return &signrpc.SignMessageReq{
		Msg: []byte(msg),
		KeyLoc: &signrpc.KeyLocator{
			KeyFamily: 6,
			KeyIndex:  0,
		},
	}
}

// setupBlockedSignMessage mocks a gated SignMessage call that returns a uniform
// 64-byte signature once the returned release closure runs.
func setupBlockedSignMessage(t *testing.T, backend *mockSignerServer,
	req *signrpc.SignMessageReq, sig byte) (<-chan struct{}, func()) {

	t.Helper()

	entered := make(chan struct{})
	gate := make(chan struct{})
	release := sync.OnceFunc(func() { close(gate) })
	backend.On("SignMessage", mock.Anything, req).Run(
		func(mock.Arguments) {
			close(entered)
			<-gate
		},
	).Return(&signrpc.SignMessageResp{
		Signature: bytes.Repeat([]byte{sig}, 64),
	}, nil).Once()

	return entered, release
}

// TestRemoteSignerBackpressure exposes queue saturation instead of stalling
// Ping or spawning unbounded backend workers.
func TestRemoteSignerBackpressure(t *testing.T) {
	t.Parallel()

	// Arrange enough blocked calls to occupy the single signing worker and
	// fill the bounded work channel, leaving room for overflow and Ping.
	signingRequests := 1 + maxPendingSignerRequests + 1
	busyID := handshakeRequestID + uint64(signingRequests)
	pingID := busyID + 1
	feeder := newMockStreamFeeder(t)
	feeder.expectStream(t, 3, signingRequests+3)
	client := newTestRemoteSignerClientWithTimeout(
		t, feeder, true, 10*time.Second,
	)
	backend, ok := client.signerServer.(*mockSignerServer)
	require.True(t, ok)

	request := newTestSignMessageReq("blocked")
	entered, release := setupBlockedSignMessage(t, backend, request, 0x03)
	stop := sync.OnceValue(client.Stop)
	t.Cleanup(func() {
		stopped := make(chan error, 1)
		go func() {
			stopped <- stop()
		}()
		<-feeder.stream.Context().Done()
		release()
		require.NoError(t, <-stopped)
	})

	// Act by occupying the worker and bounded queue, then sending one
	// excess request and a control Ping.
	for index := range signingRequests {
		id := handshakeRequestID + uint64(index) + 1
		require.NoError(t, feeder.stream.recvRequest(
			newTestSignMsgReq(id, request),
		))
		if index == 0 {
			<-entered
		}
	}
	require.NoError(t, feeder.stream.recvRequest(newTestPingReq(pingID)))

	// Assert saturation returns busy immediately while Ping still bypasses
	// signing capacity.
	busy := <-feeder.stream.sendChan
	require.Equal(t, busyID, busy.GetRefRequestId())
	require.Equal(
		t, ErrSignerBusy.Error(), busy.GetSignerError().GetError(),
	)
	pong := <-feeder.stream.sendChan
	require.Equal(t, pingID, pong.GetRefRequestId())
	require.True(t, pong.GetPong())
	feeder.stream.waitRecv(t, signingRequests+3)
}

// TestRemoteSignerDispatchShutdown verifies Stop drains an entered backend call
// before returning even when the backend ignores cancellation.
func TestRemoteSignerDispatchShutdown(t *testing.T) {
	t.Parallel()

	// Arrange one entered stateless backend call held open on a gate.
	feeder := newMockStreamFeeder(t)
	feeder.expectStream(t, 1, 3)
	client := newTestRemoteSignerClientWithTimeout(
		t, feeder, true, 10*time.Second,
	)
	backend, ok := client.signerServer.(*mockSignerServer)
	require.True(t, ok)
	request := newTestSignMessageReq("blocked")
	entered, release := setupBlockedSignMessage(t, backend, request, 0x03)
	stop := sync.OnceValue(client.Stop)
	t.Cleanup(func() {
		release()
		require.NoError(t, stop())
	})
	require.NoError(t, feeder.stream.recvRequest(
		newTestSignMsgReq(2, request),
	))
	<-entered
	feeder.stream.waitRecv(t, 3)

	// Act by shutting down while the entered worker still blocks, waiting
	// until stream cancellation propagates.
	stopped := make(chan error, 1)
	go func() {
		stopped <- stop()
	}()
	<-feeder.stream.Context().Done()

	// Assert Stop blocks until the worker finishes returning from backend.
	select {
	case err := <-stopped:
		require.FailNowf(
			t, "Stop returned before entered worker drained",
			"%v", err,
		)

	default:
	}
	release()
	require.NoError(t, <-stopped)
}

// TestRemoteSignerDispatchReconnect discards late results from an old stream
// before the same worker serves a replacement stream.
func TestRemoteSignerDispatchReconnect(t *testing.T) {
	t.Parallel()

	// Arrange the single worker busy on stream 1 so request 3 on stream 2
	// must wait deterministically for request 2 to return and discard its
	// stale result.
	feeder := newMockStreamFeeder(t)
	feeder.expectStream(t, 1, 3)
	feeder.expectStream(t, 2, 3)
	client := newTestRemoteSignerClientWithTimeout(
		t, feeder, true, 10*time.Second,
	)
	backend, ok := client.signerServer.(*mockSignerServer)
	require.True(t, ok)

	first := newTestSignMessageReq("first")
	next := newTestSignMessageReq("next")
	expectedSig := bytes.Repeat([]byte{0x01}, 64)
	firstEntered, releaseFirst := setupBlockedSignMessage(
		t, backend, first, 0x03,
	)
	t.Cleanup(func() {
		releaseFirst()
		require.NoError(t, client.Stop())
	})
	backend.On("SignMessage", mock.Anything, next).Return(
		&signrpc.SignMessageResp{Signature: expectedSig}, nil,
	).Once()

	require.NoError(t, feeder.stream.recvRequest(
		newTestSignMsgReq(2, first),
	))
	<-firstEntered

	// Act by disconnecting stream 1, bringing up stream 2, enqueueing next
	// behind the occupied worker, then releasing firstGate.
	require.NoError(t, feeder.stream.recvErr(ErrStreamError))
	require.NoError(t, <-feeder.streamCreated)
	require.NoError(t, feeder.stream.handleHandshake(t))
	require.NoError(t, feeder.stream.recvRequest(
		newTestSignMsgReq(3, next),
	))
	releaseFirst()

	// Assert stream 2 delivers only next after first's stale response is
	// discarded.
	response := <-feeder.stream.sendChan
	require.Equal(t, uint64(3), response.GetRefRequestId())
	require.Equal(
		t, expectedSig, response.GetSignMessageResp().GetSignature(),
	)
	feeder.stream.waitRecv(t, 3)
}

// TestRemoteSignerQueueExpiry verifies queued jobs whose deadline expires fail
// before entering a backend and reclaim queue capacity once workers drain.
func TestRemoteSignerQueueExpiry(t *testing.T) {
	t.Parallel()

	// Arrange the worker saturated plus a full pending queue under a short
	// requestTimeout, followed by one fresh request after drain.
	totalStale := 1 + maxPendingSignerRequests
	feeder := newMockStreamFeeder(t)
	feeder.expectStream(t, totalStale+2, totalStale+3)
	client := newTestRemoteSignerClientWithTimeout(
		t, feeder, true, 80*time.Millisecond,
	)
	backend, ok := client.signerServer.(*mockSignerServer)
	require.True(t, ok)

	blocked := newTestSignMessageReq("blocked")
	fresh := newTestSignMessageReq("fresh")
	freshSig := bytes.Repeat([]byte{0x02}, 64)
	entered, release := setupBlockedSignMessage(t, backend, blocked, 0x03)
	t.Cleanup(func() {
		release()
		require.NoError(t, client.Stop())
	})
	backend.On("SignMessage", mock.Anything, fresh).Return(
		&signrpc.SignMessageResp{Signature: freshSig}, nil,
	).Once()

	for index := range totalStale {
		id := handshakeRequestID + uint64(index) + 1
		require.NoError(t, feeder.stream.recvRequest(
			newTestSignMsgReq(id, blocked),
		))
		if index == 0 {
			<-entered
		}
	}

	// Act by waiting past requestTimeout before unblocking the worker, so
	// every queued job expires prior to worker dequeue.
	<-time.After(150 * time.Millisecond)
	release()

	seen := make(map[uint64]bool, totalStale)
	for range totalStale {
		select {
		case response := <-feeder.stream.sendChan:
			id := response.GetRefRequestId()
			require.False(t, seen[id])
			seen[id] = true
			require.Contains(
				t, response.GetSignerError().GetError(),
				context.DeadlineExceeded.Error(),
			)

		case <-time.After(2 * time.Second):
			require.FailNow(
				t, "expired request got no deadline response",
			)
		}
	}

	freshID := handshakeRequestID + uint64(totalStale) + 1
	require.NoError(t, feeder.stream.recvRequest(
		newTestSignMsgReq(freshID, fresh),
	))

	// Assert the fresh request succeeds, proving queue capacity recovered
	// without entering the backend for any expired queued job.
	response := <-feeder.stream.sendChan
	require.Equal(t, freshID, response.GetRefRequestId())
	require.Equal(t, freshSig, response.GetSignMessageResp().GetSignature())
	feeder.stream.waitRecv(t, totalStale+3)
}

// TestRemoteSignerDispatchFIFO verifies live queued signing requests enter the
// backend in strict FIFO order on the single signing worker.
func TestRemoteSignerDispatchFIFO(t *testing.T) {
	t.Parallel()

	// Arrange one active request blocking the single FIFO worker so two
	// subsequent distinct signing requests queue behind it in order.
	feeder := newMockStreamFeeder(t)
	feeder.expectStream(t, 4, 5)
	client := newTestRemoteSignerClientWithTimeout(
		t, feeder, true, 10*time.Second,
	)
	backend, ok := client.signerServer.(*mockSignerServer)
	require.True(t, ok)

	first := newTestSignMessageReq("first")
	second := newTestSignMessageReq("second")
	third := newTestSignMessageReq("third")
	firstSig := bytes.Repeat([]byte{0x01}, 64)
	secondSig := bytes.Repeat([]byte{0x02}, 64)
	thirdSig := bytes.Repeat([]byte{0x03}, 64)

	firstEntered, releaseFirst := setupBlockedSignMessage(
		t, backend, first, 0x01,
	)
	t.Cleanup(func() {
		releaseFirst()
		require.NoError(t, client.Stop())
	})

	var order []string
	backend.On("SignMessage", mock.Anything, second).Run(
		func(mock.Arguments) {
			order = append(order, "second")
		},
	).Return(&signrpc.SignMessageResp{Signature: secondSig}, nil).Once()
	backend.On("SignMessage", mock.Anything, third).Run(
		func(mock.Arguments) {
			order = append(order, "third")
		},
	).Return(&signrpc.SignMessageResp{Signature: thirdSig}, nil).Once()

	// Act by letting the first request occupy the worker, queuing second
	// then third until the reader blocks on Recv #5, then releasing gate.
	firstID := handshakeRequestID + 1
	secondID := handshakeRequestID + 2
	thirdID := handshakeRequestID + 3
	require.NoError(t, feeder.stream.recvRequest(
		newTestSignMsgReq(firstID, first),
	))
	<-firstEntered
	require.NoError(t, feeder.stream.recvRequest(
		newTestSignMsgReq(secondID, second),
	))
	require.NoError(t, feeder.stream.recvRequest(
		newTestSignMsgReq(thirdID, third),
	))
	feeder.stream.waitRecv(t, 5)
	releaseFirst()

	// Assert both backend entry order and wire responses follow FIFO order.
	wantResponses := []struct {
		id  uint64
		sig []byte
	}{
		{
			id:  firstID,
			sig: firstSig,
		},
		{
			id:  secondID,
			sig: secondSig,
		},
		{
			id:  thirdID,
			sig: thirdSig,
		},
	}
	for _, want := range wantResponses {
		resp := <-feeder.stream.sendChan
		require.Equal(t, want.id, resp.GetRefRequestId())
		require.Equal(
			t, want.sig, resp.GetSignMessageResp().GetSignature(),
		)
	}
	require.Equal(t, []string{"second", "third"}, order)
}
