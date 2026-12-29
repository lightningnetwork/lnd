package htlcswitch

import (
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	cstate "github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/ticker"
	"github.com/stretchr/testify/require"
)

// gcTestTimeout is how long the tests wait for the garbage collector to act
// before they fail. It only bounds how long a broken test hangs, so it is
// generous enough to never be reached on a loaded machine.
const gcTestTimeout = 30 * time.Second

// recordingFwdPkgStore wraps a real chanstate.Store and records calls to
// forwarding-package query and removal methods so tests can verify batching,
// metadata-only scanning, and shutdown behavior.
type recordingFwdPkgStore struct {
	cstate.Store

	mu                    sync.Mutex
	loadFwdPkgsCalls      int
	loadCompletedCalls    int
	removeBatches         [][]uint64
	onRemoveFwdPkgs       func(batchNum int, heights []uint64)
	onLoadCompletedCalled chan struct{}
}

func (r *recordingFwdPkgStore) LoadFwdPkgs(
	channel *cstate.OpenChannel) ([]*channeldb.FwdPkg, error) {

	r.mu.Lock()
	r.loadFwdPkgsCalls++
	r.mu.Unlock()

	return r.Store.LoadFwdPkgs(channel)
}

func (r *recordingFwdPkgStore) LoadCompletedFwdPkgHeights(
	channel *cstate.OpenChannel) ([]uint64, error) {

	r.mu.Lock()
	r.loadCompletedCalls++
	ch := r.onLoadCompletedCalled
	r.mu.Unlock()

	heights, err := r.Store.LoadCompletedFwdPkgHeights(channel)
	if ch != nil {
		select {
		case ch <- struct{}{}:
		default:
		}
	}

	return heights, err
}

func (r *recordingFwdPkgStore) RemoveFwdPkgs(channel *cstate.OpenChannel,
	heights ...uint64) error {

	cp := make([]uint64, len(heights))
	copy(cp, heights)

	r.mu.Lock()
	r.removeBatches = append(r.removeBatches, cp)
	batchNum := len(r.removeBatches)
	hook := r.onRemoveFwdPkgs
	r.mu.Unlock()

	err := r.Store.RemoveFwdPkgs(channel, heights...)
	if hook != nil {
		hook(batchNum, cp)
	}

	return err
}

func (r *recordingFwdPkgStore) stats() (int, int, [][]uint64) {
	r.mu.Lock()
	defer r.mu.Unlock()

	batches := make([][]uint64, len(r.removeBatches))
	copy(batches, r.removeBatches)

	return r.loadFwdPkgsCalls, r.loadCompletedCalls, batches
}

// setupFwdPkgGCTestLink creates a minimal channelLink backed by a real channel
// DB wrapped with a recordingFwdPkgStore.
func setupFwdPkgGCTestLink(t *testing.T, gcTicker ticker.Ticker,
	initialDelay time.Duration) (*channelLink, *channeldb.ChannelStateDB,
	*recordingFwdPkgStore) {

	t.Helper()

	const chanAmt = btcutil.SatoshiPerBitcoin * 5

	aliceLc, _, err := createTestChannel(
		t, alicePrivKey, bobPrivKey, chanAmt, chanAmt, 0, 0,
		lnwire.NewShortChanIDFromInt(1),
	)
	require.NoError(t, err)

	cdb := testChannelStateDB(t, aliceLc.channel)
	recStore := &recordingFwdPkgStore{
		Store: aliceLc.channel.State().Db,
	}
	aliceLc.channel.State().Db = recStore

	link := &channelLink{
		cfg: ChannelLinkConfig{
			FwdPkgGCTicker:       gcTicker,
			FwdPkgGCInitialDelay: initialDelay,
		},
		channel: aliceLc.channel,
		log:     log.WithPrefix("TestChannelLink:"),
		cg:      fn.NewContextGuard(),
	}

	t.Cleanup(func() {
		link.cg.Quit()
	})

	return link, cdb, recStore
}

// seedFwdPkgs writes completedCount completed forwarding packages (heights
// 1..completedCount) and incompleteCount locked-in packages right after them.
func seedFwdPkgs(t *testing.T, cdb *channeldb.ChannelStateDB,
	ch *lnwallet.LightningChannel, completedCount,
	incompleteCount int) {

	t.Helper()

	scid := ch.ShortChanID()
	packager := channeldb.NewChannelPackager(scid)

	err := kvdb.Update(cdb.GetParentDB().Backend, func(tx kvdb.RwTx) error {
		for h := uint64(1); h <= uint64(completedCount); h++ {
			pkg := channeldb.NewFwdPkg(scid, h, nil, nil)
			if err := packager.AddFwdPkg(tx, pkg); err != nil {
				return err
			}
			err := packager.SetFwdFilter(tx, h, pkg.FwdFilter)
			if err != nil {
				return err
			}
		}

		base := uint64(completedCount)
		for i := uint64(1); i <= uint64(incompleteCount); i++ {
			pkg := channeldb.NewFwdPkg(scid, base+i, nil, nil)
			if err := packager.AddFwdPkg(tx, pkg); err != nil {
				return err
			}
		}

		return nil
	}, func() {})
	require.NoError(t, err)
}

// TestFwdPkgGCBatchedRemoval verifies that loadAndRemove uses the metadata-only
// scan (not LoadFwdPkgs) and deletes completed packages in bounded write
// batches while leaving incomplete packages untouched.
func TestFwdPkgGCBatchedRemoval(t *testing.T) {
	t.Parallel()

	link, cdb, recStore := setupFwdPkgGCTestLink(
		t, ticker.NewForce(time.Hour), 0,
	)

	const (
		completedCount  = 250
		incompleteCount = 3
	)
	seedFwdPkgs(t, cdb, link.channel, completedCount, incompleteCount)

	require.NoError(t, link.loadAndRemove())

	loadCalls, completedCalls, batches := recStore.stats()
	require.Zero(t, loadCalls, "GC should not call LoadFwdPkgs")
	require.Equal(t, 1, completedCalls)
	require.Len(t, batches, 3)
	require.Len(t, batches[0], defaultFwdPkgGCBatchSize)
	require.Len(t, batches[1], defaultFwdPkgGCBatchSize)
	require.Len(t, batches[2], 50)

	// No completed packages should remain, and all incomplete packages
	// should still be on disk.
	remainingCompleted, err := link.channel.LoadCompletedFwdPkgHeights()
	require.NoError(t, err)
	require.Empty(t, remainingCompleted)

	remainingAll, err := link.channel.LoadFwdPkgs()
	require.NoError(t, err)
	require.Len(t, remainingAll, incompleteCount)
}

// TestFwdPkgGCStopsOnShutdown verifies that chunked deletion stops cleanly
// between batches when the link shuts down mid-GC.
func TestFwdPkgGCStopsOnShutdown(t *testing.T) {
	t.Parallel()

	link, cdb, recStore := setupFwdPkgGCTestLink(
		t, ticker.NewForce(time.Hour), 0,
	)

	const completedCount = 250
	seedFwdPkgs(t, cdb, link.channel, completedCount, 0)

	// Simulate link shutdown right after the first batch is committed.
	recStore.onRemoveFwdPkgs = func(batchNum int, _ []uint64) {
		if batchNum == 1 {
			link.cg.Quit()
		}
	}

	require.NoError(t, link.loadAndRemove())

	_, _, batches := recStore.stats()
	require.Len(t, batches, 1)
	require.Len(t, batches[0], defaultFwdPkgGCBatchSize)

	remaining, err := link.channel.LoadCompletedFwdPkgHeights()
	require.NoError(t, err)
	require.Len(t, remaining, completedCount-defaultFwdPkgGCBatchSize)
}

// TestFwdPkgGarbagerInitialDelayAndShutdown verifies that fwdPkgGarbager skips
// running immediately at startup (avoiding a duplicate pass after
// resolveFwdPkgs), waits for FwdPkgGCInitialDelay before running its first
// periodic pass, runs on subsequent ticks, and exits promptly on shutdown.
func TestFwdPkgGarbagerInitialDelayAndShutdown(t *testing.T) {
	t.Parallel()

	t.Run("initial delay then periodic ticks", func(t *testing.T) {
		t.Parallel()

		gcTicker := ticker.NewForce(time.Hour)
		const initialDelay = 40 * time.Millisecond

		link, _, recStore := setupFwdPkgGCTestLink(
			t, gcTicker, initialDelay,
		)
		gcRan := make(chan struct{}, 4)
		recStore.onLoadCompletedCalled = gcRan

		start := time.Now()

		link.cg.WgAdd(1)
		go link.fwdPkgGarbager()

		// Wait for the first pass. It must not run before the initial
		// delay has elapsed. As the delay is measured from before the
		// goroutine was started, this holds however the test is
		// scheduled.
		select {
		case <-gcRan:
		case <-time.After(gcTestTimeout):
			t.Fatal("GC did not run after initial delay")
		}
		require.GreaterOrEqual(t, time.Since(start), initialDelay)

		// Force a periodic tick and verify a second pass executes.
		gcTicker.Force <- time.Now()
		select {
		case <-gcRan:
		case <-time.After(gcTestTimeout):
			t.Fatal("GC did not run on ticker tick")
		}

		link.cg.Quit()
	})

	t.Run("shutdown cancels initial delay immediately", func(t *testing.T) {
		t.Parallel()

		gcTicker := ticker.NewForce(time.Hour)
		link, _, recStore := setupFwdPkgGCTestLink(
			t, gcTicker, time.Hour,
		)
		gcRan := make(chan struct{}, 1)
		recStore.onLoadCompletedCalled = gcRan

		done := make(chan struct{})
		link.cg.WgAdd(1)
		go func() {
			link.fwdPkgGarbager()
			close(done)
		}()

		link.cg.Quit()

		select {
		case <-done:
		case <-time.After(gcTestTimeout):
			t.Fatal("fwdPkgGarbager did not exit promptly on quit")
		}

		select {
		case <-gcRan:
			t.Fatal("GC should not have run after immediate quit")
		default:
		}
	})
}

// TestResolveFwdPkgsBatchesCompletedRemoval verifies that resolveFwdPkgs
// deletes completed forwarding packages in bounded batches rather than one
// write transaction per height.
func TestResolveFwdPkgsBatchesCompletedRemoval(t *testing.T) {
	t.Parallel()

	link, cdb, recStore := setupFwdPkgGCTestLink(
		t, ticker.NewForce(time.Hour), 0,
	)

	const completedCount = 250
	seedFwdPkgs(t, cdb, link.channel, completedCount, 0)

	require.NoError(t, link.resolveFwdPkgs(t.Context()))

	loadCalls, _, batches := recStore.stats()
	require.Equal(t, 1, loadCalls)
	require.Len(t, batches, 3)
	require.Len(t, batches[0], defaultFwdPkgGCBatchSize)
	require.Len(t, batches[1], defaultFwdPkgGCBatchSize)
	require.Len(t, batches[2], 50)

	remaining, err := link.channel.LoadFwdPkgs()
	require.NoError(t, err)
	require.Empty(t, remaining)
}
