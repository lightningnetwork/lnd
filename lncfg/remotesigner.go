package lncfg

import (
	"fmt"
	"time"
)

const (
	// DefaultRemoteSignerListenPort is the default port for the dedicated
	// RPC listeners that a remote signer dials, when no port is specified.
	DefaultRemoteSignerListenPort = 10019

	// DefaultRemoteSignerRPCTimeout is the default connection timeout,
	// i.e. the time allowed for a single attempt at establishing the RPC
	// connection to the remote signer or watch-only node. On a watch-only
	// node that dials the remote signer, it also bounds each request sent
	// over that connection.
	DefaultRemoteSignerRPCTimeout = 5 * time.Second

	// DefaultRemoteSignerRequestTimeout is the default request timeout,
	// i.e. the time allowed for a single request sent over an already
	// established remote signer connection to be responded to. On a signer
	// that dials out, it bounds queued/backend work and response writes.
	// It is not used by a watch-only node that dials the remote signer,
	// which bounds its requests with the connection timeout instead.
	DefaultRemoteSignerRequestTimeout = 5 * time.Second

	// DefaultStartupTimeout is the default startup timeout, i.e. the time
	// a watch-only node with 'remotesigner.allowinboundconnection' set to
	// true will wait for the remote signer to connect to it during startup.
	DefaultStartupTimeout = 5 * time.Minute
)

// RemoteSigner holds the configuration options for how to connect to a remote
// signer. Only a watch-only node specifies this config.
//
//nolint:ll
type RemoteSigner struct {
	// Enable signals if this node is a watch-only node in a remote signer
	// setup.
	Enable bool `long:"enable" description:"Use a remote signer for signing any on-chain related transactions or messages. Only recommended if local wallet is initialized as watch-only. Remote signer must use the same seed/root key as the local watch-only wallet but must have private keys."`

	// AllowInboundConnection is true if the remote signer dials this node.
	// When false, which is the default, this node dials the remote signer
	// instead.
	AllowInboundConnection bool `long:"allowinboundconnection" description:"Signals that we allow an inbound connection from a remote signer to this node."`

	// MigrateWatchOnly migrates the wallet to a watch-only wallet by
	// purging all private keys from the wallet after first unlock with this
	// flag.
	MigrateWatchOnly bool `long:"migrate-wallet-to-watch-only" description:"If a wallet with private key material already exists, migrate it into a watch-only wallet on first startup. WARNING: This cannot be undone! Make sure you have backed up your seed before you use this flag! All private keys will be purged from the wallet after first unlock with this flag!"`

	// ConnectionCfg holds the connection configuration options that the
	// watch-only node will use when setting up the connection to the remote
	// signer.
	ConnectionCfg

	// InboundWatchOnlyCfg holds the configuration options used only when
	// the remote signer dials this watch-only node.
	InboundWatchOnlyCfg
}

// DefaultRemoteSignerCfg returns the default RemoteSigner config.
func DefaultRemoteSignerCfg() *RemoteSigner {
	return &RemoteSigner{
		Enable:                 false,
		AllowInboundConnection: false,
		ConnectionCfg:          defaultConnectionCfg(),
		InboundWatchOnlyCfg: InboundWatchOnlyCfg{
			StartupTimeout: DefaultStartupTimeout,
		},
	}
}

// Validate checks the values configured for our remote RPC signer.
func (r *RemoteSigner) Validate() error {
	if !r.Enable {
		if r.MigrateWatchOnly {
			return fmt.Errorf("remote signer: cannot turn on " +
				"wallet migration to watch-only if remote " +
				"signing is not enabled")
		}

		if r.AllowInboundConnection {
			return fmt.Errorf("remote signer: cannot enable " +
				"'allowinboundconnection' if remote signing " +
				"is not enabled")
		}

		return nil
	}

	if r.AllowInboundConnection {
		if len(r.RPCListeners) == 0 {
			return fmt.Errorf("remotesigner.rpclisten must be " +
				"set when allowinboundconnection is enabled")
		}

		if r.StartupTimeout < 0 {
			return fmt.Errorf("remotesigner.startuptimeout of "+
				"%v is invalid, cannot be smaller than %v",
				r.StartupTimeout, 0)
		}
	}

	// Validate the timeout values, which apply regardless of which node
	// dials.
	err := r.ConnectionCfg.validateTimeouts()
	if err != nil {
		return fmt.Errorf("remotesigner.%w", err)
	}

	// The host and credential settings are required only when this
	// watch-only node is the side that dials the remote signer.
	if r.AllowInboundConnection {
		return nil
	}

	err = r.ConnectionCfg.validateRemoteHostCredentials()
	if err != nil {
		return fmt.Errorf("remotesigner.%w", err)
	}

	return nil
}

// InboundWatchOnlyCfg holds the configuration options specific to watch-only
// nodes that are dialled by the remote signer, i.e. nodes with the
// `allowinboundconnection` option set.
//
//nolint:ll
type InboundWatchOnlyCfg struct {
	StartupTimeout time.Duration `long:"startuptimeout" description:"The startup timeout, i.e. the time the watch-only node will wait for the remote signer to connect to it during startup. This only has an effect when 'remotesigner.allowinboundconnection' is set, as it is otherwise this node that connects to the remote signer. If the remote signer has not connected once the timeout expires, the watch-only node will shut down. Set this to 0 to wait indefinitely. Note that this is not the timeout for individual requests once the remote signer is connected, which is set with 'remotesigner.requesttimeout'. Valid time units are {s, m, h}."`

	// RPCListeners is the set of dedicated gRPC listener addresses that
	// serve only the SignCoordinatorStreams RPC, which is the endpoint a
	// remote signer dials to reach this node. This must be set when
	// allowinboundconnection is enabled.
	// If a listener omits a port, the default remote signer RPC port is
	// used.
	RPCListeners []string `long:"rpclisten" description:"Dedicated RPC listen address(es) on which this node accepts the connection dialled by a remote signer. When allowinboundconnection is enabled, lnd starts a separate gRPC server on these listeners that serves only the SignCoordinatorStreams RPC. If no port is specified, the default remote signer RPC port 10019 is used."`
}

// WatchOnlyNode holds the configuration options for how to connect to a watch
// only node. Only a signer node specifies this config.
//
//nolint:ll
type WatchOnlyNode struct {
	// Enable signals that this node acts as a remote signer that dials a
	// watch-only node.
	Enable bool `long:"enable" description:"Signals that this node functions as a remote signer that will connect to a watch-only node."`

	// ConnectionCfg holds the options this signer node uses when it dials
	// the watch-only node.
	ConnectionCfg
}

// DefaultWatchOnlyNodeCfg returns the default WatchOnlyNode config.
func DefaultWatchOnlyNodeCfg() *WatchOnlyNode {
	return &WatchOnlyNode{
		Enable:        false,
		ConnectionCfg: defaultConnectionCfg(),
	}
}

// IsSignerNode returns true if the node has been configured to act as a remote
// signer node that connects to a watch-only node.
func (w *WatchOnlyNode) IsSignerNode() bool {
	return w.Enable
}

// Validate checks the values set in the WatchOnlyNode config are valid.
func (w *WatchOnlyNode) Validate() error {
	if !w.IsSignerNode() {
		return nil
	}

	err := w.ConnectionCfg.Validate()
	if err != nil {
		return fmt.Errorf("watchonlynode.%w", err)
	}

	return nil
}

// ConnectionCfg holds the options needed by whichever node dials the other.
// On a watch-only node that dials the signer it describes the signer, and on a
// signer node that dials the watch-only node it describes the watch-only node.
// On a watch-only node that is dialled by the signer, the host, credential and
// connection timeout settings are unused, but RequestTimeout still bounds each
// request this node sends to the signer.
//
//nolint:ll
type ConnectionCfg struct {
	RPCHost        string        `long:"rpchost" description:"The RPC host:port of the remote signer or watch-only node. For watch-only nodes with 'remotesigner.allowinboundconnection' set to false (the default value if not specifically set), this should be set to the remote signer's RPC host:port. For remote signer nodes connecting to a watch-only node with 'remotesigner.allowinboundconnection' set to true, this should be set to the watch-only node's RPC host:port."`
	MacaroonPath   string        `long:"macaroonpath" description:"The macaroon to use for authenticating with the remote signer or the watch-only node. For watch-only nodes with 'remotesigner.allowinboundconnection' set to false (the default value if not specifically set), this should be set to the remote signer's macaroon. For remote signer nodes connecting to a watch-only node with 'remotesigner.allowinboundconnection' set to true, this should be set to the watch-only node's macaroon."`
	TLSCertPath    string        `long:"tlscertpath" description:"The TLS certificate to use for establishing the remote signer's or watch-only node's identity. For watch-only nodes with 'remotesigner.allowinboundconnection' set to false (the default value if not specifically set), this should be set to the remote signer's TLS certificate. For remote signer nodes connecting to a watch-only node with 'remotesigner.allowinboundconnection' set to true, this should be set to the watch-only node's TLS certificate."`
	Timeout        time.Duration `long:"timeout" description:"The connection timeout, i.e. the time allowed for a single attempt at establishing the connection to the remote signer or watch-only node, depending on whether this node acts as a watch-only node or a signer. For watch-only nodes with 'remotesigner.allowinboundconnection' set to false (the default value if not specifically set), this is also the time allowed for each request sent to the remote signer over the established connection, and 'remotesigner.requesttimeout' has no effect. For watch-only nodes with 'remotesigner.allowinboundconnection' set to true, this timeout value has no effect, as the remote signer connects to this node rather than the other way around. For remote signer nodes, this covers setting the connection up only, and queued requests and response writes are bounded by 'watchonlynode.requesttimeout'. Valid time units are {s, m, h}."`
	RequestTimeout time.Duration `long:"requesttimeout" description:"The request timeout, i.e. the time allowed for a single request or response sent over an already established connection. For watch-only nodes with 'remotesigner.allowinboundconnection' set to true, this is the time we will wait for the remote signer to respond to each request. For remote signer nodes, request dispatch uses a single FIFO signing worker and up to 32 pending signing requests (returning a busy error immediately when saturated, while Ping bypasses the signing queue); this timeout bounds each signing request from queue admission through backend processing (checked on worker dequeue and completion), and separately bounds each response write. Expired or disconnected queued requests retain buffered queue slots until the worker drains them, and a synchronous backend call may finish after the deadline with its signature discarded while shutdown waits for the entered call to return. For watch-only nodes with 'remotesigner.allowinboundconnection' set to false (the default value if not specifically set), this value has no effect, as requests to the remote signer are bounded by 'remotesigner.timeout' instead. This applies per request, for as long as the connection is up. It is unrelated to the time a watch-only node spends waiting for the remote signer to connect during startup, which is set with 'remotesigner.startuptimeout'. Valid time units are {s, m, h}."`
}

// defaultConnectionCfg returns the default ConnectionCfg config.
func defaultConnectionCfg() ConnectionCfg {
	return ConnectionCfg{
		Timeout:        DefaultRemoteSignerRPCTimeout,
		RequestTimeout: DefaultRemoteSignerRequestTimeout,
	}
}

// Validate checks the values set in the ConnectionCfg config are valid.
func (c *ConnectionCfg) Validate() error {
	err := c.validateTimeouts()
	if err != nil {
		return err
	}

	return c.validateRemoteHostCredentials()
}

// validateTimeouts checks the timeout values, which apply regardless of which
// of the two nodes dials the other.
func (c *ConnectionCfg) validateTimeouts() error {
	if c.Timeout < time.Millisecond {
		return fmt.Errorf("timeout of %v is invalid, cannot be "+
			"smaller than %v", c.Timeout, time.Millisecond)
	}

	if c.RequestTimeout < time.Second {
		return fmt.Errorf("requesttimeout of %v is invalid, cannot "+
			"be smaller than %v", c.RequestTimeout, time.Second)
	}

	return nil
}

// validateRemoteHostCredentials checks the host and credential settings needed
// when this node initiates the outbound RPC connection.
func (c *ConnectionCfg) validateRemoteHostCredentials() error {
	if c.RPCHost == "" {
		return fmt.Errorf("rpchost must be set")
	}

	if c.MacaroonPath == "" {
		return fmt.Errorf("macaroonpath must be set")
	}

	if c.TLSCertPath == "" {
		return fmt.Errorf("tlscertpath must be set")
	}

	return nil
}
