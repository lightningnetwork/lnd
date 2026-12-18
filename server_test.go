package lnd

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/aliasmgr"
	"github.com/lightningnetwork/lnd/chainio"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/chainreg"
	"github.com/lightningnetwork/lnd/channeldb"
	graphdb "github.com/lightningnetwork/lnd/graph/db"
	models "github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/btcwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/peer"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/signal"
	"github.com/lightningnetwork/lnd/tor"
	testifymock "github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestValidatePeerAlias(t *testing.T) {
	t.Parallel()

	channelPoint := wire.OutPoint{Index: 1}
	otherChannelPoint := wire.OutPoint{Index: 2}
	alias := lnwire.ShortChannelID{BlockHeight: 10}
	reservedAlias := aliasmgr.StartingAlias

	lookup := func(point wire.OutPoint, err error) chanAliasLookup {
		return func(lnwire.ShortChannelID) (
			*models.ChannelEdgeInfo,
			*models.ChannelEdgePolicy,
			*models.ChannelEdgePolicy,
			error,
		) {
			// The lookup closure returns the prepared edge info
			// for the alias, or the configured lookup error.
			if err != nil {
				return nil, nil, nil, err
			}

			return &models.ChannelEdgeInfo{
				ChannelPoint: point,
			}, nil, nil, nil
		}
	}

	tests := []struct {
		name    string
		alias   lnwire.ShortChannelID
		point   wire.OutPoint
		err     error
		wantErr bool
	}{
		{name: "same channel edge", point: channelPoint, alias: alias},
		{name: "different channel edge",
			point: otherChannelPoint, alias: alias, wantErr: true},
		{name: "reserved range alias collides with another channel",
			point: otherChannelPoint, alias: reservedAlias},
		{name: "unknown alias", err: graphdb.ErrEdgeNotFound,
			alias: alias},
		{name: "lookup failure",
			err:   errors.New("database unavailable"),
			alias: alias, wantErr: true},
		{name: "zero alias", alias: lnwire.ShortChannelID{},
			wantErr: true},
		{name: "zero alias on a known edge",
			point: channelPoint, alias: lnwire.ShortChannelID{},
			wantErr: true},
		{name: "zero alias with a failing lookup",
			err:   errors.New("database unavailable"),
			alias: lnwire.ShortChannelID{}, wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validatePeerAlias(
				channelPoint, test.alias,
				lookup(test.point, test.err),
			)
			if test.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
		})
	}
}

// TestNodeAnnouncementTimestampComparison tests the timestamp comparison
// logic used in setSelfNode to ensure node announcements have strictly
// increasing timestamps at second precision (as required by BOLT-07 and
// enforced by the database storage).
func TestNodeAnnouncementTimestampComparison(t *testing.T) {
	t.Parallel()

	// Use a simple base time for the tests.
	baseTime := int64(1000)

	tests := []struct {
		name              string
		srcNodeLastUpdate time.Time
		nodeLastUpdate    time.Time
		expectedResult    time.Time
		description       string
	}{
		{
			name:              "same second different nanoseconds",
			srcNodeLastUpdate: time.Unix(baseTime, 0),
			nodeLastUpdate:    time.Unix(baseTime, 500_000_000),
			expectedResult:    time.Unix(baseTime+1, 0),
			description: "Edge case: timestamps in same second " +
				"but different nanoseconds. Must increment " +
				"to avoid persisting same second-level " +
				"timestamp.",
		},
		{
			name:              "different seconds",
			srcNodeLastUpdate: time.Unix(baseTime, 0),
			nodeLastUpdate:    time.Unix(baseTime+2, 0),
			expectedResult:    time.Unix(baseTime+2, 0),
			description: "Normal case: current time is already " +
				"in a different (later) second. No increment " +
				"needed.",
		},
		{
			name:              "exactly equal",
			srcNodeLastUpdate: time.Unix(baseTime, 123456789),
			nodeLastUpdate:    time.Unix(baseTime, 123456789),
			expectedResult:    time.Unix(baseTime+1, 123456789),
			description: "Timestamps are identical. Must " +
				"increment to ensure strictly greater " +
				"timestamp.",
		},
		{
			name:              "exactly equal - zero nanoseconds",
			srcNodeLastUpdate: time.Unix(baseTime, 0),
			nodeLastUpdate:    time.Unix(baseTime, 0),
			expectedResult:    time.Unix(baseTime+1, 0),
			description: "Timestamps are identical at second " +
				"precision (0 nanoseconds), as would be read " +
				"from DB. Must increment.",
		},
		{
			name:              "clock skew - persisted is newer",
			srcNodeLastUpdate: time.Unix(baseTime+5, 0),
			nodeLastUpdate:    time.Unix(baseTime+3, 0),
			expectedResult:    time.Unix(baseTime+6, 0),
			description: "Clock went backwards: persisted " +
				"timestamp is newer than current time. Must " +
				"increment from persisted timestamp.",
		},
		{
			name:              "clock skew - same second",
			srcNodeLastUpdate: time.Unix(baseTime+5, 100_000_000),
			nodeLastUpdate:    time.Unix(baseTime+5, 900_000_000),
			expectedResult:    time.Unix(baseTime+6, 100_000_000),
			description: "Clock skew within same second. Must " +
				"increment to ensure strictly greater " +
				"second-level timestamp.",
		},
		{
			name: "same second component different " +
				"minute",
			srcNodeLastUpdate: time.Unix(baseTime, 0),
			nodeLastUpdate:    time.Unix(baseTime+60, 0),
			expectedResult:    time.Unix(baseTime+60, 0),
			description: "Same seconds component (:00) but " +
				"different minutes. Current time is later. " +
				"Verifies we use .Unix() not .Second().",
		},
		{
			name: "lower second component but " +
				"later time",
			srcNodeLastUpdate: time.Unix(baseTime+58, 0),
			nodeLastUpdate:    time.Unix(baseTime+63, 0),
			expectedResult:    time.Unix(baseTime+63, 0),
			description: "Persisted has second=58, current has " +
				"second=3 (next minute). Current is later " +
				"overall. Verifies .Unix() not .Second().",
		},
		{
			name: "higher second component but " +
				"earlier time",
			srcNodeLastUpdate: time.Unix(baseTime+63, 0),
			nodeLastUpdate:    time.Unix(baseTime+58, 0),
			expectedResult:    time.Unix(baseTime+64, 0),
			description: "Persisted has second=3 (next minute), " +
				"current has second=58. Persisted is later " +
				"overall. Verifies .Unix() not .Second().",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			result := calculateNodeAnnouncementTimestamp(
				tc.srcNodeLastUpdate,
				tc.nodeLastUpdate,
			)

			// Verify we got the expected result.
			require.Equal(
				t, tc.expectedResult, result,
				"Unexpected result: %s", tc.description,
			)

			// Verify result is strictly greater than persisted
			// timestamp. This is an additional check to ensure
			// the result is strictly greater than the persisted
			// timestamp.
			require.Greater(
				t, result.Unix(), tc.srcNodeLastUpdate.Unix(),
				"Result must be strictly greater than "+
					"persisted timestamp: %s",
				tc.description,
			)
		})
	}
}

// TestParseAddrRejectsTorV2 ensures that parseAddr rejects v2 .onion hosts at
// the operator-input boundary. This is the path used by lncli connect (via
// rpcserver.ConnectPeer) and the --addpeer config option, mirroring the
// equivalent gate in lncfg.ParseAddressString.
func TestParseAddrRejectsTorV2(t *testing.T) {
	t.Parallel()

	const (
		v2Host = "3g2upl4pq6kufc4m.onion"
		v3Host = "4acth47i6kxnvkewtm6q7ib2s3ufpo5sqbsnzjpb" +
			"i7utijcltosqemad.onion"
	)

	netCfg := &tor.ClearNet{}

	tests := []struct {
		name      string
		address   string
		expectErr bool
	}{
		{
			name:      "v2 without port is rejected",
			address:   v2Host,
			expectErr: true,
		},
		{
			name:      "v2 with port is rejected",
			address:   v2Host + ":9735",
			expectErr: true,
		},
		{
			name:      "v3 without port is accepted",
			address:   v3Host,
			expectErr: false,
		},
		{
			name:      "v3 with port is accepted",
			address:   v3Host + ":9735",
			expectErr: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			addr, err := parseAddr(tc.address, netCfg)
			if tc.expectErr {
				require.Error(t, err)
				require.Contains(
					t, err.Error(), "tor v2 onion",
				)
				require.Nil(t, addr)

				return
			}

			require.NoError(t, err)
			onionAddr, ok := addr.(*tor.OnionAddr)
			require.True(t, ok)
			require.Equal(t, v3Host, onionAddr.OnionService)
		})
	}
}

// TestWithoutV2Onion ensures that Tor v2 onion addresses are dropped from
// reconnect/dial consumption paths (startup persistent reconnect, live
// topology updates, fetchNodeAdvertisedAddrs) while non-onion and v3 onion
// addresses pass through unchanged. Storage and gossip re-broadcast remain
// byte-faithful elsewhere.
func TestWithoutV2Onion(t *testing.T) {
	t.Parallel()

	v2 := &tor.OnionAddr{
		OnionService: "3g2upl4pq6kufc4m.onion",
		Port:         9735,
	}
	v3 := &tor.OnionAddr{
		OnionService: "4acth47i6kxnvkewtm6q7ib2s3ufpo5sqbsnz" +
			"jpbi7utijcltosqemad.onion",
		Port: 9735,
	}
	tcp := &net.TCPAddr{
		IP:   net.ParseIP("127.0.0.1"),
		Port: 9735,
	}

	require.True(t, isV2OnionAddr(v2))
	require.False(t, isV2OnionAddr(v3))
	require.False(t, isV2OnionAddr(tcp))

	filtered := withoutV2Onion([]net.Addr{v2, v3, tcp, v2})
	require.Equal(t, []net.Addr{v3, tcp}, filtered)

	// An all-v2 input filters to an empty slice; callers such as
	// fetchNodeAdvertisedAddrs treat this as "no advertised address".
	require.Empty(t, withoutV2Onion([]net.Addr{v2, v2}))
}

// TestExitCodeOnFailure asserts that the failure callback attached to a
// health check records that check's exit code, and that a later generic code
// does not overwrite it.
func TestExitCodeOnFailure(t *testing.T) {
	interceptor, err := signal.Intercept()
	require.NoError(t, err)
	t.Cleanup(func() {
		interceptor.RequestShutdown()
		<-interceptor.ShutdownChannel()
	})

	exitCodeOnFailure(interceptor, signal.ExitCodeChainBackend)()
	interceptor.SetExitCode(signal.ExitCodeCriticalError)

	require.Equal(t, signal.ExitCodeChainBackend, interceptor.ExitCode())
}

// failingPinger is a wallet controller whose remote signer ping always fails.
type failingPinger struct {
	*mock.WalletController
}

// Ping fails so that the remote signer health check gives up.
func (p *failingPinger) Ping(context.Context, time.Duration) error {
	return errors.New("remote signer unreachable")
}

// notLeader is a leader elector that reports it is never the leader.
type notLeader struct{}

func (notLeader) Campaign(context.Context) error         { return nil }
func (notLeader) Resign(context.Context) error           { return nil }
func (notLeader) Leader(context.Context) (string, error) { return "", nil }
func (notLeader) IsLeader(context.Context) (bool, error) { return false, nil }

// TestLivenessMonitorExitCodes drives the server's liveness monitor with one
// failing health check at a time and asserts that each check records its own
// exit code. The tor check is not covered as it needs a live tor control
// connection.
func TestLivenessMonitorExitCodes(t *testing.T) {
	// disabled keeps a check out of the monitor, enabled fails it on the
	// first attempt shortly after the monitor starts.
	disabled := func() *lncfg.CheckConfig {
		return &lncfg.CheckConfig{Attempts: 0}
	}
	enabled := func() *lncfg.CheckConfig {
		return &lncfg.CheckConfig{
			Interval: 10 * time.Millisecond,
			Attempts: 1,
			Timeout:  time.Second,
			Backoff:  0,
		}
	}

	tests := []struct {
		name string

		// setup enables the check under test and makes it fail.
		setup func(t *testing.T, s *server, cfg *Config,
			cc *chainreg.ChainControl)

		leader   bool
		exitCode signal.ExitCode
	}{{
		name: "chain backend",
		setup: func(t *testing.T, s *server, cfg *Config,
			cc *chainreg.ChainControl) {

			cfg.HealthChecks.ChainCheck = enabled()
			cc.HealthCheck = func() error {
				return errors.New("chain backend down")
			}
		},
		exitCode: signal.ExitCodeChainBackend,
	}, {
		name: "disk space",
		setup: func(t *testing.T, s *server, cfg *Config,
			cc *chainreg.ChainControl) {

			// A missing dir fails the check regardless of the
			// host's actual free space.
			cfg.LndDir = filepath.Join(cfg.LndDir, "missing")
			cfg.HealthChecks.DiskCheck = &lncfg.DiskCheckConfig{
				RequiredRemaining: 0.5,
				CheckConfig:       enabled(),
			}
		},
		exitCode: signal.ExitCodeDiskSpace,
	}, {
		name: "tls certificate",
		setup: func(t *testing.T, s *server, cfg *Config,
			cc *chainreg.ChainControl) {

			cfg.HealthChecks.TLSCheck = enabled()
			s.tlsManager = NewTLSManager(&TLSManagerCfg{
				TLSCertPath: filepath.Join(
					cfg.LndDir, "missing.cert",
				),
				TLSKeyPath: filepath.Join(
					cfg.LndDir, "missing.key",
				),
			})
		},
		exitCode: signal.ExitCodeTLSCert,
	}, {
		name: "remote signer",
		setup: func(t *testing.T, s *server, cfg *Config,
			cc *chainreg.ChainControl) {

			cfg.HealthChecks.RemoteSigner = enabled()
			cfg.RemoteSigner.Enable = true
			cc.Wc = &failingPinger{
				WalletController: &mock.WalletController{},
			}
		},
		exitCode: signal.ExitCodeRemoteSigner,
	}, {
		name: "leader status",
		setup: func(t *testing.T, s *server, cfg *Config,
			cc *chainreg.ChainControl) {

			cfg.HealthChecks.LeaderCheck = enabled()
		},
		leader:   true,
		exitCode: signal.ExitCodeLeaderStatus,
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			interceptor, err := signal.Intercept()
			require.NoError(t, err)
			t.Cleanup(func() {
				interceptor.RequestShutdown()
				<-interceptor.ShutdownChannel()
			})

			cfg := &Config{
				LndDir:       t.TempDir(),
				Bitcoin:      &lncfg.Chain{Node: "bitcoind"},
				RemoteSigner: &lncfg.RemoteSigner{},
				HealthChecks: &lncfg.HealthCheckConfig{
					ChainCheck: disabled(),
					DiskCheck: &lncfg.DiskCheckConfig{
						CheckConfig: disabled(),
					},
					TLSCheck:      disabled(),
					TorConnection: disabled(),
					RemoteSigner:  disabled(),
					LeaderCheck:   disabled(),
				},
			}
			partial := &chainreg.PartialChainControl{
				HealthCheck: func() error { return nil },
			}
			cc := &chainreg.ChainControl{
				PartialChainControl: partial,
			}
			s := &server{
				cfg:         cfg,
				interceptor: interceptor,
				cc:          cc,
			}

			test.setup(t, s, cfg, cc)

			var elector notLeader
			if test.leader {
				err = s.createLivenessMonitor(
					t.Context(), cfg, cc, elector,
				)
			} else {
				err = s.createLivenessMonitor(
					t.Context(), cfg, cc, nil,
				)
			}
			require.NoError(t, err)

			require.NoError(t, s.livenessMonitor.Start())
			t.Cleanup(func() {
				require.NoError(t, s.livenessMonitor.Stop())
			})

			require.Eventually(t, func() bool {
				return interceptor.ExitCode() == test.exitCode
			}, 5*time.Second, 10*time.Millisecond)
		})
	}
}

// TestOfferChains checks that a mainnet offer has no offer_chains and that an
// offer on another chain names that chain.
func TestOfferChains(t *testing.T) {
	t.Parallel()

	mainnet := *chaincfg.MainNetParams.GenesisHash
	require.Nil(t, offerChains(mainnet))

	regtest := *chaincfg.RegressionNetParams.GenesisHash
	require.Equal(t, [][32]byte{regtest}, offerChains(regtest))
}

// TestConnectToConfigPeersAlreadyConnected asserts that a peer given via the
// addpeer config option that is already connected does not cause an error, as
// this happens when the peer connects to us before we connect to it.
func TestConnectToConfigPeersAlreadyConnected(t *testing.T) {
	t.Parallel()

	priv, err := btcec.NewPrivateKey()
	require.NoError(t, err)
	pub := priv.PubKey().SerializeCompressed()
	connected := fmt.Sprintf("%x@127.0.0.1:9735", pub)

	s := &server{
		cfg: &Config{
			AddPeers:        []string{connected},
			net:             &tor.ClearNet{},
			Dev:             &lncfg.DevConfig{},
			ActiveNetParams: chainreg.BitcoinRegTestNetParams,
		},
		peersByPub: map[string]*peer.Brontide{
			string(pub): {},
		},
	}

	require.NoError(t, s.connectToConfigPeers())

	// The connected peer must not end the loop early, so an invalid entry
	// after it is still reached and is fatal.
	s.cfg.AddPeers = []string{connected, "invalid"}
	require.Error(t, s.connectToConfigPeers())
}

func TestResolveSelfNodeAlias(t *testing.T) {
	t.Parallel()

	vertex := route.Vertex{2, 1, 2, 3}
	const defaultAlias = "02010203000000000000"

	for _, tc := range []struct {
		name       string
		configured string
		stored     string
		want       string
	}{
		{name: "fresh node", want: defaultAlias},
		{
			name: "valid stored alias", stored: "my node",
			want: "my node",
		},
		{
			name: "legacy stored alias", stored: "my\tnode",
			want: "my\tnode",
		},
		{
			name: "configured legacy alias", configured: "👨‍💻",
			want: "👨‍💻",
		},
		{
			name: "stored alias with NUL", stored: "a\x00b",
			want: defaultAlias,
		},
		{
			name: "invalid stored alias", stored: "my\xffnode",
			want: defaultAlias,
		},
		{
			name: "configured override", configured: "override",
			stored: "my\tnode", want: "override",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alias, err := resolveSelfNodeAlias(
				tc.configured, tc.stored, vertex,
			)
			require.NoError(t, err)
			require.Equal(t, tc.want, alias.String())
		})
	}

	for _, alias := range []string{"invalid\xffalias", "a\x00b"} {
		_, err := resolveSelfNodeAlias(alias, "valid", vertex)
		require.ErrorContains(t, err, "invalid configured alias")
	}
}

func TestPrunePersistentPeerConnection(t *testing.T) {
	t.Parallel()

	db := channeldb.OpenForTesting(t, t.TempDir()).ChannelStateDB()
	channel, _, err := lnwallet.CreateTestChannels(
		t, channeldb.SingleFunderTweaklessBit,
	)
	require.NoError(t, err)

	pending := channel.State()
	pending.Db = db
	addr := &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 9735}
	require.NoError(t, pending.SyncPending(addr, 100))
	key := route.NewVertex(pending.IdentityPub)
	pubKey := string(key[:])

	// The pending channel is persisted and registered for reconnection
	// before the access manager receives its pending-open notification.
	s := &server{
		chanStateDB:     db,
		persistentPeers: map[string]bool{pubKey: false},
	}
	s.prunePersistentPeerConnection(key)
	require.Contains(t, s.persistentPeers, pubKey)

	require.NoError(t, pending.CloseChannel(
		&channeldb.ChannelCloseSummary{
			ChanPoint: pending.FundingOutpoint,
			RemotePub: pending.IdentityPub,
			CloseType: channeldb.FundingCanceled,
		},
		channeldb.ChanStatusLocalCloseInitiator,
	))
	s.prunePersistentPeerConnection(key)
	require.NotContains(t, s.persistentPeers, pubKey)

	s.persistentPeers[pubKey] = true
	s.prunePersistentPeerConnection(key)
	require.Contains(t, s.persistentPeers, pubKey)
}

// walletBlockSyncMock mocks WaitForBlock on lnwallet.WalletController for
// testing walletBlockSyncConsumer.
type walletBlockSyncMock struct {
	lnwallet.WalletController

	testifymock.Mock
}

// WaitForBlock delegates to the configured mock expectation.
func (w *walletBlockSyncMock) WaitForBlock(ctx context.Context, height int32,
	hash chainhash.Hash) error {

	args := w.Called(ctx, height, hash)

	return args.Error(0)
}

// TestWalletBlockSyncConsumerSuccess verifies that walletBlockSyncConsumer
// forwards the beat height and hash to WalletController.WaitForBlock, reports
// its name, and returns nil.
func TestWalletBlockSyncConsumerSuccess(t *testing.T) {
	t.Parallel()

	// Arrange a WalletController mock expecting block 905 and its hash on
	// ProcessBlock.
	targetHash := chainhash.Hash{0xab}
	walletMock := &walletBlockSyncMock{}
	t.Cleanup(func() {
		walletMock.AssertExpectations(t)
	})

	walletMock.On(
		"WaitForBlock", testifymock.Anything, int32(905), targetHash,
	).Return(nil).Once()

	quit := make(chan struct{})
	consumer := &walletBlockSyncConsumer{
		wallet:  walletMock,
		timeout: time.Second,
		quit:    quit,
	}
	beat := chainio.NewBeat(chainntnfs.BlockEpoch{
		Height: 905,
		Hash:   &targetHash,
	})

	// Process the blockbeat through the WalletBlockSync consumer.
	name := consumer.Name()
	err := consumer.ProcessBlock(beat)

	// Assert the consumer reports its name and returns nil after waiting.
	require.Equal(t, "WalletBlockSync", name)
	require.NoError(t, err)
}

// TestWalletBlockSyncConsumerTimeoutProceeds verifies that WaitForBlock
// deadline expiration or server shutdown cancellation never returns an error
// from ProcessBlock so downstream blockbeat consumers always continue.
func TestWalletBlockSyncConsumerTimeoutProceeds(t *testing.T) {
	t.Parallel()

	t.Run("waiter deadline proceeds without aborting dispatcher",
		func(t *testing.T) {
			t.Parallel()

			// Arrange a WaitForBlock mock that blocks until
			// ProcessBlock's timeout cancels ctx.
			targetHash := chainhash.Hash{0xcd}
			var observedErr error
			walletMock := &walletBlockSyncMock{}
			t.Cleanup(func() {
				walletMock.AssertExpectations(t)
			})

			walletMock.On(
				"WaitForBlock", testifymock.Anything,
				int32(844), targetHash,
			).Run(func(args testifymock.Arguments) {
				ctx, ok := args.Get(0).(context.Context)
				require.True(t, ok)

				<-ctx.Done()
				observedErr = ctx.Err()
			}).Return(context.DeadlineExceeded).Once()

			quit := make(chan struct{})
			consumer := &walletBlockSyncConsumer{
				wallet:  walletMock,
				timeout: 15 * time.Millisecond,
				quit:    quit,
			}
			beat := chainio.NewBeat(chainntnfs.BlockEpoch{
				Height: 844,
				Hash:   &targetHash,
			})

			// Process the blockbeat until timeout expires.
			err := consumer.ProcessBlock(beat)

			// Assert ProcessBlock returns nil after the real
			// context deadline fired.
			require.NoError(t, err)
			require.ErrorIs(
				t, observedErr, context.DeadlineExceeded,
			)
		})

	t.Run("shutdown quit closes waiter context and returns nil",
		func(t *testing.T) {
			t.Parallel()

			// Arrange a closed quit channel simulating daemon
			// shutdown and block WaitForBlock until ctx closes.
			targetHash := chainhash.Hash{0xef}
			var observedErr error
			walletMock := &walletBlockSyncMock{}
			t.Cleanup(func() {
				walletMock.AssertExpectations(t)
			})

			walletMock.On(
				"WaitForBlock", testifymock.Anything,
				int32(905), targetHash,
			).Run(func(args testifymock.Arguments) {
				ctx, ok := args.Get(0).(context.Context)
				require.True(t, ok)

				<-ctx.Done()
				observedErr = ctx.Err()
			}).Return(context.Canceled).Once()

			quit := make(chan struct{})
			close(quit)

			consumer := &walletBlockSyncConsumer{
				wallet:  walletMock,
				timeout: time.Second,
				quit:    quit,
			}
			beat := chainio.NewBeat(chainntnfs.BlockEpoch{
				Height: 905,
				Hash:   &targetHash,
			})

			// Process the blockbeat after shutdown was signaled.
			err := consumer.ProcessBlock(beat)

			// Assert ProcessBlock returns nil and propagated the
			// canceled quit context to WaitForBlock.
			require.NoError(t, err)
			require.ErrorIs(t, observedErr, context.Canceled)
		})
}

// startupResetWalletMock mocks btcwallet.ManagedWallet operations for testing
// startup unconfirmed tx cleanup.
type startupResetWalletMock struct {
	btcwallet.ManagedWallet

	testifymock.Mock
}

// ListTxns delegates to the configured mock expectation.
func (w *startupResetWalletMock) ListTxns(ctx context.Context,
	query wallet.TxQuery) ([]*wallet.TxDetail, error) {

	args := w.Called(ctx, query)
	txns, _ := args.Get(0).([]*wallet.TxDetail)

	return txns, args.Error(1)
}

// DeleteUnconfirmedTx delegates to the configured mock expectation.
func (w *startupResetWalletMock) DeleteUnconfirmedTx(ctx context.Context,
	hash chainhash.Hash) error {

	args := w.Called(ctx, hash)

	return args.Error(0)
}

// TestClearUnconfirmedWalletTxnsSuccess verifies that unconfirmed tx cleanup
// deletes unmined txns and tolerates already-removed descendants when resetting
// wallet tx history.
func TestClearUnconfirmedWalletTxnsSuccess(t *testing.T) {
	t.Parallel()

	// Arrange an unconfirmed parent and an already-removed descendant tx
	// returned by ListTxns for UnconfirmedHeight.
	parentHash := chainhash.Hash{0x01}
	childHash := chainhash.Hash{0x02}

	walletMock := &startupResetWalletMock{}
	t.Cleanup(func() {
		walletMock.AssertExpectations(t)
	})

	query := wallet.TxQuery{
		StartHeight: btcwallet.UnconfirmedHeight,
		EndHeight:   btcwallet.UnconfirmedHeight,
	}
	txns := []*wallet.TxDetail{
		{
			Hash: parentHash,
		},
		{
			Hash: childHash,
		},
	}

	walletMock.On(
		"ListTxns", testifymock.Anything, query,
	).Return(txns, nil).Once()
	walletMock.On(
		"DeleteUnconfirmedTx", testifymock.Anything, parentHash,
	).Return(nil).Once()
	walletMock.On(
		"DeleteUnconfirmedTx", testifymock.Anything, childHash,
	).Return(wallet.ErrTxNotFound).Once()

	quit := make(chan struct{})

	// Clear unconfirmed txns before the startup birthday rewind.
	interrupted, err := clearUnconfirmedWalletTxns(
		t.Context(), walletMock, quit,
	)

	// Assert cleanup finishes without error or shutdown interruption.
	require.NoError(t, err)
	require.False(t, interrupted)
}

// TestClearUnconfirmedWalletTxnsError verifies that clearUnconfirmedWalletTxns
// propagates unexpected deletion errors without silently ignoring them.
func TestClearUnconfirmedWalletTxnsError(t *testing.T) {
	t.Parallel()

	// Arrange an unconfirmed tx whose deletion fails with a store error.
	txHash := chainhash.Hash{0x04}
	deleteErr := errors.New("store write failed")

	walletMock := &startupResetWalletMock{}
	t.Cleanup(func() {
		walletMock.AssertExpectations(t)
	})

	query := wallet.TxQuery{
		StartHeight: btcwallet.UnconfirmedHeight,
		EndHeight:   btcwallet.UnconfirmedHeight,
	}
	walletMock.On(
		"ListTxns", testifymock.Anything, query,
	).Return([]*wallet.TxDetail{{Hash: txHash}}, nil).Once()
	walletMock.On(
		"DeleteUnconfirmedTx", testifymock.Anything, txHash,
	).Return(deleteErr).Once()

	quit := make(chan struct{})

	// Attempt to clear unconfirmed txns when deletion fails.
	interrupted, err := clearUnconfirmedWalletTxns(
		t.Context(), walletMock, quit,
	)

	// Assert the unexpected deletion error is returned.
	require.ErrorIs(t, err, deleteErr)
	require.False(t, interrupted)
}
