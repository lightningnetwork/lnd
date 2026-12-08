package contractcourt

import (
	"net"
	"testing"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/require"
)

// newRecoveryTestArbitrator creates persisted channels without starting their
// observers, so tests can exercise startup and explicit admission separately.
func newRecoveryTestArbitrator(t *testing.T,
	count int) (*ChainArbitrator, []*chanstate.OpenChannel) {

	t.Helper()
	db := channeldb.OpenForTesting(t, t.TempDir())
	var channels []*chanstate.OpenChannel
	for i := range count {
		channel, _, err := lnwallet.CreateTestChannels(
			t, channeldb.SingleFunderTweaklessBit,
		)
		require.NoError(t, err)
		state := channel.State()
		state.Db = db.ChannelStateDB()
		require.NoError(
			t,
			state.SyncPending(
				&net.TCPAddr{
					IP:   net.ParseIP("127.0.0.1"),
					Port: 18556 + i,
				},
				101,
			),
		)
		channels = append(channels, state)
	}
	arb := NewChainArbitrator(ChainArbitratorConfig{
		ChainIO: &mock.ChainIO{},
		Notifier: &mock.ChainNotifier{
			SpendChan: make(chan *chainntnfs.SpendDetail),
			ConfChan:  make(chan *chainntnfs.TxConfirmation),
		},
		PublishTx: func(*wire.MsgTx, string) error { return nil },
		Clock:     clock.NewDefaultClock(),
		Budget:    *DefaultBudgetConfig(),
	}, db)
	t.Cleanup(func() { require.NoError(t, arb.Stop()) })

	return arb, channels
}

// TestChainArbitratorFailedAdmissionRetries ensures failed construction and
// failed Start cannot leave an entry that makes the next admission a no-op.
func TestChainArbitratorFailedAdmissionRetries(t *testing.T) {
	t.Parallel()

	for _, failStart := range []bool{false, true} {
		name := "construction"
		if failStart {
			name = "start"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			arb, channels := newRecoveryTestArbitrator(t, 1)
			state := channels[0]
			arb.beat = newBeatFromHeight(0)
			if failStart {
				scope, err := newLogScope(
					arb.cfg.ChainHash,
					state.FundingOutpoint,
				)
				require.NoError(t, err)
				setRecoveryTestCommitSet(t, arb, scope[:], true)
				require.Error(t, arb.WatchNewChannel(state))
				setRecoveryTestCommitSet(
					t, arb, scope[:], false,
				)
			} else {
				closed := channeldb.OpenForTesting(
					t, t.TempDir(),
				)
				require.NoError(t, closed.Close())
				state.Db = closed.ChannelStateDB()
				require.Error(t, arb.WatchNewChannel(state))
				state.Db = arb.chanSource.ChannelStateDB()
			}
			require.Empty(t, arb.activeChannels)
			require.Empty(t, arb.activeWatchers)
			require.NoError(t, arb.WatchNewChannel(state))
			require.Contains(
				t, arb.activeChannels, state.FundingOutpoint,
			)
			require.Contains(
				t, arb.activeWatchers, state.FundingOutpoint,
			)
			require.NoError(t, arb.Stop())
			require.ErrorIs(
				t, arb.WatchNewChannel(state),
				ErrChainArbExiting,
			)
		})
	}
}

// setRecoveryTestCommitSet injects or clears a malformed restart record so
// channel construction succeeds but the following Start must fail.
func setRecoveryTestCommitSet(t *testing.T, arb *ChainArbitrator, scope []byte,
	corrupt bool) {

	t.Helper()
	err := kvdb.Update(arb.chanSource, func(tx kvdb.RwTx) error {
		bucket, err := tx.CreateTopLevelBucket(scope)
		if err != nil {
			return err
		}
		if corrupt {
			return bucket.Put(commitSetKey, []byte{1})
		}

		return bucket.Delete(commitSetKey)
	}, func() {})
	require.NoError(t, err)
}

// TestChainArbitratorFailedStartupStopsResolver ensures an early loading
// failure shuts down the resolution worker launched before loading begins.
func TestChainArbitratorFailedStartupStopsResolver(t *testing.T) {
	t.Parallel()
	arb, _ := newRecoveryTestArbitrator(t, 0)
	require.NoError(t, arb.chanSource.Close())
	require.Error(t, arb.Start(newBeatFromHeight(0)))
	select {
	case <-arb.quit:
	default:
		t.Fatal("failed startup left the resolver running")
	}
}

// TestChainArbitratorConcurrentBlockbeat exercises the beat snapshot used by
// admission and redispatch while the normal dispatcher advances it.
func TestChainArbitratorConcurrentBlockbeat(t *testing.T) {
	t.Parallel()
	arb, _ := newRecoveryTestArbitrator(t, 0)
	require.NoError(t, arb.Start(newBeatFromHeight(0)))
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range 1000 {
			arb.RedispatchBlockbeat(nil)
		}
	}()
	for height := range 1000 {
		require.NoError(
			t,
			arb.ProcessBlock(
				newBeatFromHeight(
					int32(height),
				),
			),
		)
	}
	<-done
}
