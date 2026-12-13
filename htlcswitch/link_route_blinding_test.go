package htlcswitch

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/channeldb"
	cstate "github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/htlcswitch/hodl"
	"github.com/lightningnetwork/lnd/htlcswitch/hop"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// routeRoleIterator overrides the role reported by a test iterator while
// delegating its remaining behavior to the wrapped iterator.
type routeRoleIterator struct {
	hop.Iterator

	role       hop.RouteRole
	payload    *hop.Payload
	payloadErr error
}

// HopPayload returns the wrapped payload with the role arranged by the test.
func (r *routeRoleIterator) HopPayload() (*hop.Payload, hop.RouteRole, error) {
	if r.payloadErr != nil {
		return nil, r.role, r.payloadErr
	}

	if r.payload != nil {
		return r.payload, r.role, nil
	}

	payload, _, err := r.Iterator.HopPayload()

	return payload, r.role, err
}

func forceTestRouteRole(link *channelLink, role hop.RouteRole) {
	originalDecoder := link.cfg.DecodeHopIterators
	link.cfg.DecodeHopIterators = func(id []byte,
		reqs []hop.DecodeHopIteratorRequest, replay bool) (
		[]hop.DecodeHopIteratorResponse, error) {

		responses, err := originalDecoder(id, reqs, replay)
		if err != nil {
			return nil, err
		}

		for i := range responses {
			responses[i].HopIterator = &routeRoleIterator{
				Iterator: responses[i].HopIterator,
				role:     role,
			}
		}

		return responses, nil
	}
}

// replayFwdPkgStore injects an exact forwarding-package shape into link
// startup while all other channel operations use the real store.
type replayFwdPkgStore struct {
	cstate.Store

	pkgs []*cstate.FwdPkg
}

type lookupTrackingRegistry struct {
	InvoiceDatabase

	lookups  int
	notifies chan models.CircuitKey
}

func (l *lookupTrackingRegistry) LookupInvoice(ctx context.Context,
	hash lntypes.Hash) (invoices.Invoice, error) {

	l.lookups++

	return l.InvoiceDatabase.LookupInvoice(ctx, hash)
}

func (l *lookupTrackingRegistry) NotifyExitHopHtlc(
	payHash lntypes.Hash, paidAmount lnwire.MilliSatoshi,
	expiry uint32, currentHeight int32, circuitKey models.CircuitKey,
	hodlChan chan<- interface{}, wireCustomRecords lnwire.CustomRecords,
	payload invoices.Payload) (invoices.HtlcResolution, error) {

	l.notifies <- circuitKey

	return l.InvoiceDatabase.NotifyExitHopHtlc(
		payHash, paidAmount, expiry, currentHeight, circuitKey,
		hodlChan, wireCustomRecords, payload,
	)
}

// LoadFwdPkgs returns the arranged packages exactly as a restart would load
// them from disk.
func (r *replayFwdPkgStore) LoadFwdPkgs(
	*cstate.OpenChannel) ([]*cstate.FwdPkg, error) {

	return r.pkgs, nil
}

// TestChannelLinkDisallowRouteBlindingFailsHtlcOnly asserts that an incoming
// HTLC carrying a blinding point is failed back with a malformed
// invalid_onion_blinding failure when route blinding is disabled, and that
// failing that HTLC leaves the link running. The blinding point is chosen by
// the payment sender when it constructs the onion, so it is not a protocol
// violation by our channel peer and must not tear down the channel.
func TestChannelLinkDisallowRouteBlindingFailsHtlcOnly(t *testing.T) {
	t.Parallel()

	defer timeout()()

	const chanAmt = btcutil.SatoshiPerBitcoin * 5

	harness, err := newSingleLinkTestHarness(t, chanAmt, 0)
	require.NoError(t, err, "unable to create link")

	//nolint:forcetypeassert
	coreLink := harness.aliceLink.(*channelLink)

	// Record any link failure while route blinding is disabled. This is set
	// before the link is started, so the link goroutine never races with
	// the assignment.
	linkFailed := make(chan struct{}, 1)
	coreLink.cfg.OnChannelFailure = func(lnwire.ChannelID,
		lnwire.ShortChannelID, LinkFailureError) {

		select {
		case linkFailed <- struct{}{}:
		default:
		}
	}
	coreLink.cfg.DisallowRouteBlinding = true

	require.NoError(t, harness.start(), "unable to start link")
	t.Cleanup(harness.aliceLink.Stop)

	//nolint:forcetypeassert
	registry := coreLink.cfg.Registry.(*mockInvoiceRegistry)
	//nolint:forcetypeassert
	aliceMsgs := coreLink.cfg.Peer.(*mockPeer).sentMsgs

	registry.settleChan = make(chan lntypes.Hash)

	ctx := linkTestContext{
		t:           t,
		aliceSwitch: harness.aliceSwitch,
		aliceLink:   harness.aliceLink,
		aliceMsgs:   aliceMsgs,
		bobChannel:  harness.bobChannel,
	}

	// Bob sends Alice an HTLC that carries a blinding point, as a sender
	// that picked Alice as a relaying node in a blinded route would.
	blindedHtlc, blindedInvoice := generateHtlcAndInvoice(t, 0)
	_, blinding := btcec.PrivKeyFromBytes([]byte("blinding point"))
	blindedHtlc.BlindingPoint = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[lnwire.BlindingPointTlvType](blinding),
	)

	err = registry.AddInvoice(
		t.Context(), *blindedInvoice, blindedHtlc.PaymentHash,
	)
	require.NoError(t, err, "unable to add invoice to registry")

	// Lock the HTLC in on both sides. Failing it back is only possible once
	// it's been locked in, since the failure has to reference the
	// forwarding package the add was placed in.
	ctx.sendHtlcBobToAlice(blindedHtlc)
	ctx.sendCommitSigBobToAlice(1)
	ctx.receiveRevAndAckAliceToBob()
	ctx.receiveCommitSigAliceToBob(1)
	ctx.sendRevAndAckBobToAlice()

	// Alice must fail the relaying HTLC back with malformed
	// invalid_onion_blinding rather than failing the link.
	receiveMalformedBlindingFail(t, &ctx)

	select {
	case <-registry.settleChan:
		t.Fatal("blinded htlc was settled")
	default:
	}

	select {
	case <-linkFailed:
		t.Fatal("link failed on a blinded htlc")
	case <-time.After(100 * time.Millisecond):
	}

	// Complete the state transition for the failed HTLC.
	ctx.receiveCommitSigAliceToBob(0)
	ctx.sendRevAndAckBobToAlice()

	// Finally, assert the channel is still usable by settling a regular
	// cleartext HTLC over it.
	htlc, invoice := generateHtlcAndInvoice(t, 1)
	err = registry.AddInvoice(t.Context(), *invoice, htlc.PaymentHash)
	require.NoError(t, err, "unable to add invoice to registry")

	ctx.sendHtlcBobToAlice(htlc)
	ctx.sendCommitSigBobToAlice(1)
	ctx.receiveRevAndAckAliceToBob()
	ctx.receiveCommitSigAliceToBob(1)
	ctx.sendRevAndAckBobToAlice()

	select {
	case <-registry.settleChan:
	case <-time.After(5 * time.Second):
		t.Fatal("cleartext htlc was not settled")
	}

	ctx.receiveSettleAliceToBob()
	ctx.receiveCommitSigAliceToBob(0)

	select {
	case <-linkFailed:
		t.Fatal("link failed while settling a cleartext htlc")
	default:
	}
}

func receiveMalformedBlindingFail(t *testing.T, ctx *linkTestContext) {
	t.Helper()

	var msg lnwire.Message
	select {
	case msg = <-ctx.aliceMsgs:
	case <-time.After(15 * time.Second):
		t.Fatal("did not receive malformed failure")
	}

	fail, ok := msg.(*lnwire.UpdateFailMalformedHTLC)
	require.Truef(t, ok, "expected UpdateFailMalformedHTLC, got %T", msg)
	require.Equal(t, lnwire.CodeInvalidBlinding, fail.FailureCode)

	var reason bytes.Buffer
	require.NoError(t, lnwire.EncodeFailure(
		&reason, &lnwire.FailInvalidBlinding{
			OnionSHA256: fail.ShaOnionBlob,
		}, 0,
	))
	require.NoError(t, ctx.bobChannel.ReceiveFailHTLC(
		fail.ID, reason.Bytes(),
	))
}

// TestChannelLinkDisallowRouteBlindingRelayingFailure asserts that a blinded
// relaying hop persists and sends the same malformed failure. Commitment replay
// must not change the failure form after reconnect.
func TestChannelLinkDisallowRouteBlindingRelayingFailure(t *testing.T) {
	t.Parallel()

	defer timeout()()

	const chanAmt = btcutil.SatoshiPerBitcoin * 5

	harness, err := newSingleLinkTestHarness(t, chanAmt, 0)
	require.NoError(t, err, "unable to create link")

	require.IsType(t, (*channelLink)(nil), harness.aliceLink)
	coreLink, _ := harness.aliceLink.(*channelLink)
	coreLink.cfg.DisallowRouteBlinding = true
	forceTestRouteRole(coreLink, hop.RouteRoleRelaying)

	require.NoError(t, harness.start(), "unable to start link")
	t.Cleanup(harness.aliceLink.Stop)

	require.IsType(t, (*mockPeer)(nil), coreLink.cfg.Peer)
	testPeer, _ := coreLink.cfg.Peer.(*mockPeer)
	aliceMsgs := testPeer.sentMsgs
	htlc, _ := generateHtlcAndInvoice(t, 0)
	_, blinding := btcec.PrivKeyFromBytes([]byte("blinding point"))
	htlc.BlindingPoint = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[lnwire.BlindingPointTlvType](blinding),
	)

	ctx := linkTestContext{
		t:           t,
		aliceSwitch: harness.aliceSwitch,
		aliceLink:   harness.aliceLink,
		aliceMsgs:   aliceMsgs,
		bobChannel:  harness.bobChannel,
	}
	ctx.sendHtlcBobToAlice(htlc)
	ctx.sendCommitSigBobToAlice(1)
	ctx.receiveRevAndAckAliceToBob()
	ctx.receiveCommitSigAliceToBob(1)
	ctx.sendRevAndAckBobToAlice()

	assertMalformedFailurePersisted(t, coreLink, aliceMsgs, htlc)
}

// TestChannelLinkBlindedDummyHopFailureForm asserts that a locally peeled
// dummy hop cannot turn an introduction-node failure into a peer-facing
// malformed failure. The incoming update has no wire blinding point, while
// the arranged inner hop reports a relaying role.
func TestChannelLinkBlindedDummyHopFailureForm(t *testing.T) {
	t.Parallel()

	defer timeout()()

	const chanAmt = btcutil.SatoshiPerBitcoin * 5

	harness, err := newSingleLinkTestHarness(t, chanAmt, 0)
	require.NoError(t, err, "unable to create link")

	require.IsType(t, (*channelLink)(nil), harness.aliceLink)
	coreLink, _ := harness.aliceLink.(*channelLink)
	coreLink.cfg.DisallowRouteBlinding = true
	forceTestRouteRole(coreLink, hop.RouteRoleRelaying)

	require.NoError(t, harness.start(), "unable to start link")
	t.Cleanup(harness.aliceLink.Stop)

	require.IsType(t, (*mockPeer)(nil), coreLink.cfg.Peer)
	testPeer, _ := coreLink.cfg.Peer.(*mockPeer)
	aliceMsgs := testPeer.sentMsgs
	htlc, _ := generateHtlcAndInvoice(t, 0)

	ctx := linkTestContext{
		t:           t,
		aliceSwitch: harness.aliceSwitch,
		aliceLink:   harness.aliceLink,
		aliceMsgs:   aliceMsgs,
		bobChannel:  harness.bobChannel,
	}
	ctx.sendHtlcBobToAlice(htlc)
	ctx.sendCommitSigBobToAlice(1)
	ctx.receiveRevAndAckAliceToBob()
	ctx.receiveCommitSigAliceToBob(1)
	ctx.sendRevAndAckBobToAlice()

	assertStandardFailurePersisted(t, coreLink, aliceMsgs)
}

// TestChannelLinkBlindedExitValidationFailureForm asserts that a final-hop
// validation failure for a peer-facing blinded relay is persisted in the same
// malformed form sent on the wire.
func TestChannelLinkBlindedExitValidationFailureForm(t *testing.T) {
	t.Parallel()

	defer timeout()()

	const chanAmt = btcutil.SatoshiPerBitcoin * 5

	harness, err := newSingleLinkTestHarness(t, chanAmt, 0)
	require.NoError(t, err, "unable to create link")

	require.IsType(t, (*channelLink)(nil), harness.aliceLink)
	coreLink, _ := harness.aliceLink.(*channelLink)
	registry := &lookupTrackingRegistry{
		InvoiceDatabase: coreLink.cfg.Registry,
		notifies:        make(chan models.CircuitKey, 1),
	}
	coreLink.cfg.Registry = registry
	require.NoError(t, harness.start(), "unable to start link")
	t.Cleanup(harness.aliceLink.Stop)

	require.IsType(t, (*mockPeer)(nil), coreLink.cfg.Peer)
	testPeer, _ := coreLink.cfg.Peer.(*mockPeer)
	aliceMsgs := testPeer.sentMsgs
	htlc, _ := generateHtlcAndInvoice(t, 0)
	htlc.Expiry--
	_, blinding := btcec.PrivKeyFromBytes([]byte("blinding point"))
	htlc.BlindingPoint = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[lnwire.BlindingPointTlvType](blinding),
	)

	ctx := linkTestContext{
		t:           t,
		aliceSwitch: harness.aliceSwitch,
		aliceLink:   harness.aliceLink,
		aliceMsgs:   aliceMsgs,
		bobChannel:  harness.bobChannel,
	}
	ctx.sendHtlcBobToAlice(htlc)
	ctx.sendCommitSigBobToAlice(1)
	ctx.receiveRevAndAckAliceToBob()
	ctx.receiveCommitSigAliceToBob(1)
	ctx.sendRevAndAckBobToAlice()

	assertMalformedFailurePersisted(t, coreLink, aliceMsgs, htlc)
	require.Empty(t, registry.notifies)
}

// TestChannelLinkRejectedBlindedRelayReplay asserts that a processed relay
// with a clear forwarding bit remains failed after a configuration change and
// persists the malformed failure form sent to its incoming peer.
func TestChannelLinkRejectedBlindedRelayReplay(t *testing.T) {
	t.Parallel()

	defer timeout()()

	const chanAmt = btcutil.SatoshiPerBitcoin * 5

	harness, err := newSingleLinkTestHarness(t, chanAmt, 0)
	require.NoError(t, err, "unable to create link")

	require.IsType(t, (*channelLink)(nil), harness.aliceLink)
	coreLink, _ := harness.aliceLink.(*channelLink)
	coreLink.cfg.HodlMask = hodl.AddIncoming.Mask()
	require.NoError(t, harness.start(), "unable to start link")
	t.Cleanup(harness.aliceLink.Stop)

	require.IsType(t, (*mockPeer)(nil), coreLink.cfg.Peer)
	testPeer, _ := coreLink.cfg.Peer.(*mockPeer)
	aliceMsgs := testPeer.sentMsgs
	add := makeSparseReplayTestAdd(
		t, 0, lnwire.NewShortChanIDFromInt(99),
	)
	_, blinding := btcec.PrivKeyFromBytes([]byte("blinding point"))
	add.BlindingPoint = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[lnwire.BlindingPointTlvType](blinding),
	)

	ctx := linkTestContext{
		t:           t,
		aliceSwitch: harness.aliceSwitch,
		aliceLink:   harness.aliceLink,
		aliceMsgs:   aliceMsgs,
		bobChannel:  harness.bobChannel,
	}
	ctx.sendHtlcBobToAlice(add)
	ctx.sendCommitSigBobToAlice(1)
	ctx.receiveRevAndAckAliceToBob()
	ctx.receiveCommitSigAliceToBob(1)
	ctx.sendRevAndAckBobToAlice()

	var pkgs []*channeldb.FwdPkg
	require.Eventually(t, func() bool {
		pkgs, err = coreLink.channel.LoadFwdPkgs()

		return err == nil && len(pkgs) == 1 &&
			pkgs[0].State == channeldb.FwdStateProcessed
	}, 5*time.Second, 10*time.Millisecond)
	require.False(t, pkgs[0].FwdFilter.Contains(0))

	policy := coreLink.cfg.FwrdingPolicy
	policy.BaseFee = 0
	policy.FeeRate = 0
	policy.TimeLockDelta = 0
	coreLink.UpdateForwardingPolicy(policy)
	coreLink.cfg.HodlMask = hodl.MaskNone
	decoder := newMockIteratorDecoder()
	coreLink.cfg.DecodeHopIterators = decoder.DecodeHopIterators

	coreLink.processRemoteAdds(pkgs[0])
	require.NoError(t, coreLink.updateCommitTx(t.Context()))

	assertMalformedFailurePersisted(t, coreLink, aliceMsgs, add)
}

func assertMalformedFailurePersisted(t *testing.T, coreLink *channelLink,
	aliceMsgs <-chan lnwire.Message, htlc *lnwire.UpdateAddHTLC) {

	t.Helper()

	assertMalformedCodePersisted(
		t, coreLink, aliceMsgs, htlc, lnwire.CodeInvalidBlinding,
	)
}

func assertMalformedCodePersisted(t *testing.T, coreLink *channelLink,
	aliceMsgs <-chan lnwire.Message, htlc *lnwire.UpdateAddHTLC,
	code lnwire.FailCode) {

	t.Helper()

	var msg lnwire.Message
	select {
	case msg = <-aliceMsgs:
	case <-time.After(15 * time.Second):
		t.Fatal("did not receive malformed failure")
	}

	malformed, ok := msg.(*lnwire.UpdateFailMalformedHTLC)
	require.Truef(t, ok, "expected UpdateFailMalformedHTLC, got %T", msg)
	require.Equal(t, code, malformed.FailureCode)
	require.Equal(
		t, sha256.Sum256(htlc.OnionBlob[:]), malformed.ShaOnionBlob,
	)

	select {
	case msg = <-aliceMsgs:
	case <-time.After(15 * time.Second):
		t.Fatal("did not receive commit signature")
	}
	_, ok = msg.(*lnwire.CommitSig)
	require.Truef(t, ok, "expected CommitSig, got %T", msg)

	state := coreLink.channel.State()
	diff, err := state.Db.RemoteCommitChainTip(state)
	require.NoError(t, err)

	var persisted *lnwire.UpdateFailMalformedHTLC
	for _, update := range diff.LogUpdates {
		msg := update.UpdateMsg
		failure, ok := msg.(*lnwire.UpdateFailMalformedHTLC)
		if ok {
			persisted = failure
			break
		}
	}
	require.NotNil(t, persisted)
	require.Equal(t, malformed.ChanID, persisted.ChanID)
	require.Equal(t, malformed.ID, persisted.ID)
	require.Equal(t, malformed.ShaOnionBlob, persisted.ShaOnionBlob)
	require.Equal(t, malformed.FailureCode, persisted.FailureCode)
}

func assertStandardFailurePersisted(t *testing.T, coreLink *channelLink,
	aliceMsgs <-chan lnwire.Message) {

	t.Helper()

	var msg lnwire.Message
	select {
	case msg = <-aliceMsgs:
	case <-time.After(15 * time.Second):
		t.Fatal("did not receive failure")
	}

	fail, ok := msg.(*lnwire.UpdateFailHTLC)
	require.Truef(t, ok, "expected UpdateFailHTLC, got %T", msg)
	failure, err := newMockDeobfuscator().DecryptError(fail.Reason)
	require.NoError(t, err)
	require.Equal(
		t, lnwire.CodeInvalidBlinding, failure.WireMessage().Code(),
	)

	select {
	case msg = <-aliceMsgs:
	case <-time.After(15 * time.Second):
		t.Fatal("did not receive commit signature")
	}
	_, ok = msg.(*lnwire.CommitSig)
	require.Truef(t, ok, "expected CommitSig, got %T", msg)

	state := coreLink.channel.State()
	diff, err := state.Db.RemoteCommitChainTip(state)
	require.NoError(t, err)

	var persisted *lnwire.UpdateFailHTLC
	for _, update := range diff.LogUpdates {
		failure, ok := update.UpdateMsg.(*lnwire.UpdateFailHTLC)
		if ok {
			persisted = failure
			break
		}
	}
	require.NotNil(t, persisted)
	require.Equal(t, fail.Reason, persisted.Reason)
}

// TestChannelLinkBlindedExitReplayAfterPolicyChange asserts that a blinded
// exit hop which was durably admitted before restart still recovers its
// recorded invoice resolution after route blinding is disabled.
func TestChannelLinkBlindedExitReplayAfterPolicyChange(t *testing.T) {
	t.Parallel()

	defer timeout()()

	const chanAmt = btcutil.SatoshiPerBitcoin * 5

	harness, err := newSingleLinkTestHarness(t, chanAmt, 0)
	require.NoError(t, err, "unable to create link")

	alice := newPersistentLinkHarness(
		t, harness.aliceSwitch, harness.aliceLink, nil,
		harness.aliceRestore,
	)

	require.NoError(t, harness.start(), "unable to start link")

	require.IsType(
		t, (*mockInvoiceRegistry)(nil), alice.coreLink.cfg.Registry,
	)
	registry, _ := alice.coreLink.cfg.Registry.(*mockInvoiceRegistry)
	registry.settleChan = make(chan lntypes.Hash, 2)

	htlc, invoice := generateHtlcAndInvoice(t, 0)
	preimage := invoice.Terms.PaymentPreimage
	invoice.Terms.PaymentPreimage = nil
	invoice.HodlInvoice = true
	_, blinding := btcec.PrivKeyFromBytes([]byte("blinding point"))
	htlc.BlindingPoint = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[lnwire.BlindingPointTlvType](blinding),
	)
	require.NoError(t, registry.AddInvoice(
		t.Context(), *invoice, htlc.PaymentHash,
	))

	ctx := linkTestContext{
		t:           t,
		aliceSwitch: harness.aliceSwitch,
		aliceLink:   alice.link,
		aliceMsgs:   alice.msgs,
		bobChannel:  harness.bobChannel,
	}

	ctx.sendHtlcBobToAlice(htlc)
	ctx.sendCommitSigBobToAlice(1)
	ctx.receiveRevAndAckAliceToBob()
	ctx.receiveCommitSigAliceToBob(1)
	ctx.sendRevAndAckBobToAlice()

	select {
	case <-registry.settleChan:
	case <-time.After(15 * time.Second):
		t.Fatal("exit hop was not processed")
	}

	pkgs, err := alice.channel.LoadFwdPkgs()
	require.NoError(t, err)
	require.Len(t, pkgs, 1)
	require.Equal(t, channeldb.FwdStateProcessed, pkgs[0].State)
	require.True(t, pkgs[0].FwdFilter.Contains(0))

	circuitKey := models.CircuitKey{
		ChanID: alice.coreLink.ShortChanID(),
		HtlcID: htlc.ID,
	}
	stored, err := registry.LookupInvoice(t.Context(), htlc.PaymentHash)
	require.NoError(t, err)
	require.Contains(t, stored.Htlcs, circuitKey)

	// Change policy before restart. The restart harness copies this setting
	// into the replacement link before its forwarding packages are
	// replayed.
	alice.coreLink.cfg.DisallowRouteBlinding = true
	alice.restart(false, false)

	select {
	case <-registry.settleChan:
	case <-time.After(15 * time.Second):
		t.Fatal("recorded exit hop was not replayed")
	}

	ctx.aliceLink = alice.link
	ctx.aliceMsgs = alice.msgs
	require.NoError(t, registry.SettleHodlInvoice(
		t.Context(), *preimage,
	))
	ctx.receiveSettleAliceToBob()
}

// TestProcessRemoteAddsReplaysBlindedExitAdmissionBit asserts that the durable
// admission bit bypasses invoice lookup when restrictive policy is enabled.
func TestProcessRemoteAddsReplaysBlindedExitAdmissionBit(t *testing.T) {
	t.Parallel()

	defer timeout()()

	harness, err := newSingleLinkTestHarness(
		t, btcutil.SatoshiPerBitcoin*5, 0,
	)
	require.NoError(t, err, "unable to create link")

	require.IsType(t, (*channelLink)(nil), harness.aliceLink)
	coreLink, _ := harness.aliceLink.(*channelLink)
	coreLink.cfg.DisallowRouteBlinding = true
	registry := &lookupTrackingRegistry{
		InvoiceDatabase: coreLink.cfg.Registry,
		notifies:        make(chan models.CircuitKey, 1),
	}
	coreLink.cfg.Registry = registry
	require.NoError(t, harness.start(), "unable to start link")
	t.Cleanup(harness.aliceLink.Stop)

	htlc, _ := generateHtlcAndInvoice(t, 0)
	_, blinding := btcec.PrivKeyFromBytes([]byte("blinding point"))
	htlc.BlindingPoint = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[lnwire.BlindingPointTlvType](blinding),
	)

	pkg := channeldb.NewFwdPkg(
		coreLink.ShortChanID(), 42,
		[]channeldb.LogUpdate{{UpdateMsg: htlc}}, nil,
	)
	pkg.State = channeldb.FwdStateProcessed
	pkg.FwdFilter.Set(0)

	coreLink.processRemoteAdds(pkg)

	require.Zero(t, registry.lookups)
	require.False(t, coreLink.failed)
	select {
	case circuitKey := <-registry.notifies:
		require.Equal(t, models.CircuitKey{
			ChanID: coreLink.ShortChanID(),
			HtlcID: htlc.ID,
		}, circuitKey)
	default:
		t.Fatal("admitted exit hop was not processed")
	}
	require.Empty(t, registry.notifies)
}

// TestChannelLinkLegacyBlindedExitReplay asserts that a processed legacy exit
// package with a clear forwarding bit uses its recorded invoice circuit when a
// newly restrictive route-blinding policy is applied during startup.
func TestChannelLinkLegacyBlindedExitReplay(t *testing.T) {
	t.Parallel()

	defer timeout()()

	const chanAmt = btcutil.SatoshiPerBitcoin * 5

	harness, err := newSingleLinkTestHarness(t, chanAmt, 0)
	require.NoError(t, err, "unable to create link")

	require.IsType(t, (*channelLink)(nil), harness.aliceLink)
	coreLink, _ := harness.aliceLink.(*channelLink)
	require.IsType(t, (*mockInvoiceRegistry)(nil), coreLink.cfg.Registry)
	registry, _ := coreLink.cfg.Registry.(*mockInvoiceRegistry)
	registry.settleChan = make(chan lntypes.Hash, 2)

	htlc, invoice := generateHtlcAndInvoice(t, 0)
	invoice.Terms.PaymentPreimage = nil
	invoice.HodlInvoice = true
	_, blinding := btcec.PrivKeyFromBytes([]byte("blinding point"))
	htlc.BlindingPoint = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[lnwire.BlindingPointTlvType](blinding),
	)
	require.NoError(t, registry.AddInvoice(
		t.Context(), *invoice, htlc.PaymentHash,
	))

	payload := hop.NewLegacyPayload(&sphinx.HopData{
		ForwardAmount: uint64(htlc.Amount),
		OutgoingCltv:  htlc.Expiry,
	})
	circuitKey := models.CircuitKey{
		ChanID: coreLink.ShortChanID(),
		HtlcID: htlc.ID,
	}
	resolution, err := registry.NotifyExitHopHtlc(
		lntypes.Hash(htlc.PaymentHash), htlc.Amount, htlc.Expiry,
		int32(testStartingHeight), circuitKey,
		make(chan interface{}, 1), htlc.CustomRecords, payload,
	)
	require.NoError(t, err)
	require.Nil(t, resolution)
	<-registry.settleChan

	stored, err := registry.LookupInvoice(t.Context(), htlc.PaymentHash)
	require.NoError(t, err)
	require.Contains(t, stored.Htlcs, circuitKey)
	recorded, err := coreLink.hasRecordedExitHop(*htlc)
	require.NoError(t, err)
	require.True(t, recorded)
	otherCircuit := *htlc
	otherCircuit.ID++
	recorded, err = coreLink.hasRecordedExitHop(otherCircuit)
	require.NoError(t, err)
	require.False(t, recorded)

	pkg := cstate.NewFwdPkg(
		coreLink.ShortChanID(), 42,
		[]cstate.LogUpdate{{UpdateMsg: htlc}}, nil,
	)
	pkg.State = cstate.FwdStateProcessed
	require.False(t, pkg.FwdFilter.Contains(0))

	state := coreLink.channel.State()
	state.Db = &replayFwdPkgStore{
		Store: state.Db,
		pkgs:  []*cstate.FwdPkg{pkg},
	}
	coreLink.cfg.DisallowRouteBlinding = true

	require.NoError(t, harness.start(), "unable to start link")
	t.Cleanup(harness.aliceLink.Stop)

	select {
	case <-registry.settleChan:
	case <-time.After(15 * time.Second):
		t.Fatal("legacy recorded exit hop was not replayed")
	}

	harness.aliceLink.Stop()
	_, ok := coreLink.hodlMap[circuitKey]
	require.True(t, ok, "recorded hold resolution was not restored")
}

// typedTestObfuscator uses the mock encoding with the requested route type.
type typedTestObfuscator struct {
	hop.ErrorEncrypter
	encType hop.EncrypterType
}

func (o typedTestObfuscator) Type() hop.EncrypterType {
	return o.encType
}

// TestProcessLocalUpdateFailHTLCBlinded checks the pending commitment against
// the masked wire message for both blinded switch-returned failure forms.
func TestProcessLocalUpdateFailHTLCBlinded(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name    string
		encType hop.EncrypterType
	}{
		{"introduction", hop.EncrypterTypeIntroduction},
		{"relaying", hop.EncrypterTypeRelaying},
	} {
		t.Run(test.name, func(t *testing.T) {
			harness, err := newSingleLinkTestHarness(
				t, btcutil.SatoshiPerBitcoin*5, 0,
			)
			require.NoError(t, err)
			require.IsType(t, &channelLink{}, harness.aliceLink)
			link, _ := harness.aliceLink.(*channelLink)
			link.cfg.HodlMask = hodl.MaskFromFlags(hodl.ExitSettle)
			require.NoError(t, harness.start())
			t.Cleanup(link.Stop)

			add, _ := generateHtlcAndInvoice(t, 0)
			if test.encType == hop.EncrypterTypeRelaying {
				setTestBlindingPoint(add)
			}
			msgs := lockInBlindingTestAdd(t, harness, link, add)

			pkt := &htlcPacket{
				incomingChanID: link.ShortChanID(),
				incomingHTLCID: add.ID,
				htlc: &lnwire.UpdateFailHTLC{
					Reason: []byte("downstream failure"),
				},
				obfuscator: typedTestObfuscator{
					ErrorEncrypter: NewMockObfuscator(),
					encType:        test.encType,
				},
			}
			require.NoError(t, link.handleSwitchPacket(pkt))

			msg := readBlindingTestMessage(t, msgs)
			switch test.encType {
			case hop.EncrypterTypeIntroduction:
				fail, ok := msg.(*lnwire.UpdateFailHTLC)
				require.Truef(t, ok, "unexpected type: %T", msg)
				deobfuscator := newMockDeobfuscator()
				decoded, err := deobfuscator.DecryptError(
					fail.Reason,
				)
				require.NoError(t, err)
				require.Equal(t, lnwire.CodeInvalidBlinding,
					decoded.WireMessage().Code())

			case hop.EncrypterTypeRelaying:
				want := &lnwire.UpdateFailMalformedHTLC{
					ChanID:      link.ChanID(),
					ID:          add.ID,
					FailureCode: lnwire.CodeInvalidBlinding,
				}
				require.Equal(t, want, msg)
			}
			require.IsType(t, &lnwire.CommitSig{},
				readBlindingTestMessage(t, msgs))

			tip, err := link.channel.State().RemoteCommitChainTip()
			require.NoError(t, err)
			require.Len(t, tip.LogUpdates, 1)
			var sent, stored bytes.Buffer
			_, err = lnwire.WriteMessage(&sent, msg, 0)
			require.NoError(t, err)
			_, err = lnwire.WriteMessage(
				&stored, tip.LogUpdates[0].UpdateMsg, 0,
			)
			require.NoError(t, err)
			require.Equal(t, sent.Bytes(), stored.Bytes())
			require.Equal(t, []models.CircuitKey{pkt.inKey()},
				tip.ClosedCircuitKeys)
			require.False(t, link.mailBox.HasPacket(pkt.inKey()))
		})
	}
}

type failingLookupRegistry struct {
	InvoiceDatabase
}

func (failingLookupRegistry) LookupInvoice(context.Context, lntypes.Hash) (
	invoices.Invoice, error) {

	return invoices.Invoice{}, errors.New("invoice database unavailable")
}

func (failingLookupRegistry) LookupInvoiceByRef(context.Context,
	invoices.InvoiceRef) (invoices.Invoice, error) {

	return invoices.Invoice{}, errors.New("invoice database unavailable")
}

// TestProcessRemoteAddsExitHopDBError checks that reconciliation failures
// during replay trigger a warning and a disconnect rather than a force close.
func TestProcessRemoteAddsExitHopDBError(t *testing.T) {
	t.Parallel()

	t.Run("recorded", func(t *testing.T) {
		testExitHopDBError(t, false)
	})
	t.Run("released", func(t *testing.T) {
		testExitHopDBError(t, true)
	})
}

func testExitHopDBError(t *testing.T, released bool) {
	t.Helper()

	harness, err := newSingleLinkTestHarness(
		t, btcutil.SatoshiPerBitcoin*5, 0,
	)
	require.NoError(t, err)
	require.IsType(t, &channelLink{}, harness.aliceLink)
	link, _ := harness.aliceLink.(*channelLink)
	link.cfg.DisallowRouteBlinding = true
	link.cfg.Registry = failingLookupRegistry{link.cfg.Registry}
	failures := make(chan LinkFailureError, 1)
	link.cfg.OnChannelFailure = func(_ lnwire.ChannelID,
		_ lnwire.ShortChannelID, failure LinkFailureError) {

		failures <- failure
	}
	add, _ := generateHtlcAndInvoice(t, 0)
	setTestBlindingPoint(add)
	pkg := channeldb.NewFwdPkg(
		link.ShortChanID(), 42, []channeldb.LogUpdate{{UpdateMsg: add}},
		nil,
	)
	if released {
		link.cfg.DecodeHopIterators = func(_ []byte,
			_ []hop.DecodeHopIteratorRequest, _ bool) (
			[]hop.DecodeHopIteratorResponse, error) {

			payload := hop.NewLegacyPayload(&sphinx.HopData{
				ForwardAmount: uint64(add.Amount),
				OutgoingCltv:  add.Expiry,
			})

			return []hop.DecodeHopIteratorResponse{{
				HopIterator: newMockHopIterator(payload),
				FailCode:    lnwire.CodeInvalidOnionVersion,
			}}, nil
		}
	} else {
		pkg.State = channeldb.FwdStateProcessed
	}
	state := link.channel.State()
	state.Db = &replayFwdPkgStore{
		Store: state.Db,
		pkgs:  []*cstate.FwdPkg{pkg},
	}
	require.NoError(t, harness.start())
	t.Cleanup(link.Stop)

	select {
	case failure := <-failures:
		require.Equal(t, ErrInternalError, failure.code)
		require.True(t, failure.Warning)
		require.Equal(t, LinkFailureDisconnect, failure.FailureAction)
	case <-time.After(15 * time.Second):
		t.Fatal("expected a link failure")
	}
}

// TestProcessRemoteAddsMalformedFailure checks that malformed failures are
// masked on a blinded relay but retain their actual code on a cleartext hop.
func TestProcessRemoteAddsMalformedFailure(t *testing.T) {
	t.Parallel()

	for _, stage := range []string{"decode", "encrypter", "payload"} {
		t.Run("blinded/"+stage, func(t *testing.T) {
			testMalformedFailureMask(t, stage, true)
		})
	}
	t.Run("cleartext/payload", func(t *testing.T) {
		testMalformedFailureMask(t, "payload", false)
	})
}

func testMalformedFailureMask(t *testing.T, stage string, blinded bool) {
	t.Helper()

	harness, err := newSingleLinkTestHarness(
		t, btcutil.SatoshiPerBitcoin*5, 0,
	)
	require.NoError(t, err)
	require.IsType(t, &channelLink{}, harness.aliceLink)
	link, _ := harness.aliceLink.(*channelLink)
	role := hop.RouteRoleCleartext
	if blinded {
		role = hop.RouteRoleRelaying
	}
	decoder := link.cfg.DecodeHopIterators
	link.cfg.DecodeHopIterators = func(id []byte,
		reqs []hop.DecodeHopIteratorRequest, replay bool) (
		[]hop.DecodeHopIteratorResponse, error) {

		resps, err := decoder(id, reqs, replay)
		if err != nil {
			return nil, err
		}

		for i := range resps {
			switch stage {
			case "decode":
				resps[i].FailCode = lnwire.CodeInvalidOnionHmac
			case "payload":
				resps[i].HopIterator = &routeRoleIterator{
					Iterator:   resps[i].HopIterator,
					role:       role,
					payloadErr: errors.New("bad payload"),
				}
			}
		}

		return resps, nil
	}
	link.cfg.ExtractErrorEncrypter = func(*btcec.PublicKey) (
		hop.ErrorEncrypter, lnwire.FailCode) {

		return nil, lnwire.CodeInvalidOnionKey
	}
	require.NoError(t, harness.start())
	t.Cleanup(link.Stop)

	add, _ := generateHtlcAndInvoice(t, 0)
	wantCode := lnwire.CodeInvalidOnionKey
	if blinded {
		setTestBlindingPoint(add)
		wantCode = lnwire.CodeInvalidBlinding
	}
	msgs := lockInBlindingTestAdd(t, harness, link, add)
	assertMalformedCodePersisted(t, link, msgs, add, wantCode)
}

// TestChannelLinkBlindedHoldInvoiceCanceled checks delayed cancellation on an
// introduction hop, where the stored blinded bit is needed for masking.
func TestChannelLinkBlindedHoldInvoiceCanceled(t *testing.T) {
	t.Parallel()

	harness, err := newSingleLinkTestHarness(
		t, btcutil.SatoshiPerBitcoin*5, 0,
	)
	require.NoError(t, err)
	require.IsType(t, &channelLink{}, harness.aliceLink)
	link, _ := harness.aliceLink.(*channelLink)
	require.IsType(t, &mockInvoiceRegistry{}, link.cfg.Registry)
	registry, _ := link.cfg.Registry.(*mockInvoiceRegistry)
	registry.settleChan = make(chan lntypes.Hash, 1)

	add, invoice := generateHtlcAndInvoice(t, 0)
	invoice.Terms.PaymentPreimage = nil
	invoice.HodlInvoice = true
	invoice.Terms.PaymentAddr = [32]byte{1}
	pathID := chainhash.Hash(invoice.Terms.PaymentAddr)
	amt := uint64(add.Amount)
	stream, err := tlv.NewStream(record.NewTotalAmtMsatBlinded(&amt))
	require.NoError(t, err)
	var encoded bytes.Buffer
	require.NoError(t, stream.Encode(&encoded))
	payload, _, err := hop.ParseTLVPayload(&encoded)
	require.NoError(t, err)
	payload.FwdInfo.PathID = &pathID
	require.NoError(t, registry.AddInvoice(
		t.Context(), *invoice, add.PaymentHash,
	))

	decoder := link.cfg.DecodeHopIterators
	link.cfg.DecodeHopIterators = func(id []byte,
		reqs []hop.DecodeHopIteratorRequest, replay bool) (
		[]hop.DecodeHopIteratorResponse, error) {

		resps, err := decoder(id, reqs, replay)
		if err != nil {
			return nil, err
		}
		for i := range resps {
			resps[i].HopIterator = &routeRoleIterator{
				Iterator: resps[i].HopIterator,
				role:     hop.RouteRoleIntroduction,
				payload:  payload,
			}
		}

		return resps, nil
	}
	require.NoError(t, harness.start())
	t.Cleanup(link.Stop)
	msgs := lockInBlindingTestAdd(t, harness, link, add)

	select {
	case hash := <-registry.settleChan:
		require.Equal(t, lntypes.Hash(add.PaymentHash), hash)
	case <-time.After(15 * time.Second):
		t.Fatal("exit hop was not processed")
	}
	stored, err := registry.LookupInvoice(t.Context(), add.PaymentHash)
	require.NoError(t, err)
	require.Equal(t, invoices.ContractAccepted, stored.State)
	require.NoError(t, registry.CancelInvoice(t.Context(), add.PaymentHash))
	assertStandardFailurePersisted(t, link, msgs)
}

func setTestBlindingPoint(add *lnwire.UpdateAddHTLC) {
	_, blinding := btcec.PrivKeyFromBytes([]byte("blinding point"))
	add.BlindingPoint = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[lnwire.BlindingPointTlvType](blinding),
	)
}

func lockInBlindingTestAdd(t *testing.T, harness singleLinkTestHarness,
	link *channelLink, add *lnwire.UpdateAddHTLC) <-chan lnwire.Message {

	t.Helper()

	require.IsType(t, &mockPeer{}, link.cfg.Peer)
	peer, _ := link.cfg.Peer.(*mockPeer)
	msgs := peer.sentMsgs
	ctx := linkTestContext{
		t:           t,
		aliceSwitch: harness.aliceSwitch,
		aliceLink:   link,
		aliceMsgs:   msgs,
		bobChannel:  harness.bobChannel,
	}
	ctx.sendHtlcBobToAlice(add)
	ctx.sendCommitSigBobToAlice(1)
	ctx.receiveRevAndAckAliceToBob()
	ctx.receiveCommitSigAliceToBob(1)
	ctx.sendRevAndAckBobToAlice()

	return msgs
}

func readBlindingTestMessage(t *testing.T,
	msgs <-chan lnwire.Message) lnwire.Message {

	t.Helper()

	select {
	case msg := <-msgs:
		return msg
	case <-time.After(15 * time.Second):
		t.Fatal("did not receive new link message")
		return nil
	}
}
