package chancloser

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/btcec/v2/schnorr/musig2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/mempool"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lntest/wait"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/protofsm"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

var (
	localAddr = lnwire.DeliveryAddress(append(
		[]byte{txscript.OP_1, txscript.OP_DATA_32},
		bytes.Repeat([]byte{0x01}, 32)...,
	))

	remoteAddr = lnwire.DeliveryAddress(append(
		[]byte{txscript.OP_1, txscript.OP_DATA_32},
		bytes.Repeat([]byte{0x02}, 32)...,
	))

	localSigBytes = fromHex("3045022100cd496f2ab4fe124f977ffe3caa09f757" +
		"6d8a34156b4e55d326b4dffc0399a094022013500a0510b5094bff220c7" +
		"4656879b8ca0369d3da78004004c970790862fc03")
	localSig     = sigMustParse(localSigBytes)
	localSigWire = mustWireSig(&localSig)

	remoteSigBytes = fromHex("304502210082235e21a2300022738dabb8e1bbd9d1" +
		"9cfb1e7ab8c30a23b0afbb8d178abcf3022024bf68e256c534ddfaf966b" +
		"f908deb944305596f7bdcc38d69acad7f9c868724")
	remoteSig     = sigMustParse(remoteSigBytes)
	remoteWireSig = mustWireSig(&remoteSig)

	localSchnorrSigBytes = bytes.Repeat([]byte{0x01}, 64)
	localSchnorrSig, _   = lnwire.NewSigFromSchnorrRawSignature(
		localSchnorrSigBytes,
	)

	localTx = wire.MsgTx{Version: 2}

	closeTx = wire.NewMsgTx(2)

	defaultTimeout = wait.DefaultTimeout
)

func sigMustParse(sigBytes []byte) ecdsa.Signature {
	sig, err := ecdsa.ParseSignature(sigBytes)
	if err != nil {
		panic(err)
	}

	return *sig
}

func mustWireSig(e input.Signature) lnwire.Sig {
	wireSig, err := lnwire.NewSigFromSignature(e)
	if err != nil {
		panic(err)
	}

	return wireSig
}

func fromHex(s string) []byte {
	r, err := hex.DecodeString(s)
	if err != nil {
		panic("invalid hex in source file: " + s)
	}

	return r
}

func randOutPoint(t *testing.T) wire.OutPoint {
	var op wire.OutPoint
	if _, err := rand.Read(op.Hash[:]); err != nil {
		t.Fatalf("unable to generate random outpoint: %v", err)
	}
	op.Index = rand.Uint32()

	return op
}

func randPubKey(t *testing.T) *btcec.PublicKey {
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatalf("unable to generate private key: %v", err)
	}

	return priv.PubKey()
}

func assertStateTransitions[Event any, Env protofsm.Environment](
	t *testing.T, stateSub protofsm.StateSubscriber[Event, Env],
	expectedStates []protofsm.State[Event, Env]) {

	t.Helper()

	for _, expectedState := range expectedStates {
		newState, err := fn.RecvOrTimeout(
			stateSub.NewItemCreated.ChanOut(),
			defaultTimeout,
		)
		require.NoError(t, err, "expected state: %T", expectedState)

		require.IsType(t, expectedState, newState)
	}
}

// unknownEvent is a dummy event that is used to test that the state machine
// transitions properly fail when an unknown event is received.
type unknownEvent struct {
}

func (u *unknownEvent) protocolSealed() {
}

// assertUnknownEventFail asserts that the state machine fails as expected
// given an unknown event.
func assertUnknownEventFail(t *testing.T, startingState ProtocolState) {
	t.Helper()

	// Any other event should be ignored.
	t.Run("unknown_event", func(t *testing.T) {
		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some(startingState),
		})
		defer closeHarness.stopAndAssert()

		closeHarness.sendEventAndExpectFailure(
			t.Context(), &unknownEvent{},
			ErrInvalidStateTransition,
		)
	})
}

// assertSpendEventCloseFin asserts that the state machine transitions to the
// CloseFin state when a spend event is received.
func assertSpendEventCloseFin(t *testing.T, startingState ProtocolState) {
	t.Helper()

	// If a spend event is received, the state machine should transition to
	// the CloseFin state.
	t.Run("spend_event", func(t *testing.T) {
		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some(startingState),
		})
		defer closeHarness.stopAndAssert()

		closeHarness.chanCloser.SendEvent(
			t.Context(), &SpendEvent{},
		)

		closeHarness.assertStateTransitions(&CloseFin{})
	})
}

type harnessCfg struct {
	initialState fn.Option[ProtocolState]

	thawHeight fn.Option[uint32]

	localUpfrontAddr  fn.Option[lnwire.DeliveryAddress]
	remoteUpfrontAddr fn.Option[lnwire.DeliveryAddress]

	localMusigSession  fn.Option[MusigSession]
	remoteMusigSession fn.Option[MusigSession]

	chanType  channeldb.ChannelType
	auxCloser fn.Option[AuxChanCloser]
	chanInfo  ChanInfo

	deliveryAddrInternalKey func(lnwire.DeliveryAddress) (
		fn.Option[btcec.PublicKey], error)
}

// rbfCloserTestHarness is a test harness for the RBF closer.
type rbfCloserTestHarness struct {
	*testing.T

	cfg *harnessCfg

	chanCloser *RbfChanCloser
	env        Environment

	newAddrErr error

	pkScript []byte
	peerPub  btcec.PublicKey

	startingState RbfState

	feeEstimator   *mockFeeEstimator
	chanObserver   *mockChanObserver
	signer         *mockCloseSigner
	daemonAdapters *dummyAdapters
	errReporter    *mockErrorReporter

	stateSub protofsm.StateSubscriber[ProtocolEvent, *Environment]
}

var errfailAddr = fmt.Errorf("fail")

// failNewAddrFunc causes the newAddrFunc to fail.
func (r *rbfCloserTestHarness) failNewAddrFunc() {
	r.T.Helper()

	r.newAddrErr = errfailAddr
}

func (r *rbfCloserTestHarness) newAddrFunc() (
	lnwire.DeliveryAddress, error) {

	r.T.Helper()

	return lnwire.DeliveryAddress{}, r.newAddrErr
}

func (r *rbfCloserTestHarness) assertExpectations() {
	r.T.Helper()

	r.feeEstimator.AssertExpectations(r.T)
	r.chanObserver.AssertExpectations(r.T)
	r.daemonAdapters.AssertExpectations(r.T)
	r.errReporter.AssertExpectations(r.T)
	r.signer.AssertExpectations(r.T)
}

// sendEventAndExpectFailure is a helper to expect a failure, send an event,
// and wait for the error report.
func (r *rbfCloserTestHarness) sendEventAndExpectFailure(
	ctx context.Context, event ProtocolEvent, expectedErr error) {

	r.T.Helper()

	r.expectFailure(expectedErr)

	r.chanCloser.SendEvent(ctx, event)

	select {
	case reportedErr := <-r.errReporter.errorReported:
		r.T.Logf("Test received error report: %v", reportedErr)

		if !errors.Is(reportedErr, expectedErr) {
			r.T.Fatalf("reported error (%v) is not the "+
				"expected error (%v)", reportedErr, expectedErr)
		}

	case <-time.After(1 * time.Second):
		r.T.Fatalf("timed out waiting for error to be "+
			"reported by mockErrorReporter for event %T", event)
	}
}
func (r *rbfCloserTestHarness) stopAndAssert() {
	r.T.Helper()

	defer r.chanCloser.RemoveStateSub(r.stateSub)
	r.chanCloser.Stop()

	// After Stop(), no further state transitions should be produced.
	// Wait for a short quiet window to catch any unexpected stragglers.
	r.assertNoStateTransitions()

	r.assertExpectations()
}

func (r *rbfCloserTestHarness) assertStartupAssertions() {
	r.T.Helper()

	// When the state machine has started up, we recv a starting state
	// transition for the initial state.
	expectedStates := []RbfState{r.startingState}
	assertStateTransitions(r.T, r.stateSub, expectedStates)

	// Registering the spend transaction should have been called.
	r.daemonAdapters.AssertCalled(
		r.T, "RegisterSpendNtfn", &r.env.ChanPoint, r.pkScript,
		r.env.Scid.BlockHeight,
	)
}

func (r *rbfCloserTestHarness) assertNoStateTransitions() {
	select {
	case newState := <-r.stateSub.NewItemCreated.ChanOut():
		r.T.Fatalf("unexpected state transition: %T", newState)
	case <-time.After(10 * time.Millisecond):
	}
}

func (r *rbfCloserTestHarness) assertStateTransitions(states ...RbfState) {
	r.T.Helper()

	assertStateTransitions(r.T, r.stateSub, states)
}

func (r *rbfCloserTestHarness) currentState() RbfState {
	state, err := r.chanCloser.CurrentState()
	require.NoError(r.T, err)

	return state
}

type shutdownExpect struct {
	isInitiator   bool
	allowSend     bool
	recvShutdown  bool
	finalBalances fn.Option[ShutdownBalances]
}

func (r *rbfCloserTestHarness) expectShutdownEvents(expect shutdownExpect) {
	r.T.Helper()

	r.chanObserver.On("FinalBalances").Return(expect.finalBalances)

	if expect.isInitiator {
		r.chanObserver.On("NoDanglingUpdates").Return(expect.allowSend)
	} else {
		r.chanObserver.On("NoDanglingUpdates").Return(
			expect.allowSend,
		).Maybe()
	}

	// When we're receiving a shutdown, we should also disable incoming
	// adds.
	if expect.recvShutdown {
		r.chanObserver.On("DisableIncomingAdds").Return(nil)
	}

	r.chanObserver.On(
		"MarkShutdownSent", mock.Anything, expect.isInitiator,
	).Return(nil)

	// If a close is in progress, this is an RBF iteration, so the link and
	// graph have already been cleaned up. Persisting the selected script is
	// still required before the shutdown can be sent.
	if expect.finalBalances.IsSome() {
		return
	}

	r.chanObserver.On("DisableOutgoingAdds").Return(nil)

	r.chanObserver.On("DisableChannel").Return(nil)
}

func (r *rbfCloserTestHarness) expectFinalBalances(
	b fn.Option[ShutdownBalances]) {

	r.chanObserver.On("FinalBalances").Return(b)
}

func (r *rbfCloserTestHarness) expectIncomingAddsDisabled() {
	r.T.Helper()

	r.chanObserver.On("DisableIncomingAdds").Return(nil)
}

type msgMatcher func([]lnwire.Message) bool

func singleMsgMatcher[M lnwire.Message](f func(M) bool) msgMatcher {
	return func(msgs []lnwire.Message) bool {
		if len(msgs) != 1 {
			return false
		}

		wireMsg := msgs[0]

		msg, ok := wireMsg.(M)
		if !ok {
			return false
		}

		if f == nil {
			return true
		}

		return f(msg)
	}
}

func (r *rbfCloserTestHarness) expectMsgSent(matcher msgMatcher) {
	r.T.Helper()

	if matcher == nil {
		r.daemonAdapters.On(
			"SendMessages", r.peerPub, mock.Anything,
		).Return(nil)
	} else {
		r.daemonAdapters.On(
			"SendMessages", r.peerPub, mock.MatchedBy(matcher),
		).Return(nil)
	}
}

func (r *rbfCloserTestHarness) expectFeeEstimate(absoluteFee btcutil.Amount,
	numTimes int) {

	r.T.Helper()

	// TODO(roasbeef): mo assertions for dust case

	r.feeEstimator.On(
		"EstimateFee", mock.Anything, mock.Anything, mock.Anything,
		mock.Anything, mock.Anything,
	).Return(absoluteFee, nil).Times(numTimes)
}

func (r *rbfCloserTestHarness) expectFailure(err error) {
	r.T.Helper()

	errorMatcher := func(e error) bool {
		return errors.Is(e, err)
	}

	r.errReporter.On("ReportError", mock.MatchedBy(errorMatcher)).Return()
}

func (r *rbfCloserTestHarness) expectNewCloseSig(
	localScript, remoteScript []byte, fee btcutil.Amount,
	closeBalance btcutil.Amount) {

	r.T.Helper()

	// For taproot channels, we'll return a musig2 partial signature instead
	// of the normal schnorr sig.
	switch {
	case r.env.LocalMusigSession != nil:
		var s btcec.ModNScalar
		s.SetInt(1)

		privKey, _ := btcec.NewPrivateKey()
		rPoint := privKey.PubKey()

		partislSig := musig2.NewPartialSignature(&s, rPoint)
		musigSig := lnwallet.NewMusigPartialSig(
			&partislSig, lnwire.Musig2Nonce{}, lnwire.Musig2Nonce{},
			nil, fn.None[chainhash.Hash](),
		)
		r.signer.On(
			"CreateCloseProposal", fee, localScript, remoteScript,
			mock.Anything,
		).Return(musigSig, &localTx, closeBalance, nil)

	// For non-taproot channels, return regular ECDSA signature.
	default:
		r.signer.On(
			"CreateCloseProposal", fee, localScript, remoteScript,
			mock.Anything,
		).Return(&localSig, &localTx, closeBalance, nil)
	}
}

func (r *rbfCloserTestHarness) waitForMsgSent() {
	r.T.Helper()

	err := wait.Predicate(func() bool {
		return r.daemonAdapters.msgSent.Load()
	}, time.Second*3)
	require.NoError(r.T, err)
}

func (r *rbfCloserTestHarness) expectRemoteCloseFinalized(
	localCoopSig, remoteCoopSig input.Signature, localScript,
	remoteScript []byte, fee btcutil.Amount,
	balanceAfterClose btcutil.Amount, isLocal bool) {

	r.expectNewCloseSig(
		localScript, remoteScript, fee, balanceAfterClose,
	)

	r.expectCloseFinalized(
		localCoopSig, remoteCoopSig, localScript, remoteScript,
		fee, balanceAfterClose, isLocal,
	)

	r.expectMsgSent(singleMsgMatcher[*lnwire.ClosingSig](nil))
}

func (r *rbfCloserTestHarness) expectCloseFinalized(
	localCoopSig, remoteCoopSig input.Signature, localScript,
	remoteScript []byte, fee btcutil.Amount,
	balanceAfterClose btcutil.Amount, isLocal bool) {

	// For taproot, we expect the CompleteCooperativeClose to be called with
	// musig signatures. We need to match on any signature type since the
	// exact types will differ.
	switch {
	case r.env.LocalMusigSession != nil:
		r.signer.On("CompleteCooperativeClose",
			mock.Anything, mock.Anything, localScript,
			remoteScript, fee, mock.Anything,
		).Return(closeTx, balanceAfterClose, nil)
	default:
		// The caller should obtain the final signature.
		r.signer.On("CompleteCooperativeClose",
			localCoopSig, remoteCoopSig, localScript,
			remoteScript, fee, mock.Anything,
		).Return(closeTx, balanceAfterClose, nil)
	}

	// The caller should also mark the transaction as broadcast on disk.
	r.chanObserver.On("MarkCoopBroadcasted", closeTx, isLocal).Return(nil)

	// Finally, we expect that the daemon executor should broadcast the
	// above transaction.
	r.daemonAdapters.On(
		"BroadcastTransaction", closeTx, mock.Anything,
	).Return(nil)
}

func (r *rbfCloserTestHarness) assertLocalClosePending() {
	// We should then remain in the outer close negotiation state.
	r.assertStateTransitions(&ClosingNegotiation{})

	// If we examine the final resting state, we should see that the we're
	// now in the negotiation state still for our local peer state.
	currentState := assertStateT[*ClosingNegotiation](r)

	// From this, we'll assert the resulting peer state, and that the co-op
	// close txn is known.
	closePendingState, ok := currentState.PeerState.GetForParty(
		lntypes.Local,
	).(*ClosePending)
	require.True(r.T, ok)

	require.Equal(r.T, closeTx, closePendingState.CloseTx)
}

type dustExpectation uint

const (
	noDustExpect dustExpectation = iota

	localDustExpect

	remoteDustExpect
)

func (d dustExpectation) String() string {
	switch d {
	case noDustExpect:
		return "no dust"
	case localDustExpect:
		return "local dust"
	case remoteDustExpect:
		return "remote dust"
	default:
		return "unknown"
	}
}

// expectHalfSignerIteration asserts that we carry out 1/2 of the locally
// initiated signer iteration. This constitutes sending a ClosingComplete
// message to the remote party, and all the other intermediate steps.
func (r *rbfCloserTestHarness) expectHalfSignerIteration(
	initEvent ProtocolEvent, balanceAfterClose, absoluteFee btcutil.Amount,
	dustExpect dustExpectation, expectExtraTransition bool) {

	ctx := context.Background()
	numFeeCalls := 2

	// If we're using the SendOfferEvent as a trigger, we only need to call
	// the few estimation once.
	if _, ok := initEvent.(*SendOfferEvent); ok {
		numFeeCalls = 1
	}

	// We'll now expect that fee estimation is called, and then
	// send in the flushed event. We expect two calls: one to
	// figure out if we can pay the fee, and then another when we
	// actually pay the fee.
	r.expectFeeEstimate(absoluteFee, numFeeCalls)

	// Next, we'll assert that we receive calls to generate a new
	// commitment signature, and then send out the commit
	// ClosingComplete message to the remote peer.
	r.expectNewCloseSig(
		localAddr, remoteAddr, absoluteFee, balanceAfterClose,
	)

	// We expect that only the closer and closee sig is set as both
	// parties have a balance.
	msgExpect := singleMsgMatcher(func(m *lnwire.ClosingComplete) bool {
		r.T.Helper()

		// For taproot channels, check TaprootClosingSigs, as we'll be
		// sending musig signatures over.
		if r.env.LocalMusigSession != nil {
			switch {
			case m.TaprootClosingSigs.CloserNoClosee.IsSome():
				r.T.Logf("taproot closer no closee field "+
					"set, expected: %v",
					dustExpect)

				return dustExpect == remoteDustExpect
			case m.TaprootClosingSigs.NoCloserClosee.IsSome():
				r.T.Logf("taproot no close closee "+
					"field set, expected: %v",
					dustExpect)

				return dustExpect == localDustExpect
			default:
				r.T.Logf("taproot no dust field set, "+
					"expected: %v", dustExpect)

				//nolint:ll
				return (m.TaprootClosingSigs.CloserAndClosee.IsSome() &&
					dustExpect == noDustExpect)
			}
		}

		// For non-taproot channels, check regular ClosingSigs
		switch {
		case m.ClosingSigs.CloserNoClosee.IsSome():
			r.T.Logf("closer no closee field set, expected: %v",
				dustExpect)

			return dustExpect == remoteDustExpect
		case m.ClosingSigs.NoCloserClosee.IsSome():
			r.T.Logf("no close closee field set, expected: %v",
				dustExpect)

			return dustExpect == localDustExpect
		default:
			r.T.Logf("no dust field set, expected: %v", dustExpect)

			return (m.ClosingSigs.CloserAndClosee.IsSome() &&
				dustExpect == noDustExpect)
		}
	})
	r.expectMsgSent(msgExpect)

	r.chanCloser.SendEvent(ctx, initEvent)

	// Based on the init event, we'll either just go to the closing
	// negotiation state, or go through the channel flushing state first.
	var expectedStates []RbfState
	switch initEvent.(type) {
	case *ShutdownReceived:
		expectedStates = []RbfState{
			&ChannelFlushing{}, &ClosingNegotiation{},
		}

	case *SendOfferEvent:
		expectedStates = []RbfState{&ClosingNegotiation{}}

		// If we expect an extra transition (e.g. restarting from
		// ClosePending or CloseErr), then we'll see an additional
		// ClosingNegotiation emission from the internal requeue.
		if expectExtraTransition {
			expectedStates = append(
				expectedStates, &ClosingNegotiation{},
			)
		}

	case *ChannelFlushed:
		// If we're sending a flush event here, then this means that we
		// also have enough balance to cover the fee so we'll have
		// another inner transition to the negotiation state.
		expectedStates = []RbfState{
			&ClosingNegotiation{}, &ClosingNegotiation{},
		}

	default:
		r.T.Fatalf("unknown event type: %T", initEvent)
	}

	// We should transition from the negotiation state back to
	// itself.
	r.assertStateTransitions(expectedStates...)

	// If we examine the final resting state, we should see that
	// the we're now in the LocalOffersSent for our local peer
	// state.
	currentState := assertStateT[*ClosingNegotiation](r)

	// From this, we'll assert the resulting peer state.
	offerSentState, ok := currentState.PeerState.GetForParty(
		lntypes.Local,
	).(*LocalOfferSent)
	require.True(r.T, ok)

	// The proposed fee, as well as our local signature should be
	// properly stashed in the state.
	require.Equal(r.T, absoluteFee, offerSentState.ProposedFee)

	switch {
	case r.env.LocalMusigSession != nil:
		// For taproot, we verify that we have a schnorr signature
		// stored.
		require.NotNil(r.T, offerSentState.LocalSig)

		// The signature should be marked as schnorr type
		sigBytes := offerSentState.LocalSig.RawBytes()
		require.Len(r.T, sigBytes, 64)

		// Verify it's not a zero signature
		require.NotEqual(r.T, make([]byte, 64), sigBytes)
	default:
		// For non-taproot channels, we expect the exact ECDSA signature
		require.Equal(r.T, localSigWire, offerSentState.LocalSig)
	}
}

func (r *rbfCloserTestHarness) assertSingleRbfIteration(
	initEvent ProtocolEvent, balanceAfterClose, absoluteFee btcutil.Amount,
	dustExpect dustExpectation, expectExtraTransition bool) {

	ctx := context.Background()

	// We'll now send in the send offer event, which should trigger 1/2 of
	// the RBF loop, ending us in the LocalOfferSent state.
	r.expectHalfSignerIteration(
		initEvent, balanceAfterClose, absoluteFee, noDustExpect,
		expectExtraTransition,
	)

	// Now that we're in the local offer sent state, we'll send the
	// response of the remote party, which completes one iteration
	localSigEvent := &LocalSigReceived{
		SigMsg: lnwire.ClosingSig{
			CloserScript: localAddr,
			CloseeScript: remoteAddr,
			ClosingSigs: lnwire.ClosingSigs{
				CloserAndClosee: newSigTlv[tlv.TlvType3](
					remoteWireSig,
				),
			},
		},
	}

	// Before we send the event, we expect the close the final signature to
	// be combined/obtained, and for the close to finalized on disk.
	r.expectCloseFinalized(
		&localSig, &remoteSig, localAddr, remoteAddr, absoluteFee,
		balanceAfterClose, true,
	)

	r.chanCloser.SendEvent(ctx, localSigEvent)

	// We should transition to the pending closing state now.
	r.assertLocalClosePending()
}

// newNonceTlv is a helper function that returns a new optional TLV nonce field.
//
//nolint:ll
func newNonceTlv(nonce lnwire.Musig2Nonce) tlv.OptionalRecordT[tlv.TlvType22, lnwire.Musig2Nonce] {
	return tlv.SomeRecordT(tlv.NewRecordT[tlv.TlvType22](nonce))
}

// newPartialSigTlv is a helper function that returns a new optional TLV partial
// sig field.
//
//nolint:ll
func newPartialSigTlv[T tlv.TlvType](ps lnwire.PartialSig) tlv.OptionalRecordT[T, lnwire.PartialSig] {
	return tlv.SomeRecordT(tlv.NewRecordT[T](ps))
}

// newPartialSigWithNonceTlv is a helper function that returns a new optional
// TLV partial sig with nonce field.
func newPartialSigWithNonceTlv[T tlv.TlvType](psn lnwire.PartialSigWithNonce,
) tlv.OptionalRecordT[T, lnwire.PartialSigWithNonce] {

	return tlv.SomeRecordT(tlv.NewRecordT[T](psn))
}

// assertSingleRbfIterationWithNonce is a variant of assertSingleRbfIteration
// that includes nonce handling for taproot channels.
func (r *rbfCloserTestHarness) assertSingleRbfIterationWithNonce(
	initEvent ProtocolEvent, balanceAfterClose, absoluteFee btcutil.Amount,
	dustExpect dustExpectation, expectExtraTransition bool,
	nextCloseeNonce lnwire.Musig2Nonce) {

	ctx := context.Background()

	// We'll now send in the send offer event, which should trigger 1/2 of
	// the RBF loop, ending us in the LocalOfferSent state.
	r.expectHalfSignerIteration(
		initEvent, balanceAfterClose, absoluteFee, noDustExpect,
		expectExtraTransition,
	)

	// Now that we're in the local offer sent state, we'll send the response
	// of the remote party, which completes one iteration
	localSigEvent := &LocalSigReceived{
		SigMsg: lnwire.ClosingSig{
			CloserScript: localAddr,
			CloseeScript: remoteAddr,
			TaprootPartialSigs: lnwire.TaprootPartialSigs{
				CloserAndClosee: newPartialSigTlv[tlv.TlvType7](
					lnwire.PartialSig{
						Sig: btcec.ModNScalar{},
					},
				),
			},
			NextCloseeNonce: newNonceTlv(nextCloseeNonce),
		},
	}

	// Before we send the event, we expect the close the final signature to
	// be combined/obtained, and for the close to finalized on disk.
	r.expectCloseFinalized(
		&localSig, &remoteSig, localAddr, remoteAddr, absoluteFee,
		balanceAfterClose, true,
	)

	r.chanCloser.SendEvent(ctx, localSigEvent)

	// We should transition to the pending closing state now.
	r.assertLocalClosePending()
}

func (r *rbfCloserTestHarness) assertSingleRemoteRbfIteration(
	initEvent *OfferReceivedEvent, balanceAfterClose,
	absoluteFee btcutil.Amount, sequence uint32,
	expectExtraTransition bool, sendInit bool) {

	ctx := context.Background()

	// When we receive the signature below, our local state machine should
	// move to finalize the close. If the caller doesn't send the init event
	// here, the event that triggers the iteration is already in flight, so
	// the caller must have registered these expectations before sending it.
	if sendInit {
		r.expectRemoteCloseFinalized(
			&localSig, &remoteSig, initEvent.SigMsg.CloseeScript,
			initEvent.SigMsg.CloserScript,
			absoluteFee, balanceAfterClose, false,
		)

		r.chanCloser.SendEvent(ctx, initEvent)
	}

	// Our outer state should transition to ClosingNegotiation state.
	// When restarting from ClosePending or CloseErr, the internal
	// requeue produces two ClosingNegotiation transitions. We consume
	// them in a single call to keep assertions deterministic.
	if expectExtraTransition {
		r.assertStateTransitions(
			&ClosingNegotiation{}, &ClosingNegotiation{},
		)
	} else {
		r.assertStateTransitions(&ClosingNegotiation{})
	}

	// If we examine the final resting state, we should see that the we're
	// now in the ClosePending state for the remote peer.
	currentState := assertStateT[*ClosingNegotiation](r)

	// From this, we'll assert the resulting peer state.
	pendingState, ok := currentState.PeerState.GetForParty(
		lntypes.Remote,
	).(*ClosePending)
	require.True(r.T, ok)

	// The proposed fee, as well as our local signature should be properly
	// stashed in the state.
	require.Equal(r.T, closeTx, pendingState.CloseTx)
}

// TestSelectTaprootPartialSigWithNonce tests the selection logic for taproot
// partial signatures with nonces.
func TestSelectTaprootPartialSigWithNonce(t *testing.T) {
	var (
		nonceNoClosee    lnwire.Musig2Nonce
		nonceWithClosee  lnwire.Musig2Nonce
		nonceNoCloser    lnwire.Musig2Nonce
		emptyPartialSig  lnwire.PartialSig
		closerNoCloseePS lnwire.PartialSigWithNonce
		withCloseePS     lnwire.PartialSigWithNonce
		noCloserPS       lnwire.PartialSigWithNonce
	)

	nonceNoClosee[0] = 0x01
	nonceWithClosee[0] = 0x02
	nonceNoCloser[0] = 0x03

	closerNoCloseePS = lnwire.PartialSigWithNonce{
		PartialSig: emptyPartialSig,
		Nonce:      nonceNoClosee,
	}
	withCloseePS = lnwire.PartialSigWithNonce{
		PartialSig: emptyPartialSig,
		Nonce:      nonceWithClosee,
	}
	noCloserPS = lnwire.PartialSigWithNonce{
		PartialSig: emptyPartialSig,
		Nonce:      nonceNoCloser,
	}

	sigsBoth := lnwire.TaprootClosingSigs{
		CloserNoClosee: newPartialSigWithNonceTlv[tlv.TlvType5](
			closerNoCloseePS,
		),
		CloserAndClosee: newPartialSigWithNonceTlv[tlv.TlvType7](
			withCloseePS,
		),
	}

	selected, err := selectTaprootPartialSigWithNonce(sigsBoth, false)
	require.NoError(t, err)
	require.Equal(t, nonceWithClosee, selected.Nonce)

	selected, err = selectTaprootPartialSigWithNonce(sigsBoth, true)
	require.NoError(t, err)
	require.Equal(t, nonceNoClosee, selected.Nonce)

	sigsNoCloser := lnwire.TaprootClosingSigs{
		NoCloserClosee: newPartialSigWithNonceTlv[tlv.TlvType6](noCloserPS), //nolint:ll
	}

	selected, err = selectTaprootPartialSigWithNonce(sigsNoCloser, false)
	require.NoError(t, err)
	require.Equal(t, nonceNoCloser, selected.Nonce)
}

func assertStateT[T ProtocolState](h *rbfCloserTestHarness) T {
	h.T.Helper()

	currentState, ok := h.currentState().(T)
	require.True(h.T, ok)

	return currentState
}

// newRbfCloserTestHarness creates a new test harness for the RBF closer.
func newRbfCloserTestHarness(t *testing.T,
	cfg *harnessCfg) *rbfCloserTestHarness {

	ctx := t.Context()

	startingHeight := 200

	chanPoint := randOutPoint(t)
	chanID := lnwire.NewChanIDFromOutPoint(chanPoint)

	scid := lnwire.NewShortChanIDFromInt(rand.Uint64())

	peerPub := randPubKey(t)

	msgMapper := NewRbfMsgMapper(
		func() uint32 { return uint32(startingHeight) },
		chanID, *peerPub,
	)

	initialState := cfg.initialState.UnwrapOr(&ChannelActive{})

	defaultFeeRate := chainfee.FeePerKwFloor

	feeEstimator := &mockFeeEstimator{}
	mockObserver := &mockChanObserver{}
	errReporter := newMockErrorReporter(t)
	mockSigner := &mockCloseSigner{}

	harness := &rbfCloserTestHarness{
		T:             t,
		cfg:           cfg,
		startingState: initialState,
		feeEstimator:  feeEstimator,
		signer:        mockSigner,
		chanObserver:  mockObserver,
		errReporter:   errReporter,
		peerPub:       *peerPub,
	}

	env := Environment{
		ChainParams:             chaincfg.RegressionNetParams,
		ChanPeer:                *peerPub,
		ChanPoint:               chanPoint,
		ChanID:                  chanID,
		Scid:                    scid,
		ChanType:                cfg.chanType,
		DefaultFeeRate:          defaultFeeRate.FeePerVByte(),
		ThawHeight:              cfg.thawHeight,
		RemoteUpfrontShutdown:   cfg.remoteUpfrontAddr,
		LocalUpfrontShutdown:    cfg.localUpfrontAddr,
		NewDeliveryScript:       harness.newAddrFunc,
		FeeEstimator:            feeEstimator,
		ChanObserver:            mockObserver,
		CloseSigner:             mockSigner,
		AuxCloser:               cfg.auxCloser,
		ChanInfo:                cfg.chanInfo,
		DeliveryAddrInternalKey: cfg.deliveryAddrInternalKey,
	}

	// If musig sessions are provided, we set them in the environment.
	cfg.localMusigSession.WhenSome(func(session MusigSession) {
		env.LocalMusigSession = session
	})
	cfg.remoteMusigSession.WhenSome(func(session MusigSession) {
		env.RemoteMusigSession = session
	})

	harness.env = env

	var pkScript []byte
	harness.pkScript = pkScript

	spendEvent := protofsm.RegisterSpend[ProtocolEvent]{
		OutPoint:       chanPoint,
		HeightHint:     scid.BlockHeight,
		PkScript:       pkScript,
		PostSpendEvent: fn.Some[RbfSpendMapper](SpendMapper),
	}

	daemonAdapters := newDaemonAdapters()
	harness.daemonAdapters = daemonAdapters

	protoCfg := RbfChanCloserCfg{
		ErrorReporter: errReporter,
		Daemon:        daemonAdapters,
		InitialState:  initialState,
		Env:           &env,
		InitEvent:     fn.Some[protofsm.DaemonEvent](&spendEvent),
		MsgMapper: fn.Some[protofsm.MsgMapper[ProtocolEvent]](
			msgMapper,
		),
		CustomPollInterval: fn.Some(time.Nanosecond),
	}

	// Before we start we always expect an initial spend event.
	daemonAdapters.On(
		"RegisterSpendNtfn", &chanPoint, pkScript, scid.BlockHeight,
	).Return(nil)

	chanCloser := protofsm.NewStateMachine(protoCfg)

	// Register the state subscriber before Start() to avoid racing
	// with the initial state notification emitted by driveMachine.
	harness.stateSub = chanCloser.RegisterStateEvents()

	chanCloser.Start(ctx)

	harness.chanCloser = &chanCloser

	return harness
}

func newCloser(t *testing.T, cfg *harnessCfg) *rbfCloserTestHarness {
	chanCloser := newRbfCloserTestHarness(t, cfg)

	// We should start in the active state, and have our spend req
	// daemon event handled.
	chanCloser.assertStartupAssertions()

	return chanCloser
}

// testInitiatorShutdownRecvOkNonTap tests the initiator shutdown received
// scenario for non-taproot channels in the ShutdownPending state.
func testInitiatorShutdownRecvOkNonTap(t *testing.T, ctx context.Context,
	startingState *ShutdownPending) {

	t.Run("non_taproot", func(t *testing.T) {
		firstState := *startingState
		firstState.IdealFeeRate = fn.Some(
			chainfee.FeePerKwFloor.FeePerVByte(),
		)
		firstState.ShutdownScripts = ShutdownScripts{
			LocalDeliveryScript:  localAddr,
			RemoteDeliveryScript: remoteAddr,
		}

		cfg := &harnessCfg{
			initialState: fn.Some[ProtocolState](
				&firstState,
			),
			localUpfrontAddr:  fn.Some(localAddr),
			remoteUpfrontAddr: fn.Some(remoteAddr),
		}

		closeHarness := newCloser(t, cfg)
		defer closeHarness.stopAndAssert()

		// We should disable the outgoing adds for the channel at this
		// point as well.
		closeHarness.expectFinalBalances(fn.None[ShutdownBalances]())
		closeHarness.expectIncomingAddsDisabled()

		// Create shutdown event.
		shutdownEvent := &ShutdownReceived{
			ShutdownScript: remoteAddr,
		}

		// We'll send in a shutdown received event, with the expected
		// co-op close addr.
		closeHarness.chanCloser.SendEvent(ctx, shutdownEvent)

		// We should transition to the channel flushing state.
		closeHarness.assertStateTransitions(&ChannelFlushing{})

		// Now we'll ensure that the flushing state has the proper
		// co-op close state.
		currentState := assertStateT[*ChannelFlushing](closeHarness)

		require.Equal(
			t, localAddr, currentState.LocalDeliveryScript,
		)
		require.Equal(
			t, remoteAddr, currentState.RemoteDeliveryScript,
		)
		require.Equal(
			t, firstState.IdealFeeRate, currentState.IdealFeeRate,
		)
	})
}

// testInitiatorShutdownRecvOkTaproot tests the initiator shutdown received
// scenario for taproot channels in the ShutdownPending state.
func testInitiatorShutdownRecvOkTaproot(t *testing.T, ctx context.Context,
	startingState *ShutdownPending) {

	t.Run("taproot", func(t *testing.T) {
		firstState := *startingState
		firstState.IdealFeeRate = fn.Some(
			chainfee.FeePerKwFloor.FeePerVByte(),
		)
		firstState.ShutdownScripts = ShutdownScripts{
			LocalDeliveryScript:  localAddr,
			RemoteDeliveryScript: remoteAddr,
		}

		localCloseeNonce := lnwire.Musig2Nonce{1, 2, 3}
		remoteCloseeNonce := lnwire.Musig2Nonce{4, 5, 6}

		firstState.NonceState = NonceState{
			LocalCloseeNonce:  fn.Some(localCloseeNonce),
			RemoteCloseeNonce: fn.None[lnwire.Musig2Nonce](),
		}

		mockLocalMusig := newMockMusigSession()
		mockRemoteMusig := newMockMusigSession()

		cfg := &harnessCfg{
			initialState: fn.Some[ProtocolState](
				&firstState,
			),
			localUpfrontAddr:  fn.Some(localAddr),
			remoteUpfrontAddr: fn.Some(remoteAddr),
			localMusigSession: fn.Some[MusigSession](
				mockLocalMusig,
			),
			remoteMusigSession: fn.Some[MusigSession](
				mockRemoteMusig,
			),
		}

		closeHarness := newCloser(t, cfg)
		defer closeHarness.stopAndAssert()

		// We should disable the outgoing adds for the channel at this
		// point as well.
		closeHarness.expectFinalBalances(fn.None[ShutdownBalances]())
		closeHarness.expectIncomingAddsDisabled()

		// Create shutdown event with nonce for taproot channel.
		shutdownEvent := &ShutdownReceived{
			ShutdownScript: remoteAddr,
			RemoteShutdownNonce: fn.Some(
				remoteCloseeNonce,
			),
		}

		// We'll send in a shutdown received event, with the expected
		// co-op close addr.
		closeHarness.chanCloser.SendEvent(ctx, shutdownEvent)

		// We should transition to the channel flushing state.
		closeHarness.assertStateTransitions(&ChannelFlushing{})

		// Now we'll ensure that the flushing state has the proper
		// co-op close state.
		currentState := assertStateT[*ChannelFlushing](closeHarness)

		require.Equal(
			t, localAddr, currentState.LocalDeliveryScript,
		)
		require.Equal(
			t, remoteAddr, currentState.RemoteDeliveryScript,
		)
		require.Equal(
			t, firstState.IdealFeeRate, currentState.IdealFeeRate,
		)

		// Verify nonce state was updated with remote's closee nonce.
		require.True(
			t, currentState.NonceState.RemoteCloseeNonce.IsSome(),
		)
		require.Equal(
			t, remoteCloseeNonce,
			currentState.NonceState.RemoteCloseeNonce.UnwrapOr(
				lnwire.Musig2Nonce{},
			),
		)

		// Verify musig sessions were set up.
		require.NotNil(
			t, closeHarness.env.LocalMusigSession,
			"LocalMusigSession should not be nil",
		)
		require.NotNil(
			t, closeHarness.env.RemoteMusigSession,
			"RemoteMusigSession should not be nil",
		)

		// Verify InitRemoteNonce was called on LocalMusigSession with
		// remote's nonce. This prepares the LocalMusigSession for when
		// we act as closer.
		require.True(
			t, mockLocalMusig.remoteNonceInited,
			"LocalMusigSession.InitRemoteNonce "+
				"should have been called",
		)
		expectedRemoteNonce := musig2.Nonces{
			PubNonce: remoteCloseeNonce,
		}
		require.Equal(
			t, expectedRemoteNonce,
			mockLocalMusig.remoteNonce,
		)
	})
}

// testRemoteInitiatedCloseOkNonTap tests the remote initiated close scenario
// for non-taproot channels.
func testRemoteInitiatedCloseOkNonTap(t *testing.T, ctx context.Context) {
	t.Run("non_taproot", func(t *testing.T) {
		cfg := &harnessCfg{
			localUpfrontAddr: fn.Some(localAddr),
		}

		closeHarness := newCloser(t, cfg)
		defer closeHarness.stopAndAssert()

		// We assert our shutdown events, and also that we eventually
		// send a shutdown to the remote party. We'll hold back the
		// send in this case though, as we should only send once there
		// are no updates dangling.
		closeHarness.expectShutdownEvents(shutdownExpect{
			isInitiator:  false,
			allowSend:    false,
			recvShutdown: true,
		})

		// Create shutdown event.
		shutdownEvent := &ShutdownReceived{
			ShutdownScript: remoteAddr,
		}

		// Next, we'll emit the recv event, with the addr of the remote
		// party.
		closeHarness.chanCloser.SendEvent(ctx, shutdownEvent)

		// We should transition to the shutdown pending state.
		closeHarness.assertStateTransitions(&ShutdownPending{})

		currentState := assertStateT[*ShutdownPending](closeHarness)

		// Both the local and remote shutdown scripts should be set.
		require.Equal(
			t, localAddr,
			currentState.ShutdownScripts.LocalDeliveryScript,
		)
		require.Equal(
			t, remoteAddr,
			currentState.ShutdownScripts.RemoteDeliveryScript,
		)
	})
}

// testRemoteInitiatedCloseOkTaproot tests the remote initiated close scenario
// for taproot channels.
func testRemoteInitiatedCloseOkTaproot(t *testing.T, ctx context.Context) {
	t.Run("taproot", func(t *testing.T) {
		remoteCloseeNonce := lnwire.Musig2Nonce{4, 5, 6}

		mockLocalMusig := newMockMusigSession()
		mockRemoteMusig := newMockMusigSession()

		cfg := &harnessCfg{
			localUpfrontAddr: fn.Some(localAddr),
			localMusigSession: fn.Some[MusigSession](
				mockLocalMusig,
			),
			remoteMusigSession: fn.Some[MusigSession](
				mockRemoteMusig,
			),
		}

		closeHarness := newCloser(t, cfg)
		defer closeHarness.stopAndAssert()

		// We assert our shutdown events, and also that we eventually
		// send a shutdown to the remote party. We'll hold back the
		// send in this case though, as we should only send once there
		// are no updates dangling.
		closeHarness.expectShutdownEvents(shutdownExpect{
			isInitiator:  false,
			allowSend:    false,
			recvShutdown: true,
		})

		// Create shutdown event with nonce for taproot channel.
		shutdownEvent := &ShutdownReceived{
			ShutdownScript: remoteAddr,
			RemoteShutdownNonce: fn.Some(
				remoteCloseeNonce,
			),
		}

		// Next, we'll emit the recv event, with the addr of the remote
		// party.
		closeHarness.chanCloser.SendEvent(ctx, shutdownEvent)

		// We should transition to the shutdown pending state.
		closeHarness.assertStateTransitions(&ShutdownPending{})

		currentState := assertStateT[*ShutdownPending](closeHarness)

		// Both the local and remote shutdown scripts should be set.
		require.Equal(
			t, localAddr,
			currentState.ShutdownScripts.LocalDeliveryScript,
		)
		require.Equal(
			t, remoteAddr,
			currentState.ShutdownScripts.RemoteDeliveryScript,
		)

		// Verify nonce state was set with remote's closee nonce.
		require.True(
			t, currentState.NonceState.RemoteCloseeNonce.IsSome(),
		)
		require.Equal(
			t, remoteCloseeNonce,
			currentState.NonceState.RemoteCloseeNonce.UnwrapOr(
				lnwire.Musig2Nonce{},
			),
		)

		// Verify InitRemoteNonce was called on LocalMusigSession.
		require.True(t, mockLocalMusig.remoteNonceInited)
		expectedRemoteNonce := musig2.Nonces{
			PubNonce: remoteCloseeNonce,
		}
		require.Equal(
			t, expectedRemoteNonce,
			mockLocalMusig.remoteNonce,
		)

		// Also verify we generated and stored our local closee nonce.
		require.True(
			t, currentState.NonceState.LocalCloseeNonce.IsSome(),
		)
	})
}

// TestRbfChannelActiveTransitions tests the transitions of from the
// ChannelActive state.
func TestRbfChannelActiveTransitions(t *testing.T) {
	ctx := t.Context()
	localAddr := lnwire.DeliveryAddress(bytes.Repeat([]byte{0x01}, 20))
	remoteAddr := lnwire.DeliveryAddress(bytes.Repeat([]byte{0x02}, 20))

	feeRate := chainfee.SatPerVByte(1000)

	// Test that if a spend event is received, the FSM transitions to the
	// CloseFin terminal state.
	t.Run("spend_event", func(t *testing.T) {
		closeHarness := newCloser(t, &harnessCfg{
			localUpfrontAddr: fn.Some(localAddr),
		})
		defer closeHarness.stopAndAssert()

		closeHarness.chanCloser.SendEvent(ctx, &SpendEvent{})

		closeHarness.assertStateTransitions(&CloseFin{})
	})

	// If we send in a local shutdown event without an upfront or explicit
	// delivery script, channel disablement runs first and a wallet
	// derivation failure aborts before mutating link adds, persisting
	// ShutdownInfo, or sending any wire message.
	t.Run("local_initiated_close_addr_fail", func(t *testing.T) {
		// Arrange: create a closer with no preset delivery script whose
		// channel still requires disablement, and configure wallet
		// script derivation to fail.
		closeHarness := newCloser(t, &harnessCfg{})
		defer closeHarness.stopAndAssert()

		closeHarness.chanObserver.On("FinalBalances").Return(
			fn.None[ShutdownBalances](),
		).Once()
		closeHarness.chanObserver.On("DisableChannel").Return(
			nil,
		).Once()
		closeHarness.failNewAddrFunc()

		// Act: initiate a local cooperative close so sendShutdownEvents
		// attempts wallet script derivation after DisableChannel.
		closeHarness.sendEventAndExpectFailure(
			ctx, &SendShutdown{}, errfailAddr,
		)

		// Assert: the closer reported errfailAddr and remained in
		// ChannelActive without disabling outgoing adds, persisting
		// ShutdownInfo, or sending messages.
		closeHarness.assertNoStateTransitions()
		closeHarness.chanObserver.AssertNotCalled(
			t, "DisableOutgoingAdds",
		)
		closeHarness.chanObserver.AssertNotCalled(
			t, "MarkShutdownSent", mock.Anything, mock.Anything,
		)
		closeHarness.daemonAdapters.AssertNotCalled(
			t, "SendMessages", mock.Anything, mock.Anything,
		)
	})

	// A clean channel without a link can report final balances before its
	// first shutdown. A persistence failure must prevent the send event
	// from being emitted even on that fast path.
	t.Run("local_initiated_close_persist_fail", func(t *testing.T) {
		closeHarness := newCloser(t, &harnessCfg{
			localUpfrontAddr: fn.Some(localAddr),
		})
		defer closeHarness.stopAndAssert()

		closeHarness.chanObserver.On("FinalBalances").Return(
			fn.Some(ShutdownBalances{}),
		)
		closeHarness.chanObserver.On(
			"MarkShutdownSent", mock.Anything, true,
		).Return(errfailAddr)

		closeHarness.sendEventAndExpectFailure(
			ctx, &SendShutdown{}, errfailAddr,
		)
		closeHarness.assertNoStateTransitions()
		closeHarness.daemonAdapters.AssertNotCalled(
			t, "SendMessages", mock.Anything, mock.Anything,
		)
	})

	// Initiating the shutdown should have us transition to the shutdown
	// pending state. We should also emit events to disable the channel,
	// and also send a message to our target peer.
	t.Run("local_initiated_close_ok", func(t *testing.T) {
		closeHarness := newCloser(t, &harnessCfg{
			localUpfrontAddr: fn.Some(localAddr),
		})
		defer closeHarness.stopAndAssert()

		// Once we send the event below, we should get calls to the
		// chan observer, the msg sender, and the link control.
		closeHarness.expectShutdownEvents(shutdownExpect{
			isInitiator: true,
			allowSend:   true,
		})
		closeHarness.expectMsgSent(nil)

		// If we send the shutdown event, we should transition to the
		// shutdown pending state.
		closeHarness.chanCloser.SendEvent(
			ctx, &SendShutdown{IdealFeeRate: feeRate},
		)
		closeHarness.assertStateTransitions(&ShutdownPending{})

		// If we examine the internal state, it should be consistent
		// with the fee+addr we sent in.
		currentState := assertStateT[*ShutdownPending](closeHarness)

		require.Equal(
			t, feeRate, currentState.IdealFeeRate.UnsafeFromSome(),
		)
		require.Equal(
			t, localAddr,
			currentState.ShutdownScripts.LocalDeliveryScript,
		)

		// Wait till the msg has been sent to assert our expectations.
		//
		// TODO(roasbeef): can use call.WaitFor here?
		closeHarness.waitForMsgSent()
	})

	// If the remote party attempts to close, and a thaw height is active,
	// but not yet met, then we should fail.
	t.Run("remote_initiated_thaw_height_close_fail", func(t *testing.T) {
		closeHarness := newCloser(t, &harnessCfg{
			localUpfrontAddr: fn.Some(localAddr),
			thawHeight:       fn.Some(uint32(100000)),
		})
		defer closeHarness.stopAndAssert()

		// Next, we'll emit the recv event, with the addr of the remote
		// party.
		event := &ShutdownReceived{
			ShutdownScript: remoteAddr,
			BlockHeight:    1,
		}
		closeHarness.sendEventAndExpectFailure(
			ctx, event, ErrThawHeightNotReached,
		)
	})

	// Even when the remote party never committed to an upfront shutdown
	// script, we should still validate the delivery script they send, and
	// reject one that isn't a well-formed delivery script.
	name := "remote_initiated_bad_script_no_upfront_fail"
	t.Run(name, func(t *testing.T) {
		// The spec dropped p2pkh and p2sh for co-op closes to keep the
		// dust calculations uniform, and a delivery script has to be
		// something we can actually pay to, so none of these are
		// acceptable even though some of them are perfectly valid
		// scripts in their own right.
		badScripts := []struct {
			name   string
			script lnwire.DeliveryAddress
		}{
			{
				name:   "empty",
				script: lnwire.DeliveryAddress{},
			},
			{
				name: "garbage",
				script: lnwire.DeliveryAddress(
					bytes.Repeat([]byte{0xff}, 5),
				),
			},
			{
				// Provably unspendable: paying a close output
				// here would burn the remote party's balance.
				name: "op_return",
				script: lnwire.DeliveryAddress(append(
					[]byte{txscript.OP_RETURN, 32},
					bytes.Repeat([]byte{0xAB}, 32)...,
				)),
			},
			{
				name: "bare_op_return",
				script: lnwire.DeliveryAddress(
					[]byte{txscript.OP_RETURN},
				),
			},
			{
				name: "p2pkh",
				script: lnwire.DeliveryAddress(append(append(
					[]byte{
						txscript.OP_DUP,
						txscript.OP_HASH160, 20,
					},
					bytes.Repeat([]byte{0xAB}, 20)...,
				),
					txscript.OP_EQUALVERIFY,
					txscript.OP_CHECKSIG,
				)),
			},
			{
				name: "p2sh",
				script: lnwire.DeliveryAddress(append(append(
					[]byte{txscript.OP_HASH160, 20},
					bytes.Repeat([]byte{0xAB}, 20)...,
				), txscript.OP_EQUAL)),
			},
		}

		for _, badScript := range badScripts {
			t.Run(badScript.name, func(t *testing.T) {
				// Note the config carries no remoteUpfrontAddr,
				// so the only thing standing between the peer's
				// script and the rest of the close flow is the
				// delivery-script validation itself.
				closeHarness := newCloser(t, &harnessCfg{
					localUpfrontAddr: fn.Some(localAddr),
				})
				defer closeHarness.stopAndAssert()

				event := &ShutdownReceived{
					ShutdownScript: badScript.script,
				}
				closeHarness.sendEventAndExpectFailure(
					ctx, event, ErrInvalidShutdownScript,
				)
				closeHarness.assertNoStateTransitions()
			})
		}
	})

	// When we receive a shutdown, we should transition to the shutdown
	// pending state, with the local+remote shutdown addrs known.
	t.Run("remote_initiated_close_ok", func(t *testing.T) {
		// Test both non-taproot and taproot channels.
		testRemoteInitiatedCloseOkNonTap(t, ctx)
		testRemoteInitiatedCloseOkTaproot(t, ctx)
	})

	// If the remote party sends a shutdown for a taproot channel without a
	// nonce, we should reject it.
	t.Run("remote_initiated_taproot_no_nonce_fail", func(t *testing.T) {
		mockLocalMusig := newMockMusigSession()
		mockRemoteMusig := newMockMusigSession()

		cfg := &harnessCfg{
			localUpfrontAddr: fn.Some(localAddr),
			localMusigSession: fn.Some[MusigSession](
				mockLocalMusig,
			),
			remoteMusigSession: fn.Some[MusigSession](
				mockRemoteMusig,
			),
		}

		closeHarness := newCloser(t, cfg)
		defer closeHarness.stopAndAssert()

		// We'll now create then send a shutdown that is missing their
		// shutdown nonce. This should result in an error.
		shutdownEvent := &ShutdownReceived{
			ShutdownScript:      remoteAddr,
			RemoteShutdownNonce: fn.None[lnwire.Musig2Nonce](),
		}
		closeHarness.sendEventAndExpectFailure(
			ctx, shutdownEvent, ErrTaprootShutdownNonceMissing,
		)
		closeHarness.assertNoStateTransitions()
	})

	// If the remote party initiates a shutdown while DisableChannel fails
	// (for example, before the channel edge exists in the graph), the
	// failure is logged and the close continues: the state machine derives
	// and persists one delivery script and moves to ShutdownPending without
	// reporting an error to the peer.
	t.Run("remote_initiated_disable_channel_fail", func(t *testing.T) {
		// Arrange: create a closer with no local upfront shutdown
		// script so the delivery script is derived, and configure
		// DisableChannel to fail. The error reporter mock has no
		// ReportError expectation, so reporting the failure would
		// fail the test.
		closeHarness := newCloser(t, &harnessCfg{})
		defer closeHarness.stopAndAssert()

		closeHarness.chanObserver.On("FinalBalances").Return(
			fn.None[ShutdownBalances](),
		)
		closeHarness.chanObserver.On("NoDanglingUpdates").Return(
			false,
		).Maybe()
		closeHarness.chanObserver.On("DisableChannel").Return(
			errors.New("edge not found"),
		).Once()
		closeHarness.chanObserver.On("DisableOutgoingAdds").Return(
			nil,
		).Once()
		closeHarness.chanObserver.On("DisableIncomingAdds").Return(
			nil,
		).Once()
		closeHarness.chanObserver.On(
			"MarkShutdownSent", mock.Anything, false,
		).Return(nil).Once()

		// Act: deliver a valid inbound ShutdownReceived event from the
		// remote peer.
		validRemoteAddr := lnwire.DeliveryAddress(append(
			[]byte{txscript.OP_0, txscript.OP_DATA_20},
			bytes.Repeat([]byte{0x02}, 20)...,
		))
		closeHarness.chanCloser.SendEvent(ctx, &ShutdownReceived{
			ShutdownScript: validRemoteAddr,
		})

		// Assert: the closer reached ShutdownPending with the remote
		// script, and the derived local script was persisted once.
		closeHarness.assertStateTransitions(&ShutdownPending{})
		currentState := assertStateT[*ShutdownPending](closeHarness)
		require.Equal(
			t, validRemoteAddr,
			currentState.ShutdownScripts.RemoteDeliveryScript,
		)
		closeHarness.chanObserver.AssertNumberOfCalls(
			t, "MarkShutdownSent", 1,
		)
	})

	// Any other event should be ignored.
	assertUnknownEventFail(t, &ChannelActive{})

	// Sending a Spend event should transition to CloseFin.
	assertSpendEventCloseFin(t, &ChannelActive{})
}

// TestRbfShutdownPendingTransitions tests the transitions of the RBF closer
// once we get to the shutdown pending state. In this state, we wait for either
// a shutdown to be received, or a notification that we're able to send a
// shutdown ourselves.
func TestRbfShutdownPendingTransitions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	startingState := &ShutdownPending{}

	// Test that if a spend event is received, the FSM transitions to the
	// CloseFin terminal state.
	t.Run("spend_event", func(t *testing.T) {
		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](
				startingState,
			),
			localUpfrontAddr: fn.Some(localAddr),
		})
		defer closeHarness.stopAndAssert()

		closeHarness.chanCloser.SendEvent(ctx, &SpendEvent{})

		closeHarness.assertStateTransitions(&CloseFin{})
	})

	// If the remote party sends us a diff shutdown addr than we expected,
	// then we'll fail.
	t.Run("initiator_shutdown_recv_validate_fail", func(t *testing.T) {
		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](
				startingState,
			),
			remoteUpfrontAddr: fn.Some(remoteAddr),
		})
		defer closeHarness.stopAndAssert()

		// We'll now send in a ShutdownReceived event, but with a
		// different address provided in the shutdown message. This
		// should result in an error.
		event := &ShutdownReceived{
			ShutdownScript: localAddr,
		}

		closeHarness.sendEventAndExpectFailure(
			ctx, event, ErrUpfrontShutdownScriptMismatch,
		)
		closeHarness.assertNoStateTransitions()
	})

	// Otherwise, if the shutdown is well composed, then we should
	// transition to the ChannelFlushing state.
	t.Run("initiator_shutdown_recv_ok", func(t *testing.T) {
		// Test both non-taproot and taproot channels.
		testInitiatorShutdownRecvOkNonTap(t, ctx, startingState)
		testInitiatorShutdownRecvOkTaproot(t, ctx, startingState)
	})

	// If the remote party sends a shutdown for a taproot channel without
	// a nonce in the ShutdownPending state, we should reject it.
	t.Run("initiator_shutdown_recv_taproot_no_nonce_fail", func(t *testing.T) { //nolint:ll
		firstState := *startingState
		firstState.IdealFeeRate = fn.Some(
			chainfee.FeePerKwFloor.FeePerVByte(),
		)
		firstState.ShutdownScripts = ShutdownScripts{
			LocalDeliveryScript:  localAddr,
			RemoteDeliveryScript: remoteAddr,
		}

		// Set up taproot channel with nonce state
		mockLocalMusig := newMockMusigSession()
		mockRemoteMusig := newMockMusigSession()
		localCloseeNonce := lnwire.Musig2Nonce{1, 2, 3}

		firstState.NonceState = NonceState{
			LocalCloseeNonce:  fn.Some(localCloseeNonce),
			RemoteCloseeNonce: fn.None[lnwire.Musig2Nonce](),
		}

		cfg := &harnessCfg{
			initialState: fn.Some[ProtocolState](
				&firstState,
			),
			localUpfrontAddr:  fn.Some(localAddr),
			remoteUpfrontAddr: fn.Some(remoteAddr),
			localMusigSession: fn.Some[MusigSession](
				mockLocalMusig,
			),
			remoteMusigSession: fn.Some[MusigSession](
				mockRemoteMusig,
			),
		}

		closeHarness := newCloser(t, cfg)
		defer closeHarness.stopAndAssert()

		// Create shutdown event WITHOUT nonce for taproot channel, this
		// should fail.
		shutdownEvent := &ShutdownReceived{
			ShutdownScript:      remoteAddr,
			RemoteShutdownNonce: fn.None[lnwire.Musig2Nonce](),
		}
		closeHarness.sendEventAndExpectFailure(
			ctx, shutdownEvent, ErrTaprootShutdownNonceMissing,
		)
		closeHarness.assertNoStateTransitions()
	})

	// If we received the shutdown event, then we'll rely on the external
	// signal that we were able to send the message once there were no
	// updates dangling.
	t.Run("responder_complete", func(t *testing.T) {
		firstState := *startingState
		firstState.IdealFeeRate = fn.Some(
			chainfee.FeePerKwFloor.FeePerVByte(),
		)
		firstState.ShutdownScripts = ShutdownScripts{
			LocalDeliveryScript:  localAddr,
			RemoteDeliveryScript: remoteAddr,
		}

		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](
				&firstState,
			),
		})
		defer closeHarness.stopAndAssert()

		// In this case we're doing the shutdown dance for the first
		// time, so we'll mark the channel as not being flushed.
		closeHarness.expectFinalBalances(fn.None[ShutdownBalances]())

		// We'll send in a shutdown received event.
		closeHarness.chanCloser.SendEvent(ctx, &ShutdownComplete{})

		// We should transition to the channel flushing state.
		closeHarness.assertStateTransitions(&ChannelFlushing{})
	})

	// If we an early offer from the remote party, then we should stash
	// that, transition to the channel flushing state. Once there, another
	// self transition should emit the stashed offer.
	t.Run("early_remote_offer_shutdown_complete", func(t *testing.T) {
		firstState := *startingState
		firstState.IdealFeeRate = fn.Some(
			chainfee.FeePerKwFloor.FeePerVByte(),
		)
		firstState.ShutdownScripts = ShutdownScripts{
			LocalDeliveryScript:  localAddr,
			RemoteDeliveryScript: remoteAddr,
		}

		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](
				&firstState,
			),
		})
		defer closeHarness.stopAndAssert()

		// In this case we're doing the shutdown dance for the first
		// time, so we'll mark the channel as not being flushed.
		closeHarness.expectFinalBalances(fn.None[ShutdownBalances]())

		// Before we send the shutdown complete event, we'll send in an
		// early offer from the remote party.
		closeHarness.chanCloser.SendEvent(ctx, &OfferReceivedEvent{})

		// This will cause a self transition back to ShutdownPending.
		closeHarness.assertStateTransitions(&ShutdownPending{})

		// Next, we'll send in a shutdown complete event.
		closeHarness.chanCloser.SendEvent(ctx, &ShutdownComplete{})

		// We should transition to the channel flushing state, then the
		// self event to have this state cache he early offer should
		// follow.
		closeHarness.assertStateTransitions(
			&ChannelFlushing{}, &ChannelFlushing{},
		)

		// If we get the current state, we should see that the offer is
		// cached.
		currentState := assertStateT[*ChannelFlushing](closeHarness)
		require.NotNil(t, currentState.EarlyRemoteOffer)
	})

	// If we an early offer from the remote party, then we should stash
	// that, transition to the channel flushing state. Once there, another
	// self transition should emit the stashed offer.
	t.Run("early_remote_offer_shutdown_received", func(t *testing.T) {
		firstState := *startingState
		firstState.IdealFeeRate = fn.Some(
			chainfee.FeePerKwFloor.FeePerVByte(),
		)
		firstState.ShutdownScripts = ShutdownScripts{
			LocalDeliveryScript:  localAddr,
			RemoteDeliveryScript: remoteAddr,
		}

		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](
				&firstState,
			),
		})
		defer closeHarness.stopAndAssert()

		// In this case we're doing the shutdown dance for the first
		// time, so we'll mark the channel as not being flushed.
		closeHarness.expectFinalBalances(fn.None[ShutdownBalances]())
		closeHarness.expectIncomingAddsDisabled()

		// Before we send the shutdown complete event, we'll send in an
		// early offer from the remote party.
		closeHarness.chanCloser.SendEvent(ctx, &OfferReceivedEvent{})

		// This will cause a self transition back to ShutdownPending.
		closeHarness.assertStateTransitions(&ShutdownPending{})

		// Next, we'll send in a shutdown complete event. The script is
		// incidental to what this test exercises, but a shutdown always
		// carries one, so we supply the remote party's.
		closeHarness.chanCloser.SendEvent(ctx, &ShutdownReceived{
			ShutdownScript: remoteAddr,
		})

		// We should transition to the channel flushing state, then the
		// self event to have this state cache he early offer should
		// follow.
		closeHarness.assertStateTransitions(
			&ChannelFlushing{}, &ChannelFlushing{},
		)

		// If we get the current state, we should see that the offer is
		// cached.
		currentState := assertStateT[*ChannelFlushing](closeHarness)
		require.NotNil(t, currentState.EarlyRemoteOffer)
	})

	// Any other event should be ignored.
	assertUnknownEventFail(t, startingState)

	// Sending a Spend event should transition to CloseFin.
	assertSpendEventCloseFin(t, startingState)
}

// TestRbfChannelFlushingTransitions tests the transitions of the RBF closer
// for the channel flushing state. Once the coast is clear, we should
// transition to the negotiation state.
func TestRbfChannelFlushingTransitions(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	localBalance := lnwire.NewMSatFromSatoshis(10_000)
	remoteBalance := lnwire.NewMSatFromSatoshis(50_000)

	absoluteFee := btcutil.Amount(10_100)

	startingState := &ChannelFlushing{
		ShutdownScripts: ShutdownScripts{
			LocalDeliveryScript:  localAddr,
			RemoteDeliveryScript: remoteAddr,
		},
	}

	flushTemplate := &ChannelFlushed{
		ShutdownBalances: ShutdownBalances{
			LocalBalance:  localBalance,
			RemoteBalance: remoteBalance,
		},
	}

	// When the channel is flushed but the local party cannot cover
	// the closing fee, we should transition directly to
	// ClosingNegotiation without any further intermediate state
	// transitions.
	t.Run("local_cannot_pay_for_fee", func(t *testing.T) {
		firstState := *startingState
		chanFlushedEvent := *flushTemplate

		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](
				&firstState,
			),
		})
		defer closeHarness.stopAndAssert()

		// As part of the set up for this state, we'll have the
		// final absolute fee required be greater than the
		// balance of the local party.
		closeHarness.expectFeeEstimate(absoluteFee, 1)

		// We'll now send in the event which should trigger
		// this code path.
		closeHarness.chanCloser.SendEvent(
			ctx, &chanFlushedEvent,
		)

		// With the event sent, we should now transition
		// straight to the ClosingNegotiation state, with no
		// further state transitions.
		closeHarness.assertStateTransitions(
			&ClosingNegotiation{},
		)
	})

	// When the local party can cover the closing fee,
	// ChannelFlushed drives a normal half-signer iteration: we
	// move to ClosingNegotiation and send a ClosingComplete
	// message.
	t.Run("local_can_pay_for_fee", func(t *testing.T) {
		firstState := *startingState
		flushEvent := *flushTemplate

		// We'll modify the starting balance to be 3x the required
		// fee to ensure that we can pay for the fee.
		flushEvent.ShutdownBalances.LocalBalance = lnwire.NewMSatFromSatoshis( //nolint:ll
			absoluteFee * 3,
		)

		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](
				&firstState,
			),
		})
		defer closeHarness.stopAndAssert()

		localBalance := flushEvent.ShutdownBalances.LocalBalance
		balanceAfterClose := localBalance.ToSatoshis() - absoluteFee

		// From here, we expect the state transition to go
		// back to closing negotiated, for a ClosingComplete
		// message to be sent and then for us to terminate at
		// that state. This is 1/2 of the normal RBF signer
		// flow.
		closeHarness.expectHalfSignerIteration(
			&flushEvent, balanceAfterClose, absoluteFee,
			noDustExpect, false,
		)
	})

	// This tests that if we receive an `OfferReceivedEvent` while in the
	// flushing state, then we'll cache that, and once we receive
	// ChannelFlushed, we'll emit an internal `OfferReceivedEvent` in the
	// negotiation state.
	t.Run("early_offer", func(t *testing.T) {
		firstState := *startingState

		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](
				&firstState,
			),
		})
		defer closeHarness.stopAndAssert()

		flushEvent := *flushTemplate

		// Set up the fee estimate s.t the local party doesn't have
		// balance to close.
		closeHarness.expectFeeEstimate(absoluteFee, 1)

		// First, we'll emit an `OfferReceivedEvent` to simulate an
		// early offer (async network, they determine the channel is
		// "flushed" before we do, and send their offer over).
		remoteOffer := &OfferReceivedEvent{
			SigMsg: lnwire.ClosingComplete{
				FeeSatoshis:  absoluteFee,
				CloserScript: remoteAddr,
				CloseeScript: localAddr,
				ClosingSigs: lnwire.ClosingSigs{
					CloserAndClosee: newSigTlv[tlv.TlvType3]( //nolint:ll
						remoteWireSig,
					),
				},
			},
		}

		closeHarness.chanCloser.SendEvent(ctx, remoteOffer)

		// We should do a self transition, and still be in the
		// ChannelFlushing state.
		closeHarness.assertStateTransitions(&ChannelFlushing{})

		sequence := uint32(mempool.MaxRBFSequence)

		// Now we'll send in the channel flushed event, and assert that
		// this triggers a remote RBF iteration (we process their early
		// offer and send our sig). The state machine handles the
		// cached offer on its own goroutine as soon as it sees the
		// flush event, so all mock expectations must be registered
		// before the event is sent.
		closeHarness.expectRemoteCloseFinalized(
			&localSig, &remoteSig, localAddr, remoteAddr,
			absoluteFee, absoluteFee, false,
		)
		closeHarness.chanCloser.SendEvent(ctx, &flushEvent)
		closeHarness.assertSingleRemoteRbfIteration(
			remoteOffer, absoluteFee, absoluteFee, sequence, true,
			false,
		)
	})

	// Any other event should be ignored.
	assertUnknownEventFail(t, startingState)

	// Sending a Spend event should transition to CloseFin.
	assertSpendEventCloseFin(t, startingState)
}

// testSendOfferRbfIterationLoopNonTap tests the RBF iteration loop for
// non-taproot channels.
func testSendOfferRbfIterationLoopNonTap(t *testing.T,
	closeTerms *CloseChannelTerms,
	sendOfferEvent *SendOfferEvent,
	balanceAfterClose btcutil.Amount,
	absoluteFee btcutil.Amount) {

	t.Run("non_taproot", func(t *testing.T) {
		firstState := &ClosingNegotiation{
			PeerState: lntypes.Dual[AsymmetricPeerState]{
				Local: &LocalCloseStart{
					CloseChannelTerms: closeTerms,
				},
			},
			CloseChannelTerms: closeTerms,
		}

		cfg := &harnessCfg{
			initialState: fn.Some[ProtocolState](
				firstState,
			),
			localUpfrontAddr: fn.Some(localAddr),
		}

		closeHarness := newCloser(t, cfg)
		defer closeHarness.stopAndAssert()

		closeHarness.assertSingleRbfIteration(
			sendOfferEvent, balanceAfterClose, absoluteFee,
			noDustExpect, false,
		)

		rbfFeeBump := chainfee.FeePerKwFloor.FeePerVByte() * 10
		localOffer := &SendOfferEvent{
			TargetFeeRate: rbfFeeBump,
		}

		closeHarness.assertSingleRbfIteration(
			localOffer, balanceAfterClose, absoluteFee,
			noDustExpect, true,
		)
	})
}

func testSendOfferRbfIterationLoopTaproot(t *testing.T,
	closeTerms *CloseChannelTerms,
	sendOfferEvent *SendOfferEvent,
	balanceAfterClose btcutil.Amount,
	absoluteFee btcutil.Amount) {

	t.Run("taproot", func(t *testing.T) {
		firstState := &ClosingNegotiation{
			PeerState: lntypes.Dual[AsymmetricPeerState]{
				Local: &LocalCloseStart{
					CloseChannelTerms: closeTerms,
				},
			},
			CloseChannelTerms: closeTerms,
		}

		firstState.CloseChannelTerms.NonceState = NonceState{
			LocalCloseeNonce: fn.Some(
				lnwire.Musig2Nonce{1, 2, 3},
			),
			RemoteCloseeNonce: fn.Some(
				lnwire.Musig2Nonce{4, 5, 6},
			),
		}
		localState, ok := firstState.PeerState.Local.(*LocalCloseStart)
		require.True(t, ok)
		localState.CloseChannelTerms.NonceState =
			firstState.CloseChannelTerms.NonceState

		cfg := &harnessCfg{
			initialState: fn.Some[ProtocolState](
				firstState,
			),
			localUpfrontAddr: fn.Some(localAddr),
			localMusigSession: fn.Some[MusigSession](
				newMockMusigSession(),
			),
			remoteMusigSession: fn.Some[MusigSession](
				newMockMusigSession(),
			),
		}

		closeHarness := newCloser(t, cfg)
		defer closeHarness.stopAndAssert()

		closeHarness.assertSingleRbfIterationWithNonce(
			sendOfferEvent, balanceAfterClose, absoluteFee,
			noDustExpect, false,
			lnwire.Musig2Nonce{7, 8, 9},
		)

		rbfFeeBump := chainfee.FeePerKwFloor.FeePerVByte() * 10
		localOffer := &SendOfferEvent{
			TargetFeeRate: rbfFeeBump,
		}

		closeHarness.assertSingleRbfIterationWithNonce(
			localOffer, balanceAfterClose, absoluteFee,
			noDustExpect, true,
			lnwire.Musig2Nonce{10, 11, 12},
		)
	})
}

// testRecvOfferRbfLoopIterationsNonTap tests the receive offer RBF loop
// iteration scenario for non-taproot channels.
func testRecvOfferRbfLoopIterationsNonTap(t *testing.T,
	closeTerms *CloseChannelTerms,
	absoluteFee btcutil.Amount) {

	t.Run("non_taproot", func(t *testing.T) {
		closingTerms := *closeTerms
		closingTerms.ShutdownBalances.LocalBalance =
			lnwire.NewMSatFromSatoshis(9000)

		firstState := &ClosingNegotiation{
			PeerState: lntypes.Dual[AsymmetricPeerState]{
				Local: &LocalCloseStart{
					CloseChannelTerms: &closingTerms,
				},
				Remote: &RemoteCloseStart{
					CloseChannelTerms: &closingTerms,
				},
			},
			CloseChannelTerms: &closingTerms,
		}

		cfg := &harnessCfg{
			initialState: fn.Some[ProtocolState](
				firstState,
			),
			localUpfrontAddr: fn.Some(localAddr),
		}

		closeHarness := newCloser(t, cfg)
		defer closeHarness.stopAndAssert()

		balanceAfterClose := closingTerms.ShutdownBalances.RemoteBalance.ToSatoshis() - absoluteFee //nolint:ll
		sequence := uint32(mempool.MaxRBFSequence)

		feeOffer := &OfferReceivedEvent{
			SigMsg: lnwire.ClosingComplete{
				CloserScript: remoteAddr,
				CloseeScript: localAddr,
				FeeSatoshis:  absoluteFee,
				LockTime:     1,
				ClosingSigs: lnwire.ClosingSigs{
					CloserAndClosee: newSigTlv[tlv.TlvType3]( //nolint:ll
						remoteWireSig,
					),
				},
			},
		}

		closeHarness.assertSingleRemoteRbfIteration(
			feeOffer, balanceAfterClose, absoluteFee,
			sequence, false, true,
		)

		feeOffer.SigMsg.FeeSatoshis += 1000
		absoluteFee = feeOffer.SigMsg.FeeSatoshis
		closeHarness.assertSingleRemoteRbfIteration(
			feeOffer, balanceAfterClose, absoluteFee,
			sequence, true, true,
		)

		closeHarness.assertNoStateTransitions()
	})
}

// testRecvOfferRbfLoopIterationsTaproot tests the receive offer RBF loop
// iteration scenario for taproot channels.
func testRecvOfferRbfLoopIterationsTaproot(t *testing.T,
	closeTerms *CloseChannelTerms,
	absoluteFee btcutil.Amount) {

	t.Run("taproot", func(t *testing.T) {
		closingTerms := *closeTerms
		closingTerms.ShutdownBalances.LocalBalance =
			lnwire.NewMSatFromSatoshis(9000)

		firstState := &ClosingNegotiation{
			PeerState: lntypes.Dual[AsymmetricPeerState]{
				Local: &LocalCloseStart{
					CloseChannelTerms: &closingTerms,
				},
				Remote: &RemoteCloseStart{
					CloseChannelTerms: &closingTerms,
				},
			},
			CloseChannelTerms: &closingTerms,
		}

		nonceState := NonceState{
			LocalCloseeNonce: fn.Some(
				lnwire.Musig2Nonce{1, 2, 3},
			),
			RemoteCloseeNonce: fn.Some(
				lnwire.Musig2Nonce{4, 5, 6},
			),
		}
		firstState.CloseChannelTerms.NonceState = nonceState

		localState, ok := firstState.PeerState.Local.(*LocalCloseStart)
		require.True(t, ok)
		localState.CloseChannelTerms.NonceState = nonceState

		remoteState, ok := firstState.PeerState.Remote.(*RemoteCloseStart) //nolint:ll
		require.True(t, ok)
		remoteState.CloseChannelTerms.NonceState = nonceState

		cfg := &harnessCfg{
			initialState: fn.Some[ProtocolState](
				firstState,
			),
			localUpfrontAddr: fn.Some(localAddr),
			localMusigSession: fn.Some[MusigSession](
				newMockMusigSession(),
			),
			remoteMusigSession: fn.Some[MusigSession](
				newMockMusigSession(),
			),
		}

		closeHarness := newCloser(t, cfg)
		defer closeHarness.stopAndAssert()

		balanceAfterClose := closingTerms.ShutdownBalances.RemoteBalance.ToSatoshis() - absoluteFee //nolint:ll
		sequence := uint32(mempool.MaxRBFSequence)

		closingSigs := lnwire.TaprootClosingSigs{
			CloserAndClosee: newPartialSigWithNonceTlv[tlv.TlvType7]( //nolint:ll
				lnwire.PartialSigWithNonce{
					PartialSig: lnwire.PartialSig{
						Sig: btcec.ModNScalar{},
					},
					Nonce: lnwire.Musig2Nonce{
						10, 11, 12,
					},
				},
			),
		}
		feeOffer := &OfferReceivedEvent{
			SigMsg: lnwire.ClosingComplete{
				CloserScript:       remoteAddr,
				CloseeScript:       localAddr,
				FeeSatoshis:        absoluteFee,
				LockTime:           1,
				TaprootClosingSigs: closingSigs,
			},
		}

		closeHarness.assertSingleRemoteRbfIteration(
			feeOffer, balanceAfterClose, absoluteFee,
			sequence, false, true,
		)

		feeOffer.SigMsg.FeeSatoshis += 1000
		absoluteFee = feeOffer.SigMsg.FeeSatoshis
		closeHarness.assertSingleRemoteRbfIteration(
			feeOffer, balanceAfterClose, absoluteFee,
			sequence, true, true,
		)

		closeHarness.assertNoStateTransitions()
	})
}

// testSendOfferIterationNoDustNonTap tests the send offer iteration
// scenario for non-taproot channels.
func testSendOfferIterationNoDustNonTap(t *testing.T,
	startingState *ClosingNegotiation,
	sendOfferEvent *SendOfferEvent,
	balanceAfterClose btcutil.Amount,
	absoluteFee btcutil.Amount) {

	t.Run("non_taproot", func(t *testing.T) {
		testStartingState := *startingState

		cfg := &harnessCfg{
			initialState: fn.Some[ProtocolState](
				&testStartingState,
			),
		}

		closeHarness := newCloser(t, cfg)
		defer closeHarness.stopAndAssert()

		closeHarness.assertSingleRbfIteration(
			sendOfferEvent, balanceAfterClose, absoluteFee,
			noDustExpect, false,
		)
	})
}

// testSendOfferIterationNoDustTaproot tests the send offer iteration
// scenario for taproot channels.
func testSendOfferIterationNoDustTaproot(t *testing.T,
	startingState *ClosingNegotiation,
	sendOfferEvent *SendOfferEvent,
	balanceAfterClose btcutil.Amount,
	absoluteFee btcutil.Amount) {

	t.Run("taproot", func(t *testing.T) {
		nextCloseeNonce := lnwire.Musig2Nonce{7, 8, 9}

		testStartingState := *startingState
		testStartingState.CloseChannelTerms.NonceState = NonceState{
			LocalCloseeNonce: fn.Some(
				lnwire.Musig2Nonce{1, 2, 3},
			),
			RemoteCloseeNonce: fn.Some(
				lnwire.Musig2Nonce{4, 5, 6},
			),
		}

		localState, ok := testStartingState.PeerState.Local.(*LocalCloseStart) //nolint:ll
		require.True(t, ok)
		localState.CloseChannelTerms.NonceState =
			testStartingState.CloseChannelTerms.NonceState

		cfg := &harnessCfg{
			initialState: fn.Some[ProtocolState](
				&testStartingState,
			),
			localMusigSession: fn.Some[MusigSession](
				newMockMusigSession(),
			),
			remoteMusigSession: fn.Some[MusigSession](
				newMockMusigSession(),
			),
		}

		closeHarness := newCloser(t, cfg)
		defer closeHarness.stopAndAssert()

		closeHarness.assertSingleRbfIterationWithNonce(
			sendOfferEvent, balanceAfterClose, absoluteFee,
			noDustExpect, false, nextCloseeNonce,
		)

		// Verify nonce state was updated with new closee nonce.
		currentState := assertStateT[*ClosingNegotiation](
			closeHarness,
		)
		require.True(
			t,
			currentState.CloseChannelTerms.NonceState.RemoteCloseeNonce.IsSome(), //nolint:ll
		)
		require.Equal(
			t, nextCloseeNonce,
			currentState.CloseChannelTerms.NonceState.RemoteCloseeNonce.UnwrapOr(lnwire.Musig2Nonce{}), //nolint:ll
		)
	})
}

// TestRbfCloseClosingNegotiationLocal tests the local portion of the primary
// RBF close loop. We should be able to transition to a close state, get a sig,
// then restart all over again to re-request a signature at a new higher fee
// rate.
func TestRbfCloseClosingNegotiationLocal(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	localBalance := lnwire.NewMSatFromSatoshis(40_000)
	remoteBalance := lnwire.NewMSatFromSatoshis(50_000)

	absoluteFee := btcutil.Amount(10_100)

	closeTerms := &CloseChannelTerms{
		ShutdownBalances: ShutdownBalances{
			LocalBalance:  localBalance,
			RemoteBalance: remoteBalance,
		},
		ShutdownScripts: ShutdownScripts{
			LocalDeliveryScript:  localAddr,
			RemoteDeliveryScript: remoteAddr,
		},
	}
	startingState := &ClosingNegotiation{
		PeerState: lntypes.Dual[AsymmetricPeerState]{
			Local: &LocalCloseStart{
				CloseChannelTerms: closeTerms,
			},
		},
		CloseChannelTerms: closeTerms,
	}

	sendOfferEvent := &SendOfferEvent{
		TargetFeeRate: chainfee.FeePerKwFloor.FeePerVByte(),
	}

	balanceAfterClose := localBalance.ToSatoshis() - absoluteFee

	// TODO(roasbeef): add test case for error state validation, then resume

	// In this state, we'll simulate deciding that we need to send a new
	// offer to the remote party.
	t.Run("send_offer_iteration_no_dust", func(t *testing.T) {
		testSendOfferIterationNoDustNonTap(
			t, startingState, sendOfferEvent,
			balanceAfterClose, absoluteFee,
		)
		testSendOfferIterationNoDustTaproot(
			t, startingState, sendOfferEvent,
			balanceAfterClose, absoluteFee,
		)
	})

	// We'll run a similar test as above, but verify that if more than one
	// sig field is set, we error out.
	t.Run("send_offer_too_many_sigs_received", func(t *testing.T) {
		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](startingState),
		})
		defer closeHarness.stopAndAssert()

		// We'll kick off the test as normal, triggering a send offer
		// event to advance the state machine.
		closeHarness.expectHalfSignerIteration(
			sendOfferEvent, balanceAfterClose, absoluteFee,
			noDustExpect, false,
		)

		// We'll now craft the local sig received event, but this time
		// we'll specify 2 signature fields.
		localSigEvent := &LocalSigReceived{
			SigMsg: lnwire.ClosingSig{
				CloserScript: localAddr,
				CloseeScript: remoteAddr,
				ClosingSigs: lnwire.ClosingSigs{
					CloserNoClosee: newSigTlv[tlv.TlvType1](
						remoteWireSig,
					),
					CloserAndClosee: newSigTlv[tlv.TlvType3]( //nolint:ll
						remoteWireSig,
					),
				},
			},
		}

		closeHarness.sendEventAndExpectFailure(
			ctx, localSigEvent, ErrTooManySigs,
		)
	})

	// Next, we'll verify that if the balance of the remote party is dust,
	// then the proper sig field is set.
	t.Run("send_offer_iteration_remote_dust", func(t *testing.T) {
		// We'll modify the starting state to reduce the balance of the
		// remote party to something that'll be dust.
		newCloseTerms := *closeTerms
		newCloseTerms.ShutdownBalances.RemoteBalance = 100
		firstState := &ClosingNegotiation{
			PeerState: lntypes.Dual[AsymmetricPeerState]{
				Local: &LocalCloseStart{
					CloseChannelTerms: &newCloseTerms,
				},
			},
			CloseChannelTerms: &newCloseTerms,
		}

		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](firstState),
		})
		defer closeHarness.stopAndAssert()

		// We'll kick off the half iteration as normal, but this time
		// we expect that the remote party's output is dust, so the
		// proper field is set.
		closeHarness.expectHalfSignerIteration(
			sendOfferEvent, balanceAfterClose, absoluteFee,
			remoteDustExpect, false,
		)
	})

	// Similarly, we'll verify that if our final closing balance is dust,
	// then we send the sig that omits our output.
	t.Run("send_offer_iteration_local_dust", func(t *testing.T) {
		firstState := &ClosingNegotiation{
			PeerState: lntypes.Dual[AsymmetricPeerState]{
				Local: &LocalCloseStart{
					CloseChannelTerms: closeTerms,
				},
			},
			CloseChannelTerms: closeTerms,
		}

		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](firstState),
		})
		defer closeHarness.stopAndAssert()

		// We'll kick off the half iteration as normal, but this time
		// we'll have our balance after close be dust, so we expect
		// that the local output is dust in the sig we send.
		dustBalance := btcutil.Amount(100)
		closeHarness.expectHalfSignerIteration(
			sendOfferEvent, dustBalance, absoluteFee,
			localDustExpect, false,
		)
	})

	// In this test, we'll assert that we're able to restart the RBF loop
	// to trigger additional signature iterations.
	t.Run("send_offer_rbf_wrong_local_script", func(t *testing.T) {
		firstState := &ClosingNegotiation{
			PeerState: lntypes.Dual[AsymmetricPeerState]{
				Local: &LocalCloseStart{
					CloseChannelTerms: closeTerms,
				},
			},
			CloseChannelTerms: closeTerms,
		}

		closeHarness := newCloser(t, &harnessCfg{
			initialState:     fn.Some[ProtocolState](firstState),
			localUpfrontAddr: fn.Some(localAddr),
		})
		defer closeHarness.stopAndAssert()

		// The remote party will send a ClosingSig message, but with the
		// wrong local script. We should expect an error.
		// We'll send this message in directly, as we shouldn't get any
		// further in the process.
		// assuming we start in this negotiation state.
		localSigEvent := &LocalSigReceived{
			SigMsg: lnwire.ClosingSig{
				CloserScript: remoteAddr,
				CloseeScript: remoteAddr,
				ClosingSigs: lnwire.ClosingSigs{
					CloserAndClosee: newSigTlv[tlv.TlvType3]( //nolint:ll
						remoteWireSig,
					),
				},
			},
		}
		closeHarness.sendEventAndExpectFailure(
			ctx, localSigEvent, ErrWrongLocalScript,
		)
	})

	// In this test, we'll assert that we're able to restart the RBF loop
	// to trigger additional signature iterations.
	t.Run("send_offer_rbf_iteration_loop", func(t *testing.T) {
		testSendOfferRbfIterationLoopNonTap(
			t, closeTerms, sendOfferEvent,
			balanceAfterClose, absoluteFee,
		)
		testSendOfferRbfIterationLoopTaproot(
			t, closeTerms, sendOfferEvent,
			balanceAfterClose, absoluteFee,
		)
	})

	// Make sure that we'll go to the error state if we try to try a close
	// that we can't pay for.
	t.Run("send_offer_cannot_pay_for_fees", func(t *testing.T) {
		firstState := &ClosingNegotiation{
			PeerState: lntypes.Dual[AsymmetricPeerState]{
				Local: &LocalCloseStart{
					CloseChannelTerms: closeTerms,
				},
			},
			CloseChannelTerms: closeTerms,
		}

		closeHarness := newCloser(t, &harnessCfg{
			initialState:     fn.Some[ProtocolState](firstState),
			localUpfrontAddr: fn.Some(localAddr),
		})
		defer closeHarness.stopAndAssert()

		// We'll prep to return an absolute fee that's much higher than
		// the amount we have in the channel.
		closeHarness.expectFeeEstimate(btcutil.SatoshiPerBitcoin, 1)

		rbfFeeBump := chainfee.FeePerKwFloor.FeePerVByte()
		localOffer := &SendOfferEvent{
			TargetFeeRate: rbfFeeBump,
		}

		// Next, we'll send in this event, which should fail as we can't
		// actually pay for fees.
		closeHarness.chanCloser.SendEvent(ctx, localOffer)

		// We should transition to the CloseErr (within
		// ClosingNegotiation) state.
		closeHarness.assertStateTransitions(&ClosingNegotiation{})

		// If we get the state, we should see the expected ErrState.
		currentState := assertStateT[*ClosingNegotiation](closeHarness)

		closeErrState, ok := currentState.PeerState.GetForParty(
			lntypes.Local,
		).(*CloseErr)
		require.True(t, ok)
		require.IsType(
			t, &ErrStateCantPayForFee{}, closeErrState.ErrState,
		)
	})

	// Any other event should be ignored.
	assertUnknownEventFail(t, startingState)

	// Sending a Spend event should transition to CloseFin.
	assertSpendEventCloseFin(t, startingState)
}

// TestValidateSigTypeMatchesChannelType tests that taproot channels reject
// regular signatures and non-taproot channels reject taproot signatures.
func TestValidateSigTypeMatchesChannelType(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name          string
		isTaproot     bool
		sendTaproot   bool
		expectedError string
	}{
		{
			name:        "taproot channel with regular sig",
			isTaproot:   true,
			sendTaproot: false,
			expectedError: "taproot channel requires taproot " +
				"signature",
		},
		{
			name:        "regular channel with taproot sig",
			isTaproot:   false,
			sendTaproot: true,
			expectedError: "non-taproot channel requires regular " +
				"signatures",
		},
		{
			name:        "taproot channel with taproot sig",
			isTaproot:   true,
			sendTaproot: true,
		},
		{
			name:        "regular channel with regular sig",
			isTaproot:   false,
			sendTaproot: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			// Create a message with mismatched signature type
			var sigMsg lnwire.ClosingSig
			if tc.sendTaproot {
				// Send taproot signature using
				// TaprootPartialSigs. Create a
				// dummy partial sig.
				var scalar btcec.ModNScalar
				scalar.SetByteSlice(localSchnorrSigBytes[:32])
				partialSig := lnwire.PartialSig{Sig: scalar}

				sigMsg.TaprootPartialSigs.CloserAndClosee = tlv.SomeRecordT( //nolint:ll
					tlv.NewRecordT[tlv.TlvType7](
						partialSig,
					),
				)

				testNonce := lnwire.Musig2Nonce{7, 8, 9}
				sigMsg.NextCloseeNonce = tlv.SomeRecordT( //nolint:ll
					tlv.NewRecordT[tlv.TlvType22](
						testNonce,
					),
				)
			} else {
				sigs := &sigMsg.ClosingSigs
				sigs.CloserAndClosee = tlv.SomeRecordT(
					tlv.NewRecordT[tlv.TlvType3](
						localSigWire,
					),
				)
			}

			sigResult, nonce := validateAndExtractSigAndNonce(
				sigMsg, tc.isTaproot,
			)

			if tc.expectedError != "" {
				_, err := sigResult.Unpack()
				require.Error(t, err)
				require.Contains(
					t, err.Error(), tc.expectedError,
				)
			} else {
				sig, err := sigResult.Unpack()
				require.NoError(t, err)
				require.NotNil(t, sig)

				if tc.isTaproot {
					require.True(t, nonce.IsSome())
				}
			}
		})
	}
}

// TestRbfCloseClosingNegotiationRemote tests that state machine is able to
// handle RBF iterations to sign for the closing transaction of the remote
// party.
func TestRbfCloseClosingNegotiationRemote(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	localBalance := lnwire.NewMSatFromSatoshis(40_000)
	remoteBalance := lnwire.NewMSatFromSatoshis(50_000)

	absoluteFee := btcutil.Amount(10_100)

	closeTerms := &CloseChannelTerms{
		ShutdownBalances: ShutdownBalances{
			LocalBalance:  localBalance,
			RemoteBalance: remoteBalance,
		},
		ShutdownScripts: ShutdownScripts{
			LocalDeliveryScript:  localAddr,
			RemoteDeliveryScript: remoteAddr,
		},
	}
	startingState := &ClosingNegotiation{
		PeerState: lntypes.Dual[AsymmetricPeerState]{
			Local: &LocalCloseStart{
				CloseChannelTerms: closeTerms,
			},
			Remote: &RemoteCloseStart{
				CloseChannelTerms: closeTerms,
			},
		},
		CloseChannelTerms: closeTerms,
	}

	balanceAfterClose := remoteBalance.ToSatoshis() - absoluteFee
	sequence := uint32(mempool.MaxRBFSequence)

	// This case tests that if we receive a signature from the remote
	// party, where they can't pay for the fees, we exit.
	t.Run("recv_offer_cannot_pay_for_fees", func(t *testing.T) {
		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](startingState),
		})
		defer closeHarness.stopAndAssert()

		// We'll send in a new fee proposal, but the proposed fee will
		// be higher than the remote party's balance.
		event := &OfferReceivedEvent{
			SigMsg: lnwire.ClosingComplete{
				CloserScript: remoteAddr,
				CloseeScript: localAddr,
				FeeSatoshis:  absoluteFee * 10,
			},
		}

		closeHarness.sendEventAndExpectFailure(
			ctx, event, ErrRemoteCannotPay,
		)
		closeHarness.assertNoStateTransitions()
	})

	// If our balance, is dust, then the remote party should send a
	// signature that doesn't include our output.
	t.Run("recv_offer_err_closer_no_closee", func(t *testing.T) {
		// We'll modify our local balance to be dust.
		closingTerms := *closeTerms
		closingTerms.ShutdownBalances.LocalBalance = 100

		firstState := &ClosingNegotiation{
			PeerState: lntypes.Dual[AsymmetricPeerState]{
				Local: &LocalCloseStart{
					CloseChannelTerms: &closingTerms,
				},
				Remote: &RemoteCloseStart{
					CloseChannelTerms: &closingTerms,
				},
			},
			CloseChannelTerms: &closingTerms,
		}

		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](firstState),
		})
		defer closeHarness.stopAndAssert()

		// Our balance is dust, so we should reject this signature that
		// includes our output.
		event := &OfferReceivedEvent{
			SigMsg: lnwire.ClosingComplete{
				FeeSatoshis:  absoluteFee,
				CloserScript: remoteAddr,
				CloseeScript: localAddr,
				ClosingSigs: lnwire.ClosingSigs{
					CloserAndClosee: newSigTlv[tlv.TlvType3]( //nolint:ll
						remoteWireSig,
					),
				},
			},
		}
		closeHarness.sendEventAndExpectFailure(
			ctx, event, ErrCloserNoClosee,
		)
		closeHarness.assertNoStateTransitions()
	})

	// If no balances are dust, then they should send a sig covering both
	// outputs.
	t.Run("recv_offer_err_closer_and_closee", func(t *testing.T) {
		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](startingState),
		})
		defer closeHarness.stopAndAssert()

		// Both balances are above dust, we should reject this
		// signature as it excludes an output.
		event := &OfferReceivedEvent{
			SigMsg: lnwire.ClosingComplete{
				FeeSatoshis:  absoluteFee,
				CloserScript: remoteAddr,
				CloseeScript: localAddr,
				ClosingSigs: lnwire.ClosingSigs{
					CloserNoClosee: newSigTlv[tlv.TlvType1]( //nolint:ll
						remoteWireSig,
					),
				},
			},
		}
		closeHarness.sendEventAndExpectFailure(
			ctx, event, ErrCloserAndClosee,
		)
		closeHarness.assertNoStateTransitions()
	})

	t.Run("recv_offer_closee_only_reply", func(t *testing.T) {
		terms := *closeTerms
		terms.RemoteBalance = lnwire.NewMSatFromSatoshis(
			absoluteFee + 10000,
		)
		state := &ClosingNegotiation{
			PeerState: lntypes.Dual[AsymmetricPeerState]{
				Remote: &RemoteCloseStart{
					CloseChannelTerms: &terms,
				},
			},
			CloseChannelTerms: &terms,
		}
		h := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](state),
		})
		defer h.stopAndAssert()

		h.expectNewCloseSig(localAddr, remoteAddr, absoluteFee, 1)
		h.expectCloseFinalized(
			&localSig, &remoteSig, localAddr, remoteAddr,
			absoluteFee, 1, false,
		)
		matcher := func(msg *lnwire.ClosingSig) bool {
			return msg.ClosingSigs.NoCloserClosee.IsSome() &&
				msg.ClosingSigs.CloserAndClosee.IsNone() &&
				msg.ClosingSigs.CloserNoClosee.IsNone()
		}
		h.expectMsgSent(singleMsgMatcher(matcher))
		h.chanCloser.SendEvent(ctx, &OfferReceivedEvent{
			SigMsg: lnwire.ClosingComplete{
				FeeSatoshis:  absoluteFee,
				CloserScript: remoteAddr,
				CloseeScript: localAddr,
				ClosingSigs: lnwire.ClosingSigs{
					NoCloserClosee: newSigTlv[tlv.TlvType2](
						remoteWireSig,
					),
				},
			},
		})
		h.assertStateTransitions(&ClosingNegotiation{})
		h.waitForMsgSent()
	})

	// When both CloserNoClosee AND CloserAndClosee are present (which is
	// spec-compliant), the closee should select CloserAndClosee when local
	// output is not dust.
	t.Run("recv_offer_both_sigs_present", func(t *testing.T) {
		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](startingState),
		})
		defer closeHarness.stopAndAssert()

		// Per BOLT spec, when closee's output is not dust, sender MUST
		// send both CloserNoClosee and CloserAndClosee sigs. The
		// receiver should select CloserAndClosee.
		event := &OfferReceivedEvent{
			SigMsg: lnwire.ClosingComplete{
				FeeSatoshis:  absoluteFee,
				CloserScript: remoteAddr,
				CloseeScript: localAddr,
				ClosingSigs: lnwire.ClosingSigs{
					CloserNoClosee: newSigTlv[tlv.TlvType1]( //nolint:ll
						remoteWireSig,
					),
					CloserAndClosee: newSigTlv[tlv.TlvType3]( //nolint:ll
						remoteWireSig,
					),
				},
			},
		}

		balanceAfterClose := localBalance.ToSatoshis() - absoluteFee
		closeHarness.expectRemoteCloseFinalized(
			&localSig, &remoteSig, localAddr, remoteAddr,
			absoluteFee, balanceAfterClose, false,
		)

		closeHarness.chanCloser.SendEvent(ctx, event)

		// We should remain in ClosingNegotiation (outer state doesn't
		// change when receiving an offer). We also shouldn't have
		// errored out.
		closeHarness.assertStateTransitions(&ClosingNegotiation{})
	})

	// If everything lines up, then we should be able to do multiple RBF
	// loops to enable the remote party to sign.new versions of the co-op
	// close transaction.
	t.Run("recv_offer_rbf_loop_iterations", func(t *testing.T) {
		testRecvOfferRbfLoopIterationsNonTap(
			t, closeTerms, absoluteFee,
		)
		testRecvOfferRbfLoopIterationsTaproot(
			t, closeTerms, absoluteFee,
		)
	})

	// This tests that if we get an offer that has the wrong local script,
	// then we'll emit a hard error.
	t.Run("recv_offer_wrong_local_script", func(t *testing.T) {
		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](startingState),
		})
		defer closeHarness.stopAndAssert()

		// The remote party will send a ClosingComplete message, but
		// with the wrong local script. We should expect an error.
		// We'll send our remote addr as the Closee script, which should
		// trigger an error.
		event := &OfferReceivedEvent{
			SigMsg: lnwire.ClosingComplete{
				FeeSatoshis:  absoluteFee,
				CloserScript: remoteAddr,
				CloseeScript: remoteAddr,
				ClosingSigs: lnwire.ClosingSigs{
					CloserNoClosee: newSigTlv[tlv.TlvType1]( //nolint:ll
						remoteWireSig,
					),
				},
			},
		}
		closeHarness.sendEventAndExpectFailure(
			ctx, event, ErrWrongLocalScript,
		)
		closeHarness.assertNoStateTransitions()
	})

	// If we receive an offer from the remote party with a different remote
	// script, then this ensures that we'll process that and use that create
	// the next offer.
	t.Run("recv_offer_remote_addr_change", func(t *testing.T) {
		closingTerms := *closeTerms

		firstState := &ClosingNegotiation{
			PeerState: lntypes.Dual[AsymmetricPeerState]{
				Local: &LocalCloseStart{
					CloseChannelTerms: &closingTerms,
				},
				Remote: &RemoteCloseStart{
					CloseChannelTerms: &closingTerms,
				},
			},
			CloseChannelTerms: &closingTerms,
		}

		closeHarness := newCloser(t, &harnessCfg{
			initialState:     fn.Some[ProtocolState](firstState),
			localUpfrontAddr: fn.Some(localAddr),
		})
		defer closeHarness.stopAndAssert()

		// This time, the close request sent by the remote party will
		// modify their normal remote address. This should cause us to
		// recognize this, and counter sign the proper co-op close
		// transaction.
		newRemoteAddr := lnwire.DeliveryAddress(append(
			[]byte{txscript.OP_1, txscript.OP_DATA_32},
			bytes.Repeat([]byte{0x03}, 32)...,
		))
		feeOffer := &OfferReceivedEvent{
			SigMsg: lnwire.ClosingComplete{
				CloserScript: newRemoteAddr,
				CloseeScript: localAddr,
				FeeSatoshis:  absoluteFee,
				LockTime:     1,
				ClosingSigs: lnwire.ClosingSigs{
					CloserAndClosee: newSigTlv[tlv.TlvType3]( //nolint:ll
						remoteWireSig,
					),
				},
			},
		}

		// As we're already in the negotiation phase, we'll now trigger
		// a new iteration by having the remote party send a new offer
		// sig.
		closeHarness.assertSingleRemoteRbfIteration(
			feeOffer, balanceAfterClose, absoluteFee, sequence,
			false, true,
		)
	})

	// Any other event should be ignored.
	assertUnknownEventFail(t, startingState)

	// Sending a Spend event should transition to CloseFin.
	assertSpendEventCloseFin(t, startingState)
}

// TestRbfCloseErr tests that the state machine is able to properly restart
// the state machine if we encounter an error.
func TestRbfCloseErr(t *testing.T) {
	localBalance := lnwire.NewMSatFromSatoshis(40_000)
	remoteBalance := lnwire.NewMSatFromSatoshis(50_000)

	closeTerms := &CloseChannelTerms{
		ShutdownBalances: ShutdownBalances{
			LocalBalance:  localBalance,
			RemoteBalance: remoteBalance,
		},
		ShutdownScripts: ShutdownScripts{
			LocalDeliveryScript:  localAddr,
			RemoteDeliveryScript: remoteAddr,
		},
	}
	startingState := &ClosingNegotiation{
		PeerState: lntypes.Dual[AsymmetricPeerState]{
			Local: &CloseErr{
				CloseChannelTerms: closeTerms,
			},
		},
		CloseChannelTerms: closeTerms,
	}

	absoluteFee := btcutil.Amount(10_100)
	balanceAfterClose := localBalance.ToSatoshis() - absoluteFee

	// From the error state, we should be able to kick off a new iteration
	// for a local fee bump.
	t.Run("send_offer_restart", func(t *testing.T) {
		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](startingState),
		})
		defer closeHarness.stopAndAssert()

		rbfFeeBump := chainfee.FeePerKwFloor.FeePerVByte()
		localOffer := &SendOfferEvent{
			TargetFeeRate: rbfFeeBump,
		}

		// Now we expect that another full RBF iteration takes place
		// (we initiate a new local sig). Restarting from CloseErr
		// produces an extra ClosingNegotiation transition from the
		// internal requeue, same as a regular iteration.
		closeHarness.assertSingleRbfIteration(
			localOffer, balanceAfterClose, absoluteFee,
			noDustExpect, true,
		)
	})

	// From the error state, we should be able to handle the remote party
	// kicking off a new iteration for a fee bump.
	t.Run("recv_offer_restart", func(t *testing.T) {
		startingState := &ClosingNegotiation{
			PeerState: lntypes.Dual[AsymmetricPeerState]{
				Remote: &CloseErr{
					CloseChannelTerms: closeTerms,
					Party:             lntypes.Remote,
				},
			},
			CloseChannelTerms: closeTerms,
		}

		closeHarness := newCloser(t, &harnessCfg{
			initialState:     fn.Some[ProtocolState](startingState),
			localUpfrontAddr: fn.Some(localAddr),
		})
		defer closeHarness.stopAndAssert()

		feeOffer := &OfferReceivedEvent{
			SigMsg: lnwire.ClosingComplete{
				CloserScript: remoteAddr,
				CloseeScript: localAddr,
				FeeSatoshis:  absoluteFee,
				LockTime:     1,
				ClosingSigs: lnwire.ClosingSigs{
					CloserAndClosee: newSigTlv[tlv.TlvType3]( //nolint:ll
						remoteWireSig,
					),
				},
			},
		}

		sequence := uint32(mempool.MaxRBFSequence)

		// As we're already in the negotiation phase, we'll now
		// trigger a new iteration by having the remote party send
		// a new offer sig. Restarting from CloseErr produces an
		// extra ClosingNegotiation transition from the internal
		// requeue, same as a regular iteration.
		closeHarness.assertSingleRemoteRbfIteration(
			feeOffer, balanceAfterClose, absoluteFee, sequence,
			true, true,
		)
	})

	// Sending a Spend event should transition to CloseFin.
	assertSpendEventCloseFin(t, startingState)
}

// generateTestNonce creates a test musig2 nonce for testing.
func generateTestNonce(t *testing.T) *musig2.Nonces {
	t.Helper()

	// Generate a dummy private key for nonce generation.
	privKey, err := btcec.NewPrivateKey()
	require.NoError(t, err)

	nonce, err := musig2.GenNonces(musig2.WithPublicKey(privKey.PubKey()))
	require.NoError(t, err)

	return nonce
}

// TestTaprootNonceHandling tests the taproot nonce handling functionality
// in the RBF cooperative close state machine.
func TestTaprootNonceHandling(t *testing.T) {
	t.Parallel()

	closeHarness := newCloser(t, &harnessCfg{
		localUpfrontAddr: fn.Some(localAddr),
	})
	defer closeHarness.stopAndAssert()

	// Set up mock MusigSessions to indicate this is a taproot channel.
	mockLocalSession := newMockMusigSession()
	mockRemoteSession := newMockMusigSession()
	closeHarness.env.LocalMusigSession = mockLocalSession
	closeHarness.env.RemoteMusigSession = mockRemoteSession

	closeHarness.expectShutdownEvents(shutdownExpect{
		isInitiator:  false,
		allowSend:    false,
		recvShutdown: true,
	})

	remoteNonce := generateTestNonce(t)
	shutdownEvent := &ShutdownReceived{
		ShutdownScript: remoteAddr,
		BlockHeight:    100,
		RemoteShutdownNonce: fn.Some(lnwire.Musig2Nonce(
			remoteNonce.PubNonce,
		)),
	}

	// Send the shutdown event and verify state transition. We should
	// transition to ShutdownPending.
	closeHarness.chanCloser.SendEvent(
		t.Context(), shutdownEvent,
	)

	closeHarness.assertStateTransitions(&ShutdownPending{})

	// Verify the state transition occurred and the nonce was stored.
	currentState := assertStateT[*ShutdownPending](closeHarness)
	require.True(t, currentState.NonceState.RemoteCloseeNonce.IsSome(),
		"remote closee nonce should be stored")

	storedNonce := currentState.NonceState.RemoteCloseeNonce.UnwrapOrFail(t)
	require.Equal(
		t, lnwire.Musig2Nonce(remoteNonce.PubNonce), storedNonce,
		"stored nonce should match received nonce",
	)
}

// TestNextCloseeNonceStorageFromClosingSig tests that
// updateAndValidateCloseTerms does NOT modify RemoteCloseeNonce. The nonce
// rotation is handled by LocalOfferSent.ProcessEvent, keeping close term
// validation separate from nonce state management.
func TestNextCloseeNonceStorageFromClosingSig(t *testing.T) {
	t.Parallel()

	// Create a closing negotiation state with taproot.
	originalNonce := lnwire.Musig2Nonce{4, 5, 6}
	closeTerms := &CloseChannelTerms{
		ShutdownScripts: ShutdownScripts{
			LocalDeliveryScript:  localAddr,
			RemoteDeliveryScript: remoteAddr,
		},
		NonceState: NonceState{
			LocalCloseeNonce:  fn.Some(lnwire.Musig2Nonce{1, 2, 3}),
			RemoteCloseeNonce: fn.Some(originalNonce),
		},
	}

	negotiation := &ClosingNegotiation{
		CloseChannelTerms: closeTerms,
	}

	// Create a LocalSigReceived event with NextCloseeNonce for the next
	// round.
	nextCloseeNonce := lnwire.Musig2Nonce{10, 11, 12}
	sigEvent := &LocalSigReceived{
		SigMsg: lnwire.ClosingSig{
			CloserScript: localAddr,
			CloseeScript: remoteAddr,
			FeeSatoshis:  btcutil.Amount(1000),
			LockTime:     1,
			TaprootPartialSigs: lnwire.TaprootPartialSigs{
				CloserAndClosee: tlv.SomeRecordT(
					tlv.NewRecordT[tlv.TlvType7](
						lnwire.PartialSig{
							Sig: btcec.ModNScalar{},
						},
					),
				),
			},
			NextCloseeNonce: tlv.SomeRecordT(
				tlv.NewRecordT[tlv.TlvType22](nextCloseeNonce),
			),
		},
	}

	// updateAndValidateCloseTerms should only validate close terms, not
	// update the nonce. The nonce rotation happens in
	// LocalOfferSent.ProcessEvent.
	env := &Environment{ChainParams: chaincfg.RegressionNetParams}
	err := negotiation.updateAndValidateCloseTerms(sigEvent, env)
	require.NoError(t, err)

	// Verify the RemoteCloseeNonce was NOT modified — it should still
	// hold the original nonce from shutdown.
	storedNonce := negotiation.NonceState.RemoteCloseeNonce.UnwrapOrFail(t)
	require.Equal(
		t, originalNonce, storedNonce,
		"updateAndValidateCloseTerms should not modify "+
			"RemoteCloseeNonce",
	)
}

// TestProcessRemoteTaprootSigWithSignerNonce tests that processRemoteTaprootSig
// properly initializes the musig session with the nonce from
// PartialSigWithNonce.
func TestProcessRemoteTaprootSigWithSignerNonce(t *testing.T) {
	t.Parallel()

	// Create a mock musig session that tracks InitRemoteNonce calls
	mockRemoteMusig := newMockMusigSession()

	// The session should already be initialized from shutdown
	mockRemoteMusig.remoteNonceInited = true
	mockRemoteMusig.remoteNonce = musig2.Nonces{
		PubNonce: lnwire.Musig2Nonce{4, 5, 6},
	}

	env := &Environment{
		RemoteMusigSession: mockRemoteMusig,
	}

	// Create a ClosingComplete message with signer nonce.
	signerNonce := lnwire.Musig2Nonce{10, 11, 12}
	jitNonce := lnwire.Musig2Nonce{20, 21, 22}
	msg := lnwire.ClosingComplete{
		TaprootClosingSigs: lnwire.TaprootClosingSigs{
			CloserAndClosee: newPartialSigWithNonceTlv[tlv.TlvType7]( //nolint:ll
				lnwire.PartialSigWithNonce{
					PartialSig: lnwire.PartialSig{
						Sig: btcec.ModNScalar{},
					},
					Nonce: signerNonce,
				},
			),
		},
	}

	_, err := processRemoteTaprootSig(
		env, msg, fn.Some(jitNonce), false,
	)
	require.NoError(t, err)

	// Verify the musig session was re-initialized with the JIT nonce
	// parameter (the nonce they used to sign as the closer)
	require.True(
		t, mockRemoteMusig.remoteNonceInited,
		"InitRemoteNonce should be called",
	)

	// The session should have the JIT nonce, not the signer nonce from
	// PartialSigWithNonce.
	require.Equal(
		t, musig2.Nonces{PubNonce: jitNonce},
		mockRemoteMusig.remoteNonce,
		"musig session should be updated with JIT closer nonce",
	)
}

// strictNonceMusigSession is a mock that enforces the correct ordering:
// InitRemoteNonce must be called before ProposalClosingOpts.
type strictNonceMusigSession struct {
	remoteNonceInited bool
	remoteNonce       musig2.Nonces

	proposalOptsCalledBeforeInit bool
}

func newStrictNonceMusigSession() *strictNonceMusigSession {
	return &strictNonceMusigSession{}
}

//nolint:ll
func (m *strictNonceMusigSession) ProposalClosingOpts() ([]lnwallet.ChanCloseOpt, error) {
	// Track if ProposalClosingOpts was called before InitRemoteNonce.
	if !m.remoteNonceInited {
		m.proposalOptsCalledBeforeInit = true
		return nil, fmt.Errorf("ProposalClosingOpts called before " +
			"InitRemoteNonce")
	}

	return nil, nil
}

func (m *strictNonceMusigSession) CombineClosingOpts(localSig,
	remoteSig lnwire.PartialSig,
) (input.Signature, input.Signature, []lnwallet.ChanCloseOpt, error) {

	return &lnwallet.MusigPartialSig{}, &lnwallet.MusigPartialSig{}, nil,
		nil
}

func (m *strictNonceMusigSession) InitRemoteNonce(nonce *musig2.Nonces) {
	m.remoteNonceInited = true
	m.remoteNonce = *nonce
}

func (m *strictNonceMusigSession) InvalidateNonce() error {
	return nil
}

func (m *strictNonceMusigSession) ClosingNonce() (*musig2.Nonces, error) {
	return &musig2.Nonces{
		PubNonce: [66]byte{1, 2, 3},
	}, nil
}

// TestLocalOfferSentUsesStoredSig verifies that when processing a
// LocalSigReceived event in the LocalOfferSent state, the stored
// LocalMusigSig is used for combining rather than re-signing. This
// prevents nonce reuse across RBF iterations.
func TestLocalOfferSentUsesStoredSig(t *testing.T) {
	t.Parallel()

	// Create a strict mock that will fail if ProposalClosingOpts is
	// called — it should NOT be called since we use the stored sig.
	strictLocalMusig := newStrictNonceMusigSession()

	// The remote's closee nonce from shutdown.
	remoteCloseeNonceFromShutdown := lnwire.Musig2Nonce{4, 5, 6}

	// Set up the environment with the strict mock.
	closeTerms := &CloseChannelTerms{
		ShutdownScripts: ShutdownScripts{
			LocalDeliveryScript:  localAddr,
			RemoteDeliveryScript: remoteAddr,
		},
		NonceState: NonceState{
			LocalCloseeNonce: fn.Some(lnwire.Musig2Nonce{1, 2, 3}),
			RemoteCloseeNonce: fn.Some(
				remoteCloseeNonceFromShutdown,
			),
		},
		ShutdownBalances: ShutdownBalances{
			LocalBalance:  lnwire.NewMSatFromSatoshis(500_000),
			RemoteBalance: lnwire.NewMSatFromSatoshis(500_000),
		},
	}

	// Create the LocalOfferSent state with a stored musig sig,
	// simulating what LocalCloseStart would have stored.
	localOfferSent := &LocalOfferSent{
		CloseChannelTerms: closeTerms,
		ProposedFee:       btcutil.Amount(1000),
		ProposedFeeRate:   chainfee.FeePerKwFloor.FeePerVByte(),
		LocalSig:          localSchnorrSig,
		LocalMusigSig:     fn.Some(lnwallet.MusigPartialSig{}),
	}

	// The environment needs both musig sessions set for taproot path.
	env := &Environment{
		ChanPoint:          randOutPoint(t),
		LocalMusigSession:  strictLocalMusig,
		RemoteMusigSession: newMockMusigSession(),
	}

	// Create a LocalSigReceived event with NextCloseeNonce.
	nextCloseeNonce := lnwire.Musig2Nonce{10, 11, 12}
	localSigEvent := &LocalSigReceived{
		SigMsg: lnwire.ClosingSig{
			CloserScript: localAddr,
			CloseeScript: remoteAddr,
			FeeSatoshis:  btcutil.Amount(1000),
			LockTime:     1,
			TaprootPartialSigs: lnwire.TaprootPartialSigs{
				CloserAndClosee: newPartialSigTlv[tlv.TlvType7](
					lnwire.PartialSig{
						Sig: btcec.ModNScalar{},
					},
				),
			},
			NextCloseeNonce: tlv.SomeRecordT(
				tlv.NewRecordT[tlv.TlvType22](nextCloseeNonce),
			),
		},
	}

	// Process the event. We expect it to use CombineClosingOpts with the
	// stored sig, NOT ProposalClosingOpts + CreateCloseProposal.
	func() {
		defer func() {
			_ = recover()
		}()

		_, _ = localOfferSent.ProcessEvent(localSigEvent, env)
	}()

	// ProposalClosingOpts should NOT have been called — we use the stored
	// sig directly via CombineClosingOpts.
	require.False(
		t, strictLocalMusig.proposalOptsCalledBeforeInit,
		"ProposalClosingOpts should not be called when using "+
			"stored MusigPartialSig",
	)

	// Verify that the NextCloseeNonce was stored for the next RBF round.
	require.Equal(
		t, fn.Some(nextCloseeNonce),
		localOfferSent.NonceState.RemoteCloseeNonce,
		"InitRemoteNonce should be called with RemoteCloseeNonce from "+
			"NonceState (not NextCloseeNonce from ClosingSig)",
	)
}

// TestRbfLocalCloseReqBuffering verifies that LocalCloseReq is absorbed across
// ShutdownPending, ChannelFlushing, and LocalOfferSent without error, and that
// CancelPendingOffer only retracts a matching buffered bump.
func TestRbfLocalCloseReqBuffering(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	localBalance := lnwire.NewMSatFromSatoshis(500_000)
	remoteBalance := lnwire.NewMSatFromSatoshis(500_000)
	initialRate := chainfee.FeePerKwFloor.FeePerVByte()
	bumpRate := initialRate * 5
	bumpAbsFee := btcutil.Amount(5000)

	t.Run("bump_in_shutdown_pending_and_flushing", func(t *testing.T) {
		startingState := &ShutdownPending{
			IdealFeeRate: fn.Some(initialRate),
			ShutdownScripts: ShutdownScripts{
				LocalDeliveryScript: localAddr,
			},
			LocalCloseRequested: true,
		}
		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](startingState),
		})
		defer closeHarness.stopAndAssert()

		// Send a bump while still in ShutdownPending.
		closeHarness.chanCloser.SendEvent(ctx, &LocalCloseReq{
			TargetFeeRate: fn.Some(bumpRate),
			Seq:           1,
		})
		closeHarness.assertStateTransitions(&ShutdownPending{})

		// Receive remote shutdown and transition to ChannelFlushing.
		closeHarness.expectFinalBalances(fn.None[ShutdownBalances]())
		closeHarness.expectIncomingAddsDisabled()
		closeHarness.chanCloser.SendEvent(ctx, &ShutdownReceived{
			ShutdownScript: remoteAddr,
		})
		closeHarness.assertStateTransitions(&ChannelFlushing{})

		// Send another bump while flushing; it should supersede the
		// previous one.
		higherRate := bumpRate * 2
		closeHarness.chanCloser.SendEvent(ctx, &LocalCloseReq{
			TargetFeeRate: fn.Some(higherRate),
			Seq:           2,
		})
		closeHarness.assertStateTransitions(&ChannelFlushing{})

		// Cancelling the superseded seq must not clear seq 2.
		closeHarness.chanCloser.SendEvent(ctx, &CancelPendingOffer{
			Seq: 1,
		})
		closeHarness.assertStateTransitions(&ChannelFlushing{})

		// Once flushed, the closer should immediately propose at
		// higherRate.
		balanceAfterClose := localBalance.ToSatoshis() - bumpAbsFee
		flushEvent := &ChannelFlushed{
			ShutdownBalances: ShutdownBalances{
				LocalBalance:  localBalance,
				RemoteBalance: remoteBalance,
			},
		}
		closeHarness.expectHalfSignerIteration(
			flushEvent, balanceAfterClose, bumpAbsFee, noDustExpect,
			false,
		)
	})

	t.Run("bump_in_shutdown_pending_unpayable_enters_close_err", func(t *testing.T) { //nolint:ll
		startingState := &ShutdownPending{
			IdealFeeRate: fn.Some(initialRate),
			ShutdownScripts: ShutdownScripts{
				LocalDeliveryScript: localAddr,
			},
		}
		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](startingState),
		})
		defer closeHarness.stopAndAssert()

		closeHarness.chanCloser.SendEvent(ctx, &LocalCloseReq{
			TargetFeeRate: fn.Some(bumpRate),
			Seq:           1,
		})
		closeHarness.assertStateTransitions(&ShutdownPending{})

		closeHarness.expectFinalBalances(fn.None[ShutdownBalances]())
		closeHarness.expectIncomingAddsDisabled()
		closeHarness.chanCloser.SendEvent(ctx, &ShutdownReceived{
			ShutdownScript: remoteAddr,
		})
		closeHarness.assertStateTransitions(&ChannelFlushing{})

		closeHarness.expectFeeEstimate(bumpAbsFee, 2)
		closeHarness.chanCloser.SendEvent(ctx, &ChannelFlushed{
			ShutdownBalances: ShutdownBalances{
				LocalBalance:  0,
				RemoteBalance: remoteBalance,
			},
		})
		closeHarness.assertStateTransitions(
			&ClosingNegotiation{}, &ClosingNegotiation{},
		)
		negState := assertStateT[*ClosingNegotiation](closeHarness)
		_, isCloseErr := negState.PeerState.GetForParty(
			lntypes.Local,
		).(*CloseErr)
		require.True(t, isCloseErr)
	})

	t.Run("bump_in_local_offer_sent_fires_after_sig", func(t *testing.T) {
		closeTerms := &CloseChannelTerms{
			ShutdownScripts: ShutdownScripts{
				LocalDeliveryScript:  localAddr,
				RemoteDeliveryScript: remoteAddr,
			},
			ShutdownBalances: ShutdownBalances{
				LocalBalance:  localBalance,
				RemoteBalance: remoteBalance,
			},
		}
		startingState := &ClosingNegotiation{
			PeerState: lntypes.Dual[AsymmetricPeerState]{
				Local: &LocalOfferSent{
					CloseChannelTerms: closeTerms,
					ProposedFee:       1000,
					ProposedFeeRate:   initialRate,
					LocalSig:          localSigWire,
				},
				Remote: &RemoteCloseStart{
					CloseChannelTerms: closeTerms,
				},
			},
			CloseChannelTerms: closeTerms,
		}
		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](startingState),
		})
		defer closeHarness.stopAndAssert()

		// Buffer a bump while awaiting the peer's ClosingSig.
		closeHarness.chanCloser.SendEvent(ctx, &LocalCloseReq{
			TargetFeeRate: fn.Some(bumpRate),
			Seq:           7,
		})
		closeHarness.assertStateTransitions(&ClosingNegotiation{})

		// Completing the first round should broadcast tx 1 and
		// immediately emit a second offer at bumpRate.
		closeHarness.expectCloseFinalized(
			&localSig, &remoteSig, localAddr, remoteAddr, 1000,
			localBalance.ToSatoshis()-1000, true,
		)
		balanceAfterBump := localBalance.ToSatoshis() - bumpAbsFee
		closeHarness.expectFeeEstimate(bumpAbsFee, 1)
		closeHarness.expectNewCloseSig(
			localAddr, remoteAddr, bumpAbsFee, balanceAfterBump,
		)
		closeHarness.expectMsgSent(singleMsgMatcher(
			func(cc *lnwire.ClosingComplete) bool {
				return cc.FeeSatoshis == bumpAbsFee
			},
		))

		closeHarness.chanCloser.SendEvent(ctx, &LocalSigReceived{
			SigMsg: lnwire.ClosingSig{
				CloserScript: localAddr,
				CloseeScript: remoteAddr,
				ClosingSigs: lnwire.ClosingSigs{
					CloserAndClosee: newSigTlv[tlv.TlvType3]( //nolint:ll
						remoteWireSig,
					),
				},
			},
		})
		closeHarness.assertStateTransitions(
			&ClosingNegotiation{}, &ClosingNegotiation{},
			&ClosingNegotiation{},
		)
		negState := assertStateT[*ClosingNegotiation](closeHarness)
		offerSent, ok := negState.PeerState.GetForParty(
			lntypes.Local,
		).(*LocalOfferSent)
		require.True(t, ok)
		require.Equal(t, bumpAbsFee, offerSent.ProposedFee)
		require.Equal(t, bumpRate, offerSent.ProposedFeeRate)
		closeHarness.waitForMsgSent()
	})

	t.Run("cancelled_bump_in_local_offer_sent_not_offered", func(t *testing.T) { //nolint:ll
		closeTerms := &CloseChannelTerms{
			ShutdownScripts: ShutdownScripts{
				LocalDeliveryScript:  localAddr,
				RemoteDeliveryScript: remoteAddr,
			},
			ShutdownBalances: ShutdownBalances{
				LocalBalance:  localBalance,
				RemoteBalance: remoteBalance,
			},
		}
		startingState := &ClosingNegotiation{
			PeerState: lntypes.Dual[AsymmetricPeerState]{
				Local: &LocalOfferSent{
					CloseChannelTerms: closeTerms,
					ProposedFee:       1000,
					ProposedFeeRate:   initialRate,
					LocalSig:          localSigWire,
				},
				Remote: &RemoteCloseStart{
					CloseChannelTerms: closeTerms,
				},
			},
			CloseChannelTerms: closeTerms,
		}
		closeHarness := newCloser(t, &harnessCfg{
			initialState: fn.Some[ProtocolState](startingState),
		})
		defer closeHarness.stopAndAssert()

		closeHarness.chanCloser.SendEvent(ctx, &LocalCloseReq{
			TargetFeeRate: fn.Some(bumpRate),
			Seq:           9,
		})
		closeHarness.assertStateTransitions(&ClosingNegotiation{})
		closeHarness.chanCloser.SendEvent(ctx, &CancelPendingOffer{
			Seq: 9,
		})
		closeHarness.assertStateTransitions(&ClosingNegotiation{})

		closeHarness.expectCloseFinalized(
			&localSig, &remoteSig, localAddr, remoteAddr, 1000,
			localBalance.ToSatoshis()-1000, true,
		)
		closeHarness.chanCloser.SendEvent(ctx, &LocalSigReceived{
			SigMsg: lnwire.ClosingSig{
				CloserScript: localAddr,
				CloseeScript: remoteAddr,
				ClosingSigs: lnwire.ClosingSigs{
					CloserAndClosee: newSigTlv[tlv.TlvType3]( //nolint:ll
						remoteWireSig,
					),
				},
			},
		})
		closeHarness.assertLocalClosePending()
		closeHarness.assertNoStateTransitions()
	})
}

// TestRbfShutdownContinuesOnDisableChannelErr verifies that an RBF cooperative
// close continues to ShutdownPending and sends a single Shutdown message when
// DisableChannel fails (for example, when a private channel edge is not yet
// recorded in the graph).
func TestRbfShutdownContinuesOnDisableChannelErr(t *testing.T) {
	t.Parallel()

	// Arrange: configure an active channel closer with an upfront shutdown
	// script, mock DisableChannel to fail with an edge-not-found error
	// while channel suspension and persistence hooks succeed, and require
	// exactly one outbound Shutdown message carrying localAddr.
	ctx := t.Context()
	feeRate := chainfee.SatPerVByte(1000)

	closeHarness := newCloser(t, &harnessCfg{
		localUpfrontAddr: fn.Some(localAddr),
	})
	defer closeHarness.stopAndAssert()

	closeHarness.chanObserver.On(
		"FinalBalances",
	).Return(fn.None[ShutdownBalances]()).Once()

	closeHarness.chanObserver.On(
		"NoDanglingUpdates",
	).Return(true).Once()

	closeHarness.chanObserver.On(
		"DisableChannel",
	).Return(errors.New("edge not found")).Once()

	closeHarness.chanObserver.On(
		"DisableOutgoingAdds",
	).Return(nil).Once()

	closeHarness.chanObserver.On(
		"MarkShutdownSent",
		[]byte(localAddr),
		true,
	).Return(nil).Once()

	shutdownMatcher := singleMsgMatcher(func(msg *lnwire.Shutdown) bool {
		return bytes.Equal(msg.Address, localAddr)
	})
	closeHarness.daemonAdapters.On(
		"SendMessages",
		closeHarness.peerPub,
		mock.MatchedBy(shutdownMatcher),
	).Return(nil).Once()

	// Act: trigger a locally initiated shutdown request from ChannelActive.
	closeHarness.chanCloser.SendEvent(
		ctx,
		&SendShutdown{
			IdealFeeRate: feeRate,
		},
	)

	// Assert: the FSM transitions cleanly to ShutdownPending with the
	// expected fee rate and delivery script, and the single Shutdown
	// message is dispatched without aborting the close.
	closeHarness.assertStateTransitions(&ShutdownPending{})
	currentState := assertStateT[*ShutdownPending](closeHarness)
	require.Equal(
		t, feeRate, currentState.IdealFeeRate.UnsafeFromSome(),
	)
	require.Equal(
		t, localAddr,
		currentState.ShutdownScripts.LocalDeliveryScript,
	)

	closeHarness.waitForMsgSent()
}
