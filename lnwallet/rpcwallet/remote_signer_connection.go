package rpcwallet

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/x509"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/lightningnetwork/lnd/lnrpc/signrpc"
	"github.com/lightningnetwork/lnd/lnrpc/walletrpc"
	"github.com/lightningnetwork/lnd/lnrpc/watchonlyrpc"
	"github.com/lightningnetwork/lnd/macaroons"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"gopkg.in/macaroon.v2"
)

type (
	StreamClient = watchonlyrpc.WatchOnly_SignCoordinatorStreamsClient
	StreamServer = watchonlyrpc.WatchOnly_SignCoordinatorStreamsServer
)

// RemoteSignerConnection is an interface that abstracts the communication with
// a remote signer. It extends the RemoteSignerRequests interface, and adds some
// additional methods to manage the connection and verify the health of the
// remote signer.
type RemoteSignerConnection interface {
	// RemoteSignerRequests is an interface that defines the requests that
	// can be sent to a remote signer.
	RemoteSignerRequests

	// Timeout returns the set connection timeout for the remote signer.
	Timeout() time.Duration

	// RequestTimeout returns the timeout that should be used for
	// per-request RPC calls to the remote signer.
	RequestTimeout() time.Duration

	// Ready returns a channel that nil gets sent over once the remote
	// signer is ready to accept requests. Note that an error will be sent
	// over the returned channel if the passed context expires before the
	// remote signer is ready to accept requests.
	Ready(ctx context.Context) chan error

	// Stop gracefully disconnects from the remote signer.
	Stop()

	// Ping verifies that the remote signer is still responsive.
	Ping(ctx context.Context, timeout time.Duration) error
}

// RemoteSignerRequests is an interface that defines the requests that can be
// sent to a remote signer. It's a subset of the signrpc.SignerClient and
// wallet/signing RPC interfaces used for remote signer coordination.
type RemoteSignerRequests interface {
	// DeriveSharedKey sends a SharedKeyRequest to the remote signer and
	// waits for the corresponding response.
	DeriveSharedKey(ctx context.Context,
		in *signrpc.SharedKeyRequest,
		opts ...grpc.CallOption) (*signrpc.SharedKeyResponse, error)

	// MuSig2Cleanup sends a MuSig2CleanupRequest to the remote signer and
	// waits for the corresponding response.
	MuSig2Cleanup(ctx context.Context,
		in *signrpc.MuSig2CleanupRequest,
		opts ...grpc.CallOption) (*signrpc.MuSig2CleanupResponse, error)

	// MuSig2CombineSig sends a MuSig2CombineSigRequest to the remote signer
	// and waits for the corresponding response.
	MuSig2CombineSig(ctx context.Context,
		in *signrpc.MuSig2CombineSigRequest,
		opts ...grpc.CallOption) (*signrpc.MuSig2CombineSigResponse,
		error)

	// MuSig2CreateSession sends a MuSig2SessionRequest to the remote signer
	// and waits for the corresponding response.
	MuSig2CreateSession(ctx context.Context,
		in *signrpc.MuSig2SessionRequest,
		opts ...grpc.CallOption) (*signrpc.MuSig2SessionResponse, error)

	// MuSig2RegisterNonces sends a MuSig2RegisterNoncesRequest to the
	// remote signer and waits for the corresponding response.
	MuSig2RegisterNonces(ctx context.Context,
		in *signrpc.MuSig2RegisterNoncesRequest,
		opts ...grpc.CallOption) (*signrpc.MuSig2RegisterNoncesResponse,
		error)

	// MuSig2Sign sends a MuSig2SignRequest to the remote signer and waits
	// for the corresponding response.
	MuSig2Sign(ctx context.Context,
		in *signrpc.MuSig2SignRequest,
		opts ...grpc.CallOption) (*signrpc.MuSig2SignResponse, error)

	// SignMessage sends a SignMessageReq to the remote signer and waits for
	// the corresponding response.
	SignMessage(ctx context.Context,
		in *signrpc.SignMessageReq,
		opts ...grpc.CallOption) (*signrpc.SignMessageResp, error)

	// SignPsbt sends a SignPsbtRequest to the remote signer and waits for
	// the corresponding response.
	SignPsbt(ctx context.Context, in *walletrpc.SignPsbtRequest,
		opts ...grpc.CallOption) (*walletrpc.SignPsbtResponse, error)

	// MuSig2RegisterCombinedNonce sends a MuSig2RegisterCombinedNonce to
	// the remote signer and waits for the corresponding response.
	MuSig2RegisterCombinedNonce(ctx context.Context,
		in *signrpc.MuSig2RegisterCombinedNonceRequest,
		opts ...grpc.CallOption) (
		*signrpc.MuSig2RegisterCombinedNonceResponse, error)

	// MuSig2GetCombinedNonce sends a MuSig2GetCombinedNonceRequest to the
	// remote signer and waits for the corresponding response.
	MuSig2GetCombinedNonce(ctx context.Context,
		in *signrpc.MuSig2GetCombinedNonceRequest,
		opts ...grpc.CallOption) (
		*signrpc.MuSig2GetCombinedNonceResponse, error)
}

// OutboundConnection is the watch-only node's side of a setup where the
// watch-only node dials the signer. The connection is outbound as seen from
// the watch-only node, which is the same connection the signer sees as
// inbound, and is why such a signer is configured as an "inbound" remote
// signer.
//
// NOTE: Throughout this package, "inbound" and "outbound" describe the
// direction as seen by the node whose code you are reading, so the same
// connection carries both labels depending on the side. See InboundConnection
// for the opposite arrangement.
type OutboundConnection struct {
	// Embedded signrpc.SignerClient and walletrpc.WalletKitClient to
	// implement the RemoteSigner interface.
	signrpc.SignerClient
	walletrpc.WalletKitClient
	watchonlyrpc.WatchOnlyClient

	// The ConnectionCfg containing connection details of the remote signer.
	cfg lncfg.ConnectionCfg

	// conn represents the connection to the remote signer.
	conn *grpc.ClientConn
}

// NewOutboundConnection creates a new OutboundConnection instance.
// The function sets up a connection to the remote signer node.
func NewOutboundConnection(ctx context.Context,
	cfg lncfg.ConnectionCfg) (*OutboundConnection, error) {

	remoteSigner := &OutboundConnection{
		cfg: cfg,
	}

	err := remoteSigner.connect(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("error connecting to the remote "+
			"signing node through RPC: %w", err)
	}

	return remoteSigner, nil
}

// Ready returns a channel that nil gets sent over once the connection to the
// remote signer is set up and the remote signer is ready to accept requests.
//
// NOTE: This is part of the RemoteSignerConnection interface.
func (r *OutboundConnection) Ready(_ context.Context) chan error {
	// We dialled the signer in the constructor, so it is ready as soon as
	// this connection exists. Therefore, we always send nil here to signal
	// that we are ready.
	readyChan := make(chan error, 1)
	readyChan <- nil

	return readyChan
}

// Ping verifies that the remote signer is still responsive.
//
// NOTE: This is part of the RemoteSignerConnection interface.
func (r *OutboundConnection) Ping(ctx context.Context,
	timeout time.Duration) error {

	newConn, err := r.connectRPC(ctx, timeout)
	if err != nil {
		return fmt.Errorf("error connecting to the remote "+
			"signing node through RPC: %v", err)
	}

	defer func() {
		err = newConn.Close()
		if err != nil {
			log.Warnf("Failed to ping connection check to remote "+
				"signing node: %v", err)
		}
	}()

	return nil
}

// Timeout returns the set connection timeout for the remote signer.
//
// NOTE: This is part of the RemoteSignerConnection interface.
func (r *OutboundConnection) Timeout() time.Duration {
	return r.cfg.Timeout
}

// RequestTimeout returns the timeout that should be used for per-request RPC
// calls to the remote signer.
//
// NOTE: This is part of the RemoteSignerConnection interface.
func (r *OutboundConnection) RequestTimeout() time.Duration {
	return r.cfg.Timeout
}

// Stop closes the connection to the remote signer.
//
// NOTE: This is part of the RemoteSignerConnection interface.
func (r *OutboundConnection) Stop() {
	if r.conn != nil {
		err := r.conn.Close()
		if err != nil {
			log.Errorf("error closing remote signer connection: %v",
				err)
		}
	}
}

// connect tries to establish an RPC connection to the configured host:port with
// the supplied certificate and macaroon.
func (r *OutboundConnection) connect(ctx context.Context,
	cfg lncfg.ConnectionCfg) error {

	conn, err := r.connectRPC(ctx, cfg.Timeout)
	if err != nil {
		return fmt.Errorf("unable to connect to remote signer: %w", err)
	}

	// If we were able to connect to the remote signer, we store the
	// connection in the OutboundConnection struct.
	r.conn = conn
	r.SignerClient = signrpc.NewSignerClient(conn)
	r.WalletKitClient = walletrpc.NewWalletKitClient(conn)
	r.WatchOnlyClient = watchonlyrpc.NewWatchOnlyClient(conn)

	return nil
}

// connectRPC tries to establish an RPC connection to the given host:port with
// the supplied certificate and macaroon.
func (r *OutboundConnection) connectRPC(ctx context.Context,
	timeout time.Duration) (*grpc.ClientConn, error) {

	return dialRemoteSignerRPC(ctx, r.cfg, timeout)
}

// dialRemoteSignerRPC keeps both connection directions on the same pinned-TLS,
// macaroon and bounded-dial path; the caller owns the returned connection.
func dialRemoteSignerRPC(ctx context.Context, cfg lncfg.ConnectionCfg,
	timeout time.Duration) (*grpc.ClientConn, error) {

	certBytes, err := os.ReadFile(cfg.TLSCertPath)
	if err != nil {
		return nil, fmt.Errorf("error reading TLS cert file %v: %w",
			cfg.TLSCertPath, err)
	}

	cp := x509.NewCertPool()
	if !cp.AppendCertsFromPEM(certBytes) {
		return nil, fmt.Errorf("credentials: failed to append " +
			"certificate")
	}

	macBytes, err := os.ReadFile(cfg.MacaroonPath)
	if err != nil {
		return nil, fmt.Errorf("error reading macaroon file %v: %w",
			cfg.MacaroonPath, err)
	}
	mac := &macaroon.Macaroon{}
	if err := mac.UnmarshalBinary(macBytes); err != nil {
		return nil, fmt.Errorf("error decoding macaroon: %w", err)
	}

	macCred, err := macaroons.NewMacaroonCredential(mac)
	if err != nil {
		return nil, fmt.Errorf("error creating creds: %w", err)
	}

	opts := []grpc.DialOption{
		grpc.WithTransportCredentials(credentials.NewClientTLSFromCert(
			cp, "",
		)),
		grpc.WithPerRPCCredentials(macCred),
		grpc.WithBlock(),
	}

	ctxt, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	conn, err := grpc.DialContext(ctxt, cfg.RPCHost, opts...)
	if err != nil {
		return nil, fmt.Errorf("unable to connect to RPC server: %w",
			err)
	}

	return conn, nil
}

// A compile time assertion to ensure OutboundConnection meets the
// RemoteSignerConnection interface.
var _ RemoteSignerConnection = (*OutboundConnection)(nil)

// InboundRemoteSignerConnection abstracts the watch-only node's side of a
// setup where the signer dials the watch-only node. The connection is inbound
// as seen from the watch-only node, and such a signer is correspondingly
// configured as an "outbound" remote signer. It extends the
// RemoteSignerConnection interface.
type InboundRemoteSignerConnection interface {
	RemoteSignerConnection

	// AddConnection hands the connection handler the stream that the signer
	// opened when it dialled this node, then blocks until that stream is
	// closed. Lnd can send requests to the signer over the stream for as
	// long as it is open.
	AddConnection(stream StreamServer) error
}

// InboundConnection is the watch-only node's side of a setup where the signer
// dials the watch-only node. The connection is inbound as seen from the
// watch-only node, which is the same connection the signer sees as outbound,
// and is why such a signer is configured as an "outbound" remote signer.
//
// NOTE: See OutboundConnection for the opposite arrangement, and for why the
// same connection carries both labels.
type InboundConnection struct {
	*SignCoordinator

	startupTimeout time.Duration
}

// NewInboundConnection creates a new InboundConnection instance. The
// startupTimeout bounds how long we wait for the remote signer to connect to
// us during startup, where 0 means that we wait indefinitely.
func NewInboundConnection(requestTimeout time.Duration,
	startupTimeout time.Duration) *InboundConnection {

	return &InboundConnection{
		startupTimeout: startupTimeout,
		SignCoordinator: NewSignCoordinator(
			requestTimeout, startupTimeout,
		),
	}
}

// Timeout returns the startup timeout for the remote signer, i.e. how long we
// wait for it to connect to us during startup. Unlike the outbound case, there
// is no connection for us to establish, so this is the only connection-related
// timeout that applies.
//
// NOTE: This is part of the RemoteSignerConnection interface.
func (r *InboundConnection) Timeout() time.Duration {
	return r.startupTimeout
}

// RequestTimeout returns the timeout that should be used for per-request RPC
// calls to the remote signer.
//
// NOTE: This is part of the RemoteSignerConnection interface.
func (r *InboundConnection) RequestTimeout() time.Duration {
	return r.SignCoordinator.requestTimeout
}

// Ready returns a channel that nil gets sent over once the remote signer
// connected and is ready to accept requests.
//
// NOTE: This is part of the RemoteSignerConnection interface.
func (r *InboundConnection) Ready(ctx context.Context) chan error {
	readyChan := make(chan error, 1)

	// We wait for the remote signer to connect in a go func and signal
	// over the channel once it's ready.
	go func() {
		log.Infof("Waiting for the remote signer to connect")

		readyChan <- r.SignCoordinator.WaitUntilConnected(ctx)
		close(readyChan)
	}()

	return readyChan
}

// Ping verifies that the remote signer is still responsive.
//
// NOTE: This is part of the RemoteSignerConnection interface.
func (r *InboundConnection) Ping(ctx context.Context,
	timeout time.Duration) error {

	pong, err := r.SignCoordinator.Ping(ctx, timeout)
	if err != nil {
		return fmt.Errorf("ping request to remote signer "+
			"errored: %w", err)
	}

	if !pong {
		return errors.New("incorrect Pong response from remote signer")
	}

	return nil
}

// AddConnection hands the connection handler the stream that the signer opened
// when it dialled this node, then blocks until that stream is closed. Lnd can
// send requests to the signer over the stream for as long as it is open.
//
// NOTE: This is part of the InboundRemoteSignerConnection interface.
func (r *InboundConnection) AddConnection(stream StreamServer) error {
	return r.SignCoordinator.Run(stream)
}

// RegistrationVersion identifies the remote signer protocol version supported
// by this implementation. Unsigned registration is refused.
const RegistrationVersion = "lnd-remote-signer-v1"

// RegistrationProof confirms a fresh registration on this stream's actual TLS
// connection. TLS authenticates the watch-only endpoint and the macaroon
// authorizes the signer; this proof adds no independent wallet identity.
// Invalid protocol versions and challenge lengths return codes.InvalidArgument.
func RegistrationProof(ctx context.Context, challenge []byte,
	version string) (string, error) {

	// Validate the protocol before touching transport state. In particular,
	// plaintext streams and incomplete TLS states have no usable exporter.
	if version != RegistrationVersion {
		return "", status.Errorf(codes.InvalidArgument,
			"incompatible remote signer version %q", version)
	}

	// Reject truncated challenges before deriving a connection-bound proof.
	if len(challenge) != sha256.Size {
		return "", status.Error(
			codes.InvalidArgument,
			"registration challenge must be 32 bytes",
		)
	}

	// Use this RPC's actual peer so the proof binds to its TLS connection.
	remote, ok := peer.FromContext(ctx)
	if !ok {
		return "", fmt.Errorf("registration requires a TLS peer")
	}

	// Exporter state exists only after this transport completes TLS.
	tlsInfo, ok := remote.AuthInfo.(credentials.TLSInfo)
	if !ok || !tlsInfo.State.HandshakeComplete {
		return "", fmt.Errorf("registration requires a completed " +
			"TLS handshake")
	}

	// Export from this connection rather than selecting a certificate key
	// again: reload, SNI and static certificates cannot change its
	// identity.
	binding := append([]byte("watch-only\x00"+version+"\x00"), challenge...)
	proof, err := tlsInfo.State.ExportKeyingMaterial(
		"EXPORTER-lnd-remote-signer-registration-v1", binding,
		sha256.Size,
	)
	if err != nil {
		return "", fmt.Errorf("export registration proof: %w", err)
	}

	return hex.EncodeToString(proof), nil
}

// VerifyRegistrationProof rejects missing, changed or cross-connection proofs
// before any signing request is accepted on the experimental stream. Invalid
// proofs return codes.Unauthenticated.
func VerifyRegistrationProof(ctx context.Context, challenge []byte,
	version, proof string) error {

	expected, err := RegistrationProof(ctx, challenge, version)
	if err != nil {
		return err
	}

	// The protocol has one canonical hex encoding; comparison does not
	// reveal a matching prefix of the connection's exported proof.
	if subtle.ConstantTimeCompare([]byte(expected), []byte(proof)) != 1 {
		return status.Error(
			codes.Unauthenticated, "invalid registration proof",
		)
	}

	return nil
}

// A compile time assertion to ensure InboundConnection meets the
// RemoteSigner interface.
var _ InboundRemoteSignerConnection = (*InboundConnection)(nil)
