package rpcwallet

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightningnetwork/lnd/build"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/signrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lnrpc/watchonlyrpc"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/reflect/protoreflect"
)

type (
	// RSResponse is a type alias for the SignCoordinator response type,
	// created to keep line length within 80 characters.
	RSResponse = watchonlyrpc.SignCoordinatorResponse

	// RSRegistrationResponse is a type alias for the registration response
	// type, created to keep line length within 80 characters.
	RSRegistrationResponse = watchonlyrpc.
				SignCoordinatorRequest_RegistrationResponse

	// RSRegistrationComplete is a type alias for the registration complete
	// type, created to keep line length within 80 characters.
	RSRegistrationComplete = watchonlyrpc.
				RegistrationResponse_RegistrationComplete

	// RSRegistration is a type alias for the signer registration type,
	// created to keep line length within 80 characters.
	RSRegistration = watchonlyrpc.SignCoordinatorResponse_SignerRegistration
)

var (
	// ErrShuttingDown indicates that the server is in the process of
	// gracefully exiting.
	ErrShuttingDown = errors.New("lnd is shutting down")

	// ErrRequestType is returned when the request type by the watch-only
	// node has not been implemented by remote signer.
	ErrRequestType = errors.New("unimplemented request by watch-only node")

	// ErrSignerBusy is returned when the outbound remote signer's pending
	// signing queue is full.
	ErrSignerBusy = errors.New("remote signer busy")
)

const (
	// defaultRetryTimeout is the default timeout used when retrying to
	// connect to the watch-only node.
	defaultRetryTimeout = time.Second * 1

	// retryMultiplier is the multiplier used to increase the retry timeout
	// for every retry.
	retryMultiplier = 1.5

	// defaultMaxRetryTimeout is the default max value for the
	// maxRetryTimeout, which defines the maximum backoff period before
	// attempting to reconnect to the watch-only node.
	defaultMaxRetryTimeout = time.Minute * 1

	// handshakeRequestID is the request ID reserved for the handshake with
	// the watch-only node.
	handshakeRequestID = uint64(1)

	// maxPendingSignerRequests caps queued signing work beyond the active
	// worker at 32 requests (33 total in flight). This absorbs brief
	// concurrent commitment, sweep, and gossip signing bursts while
	// bounding queued protobuf memory and letting queued jobs finish within
	// requestTimeout.
	maxPendingSignerRequests = 32
)

// Stream represents the stream to the watch-only node with a Close function
// that closes the connection.
type Stream struct {
	StreamClient

	// Close closes the connection to the watch-only node.
	Close func() error
}

// NewStream creates a new Stream instance.
func NewStream(client StreamClient, closeConn func() error) *Stream {
	return &Stream{
		StreamClient: client,
		Close:        closeConn,
	}
}

// SignCoordinatorStreamFeeder is an interface that returns a newly created
// stream to the watch-only node. The stream is used to send and receive
// messages between the remote signer client and the watch-only node.
type SignCoordinatorStreamFeeder interface {
	// GetStream returns a new stream to the watch-only node. The function
	// also returns a cleanup function that should be called when the stream
	// is no longer needed.
	GetStream(ctx context.Context) (*Stream, error)

	// Stop stops the stream feeder.
	Stop()
}

// RemoteSignerClient is an interface that defines the methods that a remote
// signer client should implement.
type RemoteSignerClient interface {
	// Start starts the remote signer client.
	Start(ctx context.Context) error

	// Stop stops the remote signer client.
	Stop() error

	// MustImplementRemoteSignerClient is a no-op method that makes it
	// easier to filter structs that implement the RemoteSignerClient
	// interface.
	MustImplementRemoteSignerClient()
}

// StreamFeeder is an implementation of the SignCoordinatorStreamFeeder
// interface that creates a new stream to the watch-only node, by making an
// outbound gRPC connection to the watch-only node.
type StreamFeeder struct {
	wg sync.WaitGroup

	cfg lncfg.ConnectionCfg

	cg *fn.ContextGuard
}

// NewStreamFeeder creates a new StreamFeeder instance.
func NewStreamFeeder(cfg lncfg.ConnectionCfg) *StreamFeeder {
	return &StreamFeeder{
		cfg: cfg,
		cg:  fn.NewContextGuard(),
	}
}

// Stop stops the StreamFeeder and disables the StreamFeeder from creating any
// new connections.
//
// NOTE: This is part of the SignCoordinatorStreamFeeder interface.
func (s *StreamFeeder) Stop() {
	s.cg.Quit()

	s.wg.Wait()
}

// GetStream returns a new stream to the watch-only node, by making an
// outbound gRPC connection to the watch-only node. The function also returns a
// cleanup function that closes the connection, which should be called when the
// stream is no longer needed.
//
// NOTE: This is part of the SignCoordinatorStreamFeeder interface.
func (s *StreamFeeder) GetStream(ctx context.Context) (*Stream, error) {
	select {
	// Don't run if the StreamFeeder has already been shutdown.
	case <-s.cg.Done():
		return nil, ErrShuttingDown
	default:
	}

	// Create a new outbound gRPC connection to the watch-only node.
	conn, err := s.getClientConn(ctx)
	if err != nil {
		return nil, err
	}

	// Wrap the connection in a RemoteSigner stream client.
	watchOnlyClient := watchonlyrpc.NewWatchOnlyClient(conn)

	// Create a new stream to the watch-only node.
	streamClient, err := watchOnlyClient.SignCoordinatorStreams(ctx)
	if err != nil {
		connErr := conn.Close()
		if connErr != nil {
			log.ErrorS(ctx, "Unable to close watch-only node "+
				"connection", connErr)
		}

		return nil, err
	}

	return NewStream(streamClient, conn.Close), nil
}

// getClientConn creates a new outbound gRPC connection to the watch-only node.
func (s *StreamFeeder) getClientConn(
	ctx context.Context) (*grpc.ClientConn, error) {

	// Ensure that our top level ctx is derived from the context guard.
	// That way we know that we only need to select on the context guard's
	// Done channel if the remote signer client is shutting down.
	// If we fail to connect to the watch-only node within the
	// configured timeout we should return an error.
	ctx, cancel := s.cg.Create(ctx, fn.WithCustomTimeoutCG(s.cfg.Timeout))
	defer cancel()

	// Identify the destination before shared dialing so reconnect failures
	// can be traced to the configured watch-only endpoint.
	log.InfoS(ctx, "Attempting to connect to the watch-only node",
		slog.String("rpc_host", s.cfg.RPCHost))

	return dialRemoteSignerRPC(ctx, s.cfg, s.cfg.Timeout)
}

// A compile time assertion to ensure StreamFeeder meets the
// SignCoordinatorStreamFeeder interface.
var _ SignCoordinatorStreamFeeder = (*StreamFeeder)(nil)

// NoOpClient is a remote signer client that is a no op, and is used when the
// configuration doesn't enable the use of a remote signer client.
type NoOpClient struct{}

// Start is a no-op.
//
// NOTE: Part of the RemoteSignerClient interface.
func (n *NoOpClient) Start(ctx context.Context) error {
	return nil
}

// Stop is a no-op.
//
// NOTE: Part of the RemoteSignerClient interface.
func (n *NoOpClient) Stop() error {
	return nil
}

// MustImplementRemoteSignerClient is a no-op.
//
// NOTE: Part of the RemoteSignerClient interface.
func (n *NoOpClient) MustImplementRemoteSignerClient() {}

// A compile time assertion to ensure NoOpClient meets the
// RemoteSignerClient interface.
var _ RemoteSignerClient = (*NoOpClient)(nil)

// signerJob carries one queued signing request and its stream-scoped response
// sink for execution by the signing worker.
type signerJob struct {
	streamDone <-chan struct{}

	// deadline bounds queued wait time and backend execution under
	// requestTimeout.
	deadline time.Time

	// request is the decoded signing request from the watch-only node.
	request *watchonlyrpc.SignCoordinatorRequest

	// responses delivers the result back to the originating stream's
	// writer.
	responses chan<- *RSResponse
}

// OutboundClient is a remote signer client which will process and respond to
// sign requests from the watch-only node, which are sent over a stream between
// the node and a watch-only node.
type OutboundClient struct {
	stopped atomic.Bool

	// signerJobChan buffers pending signing jobs for the single FIFO
	// worker across reconnects.
	signerJobChan chan signerJob

	log btclog.Logger

	// walletServer is the WalletKitServer that the remote signer client
	// will use to process walletrpc requests.
	walletServer walletrpc.WalletKitServer

	// signerServer is the SignerServer that the remote signer client will
	// use to process signrpc requests.
	signerServer signrpc.SignerServer

	// streamFeeder is the stream feeder that will set up a stream to the
	// watch-only node when requested to do so by the remote signer client.
	streamFeeder SignCoordinatorStreamFeeder

	// requestTimeout bounds queued/backend work and each response write.
	// Synchronous backends must return before Stop can finish draining.
	requestTimeout time.Duration

	// maxRetryTimeout is the max value for the retry timeout, defining
	// the maximum backoff period before attempting to reconnect to the
	// watch-only node.
	maxRetryTimeout time.Duration

	cg       *fn.ContextGuard
	gManager *fn.GoroutineManager
}

// NewOutboundClient creates a new instance of the remote signer client used by
// a signer node that dials the watch-only node.
// The passed subServers need to include a walletrpc.WalletKitServer and a
// signrpc.SignerServer, or the OutboundClient will be disabled.
// Note that the client will only fully start if this node is configured to act
// as a remote signer that dials out.
func NewOutboundClient(walletServer walletrpc.WalletKitServer,
	signerServer signrpc.SignerServer,
	streamFeeder SignCoordinatorStreamFeeder,
	requestTimeout time.Duration) (*OutboundClient, error) {

	if walletServer == nil || signerServer == nil {
		return nil, errors.New("sub-servers cannot be nil when " +
			"acting as a remote signer that dials the watch-only " +
			"node")
	}

	if streamFeeder == nil {
		return nil, errors.New("streamFeeder cannot be nil")
	}

	return &OutboundClient{
		signerJobChan: make(
			chan signerJob, maxPendingSignerRequests,
		),
		log:             log.WithPrefix("Remote signer client: "),
		walletServer:    walletServer,
		signerServer:    signerServer,
		streamFeeder:    streamFeeder,
		requestTimeout:  requestTimeout,
		maxRetryTimeout: defaultMaxRetryTimeout,
		cg:              fn.NewContextGuard(),
		gManager:        fn.NewGoroutineManager(),
	}, nil
}

// Start starts the remote signer client. The function will continuously try to
// set up a connection to the configured watch-only node, and retry to connect
// if the connection fails until we Stop the remote signer client.
//
// NOTE: Part of the RemoteSignerClient interface.
func (r *OutboundClient) Start(ctx context.Context) error {
	// Ensure that our top level ctx is derived from the context guard.
	// That way we know that we only need to select on the context guard's
	// Done channel if the remote signer client is shutting down.
	ctx, _ = r.cg.Create(ctx)

	// One FIFO signing worker spans reconnects, serializing signing work
	// cleanly while bounding entered backend calls when synchronous
	// handlers cannot honor cancellation yet.
	workerOK := r.gManager.Go(ctx, r.runWorker)
	if !workerOK {
		return errors.New("failed to start signer worker")
	}

	success := r.gManager.Go(ctx, r.runForever)
	if !success {
		return errors.New("failed to start remote signer client")
	}

	return nil
}

// runWorker drains queued signing jobs in FIFO order across reconnects while
// exiting promptly when the client shuts down.
func (r *OutboundClient) runWorker(ctx context.Context) {
	r.log.DebugS(ctx, "Starting signer worker")
	defer r.log.DebugS(ctx, "Signer worker stopped")

	for {
		if ctx.Err() != nil {
			return
		}

		select {
		case <-ctx.Done():
			return

		case job := <-r.signerJobChan:
			r.executeJob(ctx, job)
		}
	}
}

// executeJob runs one queued signing job and routes the response only to its
// originating stream.
func (r *OutboundClient) executeJob(ctx context.Context, job signerJob) {
	reqID := job.request.GetRequestId()

	// Skip dequeued jobs whose originating stream already closed so we
	// never enter a backend for a dead connection.
	select {
	case <-job.streamDone:
		r.log.DebugS(ctx, "Skipping queued signing job for closed "+
			"stream", slog.Uint64("request_id", reqID))

		return

	default:
	}

	jobCtx, cancel := context.WithDeadline(ctx, job.deadline)
	defer cancel()

	response := r.formResponse(jobCtx, job.request)

	// A late backend result belongs only to its original stream and must
	// never reach a replacement sink.
	select {
	case <-job.streamDone:
		r.log.DebugS(ctx, "Discarding signing response for closed "+
			"stream", slog.Uint64("request_id", reqID))

	case job.responses <- response:
	}
}

// runForever continuously tries to set up a connection to the watch-only node,
// and retry to connect if the connection fails until we Stop the remote
// signer client.
func (r *OutboundClient) runForever(ctx context.Context) {
	// retryTimeout is the current backoff timeout used when retrying to set
	// up a connection to the watch-only node, if the previous
	// connection/attempt failed. The variable is reset to the
	// defaultRetryTimeout once a successful connection is set up with the
	// watch-only node.
	retryTimeout := defaultRetryTimeout

	for {
		// Check if we are shutting down.
		select {
		case <-ctx.Done():
			return
		default:
		}

		connected, err := r.runOnce(ctx)
		if err != nil {
			r.log.ErrorS(ctx, "Remote signer connection ended", err)
		}

		// Reset the retry timeout after a successful connection.
		if connected {
			retryTimeout = defaultRetryTimeout
		}

		r.log.InfoS(
			ctx,
			"Connection retry to watch-only node scheduled",
			"retry_after", retryTimeout,
		)

		// Backoff before retrying to connect to the watch-only node.
		select {
		case <-ctx.Done():
			return
		case <-time.After(retryTimeout):
		}

		r.log.InfoS(ctx, "Retrying to connect to watch-only node")

		// Increase the retry timeout by 50% for every retry.
		retryTimeout = time.Duration(
			float64(retryTimeout) * retryMultiplier,
		)

		// But cap the retryTimeout at r.maxRetryTimeout.
		if retryTimeout > r.maxRetryTimeout {
			retryTimeout = r.maxRetryTimeout
		}
	}
}

// Stop stops the remote signer client.
//
// NOTE: Part of the RemoteSignerClient interface.
func (r *OutboundClient) Stop() error {
	if r.stopped.Swap(true) {
		return errors.New("remote signer client is already shut down")
	}

	r.log.Info("Shutting down")

	r.cg.Quit()

	r.streamFeeder.Stop()

	r.gManager.Stop()

	r.log.Debugf("Shutdown complete")

	return nil
}

// MustImplementRemoteSignerClient is a no-op.
//
// NOTE: Part of the RemoteSignerClient interface.
func (r *OutboundClient) MustImplementRemoteSignerClient() {}

// runOnce creates a new stream to the watch-only node, and starts processing
// and responding to the sign requests that are sent over the stream. The
// function will continuously run until the remote signer client is either
// stopped or the stream errors.
func (r *OutboundClient) runOnce(ctx context.Context) (bool, error) {
	// Derive a context for the lifetime of the stream.
	ctx, cancel := r.cg.Create(ctx)

	// Cancel the stream context whenever we return from this function.
	defer cancel()

	log.InfoS(ctx, "Attempting to setup the watch-only node connection")

	// Try to get a new stream to the watch-only node.
	stream, err := r.streamFeeder.GetStream(ctx)
	if err != nil {
		return false, err
	}
	defer func() {
		err := stream.Close()
		if err != nil {
			log.ErrorS(ctx, "Unable to close watch-only node "+
				"connection", err)
		}
	}()

	// Once the stream has been created, we'll need to perform the handshake
	// process with the watch-only node, before it will start sending us
	// requests.
	err = r.handshake(ctx, stream)
	if err != nil {
		return false, err
	}

	return true, r.processSignRequestsForever(ctx, stream)
}

// handshake performs the handshake process with the watch-only node. As we are
// the initiator of the stream, we need to send the first message over the
// stream. The watch-only node will only proceed to sending us requests after
// the handshake has been completed.
func (r *OutboundClient) handshake(ctx context.Context,
	stream *Stream) error {

	// Derive a context that times out the handshake process, if it takes
	// longer than the request timeout.
	ctxt, cancel := context.WithTimeout(ctx, r.requestTimeout)
	defer cancel()

	var (
		msg     *watchonlyrpc.SignCoordinatorRequest
		errChan = make(chan error, 1)
	)

	// A fresh challenge binds this registration to the actual TLS stream,
	// retaining TLS and macaroons as endpoint and caller authentication.
	challenge := make([]byte, sha256.Size)
	if _, err := rand.Read(challenge); err != nil {
		return fmt.Errorf("generate registration challenge: %w", err)
	}

	registrationMsg := &watchonlyrpc.SignCoordinatorResponse{
		RefRequestId: handshakeRequestID,
		SignResponseType: &RSRegistration{
			SignerRegistration: &watchonlyrpc.SignerRegistration{
				RegistrationChallenge: challenge,
				RegistrationInfo:      RegistrationVersion,
				LndVersion:            build.Version(),
			},
		},
	}

	ok := r.gManager.Go(ctxt, func(_ context.Context) {
		// Send the registration message to the watch-only node.
		err := stream.Send(registrationMsg)
		if err != nil {
			errChan <- err
			return
		}

		// After the registration message has been sent, the signer node
		// will respond with a message indicating that it has accepted
		// the signer registration request if the registration was
		// successful.
		msg, err = stream.Recv()
		errChan <- err
	})
	if !ok {
		return fmt.Errorf("error sending registration message")
	}

	// Wait for the response.
	select {
	case <-ctxt.Done():
		return ctxt.Err()
	case err := <-errChan:
		if err != nil {
			return fmt.Errorf("handshake error: %w", err)
		}
	}

	// Verify that the request ID of the response is the same as the
	// request ID of the registration message.
	if msg.GetRequestId() != handshakeRequestID {
		return fmt.Errorf("initial response request id must "+
			"be %d, but is: %d", handshakeRequestID,
			msg.GetRequestId())
	}

	// Check the type of the response message.
	resp, ok := msg.GetSignRequestType().(*RSRegistrationResponse)
	if !ok {
		return fmt.Errorf("expected registration response, but "+
			"got: %T", msg.GetSignRequestType())
	}

	switch rType := resp.RegistrationResponse.
		GetRegistrationResponseType().(type) {
	// The registration was successful.
	case *RSRegistrationComplete:
		// Accept requests only after the peer confirms the fresh
		// challenge on this TLS connection using the supported
		// protocol version.
		err := VerifyRegistrationProof(
			stream.Context(), challenge,
			rType.RegistrationComplete.GetRegistrationInfo(),
			rType.RegistrationComplete.GetSignature(),
		)
		if err != nil {
			return err
		}

		r.log.InfoS(ctx, "Completed setup connection to watch-only node",
			slog.String("lnd_version",
				rType.RegistrationComplete.GetLndVersion()))

		return nil

	// An error occurred during the registration process.
	case *watchonlyrpc.RegistrationResponse_RegistrationError:
		return fmt.Errorf("registration error: %s",
			rType.RegistrationError)

	default:
		return fmt.Errorf("unknown registration response type: %T",
			resp.RegistrationResponse.GetRegistrationResponseType())
	}
}

// processSignRequestsForever owns one stream's reader, router, and writer.
//
// Ping bypasses the 32-pending FIFO signing queue while sharing wire
// backpressure. Full queues return busy immediately, expired jobs fail before
// entering a backend, results stay stream-scoped, and send errors close the
// stream.
func (r *OutboundClient) processSignRequestsForever(ctx context.Context,
	stream *Stream) error {

	// Keep owner shutdown (ctx) separate from transport cancellation
	// (streamCtx) so peer-initiated closes deliver their terminal gRPC
	// Recv status instead of racing stream.Context().Done().
	streamCtx, cancelStream := context.WithCancel(stream.Context())
	defer cancelStream()

	stopCancel := context.AfterFunc(ctx, cancelStream)
	defer stopCancel()

	requests := make(chan *watchonlyrpc.SignCoordinatorRequest)

	// A 1-slot response buffer lets the router prepare the next reply
	// while the writer sends the current one, while bounding per-stream
	// response memory to a single message.
	responses := make(chan *RSResponse, 1)

	// Buffer one terminal error slot for readLoop and one for writeLoop so
	// neither I/O goroutine can block when reporting its final error.
	failures := make(chan error, 2)

	readDone, ok := r.startStreamIO(
		streamCtx, cancelStream, stream, requests, responses, failures,
	)
	if !ok {
		return ErrShuttingDown
	}

	for {
		select {
		// Client Stop canceled the owner context; shut down now.
		case <-ctx.Done():
			return ctx.Err()

		// Surface the first reader or writer error to reconnect.
		case err := <-failures:
			return err

		// Reader exited cleanly or lost the error race; await cause.
		case <-readDone:
			return awaitStreamFailure(
				ctx, streamCtx, failures, readDone,
			)

		// Process one inbound request and queue its response for write.
		case request := <-requests:
			err := r.dispatchRequest(streamCtx, request, responses)
			if err != nil {
				return awaitStreamFailure(
					ctx, streamCtx, failures, readDone,
				)
			}
		}
	}
}

// awaitStreamFailure waits for an I/O failure before falling back to stream
// cancellation so peer-terminated streams preserve their terminal gRPC status.
func awaitStreamFailure(ctx, streamCtx context.Context,
	failures <-chan error, readDone <-chan struct{}) error {

	select {
	// Prefer the real I/O error over transport cancellation.
	case err := <-failures:
		return err

	// Wait for readLoop to publish its Recv error before exiting.
	case <-readDone:
		// readLoop sends any Recv error onto failures and its LIFO
		// defers cancel streamCtx before closing readDone, so a
		// nonblocking check sees any reader error and guarantees
		// streamCtx.Err() is populated on a clean handoff exit.
		select {
		case err := <-failures:
			return err

		default:
			return streamCtx.Err()
		}

	// Owner Stop canceled the client while awaiting stream error.
	case <-ctx.Done():
		return ctx.Err()
	}
}

// startStreamIO spawns the stream reader and writer goroutines under gManager.
func (r *OutboundClient) startStreamIO(ctx context.Context,
	cancelStream context.CancelFunc, stream *Stream,
	requests chan<- *watchonlyrpc.SignCoordinatorRequest,
	responses <-chan *RSResponse,
	failures chan<- error) (<-chan struct{}, bool) {

	readDone := make(chan struct{})
	readerOK := r.gManager.Go(ctx, func(_ context.Context) {
		defer close(readDone)
		defer cancelStream()

		r.readLoop(ctx, stream, requests, failures)
	})
	if !readerOK {
		return nil, false
	}

	return readDone, r.gManager.Go(ctx, func(_ context.Context) {
		r.writeLoop(ctx, stream, responses, failures)
	})
}

// readLoop reads inbound coordinator requests from stream until failure or
// stream cancellation.
func (r *OutboundClient) readLoop(ctx context.Context, stream *Stream,
	requests chan<- *watchonlyrpc.SignCoordinatorRequest,
	failures chan<- error) {

	for {
		request, err := stream.Recv()
		if err != nil {
			failures <- err

			return
		}

		select {
		case requests <- request:

		case <-ctx.Done():
			return
		}
	}
}

// writeLoop sends outbound responses on stream until failure or stream
// cancellation.
func (r *OutboundClient) writeLoop(ctx context.Context, stream *Stream,
	responses <-chan *RSResponse, failures chan<- error) {

	for {
		select {
		case <-ctx.Done():
			return

		case response := <-responses:
			if ctx.Err() != nil {
				return
			}

			err := r.sendResponse(ctx, response, stream)
			if err != nil {
				failures <- err

				// Closing the transport cancels stream routing
				// so full response queues cannot wedge
				// reconnect or shutdown.
				_ = stream.Close()

				return
			}
		}
	}
}

// queueStreamResponse delivers response onto the stream's bounded writer queue.
func queueStreamResponse(ctx context.Context, responses chan<- *RSResponse,
	response *RSResponse) error {

	select {
	case responses <- response:
		return nil

	case <-ctx.Done():
		return ctx.Err()
	}
}

// dispatchRequest routes Ping directly or enqueues signing work on the FIFO
// worker queue.
func (r *OutboundClient) dispatchRequest(ctx context.Context,
	request *watchonlyrpc.SignCoordinatorRequest,
	responses chan<- *RSResponse) error {

	_, ping := request.GetSignRequestType().(*watchonlyrpc.
		SignCoordinatorRequest_Ping)
	if ping {
		return queueStreamResponse(
			ctx, responses, r.formResponse(ctx, request),
		)
	}

	job := signerJob{
		streamDone: ctx.Done(),
		deadline:   time.Now().Add(r.requestTimeout),
		request:    request,
		responses:  responses,
	}

	select {
	case r.signerJobChan <- job:
		return nil

	default:
	}

	r.log.WarnS(ctx, "Signer request queue full, rejecting request", nil,
		slog.Uint64("request_id", request.GetRequestId()),
		slog.Int("queue_capacity", maxPendingSignerRequests))

	return queueStreamResponse(ctx, responses, &RSResponse{
		RefRequestId: request.GetRequestId(),
		SignResponseType: &watchonlyrpc.
			SignCoordinatorResponse_SignerError{
			SignerError: &watchonlyrpc.SignerError{
				Error: ErrSignerBusy.Error(),
			},
		},
	})
}

// formResponse processes the received request from the watch-only node, and
// sends the corresponding response back.
func (r *OutboundClient) formResponse(ctx context.Context,
	req *watchonlyrpc.SignCoordinatorRequest) *RSResponse {

	// Queue expiry must fail without entering a backend; re-check after
	// synchronous work so a late signature is never returned.
	var resp *RSResponse
	err := ctx.Err()
	if err == nil {
		resp, err = r.process(ctx, req)
		if ctx.Err() != nil {
			err = ctx.Err()
		}
	}
	if err != nil {
		r.log.ErrorS(ctx, "could not process request", err)

		// If we fail to process the request, we will send a SignerError
		// back to the watch-only node, indicating the nature of the
		// error.
		eType := &watchonlyrpc.SignCoordinatorResponse_SignerError{
			SignerError: &watchonlyrpc.SignerError{
				Error: "error processing the request in the " +
					"remote signer: " + err.Error(),
			},
		}

		resp = &RSResponse{
			RefRequestId:     req.GetRequestId(),
			SignResponseType: eType,
		}
	}

	return resp
}

// process sends the passed request on to the appropriate server for processing
// it, and returns the response.
func (r *OutboundClient) process(ctx context.Context,
	req *watchonlyrpc.SignCoordinatorRequest) (*RSResponse, error) {

	r.log.DebugS(ctx, "Processing a request from watch-only",
		btclog.Fmt("request_type", "%T", req.GetSignRequestType()))

	r.log.TraceS(ctx, "Request content",
		"content", formatSignCoordinatorMsg(req))

	var (
		requestID = req.GetRequestId()
		signResp  = &RSResponse{
			RefRequestId: requestID,
		}
	)

	// The operator configured this signer to serve this watch-only node,
	// and the stream carries no macaroon of the signer. So the requests
	// of the watch-only node may use the receive secret key family, as
	// with an inbound connection whose macaroon carries the receive key
	// permission.
	ctx = signrpc.ContextWithReceiveKeyAccess(ctx)

	//nolint:ll
	switch reqType := req.GetSignRequestType().(type) {
	case *watchonlyrpc.SignCoordinatorRequest_SharedKeyRequest:
		resp, err := r.signerServer.DeriveSharedKey(
			ctx, reqType.SharedKeyRequest,
		)
		if err != nil {
			return nil, err
		}

		rType := &watchonlyrpc.SignCoordinatorResponse_SharedKeyResponse{
			SharedKeyResponse: resp,
		}

		signResp.SignResponseType = rType

		return signResp, nil

	case *watchonlyrpc.SignCoordinatorRequest_SignMessageReq:
		resp, err := r.signerServer.SignMessage(
			ctx, reqType.SignMessageReq,
		)
		if err != nil {
			return nil, err
		}

		rType := &watchonlyrpc.SignCoordinatorResponse_SignMessageResp{
			SignMessageResp: resp,
		}

		signResp.SignResponseType = rType

		return signResp, nil

	case *watchonlyrpc.SignCoordinatorRequest_MuSig2SessionRequest:
		resp, err := r.signerServer.MuSig2CreateSession(
			ctx, reqType.MuSig2SessionRequest,
		)
		if err != nil {
			return nil, err
		}

		rType := &watchonlyrpc.SignCoordinatorResponse_MuSig2SessionResponse{
			MuSig2SessionResponse: resp,
		}

		signResp.SignResponseType = rType

		return signResp, nil

	case *watchonlyrpc.SignCoordinatorRequest_MuSig2RegisterNoncesRequest:
		resp, err := r.signerServer.MuSig2RegisterNonces(
			ctx, reqType.MuSig2RegisterNoncesRequest,
		)
		if err != nil {
			return nil, err
		}

		rType := &watchonlyrpc.SignCoordinatorResponse_MuSig2RegisterNoncesResponse{
			MuSig2RegisterNoncesResponse: resp,
		}

		signResp.SignResponseType = rType

		return signResp, nil

	case *watchonlyrpc.SignCoordinatorRequest_MuSig2CombinedNoncesReq:
		resp, err := r.signerServer.MuSig2RegisterCombinedNonce(
			ctx, reqType.MuSig2CombinedNoncesReq,
		)
		if err != nil {
			return nil, err
		}

		rType := &watchonlyrpc.SignCoordinatorResponse_MuSig2CombNoncesResp{
			MuSig2CombNoncesResp: resp,
		}

		signResp.SignResponseType = rType

		return signResp, nil

	case *watchonlyrpc.SignCoordinatorRequest_MuSig2GetCombinedNoncesReq:
		resp, err := r.signerServer.MuSig2GetCombinedNonce(
			ctx, reqType.MuSig2GetCombinedNoncesReq,
		)
		if err != nil {
			return nil, err
		}

		rType := &watchonlyrpc.SignCoordinatorResponse_MuSig2GetCombNoncesResp{
			MuSig2GetCombNoncesResp: resp,
		}

		signResp.SignResponseType = rType

		return signResp, nil

	case *watchonlyrpc.SignCoordinatorRequest_MuSig2SignRequest:
		resp, err := r.signerServer.MuSig2Sign(
			ctx, reqType.MuSig2SignRequest,
		)
		if err != nil {
			return nil, err
		}

		rType := &watchonlyrpc.SignCoordinatorResponse_MuSig2SignResponse{
			MuSig2SignResponse: resp,
		}

		signResp.SignResponseType = rType

		return signResp, nil

	case *watchonlyrpc.SignCoordinatorRequest_MuSig2CombineSigRequest:
		resp, err := r.signerServer.MuSig2CombineSig(
			ctx, reqType.MuSig2CombineSigRequest,
		)
		if err != nil {
			return nil, err
		}

		rType := &watchonlyrpc.SignCoordinatorResponse_MuSig2CombineSigResponse{
			MuSig2CombineSigResponse: resp,
		}

		signResp.SignResponseType = rType

		return signResp, nil

	case *watchonlyrpc.SignCoordinatorRequest_MuSig2CleanupRequest:
		resp, err := r.signerServer.MuSig2Cleanup(
			ctx, reqType.MuSig2CleanupRequest,
		)
		if err != nil {
			return nil, err
		}

		rType := &watchonlyrpc.SignCoordinatorResponse_MuSig2CleanupResponse{
			MuSig2CleanupResponse: resp,
		}

		signResp.SignResponseType = rType

		return signResp, nil

	case *watchonlyrpc.SignCoordinatorRequest_SignPsbtRequest:
		resp, err := r.walletServer.SignPsbt(
			ctx, reqType.SignPsbtRequest,
		)
		if err != nil {
			return nil, err
		}

		rType := &watchonlyrpc.SignCoordinatorResponse_SignPsbtResponse{
			SignPsbtResponse: resp,
		}

		signResp.SignResponseType = rType

		return signResp, nil

	case *watchonlyrpc.SignCoordinatorRequest_Ping:
		// If the received request is a ping, we don't need to pass the
		// request on to a server, but can respond with a pong directly.
		rType := &watchonlyrpc.SignCoordinatorResponse_Pong{
			Pong: true,
		}

		signResp.SignResponseType = rType

		return signResp, nil

	default:
		return nil, ErrRequestType
	}
}

// sendResponse closes the real connection on write timeout to release Send
// without a per-response goroutine.
func (r *OutboundClient) sendResponse(ctx context.Context, resp *RSResponse,
	stream *Stream) error {

	reqID := resp.GetRefRequestId()
	timer := time.AfterFunc(r.requestTimeout, func() {
		// Close the transport before logging so a stalled log sink
		// cannot delay stream cancellation past the write timeout.
		_ = stream.Close()

		r.log.WarnS(ctx, "Response write timed out, closing stream",
			context.DeadlineExceeded,
			slog.Uint64("request_id", reqID),
			slog.Duration("timeout", r.requestTimeout))
	})
	err := stream.Send(resp)
	timer.Stop()
	if err != nil {
		return fmt.Errorf("error sending response for request %d: %w",
			reqID, err)
	}

	r.log.TraceS(ctx, "Sent response to watch-only node",
		btclog.ClosureAttr("response", formatSignCoordinatorMsg(resp)))

	return nil
}

// A compile time assertion to ensure OutboundClient meets the
// RemoteSignerClient interface.
var _ RemoteSignerClient = (*OutboundClient)(nil)

// formatSignCoordinatorMsg formats the passed proto message into a JSON string.
func formatSignCoordinatorMsg(msg protoreflect.ProtoMessage) btclog.Closure {
	return func() string {
		jsonBytes, err := lnrpc.ProtoJSONMarshalOpts.Marshal(msg)
		if err != nil {
			return fmt.Sprintf("<err: %v>", err.Error())
		}

		return string(jsonBytes)
	}
}
