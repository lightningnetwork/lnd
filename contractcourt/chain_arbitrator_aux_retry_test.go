package contractcourt

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/stretchr/testify/require"
)

// TestDeferredRecoveryNeedsWork verifies an empty recovery set doesn't arm a
// timer, even when an external owner is configured.
func TestDeferredRecoveryNeedsWork(t *testing.T) {
	t.Parallel()

	arb, _ := newRecoveryTestArbitrator(t, 0)
	ticks := make(chan time.Duration, 1)
	arb.cfg.Clock = clock.NewTestClockWithTickSignal(time.Now(), ticks)
	arb.cfg.AuxChannelLifecycle = fn.Some[AuxChannelLifecycle](
		&mockAuxChannelLifecycle{},
	)
	require.NoError(t, arb.Start(newBeatFromHeight(0)))
	require.NoError(t, arb.Stop())
	require.Empty(t, ticks)
}

// TestChainArbitratorRetriesUnavailableOwner proves unavailable ownership
// cannot block healthy startup, publish a close, or silently discard admission.
func TestChainArbitratorRetriesUnavailableOwner(t *testing.T) {
	t.Parallel()

	for _, owner := range []ChainWatchOwner{
		ChainWatchOwnerLnd, ChainWatchOwnerAux,
	} {
		t.Run(fmt.Sprint(owner), func(t *testing.T) {
			t.Parallel()
			arb, channels := newRecoveryTestArbitrator(t, 2)
			deferred := channels[1].FundingOutpoint
			closeTx := channels[1].FundingTxn.Copy()
			require.NoError(
				t, channels[1].MarkCommitmentBroadcasted(
					closeTx, lntypes.Local,
				),
			)
			published := make(chan struct{}, 1)
			arb.cfg.PublishTx = func(*wire.MsgTx, string) error {
				published <- struct{}{}

				return nil
			}
			var available atomic.Bool
			var attempts atomic.Int32
			ownerFn := func(_ context.Context,
				channel *chanstate.OpenChannel) (
				ChainWatchOwner, error) {

				if channel.FundingOutpoint != deferred {
					return ChainWatchOwnerLnd, nil
				}
				attempts.Add(1)
				if !available.Load() {
					return 0, fmt.Errorf("owner: %w",
						ErrAuxChannelOwnerUnavailable)
				}

				return owner, nil
			}
			lifecycle := fn.Some[AuxChannelLifecycle](
				&mockAuxChannelLifecycle{watchOwner: ownerFn},
			)
			arb.cfg.AuxChannelLifecycle = lifecycle
			require.NoError(t, arb.Start(newBeatFromHeight(0)))
			require.Equal(
				t, []wire.OutPoint{deferred},
				arb.DeferredChannels(),
			)
			require.Eventually(t, func() bool {
				return attempts.Load() >= 2
			}, 3*time.Second, 10*time.Millisecond)
			arb.Lock()
			healthyPoint := channels[0].FundingOutpoint
			_, healthy := arb.activeChannels[healthyPoint]
			_, unknown := arb.activeChannels[deferred]
			arb.Unlock()
			require.True(t, healthy)
			require.False(t, unknown)
			require.Empty(t, published)

			available.Store(true)
			require.Eventually(t, func() bool {
				return len(arb.DeferredChannels()) == 0
			}, 3*time.Second, 10*time.Millisecond)
			arb.Lock()
			_, active := arb.activeChannels[deferred]
			_, watching := arb.activeWatchers[deferred]
			arb.Unlock()
			require.Equal(t, owner == ChainWatchOwnerLnd, active)
			require.Equal(t, active, watching)
			if active {
				require.Len(t, published, 1)
			} else {
				require.Empty(t, published)
			}
		})
	}
}

// TestChainArbitratorDeferredOwnerSurvivesRestart verifies deferred admission
// is reconstructed from the channel database instead of an in-memory record.
func TestChainArbitratorDeferredOwnerSurvivesRestart(t *testing.T) {
	t.Parallel()
	arb, channels := newRecoveryTestArbitrator(t, 1)
	var available atomic.Bool
	arb.cfg.AuxChannelLifecycle = fn.Some[AuxChannelLifecycle](
		&mockAuxChannelLifecycle{
			watchOwner: func(context.Context,
				*chanstate.OpenChannel) (ChainWatchOwner,
				error) {

				if !available.Load() {
					return 0, ErrAuxChannelOwnerUnavailable
				}

				return ChainWatchOwnerLnd, nil
			},
		},
	)
	require.NoError(t, arb.Start(newBeatFromHeight(0)))
	require.NoError(t, arb.Stop())
	restarted := NewChainArbitrator(arb.cfg, arb.chanSource)
	t.Cleanup(func() { require.NoError(t, restarted.Stop()) })
	require.NoError(t, restarted.Start(newBeatFromHeight(1)))
	require.Equal(t, []wire.OutPoint{
		channels[0].FundingOutpoint,
	}, restarted.DeferredChannels())
	available.Store(true)
	require.Eventually(t, func() bool {
		return len(restarted.DeferredChannels()) == 0
	}, 3*time.Second, 10*time.Millisecond)
}

// TestChainArbitratorRetriesFinalization retains native records across a
// transient callback error and cancels the retry loop during shutdown.
func TestChainArbitratorRetriesFinalization(t *testing.T) {
	t.Parallel()
	for _, cancel := range []bool{false, true} {
		t.Run(fmt.Sprint("cancel=", cancel), func(t *testing.T) {
			t.Parallel()
			arb, channels := newRecoveryTestArbitrator(t, 1)
			point := channels[0].FundingOutpoint
			var available atomic.Bool
			var attempts atomic.Int32
			var notified atomic.Bool
			arb.cfg.NotifyFullyResolvedChannel = func(
				wire.OutPoint) {

				notified.Store(true)
			}
			finalize := func(context.Context, wire.OutPoint) error {
				attempts.Add(1)
				if !available.Load() {
					return fmt.Errorf("owner unavailable")
				}

				return nil
			}
			lifecycle := fn.Some[AuxChannelLifecycle](
				&mockAuxChannelLifecycle{finalize: finalize},
			)
			arb.cfg.AuxChannelLifecycle = lifecycle
			require.NoError(t, arb.Start(newBeatFromHeight(0)))
			log := arb.activeChannels[point].log
			require.NoError(t, log.CommitState(StateFullyResolved))
			require.NoError(
				t,
				arb.chanSource.ChannelStateDB().AbandonChannel(
					&point, 4,
				),
			)
			arb.resolvedChan <- point
			require.Eventually(t, func() bool {
				return attempts.Load() > 0
			}, time.Second, 10*time.Millisecond)
			require.False(t, notified.Load())
			arb.Lock()
			_, active := arb.activeChannels[point]
			arb.Unlock()
			require.True(t, active)
			state, err := log.CurrentState(nil)
			require.NoError(t, err)
			require.Equal(t, StateFullyResolved, state)
			if cancel {
				require.NoError(t, arb.Stop())
				require.False(t, notified.Load())
				state, err := log.CurrentState(nil)
				require.NoError(t, err)
				require.Equal(t, StateFullyResolved, state)

				return
			}
			available.Store(true)
			require.Eventually(t, func() bool {
				arb.Lock()
				_, active := arb.activeChannels[point]
				arb.Unlock()

				return notified.Load() && !active
			}, 3*time.Second, 10*time.Millisecond)
			require.GreaterOrEqual(t, attempts.Load(), int32(2))
			require.Eventually(t, func() bool {
				_, err := log.FetchContractResolutions()
				return errors.Is(err, errScopeBucketNoExist)
			}, time.Second, 10*time.Millisecond)
		})
	}
}

// TestChainArbitratorWatchNewChannelRetriesUnavailableOwner verifies that a
// channel whose owner is unavailable during runtime WatchNewChannel admission
// is recorded in DeferredChannels and retried automatically once the owner
// recovers, even when Start began with an empty deferred set.
func TestChainArbitratorWatchNewChannelRetriesUnavailableOwner(t *testing.T) {
	t.Parallel()

	for _, owner := range []ChainWatchOwner{
		ChainWatchOwnerLnd, ChainWatchOwnerAux,
	} {
		t.Run(fmt.Sprint(owner), func(t *testing.T) {
			t.Parallel()

			// Start with zero channels so no deferred retry worker
			// is running at startup.
			arb, _ := newRecoveryTestArbitrator(t, 0)
			var available atomic.Bool
			var attempts atomic.Int32
			ownerFn := func(context.Context,
				*chanstate.OpenChannel) (
				ChainWatchOwner, error) {

				attempts.Add(1)
				if !available.Load() {
					return 0, fmt.Errorf("owner: %w",
						ErrAuxChannelOwnerUnavailable)
				}

				return owner, nil
			}
			lifecycle := fn.Some[AuxChannelLifecycle](
				&mockAuxChannelLifecycle{watchOwner: ownerFn},
			)
			arb.cfg.AuxChannelLifecycle = lifecycle
			require.NoError(t, arb.Start(newBeatFromHeight(0)))
			require.Empty(t, arb.DeferredChannels())

			// Persist a new channel at runtime and call
			// WatchNewChannel while the owner is unavailable.
			channel, _, err := lnwallet.CreateTestChannels(
				t, channeldb.SingleFunderTweaklessBit,
			)
			require.NoError(t, err)
			state := channel.State()
			state.Db = arb.chanSource.ChannelStateDB()
			require.NoError(t, state.SyncPending(
				&net.TCPAddr{
					IP:   net.ParseIP("127.0.0.1"),
					Port: 19556,
				},
				102,
			))
			point := state.FundingOutpoint

			err = arb.WatchNewChannel(state)
			require.ErrorIs(t, err, ErrAuxChannelOwnerUnavailable)
			require.Equal(
				t, []wire.OutPoint{point},
				arb.DeferredChannels(),
			)

			// The retry worker must start dynamically and poll
			// while the owner remains unavailable.
			require.Eventually(t, func() bool {
				return attempts.Load() >= 2
			}, 3*time.Second, 10*time.Millisecond)

			available.Store(true)
			require.Eventually(t, func() bool {
				return len(arb.DeferredChannels()) == 0
			}, 3*time.Second, 10*time.Millisecond)

			arb.Lock()
			_, active := arb.activeChannels[point]
			_, watching := arb.activeWatchers[point]
			arb.Unlock()
			require.Equal(t, owner == ChainWatchOwnerLnd, active)
			require.Equal(t, active, watching)
		})
	}
}
