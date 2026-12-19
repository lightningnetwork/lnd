package peer

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcd/address/v2"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/actor"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/contractcourt"
	"github.com/lightningnetwork/lnd/fn/v2"
	graphdb "github.com/lightningnetwork/lnd/graph/db"
	"github.com/lightningnetwork/lnd/htlcswitch"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lnpeer"
	"github.com/lightningnetwork/lnd/lntest/wait"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwallet/chancloser"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/msgmux"
	"github.com/lightningnetwork/lnd/onionmessage"
	"github.com/lightningnetwork/lnd/protofsm"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/sqldb"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/lightningnetwork/lnd/tor"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"golang.org/x/time/rate"
)

var (
	// p2SHAddress is a valid pay to script hash address.
	p2SHAddress = "2NBFNJTktNa7GZusGbDbGKRZTxdK9VVez3n"

	// p2wshAddress is a valid pay to witness script hash address.
	p2wshAddress = "bc1qrp33g0q5c5txsp9arysrx4k6zdkfs4nce4xj0gdcccefvpysxf3qccfmv3"
)

// stoppedHookUpdateHandler models a link whose event loop is reporting a
// failure while the peer tries to register a close hook. The event loop only
// stops after the failure report has left the link.
type stoppedHookUpdateHandler struct {
	*mockUpdateHandler

	blockCommit     bool
	hookStarted     chan struct{}
	htlcManagerDone chan struct{}
}

func (s *stoppedHookUpdateHandler) waitForManager(
	ctx context.Context) error {

	close(s.hookStarted)

	select {
	case <-s.htlcManagerDone:
		return htlcswitch.ErrLinkShuttingDown
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *stoppedHookUpdateHandler) OnCommitOnce(
	ctx context.Context, _ htlcswitch.LinkDirection, hook func(),
) error {
	// The commit hook blocks on the manager until the test releases it.
	if s.blockCommit {
		return s.waitForManager(ctx)
	}

	hook()

	return nil
}

func (s *stoppedHookUpdateHandler) OnFlushedOnce(
	ctx context.Context, hook func(),
) error {
	// The flush hook mirrors commit blocking for the opposite case.
	if !s.blockCommit {
		return s.waitForManager(ctx)
	}

	hook()

	return nil
}

// TestPeerChannelClosureShutdownResponseLinkRemoved tests the shutdown
// response we get if the link for the channel can't be found in the
// switch. This test was added due to a regression.
func TestPeerChannelClosureShutdownResponseLinkRemoved(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err, "unable to create test channels")

	var (
		alicePeer = harness.peer
		bobChan   = harness.channel
	)

	chanPoint := bobChan.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)

	dummyDeliveryScript := genScript(t, p2wshAddress)

	// We send a shutdown request to Alice. She will now be the responding
	// node in this shutdown procedure. We first expect Alice to answer
	// this shutdown request with a Shutdown message.
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: lnwire.NewShutdown(chanID, dummyDeliveryScript),
	}

	var msg lnwire.Message
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive shutdown message")
	}

	shutdownMsg, ok := msg.(*lnwire.Shutdown)
	if !ok {
		t.Fatalf("expected Shutdown message, got %T", msg)
	}

	require.NotEqualValues(t, shutdownMsg.Address, dummyDeliveryScript)
}

// TestPeerChannelClosureRejectsDirtyChannelWithoutLink rejects dirty channels
// without a link.
func TestPeerChannelClosureRejectsDirtyChannelWithoutLink(t *testing.T) {
	addHtlc := func(a, b *chanstate.OpenChannel) {
		aliceCommit := a.LocalCommitment
		aliceCommit.Htlcs = []chanstate.HTLC{{
			Amt:           1_000_000,
			RefundTimeout: 1000,
			OutputIndex:   2,
			Incoming:      false,
		}}
		a.LocalCommitment = aliceCommit
		a.RemoteCommitment = aliceCommit

		bobCommit := b.LocalCommitment
		bobCommit.Htlcs = []chanstate.HTLC{{
			Amt:           1_000_000,
			RefundTimeout: 1000,
			OutputIndex:   2,
			Incoming:      true,
		}}
		b.LocalCommitment = bobCommit
		b.RemoteCommitment = bobCommit
	}

	harness, err := createTestPeerWithChannel(t, addHtlc)
	require.NoError(t, err)

	peer := harness.peer
	chanPoint := harness.channel.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
	require.Empty(t, harness.mockSwitch.links)

	peer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: lnwire.NewShutdown(
			chanID, genScript(t, p2wshAddress),
		),
	}

	select {
	case <-peer.cg.Done():
	case <-time.After(timeout):
		t.Fatal("peer accepted a dirty channel without a link")
	}

	_, found := peer.activeChanCloses.Load(chanID)
	require.False(t, found)

	select {
	case out := <-peer.outgoingQueue:
		t.Fatalf("unexpected close message: %T", out.msg)

	case <-time.After(shortTimeout):
	}
}

// TestPeerShutdownAnySegwitScript checks that a Shutdown read off the wire is
// handed to the co-op close flow when its delivery script is a witness program
// that option_shutdown_anysegwit allows, up to the 42-byte maximum. A script
// above 34 bytes used to fail decoding, which disconnected the peer.
func TestPeerShutdownAnySegwitScript(t *testing.T) {
	t.Parallel()

	// Both cases are witness v2 programs, OP_2 followed by a single push.
	testCases := []struct {
		name     string
		pushSize int
	}{
		{name: "34-byte script", pushSize: 32},
		{name: "42-byte script", pushSize: 40},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			harness, err := createTestPeerWithChannel(t, noUpdate)
			require.NoError(t, err)

			alicePeer := harness.peer
			anySegwit := lnwire.NewFeatureVector(
				lnwire.NewRawFeatureVector(
					lnwire.ShutdownAnySegwitOptional,
				),
				lnwire.Features,
			)
			alicePeer.remoteFeatures = anySegwit
			alicePeer.cfg.Features = anySegwit

			chanID := lnwire.NewChanIDFromOutPoint(
				harness.channel.ChannelPoint(),
			)
			harness.mockSwitch.links = append(
				harness.mockSwitch.links,
				newMockUpdateHandler(chanID),
			)

			// The harness does not run a message router, so stand
			// in for one with no Shutdown endpoint, which leaves
			// the message to the peer's own dispatch.
			router := &mockMsgRouter{}
			router.On("RouteMsg", mock.Anything).Return(
				msgmux.ErrUnableToRouteMsg,
			).Maybe()
			alicePeer.msgRouter = fn.Some[msgmux.Router](router)

			script := lnwire.DeliveryAddress(append(
				[]byte{txscript.OP_2, byte(tc.pushSize)},
				bytes.Repeat([]byte{0x01}, tc.pushSize)...,
			))
			require.True(t, lnwallet.ValidateUpfrontShutdown(
				script, &alicePeer.cfg.Wallet.Cfg.NetParams,
			))

			var b bytes.Buffer
			_, err = lnwire.WriteMessage(
				&b, lnwire.NewShutdown(chanID, script), 0,
			)
			require.NoError(t, err)

			alicePeer.cg.WgAdd(1)
			go alicePeer.readHandler()

			select {
			case harness.mockConn.readMessages <- b.Bytes():
			case <-alicePeer.cg.Done():
				t.Fatal("peer disconnected before Shutdown " +
					"was delivered")
			}

			// Alice answers with her own Shutdown rather than
			// dropping the connection.
			select {
			case outMsg := <-alicePeer.outgoingQueue:
				_, ok := outMsg.msg.(*lnwire.Shutdown)
				require.True(t, ok, "expected Shutdown, got %T",
					outMsg.msg)

			case <-alicePeer.cg.Done():
				t.Fatal("peer disconnected on a valid " +
					"anysegwit delivery script")

			case <-time.After(timeout):
				t.Fatal("did not receive Shutdown message")
			}
		})
	}
}

// TestPeerChannelClosureAcceptFeeResponder tests the shutdown responder's
// behavior if we can agree on the fee immediately.
func TestPeerChannelClosureAcceptFeeResponder(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err, "unable to create test channels")

	var (
		alicePeer       = harness.peer
		bobChan         = harness.channel
		mockSwitch      = harness.mockSwitch
		broadcastTxChan = harness.publishTx
		notifier        = harness.notifier
	)

	chanPoint := bobChan.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)

	mockLink := newMockUpdateHandler(chanID)
	mockSwitch.links = append(mockSwitch.links, mockLink)

	dummyDeliveryScript := genScript(t, p2wshAddress)

	// We send a shutdown request to Alice. She will now be the responding
	// node in this shutdown procedure. We first expect Alice to answer
	// this shutdown request with a Shutdown message.
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: lnwire.NewShutdown(chanID, dummyDeliveryScript),
	}

	var msg lnwire.Message
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive shutdown message")
	}

	shutdownMsg, ok := msg.(*lnwire.Shutdown)
	if !ok {
		t.Fatalf("expected Shutdown message, got %T", msg)
	}

	respDeliveryScript := shutdownMsg.Address
	require.NotEqualValues(t, respDeliveryScript, dummyDeliveryScript)

	// Alice will then send a ClosingSigned message, indicating her proposed
	// closing transaction fee. Alice sends the ClosingSigned message as she is
	// the initiator of the channel.
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive ClosingSigned message")
	}

	respClosingSigned, ok := msg.(*lnwire.ClosingSigned)
	if !ok {
		t.Fatalf("expected ClosingSigned message, got %T", msg)
	}

	// We accept the fee, and send a ClosingSigned with the same fee back,
	// so she knows we agreed.
	aliceFee := respClosingSigned.FeeSatoshis
	bobSig, _, _, err := bobChan.CreateCloseProposal(
		aliceFee, dummyDeliveryScript, respDeliveryScript,
	)
	require.NoError(t, err, "error creating close proposal")

	parsedSig, err := lnwire.NewSigFromSignature(bobSig)
	require.NoError(t, err, "error parsing signature")
	closingSigned := lnwire.NewClosingSigned(chanID, aliceFee, parsedSig)
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: closingSigned,
	}

	// Alice should now see that we agreed on the fee, and should broadcast the
	// closing transaction.
	select {
	case <-broadcastTxChan:
	case <-time.After(timeout):
		t.Fatalf("closing tx not broadcast")
	}

	// Need to pull the remaining message off of Alice's outgoing queue.
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive ClosingSigned message")
	}
	if _, ok := msg.(*lnwire.ClosingSigned); !ok {
		t.Fatalf("expected ClosingSigned message, got %T", msg)
	}

	// Alice should be waiting in a goroutine for a confirmation.
	notifier.ConfChan <- &chainntnfs.TxConfirmation{}
}

// TestPeerChannelClosureFlushDrivesNegotiation checks that a legacy cooperative
// close holds off on fee negotiation until the link reports that the channel
// has drained, and that the report is what carries the negotiation forward. The
// link notices the flush on its own goroutine, so it hands the channel to the
// channelManager rather than advancing the closer itself.
func TestPeerChannelClosureFlushDrivesNegotiation(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err, "unable to create test channels")

	var (
		alicePeer       = harness.peer
		bobChan         = harness.channel
		mockSwitch      = harness.mockSwitch
		broadcastTxChan = harness.publishTx
		notifier        = harness.notifier
	)

	chanPoint := bobChan.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)

	// The link holds on to the flush hook rather than running it inline, so
	// we get to say when the channel looks drained.
	mockLink := newDeferredFlushUpdateHandler(chanID)
	mockSwitch.links = append(mockSwitch.links, mockLink)

	dummyDeliveryScript := genScript(t, p2wshAddress)

	// We send a shutdown request to Alice, and expect her own Shutdown in
	// response.
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: lnwire.NewShutdown(chanID, dummyDeliveryScript),
	}

	var msg lnwire.Message
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive shutdown message")
	}

	shutdownMsg, ok := msg.(*lnwire.Shutdown)
	require.True(t, ok, "expected Shutdown message, got %T", msg)

	respDeliveryScript := shutdownMsg.Address

	// The channel hasn't drained yet, so Alice shouldn't have opened fee
	// negotiation, even though she's the one that funded the channel.
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		t.Fatalf("negotiation started before the channel flushed: %T",
			outMsg.msg)

	case <-time.After(shortTimeout):
	}

	// A flush report for a channel we have no closer for should be dropped
	// on the floor rather than start anything.
	var unknownChanID lnwire.ChannelID
	select {
	case alicePeer.chanCloseFlushed <- unknownChanID:
	case <-time.After(timeout):
		t.Fatalf("channelManager not reading flush reports")
	}

	// Now we let the link report the flush, which is what should carry the
	// negotiation into its fee phase.
	select {
	case hook := <-mockLink.flushHooks:
		go hook()
	case <-time.After(timeout):
		t.Fatalf("no flush hook was registered")
	}

	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive ClosingSigned message")
	}

	respClosingSigned, ok := msg.(*lnwire.ClosingSigned)
	require.True(t, ok, "expected ClosingSigned message, got %T", msg)

	// We accept the fee, and send a ClosingSigned with the same fee back so
	// she knows we agreed.
	aliceFee := respClosingSigned.FeeSatoshis
	bobSig, _, _, err := bobChan.CreateCloseProposal(
		aliceFee, dummyDeliveryScript, respDeliveryScript,
	)
	require.NoError(t, err, "error creating close proposal")

	parsedSig, err := lnwire.NewSigFromSignature(bobSig)
	require.NoError(t, err, "error parsing signature")

	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: lnwire.NewClosingSigned(chanID, aliceFee, parsedSig),
	}

	// Alice should now see that we agreed on the fee, and broadcast the
	// closing transaction.
	select {
	case <-broadcastTxChan:
	case <-time.After(timeout):
		t.Fatalf("closing tx not broadcast")
	}

	// Need to pull the remaining message off of Alice's outgoing queue.
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive ClosingSigned message")
	}
	_, ok = msg.(*lnwire.ClosingSigned)
	require.True(t, ok, "expected ClosingSigned message, got %T", msg)

	// Alice should be waiting in a goroutine for a confirmation.
	notifier.ConfChan <- &chainntnfs.TxConfirmation{}
}

// TestCloseHookRegistrationDoesNotBlockLinkFailure verifies that a link can
// hand its failure to the peer while the peer is registering either legacy
// close hook. The failure report must leave the link before its event loop can
// stop, and stopping the event loop is what releases hook registration.
func TestCloseHookRegistrationDoesNotBlockLinkFailure(t *testing.T) {
	testCases := []struct {
		name        string
		blockCommit bool
	}{
		{name: "commit hook", blockCommit: true},
		{name: "flush hook"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			harness, err := createTestPeerWithChannel(t, noUpdate)
			require.NoError(t, err)

			alicePeer := harness.peer
			chanPoint := harness.channel.ChannelPoint()
			chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
			mockLink := &stoppedHookUpdateHandler{
				mockUpdateHandler: newMockUpdateHandler(chanID),
				blockCommit:       testCase.blockCommit,
				hookStarted:       make(chan struct{}),
				htlcManagerDone:   make(chan struct{}),
			}
			harness.mockSwitch.links = []htlcswitch.
				ChannelUpdateHandler{
				mockLink,
			}

			alicePeer.chanCloseMsgs <- &closeMsg{
				cid: chanID,
				msg: lnwire.NewShutdown(
					chanID, genScript(t, p2wshAddress),
				),
			}

			if !testCase.blockCommit {
				select {
				case out := <-alicePeer.outgoingQueue:
					_, ok := out.msg.(*lnwire.Shutdown)
					require.True(t, ok)
				case <-time.After(timeout):
					t.Fatal("shutdown was not queued")
				}
			}

			select {
			case <-mockLink.hookStarted:
			case <-time.After(timeout):
				t.Fatal("close hook registration did not start")
			}

			reported := make(chan struct{})
			report := linkFailureReport{
				chanPoint: chanPoint,
				linkErr: htlcswitch.LinkFailureError{
					FailureAction: htlcswitch.
						LinkFailureForceNone,
				},
			}
			go func() {
				select {
				case alicePeer.linkFailures.ChanIn() <- report:
					close(reported)
				case <-alicePeer.cg.Done():
				}
			}()

			select {
			case <-reported:
				close(mockLink.htlcManagerDone)
			case <-time.After(timeout):
				t.Fatal("link failure remained blocked " +
					"on peer manager")
			}

			select {
			case out := <-alicePeer.outgoingQueue:
				_, ok := out.msg.(*lnwire.Error)
				require.Truef(t, ok, "expected Error, got %T",
					out.msg)
				out.errChan <- nil
			case <-time.After(timeout):
				t.Fatal("peer manager did not process " +
					"link failure")
			}
		})
	}
}

// TestLinkFailureRetiresRestoredLegacyCloser retires a restored closer after
// link failure.
func TestLinkFailureRetiresRestoredLegacyCloser(t *testing.T) {
	const htlcAmt = btcutil.Amount(1_000_000)
	htlcMsat := lnwire.NewMSatFromSatoshis(htlcAmt)

	addHtlc := func(a, b *chanstate.OpenChannel) {
		commitFee := lnwire.NewMSatFromSatoshis(
			a.LocalCommitment.CommitFee,
		)

		aliceCommit := a.LocalCommitment
		aliceCommit.LocalBalance -= htlcMsat + commitFee
		aliceCommit.LocalHtlcIndex = 1
		aliceCommit.LocalLogIndex = 1
		aliceCommit.Htlcs = []chanstate.HTLC{{
			Amt:           htlcMsat,
			RefundTimeout: 1000,
			OutputIndex:   2,
			Incoming:      false,
		}}
		a.LocalCommitment = aliceCommit
		a.RemoteCommitment = aliceCommit

		bobCommit := b.LocalCommitment
		bobCommit.RemoteBalance -= htlcMsat + commitFee
		bobCommit.RemoteHtlcIndex = 1
		bobCommit.RemoteLogIndex = 1
		bobCommit.Htlcs = []chanstate.HTLC{{
			Amt:           htlcMsat,
			RefundTimeout: 1000,
			OutputIndex:   2,
			Incoming:      true,
		}}
		b.LocalCommitment = bobCommit
		b.RemoteCommitment = bobCommit
	}

	harness, err := createTestPeerWithChannel(t, addHtlc)
	require.NoError(t, err)

	firstPeer := harness.peer
	chanPoint := harness.channel.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
	firstLink := newDeferredFlushUpdateHandler(chanID)
	harness.mockSwitch.links = append(harness.mockSwitch.links, firstLink)
	closeReq := newTestCloseRequest(&chanPoint, 1)
	closeReq.CloseType = contractcourt.CloseRegular
	closeReq.TargetFeePerKw = 12500
	firstPeer.localCloseChanReqs <- closeReq

	select {
	case out := <-firstPeer.outgoingQueue:
		_, ok := out.msg.(*lnwire.Shutdown)
		require.True(t, ok, "expected Shutdown, got %T", out.msg)

	case <-time.After(timeout):
		t.Fatal("initial peer did not send Shutdown")
	}

	firstPeer.Disconnect(errors.New("test reconnect"))
	firstPeer.cg.WgWait()
	dbChans, err := firstPeer.cfg.ChannelDB.FetchOpenChannels(
		firstPeer.cfg.Addr.IdentityKey,
	)
	require.NoError(t, err)
	require.Len(t, dbChans, 1)
	require.NotNil(t, harness.privKey)

	signer := input.NewMockSigner(
		[]*btcec.PrivateKey{harness.privKey}, nil,
	)
	sigPool := lnwallet.NewSigPool(1, signer)
	require.NoError(t, sigPool.Start())
	t.Cleanup(func() {
		require.NoError(t, sigPool.Stop())
	})

	restoredChan, err := lnwallet.NewLightningChannel(
		signer, dbChans[0], sigPool,
		lnwallet.WithLeafStore(&lnwallet.MockAuxLeafStore{}),
		lnwallet.WithAuxSigner(lnwallet.NewAuxSignerMock(
			lnwallet.EmptyMockJobHandler,
		)),
	)
	require.NoError(t, err)
	require.Len(t, restoredChan.ActiveHtlcs(), 1)

	reconnectedPeer := NewBrontide(firstPeer.cfg)
	reconnectedPeer.remoteFeatures = lnwire.EmptyFeatureVector()
	reconnectedPeer.storeActiveChannel(chanID, restoredChan)

	restoredShutdown, err := reconnectedPeer.restartCoopClose(restoredChan)
	require.NoError(t, err)
	require.NotNil(t, restoredShutdown)
	_, ok := reconnectedPeer.activeChanCloses.Load(chanID)
	require.True(t, ok, "legacy closer was not restored")

	reconnectedLink := newDeferredFlushUpdateHandler(chanID)
	harness.mockSwitch.links = []htlcswitch.ChannelUpdateHandler{
		reconnectedLink,
	}

	reconnectedPeer.linkFailures.Start()
	reconnectedPeer.cg.WgAdd(1)
	go reconnectedPeer.channelManager()
	t.Cleanup(func() {
		reconnectedPeer.Disconnect(errors.New("test complete"))
		reconnectedPeer.cg.WgWait()
	})
	reconnectedPeer.linkFailures.ChanIn() <- linkFailureReport{
		chanPoint: chanPoint,
		linkErr: htlcswitch.LinkFailureError{
			FailureAction: htlcswitch.LinkFailureForceNone,
		},
	}

	select {
	case out := <-reconnectedPeer.outgoingQueue:
		_, ok := out.msg.(*lnwire.Error)
		require.True(t, ok, "expected Error, got %T", out.msg)
		out.errChan <- nil

	case <-time.After(timeout):
		t.Fatal("peer did not report the link failure")
	}

	_, channelFound := reconnectedPeer.activeChannels.Load(chanID)
	require.False(t, channelFound)
	_, closerFound := reconnectedPeer.activeChanCloses.Load(chanID)
	require.False(t, closerFound)
	harness.mockSwitch.links = nil
	reconnectedPeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: lnwire.NewShutdown(
			chanID, genScript(t, p2wshAddress),
		),
	}

	select {
	case out := <-reconnectedPeer.outgoingQueue:
		t.Fatalf("stale closer handled Shutdown: %T", out.msg)

	case <-time.After(shortTimeout):
	}

	select {
	case tx := <-harness.publishTx:
		t.Fatalf("unexpected cooperative close broadcast: %v", tx)

	case <-time.After(shortTimeout):
	}
}

// TestLinkFailureNotifiesLocalCloseRequest answers a local closer after link
// failure.
func TestLinkFailureNotifiesLocalCloseRequest(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	var (
		alicePeer  = harness.peer
		bobChan    = harness.channel
		mockSwitch = harness.mockSwitch
	)
	chanPoint := bobChan.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
	mockSwitch.links = append(
		mockSwitch.links, newMockUpdateHandler(chanID),
	)
	closeReq := newTestCloseRequest(&chanPoint, 1)
	closeReq.CloseType = contractcourt.CloseRegular
	closeReq.TargetFeePerKw = 12500
	alicePeer.localCloseChanReqs <- closeReq
	select {
	case out := <-alicePeer.outgoingQueue:
		_, ok := out.msg.(*lnwire.Shutdown)
		require.True(t, ok, "expected Shutdown, got %T", out.msg)

	case <-time.After(timeout):
		t.Fatal("peer did not send Shutdown")
	}
	alicePeer.linkFailures.ChanIn() <- linkFailureReport{
		chanPoint: chanPoint,
		linkErr: htlcswitch.LinkFailureError{
			FailureAction: htlcswitch.LinkFailureForceNone,
		},
	}
	select {
	case out := <-alicePeer.outgoingQueue:
		_, ok := out.msg.(*lnwire.Error)
		require.True(t, ok, "expected Error, got %T", out.msg)
		out.errChan <- nil

	case <-time.After(timeout):
		t.Fatal("peer did not report the link failure")
	}
	select {
	case err := <-closeReq.ErrChan(t.Context()):
		require.ErrorIs(t, err, ErrCoopCloseAbortedByLinkFailure)

	case <-time.After(timeout):
		t.Fatal("close request was not notified of the link failure")
	}
	select {
	case tx := <-harness.publishTx:
		t.Fatalf("unexpected cooperative close broadcast: %v", tx)

	case <-time.After(shortTimeout):
	}
	mockSwitch.links = nil
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: lnwire.NewShutdown(
			chanID, genScript(t, p2wshAddress),
		),
	}

	select {
	case out := <-alicePeer.outgoingQueue:
		t.Fatalf("stale closer answered Shutdown: %T", out.msg)

	case <-time.After(shortTimeout):
	}
	_, channelFound := alicePeer.activeChannels.Load(chanID)
	require.False(t, channelFound)

	_, closerFound := alicePeer.activeChanCloses.Load(chanID)
	require.False(t, closerFound)
}

// TestRetireChanCloserReleasesRbfResources releases the machine and router
// endpoint.
func TestRetireChanCloserReleasesRbfResources(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	var (
		alicePeer = harness.peer
		bobChan   = harness.channel
	)

	chanPoint := bobChan.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
	useTestCloseRouter(t, alicePeer)
	rbfCloser := initTestRbfCloser(t, alicePeer, bobChan)
	require.True(t, rbfCloser.IsRunning())
	alicePeer.activeChanCloses.Store(chanID, makeRbfCloser(rbfCloser))

	alicePeer.deleteActiveChanCloser(chanID, chanPoint)
	_, found := alicePeer.activeChanCloses.Load(chanID)
	require.False(t, found)
	closeMsg := msgmux.PeerMsg{
		PeerPub: *alicePeer.IdentityKey(),
		Message: lnwire.NewShutdown(chanID, genScript(t, p2wshAddress)),
	}
	err = wait.Predicate(func() bool {
		return errors.Is(
			routeMsg(t, alicePeer, closeMsg),
			msgmux.ErrUnableToRouteMsg,
		)
	}, timeout)
	require.NoError(t, err)
	err = wait.NoError(func() error {
		if rbfCloser.IsRunning() {
			return fmt.Errorf("rbf closer still running")
		}

		return nil
	}, timeout)
	require.NoError(t, err)
}

// TestRbfCloserWithoutLink verifies that a dirty channel without a link does
// not create a closer that cannot receive a flush event. A clean channel can
// still initialize a closer for restart.
func TestRbfCloserWithoutLink(t *testing.T) {
	markDirty := func(a, b *chanstate.OpenChannel) {
		channels := []*chanstate.OpenChannel{a, b}
		for _, c := range channels {
			htlc := chanstate.HTLC{
				Amt:           1_000_000,
				RefundTimeout: 1000,
				OutputIndex:   2,
			}
			local := &c.LocalCommitment
			local.Htlcs = []chanstate.HTLC{htlc}
			remote := &c.RemoteCommitment
			remote.Htlcs = []chanstate.HTLC{htlc}
		}
	}

	for _, dirty := range []bool{false, true} {
		t.Run(fmt.Sprintf("dirty=%v", dirty), func(t *testing.T) {
			update := noUpdate
			if dirty {
				update = markDirty
			}

			harness, err := createTestPeerWithChannel(t, update)
			require.NoError(t, err)
			p := harness.peer
			channel := harness.channel
			chanID := lnwire.NewChanIDFromOutPoint(
				channel.ChannelPoint(),
			)
			require.Empty(t, harness.mockSwitch.links)
			require.Equal(t, !dirty, channel.IsChannelClean())
			useTestCloseRouter(t, p)

			closer, err := p.initRbfChanCloser(channel)
			if dirty {
				require.ErrorContains(
					t, err, "dirty channel without a link",
				)
				require.Nil(t, closer)
				_, found := p.activeChanCloses.Load(chanID)
				require.False(t, found)
				err = routeMsg(t, p, msgmux.PeerMsg{
					PeerPub: *p.IdentityKey(),
					Message: lnwire.NewShutdown(
						chanID,
						genScript(t, p2wshAddress),
					),
				})
				require.ErrorIs(
					t, err, msgmux.ErrUnableToRouteMsg,
				)

				return
			}

			require.NoError(t, err)
			require.NotNil(t, closer)
			require.True(t, closer.IsRunning())
			_, found := p.activeChanCloses.Load(chanID)
			require.True(t, found)
			p.deleteActiveChanCloser(chanID, channel.ChannelPoint())
		})
	}
}

// initTestRbfCloser constructs the production RBF closer with negotiated
// features.
func initTestRbfCloser(t *testing.T, p *Brontide,
	channel *lnwallet.LightningChannel) *chancloser.RbfChanCloser {

	rbfBits := lnwire.NewRawFeatureVector(lnwire.RbfCoopCloseOptional)
	p.cfg.Features = lnwire.NewFeatureVector(rbfBits, lnwire.Features)
	p.remoteFeatures = lnwire.NewFeatureVector(rbfBits, lnwire.Features)
	chanID := lnwire.NewChanIDFromOutPoint(channel.ChannelPoint())
	require.True(t, p.rbfCoopCloseAllowed(chanID, channel.ChanType()))

	closer, err := p.initRbfChanCloser(channel)
	require.NoError(t, err)
	require.NotNil(t, closer)

	return closer
}

// routeMsg routes a message through the peer endpoint registry.
func routeMsg(t *testing.T, p *Brontide, msg msgmux.PeerMsg) error {
	t.Helper()

	var err error
	p.msgRouter.WhenSome(func(r msgmux.Router) {
		err = r.RouteMsg(msg)
	})

	return err
}

// TestDisconnectAnswersCloseCallers answers callers before peer shutdown.
func TestDisconnectAnswersCloseCallers(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	var (
		alicePeer  = harness.peer
		bobChan    = harness.channel
		mockSwitch = harness.mockSwitch
	)

	chanPoint := bobChan.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
	mockSwitch.links = append(
		mockSwitch.links, newMockUpdateHandler(chanID),
	)
	closeReq := newTestCloseRequest(&chanPoint, 1)
	closeReq.CloseType = contractcourt.CloseRegular
	closeReq.TargetFeePerKw = 12500
	alicePeer.localCloseChanReqs <- closeReq

	select {
	case out := <-alicePeer.outgoingQueue:
		_, ok := out.msg.(*lnwire.Shutdown)
		require.True(t, ok, "expected Shutdown, got %T", out.msg)

	case <-time.After(timeout):
		t.Fatal("peer did not send Shutdown")
	}

	alicePeer.Disconnect(errors.New("test disconnect"))

	select {
	case err := <-closeReq.ErrChan(t.Context()):
		require.ErrorIs(t, err, lnpeer.ErrPeerExiting)

	case <-time.After(timeout):
		t.Fatal("disconnect left the close caller waiting")
	}
	_, closerFound := alicePeer.activeChanCloses.Load(chanID)
	require.False(t, closerFound)
}

// TestDisconnectReleasesRbfCloserResources stops and detaches an RBF closer.
func TestDisconnectReleasesRbfCloserResources(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	alicePeer := harness.peer
	chanPoint := harness.channel.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)

	useTestCloseRouter(t, alicePeer)

	rbfCloser := initTestRbfCloser(t, alicePeer, harness.channel)
	alicePeer.activeChanCloses.Store(chanID, makeRbfCloser(rbfCloser))
	require.True(t, rbfCloser.IsRunning())

	closeMsg := msgmux.PeerMsg{
		PeerPub: *alicePeer.IdentityKey(),
		Message: lnwire.NewShutdown(chanID, genScript(t, p2wshAddress)),
	}

	alicePeer.Disconnect(errors.New("test disconnect"))
	err = wait.Predicate(func() bool {
		return errors.Is(
			routeMsg(t, alicePeer, closeMsg),
			msgmux.ErrUnableToRouteMsg,
		)
	}, timeout)
	require.NoError(t, err)

	err = wait.Predicate(func() bool {
		return !rbfCloser.IsRunning()
	}, timeout)
	require.NoError(t, err)
}

// TestPeerChannelClosureAcceptFeeInitiator tests the shutdown initiator's
// behavior if we can agree on the fee immediately.
func TestPeerChannelClosureAcceptFeeInitiator(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err, "unable to create test channels")

	var (
		bobChan         = harness.channel
		alicePeer       = harness.peer
		mockSwitch      = harness.mockSwitch
		broadcastTxChan = harness.publishTx
		notifier        = harness.notifier
	)

	chanPoint := bobChan.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
	mockLink := newMockUpdateHandler(chanID)
	mockSwitch.links = append(mockSwitch.links, mockLink)

	dummyDeliveryScript := genScript(t, p2wshAddress)

	// We make Alice send a shutdown request.
	updateChan := make(chan interface{}, 1)
	closeCommand := &htlcswitch.ChanClose{
		CloseType:      contractcourt.CloseRegular,
		ChanPoint:      &chanPoint,
		Updates:        updateChan,
		TargetFeePerKw: 12500,
		Err:            actor.NewPromise[error](),
	}
	alicePeer.localCloseChanReqs <- closeCommand

	// We can now pull a Shutdown message off of Alice's outgoingQueue.
	var msg lnwire.Message
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive shutdown request")
	}

	shutdownMsg, ok := msg.(*lnwire.Shutdown)
	if !ok {
		t.Fatalf("expected Shutdown message, got %T", msg)
	}

	aliceDeliveryScript := shutdownMsg.Address
	require.NotEqualValues(t, aliceDeliveryScript, dummyDeliveryScript)

	// Bob will respond with his own Shutdown message.
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: lnwire.NewShutdown(chanID,
			dummyDeliveryScript),
	}

	// Alice will reply with a ClosingSigned here.
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive closing signed message")
	}
	closingSignedMsg, ok := msg.(*lnwire.ClosingSigned)
	if !ok {
		t.Fatalf("expected to receive closing signed message, got %T",
			msg)
	}

	// Bob should reply with the exact same fee in his next ClosingSigned
	// message.
	bobFee := closingSignedMsg.FeeSatoshis
	bobSig, _, _, err := bobChan.CreateCloseProposal(
		bobFee, dummyDeliveryScript, aliceDeliveryScript,
	)
	require.NoError(t, err, "unable to create close proposal")
	parsedSig, err := lnwire.NewSigFromSignature(bobSig)
	require.NoError(t, err, "unable to parse signature")

	closingSigned := lnwire.NewClosingSigned(shutdownMsg.ChannelID,
		bobFee, parsedSig)
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: closingSigned,
	}

	// Alice should accept Bob's fee, broadcast the cooperative close tx,
	// and send a ClosingSigned message back to Bob.

	// Alice should now broadcast the closing transaction.
	select {
	case <-broadcastTxChan:
	case <-time.After(timeout):
		t.Fatalf("closing tx not broadcast")
	}

	// Alice should respond with the ClosingSigned they both agreed upon.
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive closing signed message")
	}

	closingSignedMsg, ok = msg.(*lnwire.ClosingSigned)
	if !ok {
		t.Fatalf("expected ClosingSigned message, got %T", msg)
	}

	if closingSignedMsg.FeeSatoshis != bobFee {
		t.Fatalf("expected ClosingSigned fee to be %v, instead got %v",
			bobFee, closingSignedMsg.FeeSatoshis)
	}

	// Alice should be waiting on a single confirmation for the coop
	// close tx.
	notifier.ConfChan <- &chainntnfs.TxConfirmation{}
}

// TestPeerChannelClosureFeeNegotiationsResponder tests the shutdown
// responder's behavior in the case where we must do several rounds of fee
// negotiation before we agree on a fee.
func TestPeerChannelClosureFeeNegotiationsResponder(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err, "unable to create test channels")

	var (
		bobChan         = harness.channel
		alicePeer       = harness.peer
		mockSwitch      = harness.mockSwitch
		broadcastTxChan = harness.publishTx
		notifier        = harness.notifier
	)

	chanPoint := bobChan.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)

	mockLink := newMockUpdateHandler(chanID)
	mockSwitch.links = append(mockSwitch.links, mockLink)

	// Bob sends a shutdown request to Alice. She will now be the responding
	// node in this shutdown procedure. We first expect Alice to answer this
	// Shutdown request with a Shutdown message.
	dummyDeliveryScript := genScript(t, p2wshAddress)
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: lnwire.NewShutdown(chanID,
			dummyDeliveryScript),
	}

	var msg lnwire.Message
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive shutdown message")
	}

	shutdownMsg, ok := msg.(*lnwire.Shutdown)
	if !ok {
		t.Fatalf("expected Shutdown message, got %T", msg)
	}

	aliceDeliveryScript := shutdownMsg.Address
	require.NotEqualValues(t, aliceDeliveryScript, dummyDeliveryScript)

	// As Alice is the channel initiator, she will send her ClosingSigned
	// message.
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive closing signed message")
	}

	aliceClosingSigned, ok := msg.(*lnwire.ClosingSigned)
	if !ok {
		t.Fatalf("expected ClosingSigned message, got %T", msg)
	}

	// Bob doesn't agree with the fee and will send one back that's 2.5x.
	preferredRespFee := aliceClosingSigned.FeeSatoshis
	increasedFee := btcutil.Amount(float64(preferredRespFee) * 2.5)
	bobSig, _, _, err := bobChan.CreateCloseProposal(
		increasedFee, dummyDeliveryScript, aliceDeliveryScript,
	)
	require.NoError(t, err, "error creating close proposal")

	parsedSig, err := lnwire.NewSigFromSignature(bobSig)
	require.NoError(t, err, "error parsing signature")
	closingSigned := lnwire.NewClosingSigned(
		chanID, increasedFee, parsedSig,
	)
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: closingSigned,
	}

	// Alice will now see the new fee we propose, but with current
	// settings it won't accept it immediately as it differs too much by
	// its ideal fee. We should get a new proposal back, which should have
	// the average fee rate proposed.
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive closing signed message")
	}

	aliceClosingSigned, ok = msg.(*lnwire.ClosingSigned)
	if !ok {
		t.Fatalf("expected ClosingSigned message, got %T", msg)
	}

	// The fee sent by Alice should be less than the fee Bob just sent as
	// Alice should attempt to compromise.
	aliceFee := aliceClosingSigned.FeeSatoshis
	if aliceFee > increasedFee {
		t.Fatalf("new fee should be less than our fee: new=%v, "+
			"prior=%v", aliceFee, increasedFee)
	}
	lastFeeResponder := aliceFee

	// We try negotiating a 2.1x fee, which should also be rejected.
	increasedFee = btcutil.Amount(float64(preferredRespFee) * 2.1)
	bobSig, _, _, err = bobChan.CreateCloseProposal(
		increasedFee, dummyDeliveryScript, aliceDeliveryScript,
	)
	require.NoError(t, err, "error creating close proposal")

	parsedSig, err = lnwire.NewSigFromSignature(bobSig)
	require.NoError(t, err, "error parsing signature")
	closingSigned = lnwire.NewClosingSigned(chanID, increasedFee, parsedSig)
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: closingSigned,
	}

	// Bob's latest proposal still won't be accepted and Alice should send
	// over a new ClosingSigned message. It should be the average of what
	// Bob and Alice each proposed last time.
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive closing signed message")
	}

	aliceClosingSigned, ok = msg.(*lnwire.ClosingSigned)
	if !ok {
		t.Fatalf("expected ClosingSigned message, got %T", msg)
	}

	// Alice should inch towards Bob's fee, in order to compromise.
	// Additionally, this fee should be less than the fee Bob sent before.
	aliceFee = aliceClosingSigned.FeeSatoshis
	if aliceFee < lastFeeResponder {
		t.Fatalf("new fee should be greater than prior: new=%v, "+
			"prior=%v", aliceFee, lastFeeResponder)
	}
	if aliceFee > increasedFee {
		t.Fatalf("new fee should be less than Bob's fee: new=%v, "+
			"prior=%v", aliceFee, increasedFee)
	}

	// Finally, Bob will accept the fee by echoing back the same fee that
	// Alice just sent over.
	bobSig, _, _, err = bobChan.CreateCloseProposal(
		aliceFee, dummyDeliveryScript, aliceDeliveryScript,
	)
	require.NoError(t, err, "error creating close proposal")

	parsedSig, err = lnwire.NewSigFromSignature(bobSig)
	require.NoError(t, err, "error parsing signature")
	closingSigned = lnwire.NewClosingSigned(chanID, aliceFee, parsedSig)
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: closingSigned,
	}

	// Alice will now see that Bob agreed on the fee, and broadcast the coop
	// close transaction.
	select {
	case <-broadcastTxChan:
	case <-time.After(timeout):
		t.Fatalf("closing tx not broadcast")
	}

	// Alice should respond with the ClosingSigned they both agreed upon.
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive closing signed message")
	}
	if _, ok := msg.(*lnwire.ClosingSigned); !ok {
		t.Fatalf("expected to receive closing signed message, "+
			"got %T", msg)
	}

	// Alice should be waiting on a single confirmation for the coop
	// close tx.
	notifier.ConfChan <- &chainntnfs.TxConfirmation{}
}

// TestPeerChannelClosureFeeNegotiationsInitiator tests the shutdown
// initiator's behavior in the case where we must do several rounds of fee
// negotiation before we agree on a fee.
func TestPeerChannelClosureFeeNegotiationsInitiator(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err, "unable to create test channels")

	var (
		alicePeer       = harness.peer
		bobChan         = harness.channel
		mockSwitch      = harness.mockSwitch
		broadcastTxChan = harness.publishTx
		notifier        = harness.notifier
	)

	chanPoint := bobChan.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
	mockLink := newMockUpdateHandler(chanID)
	mockSwitch.links = append(mockSwitch.links, mockLink)

	// We make the initiator send a shutdown request.
	updateChan := make(chan interface{}, 1)
	closeCommand := &htlcswitch.ChanClose{
		CloseType:      contractcourt.CloseRegular,
		ChanPoint:      &chanPoint,
		Updates:        updateChan,
		TargetFeePerKw: 12500,
		Err:            actor.NewPromise[error](),
	}

	alicePeer.localCloseChanReqs <- closeCommand

	// Alice should now send a Shutdown request to Bob.
	var msg lnwire.Message
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive shutdown request")
	}

	shutdownMsg, ok := msg.(*lnwire.Shutdown)
	if !ok {
		t.Fatalf("expected Shutdown message, got %T", msg)
	}

	aliceDeliveryScript := shutdownMsg.Address

	// Bob will answer the Shutdown message with his own Shutdown.
	dummyDeliveryScript := genScript(t, p2wshAddress)
	respShutdown := lnwire.NewShutdown(chanID, dummyDeliveryScript)
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: respShutdown,
	}

	// Alice should now respond with a ClosingSigned message with her ideal
	// fee rate.
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive closing signed")
	}
	closingSignedMsg, ok := msg.(*lnwire.ClosingSigned)
	if !ok {
		t.Fatalf("expected ClosingSigned message, got %T", msg)
	}

	idealFeeRate := closingSignedMsg.FeeSatoshis
	lastReceivedFee := idealFeeRate

	increasedFee := btcutil.Amount(float64(idealFeeRate) * 2.1)
	lastSentFee := increasedFee

	bobSig, _, _, err := bobChan.CreateCloseProposal(
		increasedFee, dummyDeliveryScript, aliceDeliveryScript,
	)
	require.NoError(t, err, "error creating close proposal")

	parsedSig, err := lnwire.NewSigFromSignature(bobSig)
	require.NoError(t, err, "unable to parse signature")

	closingSigned := lnwire.NewClosingSigned(
		chanID, increasedFee, parsedSig,
	)
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: closingSigned,
	}

	// It still won't be accepted, and we should get a new proposal, the
	// average of what we proposed, and what they proposed last time.
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive closing signed")
	}
	closingSignedMsg, ok = msg.(*lnwire.ClosingSigned)
	if !ok {
		t.Fatalf("expected ClosingSigned message, got %T", msg)
	}

	aliceFee := closingSignedMsg.FeeSatoshis
	if aliceFee < lastReceivedFee {
		t.Fatalf("new fee should be greater than prior: new=%v, old=%v",
			aliceFee, lastReceivedFee)
	}
	if aliceFee > lastSentFee {
		t.Fatalf("new fee should be less than our fee: new=%v, old=%v",
			aliceFee, lastSentFee)
	}

	lastReceivedFee = aliceFee

	// We'll try negotiating a 1.5x fee, which should also be rejected.
	increasedFee = btcutil.Amount(float64(idealFeeRate) * 1.5)
	lastSentFee = increasedFee

	bobSig, _, _, err = bobChan.CreateCloseProposal(
		increasedFee, dummyDeliveryScript, aliceDeliveryScript,
	)
	require.NoError(t, err, "error creating close proposal")

	parsedSig, err = lnwire.NewSigFromSignature(bobSig)
	require.NoError(t, err, "error parsing signature")

	closingSigned = lnwire.NewClosingSigned(chanID, increasedFee, parsedSig)
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: closingSigned,
	}

	// Alice won't accept Bob's new proposal, and Bob should receive a new
	// proposal which is the average of what Bob proposed and Alice proposed
	// last time.
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive closing signed")
	}
	closingSignedMsg, ok = msg.(*lnwire.ClosingSigned)
	if !ok {
		t.Fatalf("expected ClosingSigned message, got %T", msg)
	}

	aliceFee = closingSignedMsg.FeeSatoshis
	if aliceFee < lastReceivedFee {
		t.Fatalf("new fee should be greater than prior: new=%v, old=%v",
			aliceFee, lastReceivedFee)
	}
	if aliceFee > lastSentFee {
		t.Fatalf("new fee should be less than Bob's fee: new=%v, "+
			"old=%v", aliceFee, lastSentFee)
	}

	// Bob will now accept their fee by sending back a ClosingSigned message
	// with an identical fee.
	bobSig, _, _, err = bobChan.CreateCloseProposal(
		aliceFee, dummyDeliveryScript, aliceDeliveryScript,
	)
	require.NoError(t, err, "error creating close proposal")

	parsedSig, err = lnwire.NewSigFromSignature(bobSig)
	require.NoError(t, err, "error parsing signature")
	closingSigned = lnwire.NewClosingSigned(chanID, aliceFee, parsedSig)
	alicePeer.chanCloseMsgs <- &closeMsg{
		cid: chanID,
		msg: closingSigned,
	}

	// Wait for closing tx to be broadcasted.
	select {
	case <-broadcastTxChan:
	case <-time.After(timeout):
		t.Fatalf("closing tx not broadcast")
	}

	// Alice should respond with the ClosingSigned they both agreed upon.
	select {
	case outMsg := <-alicePeer.outgoingQueue:
		msg = outMsg.msg
	case <-time.After(timeout):
		t.Fatalf("did not receive closing signed message")
	}
	if _, ok := msg.(*lnwire.ClosingSigned); !ok {
		t.Fatalf("expected to receive closing signed message, got %T",
			msg)
	}

	// Alice should be waiting on a single confirmation for the coop
	// close tx.
	notifier.ConfChan <- &chainntnfs.TxConfirmation{}
}

// TestChooseDeliveryScript tests that chooseDeliveryScript correctly errors
// when upfront and user set scripts that do not match are provided, allows
// matching values and returns appropriate values in the case where one or none
// are set.
func TestChooseDeliveryScript(t *testing.T) {
	// generate non-zero scripts for testing.
	script1 := genScript(t, p2SHAddress)
	script2 := genScript(t, p2wshAddress)

	// errMismatch is returned when the upfront and user shutdown
	// scripts disagree.
	errMismatch := chancloser.ErrUpfrontShutdownScriptMismatch

	tests := []struct {
		name           string
		userScript     lnwire.DeliveryAddress
		shutdownScript lnwire.DeliveryAddress
		expectedScript lnwire.DeliveryAddress
		newAddr        func() ([]byte, error)
		expectedError  error
	}{
		{
			name:           "Both set and equal",
			userScript:     script1,
			shutdownScript: script1,
			expectedScript: script1,
			expectedError:  nil,
		},
		{
			name:           "Both set and not equal",
			userScript:     script1,
			shutdownScript: script2,
			expectedScript: nil,
			expectedError:  errMismatch,
		},
		{
			name:           "Only upfront script",
			userScript:     nil,
			shutdownScript: script1,
			expectedScript: script1,
			expectedError:  nil,
		},
		{
			name:           "Only user script",
			userScript:     script2,
			shutdownScript: nil,
			expectedScript: script2,
			expectedError:  nil,
		},
		{
			name:           "no script generate new one",
			userScript:     nil,
			shutdownScript: nil,
			expectedScript: script2,
			newAddr: func() ([]byte, error) {
				return script2, nil
			},
			expectedError: nil,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			script, err := chooseDeliveryScript(
				test.shutdownScript, test.userScript,
				test.newAddr,
			)
			if !errors.Is(err, test.expectedError) {
				t.Fatalf("Expected: %v, got: %v",
					test.expectedError, err)
			}

			if !bytes.Equal(script, test.expectedScript) {
				t.Fatalf("Expected: %x, got: %x",
					test.expectedScript, script)
			}
		})
	}
}

// TestCustomShutdownScript tests that the delivery script of a shutdown
// message can be set to a specified address. It checks that setting a close
// script fails for channels which have an upfront shutdown script already set.
func TestCustomShutdownScript(t *testing.T) {
	script := genScript(t, p2SHAddress)

	// errMismatch is returned when the upfront and user shutdown
	// scripts disagree.
	errMismatch := chancloser.ErrUpfrontShutdownScriptMismatch

	// setShutdown is a function which sets the upfront shutdown address for
	setShutdown := func(a, b *chanstate.OpenChannel) {
		a.LocalShutdownScript = script
		b.RemoteShutdownScript = script
	}

	tests := []struct {
		name string

		// update is a function used to set values on the channel set up
		// for the test. It is used to set values for upfront shutdown
		// addresses.
		update func(a, b *chanstate.OpenChannel)

		// userCloseScript is the address specified by the user.
		userCloseScript lnwire.DeliveryAddress

		// expectedScript is the address we expect to be set on the
		// shutdown message.
		expectedScript lnwire.DeliveryAddress

		// expectedError is the error we expect, if any.
		expectedError error
	}{
		{
			name:            "User set script",
			update:          noUpdate,
			userCloseScript: script,
			expectedScript:  script,
		},
		{
			name:   "No user set script",
			update: noUpdate,
		},
		{
			name:           "Shutdown set, no user script",
			update:         setShutdown,
			expectedScript: script,
		},
		{
			name:            "Shutdown set, user script matches",
			update:          setShutdown,
			userCloseScript: script,
			expectedScript:  script,
		},
		{
			name:            "Shutdown set, user script different",
			update:          setShutdown,
			userCloseScript: []byte("different addr"),
			expectedError:   errMismatch,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Open a channel.
			harness, err := createTestPeerWithChannel(
				t, test.update,
			)
			if err != nil {
				t.Fatalf("unable to create test channels: %v",
					err)
			}

			var (
				alicePeer  = harness.peer
				bobChan    = harness.channel
				mockSwitch = harness.mockSwitch
			)

			chanPoint := bobChan.ChannelPoint()
			chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
			mockLink := newMockUpdateHandler(chanID)
			mockSwitch.links = append(mockSwitch.links, mockLink)

			// Request initiator to cooperatively close the channel,
			// with a specified delivery address.
			updateChan := make(chan interface{}, 1)
			closeCommand := htlcswitch.ChanClose{
				CloseType:      contractcourt.CloseRegular,
				ChanPoint:      &chanPoint,
				Updates:        updateChan,
				TargetFeePerKw: 12500,
				DeliveryScript: test.userCloseScript,
				Err:            actor.NewPromise[error](),
			}

			// Send the close command for the correct channel and
			// check that a shutdown message is sent.
			alicePeer.localCloseChanReqs <- &closeCommand

			// The request resolves at most once, so read through
			// the channel derived from its promise.
			closeErrChan := closeCommand.ErrChan(
				t.Context(),
			)

			var msg lnwire.Message
			select {
			case outMsg := <-alicePeer.outgoingQueue:
				msg = outMsg.msg
			case <-time.After(timeout):
				t.Fatalf("did not receive shutdown message")
			case err := <-closeErrChan:
				// Fail if we do not expect an error.
				if test.expectedError != nil {
					require.ErrorIs(
						t, err, test.expectedError,
					)
				}

				// Terminate the test early if have received an
				// error, no further action is expected.
				return
			}

			// Check that we have received a shutdown message.
			shutdownMsg, ok := msg.(*lnwire.Shutdown)
			if !ok {
				t.Fatalf("expected shutdown message, got %T",
					msg)
			}

			// If the test has not specified an expected address,
			// do not check whether the shutdown address matches.
			// This covers the case where we expect shutdown to a
			// random address and cannot match it.
			if len(test.expectedScript) == 0 {
				return
			}

			// Check that the Shutdown message includes the
			// expected delivery script.
			if !bytes.Equal(test.expectedScript,
				shutdownMsg.Address) {

				t.Fatalf("expected delivery script: %x, "+
					"got: %x", test.expectedScript,
					shutdownMsg.Address)
			}
		})
	}
}

// TestStaticRemoteDowngrade tests that we downgrade our static remote feature
// bit to optional if we have legacy channels with a peer. This ensures that
// we can stay connected to peers that don't support the feature bit that we
// have channels with.
func TestStaticRemoteDowngrade(t *testing.T) {
	t.Parallel()

	var (
		// We set the same legacy feature bits for all tests, since
		// these are not relevant to our test scenario
		rawLegacy = lnwire.NewRawFeatureVector(
			lnwire.UpfrontShutdownScriptOptional,
		)
		legacy = lnwire.NewFeatureVector(rawLegacy, nil)

		legacyCombinedOptional = lnwire.NewRawFeatureVector(
			lnwire.UpfrontShutdownScriptOptional,
			lnwire.StaticRemoteKeyOptional,
		)

		rawFeatureOptional = lnwire.NewRawFeatureVector(
			lnwire.StaticRemoteKeyOptional,
		)

		featureOptional = lnwire.NewFeatureVector(
			rawFeatureOptional, nil,
		)

		rawFeatureRequired = lnwire.NewRawFeatureVector(
			lnwire.StaticRemoteKeyRequired,
		)

		featureRequired = lnwire.NewFeatureVector(
			rawFeatureRequired, nil,
		)
	)

	tests := []struct {
		name         string
		legacy       bool
		features     *lnwire.FeatureVector
		expectedInit *lnwire.Init
	}{
		{
			name:     "no legacy channel, static optional",
			legacy:   false,
			features: featureOptional,
			expectedInit: &lnwire.Init{
				GlobalFeatures: rawLegacy,
				Features:       rawFeatureOptional,
			},
		},
		{
			name:     "legacy channel, static optional",
			legacy:   true,
			features: featureOptional,
			expectedInit: &lnwire.Init{
				GlobalFeatures: rawLegacy,
				Features:       rawFeatureOptional,
			},
		},
		{
			name:     "no legacy channel, static required",
			legacy:   false,
			features: featureRequired,
			expectedInit: &lnwire.Init{
				GlobalFeatures: rawLegacy,
				Features:       rawFeatureRequired,
			},
		},

		// In this case we need to flip our required bit to optional,
		// this should also propagate to the legacy set of feature bits
		// so we have proper consistency: a bit isn't set to optional
		// in one field and required in the other.
		{
			name:     "legacy channel, static required",
			legacy:   true,
			features: featureRequired,
			expectedInit: &lnwire.Init{
				GlobalFeatures: legacyCombinedOptional,
				Features:       rawFeatureOptional,
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			params := createTestPeer(t)

			var (
				p         = params.peer
				mockConn  = params.mockConn
				writePool = p.cfg.WritePool
			)
			// Set feature bits.
			p.cfg.LegacyFeatures = legacy
			p.cfg.Features = test.features

			var b bytes.Buffer
			_, err := lnwire.WriteMessage(&b, test.expectedInit, 0)
			require.NoError(t, err)

			// Send our init message, assert that we write our
			// expected message and shutdown our write pool.
			require.NoError(t, p.sendInitMsg(test.legacy))
			mockConn.assertWrite(b.Bytes())
			require.NoError(t, writePool.Stop())
		})
	}
}

// genScript creates a script paying out to the address provided, which must
// be a valid address.
func genScript(t *testing.T, addr string) lnwire.DeliveryAddress {
	// Generate an address which can be used for testing.
	deliveryAddr, err := address.DecodeAddress(
		addr, &chaincfg.TestNet3Params,
	)
	require.NoError(t, err, "invalid delivery address")

	script, err := txscript.PayToAddrScript(deliveryAddr)
	require.NoError(t, err, "cannot create script")

	return script
}

// TestPeerCustomMessage tests custom message exchange between peers.
func TestPeerCustomMessage(t *testing.T) {
	t.Parallel()

	params := createTestPeer(t)

	var (
		mockConn           = params.mockConn
		alicePeer          = params.peer
		receivedCustomChan = params.customChan
		remoteKey          = alicePeer.PubKey()
	)

	// Start peer.
	startPeerDone := startPeer(t, mockConn, alicePeer)
	_, err := fn.RecvOrTimeout(startPeerDone, 2*timeout)
	require.NoError(t, err)

	// Send a custom message.
	customMsg, err := lnwire.NewCustom(
		lnwire.MessageType(40000), []byte{1, 2, 3},
	)
	require.NoError(t, err)

	require.NoError(t, alicePeer.SendMessageLazy(false, customMsg))

	// Verify that it is passed down to the noise layer correctly.
	writtenMsg := <-mockConn.writtenMessages
	require.Equal(t, []byte{0x9c, 0x40, 0x1, 0x2, 0x3}, writtenMsg)

	// Receive a custom message.
	receivedCustomMsg, err := lnwire.NewCustom(
		lnwire.MessageType(40001), []byte{4, 5, 6},
	)
	require.NoError(t, err)

	receivedData := []byte{0x9c, 0x41, 0x4, 0x5, 0x6}
	mockConn.readMessages <- receivedData

	// Verify that it is propagated up to the custom message handler.
	receivedCustom := <-receivedCustomChan
	require.Equal(t, remoteKey, receivedCustom.peer)
	require.Equal(t, receivedCustomMsg, &receivedCustom.msg)
}

// TestPeerIgnoresPingWithoutPongReply ensures we keep the connection alive for
// pings using the BOLT 1 no-reply sentinel range.
func TestPeerIgnoresPingWithoutPongReply(t *testing.T) {
	t.Parallel()

	// Arrange: Start a peer using the mock connection so we can
	// inject incoming pings and observe any outgoing responses.
	params := createTestPeer(t)

	var (
		mockConn  = params.mockConn
		alicePeer = params.peer
	)

	startPeerDone := startPeer(t, mockConn, alicePeer)
	_, err := fn.RecvOrTimeout(startPeerDone, 2*timeout)
	require.NoError(t, err)

	// writePing serializes each boundary request and injects it through the
	// normal reader path so the assertions cover decoding and dispatch.
	writePing := func(msg *lnwire.Ping) {
		t.Helper()

		var b bytes.Buffer
		_, err := lnwire.WriteMessage(&b, msg, 0)
		require.NoError(t, err)

		select {
		case mockConn.readMessages <- b.Bytes():
		case <-time.After(timeout):
			t.Fatal("timeout sending ping to peer")
		}
	}

	// Act: Send the largest Ping BOLT 1 still requires us to answer,
	// then read its response before exercising the adjacent no-reply value.
	writePing(&lnwire.Ping{NumPongBytes: lnwire.MaxPongBytes})
	rawMsg, err := fn.RecvOrTimeout(mockConn.writtenMessages, timeout)
	require.NoError(t, err)

	msg, err := lnwire.ReadMessage(bytes.NewReader(rawMsg), 0)
	require.NoError(t, err)

	// Assert: The inclusive boundary receives exactly the requested
	// bytes, proving the implementation does not suppress one value early.
	pong, ok := msg.(*lnwire.Pong)
	require.True(t, ok)
	require.Len(t, pong.PongBytes, int(lnwire.MaxPongBytes))

	// Act: Send the first BOLT 1 no-reply value and retain a
	// payload that shows when the read loop has processed it.
	ignoredPayload := []byte{1, 2, 3}
	writePing(&lnwire.Ping{
		NumPongBytes: lnwire.MaxPongBytes + 1,
		PaddingBytes: ignoredPayload,
	})

	// Assert: The peer records the latest ping payload for observability.
	require.Eventually(t, func() bool {
		return bytes.Equal(
			alicePeer.LastRemotePingPayload(), ignoredPayload,
		)
	}, timeout, 10*time.Millisecond)

	// Assert: No pong is sent for the no-reply sentinel range.
	select {
	case rawMsg := <-mockConn.writtenMessages:
		t.Fatalf("expected no pong reply, got %x", rawMsg)
	case <-time.After(100 * time.Millisecond):
	}

	// Act: Send a normal ping afterward to prove the peer
	// stayed connected and still handles standard ping/pong
	// traffic.
	writePing(&lnwire.Ping{NumPongBytes: 1})

	rawMsg, err = fn.RecvOrTimeout(mockConn.writtenMessages, timeout)
	require.NoError(t, err)

	msg, err = lnwire.ReadMessage(bytes.NewReader(rawMsg), 0)
	require.NoError(t, err)

	// Assert: The follow-up ping receives the requested pong reply.
	pong, ok = msg.(*lnwire.Pong)
	require.True(t, ok)
	require.Len(t, pong.PongBytes, 1)
}

// TestPeerPingLimitsProductionBoundaries verifies the exact burst and refill
// thresholds used by the production Ping flood policy.
func TestPeerPingLimitsProductionBoundaries(t *testing.T) {
	t.Parallel()

	// Arrange: Use a fresh production limiter and derive its one-token
	// interval from the configured rate. A synthetic timestamp and a
	// two-nanosecond epsilon make both sides of the boundary deterministic
	// despite rate's duration truncation.
	limiter := defaultPingLimiter()
	now := time.Now()
	refillTime := time.Duration(
		float64(time.Second) / float64(pingFloodRate),
	)
	const boundaryEpsilon = 2 * time.Nanosecond
	require.Equal(t, pingFloodRate, limiter.Limit())
	require.Equal(t, pingFloodBurst, limiter.Burst())

	// Act: Consume the entire production burst, probe one token past it,
	// then probe immediately before and exactly at the derived refill time.
	atBoundary := limiter.AllowN(now, pingFloodBurst)
	pastBoundary := limiter.AllowN(now, 1)
	beforeRefill := limiter.AllowN(
		now.Add(refillTime-boundaryEpsilon), 1,
	)
	atRefill := limiter.AllowN(now.Add(refillTime), 1)

	// Assert: The configured burst is inclusive, requests remain rejected
	// until the full refill interval passes, and exactly one token becomes
	// available at that boundary.
	require.True(t, atBoundary)
	require.False(t, pastBoundary)
	require.False(t, beforeRefill)
	require.True(t, atRefill)
}

// TestPeerPingLimitsAllowHonestCadence verifies that the inbound Ping flood
// limiter admits realistic keepalive cadences for long-lived connections.
func TestPeerPingLimitsAllowHonestCadence(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		cadence time.Duration
	}{
		{name: "lnd cadence", cadence: time.Minute},
		{name: "aggressive cadence", cadence: 10 * time.Second},
		{name: "five second cadence", cadence: 5 * time.Second},
		{name: "pathological cadence", cadence: 2 * time.Second},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Arrange: Construct the production Ping policy
			// separately so token history cannot cross test cases.
			limiter := defaultPingLimiter()
			start := time.Now()

			// Act: Advance a synthetic clock at the selected
			// cadence, avoiding scheduler and wall-clock noise.
			for i := range 5000 {
				elapsed := time.Duration(i) * test.cadence
				now := start.Add(elapsed)

				// Assert: The flood budget admits every Ping at
				// this cadence, keeping honest peers connected.
				require.True(
					t, limiter.AllowN(now, 1),
				)
			}
		})
	}
}

// TestPeerValidPingsReceivePongs verifies that every Ping admitted by the
// flood limiter receives the Pong response mandated by BOLT 1.
func TestPeerValidPingsReceivePongs(t *testing.T) {
	t.Parallel()

	// Arrange: Start a peer with the production flood policy and prepare to
	// retain one response for every token in its initial burst. Exercising
	// the full burst crosses the former reply-only limit while remaining
	// within the request limit that keeps the connection active.
	params := createTestPeer(t)
	peer := params.peer
	startDone := startPeer(t, params.mockConn, peer)
	_, err := fn.RecvOrTimeout(startDone, 2*timeout)
	require.NoError(t, err)
	responses := make([][]byte, 0, pingFloodBurst)

	// Act: Deliver exactly the admitted burst of valid Pings through the
	// normal read path. Drain one wire response after each request to avoid
	// mock backpressure while observing the protocol behavior.
	for i := range pingFloodBurst {
		var b bytes.Buffer
		ping := lnwire.NewPing(1)
		ping.PaddingBytes = []byte{byte(i)}
		_, err := lnwire.WriteMessage(&b, ping, 0)
		require.NoError(t, err)

		select {
		case params.mockConn.readMessages <- b.Bytes():
		case <-peer.cg.Done():
			t.Fatal("peer disconnected before Ping was delivered")
		}

		response, err := fn.RecvOrTimeout(
			params.mockConn.writtenMessages, timeout,
		)
		require.NoError(t, err)
		responses = append(responses, response)
	}

	// Assert: Every admitted request produced a one-byte Pong and the peer
	// remained connected at the flood boundary. The response count and wire
	// decoding prevent silent suppression from regressing.
	require.Len(t, responses, pingFloodBurst)
	for _, response := range responses {
		msg, err := lnwire.ReadMessage(bytes.NewReader(response), 0)
		require.NoError(t, err)

		pong, ok := msg.(*lnwire.Pong)
		require.True(t, ok)
		require.Len(t, pong.PongBytes, 1)
	}
	require.Zero(t, atomic.LoadInt32(&peer.disconnect))
}

// TestPeerPongReplyUsesPriorityQueue verifies that the read path classifies a
// generated Pong as high priority before the generic queue handler sees it.
func TestPeerPongReplyUsesPriorityQueue(t *testing.T) {
	t.Parallel()

	// Arrange: Isolate readHandler with a buffered outgoing boundary. This
	// preserves the response before queueHandler can consume it.
	// Empty remote features avoid unrelated gossip initialization. The mock
	// router rejects one message, letting the normal Ping switch handle it
	// without starting the generic router's independent event loop.
	params := createTestPeer(t)
	peer := params.peer
	peer.remoteFeatures = lnwire.EmptyFeatureVector()
	peer.outgoingQueue = make(chan outgoingMsg, 1)
	router := &mockMsgRouter{}
	router.On("RouteMsg", mock.Anything).Return(
		msgmux.ErrUnableToRouteMsg,
	).Once()
	peer.msgRouter = fn.Some[msgmux.Router](router)
	peer.globalMsgRouter = true

	const requestedPongBytes = 3
	var pingBytes bytes.Buffer
	_, err := lnwire.WriteMessage(
		&pingBytes, lnwire.NewPing(requestedPongBytes), 0,
	)
	require.NoError(t, err)

	peer.cg.WgAdd(1)
	go peer.readHandler()

	// Act: Deliver the valid Ping through wire decoding, then capture the
	// envelope created by queueMsg. Closing the mock input after capture
	// gives the focused reader a deterministic shutdown path.
	select {
	case params.mockConn.readMessages <- pingBytes.Bytes():
	case <-peer.cg.Done():
		t.Fatal("peer disconnected before Ping was delivered")
	}

	queuedMsg, err := fn.RecvOrTimeout(peer.outgoingQueue, timeout)
	require.NoError(t, err)
	close(params.mockConn.readMessages)
	peer.cg.WgWait()

	// Assert: Verify the requested Pong and queueMsg's priority marker. The
	// marker proves the response cannot enter the lazy-message class.
	require.True(t, queuedMsg.priority)
	pong, ok := queuedMsg.msg.(*lnwire.Pong)
	require.True(t, ok)
	require.Len(t, pong.PongBytes, requestedPongBytes)
	router.AssertExpectations(t)
}

// mockMsgRouter records message-router calls while letting a test choose
// whether a message would be consumed. Embedding mock.Mock keeps every
// interface interaction explicit and independently assertable.
type mockMsgRouter struct {
	mock.Mock
}

// RegisterEndpoint returns the result configured for one endpoint so tests
// can exercise router registration without adding a second fake.
func (m *mockMsgRouter) RegisterEndpoint(endpoint msgmux.Endpoint) error {
	args := m.Called(endpoint)

	return args.Error(0)
}

// UnregisterEndpoint returns the configured removal result for the supplied
// endpoint name.
func (m *mockMsgRouter) UnregisterEndpoint(name msgmux.EndpointName) error {
	args := m.Called(name)

	return args.Error(0)
}

// RouteMsg returns the configured routing result while recording the complete
// peer message that reached the generic routing boundary.
func (m *mockMsgRouter) RouteMsg(msg msgmux.PeerMsg) error {
	args := m.Called(msg)

	return args.Error(0)
}

// Start records the lifecycle context so any test that starts the mock router
// must declare that interaction explicitly.
func (m *mockMsgRouter) Start(ctx context.Context) {
	m.Called(ctx)
}

// Stop records shutdown so tests cannot accidentally rely on an unobserved
// router lifecycle transition.
func (m *mockMsgRouter) Stop() {
	m.Called()
}

// Compile-time verification keeps the focused mock synchronized with the
// production router interface used by Brontide.
var _ msgmux.Router = (*mockMsgRouter)(nil)

// TestPeerPingFloodDisconnects verifies one-token oversized Ping accounting
// precedes a generic router that would otherwise consume the message.
func TestPeerPingFloodDisconnects(t *testing.T) {
	t.Parallel()

	// Arrange: Give the peer exactly one non-refilling token and retain
	// errors through an active channel. The mock router consumes the first
	// oversized Ping, proving that only the second reaches flood teardown.
	params := createTestPeer(t)
	peer := params.peer
	peer.pingLimiter = rate.NewLimiter(0, 1)
	peer.remoteFeatures = lnwire.EmptyFeatureVector()
	peer.activeChannels.Store(
		lnwire.ChannelID{1}, &lnwallet.LightningChannel{},
	)

	router := &mockMsgRouter{}
	router.On("RouteMsg", mock.Anything).Return(nil).Once()
	peer.msgRouter = fn.Some[msgmux.Router](router)
	peer.globalMsgRouter = true

	// Arrange: Encode one BOLT 1 no-reply request, then register
	// the read loop with the control group for joinable teardown.
	var b bytes.Buffer
	_, err := lnwire.WriteMessage(&b, &lnwire.Ping{
		NumPongBytes: lnwire.MaxPongBytes + 1,
	}, 0)
	require.NoError(t, err)

	peer.cg.WgAdd(1)
	go peer.readHandler()

	// Act: Send two oversized Pings. The first spends the sole token and
	// reaches the router; the second finds no budget and disconnects before
	// routing.
	for range 2 {
		select {
		case params.mockConn.readMessages <- b.Bytes():
		case <-peer.cg.Done():
			t.Fatal("peer disconnected before both Pings arrived")
		}
	}

	_, err = fn.RecvOrTimeout(peer.cg.Done(), timeout)
	require.NoError(t, err)
	peer.cg.WgWait()

	// Assert: One oversized Ping reached routing before teardown blocked
	// the second from doing so, and the retained error matches the stable
	// sentinel without depending on its display text.
	require.EqualValues(t, 1, atomic.LoadInt32(&peer.disconnect))
	router.AssertExpectations(t)

	storedErrors := peer.ErrorBuffer().List()
	require.NotEmpty(t, storedErrors)
	storedErr, ok := storedErrors[0].(*TimestampedError)
	require.True(t, ok)
	require.ErrorIs(t, storedErr.Error, errPingFlood)
}

// TestPeerMaxPongBurstDisconnects verifies maximum-size replies retain the
// former outbound burst bound without silently suppressing an admitted Pong.
func TestPeerMaxPongBurstDisconnects(t *testing.T) {
	t.Parallel()

	// Arrange: Isolate the reader with a non-refilling production 200-token
	// burst so wall time cannot move the boundary. An active-channel marker
	// retains errors; the mock router rejects Pings into normal handling.
	params := createTestPeer(t)
	peer := params.peer
	peer.pingLimiter = rate.NewLimiter(0, pingFloodBurst)
	peer.remoteFeatures = lnwire.EmptyFeatureVector()
	peer.outgoingQueue = make(chan outgoingMsg, 1)
	peer.activeChannels.Store(
		lnwire.ChannelID{1}, &lnwallet.LightningChannel{},
	)

	const admittedMaxPongs = 20
	router := &mockMsgRouter{}
	router.On("RouteMsg", mock.Anything).Return(
		msgmux.ErrUnableToRouteMsg,
	).Times(admittedMaxPongs)
	peer.msgRouter = fn.Some[msgmux.Router](router)
	peer.globalMsgRouter = true

	var b bytes.Buffer
	_, err := lnwire.WriteMessage(
		&b, lnwire.NewPing(lnwire.MaxPongBytes), 0,
	)
	require.NoError(t, err)

	peer.cg.WgAdd(1)
	go peer.readHandler()
	responses := make([]outgoingMsg, 0, admittedMaxPongs)

	// Act: Deliver and drain 20 maximum-size requests so the queue cannot
	// back up, then send the 21st and wait for its insufficient weighted
	// budget to disconnect.
	for range admittedMaxPongs {
		select {
		case params.mockConn.readMessages <- b.Bytes():
		case <-peer.cg.Done():
			t.Fatal("peer disconnected before admitted Ping")
		}

		response, err := fn.RecvOrTimeout(
			peer.outgoingQueue, timeout,
		)
		require.NoError(t, err)
		responses = append(responses, response)
	}

	select {
	case params.mockConn.readMessages <- b.Bytes():
	case <-peer.cg.Done():
		t.Fatal("peer disconnected before excess Ping was delivered")
	}

	_, err = fn.RecvOrTimeout(peer.cg.Done(), timeout)
	require.NoError(t, err)
	peer.cg.WgWait()

	// Assert: Each admitted request produced a priority Pong; the first
	// excess request disconnected with errPingFlood rather than silence.
	for _, response := range responses {
		require.True(t, response.priority)
		pong, ok := response.msg.(*lnwire.Pong)
		require.True(t, ok)
		require.Len(t, pong.PongBytes, int(lnwire.MaxPongBytes))
	}

	require.EqualValues(t, 1, atomic.LoadInt32(&peer.disconnect))
	router.AssertExpectations(t)
	storedErrors := peer.ErrorBuffer().List()
	require.NotEmpty(t, storedErrors)
	storedErr, ok := storedErrors[0].(*TimestampedError)
	require.True(t, ok)
	require.ErrorIs(t, storedErr.Error, errPingFlood)
}

// startTestQueueHandler isolates queue ownership from unrelated peer loops so
// focused tests can drive outgoingQueue directly; callers own cancellation
// and join the registered goroutine before returning.
func startTestQueueHandler(peer *Brontide) {
	peer.cg.WgAdd(1)
	go peer.queueHandler()
}

// mockQueueWriteConn adds testify-controlled write behavior to the shared
// connection fixture while inheriting its safe address and close methods.
type mockQueueWriteConn struct {
	mock.Mock
	*mockMessageConn
}

// Compile-time conformance keeps the focused mock aligned with MessageConn.
var _ MessageConn = (*mockQueueWriteConn)(nil)

// SetWriteDeadline records each pre-flush deadline for exact call assertions.
func (m *mockQueueWriteConn) SetWriteDeadline(deadline time.Time) error {
	return m.Called(deadline).Error(0)
}

// WriteMessage lets each test control when a serialized message is accepted.
func (m *mockQueueWriteConn) WriteMessage(msg []byte) error {
	// Testify retains arguments for later assertions. The caller can
	// recycle the write buffer as soon as WriteMessage returns.
	return m.Called(bytes.Clone(msg)).Error(0)
}

// Flush records the final wire flush and returns its configured outcome.
func (m *mockQueueWriteConn) Flush() (int, error) {
	args := m.Called()
	return args.Int(0), args.Error(1)
}

// TestQueueWriteConnSnapshotsMessage verifies that later mock assertions
// see the bytes sent even after the caller reuses its write buffer.
func TestQueueWriteConnSnapshotsMessage(t *testing.T) {
	t.Parallel()

	conn := &mockQueueWriteConn{}
	conn.On("WriteMessage", mock.Anything).Return(nil).Once()
	msg := []byte{1, 2, 3}

	require.NoError(t, conn.WriteMessage(msg))
	clear(msg)

	conn.AssertCalled(t, "WriteMessage", []byte{1, 2, 3})
	conn.AssertExpectations(t)
}

// TestMsgQueueRejectsOverflowWithoutRetention verifies that prospective limit
// checks leave both priority lists and their accounting at the accepted cap.
func TestMsgQueueRejectsOverflowWithoutRetention(t *testing.T) {
	// Arrange: Fill a one-message, one-byte queue with a priority item so a
	// lazy item would cross both limits and expose either insertion path.
	queue := newMsgQueue(queueLimits{maxMsgs: 1, maxBytes: 1})
	require.True(t, queue.push(outgoingMsg{
		priority: true, queueCost: 1,
	}))

	// Act: Attempt to append one excess lazy item through the normal push.
	accepted := queue.push(outgoingMsg{queueCost: 1})

	// Assert: Rejection preserves the exact accepted totals and leaves the
	// lazy list empty, proving the excess object is no longer retained.
	require.False(t, accepted)
	require.Equal(t, 1, queue.numMsgs)
	require.Equal(t, 1, queue.numBytes)
	require.Equal(t, 1, queue.priorityMsgs.Len())
	require.Zero(t, queue.lazyMsgs.Len())
}

// TestMsgQueueOrdersAndReleasesCapacity verifies strict priority selection,
// FIFO ordering within each class, and exact accounting release on removal.
func TestMsgQueueOrdersAndReleasesCapacity(t *testing.T) {
	// Arrange: Interleave lazy and priority messages with distinct costs.
	// The queue starts below both limits so every item is admitted and the
	// expected removal totals can prove which element left at each step.
	queue := newMsgQueue(queueLimits{maxMsgs: 4, maxBytes: 40})
	lazyFirst := lnwire.NewPing(1)
	priorityFirst := lnwire.NewPing(2)
	lazySecond := lnwire.NewPing(3)
	prioritySecond := lnwire.NewPing(4)

	require.True(t, queue.push(outgoingMsg{
		msg: lazyFirst, queueCost: 11,
	}))
	require.True(t, queue.push(outgoingMsg{
		priority: true, msg: priorityFirst, queueCost: 7,
	}))
	require.True(t, queue.push(outgoingMsg{
		msg: lazySecond, queueCost: 13,
	}))
	require.True(t, queue.push(outgoingMsg{
		priority: true, msg: prioritySecond, queueCost: 5,
	}))

	// Act: Repeatedly select and remove the front item, recording both the
	// chosen message and the shadow totals after each exact cost is
	// released.
	var (
		orderedMsgs    []lnwire.Message
		remainingMsgs  []int
		remainingBytes []int
	)
	for {
		elem, msg := queue.front()
		if elem == nil {
			break
		}

		orderedMsgs = append(orderedMsgs, msg.msg)
		queue.pop(elem)
		remainingMsgs = append(remainingMsgs, queue.numMsgs)
		remainingBytes = append(remainingBytes, queue.numBytes)
	}

	acceptedAfterDrain := queue.push(outgoingMsg{queueCost: 40})

	// Assert: Priority items lead in FIFO order, lazy items follow in FIFO
	// order, each pop releases its own count and bytes, and the empty queue
	// can admit an item that consumes the complete byte budget again.
	require.Equal(t, []lnwire.Message{
		priorityFirst, prioritySecond, lazyFirst, lazySecond,
	}, orderedMsgs)
	require.Equal(t, []int{3, 2, 1, 0}, remainingMsgs)
	require.Equal(t, []int{29, 24, 13, 0}, remainingBytes)
	require.True(t, acceptedAfterDrain)
	require.Equal(t, 1, queue.numMsgs)
	require.Equal(t, 40, queue.numBytes)
}

// TestPeerSendMessageQueueBounds verifies that the public sending API accepts
// an exact queue boundary and returns a stable error for its first excess.
func TestPeerSendMessageQueueBounds(t *testing.T) {
	t.Parallel()

	// Arrange: Derive exact data-only boundaries from the production
	// limits.
	// The onion size makes each charged message 64 KiB, so 256 distinct
	// blobs fill the 16 MiB byte budget without approaching the count cap.
	limits := defaultQueueLimits()
	onionBlobSize := (1 << 16) - limits.msgOverhead
	require.Zero(t, limits.maxBytes%(limits.msgOverhead+onionBlobSize))
	tests := []struct {
		name        string
		msgType     lnwire.MessageType
		payloadSize int
		numAtLimit  int
	}{
		{
			name:       "message count",
			msgType:    lnwire.MsgPong,
			numAtLimit: limits.maxMsgs,
		},
		{
			name:        "message bytes",
			msgType:     lnwire.MsgOnionMessage,
			payloadSize: onionBlobSize,
			numAtLimit: limits.maxBytes /
				(limits.msgOverhead + onionBlobSize),
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Arrange: Start only the queue handler so no writer
			// drains it. The row selects a builder that allocates a
			// fresh peer-controlled blob for every message.
			params := createTestPeer(t)
			peer := params.peer
			startTestQueueHandler(peer)
			t.Cleanup(func() {
				peer.cg.Quit()
				peer.cg.WgWait()
			})

			// newMsg builds fresh values while keeping rows
			// declarative, including distinct blobs for every send.
			newMsg := func() lnwire.Message {
				switch test.msgType {
				case lnwire.MsgPong:
					return lnwire.NewPong(nil)

				case lnwire.MsgOnionMessage:
					blob := make([]byte, test.payloadSize)
					return &lnwire.OnionMessage{
						OnionBlob: blob,
					}

				default:
					t.Fatalf(
						"unsupported queue message: %v",
						test.msgType,
					)
				}

				return nil
			}

			// Act: Queue the exact boundary through SendMessage.
			// Its async path waits for queueHandler to
			// receive its message without requiring a writer.
			for range test.numAtLimit {
				err := peer.SendMessage(false, newMsg())
				require.NoError(t, err)
			}

			// Assert: The inclusive boundary remains connected. It
			// proves the cap describes accepted traffic rather than
			// the message that merely reaches it.
			select {
			case <-peer.cg.Done():
				t.Fatal("peer disconnected at the inclusive " +
					"queue limit")
			default:
			}

			// Act: Send one additional message synchronously so its
			// rejected caller receives the precise overflow cause.
			err := peer.SendMessage(true, newMsg())

			// Assert: The first excess send returns the wrapped
			// sentinel. Cancellation and joining prove teardown.
			require.ErrorIs(t, err, errQueueOverflow)
			_, err = fn.RecvOrTimeout(peer.cg.Done(), timeout)
			require.NoError(t, err)
			peer.cg.WgWait()
		})
	}
}

// TestPeerSendMessageMixedWriteAndOverflow verifies that a live writer can
// complete earlier public sends before a later message crosses the queue cap.
func TestPeerSendMessageMixedWriteAndOverflow(t *testing.T) {
	// Arrange: Allow one retained message, make the third wire write block,
	// and run both queue stages. First two writes must fully acknowledge
	// before the blocked write lets one message fill the local queue.
	params := createTestPeer(t)
	peer := params.peer
	peer.queueLimits = defaultQueueLimits()
	peer.queueLimits.maxMsgs = 1
	releaseWrite := make(chan struct{})
	thirdWriteStarted := make(chan struct{})
	var writeCount atomic.Int32
	conn := &mockQueueWriteConn{mockMessageConn: params.mockConn}
	conn.On("WriteMessage", mock.Anything).Run(func(mock.Arguments) {
		if writeCount.Add(1) == 3 {
			close(thirdWriteStarted)
			<-releaseWrite
		}
	}).Return(nil).Times(3)
	conn.On("SetWriteDeadline", mock.Anything).Return(nil).Times(3)
	conn.On("Flush").Return(0, nil).Times(3)
	peer.cfg.Conn = conn
	peer.cg.WgAdd(2)
	go peer.queueHandler()
	go peer.writeHandler()
	released := false
	t.Cleanup(func() {
		if !released {
			close(releaseWrite)
		}
		peer.cg.Quit()
		peer.cg.WgWait()
	})

	// Act: Complete two synchronous sends, block a third in the writer,
	// admit a fourth asynchronously, then submit the fifth message that
	// exceeds the one-message local backlog.
	firstErr := peer.SendMessage(true, lnwire.NewPing(0))
	secondErr := peer.SendMessage(true, lnwire.NewPing(0))
	thirdResult := make(chan error, 1)
	go func() {
		thirdResult <- peer.SendMessage(true, lnwire.NewPing(0))
	}()
	_, err := fn.RecvOrTimeout(thirdWriteStarted, timeout)
	require.NoError(t, err)
	queuedErr := peer.SendMessage(false, lnwire.NewPing(0))
	overflowErr := peer.SendMessage(true, lnwire.NewPing(0))

	// Assert: The live writes and exact-limit admission succeed, while only
	// the first excess public send receives the typed overflow. Releasing
	// the in-flight write proves all participating goroutines terminate.
	require.NoError(t, firstErr)
	require.NoError(t, secondErr)
	require.NoError(t, queuedErr)
	require.ErrorIs(t, overflowErr, errQueueOverflow)
	close(releaseWrite)
	released = true
	_, err = fn.RecvOrTimeout(thirdResult, timeout)
	require.NoError(t, err)
	peer.cg.WgWait()
	conn.AssertExpectations(t)
}

// TestPeerConcurrentSenders verifies that synchronized public callers share
// the bounded queue and single writer without racing or losing acknowledgments.
func TestPeerConcurrentSenders(t *testing.T) {
	// Arrange: Give each sender one queue slot and configure a testify mock
	// for the exact write lifecycle, so the race run observes queue and
	// writer coordination instead of stopping at outgoingQueue admission.
	const numSenders = 16
	params := createTestPeer(t)
	peer := params.peer
	peer.queueLimits = defaultQueueLimits()
	peer.queueLimits.maxMsgs = numSenders
	conn := &mockQueueWriteConn{mockMessageConn: params.mockConn}
	conn.On("WriteMessage", mock.Anything).Return(nil).Times(numSenders)
	conn.On("SetWriteDeadline", mock.Anything).Return(nil).Times(numSenders)
	conn.On("Flush").Return(0, nil).Times(numSenders)
	peer.cfg.Conn = conn
	peer.cg.WgAdd(2)
	go peer.queueHandler()
	go peer.writeHandler()
	t.Cleanup(func() {
		peer.cg.Quit()
		peer.cg.WgWait()
	})

	// Act: Launch all synchronous senders concurrently and collect each
	// public result through a buffered channel that cannot serialize them.
	results := make(chan error, numSenders)
	for range numSenders {
		go func() {
			results <- peer.SendMessage(true, lnwire.NewPing(0))
		}()
	}

	// Assert: Every sender receives its successful writer acknowledgment,
	// all expected wire operations occur, and both handlers join cleanly.
	for range numSenders {
		err, recvErr := fn.RecvOrTimeout(results, timeout)
		require.NoError(t, recvErr)
		require.NoError(t, err)
	}
	peer.cg.Quit()
	peer.cg.WgWait()
	conn.AssertExpectations(t)
}

// TestPeerSendMessageBatchReturnsQueueOverflow verifies that a synchronous
// variadic send reports a later queue rejection even while its first message
// remains accepted and pending.
func TestPeerSendMessageBatchReturnsQueueOverflow(t *testing.T) {
	t.Parallel()

	// Arrange: Restrict the peer to one retained message and start only the
	// queue handler. With no writer, the first batch item cannot
	// acknowledge before the second item crosses the count limit.
	params := createTestPeer(t)
	peer := params.peer
	peer.queueLimits = defaultQueueLimits()
	peer.queueLimits.maxMsgs = 1
	startTestQueueHandler(peer)
	t.Cleanup(func() {
		peer.cg.Quit()
		peer.cg.WgWait()
	})

	// Act: Submit both messages through the public synchronous API so they
	// share one batch result path and the later rejection initiates
	// teardown.
	err := peer.SendMessage(
		true, lnwire.NewPing(0), lnwire.NewPing(0),
	)

	// Assert: The overflow sentinel wins over the first message's missing
	// acknowledgement and generic cancellation, then teardown completes.
	require.ErrorIs(t, err, errQueueOverflow)
	_, err = fn.RecvOrTimeout(peer.cg.Done(), timeout)
	require.NoError(t, err)
	peer.cg.WgWait()
}

// TestPeerMessageQueueCost verifies the non-serializing cost rules used by
// the outgoing queue byte budget.
func TestPeerMessageQueueCost(t *testing.T) {
	t.Parallel()

	// Arrange: Load the production fixed overhead and describe each
	// retained payload declaratively so expectations follow the policy
	// without serialization hiding whether the original slice is charged.
	limits := defaultQueueLimits()
	channelFeatures := lnwire.NewRawFeatureVector(1, 17)
	nodeFeatures := lnwire.NewRawFeatureVector(3, 9)
	// The highest defined feature produces a large, mostly empty serialized
	// span, guarding against multiplication as if every bit were set.
	sparseFeatures := lnwire.NewRawFeatureVector(
		lnwire.SimpleTaprootOverlayChansRequired,
	)
	// A dense vector retains one map entry for every possible FeatureBit.
	// Building the complete key space proves queue charging follows decoded
	// population instead of only the much smaller serialized bit span.
	denseFeatureBits := make([]lnwire.FeatureBit, 1<<16)
	for i := range denseFeatureBits {
		denseFeatureBits[i] = lnwire.FeatureBit(i)
	}
	denseFeatures := lnwire.NewRawFeatureVector(denseFeatureBits...)
	tcpAddr := &net.TCPAddr{
		IP:   net.IPv4(192, 0, 2, 1),
		Port: 9735,
		Zone: "test-zone",
	}
	onionAddr := &tor.OnionAddr{
		OnionService: "abcdefghijklmnop.onion",
		Port:         9735,
	}
	dnsAddr := &lnwire.DNSAddress{
		Hostname: "node.example.com",
		Port:     9735,
	}
	opaqueAddr := &lnwire.OpaqueAddrs{
		Payload: make([]byte, 11),
	}
	nodeAddrs := []net.Addr{tcpAddr, onionAddr, dnsAddr, opaqueAddr}
	addressCost := len(nodeAddrs)*queuedAddrOverhead + len(tcpAddr.IP) +
		len(tcpAddr.Zone) + len(onionAddr.OnionService) +
		len(dnsAddr.Hostname) + len(opaqueAddr.Payload)
	tests := []struct {
		name     string
		msg      lnwire.Message
		expected int
	}{
		{
			name:     "fixed message",
			msg:      lnwire.NewPing(0),
			expected: limits.msgOverhead,
		},
		{
			name:     "shared Pong payload",
			msg:      lnwire.NewPong(make([]byte, 1000)),
			expected: limits.msgOverhead,
		},
		{
			name: "failure reason",
			msg: &lnwire.UpdateFailHTLC{
				Reason: make([]byte, 5),
			},
			expected: limits.msgOverhead + 5,
		},
		{
			name: "add onion and extra data",
			msg: &lnwire.UpdateAddHTLC{
				ExtraData: make([]byte, 7),
			},
			expected: limits.msgOverhead +
				lnwire.OnionPacketSize + 7,
		},
		{
			name: "error data",
			msg: &lnwire.Error{
				Data: make([]byte, 3),
			},
			expected: limits.msgOverhead + 3,
		},
		{
			name: "warning data",
			msg: &lnwire.Warning{
				Data: make([]byte, 4),
			},
			expected: limits.msgOverhead + 4,
		},
		{
			name: "onion message blob",
			msg: &lnwire.OnionMessage{
				OnionBlob: make([]byte, 6),
			},
			expected: limits.msgOverhead + 6,
		},
		{
			name: "channel announcement retained data",
			msg: &lnwire.ChannelAnnouncement1{
				Features:        channelFeatures,
				ExtraOpaqueData: make([]byte, 8),
			},
			// Literal 107 pins 8 opaque bytes, 64 bytes of feature
			// overhead, two map entries, and the three-byte span.
			expected: limits.msgOverhead + 107,
		},
		{
			name: "node announcement retained data",
			msg: &lnwire.NodeAnnouncement1{
				Features:        nodeFeatures,
				Addresses:       nodeAddrs,
				ExtraOpaqueData: make([]byte, 9),
			},
			// Literal 107 pins 9 opaque bytes, 64 bytes of feature
			// overhead, two map entries, and the two-byte span.
			expected: limits.msgOverhead + 107 + addressCost,
		},
		{
			name: "sparse high feature",
			msg: &lnwire.ChannelAnnouncement1{
				Features: sparseFeatures,
			},
			// Literal 334 covers fixed, sparse-span, and one-entry
			// costs without charging unset intervening bits.
			expected: limits.msgOverhead + 334,
		},
		{
			name: "dense feature entries",
			msg: &lnwire.ChannelAnnouncement1{
				Features: denseFeatures,
			},
			// The expected cost independently derives the retained
			// entry charge from the full input. This catches a
			// regression to serialized-span-only accounting.
			expected: limits.msgOverhead + queuedFeatureOverhead +
				denseFeatures.SerializeSize() +
				len(denseFeatureBits)*
					queuedFeatureEntryOverhead,
		},
		{
			name: "channel update opaque data",
			msg: &lnwire.ChannelUpdate1{
				ExtraOpaqueData: make([]byte, 10),
			},
			expected: limits.msgOverhead + 10,
		},
		{
			name: "channel range query retained data",
			msg: &lnwire.QueryChannelRange{
				QueryOptions: lnwire.NewTimestampQueryOption(),
				ExtraData:    make([]byte, 11),
			},
			// The single query bit retains its vector object, map
			// entry, and one-byte span in addition to opaque data.
			expected: limits.msgOverhead + 11 +
				queuedFeatureOverhead +
				queuedFeatureEntryOverhead + 1,
		},
		{
			name: "short channel ID query retained data",
			msg: &lnwire.QueryShortChanIDs{
				ShortChanIDs: make([]lnwire.ShortChannelID, 2),
				ExtraData:    make([]byte, 7),
			},
			// Decoded SCIDs occupy their padded in-memory width,
			// while the unknown TLV backing bytes remain retained.
			expected: limits.msgOverhead +
				2*queuedShortChanIDSize + 7,
		},
		{
			name: "channel range reply retained data",
			msg: &lnwire.ReplyChannelRange{
				ShortChanIDs: make([]lnwire.ShortChannelID, 3),
				Timestamps:   make(lnwire.Timestamps, 3),
				ExtraData:    make([]byte, 5),
			},
			// Each decoded reply row retains one padded SCID and
			// one pair of uint32 update timestamps.
			expected: limits.msgOverhead +
				3*queuedShortChanIDSize +
				3*queuedTimestampPairSize + 5,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			// Arrange: Select the row's concrete message and exact
			// fixed-plus-dynamic expectation without an encoder.

			// Act: Evaluate the immutable charge stored with the
			// message when it enters the outgoing queue.
			actual := limits.msgCost(test.msg)

			// Assert: Exact equality proves the dynamic bytes are
			// neither omitted nor counted more than once.
			require.Equal(t, test.expected, actual)
		})
	}
}

// TestPeerQueueHandlerDrainsBacklog verifies that messages leaving the queue
// decrement its shadow count for a long-lived peer.
func TestPeerQueueHandlerDrainsBacklog(t *testing.T) {
	t.Parallel()

	// Arrange: Start the isolated handler and register cleanup that
	// cancels and joins it so no goroutine survives this test.
	params := createTestPeer(t)
	peer := params.peer
	startTestQueueHandler(peer)
	t.Cleanup(func() {
		peer.cg.Quit()
		peer.cg.WgWait()
	})

	// Act: Exceed the lifetime count cap while draining each message
	// immediately, forcing the shadow count back to zero each time.
	for i := 0; i <= peer.queueLimits.maxMsgs; i++ {
		peer.queueMsg(lnwire.NewPong(nil), nil)

		select {
		case <-peer.sendQueue:
		case <-peer.cg.Done():
			t.Fatal("healthy drained queue exceeded message bound")
		case <-time.After(timeout):
			t.Fatal("queued message was not drained")
		}
	}

	// Assert: Every item drained and the peer remains live, proving
	// only the concurrent backlog contributes to the queue bound.
	select {
	case <-peer.cg.Done():
		t.Fatal("healthy drained queue disconnected")
	default:
	}
}

// TestPeerQueueHandlerServicesQueueDuringTeardown verifies that queue
// producers are failed while Disconnect waits for peer startup to finish.
func TestPeerQueueHandlerServicesQueueDuringTeardown(t *testing.T) {
	t.Parallel()

	// Arrange: Mark the peer started but hold startReady open, so
	// overflow enters Disconnect without finishing; cleanup later
	// releases that gate, cancels, and joins the queue goroutine.
	params := createTestPeer(t)
	peer := params.peer
	atomic.StoreInt32(&peer.started, 1)
	startTestQueueHandler(peer)
	t.Cleanup(func() {
		select {
		case <-peer.startReady:
		default:
			close(peer.startReady)
		}

		peer.cg.Quit()
		peer.cg.WgWait()
	})

	// Act: Cross the count cap, wait for Disconnect to block, then
	// invoke a synchronous sender in a goroutine so the queue handler
	// must return its result while teardown remains pending.
	for i := 0; i <= peer.queueLimits.maxMsgs; i++ {
		peer.queueMsg(lnwire.NewPong(nil), nil)
	}

	require.Eventually(t, func() bool {
		return atomic.LoadInt32(&peer.disconnect) == 1
	}, timeout, 10*time.Millisecond)

	errChan := make(chan error, 1)
	go func() {
		errChan <- peer.SendMessage(true, lnwire.NewPing(0))
	}()

	// Assert: The sender gets ErrPeerExiting while cg remains live,
	// proving producers are serviced until startup teardown can finish.
	err, recvErr := fn.RecvOrTimeout(errChan, timeout)
	require.NoError(t, recvErr)
	require.ErrorIs(t, err, lnpeer.ErrPeerExiting)

	select {
	case <-peer.cg.Done():
		t.Fatal("Disconnect completed before startReady was signaled")
	default:
	}
}

// TestPeerPriorityMessageSharesQueueBudget verifies that lazy traffic can fill
// the shared queue budget and cause the first later priority send to tear down
// the peer rather than bypassing or displacing an already accepted message.
func TestPeerPriorityMessageSharesQueueBudget(t *testing.T) {
	t.Parallel()

	// Arrange: Restrict the peer to one fixed-cost message and start only
	// queue ownership, leaving no writer to drain the lazy message. Cleanup
	// cancels and joins the handler even if an assertion stops the test
	// early.
	params := createTestPeer(t)
	peer := params.peer
	peer.queueLimits = queueLimits{
		maxMsgs:     1,
		maxBytes:    queuedMsgOverhead,
		msgOverhead: queuedMsgOverhead,
	}
	startTestQueueHandler(peer)
	t.Cleanup(func() {
		peer.cg.Quit()
		peer.cg.WgWait()
	})

	// Act: Fill the exact shared budget through the public lazy API, then
	// send one synchronous priority message so its rejection is observable.
	err := peer.SendMessageLazy(false, lnwire.NewPong(nil))
	require.NoError(t, err)
	err = peer.SendMessage(true, lnwire.NewPing(0))

	// Assert: Priority has no reserved capacity: the first excess send gets
	// the typed overflow cause, disconnects the peer, and finishes
	// teardown.
	require.ErrorIs(t, err, errQueueOverflow)
	_, err = fn.RecvOrTimeout(peer.cg.Done(), timeout)
	require.NoError(t, err)
	peer.cg.WgWait()
}

// TestMessageSummaryPingIncludesNumPongBytes ensures the debug summary for a
// ping exposes the requested pong size, which makes ignored no-reply pings
// visible without requiring trace-level logging.
func TestMessageSummaryPingIncludesNumPongBytes(t *testing.T) {
	t.Parallel()

	// Arrange: Build a ping that uses the BOLT 1 no-reply sentinel range.
	msg := &lnwire.Ping{
		NumPongBytes: 65535,
		PaddingBytes: []byte{1, 2, 3},
	}

	// Act: Generate the human-readable message summary.
	summary := messageSummary(msg)

	// Assert: The summary includes both the requested pong size and payload
	// length so debug logs can explain why no pong was sent.
	require.Equal(t, "num_pong_bytes=65535, len(ping_bytes)=3", summary)
}

// TestUpdateNextRevocation checks that the method `updateNextRevocation` is
// behave as expected.
func TestUpdateNextRevocation(t *testing.T) {
	t.Parallel()

	require := require.New(t)

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(err, "unable to create test channels")

	bobChan := harness.channel
	alicePeer := harness.peer

	// testChannel is used to test the updateNextRevocation function.
	testChannel := bobChan.State()
	chanID := lnwire.NewChanIDFromOutPoint(testChannel.FundingOutpoint)

	// The test channels start out without a next revocation point, so
	// there's nothing to insert yet.
	err = alicePeer.updateNextRevocation(testChannel)
	require.ErrorIs(err, lnwallet.ErrNoNextRevocation)

	// Once the channel carries the point, updating a known channel should
	// give us no error, and insert the point into our copy of it.
	nextPriv, err := btcec.NewPrivateKey()
	require.NoError(err)
	testChannel.RemoteNextRevocation = fn.Some(*nextPriv.PubKey())

	err = alicePeer.updateNextRevocation(testChannel)
	require.NoError(err, "expected no error")

	aliceChan, ok := alicePeer.activeChannels.Load(chanID)
	require.True(ok)
	require.Equal(
		fn.Some(*nextPriv.PubKey()), aliceChan.RemoteNextRevocation(),
	)

	// Test an error is returned when the chanID cannot be found in
	// `activeChannels` map.
	testChannel.FundingOutpoint = wire.OutPoint{Index: 0}
	err = alicePeer.updateNextRevocation(testChannel)
	require.Error(err, "expected an error")

	// Test an error is returned when the chanID's corresponding channel is
	// nil.
	testChannel.FundingOutpoint = wire.OutPoint{Index: 1}
	chanID = lnwire.NewChanIDFromOutPoint(testChannel.FundingOutpoint)
	alicePeer.activeChannels.Store(chanID, nil)

	err = alicePeer.updateNextRevocation(testChannel)
	require.Error(err, "expected an error")

	// TODO(yy): should also test `InitNextRevocation` is called on
	// `lnwallet.LightningWallet` once it's interfaced.
}

func assertMsgSent(t *testing.T, conn *mockMessageConn,
	msgType lnwire.MessageType) {

	t.Helper()

	require := require.New(t)

	rawMsg, err := fn.RecvOrTimeout(conn.writtenMessages, timeout)
	require.NoError(err)

	msgReader := bytes.NewReader(rawMsg)
	msg, err := lnwire.ReadMessage(msgReader, 0)
	require.NoError(err)

	require.Equal(msgType, msg.MsgType())
}

// TestAlwaysSendChannelUpdate tests that each time we connect to the peer if
// an active channel, we always send the latest channel update.
func TestAlwaysSendChannelUpdate(t *testing.T) {
	require := require.New(t)

	var channel *chanstate.OpenChannel
	channelIntercept := func(a, b *chanstate.OpenChannel) {
		channel = a
	}

	harness, err := createTestPeerWithChannel(t, channelIntercept)
	require.NoError(err, "unable to create test channels")

	// Avoid the need to mock the channel graph by marking the channel
	// borked. Borked channels still get a reestablish message sent on
	// reconnect, while skipping channel graph checks and link creation.
	require.NoError(channel.MarkBorked())

	// Start the peer, which'll trigger the normal init and start up logic.
	startPeerDone := startPeer(t, harness.mockConn, harness.peer)
	_, err = fn.RecvOrTimeout(startPeerDone, 2*timeout)
	require.NoError(err)

	// Assert that we eventually send a channel update.
	assertMsgSent(t, harness.mockConn, lnwire.MsgChannelReestablish)
	assertMsgSent(t, harness.mockConn, lnwire.MsgChannelUpdate)
}

// TestLogForceCloseResultWithoutTx verifies that a deferred local force close
// can return without a transaction while waiting for the remote close.
func TestLogForceCloseResultWithoutTx(t *testing.T) {
	t.Parallel()

	testPeer := NewBrontide(Config{})
	require.NotPanics(t, func() {
		testPeer.logForceCloseResult(lnwire.ShortChannelID{}, nil, nil)
	})
}

// TODO(yy): add test for `addActiveChannel` and `handleNewActiveChannel` once
// we have interfaced `lnwallet.LightningChannel` and
// `*contractcourt.ChainArbitrator`.

// TestHandleNewPendingChannel checks the method `handleNewPendingChannel`
// behaves as expected.
func TestHandleNewPendingChannel(t *testing.T) {
	t.Parallel()

	// Create three channel IDs for testing.
	chanIDActive := lnwire.ChannelID{0}
	chanIDNotExist := lnwire.ChannelID{1}
	chanIDPending := lnwire.ChannelID{2}

	testCases := []struct {
		name   string
		chanID lnwire.ChannelID

		// expectChanAdded specifies whether this chanID will be added
		// to the peer's state.
		expectChanAdded bool
	}{
		{
			name:            "noop on active channel",
			chanID:          chanIDActive,
			expectChanAdded: false,
		},
		{
			name:            "noop on pending channel",
			chanID:          chanIDPending,
			expectChanAdded: false,
		},
		{
			name:            "new channel should be added",
			chanID:          chanIDNotExist,
			expectChanAdded: true,
		},
	}

	for _, tc := range testCases {
		// Create a request for testing.
		errChan := make(chan error, 1)
		req := &newChannelMsg{
			channelID: tc.chanID,
			err:       errChan,
		}

		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)

			// Create a test brontide.
			dummyConfig := Config{}
			peer := NewBrontide(dummyConfig)

			// Create the test state.
			peer.activeChannels.Store(
				chanIDActive, &lnwallet.LightningChannel{},
			)
			peer.activeChannels.Store(chanIDPending, nil)

			// Assert test state, we should have two channels
			// store, one active and one pending.
			numChans := 2
			require.EqualValues(
				numChans, peer.activeChannels.Len(),
			)

			// Call the method.
			peer.handleNewPendingChannel(req)

			// Add one if we expect this channel to be added.
			if tc.expectChanAdded {
				numChans++
			}

			// Assert the number of channels is correct.
			require.Equal(numChans, peer.activeChannels.Len())

			// Assert the request's error chan is closed.
			err, ok := <-req.err
			require.False(ok, "expect err chan to be closed")
			require.NoError(err, "expect no error")
		})
	}
}

// TestHandleRemovePendingChannel checks the method
// `handleRemovePendingChannel` behaves as expected.
func TestHandleRemovePendingChannel(t *testing.T) {
	t.Parallel()

	// Create three channel IDs for testing.
	chanIDActive := lnwire.ChannelID{0}
	chanIDNotExist := lnwire.ChannelID{1}
	chanIDPending := lnwire.ChannelID{2}

	testCases := []struct {
		name   string
		chanID lnwire.ChannelID

		// expectDeleted specifies whether this chanID will be removed
		// from the peer's state.
		expectDeleted bool
	}{
		{
			name:          "noop on active channel",
			chanID:        chanIDActive,
			expectDeleted: false,
		},
		{
			name:          "pending channel should be removed",
			chanID:        chanIDPending,
			expectDeleted: true,
		},
		{
			name:          "noop on non-exist channel",
			chanID:        chanIDNotExist,
			expectDeleted: false,
		},
	}

	for _, tc := range testCases {
		// Create a request for testing.
		errChan := make(chan error, 1)
		req := &newChannelMsg{
			channelID: tc.chanID,
			err:       errChan,
		}

		// Create a test brontide.
		dummyConfig := Config{}
		peer := NewBrontide(dummyConfig)

		// Create the test state.
		peer.activeChannels.Store(
			chanIDActive, &lnwallet.LightningChannel{},
		)
		peer.activeChannels.Store(chanIDPending, nil)

		// Assert test state, we should have two channels store, one
		// active and one pending.
		require.Equal(t, 2, peer.activeChannels.Len())

		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			require := require.New(t)

			// Get the number of channels before mutating the
			// state.
			numChans := peer.activeChannels.Len()

			// Call the method.
			peer.handleRemovePendingChannel(req)

			// Minus one if we expect this channel to be removed.
			if tc.expectDeleted {
				numChans--
			}

			// Assert the number of channels is correct.
			require.Equal(numChans, peer.activeChannels.Len())

			// Assert the request's error chan is closed.
			err, ok := <-req.err
			require.False(ok, "expect err chan to be closed")
			require.NoError(err, "expect no error")
		})
	}
}

// TestStartupWriteMessageRace checks that no data race occurs when starting up
// a peer with an existing channel, while an outgoing message is queuing. Such
// a race occurred in https://github.com/lightningnetwork/lnd/issues/8184, where
// a channel reestablish message raced with another outgoing message.
//
// Note that races will only be detected with the Go race detector enabled.
func TestStartupWriteMessageRace(t *testing.T) {
	t.Parallel()

	// Use a callback to extract the channel created by
	// createTestPeerWithChannel, so we can mark it borked below.
	// We can't mark it borked within the callback, since the channel hasn't
	// been saved to the DB yet when the callback executes.
	var channel *chanstate.OpenChannel
	getChannels := func(a, b *chanstate.OpenChannel) {
		channel = a
	}

	// createTestPeerWithChannel creates a peer and a channel with that
	// peer.
	harness, err := createTestPeerWithChannel(t, getChannels)
	require.NoError(t, err, "unable to create test channel")

	peer := harness.peer

	// Avoid the need to mock the channel graph by marking the channel
	// borked. Borked channels still get a reestablish message sent on
	// reconnect, while skipping channel graph checks and link creation.
	require.NoError(t, channel.MarkBorked())

	// Use a mock conn to detect read/write races on the conn.
	mockConn := newMockConn(t, 2)
	peer.cfg.Conn = mockConn

	// Send a message while starting the peer. As the peer starts up, it
	// should not trigger a data race between the sending of this message
	// and the sending of the channel reestablish message.
	var sendPingDone = make(chan struct{})
	go func() {
		require.NoError(t, peer.SendMessage(true, lnwire.NewPing(0)))
		close(sendPingDone)
	}()

	// Start the peer. No data race should occur.
	startPeerDone := startPeer(t, mockConn, peer)

	// Ensure startup is complete.
	_, err = fn.RecvOrTimeout(startPeerDone, 2*timeout)
	require.NoError(t, err)

	// Ensure messages were sent during startup.
	<-sendPingDone
	for range 2 {
		select {
		case <-mockConn.writtenMessages:
		default:
			t.Fatalf("Failed to send all messages during startup")
		}
	}
}

// TestRemovePendingChannel checks that we are able to remove a pending channel
// successfully from the peers channel map. This also makes sure the
// removePendingChannel is initialized so we don't send to a nil channel and
// get stuck.
func TestRemovePendingChannel(t *testing.T) {
	t.Parallel()

	// createTestPeerWithChannel creates a peer and a channel.
	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err, "unable to create test channel")

	peer := harness.peer

	// Add a pending channel to the peer Alice.
	errChan := make(chan error, 1)
	pendingChanID := lnwire.ChannelID{1}
	req := &newChannelMsg{
		channelID: pendingChanID,
		err:       errChan,
	}

	select {
	case peer.newPendingChannel <- req:
		// Operation completed successfully
	case <-time.After(timeout):
		t.Fatalf("not able to remove pending channel")
	}

	// Make sure the channel was added as a pending channel.
	// The peer was already created with one active channel therefore the
	// `activeChannels` had already one channel prior to adding the new one.
	// The `addedChannels` map only tracks new channels in the current life
	// cycle therefore the initial channel is not part of it.
	err = wait.NoError(func() error {
		if peer.activeChannels.Len() == 2 &&
			peer.addedChannels.Len() == 1 {

			return nil
		}

		return fmt.Errorf("pending channel not successfully added")
	}, wait.DefaultTimeout)

	require.NoError(t, err)

	// Now try to remove it, the errChan needs to be reopened because it was
	// closed during the pending channel registration above.
	errChan = make(chan error, 1)
	req = &newChannelMsg{
		channelID: pendingChanID,
		err:       errChan,
	}

	select {
	case peer.removePendingChannel <- req:
		// Operation completed successfully
	case <-time.After(timeout):
		t.Fatalf("not able to remove pending channel")
	}

	// Make sure the pending channel is successfully removed from both
	// channel maps.
	// The initial channel between the peer is still active at this point.
	err = wait.NoError(func() error {
		if peer.activeChannels.Len() == 1 &&
			peer.addedChannels.Len() == 0 {

			return nil
		}

		return fmt.Errorf("pending channel not successfully removed")
	}, wait.DefaultTimeout)

	require.NoError(t, err)
}

// mockAuxTrafficShaper is a mock implementation of htlcswitch.AuxTrafficShaper
// for testing the createHtlcValidator function.
type mockAuxTrafficShaper struct {
	mock.Mock
}

// ShouldHandleTraffic returns the configured mock values.
func (m *mockAuxTrafficShaper) ShouldHandleTraffic(
	cid lnwire.ShortChannelID,
	fundingBlob, htlcBlob fn.Option[tlv.Blob]) (bool, error) {

	args := m.Called(cid, fundingBlob, htlcBlob)
	return args.Bool(0), args.Error(1)
}

// PaymentBandwidth returns the configured mock values.
func (m *mockAuxTrafficShaper) PaymentBandwidth(fundingBlob, htlcBlob,
	commitmentBlob fn.Option[tlv.Blob], linkBandwidth,
	htlcAmt lnwire.MilliSatoshi, htlcView lnwallet.AuxHtlcView,
	peer route.Vertex) (lnwire.MilliSatoshi, error) {

	args := m.Called(
		fundingBlob, htlcBlob, commitmentBlob, linkBandwidth,
		htlcAmt, htlcView, peer,
	)

	bw, _ := args.Get(0).(lnwire.MilliSatoshi)

	return bw, args.Error(1)
}

// ProduceHtlcExtraData is part of the AuxTrafficShaper interface.
func (m *mockAuxTrafficShaper) ProduceHtlcExtraData(
	totalAmount lnwire.MilliSatoshi,
	htlcCustomRecords lnwire.CustomRecords,
	peer route.Vertex) (lnwire.MilliSatoshi, lnwire.CustomRecords,
	error) {

	args := m.Called(totalAmount, htlcCustomRecords, peer)

	amt, _ := args.Get(0).(lnwire.MilliSatoshi)
	records, _ := args.Get(1).(lnwire.CustomRecords)

	return amt, records, args.Error(2)
}

// IsCustomHTLC is part of the AuxTrafficShaper interface.
func (m *mockAuxTrafficShaper) IsCustomHTLC(
	htlcRecords lnwire.CustomRecords) bool {

	args := m.Called(htlcRecords)
	return args.Bool(0)
}

// Compile-time check that mockAuxTrafficShaper implements AuxTrafficShaper.
var _ htlcswitch.AuxTrafficShaper = (*mockAuxTrafficShaper)(nil)

// TestCreateHtlcValidator tests that the HTLC validator created by
// createHtlcValidator respects the ShouldHandleTraffic check. When
// ShouldHandleTraffic returns false, the validator should return nil without
// calling PaymentBandwidth.
func TestCreateHtlcValidator(t *testing.T) {
	t.Parallel()

	// Create a minimal Brontide with just the identity key set.
	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	peer := &Brontide{
		cfg: Config{
			Addr: &lnwire.NetAddress{
				IdentityKey: privKey.PubKey(),
			},
		},
	}

	// Create a mock channel with minimal required fields.
	dbChan := &chanstate.OpenChannel{
		ShortChannelID: lnwire.NewShortChanIDFromInt(123),
	}

	anyArg := mock.Anything

	testCases := []struct {
		name        string
		setupMock   func(*mockAuxTrafficShaper)
		htlcAmount  lnwire.MilliSatoshi
		linkBw      lnwire.MilliSatoshi
		expectError bool
	}{
		{
			name: "non-custom channel skips check",
			setupMock: func(m *mockAuxTrafficShaper) {
				m.On(
					"ShouldHandleTraffic",
					anyArg, anyArg, anyArg,
				).Return(false, nil)
			},
			htlcAmount:  1000,
			linkBw:      5000,
			expectError: false,
		},
		{
			name: "sufficient bandwidth",
			setupMock: func(m *mockAuxTrafficShaper) {
				m.On(
					"ShouldHandleTraffic",
					anyArg, anyArg, anyArg,
				).Return(true, nil)
				m.On(
					"PaymentBandwidth",
					anyArg, anyArg, anyArg,
					anyArg, anyArg, anyArg,
					anyArg,
				).Return(
					lnwire.MilliSatoshi(10000),
					nil,
				)
			},
			htlcAmount:  1000,
			linkBw:      5000,
			expectError: false,
		},
		{
			name: "insufficient bandwidth",
			setupMock: func(m *mockAuxTrafficShaper) {
				m.On(
					"ShouldHandleTraffic",
					anyArg, anyArg, anyArg,
				).Return(true, nil)
				m.On(
					"PaymentBandwidth",
					anyArg, anyArg, anyArg,
					anyArg, anyArg, anyArg,
					anyArg,
				).Return(
					lnwire.MilliSatoshi(500),
					nil,
				)
			},
			htlcAmount:  1000,
			linkBw:      5000,
			expectError: true,
		},
		{
			name: "ShouldHandleTraffic error",
			setupMock: func(m *mockAuxTrafficShaper) {
				m.On(
					"ShouldHandleTraffic",
					anyArg, anyArg, anyArg,
				).Return(
					false,
					fmt.Errorf("shaper error"),
				)
			},
			htlcAmount:  1000,
			linkBw:      5000,
			expectError: true,
		},
		{
			name: "PaymentBandwidth error",
			setupMock: func(m *mockAuxTrafficShaper) {
				m.On(
					"ShouldHandleTraffic",
					anyArg, anyArg, anyArg,
				).Return(true, nil)
				m.On(
					"PaymentBandwidth",
					anyArg, anyArg, anyArg,
					anyArg, anyArg, anyArg,
					anyArg,
				).Return(
					lnwire.MilliSatoshi(0),
					fmt.Errorf("bandwidth error"),
				)
			},
			htlcAmount:  1000,
			linkBw:      5000,
			expectError: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			m := &mockAuxTrafficShaper{}
			tc.setupMock(m)

			validator := peer.createHtlcValidator(
				dbChan, m,
			)

			err := validator.ValidateHtlc(
				tc.htlcAmount, tc.linkBw,
				nil, lnwallet.AuxHtlcView{},
			)

			if tc.expectError {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}

			m.AssertExpectations(t)
		})
	}
}

// TestHasActiveChannels exercises the atomic active-channel counter that
// backs hasActiveChannels(). hasActiveChannels is on the hot path for
// every incoming onion message — the onion message ingress gate calls
// it per packet — so a correct, O(1) shadow of activeChannels is a
// load-bearing invariant. This test walks the three state transitions
// that have to keep numActiveChans in lockstep with activeChannels:
// initial emptiness, pending entries (nil values) that must not count,
// and pending-delete paths that must not decrement.
func TestHasActiveChannels(t *testing.T) {
	t.Parallel()

	peer := NewBrontide(Config{})

	// Initial state: no channels, counter is zero, gate is closed.
	require.False(t, peer.hasActiveChannels())
	require.Equal(t, int32(0), peer.numActiveChans.Load())

	// Simulate the loadActiveChannels active-channel path: the entry
	// is stored and the counter is incremented in lockstep. After
	// this, hasActiveChannels must flip to true because the peer now
	// holds a non-pending channel.
	activeID := lnwire.ChannelID{0x01}
	peer.activeChannels.Store(activeID, &lnwallet.LightningChannel{})
	peer.numActiveChans.Add(1)
	require.True(t, peer.hasActiveChannels())
	require.Equal(t, int32(1), peer.numActiveChans.Load())

	// Simulate the loadActiveChannels pending path: the entry is
	// stored as nil and the counter must NOT move. This is the
	// invariant the onion message gate relies on — pending channels
	// are cheap to open and get stuck, so they must not satisfy the
	// Sybil-resistance gate on their own.
	pendingID := lnwire.ChannelID{0x02}
	peer.activeChannels.Store(pendingID, nil)
	require.Equal(t, int32(1), peer.numActiveChans.Load())
	require.True(t, peer.hasActiveChannels())

	// handleRemovePendingChannel walks the pending-delete path. It
	// uses LoadAndDelete and must skip the counter decrement when
	// the previous value was nil (pending). If this invariant ever
	// broke, the counter would underflow every time a pending
	// channel was cancelled and hasActiveChannels would return the
	// wrong answer until the next reconnect.
	errChan := make(chan error, 1)
	peer.handleRemovePendingChannel(&newChannelMsg{
		channelID: pendingID,
		err:       errChan,
	})
	require.Equal(t, int32(1), peer.numActiveChans.Load())
	require.True(t, peer.hasActiveChannels())

	// The pending entry must have been removed from the map.
	_, found := peer.activeChannels.Load(pendingID)
	require.False(t, found)

	// Drain the request error channel so the test leaves no loose
	// ends. handleRemovePendingChannel closes the err chan via
	// defer, so we expect a closed-channel receive here.
	_, reqOk := <-errChan
	require.False(t, reqOk)

	// Finally, simulate WipeChannel's decrement path directly via
	// LoadAndDelete. We cannot call WipeChannel in this
	// dummy-config harness because it also calls
	// p.cfg.Switch.RemoveLink, but the counter-maintenance half of
	// WipeChannel is exactly the LoadAndDelete + conditional Add(-1)
	// we exercise here.
	prev, loaded := peer.activeChannels.LoadAndDelete(activeID)
	require.True(t, loaded)
	require.NotNil(t, prev)
	peer.numActiveChans.Add(-1)

	require.False(t, peer.hasActiveChannels())
	require.Equal(t, int32(0), peer.numActiveChans.Load())
}

// rbfGateAuxCloser is an aux closer stub that only answers the RBF close
// support query.
type rbfGateAuxCloser struct {
	chancloser.AuxChanCloser

	supported bool
}

func (r *rbfGateAuxCloser) SupportsRbfClose(lnwire.ChannelID,
	route.Vertex) bool {

	return r.supported
}

// TestRbfCoopCloseAllowed asserts that the per-channel RBF coop close
// predicate requires both peers to have negotiated the RBF coop close
// feature, and for aux channels (channel types carrying a tapscript root)
// additionally requires an aux closer that supports the RBF flow for the
// channel.
func TestRbfCoopCloseAllowed(t *testing.T) {
	t.Parallel()

	newPeer := func(local, remote *lnwire.RawFeatureVector,
		auxCloser fn.Option[chancloser.AuxChanCloser]) *Brontide {

		return &Brontide{
			cfg: Config{
				Features: lnwire.NewFeatureVector(
					local, lnwire.Features,
				),
				AuxChanCloser: auxCloser,
			},
			remoteFeatures: lnwire.NewFeatureVector(
				remote, lnwire.Features,
			),
		}
	}

	var (
		noAux    = fn.None[chancloser.AuxChanCloser]()
		auxNoRbf = fn.Some[chancloser.AuxChanCloser](
			&rbfGateAuxCloser{supported: false},
		)
		auxRbf = fn.Some[chancloser.AuxChanCloser](
			&rbfGateAuxCloser{supported: true},
		)
	)

	var (
		noBits = lnwire.NewRawFeatureVector()
		rbfBit = lnwire.NewRawFeatureVector(
			lnwire.RbfCoopCloseOptional,
		)
		stagingBit = lnwire.NewRawFeatureVector(
			lnwire.RbfCoopCloseOptionalStaging,
		)

		overlayChan = chanstate.SimpleTaprootFeatureBit |
			chanstate.TapscriptRootBit
	)

	tests := []struct {
		name     string
		peer     *Brontide
		chanType chanstate.ChannelType
		allowed  bool
	}{
		{
			name:     "both signal, plain channel",
			peer:     newPeer(rbfBit, rbfBit, noAux),
			chanType: chanstate.SingleFunderTweaklessBit,
			allowed:  true,
		},
		{
			name:     "both signal staging, plain channel",
			peer:     newPeer(stagingBit, stagingBit, noAux),
			chanType: chanstate.SingleFunderTweaklessBit,
			allowed:  false,
		},
		{
			name:     "local staging, remote final, plain channel",
			peer:     newPeer(stagingBit, rbfBit, noAux),
			chanType: chanstate.SingleFunderTweaklessBit,
			allowed:  false,
		},
		{
			name:     "both signal, simple taproot channel",
			peer:     newPeer(rbfBit, rbfBit, noAux),
			chanType: chanstate.SimpleTaprootFeatureBit,
			allowed:  true,
		},
		{
			name:     "both signal, aux channel, no aux closer",
			peer:     newPeer(rbfBit, rbfBit, noAux),
			chanType: overlayChan,
			allowed:  false,
		},
		{
			name:     "both signal, aux channel, closer w/o rbf",
			peer:     newPeer(rbfBit, rbfBit, auxNoRbf),
			chanType: overlayChan,
			allowed:  false,
		},
		{
			name:     "both signal, aux channel, aux closer w/ rbf",
			peer:     newPeer(rbfBit, rbfBit, auxRbf),
			chanType: overlayChan,
			allowed:  true,
		},
		{
			name:     "plain channel, aux closer w/o rbf",
			peer:     newPeer(rbfBit, rbfBit, auxNoRbf),
			chanType: chanstate.SimpleTaprootFeatureBit,
			allowed:  true,
		},
		{
			name:     "only local signals, plain channel",
			peer:     newPeer(rbfBit, noBits, noAux),
			chanType: chanstate.SingleFunderTweaklessBit,
			allowed:  false,
		},
		{
			name:     "only local signals, aux channel, rbf",
			peer:     newPeer(rbfBit, noBits, auxRbf),
			chanType: overlayChan,
			allowed:  false,
		},
		{
			name:     "neither signals, aux channel, rbf",
			peer:     newPeer(noBits, noBits, auxRbf),
			chanType: overlayChan,
			allowed:  false,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			chanID := lnwire.NewChanIDFromOutPoint(wire.OutPoint{})
			require.Equal(
				t, test.allowed,
				test.peer.rbfCoopCloseAllowed(
					chanID, test.chanType,
				),
			)
		})
	}
}

// TestRestartLegacyOverlayClose keeps the original close on chain when
// both peers gain support for RBF cooperative close.
func TestRestartLegacyOverlayClose(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	channel := harness.channel
	state := channel.State()
	state.ChanType |= chanstate.SimpleTaprootFeatureBit |
		chanstate.TapscriptRootBit

	script := genScript(t, p2wshAddress)
	require.NoError(t, state.MarkShutdownSent(
		channeldb.NewShutdownInfo(script, true),
	))
	closeTx := wire.NewMsgTx(2)
	chanPoint := channel.ChannelPoint()
	closeTx.AddTxIn(wire.NewTxIn(&chanPoint, nil, nil))
	closeTx.AddTxOut(wire.NewTxOut(1000, script))
	require.NoError(t, state.MarkCoopBroadcasted(closeTx, lntypes.Local))

	cfg := harness.peer.cfg
	bits := lnwire.NewRawFeatureVector(lnwire.RbfCoopCloseOptional)
	cfg.Features = lnwire.NewFeatureVector(bits, lnwire.Features)
	cfg.AuxChanCloser = fn.Some[chancloser.AuxChanCloser](
		&rbfGateAuxCloser{supported: true},
	)
	peer := NewBrontide(cfg)
	peer.remoteFeatures = cfg.Features

	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
	require.True(t, peer.rbfCoopCloseAllowed(chanID, state.ChanType))
	shutdown, err := peer.restartCoopClose(channel)
	require.NoError(t, err)
	require.Nil(t, shutdown)

	_, hasCloser := peer.activeChanCloses.Load(chanID)
	require.False(t, hasCloser)
	storedTx, err := state.BroadcastedCooperative()
	require.NoError(t, err)
	require.Equal(t, closeTx.TxHash(), storedTx.TxHash())
}

// TestReconnectSkipsUnsupportedOverlayClose checks that a peer can reconnect
// and resume its other channels even if it can no longer resume an RBF close.
func TestReconnectSkipsUnsupportedOverlayClose(t *testing.T) {
	t.Parallel()

	closing, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	closingState := closing.channel.State()
	closingState.ChanType |= chanstate.TapscriptRootBit
	shutdown := channeldb.NewShutdownInfo(genScript(t, p2wshAddress), true)
	shutdown.Rbf.Val = true
	require.NoError(t, closingState.MarkShutdownSent(shutdown))

	pending, err := createTestPeerWithChannel(
		t, func(alice, bob *chanstate.OpenChannel) {
			alice.IsPending = true
			bob.IsPending = true
			alice.FundingOutpoint.Index++
			bob.FundingOutpoint.Index++
		},
	)
	require.NoError(t, err)
	pendingState := pending.channel.State()

	signer := input.NewMockSigner(
		[]*btcec.PrivateKey{closing.privKey, pending.privKey}, nil,
	)
	sigPool := lnwallet.NewSigPool(1, signer)
	require.NoError(t, sigPool.Start())
	t.Cleanup(func() {
		require.NoError(t, sigPool.Stop())
	})

	cfg := closing.peer.cfg
	cfg.Signer = signer
	cfg.SigPool = sigPool
	cfg.ChannelGraph = graphdb.MakeTestGraph(t)
	reconnected := NewBrontide(cfg)
	reconnected.remoteFeatures = lnwire.EmptyFeatureVector()

	msgs, err := reconnected.loadActiveChannels(
		[]*chanstate.OpenChannel{closingState, pendingState},
	)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	wantSync, err := pendingState.ChanSyncMsg()
	require.NoError(t, err)
	require.Equal(t, wantSync, msgs[0])

	closingID := lnwire.NewChanIDFromOutPoint(closingState.FundingOutpoint)
	_, hasCloser := reconnected.activeChanCloses.Load(closingID)
	require.False(t, hasCloser)
	_, active := reconnected.activeChannels.Load(closingID)
	require.False(t, active)
}

// TestObserveRbfCloseOrdering suppresses success after another path claims
// the caller.
func TestObserveRbfCloseOrdering(t *testing.T) {
	t.Parallel()
	t.Run("a claimed caller is not told twice", func(t *testing.T) {
		t.Parallel()

		harness, err := createTestPeerWithChannel(t, noUpdate)
		require.NoError(t, err)

		var (
			alicePeer = harness.peer
			bobChan   = harness.channel
		)

		chanPoint := bobChan.ChannelPoint()
		chanID := lnwire.NewChanIDFromOutPoint(chanPoint)

		useTestCloseRouter(t, alicePeer)

		rbfCloser := initTestRbfCloser(t, alicePeer, bobChan)
		alicePeer.activeChanCloses.Store(
			chanID, makeRbfCloser(rbfCloser),
		)

		closeReq := newTestCloseRequest(&chanPoint, 5)
		alicePeer.activeCloseReqs.add(chanID, closeReq)
		stateSub := rbfCloser.RegisterStateEvents()

		alicePeer.cg.WgAdd(1)
		go func() {
			defer alicePeer.cg.WgDone()

			alicePeer.observeRbfCloseUpdates(
				rbfCloser, closeReq, stateSub,
			)
		}()
		alicePeer.abortRemainingCloseReqs(
			chanID, ErrCoopCloseAbortedByLinkFailure,
		)

		rbfCloser.SendEvent(t.Context(), &chancloser.SpendEvent{
			Tx: wire.NewMsgTx(1),
		})
		err = wait.NoError(func() error {
			_, found := alicePeer.activeChanCloses.Load(chanID)
			if found {
				return fmt.Errorf("closer was not retired")
			}

			return nil
		}, timeout)
		require.NoError(t, err)
		select {
		case update := <-closeReq.Updates:
			t.Fatalf("caller was told twice: %v", update)

		case <-time.After(shortTimeout):
		}
		select {
		case err := <-closeReq.ErrChan(t.Context()):
			require.ErrorIs(
				t, err, ErrCoopCloseAbortedByLinkFailure,
			)

		case <-time.After(timeout):
			t.Fatal("caller was not told the close ended")
		}
	})
}

// TestCloseReqRegistryOverlappingCallers answers both callers on one channel.
func TestCloseReqRegistryOverlappingCallers(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	var (
		alicePeer = harness.peer
		bobChan   = harness.channel
	)

	chanPoint := bobChan.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)

	useTestCloseRouter(t, alicePeer)

	rbfCloser := initTestRbfCloser(t, alicePeer, bobChan)
	alicePeer.activeChanCloses.Store(chanID, makeRbfCloser(rbfCloser))
	first := newTestCloseRequest(&chanPoint, 5)
	second := newTestCloseRequest(&chanPoint, 5)
	alicePeer.activeCloseReqs.add(chanID, first)
	alicePeer.activeCloseReqs.add(chanID, second)

	stateSub := rbfCloser.RegisterStateEvents()

	alicePeer.cg.WgAdd(1)
	go func() {
		defer alicePeer.cg.WgDone()

		alicePeer.observeRbfCloseUpdates(rbfCloser, first, stateSub)
	}()

	rbfCloser.SendEvent(t.Context(), &chancloser.SpendEvent{
		Tx: wire.NewMsgTx(1),
	})
	for i, req := range []*htlcswitch.ChanClose{first, second} {
		select {
		case update := <-req.Updates:
			closeUpdate, ok := update.(*ChannelCloseUpdate)
			require.True(t, ok, "expected a close update, got %T",
				update)
			require.True(t, closeUpdate.Success)

		case <-time.After(timeout):
			t.Fatalf("caller %d was not told the close ended", i)
		}
		select {
		case err := <-req.ErrChan(t.Context()):
			t.Fatalf("caller %d was told the close failed: %v",
				i, err)

		case <-time.After(shortTimeout):
		}

		require.True(t, req.Err.Complete(fn.Ok[error](nil)) == false,
			"caller %d's request was left unresolved", i)
	}
	require.Nil(t, alicePeer.activeCloseReqs.peek(chanID))
}

// TestCloseBreachAnswersCloseCaller resolves the incoming breach request.
func TestCloseBreachAnswersCloseCaller(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	var (
		alicePeer = harness.peer
		bobChan   = harness.channel
	)

	chanPoint := bobChan.ChannelPoint()

	closeReq := newTestCloseRequest(&chanPoint, 1)
	closeReq.CloseType = contractcourt.CloseBreach
	alicePeer.handleLocalCloseReq(closeReq)

	select {
	case err := <-closeReq.ErrChan(t.Context()):
		require.ErrorIs(t, err, ErrCoopCloseAbortedByBreach)

	case <-time.After(timeout):
		t.Fatal("caller was not told the close ended")
	}
}

// TestCloseBreachAnswersWaitingCaller reports the breach to an existing
// caller.
func TestCloseBreachAnswersWaitingCaller(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	var (
		alicePeer  = harness.peer
		bobChan    = harness.channel
		mockSwitch = harness.mockSwitch
	)
	chanPoint := bobChan.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
	mockSwitch.links = append(
		mockSwitch.links, newMockUpdateHandler(chanID),
	)
	coopReq := newTestCloseRequest(&chanPoint, 1)
	coopReq.CloseType = contractcourt.CloseRegular
	coopReq.TargetFeePerKw = 12500
	alicePeer.localCloseChanReqs <- coopReq

	select {
	case out := <-alicePeer.outgoingQueue:
		_, ok := out.msg.(*lnwire.Shutdown)
		require.True(t, ok, "expected Shutdown, got %T", out.msg)

	case <-time.After(timeout):
		t.Fatal("peer did not send Shutdown")
	}
	_, closerLive := alicePeer.activeChanCloses.Load(chanID)
	require.True(t, closerLive)
	alicePeer.localCloseChanReqs <- &htlcswitch.ChanClose{
		CloseType: contractcourt.CloseBreach,
		ChanPoint: &chanPoint,
		Updates:   make(chan interface{}, 1),
		Err:       actor.NewPromise[error](),
	}
	select {
	case err := <-coopReq.ErrChan(t.Context()):
		require.ErrorIs(t, err, ErrCoopCloseAbortedByBreach)

	case <-time.After(timeout):
		t.Fatal("the waiting caller was not answered when the " +
			"channel was breached")
	}
}

// TestRbfCloseSuccessThenRetireAnswersOnce keeps retirement from
// contradicting success.
func TestRbfCloseSuccessThenRetireAnswersOnce(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	alicePeer := harness.peer
	chanPoint := harness.channel.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
	reqCtx, cancelReq := context.WithCancel(t.Context())
	defer cancelReq()

	req := newTestCloseRequest(&chanPoint, 0)
	req.Ctx = reqCtx
	alicePeer.activeCloseReqs.add(chanID, req)
	var closingTxid chainhash.Hash
	// The unread, unbuffered update keeps delivery behind the recheck.
	alicePeer.reportRbfCloseSuccess(chanID, closingTxid)

	alicePeer.claimAndAnswerRetiredCaller(chanID, req)
	select {
	case update := <-req.Updates:
		closeUpdate, ok := update.(*ChannelCloseUpdate)
		require.True(t, ok, "expected a close update, got %T", update)
		require.True(t, closeUpdate.Success)

	case <-time.After(timeout):
		t.Fatal("the caller was not told the close ended")
	}
	select {
	case err := <-req.ErrChan(t.Context()):
		t.Fatalf("a caller the close reached was told it was "+
			"aborted: %v", err)

	case <-time.After(shortTimeout):
	}

	require.Nil(t, alicePeer.activeCloseReqs.peek(chanID))
}

// TestRbfCloseErrThenSuccess delivers success only to callers not already
// answered.
func TestRbfCloseErrThenSuccess(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	alicePeer := harness.peer
	chanPoint := harness.channel.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
	failed := newTestCloseRequest(&chanPoint, 5)
	waiting := newTestCloseRequest(&chanPoint, 5)
	alicePeer.activeCloseReqs.add(chanID, failed)
	alicePeer.activeCloseReqs.add(chanID, waiting)

	closeErr := errors.New("unable to pay for the closing fee")
	alicePeer.reportRbfCloseErr(failed, closeErr)

	select {
	case err := <-failed.ErrChan(t.Context()):
		require.ErrorIs(t, err, closeErr)

	case <-time.After(timeout):
		t.Fatal("the failed caller was not told")
	}
	var closingTxid chainhash.Hash
	alicePeer.reportRbfCloseSuccess(chanID, closingTxid)
	select {
	case update := <-failed.Updates:
		t.Fatalf("caller that failed was told the close succeeded: %v",
			update)

	case <-time.After(shortTimeout):
	}
	select {
	case update := <-waiting.Updates:
		closeUpdate, ok := update.(*ChannelCloseUpdate)
		require.True(t, ok, "expected a close update, got %T", update)
		require.True(t, closeUpdate.Success)

	case <-time.After(timeout):
		t.Fatal("the waiting caller was not told the close ended")
	}
	require.Nil(t, alicePeer.activeCloseReqs.peek(chanID))
}

// TestLegacyCloseAbortBeatsConfirmingClose checks both claim orderings and
// cancellation.
func TestLegacyCloseAbortBeatsConfirmingClose(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	chanPoint := harness.channel.ChannelPoint()
	aborted := newTestCloseRequest(&chanPoint, 5)
	aborted.CompleteErr(ErrCoopCloseAbortedByLinkFailure)
	var closingTxid chainhash.Hash
	claimAndReportLegacyCloseSuccess(aborted, &ChannelCloseUpdate{
		ClosingTxid: closingTxid[:],
		Success:     true,
	})

	select {
	case update := <-aborted.Updates:
		t.Fatalf("an aborted close was also reported as successful: %v",
			update)

	case <-time.After(shortTimeout):
	}
	select {
	case err := <-aborted.ErrChan(t.Context()):
		require.ErrorIs(t, err, ErrCoopCloseAbortedByLinkFailure)

	case <-time.After(timeout):
		t.Fatal("the aborted caller was not told")
	}
	confirmed := newTestCloseRequest(&chanPoint, 5)
	claimAndReportLegacyCloseSuccess(confirmed, &ChannelCloseUpdate{
		ClosingTxid: closingTxid[:],
		Success:     true,
	})

	select {
	case update := <-confirmed.Updates:
		closeUpdate, ok := update.(*ChannelCloseUpdate)
		require.True(t, ok, "expected a close update, got %T", update)
		require.True(t, closeUpdate.Success)

	case <-time.After(timeout):
		t.Fatal("a confirmed close was not reported to its caller")
	}
	select {
	case err := <-confirmed.ErrChan(t.Context()):
		t.Fatalf("a successful close reported an error: %v", err)

	case <-time.After(shortTimeout):
	}
	abandonedCtx, cancelAbandoned := context.WithCancel(t.Context())
	cancelAbandoned()

	abandoned := newTestCloseRequest(&chanPoint, 0)
	abandoned.Ctx = abandonedCtx
	claimAndReportLegacyCloseSuccess(abandoned, &ChannelCloseUpdate{
		ClosingTxid: closingTxid[:],
		Success:     true,
	})

	select {
	case update := <-abandoned.Updates:
		t.Fatalf("a caller that stopped waiting was told: %v", update)

	case <-time.After(shortTimeout):
	}
}

// TestRbfCloseSuccessSurvivesShutdown delivers success after peer shutdown.
func TestRbfCloseSuccessSurvivesShutdown(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	alicePeer := harness.peer
	chanPoint := harness.channel.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)

	closeReq := newTestCloseRequest(&chanPoint, 0)
	alicePeer.activeCloseReqs.add(chanID, closeReq)
	alicePeer.cg.Quit()

	var closingTxid chainhash.Hash

	reported := make(chan struct{})
	go func() {
		defer close(reported)

		alicePeer.reportRbfCloseSuccess(chanID, closingTxid)
	}()
	select {
	case <-reported:

	case <-time.After(timeout):
		t.Fatal("reporting a confirmed close waited on a caller that " +
			"was not reading")
	}
	select {
	case update := <-closeReq.Updates:
		closeUpdate, ok := update.(*ChannelCloseUpdate)
		require.True(t, ok, "expected a close update, got %T", update)
		require.True(t, closeUpdate.Success)

	case <-time.After(timeout):
		t.Fatal("a confirmed close was never reported")
	}
	select {
	case err := <-closeReq.ErrChan(t.Context()):
		t.Fatalf("a successful close was reported as failed: %v", err)

	case <-time.After(shortTimeout):
	}
}

// TestRbfCloseSuccessHeadOfLineBlocking isolates callers with full update
// buffers.
func TestRbfCloseSuccessHeadOfLineBlocking(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	alicePeer := harness.peer
	chanPoint := harness.channel.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)
	blockedCtx, cancelBlocked := context.WithCancel(t.Context())
	defer cancelBlocked()

	blocked := newTestCloseRequest(&chanPoint, 3)
	blocked.Ctx = blockedCtx
	for range cap(blocked.Updates) {
		blocked.Updates <- &PendingUpdate{}
	}
	waiting := newTestCloseRequest(&chanPoint, 3)

	alicePeer.activeCloseReqs.add(chanID, blocked)
	alicePeer.activeCloseReqs.add(chanID, waiting)

	var closingTxid chainhash.Hash

	done := make(chan struct{})
	go func() {
		defer close(done)

		alicePeer.reportRbfCloseSuccess(chanID, closingTxid)
	}()
	select {
	case <-done:

	case <-time.After(timeout):
		t.Fatal("reporting a close blocked on a caller that stopped " +
			"reading")
	}
	select {
	case update := <-waiting.Updates:
		closeUpdate, ok := update.(*ChannelCloseUpdate)
		require.True(t, ok, "expected a close update, got %T", update)
		require.True(t, closeUpdate.Success)

	case <-time.After(timeout):
		t.Fatal("the caller that was still reading was not told the " +
			"close ended")
	}
	require.Nil(t, alicePeer.activeCloseReqs.peek(chanID))
}

// TestRbfCloseCancelReleasesOnlyItsCaller preserves the other registered
// caller.
func TestRbfCloseCancelReleasesOnlyItsCaller(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)

	var (
		alicePeer = harness.peer
		bobChan   = harness.channel
	)

	chanPoint := bobChan.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)

	useTestCloseRouter(t, alicePeer)

	rbfCloser := initTestRbfCloser(t, alicePeer, bobChan)
	alicePeer.activeChanCloses.Store(
		chanID, makeRbfCloser(rbfCloser),
	)
	cancelledCtx, cancel := context.WithCancel(t.Context())
	cancelled := newTestCloseRequest(&chanPoint, 5)
	cancelled.Ctx = cancelledCtx
	alicePeer.activeCloseReqs.add(chanID, cancelled)
	waiting := newTestCloseRequest(&chanPoint, 5)
	// Register both callers before cancelling either one.
	alicePeer.activeCloseReqs.add(chanID, waiting)

	stateSub := rbfCloser.RegisterStateEvents()

	alicePeer.cg.WgAdd(1)
	observerDone := make(chan struct{})
	go func() {
		defer alicePeer.cg.WgDone()
		defer close(observerDone)

		alicePeer.observeRbfCloseUpdates(
			rbfCloser, cancelled, stateSub,
		)
	}()
	cancel()

	select {
	case <-observerDone:

	case <-time.After(timeout):
		t.Fatal("the observer did not give up a cancelled caller")
	}
	require.Nil(t, alicePeer.activeCloseReqs.takeIf(chanID, cancelled))
	require.NotNil(t, alicePeer.activeCloseReqs.peek(chanID))

	var closingTxid chainhash.Hash
	alicePeer.reportRbfCloseSuccess(chanID, closingTxid)

	select {
	case update := <-waiting.Updates:
		closeUpdate, ok := update.(*ChannelCloseUpdate)
		require.True(t, ok, "expected a close update, got %T", update)
		require.True(t, closeUpdate.Success)

	case <-time.After(timeout):
		t.Fatal("the waiting caller was not told the close ended")
	}
	select {
	case update := <-cancelled.Updates:
		t.Fatalf("a cancelled caller was told: %v", update)

	case <-time.After(shortTimeout):
	}
}

// TestPendingChannelReestablishOnReconnect verifies that a remembered pending
// channel participates in state synchronization after a reconnect.
//
// BOLT 2, Message Retransmission, does not mention confirmation:
//
//	A funding node, upon disconnection, if it has broadcast the funding
//	transaction: MUST remember the channel for reconnection.
//
//	A node, upon reconnection (unless the channel is in an error state):
//	MUST transmit channel_reestablish for each channel.
//
// The fixture is that funding node. loadActiveChannels must return the
// channel_reestablish that Start writes and record the handoff to the link
// created after confirmation.
func TestPendingChannelReestablishOnReconnect(t *testing.T) {
	t.Parallel()

	harness, err := createTestPeerWithChannel(
		t, func(alice, bob *chanstate.OpenChannel) {
			// SyncPending writes the caller's pending bit. The
			// funding transaction is already set on the initiator,
			// which is the "has broadcast" case above.
			alice.IsPending = true
			bob.IsPending = true
		},
	)
	require.NoError(t, err)

	peer := harness.peer

	signer := input.NewMockSigner(
		[]*btcec.PrivateKey{harness.privKey}, nil,
	)
	sigPool := lnwallet.NewSigPool(1, signer)
	require.NoError(t, sigPool.Start())
	t.Cleanup(func() {
		require.NoError(t, sigPool.Stop())
	})

	peer.cfg.Signer = signer
	peer.cfg.SigPool = sigPool
	peer.cfg.ChannelGraph = graphdb.MakeTestGraph(t)

	// Same query Start uses before loadActiveChannels.
	channels, err := peer.cfg.ChannelDB.FetchOpenChannels(
		peer.cfg.Addr.IdentityKey,
	)
	require.NoError(t, err)
	require.Len(t, channels, 1)

	// These three fields are the BOLT 2 precondition, not a local
	// policy. Confirmation is not one of them.
	dbChan := channels[0]
	require.True(t, dbChan.IsInitiator, "funding node")
	require.NotNil(t, dbChan.FundingTxn, "funding tx was broadcast")
	require.True(t, dbChan.IsPending, "funding tx is unconfirmed")

	// Build the message expected from the pending channel.
	want, err := dbChan.ChanSyncMsg()
	require.NoError(t, err)

	msgs, err := peer.loadActiveChannels(channels)
	require.NoError(t, err)

	var found bool
	for _, msg := range msgs {
		got, ok := msg.(*lnwire.ChannelReestablish)
		if !ok || got.ChanID != want.ChanID {
			continue
		}

		found = true
		_, sent := peer.chanSyncSent.Load(want.ChanID)
		require.True(t, sent, "later link must not send a second "+
			"channel_reestablish on this connection")

		break
	}

	require.True(t, found, "funding node remembered pending channel %v "+
		"but did not transmit channel_reestablish (BOLT 2, Message "+
		"Retransmission)", want.ChanID)
}

// newTestCloseRequest allocates the channels used by a close caller.
func newTestCloseRequest(point *wire.OutPoint,
	buffer int) *htlcswitch.ChanClose {

	return &htlcswitch.ChanClose{
		ChanPoint: point,
		Updates:   make(chan interface{}, buffer),
		Err:       actor.NewPromise[error](),
	}
}

// useTestCloseRouter installs a shared router and arranges its cleanup.
func useTestCloseRouter(t *testing.T, p *Brontide) {
	t.Helper()
	router := msgmux.NewMultiMsgRouter()
	router.Start(t.Context())
	t.Cleanup(router.Stop)
	p.msgRouter = fn.Some[msgmux.Router](router)
	p.globalMsgRouter = true
}

// rbfIssueFeeEstimator records the fee rate of every offer the closer builds,
// and keeps the local balance too small to sign one.
type rbfIssueFeeEstimator struct {
	fees chan chainfee.SatPerKWeight
}

func (f *rbfIssueFeeEstimator) EstimateFee(_ channeldb.ChannelType,
	_, _ *wire.TxOut, _ []*wire.TxOut,
	fee chainfee.SatPerKWeight) btcutil.Amount {

	f.fees <- fee
	return 1000
}

type rbfIssueObserver struct {
	chancloser.ChanStateObserver
}

func (*rbfIssueObserver) FinalBalances() fn.Option[chancloser.ShutdownBalances] { //nolint:ll
	return fn.None[chancloser.ShutdownBalances]()
}

func (*rbfIssueObserver) DisableIncomingAdds() error {
	return nil
}

// startIssueRbfMachine starts an RBF closer in the given state and stores it
// as the peer's closer for the channel.
func startIssueRbfMachine(t *testing.T, p *Brontide, point wire.OutPoint,
	initial chancloser.RbfState, fees *rbfIssueFeeEstimator,
) *chancloser.RbfChanCloser {

	t.Helper()
	machine := protofsm.NewStateMachine(chancloser.RbfChanCloserCfg{
		InitialState: initial,
		Env: &chancloser.Environment{
			ChainParams:    p.cfg.Wallet.Cfg.NetParams,
			ChanPoint:      point,
			ChanObserver:   &rbfIssueObserver{},
			FeeEstimator:   fees,
			DefaultFeeRate: 1,
		},
	})
	machine.Start(t.Context())
	t.Cleanup(machine.Stop)
	p.activeChanCloses.Store(
		lnwire.NewChanIDFromOutPoint(point), makeRbfCloser(&machine),
	)

	return &machine
}

// newIssueBump returns a CloseChannel fee bump request to 5000 sat/kw.
func newIssueBump(ctx context.Context,
	point *wire.OutPoint) *htlcswitch.ChanClose {

	req := newTestCloseRequest(point, 10)
	req.Ctx = ctx
	req.CloseType = contractcourt.CloseRegular
	req.TargetFeePerKw = 5000

	return req
}

func newIssueTerms(t *testing.T) *chancloser.CloseChannelTerms {
	return &chancloser.CloseChannelTerms{
		ShutdownScripts: chancloser.ShutdownScripts{
			LocalDeliveryScript:  genScript(t, p2wshAddress),
			RemoteDeliveryScript: genScript(t, p2wshAddress),
		},
	}
}

func newIssueNegotiation(t *testing.T,
	local chancloser.AsymmetricPeerState) *chancloser.ClosingNegotiation {

	terms := newIssueTerms(t)

	return &chancloser.ClosingNegotiation{
		PeerState: lntypes.Dual[chancloser.AsymmetricPeerState]{
			Local: local,
			Remote: &chancloser.RemoteCloseStart{
				CloseChannelTerms: terms,
			},
		},
		CloseChannelTerms: terms,
	}
}

func enableTestRbfClose(t *testing.T, p *Brontide, h *peerTestCtx) {
	t.Helper()
	rbfBits := lnwire.NewRawFeatureVector(lnwire.RbfCoopCloseOptional)
	p.cfg.Features = lnwire.NewFeatureVector(rbfBits, lnwire.Features)
	p.remoteFeatures = lnwire.NewFeatureVector(rbfBits, lnwire.Features)
	chanID := lnwire.NewChanIDFromOutPoint(h.channel.ChannelPoint())
	require.True(t, p.rbfCoopCloseAllowed(chanID, h.channel.ChanType()))
}

func requireCloseReqTaken(t *testing.T, p *Brontide, req *htlcswitch.ChanClose,
	msg string) {

	t.Helper()
	taken := make(chan struct{})
	go func() {
		p.HandleLocalCloseChanReqs(req)
		close(taken)
	}()
	select {
	case <-taken:
	case <-time.After(timeout):
		t.Fatalf("%s: the channel manager did not take a second "+
			"close request within %v", msg, timeout)
	}
}

func requireFeeOffered(t *testing.T, fees *rbfIssueFeeEstimator,
	want chainfee.SatPerKWeight) {

	t.Helper()
	var seen []chainfee.SatPerKWeight
	deadline := time.After(timeout)
	for {
		select {
		case fee := <-fees.fees:
			if fee == want {
				return
			}
			seen = append(seen, fee)

		case <-deadline:
			t.Fatalf("no offer at the requested %v within %v; "+
				"offers built: %v", want, timeout, seen)
		}
	}
}

// TestRbfBumpDuringRestoredShutdown verifies that a fee bump arriving while a
// close is in ShutdownPending is buffered and evaluated once shutdown finishes.
func TestRbfBumpDuringRestoredShutdown(t *testing.T) {
	t.Parallel()

	h, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)
	p := h.peer
	point := h.channel.ChannelPoint()
	fees := &rbfIssueFeeEstimator{
		fees: make(chan chainfee.SatPerKWeight, 4),
	}
	scripts := newIssueTerms(t).ShutdownScripts
	machine := startIssueRbfMachine(
		t, p, point, &chancloser.ShutdownPending{
			ShutdownScripts: scripts,
			IdealFeeRate:    fn.Some(chainfee.SatPerVByte(1)),
		}, fees,
	)

	req := newIssueBump(t.Context(), &point)
	require.NoError(t, p.startRbfChanCloser(newRPCShutdownInit(req), point))

	// The peer's Shutdown arrives and the channel flushes with zero local
	// balance, so the buffered bump should produce ErrStateCantPayForFee.
	machine.SendEvent(t.Context(), &chancloser.ShutdownReceived{
		ShutdownScript: genScript(t, p2wshAddress),
	})
	machine.SendEvent(t.Context(), &chancloser.ChannelFlushed{
		ShutdownBalances: chancloser.ShutdownBalances{
			RemoteBalance: 10_000_000,
		},
	})

	requireFeeOffered(t, fees, req.TargetFeePerKw)

	select {
	case err := <-req.ErrChan(t.Context()):
		require.ErrorContains(t, err, "cannot pay for fee")
	case <-time.After(timeout):
		t.Fatal("caller did not receive unpayable-fee error")
	}
}

// TestRbfBumpWaitKeepsChannelManagerFree verifies that a fee bump while Local
// is in LocalOfferSent never blocks the peer's channelManager goroutine.
func TestRbfBumpWaitKeepsChannelManagerFree(t *testing.T) {
	t.Parallel()

	h, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)
	p := h.peer
	point := h.channel.ChannelPoint()
	enableTestRbfClose(t, p, h)
	fees := &rbfIssueFeeEstimator{
		fees: make(chan chainfee.SatPerKWeight, 4),
	}
	startIssueRbfMachine(t, p, point, newIssueNegotiation(t,
		&chancloser.LocalOfferSent{CloseChannelTerms: newIssueTerms(t)},
	), fees)
	t.Cleanup(func() { p.Disconnect(context.Canceled) })

	p.HandleLocalCloseChanReqs(newIssueBump(t.Context(), &point))
	requireCloseReqTaken(
		t, p, newIssueBump(t.Context(), &point), "bump waiting",
	)
}

// TestRbfBumpWaitEndsOnCallerCancel verifies that cancelling a bump caller's
// context releases its registration and leaves channelManager responsive.
func TestRbfBumpWaitEndsOnCallerCancel(t *testing.T) {
	t.Parallel()

	h, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)
	p := h.peer
	point := h.channel.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(point)
	enableTestRbfClose(t, p, h)
	fees := &rbfIssueFeeEstimator{
		fees: make(chan chainfee.SatPerKWeight, 4),
	}
	startIssueRbfMachine(t, p, point, newIssueNegotiation(t,
		&chancloser.LocalOfferSent{CloseChannelTerms: newIssueTerms(t)},
	), fees)
	t.Cleanup(func() { p.Disconnect(context.Canceled) })

	ctx, cancel := context.WithCancel(t.Context())
	p.HandleLocalCloseChanReqs(newIssueBump(ctx, &point))
	err = wait.Predicate(func() bool {
		return p.activeCloseReqs.peek(chanID) != nil
	}, timeout)
	require.NoError(t, err)
	cancel()
	err = wait.Predicate(func() bool {
		return p.activeCloseReqs.peek(chanID) == nil
	}, timeout)
	require.NoError(t, err)

	requireCloseReqTaken(
		t, p, newIssueBump(t.Context(), &point), "caller cancelled",
	)
}

// TestRbfBumpWithoutClosePending verifies that fee bumps proceed immediately
// when Local is in CloseErr or LocalCloseStart.
func TestRbfBumpWithoutClosePending(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"CloseErr", "LocalCloseStart"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			h, err := createTestPeerWithChannel(t, noUpdate)
			require.NoError(t, err)
			p := h.peer
			point := h.channel.ChannelPoint()
			fees := &rbfIssueFeeEstimator{
				fees: make(chan chainfee.SatPerKWeight, 4),
			}
			terms := newIssueTerms(t)
			var local chancloser.AsymmetricPeerState = &chancloser.LocalCloseStart{ //nolint:ll
				CloseChannelTerms: terms,
			}
			if name == "CloseErr" {
				local = &chancloser.CloseErr{
					CloseChannelTerms: terms,
					Party:             lntypes.Local,
					ErrState: chancloser.NewErrStateCantPayForFee( //nolint:ll
						0, 1000,
					),
				}
			}
			startIssueRbfMachine(
				t, p, point, newIssueNegotiation(t, local), fees, //nolint:ll
			)
			t.Cleanup(func() { p.Disconnect(context.Canceled) })

			req := newIssueBump(t.Context(), &point)
			require.NoError(t, p.startRbfChanCloser(
				newRPCShutdownInit(req), point,
			))
			requireFeeOffered(t, fees, req.TargetFeePerKw)
		})
	}
}

// TestRbfCloseFinWipesChannelAndLink verifies that CloseFin tears down the
// closer, activeChannels entry, and switch link for both locally initiated and
// remote-initiated RBF cooperative closes.
func TestRbfCloseFinWipesChannelAndLink(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name           string
		localInitiated bool
		withLink       bool
	}{
		{
			name:           "local_initiated",
			localInitiated: true,
			withLink:       true,
		},
		{
			name:           "remote_initiated",
			localInitiated: false,
			withLink:       true,
		},
		{
			name:           "restored_no_link",
			localInitiated: false,
			withLink:       false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			harness, err := createTestPeerWithChannel(t, noUpdate)
			require.NoError(t, err)
			alicePeer := harness.peer
			bobChan := harness.channel
			chanPoint := bobChan.ChannelPoint()
			chanID := lnwire.NewChanIDFromOutPoint(chanPoint)

			removedLinks := make(chan lnwire.ChannelID, 1)
			harness.mockSwitch.removedLinks = removedLinks
			if tc.withLink {
				harness.mockSwitch.links = append(
					harness.mockSwitch.links,
					newMockUpdateHandler(chanID),
				)
			}
			useTestCloseRouter(t, alicePeer)
			rbfCloser := initTestRbfCloser(t, alicePeer, bobChan)
			t.Cleanup(func() {
				alicePeer.Disconnect(context.Canceled)
			})

			var closeReq *htlcswitch.ChanClose
			if tc.localInitiated {
				closeReq = newTestCloseRequest(&chanPoint, 5)
				alicePeer.activeCloseReqs.add(chanID, closeReq)
				stateSub := rbfCloser.RegisterStateEvents()
				alicePeer.cg.WgAdd(1)
				go func() {
					defer alicePeer.cg.WgDone()
					alicePeer.observeRbfCloseUpdates(
						rbfCloser, closeReq, stateSub,
					)
				}()
			}
			closingTx := wire.NewMsgTx(2)
			rbfCloser.SendEvent(t.Context(), &chancloser.SpendEvent{
				Tx: closingTx,
			})
			// The closer, channel, and switch link must all be
			// removed.
			err = wait.Predicate(func() bool {
				_, closerFound := alicePeer.activeChanCloses.Load( //nolint:ll
					chanID,
				)
				_, chanFound := alicePeer.activeChannels.Load( //nolint:ll
					chanID,
				)

				return !closerFound && !chanFound &&
					!rbfCloser.IsRunning()
			}, timeout)
			require.NoError(t, err)
			if tc.withLink {
				select {
				case removedID := <-removedLinks:
					require.Equal(t, chanID, removedID)
				case <-time.After(timeout):
					t.Fatal("switch link not removed")
				}
			}
			if tc.localInitiated {
				select {
				case update := <-closeReq.Updates:
					cu, ok := update.(*ChannelCloseUpdate)
					require.True(t, ok, "got %T", update)
					require.True(t, cu.Success)
					var gotHash chainhash.Hash
					copy(gotHash[:], cu.ClosingTxid)
					require.Equal(
						t, closingTx.TxHash(), gotHash,
					)
				case <-time.After(timeout):
					t.Fatal("missing close confirmation")
				}
			}
		})
	}
}

// TestRbfCloseErrDoesNotLeakOnRetry verifies that an unpayable fee bump exits
// its observer on CloseErr without later emitting a late cancellation that
// re-notifies a subsequent retry caller.
func TestRbfCloseErrDoesNotLeakOnRetry(t *testing.T) {
	t.Parallel()

	h, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)
	p := h.peer
	point := h.channel.ChannelPoint()
	fees := &rbfIssueFeeEstimator{
		fees: make(chan chainfee.SatPerKWeight, 4),
	}
	terms := newIssueTerms(t)
	terms.LocalBalance = 0
	startIssueRbfMachine(t, p, point, newIssueNegotiation(t,
		&chancloser.LocalCloseStart{CloseChannelTerms: terms},
	), fees)
	t.Cleanup(func() { p.Disconnect(context.Canceled) })

	// First bump fails with CloseErr and resolves caller 1.
	ctx1, cancel1 := context.WithCancel(t.Context())
	req1 := newIssueBump(ctx1, &point)
	require.NoError(t, p.startRbfChanCloser(
		newRPCShutdownInit(req1), point,
	))
	requireFeeOffered(t, fees, req1.TargetFeePerKw)
	select {
	case err := <-req1.ErrChan(t.Context()):
		require.ErrorContains(t, err, "cannot pay for fee")
	case <-time.After(timeout):
		t.Fatal("caller 1 did not receive unpayable-fee error")
	}

	// Register caller 2 and cancel caller 1; caller 2 must not receive
	// caller 1's stale CloseErr.
	chanID := lnwire.NewChanIDFromOutPoint(point)
	req2 := newIssueBump(t.Context(), &point)
	p.activeCloseReqs.add(chanID, req2)
	machineAny, ok := p.activeChanCloses.Load(chanID)
	require.True(t, ok)
	machineAny.WhenRight(func(m *chancloser.RbfChanCloser) {
		sub := m.RegisterStateEvents()
		p.cg.WgAdd(1)
		go func() {
			defer p.cg.WgDone()
			p.observeRbfCloseUpdates(m, req2, sub)
		}()
	})
	cancel1()
	select {
	case err := <-req2.ErrChan(t.Context()):
		t.Fatalf("caller 2 got stale err: %v", err)
	case <-time.After(shortTimeout):
	}
}

// TestRbfReportErrorAnswersCallersAndRetiresCloser verifies that when the RBF
// FSM errors out, ReportError aborts waiting RPC callers with the FSM error,
// retires the stopped closer when no active channel remains, and replaces it
// cleanly when an active channel is present.
func TestRbfReportErrorAnswersCallersAndRetiresCloser(t *testing.T) {
	t.Parallel()

	t.Run("active_channel_replaces_and_answers", func(t *testing.T) {
		t.Parallel()

		h, err := createTestPeerWithChannel(t, noUpdate)
		require.NoError(t, err)
		p := h.peer
		point := h.channel.ChannelPoint()
		chanID := lnwire.NewChanIDFromOutPoint(point)
		useTestCloseRouter(t, p)

		oldCloser := initTestRbfCloser(t, p, h.channel)
		t.Cleanup(func() { p.Disconnect(context.Canceled) })

		req := newTestCloseRequest(&point, 5)
		p.activeCloseReqs.add(chanID, req)
		stateSub := oldCloser.RegisterStateEvents()
		p.cg.WgAdd(1)
		go func() {
			defer p.cg.WgDone()
			p.observeRbfCloseUpdates(oldCloser, req, stateSub)
		}()

		fsmErr := errors.New("test fsm transition error")
		go newChanErrorReporter(chanID, p).ReportError(fsmErr)
		select {
		case out := <-p.outgoingQueue:
			_, ok := out.msg.(*lnwire.Error)
			require.True(t, ok, "expected lnwire.Error")
		case <-time.After(timeout):
			t.Fatal("expected error message on outgoingQueue")
		}
		oldCloser.Stop()

		select {
		case gotErr := <-req.ErrChan(t.Context()):
			require.ErrorIs(t, gotErr, fsmErr)
		case <-time.After(timeout):
			t.Fatal("waiting caller was not answered")
		}

		// A fresh live replacement closer should be installed.
		err = wait.Predicate(func() bool {
			cur, found := p.activeChanCloses.Load(chanID)
			if !found {
				return false
			}
			var replaced *chancloser.RbfChanCloser
			cur.WhenRight(func(c *chancloser.RbfChanCloser) { //nolint:ll
				replaced = c
			})

			return replaced != nil && replaced != oldCloser &&
				replaced.IsRunning()
		}, timeout)
		require.NoError(t, err)
	})

	t.Run("missing_channel_retires_closer", func(t *testing.T) {
		t.Parallel()

		h, err := createTestPeerWithChannel(t, noUpdate)
		require.NoError(t, err)
		p := h.peer
		point := h.channel.ChannelPoint()
		chanID := lnwire.NewChanIDFromOutPoint(point)
		useTestCloseRouter(t, p)

		oldCloser := initTestRbfCloser(t, p, h.channel)
		t.Cleanup(func() { p.Disconnect(context.Canceled) })

		p.activeChannels.Delete(chanID)
		req := newTestCloseRequest(&point, 5)
		p.activeCloseReqs.add(chanID, req)

		fsmErr := errors.New("test fsm transition error")
		go newChanErrorReporter(chanID, p).ReportError(fsmErr)
		select {
		case out := <-p.outgoingQueue:
			_, ok := out.msg.(*lnwire.Error)
			require.True(t, ok, "expected lnwire.Error")
		case <-time.After(timeout):
			t.Fatal("expected error message on outgoingQueue")
		}

		select {
		case gotErr := <-req.ErrChan(t.Context()):
			require.ErrorIs(t, gotErr, fsmErr)
		case <-time.After(timeout):
			t.Fatal("waiting caller was not answered")
		}
		_, found := p.activeChanCloses.Load(chanID)
		require.False(t, found)
		err = wait.Predicate(func() bool {
			return !oldCloser.IsRunning()
		}, timeout)
		require.NoError(t, err)
	})
}

// TestRbfIsSameLiveCloserRejectsReplacedOrStopped verifies the identity and
// liveness guard used before binding an RPC caller to an RBF closer.
func TestRbfIsSameLiveCloserRejectsReplacedOrStopped(t *testing.T) {
	t.Parallel()

	h, err := createTestPeerWithChannel(t, noUpdate)
	require.NoError(t, err)
	p := h.peer
	point := h.channel.ChannelPoint()
	chanID := lnwire.NewChanIDFromOutPoint(point)
	fees := &rbfIssueFeeEstimator{
		fees: make(chan chainfee.SatPerKWeight, 4),
	}
	t.Cleanup(func() { p.Disconnect(context.Canceled) })

	first := startIssueRbfMachine(
		t, p, point, &chancloser.ChannelActive{}, fees,
	)
	require.True(t, p.isSameLiveRbfCloser(chanID, first))

	// Stopping the same closer must fail the liveness check even while it
	// remains in activeChanCloses.
	first.Stop()
	require.False(t, p.isSameLiveRbfCloser(chanID, first))

	// Replacing the map entry with a fresh closer must reject the old one.
	second := startIssueRbfMachine(
		t, p, point, &chancloser.ChannelActive{}, fees,
	)
	require.False(t, p.isSameLiveRbfCloser(chanID, first))
	require.True(t, p.isSameLiveRbfCloser(chanID, second))
}

// TestBrontideRecordOnionDrop verifies that recordOnionDrop
// bumps exactly the counter that matches the supplied
// sentinel error and leaves every other per-reason counter
// pinned at zero.
func TestBrontideRecordOnionDrop(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		err   error
		check func(s OnionMessageStats) bool
	}{
		{
			name: "no-channel",
			err:  ErrNoChannel,
			check: func(s OnionMessageStats) bool {
				return s.DroppedNoChannel == 1 &&
					s.DroppedPeer == 0 &&
					s.DroppedFreebie == 0 &&
					s.DroppedGlobal == 0
			},
		},
		{
			name: "per-peer",
			err:  onionmessage.ErrPeerRateLimit,
			check: func(s OnionMessageStats) bool {
				return s.DroppedPeer == 1 &&
					s.DroppedNoChannel == 0 &&
					s.DroppedFreebie == 0 &&
					s.DroppedGlobal == 0
			},
		},
		{
			name: "freebie",
			err:  onionmessage.ErrFreebieRateLimit,
			check: func(s OnionMessageStats) bool {
				return s.DroppedFreebie == 1 &&
					s.DroppedNoChannel == 0 &&
					s.DroppedPeer == 0 &&
					s.DroppedGlobal == 0
			},
		},
		{
			name: "global",
			err:  onionmessage.ErrGlobalRateLimit,
			check: func(s OnionMessageStats) bool {
				return s.DroppedGlobal == 1 &&
					s.DroppedNoChannel == 0 &&
					s.DroppedPeer == 0 &&
					s.DroppedFreebie == 0
			},
		},
		{
			name: "unknown",
			err:  errors.New("unrelated error"),
			check: func(s OnionMessageStats) bool {
				return s.DroppedNoChannel == 0 &&
					s.DroppedPeer == 0 &&
					s.DroppedFreebie == 0 &&
					s.DroppedGlobal == 0
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			p := &Brontide{}
			p.recordOnionDrop(tc.err)

			snap := p.OnionStats()
			require.True(t, tc.check(snap),
				"unexpected stats: %+v", snap)

			// Byte counters remain untouched by drops.
			require.Equal(t, uint64(0), snap.BytesRecv)
			require.Equal(t, uint64(0), snap.BytesSent)
		})
	}
}

// TestBrontideOnionStatsSnapshot confirms that OnionStats
// returns the current atomic values for every field. We bump
// each counter a distinct number of times and verify the
// snapshot reflects all six values at once.
func TestBrontideOnionStatsSnapshot(t *testing.T) {
	t.Parallel()

	p := &Brontide{}

	p.onionBytesRecv.Add(1000)
	p.onionBytesSent.Add(2000)
	p.onionDroppedPeer.Add(3)
	p.onionDroppedFreebie.Add(4)
	p.onionDroppedGlobal.Add(5)
	p.onionDroppedNoChan.Add(6)

	snap := p.OnionStats()

	require.Equal(t, uint64(1000), snap.BytesRecv)
	require.Equal(t, uint64(2000), snap.BytesSent)
	require.Equal(t, uint64(3), snap.DroppedPeer)
	require.Equal(t, uint64(4), snap.DroppedFreebie)
	require.Equal(t, uint64(5), snap.DroppedGlobal)
	require.Equal(t, uint64(6), snap.DroppedNoChannel)

	// A subsequent bump should not affect the prior snapshot
	// (value-type return), but a fresh snapshot should pick it
	// up.
	p.onionBytesRecv.Add(500)
	require.Equal(t, uint64(1000), snap.BytesRecv)
	require.Equal(t, uint64(1500), p.OnionStats().BytesRecv)
}

// stubOnionActorRef is a minimal test double for onionmessage.OnionPeerActorRef
// that records every Tell delivery so readHandler tests can assert whether an
// inbound onion message reached the actor.
type stubOnionActorRef struct {
	received chan *onionmessage.Request
}

// Tell records the request on the buffered channel.
func (s *stubOnionActorRef) Tell(_ context.Context,
	msg *onionmessage.Request) {

	s.received <- msg
}

// TryTell records the request without blocking.
func (s *stubOnionActorRef) TryTell(_ context.Context,
	msg *onionmessage.Request) error {

	s.received <- msg

	return nil
}

// ID returns a fixed identifier for the test double.
func (s *stubOnionActorRef) ID() string {
	return "stub-onion-actor"
}

// Ask is unused by readHandler and satisfies actor.ActorRef.
func (s *stubOnionActorRef) Ask(_ context.Context,
	_ *onionmessage.Request) actor.Future[*onionmessage.Response] {

	return nil
}

// TryAsk is unused by readHandler and satisfies actor.ActorRef.
func (s *stubOnionActorRef) TryAsk(_ context.Context,
	_ *onionmessage.Request) actor.Future[*onionmessage.Response] {

	return nil
}

// mockTimeoutErr implements net.Error with Timeout() == true so tests can
// exercise writeHandler's timeout-retry path.
type mockTimeoutErr struct{}

func (mockTimeoutErr) Error() string   { return "write timeout" }
func (mockTimeoutErr) Timeout() bool   { return true }
func (mockTimeoutErr) Temporary() bool { return true }

// newTestOnionMessage constructs a wire-valid OnionMessage of predictable size.
func newTestOnionMessage(t *testing.T, blobLen int) *lnwire.OnionMessage {
	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	return lnwire.NewOnionMessage(privKey.PubKey(), make([]byte, blobLen))
}

// TestBrontideOnionBytesSent verifies that outbound onion message bytes are
// accounted in writeHandler only once writeMessage succeeds, survive a write
// timeout retry (where outMsg.msg is cleared to nil), ignore non-onion
// messages, and are not incremented when a write fails.
func TestBrontideOnionBytesSent(t *testing.T) {
	t.Parallel()

	t.Run("success retry and non-onion", func(t *testing.T) {
		t.Parallel()

		params := createTestPeer(t)
		peer := params.peer
		peer.queueLimits = defaultQueueLimits()

		conn := &mockQueueWriteConn{mockMessageConn: params.mockConn}
		// 1st message: normal onion message succeeds on first flush.
		// 2nd message: non-onion ping succeeds on first flush.
		// 3rd message: onion message hits one write timeout on Flush,
		// then succeeds on the retry flush (with outMsg.msg == nil, so
		// WriteMessage is only called once for it).
		conn.On("WriteMessage", mock.Anything).Return(nil).Times(3)
		conn.On("SetWriteDeadline", mock.Anything).Return(nil).Times(4)
		conn.On("Flush").Return(0, nil).Times(2)
		conn.On("Flush").Return(0, mockTimeoutErr{}).Once()
		conn.On("Flush").Return(0, nil).Once()

		peer.cfg.Conn = conn
		peer.cg.WgAdd(2)
		go peer.queueHandler()
		go peer.writeHandler()
		t.Cleanup(func() {
			peer.cg.Quit()
			peer.cg.WgWait()
		})

		msg1 := newTestOnionMessage(t, 64)
		require.NoError(t, peer.SendMessage(true, msg1))
		require.Equal(
			t, uint64(msg1.WireSize()), peer.OnionStats().BytesSent,
		)

		// A non-onion message must not change onion BytesSent.
		require.NoError(t, peer.SendMessage(true, lnwire.NewPing(4)))
		require.Equal(
			t, uint64(msg1.WireSize()), peer.OnionStats().BytesSent,
		)

		// An onion message that retries after a write timeout must be
		// counted exactly once after the retry flush succeeds.
		msg2 := newTestOnionMessage(t, 128)
		require.NoError(t, peer.SendMessage(true, msg2))
		require.Equal(
			t, uint64(msg1.WireSize()+msg2.WireSize()),
			peer.OnionStats().BytesSent,
		)

		conn.AssertExpectations(t)
	})

	t.Run("write failure does not increment", func(t *testing.T) {
		t.Parallel()

		params := createTestPeer(t)
		peer := params.peer
		peer.queueLimits = defaultQueueLimits()

		writeErr := errors.New("broken pipe")
		conn := &mockQueueWriteConn{mockMessageConn: params.mockConn}
		conn.On("WriteMessage", mock.Anything).Return(nil).Once()
		conn.On("SetWriteDeadline", mock.Anything).Return(nil).Once()
		conn.On("Flush").Return(0, writeErr).Once()

		peer.cfg.Conn = conn
		peer.cg.WgAdd(2)
		go peer.queueHandler()
		go peer.writeHandler()
		t.Cleanup(func() {
			peer.cg.Quit()
			peer.cg.WgWait()
		})

		msg := newTestOnionMessage(t, 64)
		err := peer.SendMessage(true, msg)
		require.ErrorIs(t, err, writeErr)
		require.Equal(t, uint64(0), peer.OnionStats().BytesSent)

		conn.AssertExpectations(t)
	})
}

// TestBrontideOnionBytesRecv verifies inbound onion message accounting in
// readHandler: unsolicited messages when onionActorRef is None neither inflate
// BytesRecv nor burn limiter tokens/drop counters; admitted messages with an
// actor bump BytesRecv; rejected messages bump the drop counter and leave
// BytesRecv untouched.
func TestBrontideOnionBytesRecv(t *testing.T) {
	t.Parallel()

	encodeOnion := func(t *testing.T, msg *lnwire.OnionMessage) []byte {
		var buf bytes.Buffer
		_, err := lnwire.WriteMessage(&buf, msg, 0)
		require.NoError(t, err)

		return buf.Bytes()
	}

	t.Run("no actor drops without limiter or stats", func(t *testing.T) {
		t.Parallel()

		params := createTestPeer(t)
		peer := params.peer
		peer.remoteFeatures = lnwire.EmptyFeatureVector()
		peer.onionActorRef = fn.None[onionmessage.OnionPeerActorRef]()

		limiter := acceptAll()
		peer.cfg.OnionLimiter = limiter
		peer.cfg.OnionRelayAll = true

		router := &mockMsgRouter{}
		router.On("RouteMsg", mock.Anything).Return(
			msgmux.ErrUnableToRouteMsg,
		).Once()
		peer.msgRouter = fn.Some[msgmux.Router](router)
		peer.globalMsgRouter = true

		peer.cg.WgAdd(1)
		go peer.readHandler()

		msg := newTestOnionMessage(t, 80)
		params.mockConn.readMessages <- encodeOnion(t, msg)
		close(params.mockConn.readMessages)
		peer.cg.WgWait()

		snap := peer.OnionStats()
		require.Equal(t, uint64(0), snap.BytesRecv)
		require.Equal(t, uint64(0), snap.DroppedNoChannel)
		require.Equal(t, uint64(0), snap.DroppedPeer)
		require.Equal(t, uint64(0), snap.DroppedFreebie)
		require.Equal(t, uint64(0), snap.DroppedGlobal)
		require.Equal(t, uint64(0), limiter.calls.Load())
		require.Equal(t, uint64(0), limiter.freebieCalls.Load())
		router.AssertExpectations(t)
	})

	t.Run("actor present admitted and rejected", func(t *testing.T) {
		t.Parallel()

		params := createTestPeer(t)
		peer := params.peer
		peer.remoteFeatures = lnwire.EmptyFeatureVector()

		actorSys := actor.NewActorSystem()
		t.Cleanup(func() {
			_ = actorSys.Shutdown()
		})
		peer.cfg.ActorSystem = actorSys

		stubRef := &stubOnionActorRef{
			received: make(chan *onionmessage.Request, 2),
		}
		peer.onionActorRef = fn.Some[onionmessage.OnionPeerActorRef](
			stubRef,
		)

		limiter := acceptAll()
		peer.cfg.OnionLimiter = limiter
		peer.cfg.OnionRelayAll = false
		peer.cfg.OnionFreebieEnabled = false

		router := &mockMsgRouter{}
		router.On("RouteMsg", mock.Anything).Return(
			msgmux.ErrUnableToRouteMsg,
		).Times(2)
		peer.msgRouter = fn.Some[msgmux.Router](router)
		peer.globalMsgRouter = true

		peer.cg.WgAdd(1)
		go peer.readHandler()

		// First message arrives with no active channel -> rejected.
		rejectedMsg := newTestOnionMessage(t, 48)
		params.mockConn.readMessages <- encodeOnion(t, rejectedMsg)

		// Wait until the rejection counter reflects the drop before
		// marking a channel active.
		require.Eventually(t, func() bool {
			return peer.OnionStats().DroppedNoChannel == 1
		}, timeout, 10*time.Millisecond)
		require.Equal(t, uint64(0), peer.OnionStats().BytesRecv)

		// Second message arrives after the peer has an active channel
		// -> admitted and delivered to the actor.
		peer.numActiveChans.Store(1)
		admittedMsg := newTestOnionMessage(t, 96)
		params.mockConn.readMessages <- encodeOnion(t, admittedMsg)

		_, err := fn.RecvOrTimeout(stubRef.received, timeout)
		require.NoError(t, err)

		close(params.mockConn.readMessages)
		peer.cg.WgWait()

		snap := peer.OnionStats()
		require.Equal(t, uint64(admittedMsg.WireSize()), snap.BytesRecv)
		require.Equal(t, uint64(1), snap.DroppedNoChannel)
		require.Equal(t, uint64(1), limiter.calls.Load())
		router.AssertExpectations(t)
	})
}

// mockFailingFeeEstimator wraps a chainfee.Estimator and fails
// EstimateFeePerKW with a configured error.
type mockFailingFeeEstimator struct {
	chainfee.Estimator

	err error
}

// EstimateFeePerKW returns the configured error.
func (m *mockFailingFeeEstimator) EstimateFeePerKW(
	_ uint32) (chainfee.SatPerKWeight, error) {

	return 0, m.err
}

// TestHandleCloseMsgDBErrorSuppression verifies that handleCloseMsg suppresses
// wire errors and disconnects when fetchActiveChanCloser hits a local DB
// error, and sends a generic wire error without leaking internal details for
// non-DB errors.
func TestHandleCloseMsgDBErrorSuppression(t *testing.T) {
	t.Parallel()

	dbErr := fmt.Errorf("%w: %w", sqldb.ErrRetriesExceeded,
		sqldb.MapSQLError(errors.New("ERROR: could not serialize "+
			"access due to read/write dependencies among "+
			"transactions (SQLSTATE 40001)")))

	t.Run("db_error_disconnects_without_wire_error", func(t *testing.T) {
		t.Parallel()

		h, err := createTestPeerWithChannel(t, noUpdate)
		require.NoError(t, err)
		p := h.peer
		t.Cleanup(func() { p.Disconnect(context.Canceled) })

		p.cfg.FeeEstimator = &mockFailingFeeEstimator{
			Estimator: p.cfg.FeeEstimator,
			err:       dbErr,
		}

		chanID := lnwire.NewChanIDFromOutPoint(h.channel.ChannelPoint())
		p.handleCloseMsg(&closeMsg{
			cid: chanID,
			msg: &lnwire.Shutdown{ChannelID: chanID},
		})

		// Peer must disconnect on a local DB failure.
		select {
		case <-p.QuitSignal():
		case <-time.After(timeout):
			t.Fatal("expected peer to disconnect on DB error")
		}

		// No lnwire.Error may be queued for the peer.
		select {
		case out := <-p.outgoingQueue:
			t.Fatalf("unexpected wire message sent on DB error: %T",
				out.msg)
		default:
		}
	})

	t.Run("non_db_error_sends_generic_wire_error", func(t *testing.T) {
		t.Parallel()

		h, err := createTestPeerWithChannel(t, noUpdate)
		require.NoError(t, err)
		p := h.peer
		t.Cleanup(func() { p.Disconnect(context.Canceled) })

		p.cfg.FeeEstimator = &mockFailingFeeEstimator{
			Estimator: p.cfg.FeeEstimator,
			err:       errors.New("secret fee estimator detail"),
		}

		chanID := lnwire.NewChanIDFromOutPoint(h.channel.ChannelPoint())
		go p.handleCloseMsg(&closeMsg{
			cid: chanID,
			msg: &lnwire.Shutdown{ChannelID: chanID},
		})

		select {
		case out := <-p.outgoingQueue:
			wireErr, ok := out.msg.(*lnwire.Error)
			require.True(t, ok, "expected lnwire.Error")
			require.Equal(
				t,
				lnwire.ErrorData(
					"close failed due to internal error",
				),
				wireErr.Data,
			)
		case <-time.After(timeout):
			t.Fatal("expected lnwire.Error on outgoingQueue")
		}

		select {
		case <-p.QuitSignal():
			t.Fatal("did not expect peer disconnect on non-DB err")
		default:
		}
	})
}

// TestRbfReportErrorDBErrorSuppression verifies that RBF coop close
// ReportError suppresses wire errors and disconnects on local DB errors, while
// avoiding raw internal error text leaks on non-DB errors.
func TestRbfReportErrorDBErrorSuppression(t *testing.T) {
	t.Parallel()

	dbErr := fmt.Errorf("%w: %w", sqldb.ErrRetriesExceeded,
		sqldb.MapSQLError(errors.New("ERROR: could not serialize "+
			"access due to read/write dependencies among "+
			"transactions (SQLSTATE 40001)")))

	t.Run("db_error_disconnects_without_wire_error", func(t *testing.T) {
		t.Parallel()

		h, err := createTestPeerWithChannel(t, noUpdate)
		require.NoError(t, err)
		p := h.peer
		point := h.channel.ChannelPoint()
		chanID := lnwire.NewChanIDFromOutPoint(point)
		useTestCloseRouter(t, p)

		oldCloser := initTestRbfCloser(t, p, h.channel)
		t.Cleanup(func() { p.Disconnect(context.Canceled) })

		req := newTestCloseRequest(&point, 5)
		p.activeCloseReqs.add(chanID, req)

		newChanErrorReporter(chanID, p).ReportError(dbErr)

		// Waiting RPC caller must still receive the underlying error.
		select {
		case gotErr := <-req.ErrChan(t.Context()):
			require.ErrorIs(t, gotErr, dbErr)
		case <-time.After(timeout):
			t.Fatal("waiting caller was not answered")
		}

		// Peer must disconnect and retire the closer without putting
		// an lnwire.Error on the wire.
		select {
		case <-p.QuitSignal():
		case <-time.After(timeout):
			t.Fatal("expected peer disconnect on DB error")
		}

		select {
		case out := <-p.outgoingQueue:
			t.Fatalf("unexpected wire message sent on DB error: %T",
				out.msg)
		default:
		}

		_, found := p.activeChanCloses.Load(chanID)
		require.False(t, found)

		err = wait.Predicate(func() bool {
			return !oldCloser.IsRunning()
		}, timeout)
		require.NoError(t, err)
	})

	t.Run("non_db_error_does_not_leak_raw_error", func(t *testing.T) {
		t.Parallel()

		h, err := createTestPeerWithChannel(t, noUpdate)
		require.NoError(t, err)
		p := h.peer
		point := h.channel.ChannelPoint()
		chanID := lnwire.NewChanIDFromOutPoint(point)
		useTestCloseRouter(t, p)

		oldCloser := initTestRbfCloser(t, p, h.channel)
		t.Cleanup(func() { p.Disconnect(context.Canceled) })

		req := newTestCloseRequest(&point, 5)
		p.activeCloseReqs.add(chanID, req)

		fsmErr := errors.New("raw internal state detail")
		go newChanErrorReporter(chanID, p).ReportError(fsmErr)

		select {
		case out := <-p.outgoingQueue:
			wireErr, ok := out.msg.(*lnwire.Error)
			require.True(t, ok, "expected lnwire.Error")
			require.Equal(
				t,
				lnwire.ErrorData(
					"close failed due to internal error",
				),
				wireErr.Data,
			)
		case <-time.After(timeout):
			t.Fatal("expected error message on outgoingQueue")
		}
		oldCloser.Stop()

		select {
		case gotErr := <-req.ErrChan(t.Context()):
			require.ErrorIs(t, gotErr, fsmErr)
		case <-time.After(timeout):
			t.Fatal("waiting caller was not answered")
		}
	})

	t.Run("invalid_state_transition_protocol_msg", func(t *testing.T) {
		t.Parallel()

		h, err := createTestPeerWithChannel(t, noUpdate)
		require.NoError(t, err)
		p := h.peer
		point := h.channel.ChannelPoint()
		chanID := lnwire.NewChanIDFromOutPoint(point)
		useTestCloseRouter(t, p)

		oldCloser := initTestRbfCloser(t, p, h.channel)
		t.Cleanup(func() { p.Disconnect(context.Canceled) })

		go newChanErrorReporter(chanID, p).ReportError(
			chancloser.ErrInvalidStateTransition,
		)

		select {
		case out := <-p.outgoingQueue:
			wireErr, ok := out.msg.(*lnwire.Error)
			require.True(t, ok, "expected lnwire.Error")
			require.Equal(
				t,
				lnwire.ErrorData("unexpected protocol message"),
				wireErr.Data,
			)
		case <-time.After(timeout):
			t.Fatal("expected error message on outgoingQueue")
		}
		oldCloser.Stop()
	})
}
