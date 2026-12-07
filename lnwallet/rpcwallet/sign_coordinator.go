package rpcwallet

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnrpc/signrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lnrpc/watchonlyrpc"
	"github.com/lightningnetwork/lnd/lnutils"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

var (
	// ErrRequestTimeout is the error that's returned if we time out while
	// waiting for a response from the remote signer.
	ErrRequestTimeout = errors.New("remote signer response timeout reached")

	// ErrConnectTimeout is the error that's returned if we time out while
	// waiting for the remote signer to connect.
	ErrConnectTimeout = errors.New("timed out when waiting for remote " +
		"signer to connect")

	// ErrMultipleConnections is the error that's returned if another
	// remote signer attempts to connect while we already have one
	// connected.
	ErrMultipleConnections = errors.New("only one remote signer can be " +
		"connected")

	// ErrNotConnected is the error that's returned if the remote signer
	// closes the stream or we encounter an error when receiving over the
	// stream.
	ErrNotConnected = errors.New("the remote signer is no longer connected")

	// ErrUnexpectedResponse is the error that's returned if the response
	// with the expected request ID from the remote signer is of an
	// unexpected type.
	ErrUnexpectedResponse = errors.New("unexpected response type")
)

// requestRetryPolicy controls whether a sign coordinator request may be
// replayed after a transient disconnect.
type requestRetryPolicy uint8

const (
	// noRequestRetry marks requests that must not be replayed
	// automatically after a disconnect because they may be stateful.
	noRequestRetry requestRetryPolicy = iota

	// retryOnDisconnect marks requests that are safe to replay after a
	// disconnect before their response is received.
	retryOnDisconnect
)

// requestInfo tracks the response delivery state for a single in-flight
// request sent to the remote signer.
type requestInfo struct {
	// respChan is the per-request response channel that StartReceiving uses
	// to deliver the remote signer response back to the waiting request.
	respChan chan *RSResponse

	// respQuit is closed when the waiting request context is canceled or
	// completed. StartReceiving uses this to avoid sending a response to a
	// request that is no longer waiting for it.
	respQuit <-chan struct{}
}

// streamConn holds per-stream transport queues and pending request state owned
// exclusively by the coordinator's main loop.
type streamConn struct {
	send chan *watchonlyrpc.SignCoordinatorRequest

	// pending maps active request IDs to single-buffered result channels.
	pending map[uint64]chan fn.Result[*RSResponse]

	// done closes after disconnect sets err.
	done chan struct{}

	// err stores the terminal disconnect error set before done closes.
	err error
}

// registerStreamReq registers a newly accepted stream connection on the
// coordinator unless one is already attached.
type registerStreamReq struct {
	conn *streamConn

	// reply returns nil when registered or ErrMultipleConnections if busy.
	reply chan error
}

// markStreamReadyReq marks the handshaked stream ready to accept signing
// requests.
type markStreamReadyReq struct {
	conn *streamConn

	// done closes once the readiness transition is handled.
	done chan struct{}
}

// disconnectStreamReq detaches a stream and fails any pending requests on it.
type disconnectStreamReq struct {
	conn *streamConn

	// err is recorded on conn before conn.done closes.
	err error

	// done optionally closes once the disconnect transition finishes.
	done chan struct{}
}

// waitReadyReq queries the current readiness channel from the main loop.
type waitReadyReq struct {
	reply chan (<-chan struct{})
}

// registerRPCCallReq tracks an active RPC call in WaitGroup before execution.
type registerRPCCallReq struct {
	done chan struct{}
}

// signReqReply carries either a registered signing request on the active
// stream or the readiness channel to wait on before retrying.
type signReqReply struct {
	conn *streamConn

	// id is the monotonic request ID assigned to this stream request.
	id uint64

	// resCh delivers one response or failure for this request.
	resCh chan fn.Result[*RSResponse]

	// ready is returned when no stream is ready yet.
	ready <-chan struct{}
}

// registerSignReq allocates a request ID and pending entry when ready.
type registerSignReq struct {
	reply chan signReqReply
}

// deliverSignResultReq delivers a response or write failure for one request.
type deliverSignResultReq struct {
	conn *streamConn

	// id identifies the request on conn.
	id uint64

	// res carries the response message or send error.
	res fn.Result[*RSResponse]
}

// cancelSignReq removes a timed-out or canceled request from pending state.
type cancelSignReq struct {
	conn *streamConn

	// id identifies the request to remove from conn.pending.
	id uint64
}

// closed reports whether ch has already been closed.
func closed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true

	default:
		return false
	}
}

// SignCoordinator is an implementation of the signrpc.SignerClient and the
// walletrpc.WalletKitClient interfaces that passes on all requests to a remote
// signer. It is used by the watch-only wallet to delegate any signing or ECDH
// operations to a remote node over a
// watchonlyrpc.WatchOnly_SignCoordinatorStreamsServer stream. The stream is set
// up by the remote signer when it connects to the watch-only wallet, which
// should execute the Run method.
type SignCoordinator struct {
	reqChan chan any

	// stopOnce ensures quit is closed at most once by Stop so repeated or
	// concurrent calls do not panic.
	stopOnce sync.Once

	// activeStream holds the currently attached stream generation, or nil.
	activeStream *streamConn

	// ready closes once handshake completes and resets on ready disconnect.
	ready chan struct{}

	// nextID assigns monotonic per-request IDs after handshake.
	nextID uint64

	// nextRequestID keeps track of the next request ID that should
	// be used when sending a request to the remote signer.
	nextRequestID atomic.Uint64

	// stream is a bi-directional stream between us and the remote signer.
	stream StreamServer

	// responses is a map of request IDs to response channels and request
	// lifecycle channels. This map
	// should be populated with a response channel for each request that has
	// been sent to the remote signer. The response channel should be
	// inserted into the map before the request is sent.
	// Any response received over the stream that does not have an
	// associated response channel in this map is ignored.
	// The response channel should be removed from the map when the response
	// has been received and processed.
	responses *lnutils.SyncMap[uint64, requestInfo]

	// receiveErrChan is used to signal that the stream with the remote
	// signer has errored, and we can no longer process responses.
	receiveErrChan chan error

	// disconnected is closed when either party terminates and signals to
	// any pending requests that we'll no longer process the response for
	// that request.
	disconnected chan struct{}

	// quit is closed when lnd is shutting down.
	quit chan struct{}

	// clientReady is closed and sent over when the remote signer is
	// connected and ready to accept requests (after the initial handshake).
	clientReady chan struct{}

	// clientConnected is true if a remote signer is currently connected.
	clientConnected bool

	// requestTimeout is the maximum time we will wait for a response from
	// the remote signer.
	requestTimeout time.Duration

	// startupTimeout is the maximum time we will wait for the remote
	// signer to connect to us during startup. A value of 0 means that we
	// wait indefinitely.
	//
	// NOTE: This is the startup timeout, and is distinct from the
	// connection timeout in lncfg.ConnectionCfg, which bounds a single
	// attempt at establishing an outbound connection.
	startupTimeout time.Duration

	// sendMu serializes stream send operations, since gRPC stream Send is
	// not safe for concurrent use from multiple goroutines. We use a
	// separate mutex to keep the locking scope minimal and avoid locking
	// the rest of the struct while sending messages.
	sendMu sync.Mutex

	mu sync.Mutex

	wg sync.WaitGroup
}

// A compile time assertion to ensure SignCoordinator meets the
// RemoteSignerRequests interface.
var _ RemoteSignerRequests = (*SignCoordinator)(nil)

// NewSignCoordinator creates a new instance of the SignCoordinator.
func NewSignCoordinator(requestTimeout time.Duration,
	startupTimeout time.Duration) *SignCoordinator {

	respsMap := &lnutils.SyncMap[uint64, requestInfo]{}

	s := &SignCoordinator{
		reqChan:         make(chan any),
		ready:           make(chan struct{}),
		nextID:          handshakeRequestID,
		responses:       respsMap,
		receiveErrChan:  make(chan error, 1),
		clientReady:     make(chan struct{}),
		clientConnected: false,
		quit:            make(chan struct{}),
		requestTimeout:  requestTimeout,
		startupTimeout:  startupTimeout,
		// Note that the disconnected channel is not initialized here,
		// as no code listens to it until the Run method has been called
		// and set the field.
	}

	// We initialize the atomic nextRequestID to the handshakeRequestID, as
	// requestID 1 is reserved for the initial handshake by the remote
	// signer.
	s.nextRequestID.Store(handshakeRequestID)

	// Seed wg before launching runLoop so the count remains above zero for
	// the main loop's lifetime, making wg.Add inside handleReq race-free
	// with Stop.
	s.wg.Add(1)
	go s.runLoop()

	return s
}

// runLoop exclusively owns coordinator state transitions until Stop closes
// quit.
func (s *SignCoordinator) runLoop() {
	defer s.wg.Done()

	for {
		select {
		case <-s.quit:
			s.shutdownLoop()

			return

		default:
		}

		select {
		case <-s.quit:
			s.shutdownLoop()

			return

		case req := <-s.reqChan:
			s.handleReq(req)
		}
	}
}

// shutdownLoop tears down any attached stream before runLoop exits.
func (s *SignCoordinator) shutdownLoop() {
	s.handleDisconnectStream(disconnectStreamReq{
		conn: s.activeStream,
		err:  ErrShuttingDown,
	})
}

// handleReq dispatches one static request message on the main loop.
func (s *SignCoordinator) handleReq(req any) {
	switch r := req.(type) {
	case registerStreamReq:
		s.handleRegisterStream(r)

	case markStreamReadyReq:
		s.handleMarkStreamReady(r)

	case disconnectStreamReq:
		s.handleDisconnectStream(r)

	case waitReadyReq:
		r.reply <- s.ready

	case registerRPCCallReq:
		s.wg.Add(1)
		close(r.done)

	case registerSignReq:
		s.handleRegisterSign(r)

	case deliverSignResultReq:
		s.handleDeliverSignResult(r)

	case cancelSignReq:
		s.handleCancelSign(r)

	default:
		log.Errorf("Unknown coordinator request type: %T", req)
	}
}

// handleRegisterStream registers a single active stream or rejects concurrent
// streams.
func (s *SignCoordinator) handleRegisterStream(req registerStreamReq) {
	if s.activeStream != nil {
		req.reply <- ErrMultipleConnections

		return
	}

	s.activeStream = req.conn

	// Account for the external Run goroutine inside runLoop while s.wg is
	// at least 1 so wg.Add never races with Stop's wg.Wait; paired with
	// defer s.wg.Done() in Run.
	s.wg.Add(1)
	req.reply <- nil
}

// handleMarkStreamReady closes s.ready once handshake completes for the active
// stream.
func (s *SignCoordinator) handleMarkStreamReady(req markStreamReadyReq) {
	defer close(req.done)

	if req.conn == nil || s.activeStream != req.conn || closed(s.ready) {
		return
	}

	close(s.ready)
}

// handleDisconnectStream tears down a matching active stream and fails any
// pending requests on it.
func (s *SignCoordinator) handleDisconnectStream(req disconnectStreamReq) {
	if req.done != nil {
		defer close(req.done)
	}

	if req.conn == nil || s.activeStream != req.conn {
		return
	}

	// Keep an open s.ready intact after a failed handshake so existing
	// WaitUntilConnected waiters remain attached until a valid stream
	// connects; reset s.ready only after disconnecting a ready stream.
	if closed(s.ready) {
		s.ready = make(chan struct{})
	}

	s.activeStream = nil

	// Publish conn.err before closing conn.done so Run observes the
	// terminal error through the channel-close happens-before edge.
	req.conn.err = req.err
	close(req.conn.done)

	// Propagate coordinator shutdown as ErrShuttingDown, while any other
	// stream failure settles pending requests with ErrNotConnected so
	// retryable callers reconnect cleanly and non-retryable callers fail.
	failErr := ErrNotConnected
	if errors.Is(req.err, ErrShuttingDown) {
		failErr = ErrShuttingDown
	}

	for id, ch := range req.conn.pending {
		ch <- fn.Err[*RSResponse](failErr)
		delete(req.conn.pending, id)
	}
}

// handleRegisterSign allocates a request ID and pending result entry when the
// stream is ready, or returns the current readiness channel to await.
func (s *SignCoordinator) handleRegisterSign(req registerSignReq) {
	if !closed(s.ready) {
		req.reply <- signReqReply{
			ready: s.ready,
		}

		return
	}

	s.nextID++
	id := s.nextID
	resCh := make(chan fn.Result[*RSResponse], 1)
	s.activeStream.pending[id] = resCh

	req.reply <- signReqReply{
		conn:  s.activeStream,
		id:    id,
		resCh: resCh,
	}
}

// handleDeliverSignResult delivers one response or write failure if the stream
// generation and request ID are still active.
func (s *SignCoordinator) handleDeliverSignResult(req deliverSignResultReq) {
	if s.activeStream != req.conn {
		return
	}

	ch, ok := req.conn.pending[req.id]
	if !ok {
		return
	}

	delete(req.conn.pending, req.id)
	ch <- req.res
}

// handleCancelSign drops an expired or canceled request from conn.pending.
func (s *SignCoordinator) handleCancelSign(req cancelSignReq) {
	if s.activeStream != req.conn {
		return
	}

	delete(req.conn.pending, req.id)
}

// sendReq delivers req to runLoop, aborting if ctx cancels or shutdown begins.
func (s *SignCoordinator) sendReq(ctx context.Context, req any) error {
	select {
	case s.reqChan <- req:
		return nil

	case <-s.quit:
		return ErrShuttingDown

	case <-ctx.Done():
		return ctx.Err()
	}
}

// Run starts the SignCoordinator and blocks until the remote signer either
// disconnects, the SignCoordinator is shut down, or an error occurs.
func (s *SignCoordinator) Run(stream StreamServer) error {
	conn := &streamConn{
		send: make(chan *watchonlyrpc.SignCoordinatorRequest),
		pending: make(
			map[uint64]chan fn.Result[*RSResponse],
		),
		done: make(chan struct{}),
	}

	attachReply := make(chan error, 1)
	err := s.sendReq(context.Background(), registerStreamReq{
		conn:  conn,
		reply: attachReply,
	})
	if err != nil {
		return err
	}

	err = <-attachReply
	if err != nil {
		return err
	}

	defer s.wg.Done()
	defer func() {
		done := make(chan struct{})
		disconnectErr := s.sendReq(
			context.Background(),
			disconnectStreamReq{
				conn: conn,
				err:  ErrNotConnected,
				done: done,
			},
		)
		if disconnectErr == nil {
			<-done
		}
	}()

	// The handshake must be completed before we can start sending requests
	// to the remote signer.
	err = s.handshake(stream)
	if err != nil {
		return err
	}

	log.Infof("Remote signer connected and ready")

	readyDone := make(chan struct{})
	err = s.sendReq(context.Background(), markStreamReadyReq{
		conn: conn,
		done: readyDone,
	})
	if err != nil {
		return err
	}

	<-readyDone

	// Run holds an active wg entry from stream registration, so adding
	// per-stream I/O goroutines here is race-free with Stop's wg.Wait.
	s.wg.Add(1)
	go s.readLoop(conn, stream)

	s.wg.Add(1)
	go s.writeLoop(conn, stream)

	<-conn.done

	return conn.err
}

// Stop shuts down the SignCoordinator and waits until the main loop and all
// tracked goroutines exit.
func (s *SignCoordinator) Stop() {
	log.Infof("Stopping Sign Coordinator")
	defer log.Debugf("Sign coordinator stopped")

	s.stopOnce.Do(func() {
		s.mu.Lock()
		close(s.quit)
		s.mu.Unlock()
	})

	s.wg.Wait()
}

// receiveHandshake reads one pre-readiness message under ctx, honoring
// shutdown.
func (s *SignCoordinator) receiveHandshake(ctx context.Context,
	stream StreamServer) (*RSResponse, error) {

	type recvResult struct {
		msg *RSResponse
		err error
	}
	ch := make(chan recvResult, 1)

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()

		msg, err := stream.Recv()
		ch <- recvResult{
			msg: msg,
			err: err,
		}
	}()

	select {
	case res := <-ch:
		return res.msg, res.err

	case <-s.quit:
		return nil, ErrShuttingDown

	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// sendHandshake sends one pre-readiness message under ctx, honoring shutdown.
func (s *SignCoordinator) sendHandshake(ctx context.Context,
	stream StreamServer, req *watchonlyrpc.SignCoordinatorRequest) error {

	errChan := make(chan error, 1)

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		errChan <- stream.Send(req)
	}()

	select {
	case err := <-errChan:
		return err

	case <-s.quit:
		return ErrShuttingDown

	case <-ctx.Done():
		return ctx.Err()
	}
}

// wrapHandshakeIOErr preserves sentinel shutdown and context errors.
func wrapHandshakeIOErr(err error, action string) error {
	if errors.Is(err, ErrShuttingDown) ||
		errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, context.Canceled) {

		return err
	}

	return fmt.Errorf("error %s: %w", action, err)
}

// handshake performs the initial handshake with the remote signer. This must
// be done before any other requests are sent to the remote signer.
func (s *SignCoordinator) handshake(stream StreamServer) error {
	// Create a context with a timeout using the context from the stream as
	// the parent context. This ensures that we'll exit if either the stream
	// is closed by the remote signer or if we time out.
	ctxt, cancel := context.WithTimeout(
		stream.Context(), s.requestTimeout,
	)
	defer cancel()

	msg, err := s.receiveHandshake(ctxt, stream)
	if err != nil {
		return wrapHandshakeIOErr(
			err, "receiving initial remote signer "+
				"registration message",
		)
	}

	if msg.GetRefRequestId() != handshakeRequestID {
		return fmt.Errorf("initial request ID must be %d, but is: %d",
			handshakeRequestID, msg.GetRefRequestId())
	}

	regReq, ok := msg.GetSignResponseType().(*watchonlyrpc.
		SignCoordinatorResponse_SignerRegistration)
	if !ok {
		return fmt.Errorf("expected registration message, but got: %T",
			msg.GetSignResponseType())
	}

	// TODO(viktor): This could be extended to validate the version
	// of the remote signer in the future.
	if regReq.SignerRegistration.GetRegistrationInfo() == "" {
		return errors.New("invalid remote signer registration info")
	}

	// Todo(viktor): The RegistrationChallenge in the
	// signerRegistration should likely also be signed here.

	complete := &watchonlyrpc.RegistrationResponse_RegistrationComplete{
		// TODO(viktor): The signature should be generated by signing
		// the RegistrationChallenge contained in the SignerRegistration
		// message in the future.
		// The RegistrationInfo could also be extended to include info
		// about the watch-only node in the future.
		RegistrationComplete: &watchonlyrpc.RegistrationComplete{
			Signature:        "",
			RegistrationInfo: "watch-only registration info",
		},
	}

	// Send a message to the client to indicate that the registration has
	// successfully completed.
	req := &watchonlyrpc.SignCoordinatorRequest_RegistrationResponse{
		RegistrationResponse: &watchonlyrpc.RegistrationResponse{
			RegistrationResponseType: complete,
		},
	}

	regCompleteMsg := &watchonlyrpc.SignCoordinatorRequest{
		RequestId:       handshakeRequestID,
		SignRequestType: req,
	}

	err = s.sendHandshake(ctxt, stream, regCompleteMsg)
	if err != nil {
		return wrapHandshakeIOErr(
			err, "sending registration complete message to remote "+
				"signer",
		)
	}

	return nil
}

// readLoop reads responses from stream until an error disconnects conn.
func (s *SignCoordinator) readLoop(conn *streamConn, stream StreamServer) {
	defer s.wg.Done()

	for {
		resp, err := stream.Recv()
		if err != nil {
			_ = s.sendReq(
				context.Background(),
				disconnectStreamReq{
					conn: conn,
					err:  err,
				},
			)

			return
		}

		// Deliver each inbound response synchronously before the next
		// Recv so a response followed immediately by EOF reaches its
		// caller before disconnect fails pending requests.
		err = s.sendReq(context.Background(), deliverSignResultReq{
			conn: conn,
			id:   resp.GetRefRequestId(),
			res:  fn.Ok(resp),
		})
		if err != nil {
			return
		}
	}
}

// writeLoop drains outbound requests on conn until disconnect or shutdown,
// reporting individual Send errors to their pending request.
func (s *SignCoordinator) writeLoop(conn *streamConn, stream StreamServer) {
	defer s.wg.Done()

	for {
		select {
		case <-conn.done:
			return

		case req := <-conn.send:
			err := stream.Send(req)
			if err == nil {
				continue
			}

			sendErr := s.sendReq(
				context.Background(),
				deliverSignResultReq{
					conn: conn,
					id:   req.GetRequestId(),
					res:  fn.Err[*RSResponse](err),
				},
			)
			if sendErr != nil {
				return
			}
		}
	}
}

// StartReceiving is the main receive loop that receives responses from the
// remote signer. Responses must have a RequestID that corresponds to requests
// which are waiting for a response; otherwise, the response is ignored.
func (s *SignCoordinator) StartReceiving() {
	defer s.wg.Done()

	stream, disconnected, err := s.activeStreamSnapshot()
	if err != nil {
		// Send the error over the error channel, so that the
		// main Run method can return the error.
		s.receiveErrChan <- err

		return
	}

	for {
		// If we've been disconnected, we can't receive any longer.
		select {
		case <-disconnected:
			return
		default:
		}

		resp, err := stream.Recv()
		if err != nil {
			select {
			// If we've already shut down, the main Run method will
			// not be able to receive any error sent over the error
			// channel. So we just return.
			case <-s.quit:

			// Send the error over the error channel, so that the
			// main Run method can return the error.
			case s.receiveErrChan <- err:
			}

			return
		}

		reqInfo, ok := s.responses.Load(resp.GetRefRequestId())

		if ok {
			select {
			// We should always be able to send over the response
			// channel, as the channel allows for a buffer of 1, and
			// we shouldn't have multiple requests and responses for
			// the same request ID.
			case reqInfo.respChan <- resp:

			case <-s.quit:
				return

			// This request was canceled, do not try to send any
			// response for this request ID.
			case <-reqInfo.respQuit:

			// The timeout case should be unreachable, as we should
			// always be able to send 1 response over the response
			// channel.
			// We keep this case just to avoid a scenario where the
			// receive loop would be blocked if we receive multiple
			// responses for the same request ID.
			case <-time.After(s.requestTimeout):
			}
		}

		// If there's no response channel, the thread waiting for the
		// response has most likely timed out. We therefore ignore the
		// response. The other scenario where we don't have a response
		// channel would be if we received a response for a request that
		// we didn't send. This should never happen, but if it does, we
		// ignore the response.

		select {
		case <-s.quit:
			return
		default:
		}
	}
}

// WaitUntilConnected waits until the remote signer has connected. If the remote
// signer does not connect within the configured startup timeout, or if the
// passed context is canceled, an error is returned. A startup timeout of 0
// means that we wait indefinitely for the remote signer to connect.
func (s *SignCoordinator) WaitUntilConnected(ctx context.Context) error {
	replyCh := make(chan (<-chan struct{}), 1)
	err := s.sendReq(ctx, waitReadyReq{
		reply: replyCh,
	})
	if err != nil {
		return err
	}

	return s.waitReady(ctx, <-replyCh)
}

// waitReady blocks until ready closes, shutdown starts, ctx cancels, or
// startupTimeout elapses.
func (s *SignCoordinator) waitReady(ctx context.Context,
	ready <-chan struct{}) error {

	select {
	case <-ready:
		return nil

	default:
	}

	// A startup timeout of 0 means that we wait indefinitely, which we
	// achieve by leaving the timeout channel nil so that it never fires.
	var timeout <-chan time.Time
	if s.startupTimeout > 0 {
		timer := time.NewTimer(s.startupTimeout)
		defer timer.Stop()
		timeout = timer.C
	}

	select {
	case <-ready:
		return nil

	case <-s.quit:
		return ErrShuttingDown

	case <-ctx.Done():
		return ctx.Err()

	case <-timeout:
		return ErrConnectTimeout
	}
}

// activeStreamSnapshot returns the currently active stream together with the
// disconnect signal that belongs to the same stream generation.
func (s *SignCoordinator) activeStreamSnapshot() (StreamServer,
	<-chan struct{}, error) {

	s.mu.Lock()
	defer s.mu.Unlock()

	select {
	case <-s.quit:
		return nil, nil, ErrShuttingDown
	default:
	}

	if !s.clientConnected || s.stream == nil || s.disconnected == nil {
		return nil, nil, ErrNotConnected
	}

	return s.stream, s.disconnected, nil
}

// createResponseChannel creates a response channel for the given request ID and
// inserts it into the responses map. The function returns a cleanup function
// which removes the channel from the responses map, and the caller must ensure
// that this cleanup function is executed once the thread that's waiting for
// the response is done.
func (s *SignCoordinator) createResponseChannel(requestID uint64,
	respQuit <-chan struct{}) func() {

	// Create a new response channel.
	respChan := make(chan *RSResponse, 1)

	// Insert the response channel and request lifecycle channel into the
	// map.
	s.responses.Store(requestID, requestInfo{
		respChan: respChan,
		respQuit: respQuit,
	})

	// Create a cleanup function that will delete the response channel.
	return func() {
		select {
		// If we have timed out, there could be a very unlikely
		// scenario where we did receive a response before we managed to
		// grab the lock in the cleanup func. In that case, we'll just
		// ignore the response. We should still clean up the response
		// channel though.
		case <-respChan:
		default:
		}

		s.responses.Delete(requestID)
	}
}

// isRetryableSendErr reports whether a stream request failed due to a
// disconnect or unavailable transport safe to retry for idempotent RPCs.
func isRetryableSendErr(err error) bool {
	if errors.Is(err, ErrNotConnected) {
		return true
	}

	st, ok := status.FromError(err)

	return ok && st.Code() == codes.Unavailable
}

// decodeResponse translates a signer error payload or returns resp.
func decodeResponse(requestID uint64, resp *RSResponse) (*RSResponse, error) {
	// Type alias to keep the line below within the 80-character limit.
	type sErr = watchonlyrpc.SignCoordinatorResponse_SignerError

	errorResp, ok := resp.GetSignResponseType().(*sErr)
	if ok {
		errStr := errorResp.SignerError.GetError()

		log.Debugf("Received an error response from remote "+
			"signer for request ID %d. Error: %v",
			requestID, errStr)

		return nil, errors.New(errStr)
	}

	log.Debugf("Received remote signer %T response for request ID %d",
		resp.GetSignResponseType(), requestID)

	log.Tracef("Remote signer response content: %v",
		formatSignCoordinatorMsg(resp))

	return resp, nil
}

// getResponse waits for a response with the given request ID and returns the
// response if it is received. If the corresponding response from the remote
// signer is a SignerError, the error message is returned. If the response is
// not received within the given timeout, an error is returned.
//
// Note: Before calling this function, the caller must have created a response
// channel for the request ID.
func (s *SignCoordinator) getResponse(ctx context.Context, requestID uint64,
	disconnected <-chan struct{}) (*RSResponse, error) {

	respChan, ok := s.responses.Load(requestID)

	// Verify that we have a response channel for the request ID.
	if !ok {
		// It should be impossible to reach this case, as we create the
		// response channel before sending the request.
		return nil, fmt.Errorf("no response channel found for "+
			"request ID %d", requestID)
	}

	// Wait for the response to arrive.
	select {
	case resp, ok := <-respChan.respChan:
		if !ok {
			// If the response channel was closed, we return an
			// error as the receiving thread must have timed out
			// before we managed to grab the response.
			return nil, ErrRequestTimeout
		}

		return decodeResponse(requestID, resp)

	case <-disconnected:
		log.Debugf("Stopped waiting for remote signer response for "+
			"request ID %d as the stream has been closed",
			requestID)

		return nil, ErrNotConnected

	case <-s.quit:
		log.Debugf("Stopped waiting for remote signer response for "+
			"request ID %d as we're shutting down", requestID)

		return nil, ErrShuttingDown

	case <-ctx.Done():
		log.Debugf("Context cancelled while waiting for remote signer "+
			"response for request ID %d", requestID)

		return nil, ctx.Err()

	case <-time.After(s.requestTimeout):
		log.Debugf("Remote signer response timed out for request ID %d",
			requestID)

		return nil, ErrRequestTimeout
	}
}

// registerRequest registers a new request with the SignCoordinator, ensuring it
// awaits the handling of the request before shutting down. The function returns
// a Done function that must be executed once the request has been handled.
func (s *SignCoordinator) registerRequest() (func(), error) {
	// We lock the mutex to ensure that we can't have a race where we'd
	// register a request while shutting down.
	s.mu.Lock()
	defer s.mu.Unlock()

	select {
	case <-s.quit:
		return nil, ErrShuttingDown
	default:
	}

	s.wg.Add(1)

	return func() {
		s.wg.Done()
	}, nil
}

// Ping sends a ping request to the remote signer and waits for a pong response.
func (s *SignCoordinator) Ping(ctx context.Context,
	timeout time.Duration) (bool, error) {

	req := &watchonlyrpc.SignCoordinatorRequest_Ping{
		Ping: true,
	}

	// As we're pinging, we will time out the request if we don't receive a
	// response within the timeout.
	ctxt, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	return processRequest(
		ctxt, s,
		func(reqId uint64) watchonlyrpc.SignCoordinatorRequest {
			return watchonlyrpc.SignCoordinatorRequest{
				RequestId:       reqId,
				SignRequestType: req,
			}
		},
		func(resp *RSResponse) bool {
			return resp.GetPong()
		},
		retryOnDisconnect,
	)
}

// DeriveSharedKey sends a SharedKeyRequest to the remote signer and waits for
// the corresponding response.
//
// NOTE: This is part of the RemoteSignerRequests interface.
func (s *SignCoordinator) DeriveSharedKey(ctx context.Context,
	in *signrpc.SharedKeyRequest,
	_ ...grpc.CallOption) (*signrpc.SharedKeyResponse, error) {

	req := &watchonlyrpc.SignCoordinatorRequest_SharedKeyRequest{
		SharedKeyRequest: in,
	}

	return processRequest(
		ctx, s,
		func(reqId uint64) watchonlyrpc.SignCoordinatorRequest {
			return watchonlyrpc.SignCoordinatorRequest{
				RequestId:       reqId,
				SignRequestType: req,
			}
		},
		func(resp *RSResponse) *signrpc.SharedKeyResponse {
			return resp.GetSharedKeyResponse()
		},
		noRequestRetry,
	)
}

// MuSig2Cleanup sends a MuSig2CleanupRequest to the remote signer and waits for
// the corresponding response.
//
// NOTE: This is part of the RemoteSignerRequests interface.
func (s *SignCoordinator) MuSig2Cleanup(ctx context.Context,
	in *signrpc.MuSig2CleanupRequest,
	_ ...grpc.CallOption) (*signrpc.MuSig2CleanupResponse, error) {

	req := &watchonlyrpc.SignCoordinatorRequest_MuSig2CleanupRequest{
		MuSig2CleanupRequest: in,
	}

	return processRequest(
		ctx, s,
		func(reqId uint64) watchonlyrpc.SignCoordinatorRequest {
			return watchonlyrpc.SignCoordinatorRequest{
				RequestId:       reqId,
				SignRequestType: req,
			}
		},
		func(resp *RSResponse) *signrpc.MuSig2CleanupResponse {
			return resp.GetMuSig2CleanupResponse()
		},
		noRequestRetry,
	)
}

// MuSig2CombineSig sends a MuSig2CombineSigRequest to the remote signer and
// waits for the corresponding response.
//
// NOTE: This is part of the RemoteSignerRequests interface.
func (s *SignCoordinator) MuSig2CombineSig(ctx context.Context,
	in *signrpc.MuSig2CombineSigRequest,
	_ ...grpc.CallOption) (*signrpc.MuSig2CombineSigResponse, error) {

	req := &watchonlyrpc.SignCoordinatorRequest_MuSig2CombineSigRequest{
		MuSig2CombineSigRequest: in,
	}

	return processRequest(
		ctx, s,
		func(reqId uint64) watchonlyrpc.SignCoordinatorRequest {
			return watchonlyrpc.SignCoordinatorRequest{
				RequestId:       reqId,
				SignRequestType: req,
			}
		},
		func(resp *RSResponse) *signrpc.MuSig2CombineSigResponse {
			return resp.GetMuSig2CombineSigResponse()
		},
		noRequestRetry,
	)
}

// MuSig2CreateSession sends a MuSig2SessionRequest to the remote signer and
// waits for the corresponding response.
//
// NOTE: This is part of the RemoteSignerRequests interface.
func (s *SignCoordinator) MuSig2CreateSession(ctx context.Context,
	in *signrpc.MuSig2SessionRequest,
	_ ...grpc.CallOption) (*signrpc.MuSig2SessionResponse, error) {

	req := &watchonlyrpc.SignCoordinatorRequest_MuSig2SessionRequest{
		MuSig2SessionRequest: in,
	}

	return processRequest(
		ctx, s,
		func(reqId uint64) watchonlyrpc.SignCoordinatorRequest {
			return watchonlyrpc.SignCoordinatorRequest{
				RequestId:       reqId,
				SignRequestType: req,
			}
		},
		func(resp *RSResponse) *signrpc.MuSig2SessionResponse {
			return resp.GetMuSig2SessionResponse()
		},
		noRequestRetry,
	)
}

// MuSig2RegisterNonces sends a MuSig2RegisterNoncesRequest to the remote signer
// and waits for the corresponding response.
//
// NOTE: This is part of the RemoteSignerRequests interface.
func (s *SignCoordinator) MuSig2RegisterNonces(ctx context.Context,
	in *signrpc.MuSig2RegisterNoncesRequest,
	_ ...grpc.CallOption) (*signrpc.MuSig2RegisterNoncesResponse,
	error) {

	req := &watchonlyrpc.SignCoordinatorRequest_MuSig2RegisterNoncesRequest{
		MuSig2RegisterNoncesRequest: in,
	}

	type muSig2RegisterNoncesResp = *signrpc.MuSig2RegisterNoncesResponse

	return processRequest(
		ctx, s,
		func(reqId uint64) watchonlyrpc.SignCoordinatorRequest {
			return watchonlyrpc.SignCoordinatorRequest{
				RequestId:       reqId,
				SignRequestType: req,
			}
		},
		func(resp *RSResponse) muSig2RegisterNoncesResp {
			return resp.GetMuSig2RegisterNoncesResponse()
		},
		noRequestRetry,
	)
}

// MuSig2RegisterCombinedNonce sends a MuSig2RegisterCombinedNonce to
// the remote signer and waits for the corresponding response.
func (s *SignCoordinator) MuSig2RegisterCombinedNonce(ctx context.Context,
	in *signrpc.MuSig2RegisterCombinedNonceRequest,
	_ ...grpc.CallOption) (*signrpc.MuSig2RegisterCombinedNonceResponse,
	error) {

	req := &watchonlyrpc.SignCoordinatorRequest_MuSig2CombinedNoncesReq{
		MuSig2CombinedNoncesReq: in,
	}

	type muSig2RegCombNResp = *signrpc.MuSig2RegisterCombinedNonceResponse

	return processRequest(
		ctx, s,
		func(reqId uint64) watchonlyrpc.SignCoordinatorRequest {
			return watchonlyrpc.SignCoordinatorRequest{
				RequestId:       reqId,
				SignRequestType: req,
			}
		},
		func(resp *RSResponse) muSig2RegCombNResp {
			return resp.GetMuSig2CombNoncesResp()
		},
		noRequestRetry,
	)
}

// MuSig2GetCombinedNonce sends a MuSig2GetCombinedNonceRequest to the
// remote signer and waits for the corresponding response.
func (s *SignCoordinator) MuSig2GetCombinedNonce(ctx context.Context,
	in *signrpc.MuSig2GetCombinedNonceRequest,
	_ ...grpc.CallOption) (*signrpc.MuSig2GetCombinedNonceResponse, error) {

	req := &watchonlyrpc.SignCoordinatorRequest_MuSig2GetCombinedNoncesReq{
		MuSig2GetCombinedNoncesReq: in,
	}

	type muSig2GetCombNonceResp = *signrpc.MuSig2GetCombinedNonceResponse

	return processRequest(
		ctx, s,
		func(reqId uint64) watchonlyrpc.SignCoordinatorRequest {
			return watchonlyrpc.SignCoordinatorRequest{
				RequestId:       reqId,
				SignRequestType: req,
			}
		},
		func(resp *RSResponse) muSig2GetCombNonceResp {
			return resp.GetMuSig2GetCombNoncesResp()
		},
		noRequestRetry,
	)
}

// MuSig2Sign sends a MuSig2SignRequest to the remote signer and waits for the
// corresponding response.
//
// NOTE: This is part of the RemoteSignerRequests interface.
func (s *SignCoordinator) MuSig2Sign(ctx context.Context,
	in *signrpc.MuSig2SignRequest,
	_ ...grpc.CallOption) (*signrpc.MuSig2SignResponse, error) {

	req := &watchonlyrpc.SignCoordinatorRequest_MuSig2SignRequest{
		MuSig2SignRequest: in,
	}

	return processRequest(
		ctx, s,
		func(reqId uint64) watchonlyrpc.SignCoordinatorRequest {
			return watchonlyrpc.SignCoordinatorRequest{
				RequestId:       reqId,
				SignRequestType: req,
			}
		},
		func(resp *RSResponse) *signrpc.MuSig2SignResponse {
			return resp.GetMuSig2SignResponse()
		},
		noRequestRetry,
	)
}

// SignMessage sends a SignMessageReq to the remote signer and waits for the
// corresponding response.
//
// NOTE: This is part of the RemoteSignerRequests interface.
func (s *SignCoordinator) SignMessage(ctx context.Context,
	in *signrpc.SignMessageReq,
	_ ...grpc.CallOption) (*signrpc.SignMessageResp, error) {

	req := &watchonlyrpc.SignCoordinatorRequest_SignMessageReq{
		SignMessageReq: in,
	}

	return processRequest(
		ctx, s,
		func(reqId uint64) watchonlyrpc.SignCoordinatorRequest {
			return watchonlyrpc.SignCoordinatorRequest{
				RequestId:       reqId,
				SignRequestType: req,
			}
		},
		func(resp *RSResponse) *signrpc.SignMessageResp {
			return resp.GetSignMessageResp()
		},
		retryOnDisconnect,
	)
}

// SignPsbt sends a SignPsbtRequest to the remote signer and waits for the
// corresponding response.
//
// NOTE: This is part of the RemoteSignerRequests interface.
func (s *SignCoordinator) SignPsbt(ctx context.Context,
	in *walletrpc.SignPsbtRequest,
	_ ...grpc.CallOption) (*walletrpc.SignPsbtResponse, error) {

	req := &watchonlyrpc.SignCoordinatorRequest_SignPsbtRequest{
		SignPsbtRequest: in,
	}

	return processRequest(
		ctx, s,
		func(reqId uint64) watchonlyrpc.SignCoordinatorRequest {
			return watchonlyrpc.SignCoordinatorRequest{
				RequestId:       reqId,
				SignRequestType: req,
			}
		},
		func(resp *RSResponse) *walletrpc.SignPsbtResponse {
			return resp.GetSignPsbtResponse()
		},
		retryOnDisconnect,
	)
}

// processRequestAttempt performs one attempt to send a request to the remote
// signer and receive its response.
//
// Return values:
//  1. shouldRetry: true if the caller may safely retry this request after
//     a transient disconnect.
//  2. R: the extracted RPC response when the request succeeded. Undefined
//     when shouldRetry is true or err is non-nil.
//  3. error: a terminal error for this request attempt. If non-nil, the
//     caller should stop retrying and return the error.
func processRequestAttempt[R comparable](ctx context.Context,
	s *SignCoordinator,
	generateRequest func(uint64) watchonlyrpc.SignCoordinatorRequest,
	extractResponse func(*RSResponse) R, retryPolicy requestRetryPolicy) (
	bool, R, error) {

	var zero R

	// Wait for the remote signer to connect. If the remote signer doesn't
	// connect within the configured connection timeout, or before the ctx
	// times out, we will return an error.
	err := s.WaitUntilConnected(ctx)
	if err != nil {
		return false, zero, err
	}

	stream, disconnected, err := s.activeStreamSnapshot()
	if retryPolicy == retryOnDisconnect && errors.Is(err, ErrNotConnected) {
		return true, zero, nil
	}
	if err != nil {
		return false, zero, err
	}

	reqID := s.nextRequestID.Add(1)
	req := generateRequest(reqID)

	reqCtx, cancelReq := context.WithCancel(ctx)
	cleanUpChannel := s.createResponseChannel(reqID, reqCtx.Done())
	defer func() {
		cancelReq()
		cleanUpChannel()
	}()

	log.Debugf("Sending a %T to the remote signer with request ID %d",
		req.SignRequestType, reqID)

	log.Tracef("Request content: %v", formatSignCoordinatorMsg(&req))

	// Send the request to the remote signer. Note that stream.Send is not
	// safe for concurrent use and that we specifically lock the sendMu
	// below and not general struct mutex, to keep the locking scope
	// minimal.
	s.sendMu.Lock()
	err = stream.Send(&req)
	s.sendMu.Unlock()

	if err != nil {
		if retryPolicy == retryOnDisconnect &&
			isRetryableSendErr(err) {

			log.Debugf("Remote signer disconnected while sending "+
				"request ID %d. Retrying request...", reqID)

			return true, zero, nil
		}

		return false, zero, err
	}

	// Wait for the remote signer response for the given request. We will
	// wait for the configured request timeout, or until the context is
	// cancelled/timed out.
	resp, err := s.getResponse(reqCtx, reqID, disconnected)
	if retryPolicy == retryOnDisconnect && errors.Is(err, ErrNotConnected) {
		log.Debugf("Remote signer disconnected while waiting for "+
			"response for request ID %d. Retrying "+
			"request...", reqID)

		return true, zero, nil
	}
	if err != nil {
		return false, zero, err
	}

	rpcResp := extractResponse(resp)
	if rpcResp == zero {
		return false, zero, ErrUnexpectedResponse
	}

	return false, rpcResp, nil
}

// processRequest is a generic function that sends a request to the remote
// signer and waits for the corresponding response. If a timeout is set, the
// function will limit the execution time of the entire function to the
// specified timeout. If it is not set, configured timeouts will be used for
// the individual operations within the function.
func processRequest[R comparable](ctx context.Context, s *SignCoordinator,
	generateRequest func(uint64) watchonlyrpc.SignCoordinatorRequest,
	extractResponse func(*RSResponse) R,
	retryPolicy requestRetryPolicy) (R, error) {

	var zero R

	done := make(chan struct{})
	err := s.sendReq(ctx, registerRPCCallReq{
		done: done,
	})
	if err != nil {
		return zero, err
	}

	// Wait unconditionally for runLoop to execute wg.Add(1) and close
	// done. Because reqChan is unbuffered, sendReq returning nil means
	// runLoop already accepted this request, so returning early on ctx
	// cancellation would leak the WaitGroup count and deadlock Stop.
	<-done
	defer s.wg.Done()

	for {
		resp, err := s.sendSignReq(ctx, generateRequest)
		if err != nil {
			if retryPolicy == retryOnDisconnect &&
				isRetryableSendErr(err) {

				// retryOnDisconnect calls are stateless, so the
				// next attempt safely waits for a replacement
				// ready stream with a fresh request ID and
				// cloned wire payload.
				continue
			}

			return zero, err
		}

		rpcResp := extractResponse(resp)
		if rpcResp == zero {
			return zero, ErrUnexpectedResponse
		}

		return rpcResp, nil
	}
}

// registerSignRequest allocates a request ID and result channel on active
// stream.
func (s *SignCoordinator) registerSignRequest(ctx context.Context) (*streamConn,
	uint64, chan fn.Result[*RSResponse], error) {

	for {
		replyCh := make(chan signReqReply, 1)
		err := s.sendReq(ctx, registerSignReq{
			reply: replyCh,
		})
		if err != nil {
			return nil, 0, nil, err
		}

		reply := <-replyCh
		if reply.conn != nil {
			return reply.conn, reply.id, reply.resCh, nil
		}

		err = s.waitReady(ctx, reply.ready)
		if err != nil {
			return nil, 0, nil, err
		}
	}
}

// settleResult maps a completed request result into a decoded reply or error.
func settleResult(id uint64, res fn.Result[*RSResponse]) (*RSResponse, error) {
	resp, err := res.Unpack()
	if err != nil {
		return nil, err
	}

	return decodeResponse(id, resp)
}

// sendSignReq registers, sends, and awaits one stream signing request.
func (s *SignCoordinator) sendSignReq(ctx context.Context,
	generateRequest func(uint64) watchonlyrpc.SignCoordinatorRequest) (
	*RSResponse, error) {

	conn, id, resCh, err := s.registerSignRequest(ctx)
	if err != nil {
		return nil, err
	}

	settled := false
	defer func() {
		if settled {
			return
		}

		// Remove an expired or canceled request from pending so it
		// cannot linger if it never received a reply or disconnect.
		_ = s.sendReq(context.Background(), cancelSignReq{
			conn: conn,
			id:   id,
		})
	}()

	// Arm per-request timeout only after registering on the active stream.
	timer := time.NewTimer(s.requestTimeout)
	defer timer.Stop()

	req := generateRequest(id)

	// Deep-clone into an attempt-local message so caller buffer reuse
	// after cancel/timeout or retries cannot mutate an in-flight write.
	wireReq := proto.CloneOf(&req)
	log.Debugf("Sending a %T to the remote signer with request ID %d",
		wireReq.SignRequestType, id)

	log.Tracef("Request content: %v", formatSignCoordinatorMsg(wireReq))

	select {
	// Hand the cloned wire message off to this stream's writeLoop.
	case conn.send <- wireReq:

	// writeLoop failed Send (or stream disconnected) before handoff.
	case res := <-resCh:
		settled = true

		return settleResult(id, res)

	// Coordinator Stop began shutdown; shutdownLoop fails pending calls.
	case <-s.quit:
		settled = true

		return nil, ErrShuttingDown

	// Caller canceled before handoff; deferred cleanup removes pending.
	case <-ctx.Done():
		return nil, ctx.Err()

	// Request deadline expired before handoff; deferred cleanup runs.
	case <-timer.C:
		return nil, ErrRequestTimeout
	}

	select {
	// Await the peer response or write/disconnect failure on this stream.
	case res := <-resCh:
		settled = true

		return settleResult(id, res)

	// Coordinator Stop began shutdown; shutdownLoop fails pending calls.
	case <-s.quit:
		settled = true

		return nil, ErrShuttingDown

	// Caller canceled awaiting reply; deferred cleanup removes pending.
	case <-ctx.Done():
		return nil, ctx.Err()

	// Request deadline expired awaiting reply; deferred cleanup runs.
	case <-timer.C:
		return nil, ErrRequestTimeout
	}
}
