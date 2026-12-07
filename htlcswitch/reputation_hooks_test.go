package htlcswitch

import (
	"crypto/sha256"
	"sync"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/reputation"
	"github.com/stretchr/testify/require"
)

// mockReputationManager is a stub ReputationManager that records the hook calls
// the switch makes and answers forwards with a configurable decision, used to
// assert the reputation seam fires exactly once per forward/settle/fail with
// the correct circuit keys and that the switch acts on the answer.
type mockReputationManager struct {
	mu       sync.Mutex
	forwards []reputation.ForwardRequest
	settles  []repResolve
	fails    []repResolve

	// decide answers each forward. When nil the HTLC is forwarded with
	// the accountable signal it arrived with.
	decide func(reputation.ForwardRequest) reputation.ForwardDecision
}

type repResolve struct {
	in CircuitKey
}

func (r *mockReputationManager) OnForward(
	req reputation.ForwardRequest) reputation.ForwardDecision {

	r.mu.Lock()
	defer r.mu.Unlock()
	r.forwards = append(r.forwards, req)

	if r.decide != nil {
		return r.decide(req)
	}

	return reputation.ForwardDecision{
		Forward: true, Accountable: req.Accountable,
	}
}

func (r *mockReputationManager) OnSettle(in CircuitKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.settles = append(r.settles, repResolve{in: in})
}

func (r *mockReputationManager) OnFail(in CircuitKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fails = append(r.fails, repResolve{in: in})
}

func (r *mockReputationManager) snapshot() ([]reputation.ForwardRequest,
	[]repResolve, []repResolve) {

	r.mu.Lock()
	defer r.mu.Unlock()

	return append([]reputation.ForwardRequest(nil), r.forwards...),
		append([]repResolve(nil), r.settles...),
		append([]repResolve(nil), r.fails...)
}

// newReputationTestSwitch builds a switch with the given (possibly nil)
// reputation manager wired in, plus two linked mock channels (alice -> bob).
func newReputationTestSwitch(t *testing.T, repMgr ReputationManager) (*Switch,
	*mockChannelLink, *mockChannelLink) {

	t.Helper()

	alicePeer, err := newMockServer(
		t, "alice", testStartingHeight, nil, testDefaultDelta,
	)
	if err != nil {
		t.Fatalf("unable to create alice server: %v", err)
	}
	bobPeer, err := newMockServer(
		t, "bob", testStartingHeight, nil, testDefaultDelta,
	)
	if err != nil {
		t.Fatalf("unable to create bob server: %v", err)
	}

	s, err := initSwitchWithTempDB(t, testStartingHeight)
	if err != nil {
		t.Fatalf("unable to init switch: %v", err)
	}

	// Wire the reputation manager into the switch config before starting.
	s.cfg.ReputationManager = repMgr

	if err := s.Start(); err != nil {
		t.Fatalf("unable to start switch: %v", err)
	}
	t.Cleanup(func() { _ = s.Stop() })

	chanID1, chanID2, aliceChanID, bobChanID := genIDs()

	aliceLink := newMockChannelLink(
		s, chanID1, aliceChanID, emptyScid, alicePeer, true, false,
		false, false,
	)
	bobLink := newMockChannelLink(
		s, chanID2, bobChanID, emptyScid, bobPeer, true, false, false,
		false,
	)
	if err := s.AddLink(aliceLink); err != nil {
		t.Fatalf("unable to add alice link: %v", err)
	}
	if err := s.AddLink(bobLink); err != nil {
		t.Fatalf("unable to add bob link: %v", err)
	}

	return s, aliceLink, bobLink
}

// TestSwitchReputationForwardSettle asserts that forwarding then settling an
// HTLC fires OnForward and OnSettle exactly once with the correct circuit keys.
func TestSwitchReputationForwardSettle(t *testing.T) {
	t.Parallel()

	repMgr := &mockReputationManager{}
	s, aliceLink, bobLink := newReputationTestSwitch(t, repMgr)

	preimage, err := genPreimage()
	if err != nil {
		t.Fatalf("unable to generate preimage: %v", err)
	}
	rhash := sha256.Sum256(preimage[:])

	addPkt := &htlcPacket{
		incomingChanID: aliceLink.ShortChanID(),
		incomingHTLCID: 0,
		outgoingChanID: bobLink.ShortChanID(),
		obfuscator:     NewMockObfuscator(),
		htlc: &lnwire.UpdateAddHTLC{
			PaymentHash: rhash,
			Amount:      1,
		},
	}
	if err := s.ForwardPackets(nil, addPkt); err != nil {
		t.Fatal(err)
	}

	select {
	case <-bobLink.packets:
		if err := bobLink.completeCircuit(addPkt); err != nil {
			t.Fatalf("unable to complete circuit: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("add was not propagated to destination")
	}

	forwards, _, _ := repMgr.snapshot()
	if len(forwards) != 1 {
		t.Fatalf("expected 1 OnForward, got %d", len(forwards))
	}
	if forwards[0].Incoming.ChanID != aliceLink.ShortChanID() ||
		forwards[0].IncomingChan != aliceLink.ChanID() ||
		forwards[0].OutgoingChan != bobLink.ChanID() {

		t.Fatalf("OnForward wrong keys: in=%v in_chan=%v out_chan=%v",
			forwards[0].Incoming, forwards[0].IncomingChan,
			forwards[0].OutgoingChan)
	}

	settlePkt := &htlcPacket{
		outgoingChanID: bobLink.ShortChanID(),
		outgoingHTLCID: 0,
		amount:         1,
		htlc: &lnwire.UpdateFulfillHTLC{
			PaymentPreimage: preimage,
		},
	}
	if err := s.ForwardPackets(nil, settlePkt); err != nil {
		t.Fatal(err)
	}

	select {
	case pkt := <-aliceLink.packets:
		if err := aliceLink.deleteCircuit(pkt); err != nil {
			t.Fatalf("unable to remove circuit: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("settle was not propagated upstream")
	}

	_, settles, fails := repMgr.snapshot()
	require.Len(t, settles, 1, "expected exactly 1 OnSettle")
	require.Equal(t, aliceLink.ShortChanID(), settles[0].in.ChanID,
		"OnSettle wrong incoming key")
	require.Empty(t, fails, "expected 0 OnFail")
}

// TestSwitchReputationForwardFail asserts that forwarding then failing an HTLC
// fires OnForward and OnFail (not OnSettle).
func TestSwitchReputationForwardFail(t *testing.T) {
	t.Parallel()

	repMgr := &mockReputationManager{}
	s, aliceLink, bobLink := newReputationTestSwitch(t, repMgr)

	preimage, err := genPreimage()
	if err != nil {
		t.Fatalf("unable to generate preimage: %v", err)
	}
	rhash := sha256.Sum256(preimage[:])

	addPkt := &htlcPacket{
		incomingChanID: aliceLink.ShortChanID(),
		incomingHTLCID: 0,
		outgoingChanID: bobLink.ShortChanID(),
		obfuscator:     NewMockObfuscator(),
		htlc: &lnwire.UpdateAddHTLC{
			PaymentHash: rhash,
			Amount:      1,
		},
	}
	if err := s.ForwardPackets(nil, addPkt); err != nil {
		t.Fatal(err)
	}

	select {
	case <-bobLink.packets:
		if err := bobLink.completeCircuit(addPkt); err != nil {
			t.Fatalf("unable to complete circuit: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("add was not propagated to destination")
	}

	failPkt := &htlcPacket{
		outgoingChanID: bobLink.ShortChanID(),
		outgoingHTLCID: 0,
		amount:         1,
		htlc:           &lnwire.UpdateFailHTLC{},
	}
	if err := s.ForwardPackets(nil, failPkt); err != nil {
		t.Fatal(err)
	}

	select {
	case pkt := <-aliceLink.packets:
		if err := aliceLink.deleteCircuit(pkt); err != nil {
			t.Fatalf("unable to remove circuit: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("fail was not propagated upstream")
	}

	forwards, settles, fails := repMgr.snapshot()
	require.Len(t, forwards, 1, "expected exactly 1 OnForward")
	require.Len(t, fails, 1, "expected exactly 1 OnFail")
	require.Equal(t, aliceLink.ShortChanID(), fails[0].in.ChanID,
		"OnFail wrong incoming key")
	require.Empty(t, settles, "expected 0 OnSettle")
}

// panicReputationManager is a stub whose hooks always panic, used to prove the
// switch's forwarding path survives a misbehaving (buggy) reputation
// subsystem. It also counts calls, so a test can assert that the guard
// still forwards every hook to it.
type panicReputationManager struct {
	mu    sync.Mutex
	calls int
}

func (p *panicReputationManager) bump() {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
}

func (p *panicReputationManager) callCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()

	return p.calls
}

func (p *panicReputationManager) OnForward(
	_ reputation.ForwardRequest) reputation.ForwardDecision {

	p.bump()
	panic("boom from OnForward")
}

func (p *panicReputationManager) OnSettle(_ CircuitKey) {
	p.bump()
	panic("boom from OnSettle")
}

func (p *panicReputationManager) OnFail(_ CircuitKey) {
	p.bump()
	panic("boom from OnFail")
}

// mustNotPanic fails the test if fn panics (the guard should absorb it).
func mustNotPanic(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("panic escaped the reputation guard: %v", r)
		}
	}()
	fn()
}

// TestGuardedReputationManagerRecovers asserts that the panic boundary around
// the reputation hooks (NewGuardedReputationManager) swallows a hook panic, so
// that a bug in the log-only subsystem can never propagate to the caller. This
// is the unit-level proof; TestSwitchReputationPanicSurvives drives it through
// the live switch.
func TestGuardedReputationManagerRecovers(t *testing.T) {
	t.Parallel()

	inner := &panicReputationManager{}
	guard := NewGuardedReputationManager(inner)

	in := CircuitKey{ChanID: lnwire.NewShortChanIDFromInt(1)}

	// Every hook panics internally; the guard must recover each time so the
	// caller's goroutine is unaffected. A panicking OnForward answers to
	// forward the HTLC with the accountable signal it arrived with.
	mustNotPanic(t, func() {
		d := guard.OnForward(reputation.ForwardRequest{
			Incoming: in, Accountable: true,
		})
		require.Equal(t, reputation.ForwardDecision{
			Forward: true, Accountable: true,
		}, d)

		guard.OnSettle(in)
		guard.OnFail(in)
	})
	if inner.callCount() != 3 {
		t.Fatalf("every hook should have reached the inner manager, "+
			"got %d calls", inner.callCount())
	}
}

// TestSwitchReputationPanicSurvives drives a forward through a live switch
// whose reputation manager panics in OnForward, and asserts the HTLC is still
// forwarded to the destination, i.e. a subsystem panic cannot take down the
// switch's forwarding goroutine.
func TestSwitchReputationPanicSurvives(t *testing.T) {
	t.Parallel()

	guard := NewGuardedReputationManager(&panicReputationManager{})
	s, aliceLink, bobLink := newReputationTestSwitch(t, guard)

	preimage, err := genPreimage()
	if err != nil {
		t.Fatalf("unable to generate preimage: %v", err)
	}
	rhash := sha256.Sum256(preimage[:])

	addPkt := &htlcPacket{
		incomingChanID: aliceLink.ShortChanID(),
		incomingHTLCID: 0,
		outgoingChanID: bobLink.ShortChanID(),
		obfuscator:     NewMockObfuscator(),
		htlc: &lnwire.UpdateAddHTLC{
			PaymentHash: rhash,
			Amount:      1,
		},
	}
	if err := s.ForwardPackets(nil, addPkt); err != nil {
		t.Fatal(err)
	}

	// Despite OnForward panicking, the HTLC must still reach the
	// destination link, so forwarding is unaffected.
	select {
	case <-bobLink.packets:
		if err := bobLink.completeCircuit(addPkt); err != nil {
			t.Fatalf("unable to complete circuit: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("add was not propagated despite reputation panic")
	}
}

// TestSwitchReputationLocalSendSkipped asserts that a locally-originated HTLC
// (this node is the payment source) does NOT invoke the reputation hooks: only
// genuine forwards are observed. A false trigger here would pollute reputation
// with the node's own payments.
func TestSwitchReputationLocalSendSkipped(t *testing.T) {
	t.Parallel()

	repMgr := &mockReputationManager{}

	peer, err := newMockServer(
		t, "alice", testStartingHeight, nil, testDefaultDelta,
	)
	if err != nil {
		t.Fatalf("unable to create server: %v", err)
	}

	s, err := initSwitchWithTempDB(t, testStartingHeight)
	if err != nil {
		t.Fatalf("unable to init switch: %v", err)
	}
	s.cfg.ReputationManager = repMgr
	if err := s.Start(); err != nil {
		t.Fatalf("unable to start switch: %v", err)
	}
	t.Cleanup(func() { _ = s.Stop() })

	chanID, _, aliceChanID, _ := genIDs()
	link := newMockChannelLink(
		s, chanID, aliceChanID, emptyScid, peer, true, false, false,
		true,
	)
	if err := s.AddLink(link); err != nil {
		t.Fatalf("unable to add link: %v", err)
	}

	preimage, err := genPreimage()
	if err != nil {
		t.Fatalf("unable to generate preimage: %v", err)
	}
	rhash := sha256.Sum256(preimage[:])

	// SendHTLC originates a payment from this node (incoming chan is
	// hop.Source), so it must not be treated as a forward.
	htlc := &lnwire.UpdateAddHTLC{PaymentHash: rhash, Amount: 1}
	if err := s.SendHTLC(link.ShortChanID(), 0, htlc); err != nil {
		t.Fatalf("unable to send local htlc: %v", err)
	}

	// Drain the add from the outgoing link so it is actually dispatched.
	select {
	case <-link.packets:
	case <-time.After(time.Second):
		t.Fatal("local add was not dispatched")
	}

	forwards, settles, fails := repMgr.snapshot()
	if len(forwards) != 0 {
		t.Fatalf("local send must not trigger OnForward, got %d",
			len(forwards))
	}
	if len(settles) != 0 || len(fails) != 0 {
		t.Fatalf("local send must not trigger resolutions, got "+
			"%d settles %d fails", len(settles), len(fails))
	}
}

// TestSwitchReputationNilManagerNoop asserts that with no reputation manager
// configured (the default), forwarding works and nothing panics, i.e. the
// hooks are safely skipped.
func TestSwitchReputationNilManagerNoop(t *testing.T) {
	t.Parallel()

	s, aliceLink, bobLink := newReputationTestSwitch(t, nil)

	preimage, err := genPreimage()
	if err != nil {
		t.Fatalf("unable to generate preimage: %v", err)
	}
	rhash := sha256.Sum256(preimage[:])

	addPkt := &htlcPacket{
		incomingChanID: aliceLink.ShortChanID(),
		incomingHTLCID: 0,
		outgoingChanID: bobLink.ShortChanID(),
		obfuscator:     NewMockObfuscator(),
		htlc: &lnwire.UpdateAddHTLC{
			PaymentHash: rhash,
			Amount:      1,
		},
	}
	if err := s.ForwardPackets(nil, addPkt); err != nil {
		t.Fatal(err)
	}

	select {
	case <-bobLink.packets:
		if err := bobLink.completeCircuit(addPkt); err != nil {
			t.Fatalf("unable to complete circuit: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("add was not propagated with nil reputation manager")
	}
}

// accountableAddPkt builds a forwarding add packet from alice to bob whose
// incoming HTLC carries the experimental accountable bit set.
func accountableAddPkt(t *testing.T, alice,
	bob *mockChannelLink) *htlcPacket {

	t.Helper()

	return addPktWithRecords(t, alice, bob, lnwire.CustomRecords{
		uint64(lnwire.ExperimentalAccountableType): {
			lnwire.ExperimentalAccountable,
		},
	})
}

// addPktWithRecords builds a forwarding add packet from alice to bob whose
// incoming HTLC carries the given custom records.
func addPktWithRecords(t *testing.T, alice, bob *mockChannelLink,
	records lnwire.CustomRecords) *htlcPacket {

	t.Helper()

	preimage, err := genPreimage()
	if err != nil {
		t.Fatalf("unable to generate preimage: %v", err)
	}
	rhash := sha256.Sum256(preimage[:])

	return &htlcPacket{
		incomingChanID: alice.ShortChanID(),
		incomingHTLCID: 0,
		outgoingChanID: bob.ShortChanID(),
		obfuscator:     NewMockObfuscator(),
		htlc: &lnwire.UpdateAddHTLC{
			PaymentHash:   rhash,
			Amount:        1,
			CustomRecords: records,
		},
	}
}

// TestSwitchReputationAdvertisedFee asserts that the switch feeds the fee the
// node ADVERTISED for the forward (not the offered in-out delta) to OnForward:
// the outgoing link's outbound fee plus the incoming link's inbound fee,
// clamped at zero when an inbound discount pushes the total negative.
func TestSwitchReputationAdvertisedFee(t *testing.T) {
	t.Parallel()

	const outFee = lnwire.MilliSatoshi(4242)

	tests := []struct {
		name       string
		inboundFee models.InboundFee
		wantFee    lnwire.MilliSatoshi
	}{{
		// No inbound fee: only the outgoing link's advertised fee.
		name:    "outbound only",
		wantFee: outFee,
	}, {
		// A positive inbound fee is added on top.
		name:       "inbound fee added",
		inboundFee: models.InboundFee{Base: 100},
		wantFee:    outFee + 100,
	}, {
		// An inbound discount larger than the outbound fee clamps the
		// total at zero rather than going negative.
		name:       "inbound discount clamped",
		inboundFee: models.InboundFee{Base: -5000},
		wantFee:    0,
	}}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			repMgr := &mockReputationManager{}
			s, aliceLink, bobLink := newReputationTestSwitch(
				t, repMgr,
			)

			// The outgoing (bob) link advertises a fee distinct
			// from any in-out delta so we can prove the switch
			// sources the advertised value.
			bobLink.advertisedFee = outFee

			// The incoming link stamps its inbound fee schedule
			// onto the packet; mirror that here.
			addPkt := accountableAddPkt(t, aliceLink, bobLink)
			addPkt.inboundFee = test.inboundFee

			if err := s.ForwardPackets(nil, addPkt); err != nil {
				t.Fatal(err)
			}

			select {
			case <-bobLink.packets:
				err := bobLink.completeCircuit(addPkt)
				if err != nil {
					t.Fatalf("unable to complete "+
						"circuit: %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("add was not propagated to " +
					"destination")
			}

			forwards, _, _ := repMgr.snapshot()
			if len(forwards) != 1 {
				t.Fatalf("expected 1 OnForward, got %d",
					len(forwards))
			}
			if forwards[0].Fee != test.wantFee {
				t.Fatalf("advertised fee: got %d, want %d",
					forwards[0].Fee,
					test.wantFee)
			}
		})
	}
}

// TestSwitchReputationAccountableAsReceived asserts that the accountable bit
// fed to OnForward is the one the incoming HTLC carried: set when the upstream
// peer marked the HTLC accountable, unset otherwise. Whether this node forwards
// the experimental signal downstream is the outgoing link's concern and must
// not change what is reported.
func TestSwitchReputationAccountableAsReceived(t *testing.T) {
	t.Parallel()

	forwardAndSnapshot := func(t *testing.T, addPkt *htlcPacket,
		repMgr *mockReputationManager, s *Switch,
		bobLink *mockChannelLink) bool {

		t.Helper()

		if err := s.ForwardPackets(nil, addPkt); err != nil {
			t.Fatal(err)
		}

		select {
		case <-bobLink.packets:
			if err := bobLink.completeCircuit(addPkt); err != nil {
				t.Fatalf("complete circuit: %v", err)
			}
		case <-time.After(time.Second):
			t.Fatal("add was not propagated to destination")
		}

		forwards, _, _ := repMgr.snapshot()
		if len(forwards) != 1 {
			t.Fatalf("expected 1 OnForward, got %d", len(forwards))
		}

		return forwards[0].Accountable
	}

	t.Run("accountable when received accountable", func(t *testing.T) {
		t.Parallel()

		repMgr := &mockReputationManager{}
		s, aliceLink, bobLink := newReputationTestSwitch(t, repMgr)

		addPkt := accountableAddPkt(t, aliceLink, bobLink)
		if !forwardAndSnapshot(t, addPkt, repMgr, s, bobLink) {
			t.Fatalf("expected accountable=true")
		}
	})

	t.Run("unaccountable when record absent", func(t *testing.T) {
		t.Parallel()

		repMgr := &mockReputationManager{}
		s, aliceLink, bobLink := newReputationTestSwitch(t, repMgr)

		addPkt := addPktWithRecords(t, aliceLink, bobLink, nil)
		if forwardAndSnapshot(t, addPkt, repMgr, s, bobLink) {
			t.Fatalf("expected accountable=false")
		}
	})

	t.Run("unaccountable when record is zero", func(t *testing.T) {
		t.Parallel()

		repMgr := &mockReputationManager{}
		s, aliceLink, bobLink := newReputationTestSwitch(t, repMgr)

		addPkt := addPktWithRecords(
			t, aliceLink, bobLink, lnwire.CustomRecords{
				uint64(lnwire.ExperimentalAccountableType): {
					lnwire.ExperimentalUnaccountable,
				},
			},
		)
		if forwardAndSnapshot(t, addPkt, repMgr, s, bobLink) {
			t.Fatalf("expected accountable=false")
		}
	})
}

// TestSwitchReputationZeroConfChannelID asserts that the channel id reported
// to OnForward is the outgoing link's channel_id both while a zero-conf channel
// is addressed by its alias and after it has confirmed and is addressed by its
// real short channel id. The reputation history therefore stays on one key
// across the scid change.
func TestSwitchReputationZeroConfChannelID(t *testing.T) {
	t.Parallel()

	alicePeer, err := newMockServer(
		t, "alice", testStartingHeight, nil, testDefaultDelta,
	)
	require.NoError(t, err)
	bobPeer, err := newMockServer(
		t, "bob", testStartingHeight, nil, testDefaultDelta,
	)
	require.NoError(t, err)

	s, err := initSwitchWithTempDB(t, testStartingHeight)
	require.NoError(t, err)

	repMgr := &mockReputationManager{}
	s.cfg.ReputationManager = repMgr

	require.NoError(t, s.Start())
	t.Cleanup(func() { _ = s.Stop() })

	chanID1, chanID2, aliceScid, _ := genIDs()

	alias := lnwire.ShortChannelID{BlockHeight: 16_000_000}
	realScid := lnwire.ShortChannelID{BlockHeight: 500_000}

	aliceLink := newMockChannelLink(
		s, chanID1, aliceScid, emptyScid, alicePeer, true, false,
		false, false,
	)
	bobLink := newMockChannelLink(
		s, chanID2, alias, emptyScid, bobPeer, true, false, true,
		false,
	)
	require.NoError(t, s.AddLink(aliceLink))
	require.NoError(t, s.AddLink(bobLink))

	forward := func(t *testing.T, htlcID uint64,
		outgoing lnwire.ShortChannelID) {

		t.Helper()

		preimage, err := genPreimage()
		require.NoError(t, err)
		rhash := sha256.Sum256(preimage[:])

		addPkt := &htlcPacket{
			incomingChanID: aliceLink.ShortChanID(),
			incomingHTLCID: htlcID,
			outgoingChanID: outgoing,
			obfuscator:     NewMockObfuscator(),
			htlc: &lnwire.UpdateAddHTLC{
				PaymentHash: rhash,
				Amount:      1,
			},
		}
		require.NoError(t, s.ForwardPackets(nil, addPkt))

		select {
		case <-bobLink.packets:
			require.NoError(t, bobLink.completeCircuit(addPkt))
		case <-time.After(time.Second):
			t.Fatal("add was not propagated to destination")
		}
	}

	// Before confirmation the channel is only reachable by its alias.
	forward(t, 0, alias)

	// Confirm the zero-conf channel so it gains a real scid and is
	// reachable by that as well.
	bobLink.realScid = realScid
	bobLink.confirmedZC = true
	require.NoError(t, s.UpdateShortChanID(chanID2, realScid))

	forward(t, 1, realScid)

	forwards, _, _ := repMgr.snapshot()
	require.Len(t, forwards, 2)
	for _, fwd := range forwards {
		require.Equal(t, aliceLink.ChanID(), fwd.IncomingChan)
		require.Equal(t, bobLink.ChanID(), fwd.OutgoingChan,
			"outgoing channel id must not change with the scid")
	}
}

// TestSwitchReputationNonStrictForward asserts that when the switch forwards an
// HTLC over a channel other than the one the sender asked for (non-strict
// forwarding, where the requested link cannot take the HTLC but another link to
// the same peer can), the reputation manager is told about the channel the HTLC
// actually went out on, and the resolution reports that same channel.
//
// This matters because the manager records the pending HTLC against the
// channel reported at forward time: reporting the requested channel here would
// attribute the HTLC's reputation and in-flight risk to a channel it never
// went out on.
func TestSwitchReputationNonStrictForward(t *testing.T) {
	t.Parallel()

	repMgr := &mockReputationManager{}

	alicePeer, err := newMockServer(
		t, "alice", testStartingHeight, nil, testDefaultDelta,
	)
	require.NoError(t, err, "unable to create alice server")
	bobPeer, err := newMockServer(
		t, "bob", testStartingHeight, nil, testDefaultDelta,
	)
	require.NoError(t, err, "unable to create bob server")

	s, err := initSwitchWithTempDB(t, testStartingHeight)
	require.NoError(t, err, "unable to init switch")

	s.cfg.ReputationManager = repMgr
	require.NoError(t, s.Start())
	t.Cleanup(func() { _ = s.Stop() })

	chanID1, aliceChanID := genID()
	aliceLink := newMockChannelLink(
		s, chanID1, aliceChanID, emptyScid, alicePeer, true, false,
		false, false,
	)

	// Bob has two channels with us. The first is the one the sender asked
	// for, but it cannot take the HTLC, so the switch must fall back to the
	// second one.
	chanID2, bobChanID1 := genID()
	requestedLink := newMockChannelLink(
		s, chanID2, bobChanID1, emptyScid, bobPeer, true, false, false,
		false,
	)
	requestedLink.checkHtlcForwardResult = NewDetailedLinkError(
		lnwire.NewTemporaryChannelFailure(nil),
		OutgoingFailureInsufficientBalance,
	)

	chanID3, bobChanID2 := genID()
	chosenLink := newMockChannelLink(
		s, chanID3, bobChanID2, emptyScid, bobPeer, true, false, false,
		false,
	)

	require.NoError(t, s.AddLink(aliceLink))
	require.NoError(t, s.AddLink(requestedLink))
	require.NoError(t, s.AddLink(chosenLink))

	preimage, err := genPreimage()
	require.NoError(t, err, "unable to generate preimage")
	rhash := sha256.Sum256(preimage[:])

	// The packet asks for Bob's first channel, which cannot forward it.
	addPkt := &htlcPacket{
		incomingChanID: aliceLink.ShortChanID(),
		incomingHTLCID: 0,
		outgoingChanID: requestedLink.ShortChanID(),
		obfuscator:     NewMockObfuscator(),
		htlc: &lnwire.UpdateAddHTLC{
			PaymentHash: rhash,
			Amount:      1,
		},
	}
	require.NoError(t, s.ForwardPackets(nil, addPkt))

	select {
	case <-chosenLink.packets:
		require.NoError(t, chosenLink.completeCircuit(addPkt))

	case <-requestedLink.packets:
		t.Fatal("htlc went out on the link that cannot forward it")

	case <-time.After(time.Second):
		t.Fatal("add was not propagated to destination")
	}

	// The forward must be reported against the channel actually used, not
	// the one the sender requested.
	forwards, _, _ := repMgr.snapshot()
	require.Len(t, forwards, 1)
	require.Equal(t, chosenLink.ChanID(), forwards[0].OutgoingChan,
		"forward must report the chosen outgoing channel")

	settlePkt := &htlcPacket{
		outgoingChanID: chosenLink.ShortChanID(),
		outgoingHTLCID: 0,
		amount:         1,
		htlc: &lnwire.UpdateFulfillHTLC{
			PaymentPreimage: preimage,
		},
	}
	require.NoError(t, s.ForwardPackets(nil, settlePkt))

	select {
	case pkt := <-aliceLink.packets:
		require.NoError(t, aliceLink.deleteCircuit(pkt))

	case <-time.After(time.Second):
		t.Fatal("settle was not propagated upstream")
	}

	// The resolution matches the add by its incoming circuit key.
	_, settles, _ := repMgr.snapshot()
	require.Len(t, settles, 1)
	require.Equal(t, forwards[0].Incoming, settles[0].in,
		"resolve must report the same incoming circuit as the forward")
}

// TestSwitchReputationMailboxFailAdd asserts that an add failed back through
// the outgoing link's mailbox (mailbox.FailAdd) still reaches the reputation
// manager as a fail with the HTLC's incoming circuit key.
//
// This is the path taken when the outgoing link cannot commit the HTLC
// (channel.AddHTLC fails, the link is flushing, fee exposure is hit) or the
// mailbox delivery deadline elapses. No keystone was ever set for the circuit
// and the mailbox builds a fresh fail packet that carries no outgoing scid, so
// this resolution path cannot name the outgoing channel; the manager must be
// able to match the fail to the forward by circuit key alone.
func TestSwitchReputationMailboxFailAdd(t *testing.T) {
	t.Parallel()

	repMgr := &mockReputationManager{}
	s, aliceLink, bobLink := newReputationTestSwitch(t, repMgr)

	preimage, err := genPreimage()
	require.NoError(t, err, "unable to generate preimage")
	rhash := sha256.Sum256(preimage[:])

	addPkt := &htlcPacket{
		incomingChanID: aliceLink.ShortChanID(),
		incomingHTLCID: 0,
		outgoingChanID: bobLink.ShortChanID(),
		obfuscator:     NewMockObfuscator(),
		htlc: &lnwire.UpdateAddHTLC{
			PaymentHash: rhash,
			Amount:      1,
		},
	}
	require.NoError(t, s.ForwardPackets(nil, addPkt))

	// Take the packet out of the outgoing link's mailbox, but do NOT call
	// completeCircuit: that is what sets the keystone, and the whole point
	// of this path is that the add fails before a keystone exists.
	var queued *htlcPacket
	select {
	case queued = <-bobLink.packets:
	case <-time.After(time.Second):
		t.Fatal("add was not propagated to the destination link")
	}

	forwards, _, _ := repMgr.snapshot()
	require.Len(t, forwards, 1)

	// The outgoing link cannot add the HTLC to its commitment, so it fails
	// the add back through the mailbox.
	bobLink.mailBox.FailAdd(queued)

	select {
	case <-aliceLink.packets:
	case <-time.After(time.Second):
		t.Fatal("fail was not propagated upstream")
	}

	// The fail must reach the manager with the same incoming circuit key
	// as the forward, so the pending HTLC it recorded can be resolved.
	require.Eventually(t, func() bool {
		_, _, fails := repMgr.snapshot()

		return len(fails) == 1
	}, 2*time.Second, 10*time.Millisecond)

	_, _, fails := repMgr.snapshot()
	require.Equal(t, forwards[0].Incoming, fails[0].in,
		"mailbox fail must resolve the same incoming circuit as the "+
			"forward")
}

// forwardToDecision forwards an add packet through the switch and waits for
// whatever the switch sends on to the destination or back to the source.
func forwardToDecision(t *testing.T, s *Switch, addPkt *htlcPacket,
	aliceLink, bobLink *mockChannelLink) (*htlcPacket, *htlcPacket) {

	t.Helper()

	require.NoError(t, s.ForwardPackets(nil, addPkt))

	select {
	case pkt := <-bobLink.packets:
		return pkt, nil

	case pkt := <-aliceLink.packets:
		return nil, pkt

	case <-time.After(time.Second):
		t.Fatal("switch did nothing with the add")

		return nil, nil
	}
}

// TestSwitchReputationRefusesForward asserts that when the reputation manager
// refuses a forward the switch fails the HTLC back to the incoming link with
// temporary_channel_failure and never hands it to the outgoing link.
func TestSwitchReputationRefusesForward(t *testing.T) {
	t.Parallel()

	refuse := func(reputation.ForwardRequest) reputation.ForwardDecision {
		return reputation.ForwardDecision{Forward: false}
	}
	repMgr := &mockReputationManager{decide: refuse}
	s, aliceLink, bobLink := newReputationTestSwitch(t, repMgr)

	addPkt := addPktWithRecords(t, aliceLink, bobLink, nil)
	forwarded, failed := forwardToDecision(
		t, s, addPkt, aliceLink, bobLink,
	)
	require.Nil(t, forwarded, "refused htlc reached the outgoing link")
	require.NotNil(t, failed)

	require.IsType(t, &lnwire.UpdateFailHTLC{}, failed.htlc)
	require.Equal(
		t, OutgoingFailureResourceConservation,
		failed.linkFailure.FailureDetail,
	)
	require.IsType(
		t, &lnwire.FailTemporaryChannelFailure{},
		failed.linkFailure.WireMessage(),
	)

	// The manager was asked once and told nothing else: a refused HTLC
	// was never pending.
	forwards, settles, fails := repMgr.snapshot()
	require.Len(t, forwards, 1)
	require.Empty(t, settles)
	require.Empty(t, fails)
}

// TestSwitchReputationUpgradesAccountable asserts that the switch sets the
// experimental accountable signal on the outgoing HTLC when the manager says
// so, but only when the incoming link wrote the record, which it does only
// when the node forwards the experimental signal.
func TestSwitchReputationUpgradesAccountable(t *testing.T) {
	t.Parallel()

	accountable := func(
		reputation.ForwardRequest) reputation.ForwardDecision {

		return reputation.ForwardDecision{
			Forward: true, Accountable: true,
		}
	}

	key := uint64(lnwire.ExperimentalAccountableType)

	t.Run("record upgraded", func(t *testing.T) {
		t.Parallel()

		repMgr := &mockReputationManager{decide: accountable}
		s, aliceLink, bobLink := newReputationTestSwitch(t, repMgr)

		addPkt := addPktWithRecords(
			t, aliceLink, bobLink, lnwire.CustomRecords{
				key: {lnwire.ExperimentalUnaccountable},
			},
		)
		forwarded, _ := forwardToDecision(
			t, s, addPkt, aliceLink, bobLink,
		)
		require.NotNil(t, forwarded)

		htlc, ok := forwarded.htlc.(*lnwire.UpdateAddHTLC)
		require.True(t, ok, "forwarded %T", forwarded.htlc)
		require.Equal(
			t, []byte{lnwire.ExperimentalAccountable},
			htlc.CustomRecords[key],
		)
	})

	t.Run("record absent is left alone", func(t *testing.T) {
		t.Parallel()

		repMgr := &mockReputationManager{decide: accountable}
		s, aliceLink, bobLink := newReputationTestSwitch(t, repMgr)

		addPkt := addPktWithRecords(t, aliceLink, bobLink, nil)
		forwarded, _ := forwardToDecision(
			t, s, addPkt, aliceLink, bobLink,
		)
		require.NotNil(t, forwarded)

		htlc, ok := forwarded.htlc.(*lnwire.UpdateAddHTLC)
		require.True(t, ok, "forwarded %T", forwarded.htlc)
		require.Nil(t, htlc.CustomRecords)
	})

	t.Run("not upgraded unless told", func(t *testing.T) {
		t.Parallel()

		repMgr := &mockReputationManager{}
		s, aliceLink, bobLink := newReputationTestSwitch(t, repMgr)

		addPkt := addPktWithRecords(
			t, aliceLink, bobLink, lnwire.CustomRecords{
				key: {lnwire.ExperimentalUnaccountable},
			},
		)
		forwarded, _ := forwardToDecision(
			t, s, addPkt, aliceLink, bobLink,
		)
		require.NotNil(t, forwarded)

		htlc, ok := forwarded.htlc.(*lnwire.UpdateAddHTLC)
		require.True(t, ok, "forwarded %T", forwarded.htlc)
		require.Equal(
			t, []byte{lnwire.ExperimentalUnaccountable},
			htlc.CustomRecords[key],
		)
	})
}

// TestSwitchReputationRequestFields asserts that the switch hands the manager
// the incoming channel's limits and the onion's upgrade marker.
func TestSwitchReputationRequestFields(t *testing.T) {
	t.Parallel()

	repMgr := &mockReputationManager{}
	s, aliceLink, bobLink := newReputationTestSwitch(t, repMgr)
	aliceLink.maxAcceptedHTLCs = 483
	aliceLink.maxInFlight = 1_000_000

	addPkt := addPktWithRecords(t, aliceLink, bobLink, nil)
	addPkt.upgradeAccountability = true
	addPkt.incomingAmount = 1500
	addPkt.amount = 1000
	addPkt.incomingTimeout = 600
	forwarded, _ := forwardToDecision(t, s, addPkt, aliceLink, bobLink)
	require.NotNil(t, forwarded)

	forwards, _, _ := repMgr.snapshot()
	require.Len(t, forwards, 1)
	req := forwards[0]
	require.True(t, req.UpgradeAccountability)
	require.Equal(t, reputation.ChannelLimits{
		MaxAcceptedHTLCs: 483, MaxInFlight: 1_000_000,
	}, req.IncomingLimits)
	require.EqualValues(t, 1500, req.IncomingAmt)
	require.EqualValues(t, 1000, req.OutgoingAmt)
	require.EqualValues(t, 600, req.IncomingCltv)
	require.EqualValues(t, testStartingHeight, req.Height)
}
