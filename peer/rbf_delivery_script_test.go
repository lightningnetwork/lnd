package peer

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/htlcswitch"
	"github.com/lightningnetwork/lnd/lntest/mock"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/msgmux"
	"github.com/stretchr/testify/require"
)

// countingWalletController is a WalletController that counts how many delivery
// addresses the wallet is asked to derive. In production every derived address
// advances the wallet's address index and is written to the wallet database, so
// this count stands in for how far a peer can push the index by repeating a
// shutdown message.
type countingWalletController struct {
	*mock.WalletController

	draws atomic.Int32
}

// NewAddress counts the derivation, then defers to the embedded mock wallet.
func (c *countingWalletController) NewAddress(addrType lnwallet.AddressType,
	change bool, account string) (address.Address, error) {

	c.draws.Add(1)

	return c.WalletController.NewAddress(addrType, change, account)
}

// drainOutgoing keeps the peer's outgoing queue moving for the duration of a
// test. The peer is not started here, so nothing else would read the queue and
// a
// sender waiting on a result would block forever.
func drainOutgoing(t *testing.T, p *Brontide, sent chan<- lnwire.Message) {
	t.Helper()

	done := t.Context().Done()

	go func() {
		for {
			select {
			case msg := <-p.outgoingQueue:
				sent <- msg.msg

				if msg.errChan != nil {
					msg.errChan <- nil
				}

			case <-done:
				return
			}
		}
	}()
}

// rbfCloseUnflushedHarness prepares a peer that has negotiated the RBF coop
// close feature over its own channel with an active unflushed link and a
// wallet controller that counts address derivations.
func rbfCloseUnflushedHarness(t *testing.T) (*Brontide,
	*lnwallet.LightningChannel, lnwire.ChannelID, *mockUpdateHandler,
	*countingWalletController, chan lnwire.Message) {

	t.Helper()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	alicePeer := harness.peer
	chanID := lnwire.NewChanIDFromOutPoint(
		harness.channel.ChannelPoint(),
	)

	// The closer has to be built over the peer's own channel, since that is
	// the state whose shutdown info is persisted.
	lnChan, ok := alicePeer.activeChannels.Load(chanID)
	require.True(t, ok)

	sent := make(chan lnwire.Message, 10)
	drainOutgoing(t, alicePeer, sent)
	useTestCloseRouter(t, alicePeer)

	// Negotiate the RBF coop close feature so the closer under test is the
	// RBF one, and leave the local upfront shutdown script unset so the
	// delivery script is derived rather than taken from the channel.
	rbfBits := lnwire.NewRawFeatureVector(lnwire.RbfCoopCloseOptional)
	alicePeer.cfg.Features = lnwire.NewFeatureVector(
		rbfBits, lnwire.Features,
	)
	alicePeer.remoteFeatures = lnwire.NewFeatureVector(
		rbfBits, lnwire.Features,
	)
	require.True(
		t, alicePeer.rbfCoopCloseAllowed(chanID, lnChan.ChanType()),
	)

	mockLink := newMockUpdateHandler(chanID)
	harness.mockSwitch.links = append(harness.mockSwitch.links, mockLink)

	require.IsType(
		t, (*mock.WalletController)(nil),
		alicePeer.cfg.Wallet.WalletController,
	)
	baseWallet, _ :=
		alicePeer.cfg.Wallet.WalletController.(*mock.WalletController)
	counting := &countingWalletController{WalletController: baseWallet}
	alicePeer.cfg.Wallet.WalletController = counting

	return alicePeer, lnChan, chanID, mockLink, counting, sent
}

// rbfCloseHarness prepares a peer that has negotiated the RBF coop close
// feature over its own channel with a flushed link and counted wallet address
// derivations.
func rbfCloseHarness(t *testing.T) (*Brontide, *lnwallet.LightningChannel,
	lnwire.ChannelID, *countingWalletController, chan lnwire.Message) {

	t.Helper()

	// Report the channel link as flushed in both directions so the closer
	// reaches its fee phase on the first shutdown.
	alicePeer, lnChan, chanID, mockLink, counting, sent :=
		rbfCloseUnflushedHarness(t)
	mockLink.DisableAdds(htlcswitch.Outgoing)
	mockLink.DisableAdds(htlcswitch.Incoming)

	return alicePeer, lnChan, chanID, counting, sent
}

// persistedShutdownScript returns the delivery script on record for the
// channel.
func persistedShutdownScript(t *testing.T,
	channel *lnwallet.LightningChannel) lnwire.DeliveryAddress {

	t.Helper()

	shutdownInfo, err := channel.State().ShutdownInfo()
	require.NoError(t, err)

	var script lnwire.DeliveryAddress
	shutdownInfo.WhenSome(func(info channeldb.ShutdownInfo) {
		script = info.DeliveryScript.Val
	})

	return script
}

// TestRbfRepeatedShutdownKeepsDeliveryScript verifies that a peer repeating its
// shutdown message cannot make us derive a fresh delivery address on each
// attempt. The RBF closer is re-initialized after every protocol error, so the
// peer's next shutdown reaches a new state machine; each of those used to draw
// another wallet address. Left unbounded, the resulting address gap puts a
// later
// deposit outside the wallet's seed recovery window.
func TestRbfRepeatedShutdownKeepsDeliveryScript(t *testing.T) {
	t.Parallel()

	alicePeer, lnChan, chanID, counting, sent := rbfCloseHarness(t)

	remoteScript := genScript(t, p2wshAddress)
	shutdownMsg := msgmux.PeerMsg{
		PeerPub: *alicePeer.IdentityKey(),
		Message: lnwire.NewShutdown(chanID, remoteScript),
	}

	// The peer opens the close, and we answer with a shutdown of our own.
	_, err := alicePeer.initRbfChanCloser(lnChan)
	require.NoError(t, err)
	require.NoError(t, routeMsg(t, alicePeer, shutdownMsg))

	// The first shutdown derives and persists one delivery script before it
	// can be sent.
	var ours *lnwire.Shutdown
	for ours == nil {
		select {
		case msg := <-sent:
			if shutdown, ok := msg.(*lnwire.Shutdown); ok {
				ours = shutdown
			}

		case <-t.Context().Done():
			t.Fatal("peer never sent a shutdown")
		}
	}
	require.EqualValues(t, 1, counting.draws.Load())
	firstScript := ours.Address
	require.Equal(t, firstScript, persistedShutdownScript(t, lnChan))

	// The peer now repeats its shutdown, each time reaching a closer that
	// the previous error re-initialized. This is the retry a peer gets for
	// free.
	for range 5 {
		_, err := alicePeer.initRbfChanCloser(lnChan)
		require.NoError(t, err)

		require.NoError(t, routeMsg(t, alicePeer, shutdownMsg))
	}

	// Give the closers a chance to act on the messages they were handed, so
	// the assertion below is not passing on an unread mailbox.
	require.Never(t, func() bool {
		return counting.draws.Load() > 1
	}, shortTimeout, time.Millisecond)

	require.EqualValues(t, 1, counting.draws.Load(),
		"repeated shutdowns advanced the wallet address index")
	require.Equal(t, firstScript, persistedShutdownScript(t, lnChan),
		"repeated shutdowns changed the persisted shutdown script")

	// The restart path builds a fresh closer over the same channel, and it
	// reuses the script on record too.
	script, err := alicePeer.rbfDeliveryScript(lnChan)
	require.NoError(t, err)
	require.Equal(t, firstScript, script)
	require.EqualValues(t, 1, counting.draws.Load())
}

// TestRbfDeliveryScriptDerivesOnce checks that a channel which has never sent a
// shutdown gets exactly one script derived, and that the script takes part in
// the
// reuse afterwards.
func TestRbfDeliveryScriptDerivesOnce(t *testing.T) {
	t.Parallel()

	alicePeer, lnChan, _, counting, _ := rbfCloseHarness(t)

	// Nothing has been sent for this channel yet, so this is the first and
	// only
	// derivation.
	script, err := alicePeer.rbfDeliveryScript(lnChan)
	require.NoError(t, err)
	require.NotEmpty(t, script)
	require.EqualValues(t, 1, counting.draws.Load())

	// Once that script is on record, as sending a shutdown would leave it,
	// the
	// next caller reuses it instead of deriving another.
	require.NoError(t, lnChan.MarkShutdownSent(
		channeldb.NewShutdownInfo(script, false),
	))

	reused, err := alicePeer.rbfDeliveryScript(lnChan)
	require.NoError(t, err)
	require.Equal(t, script, reused)
	require.EqualValues(t, 1, counting.draws.Load())
}

// TestRbfDeliveryScriptRejectsEmptyRecord verifies that corrupted persisted
// state cannot make the closer silently choose a new script that disagrees
// with the shutdown record used on the next restart.
func TestRbfDeliveryScriptRejectsEmptyRecord(t *testing.T) {
	t.Parallel()

	alicePeer, lnChan, _, counting, _ := rbfCloseHarness(t)
	require.NoError(t, lnChan.MarkShutdownSent(
		channeldb.NewShutdownInfo(nil, false),
	))

	_, err := alicePeer.rbfDeliveryScript(lnChan)
	require.ErrorContains(t, err, "stored shutdown script is empty")
	require.Zero(t, counting.draws.Load())
}

// TestRbfRepeatedShutdownDisableChannelError verifies that a channel whose
// graph edge is missing still closes cooperatively, and that a peer repeating
// its shutdown cannot make us derive more than one delivery address.
// DisableChannel fails on every attempt here, which is logged and does not
// stop the close, so the first shutdown derives and persists one script and
// every later closer reuses it.
func TestRbfRepeatedShutdownDisableChannelError(t *testing.T) {
	t.Parallel()

	// Arrange: prepare an RBF peer with an unflushed channel link and an
	// empty channel graph so FinalBalances returns None and DisableChannel
	// fails with graphdb.ErrEdgeNotFound on every inbound shutdown.
	alicePeer, lnChan, chanID, mockLink, counting, sent :=
		rbfCloseUnflushedHarness(t)
	t.Cleanup(func() {
		alicePeer.deleteActiveChanCloser(chanID, lnChan.ChannelPoint())
		alicePeer.cg.Quit()
	})

	remoteScript := genScript(t, p2wshAddress)
	shutdownMsg := msgmux.PeerMsg{
		PeerPub: *alicePeer.IdentityKey(),
		Message: lnwire.NewShutdown(chanID, remoteScript),
	}

	// Act: deliver the first inbound shutdown and wait for the close to
	// persist its delivery script despite the DisableChannel failure.
	_, err := alicePeer.initRbfChanCloser(lnChan)
	require.NoError(t, err)
	require.NoError(t, routeMsg(t, alicePeer, shutdownMsg))

	require.Eventually(t, func() bool {
		info, err := lnChan.State().ShutdownInfo()

		return err == nil && info.IsSome()
	}, timeout, 10*time.Millisecond)
	firstScript := persistedShutdownScript(t, lnChan)
	require.NotEmpty(t, firstScript)
	require.EqualValues(t, 1, counting.draws.Load())

	// Act: repeat the shutdown five times, each time over a freshly
	// initialized closer, as a reconnecting peer would.
	for range 5 {
		_, err := alicePeer.initRbfChanCloser(lnChan)
		require.NoError(t, err)
		require.NoError(t, routeMsg(t, alicePeer, shutdownMsg))
	}

	// Assert: no further address was derived, the persisted script did not
	// change, outgoing adds were disabled for the close, and the
	// DisableChannel failure never reached the peer as an error.
	require.Never(t, func() bool {
		return counting.draws.Load() > 1
	}, shortTimeout, time.Millisecond)
	require.EqualValues(t, 1, counting.draws.Load(),
		"repeated shutdowns advanced the wallet address index")
	require.Equal(t, firstScript, persistedShutdownScript(t, lnChan))
	require.True(t, mockLink.isOutgoingAddBlocked.Load())

	for {
		select {
		case msg := <-sent:
			_, isErr := msg.(*lnwire.Error)
			require.False(t, isErr, "peer got error: %v", msg)

			continue

		default:
		}

		break
	}
}
