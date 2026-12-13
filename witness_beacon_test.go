package lnd

import (
	"errors"
	"testing"

	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/htlcswitch"
	"github.com/lightningnetwork/lnd/htlcswitch/hop"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// TestWitnessBeaconIntercept tests that the beacon passes on subscriptions to
// the interceptor correctly.
func TestWitnessBeaconIntercept(t *testing.T) {
	var interceptedFwd htlcswitch.InterceptedForward
	interceptor := func(fwd htlcswitch.InterceptedForward) error {
		interceptedFwd = fwd

		return nil
	}
	var canceledKey models.CircuitKey
	cancelInterceptor := func(key models.CircuitKey) error {
		canceledKey = key

		return nil
	}

	p := newPreimageBeacon(
		&mockWitnessCache{}, interceptor, cancelInterceptor,
	)

	preimage := lntypes.Preimage{1, 2, 3}
	hash := preimage.Hash()

	subscription, err := p.SubscribeUpdates(
		lnwire.NewShortChanIDFromInt(1),
		&chanstate.HTLC{
			RHash: hash,
		},
		&hop.Payload{},
		[]byte{2},
	)
	require.NoError(t, err)

	require.NoError(t, interceptedFwd.Settle(preimage))

	update := <-subscription.WitnessUpdates
	require.Equal(t, preimage, update)

	subscription.CancelSubscription()
	require.Equal(t, interceptedFwd.Packet().IncomingCircuit, canceledKey)
}

// TestWitnessBeaconInterceptErrorCancels tests that a failed interceptor offer
// tears down the witness subscription and on-chain intercept handle.
func TestWitnessBeaconInterceptErrorCancels(t *testing.T) {
	errInterceptor := errors.New("interceptor error")

	interceptor := func(htlcswitch.InterceptedForward) error {
		return errInterceptor
	}

	var canceledKey models.CircuitKey
	cancelInterceptor := func(key models.CircuitKey) error {
		canceledKey = key

		return nil
	}

	p := newPreimageBeacon(
		&mockWitnessCache{}, interceptor, cancelInterceptor,
	)

	chanID := lnwire.NewShortChanIDFromInt(1)
	htlc := &chanstate.HTLC{
		HtlcIndex: 2,
		RHash:     lntypes.Hash{3},
	}

	subscription, err := p.SubscribeUpdates(
		chanID, htlc, &hop.Payload{}, []byte{2},
	)
	require.ErrorIs(t, err, errInterceptor)
	require.Nil(t, subscription)

	require.Equal(t, models.CircuitKey{
		ChanID: chanID,
		HtlcID: htlc.HtlcIndex,
	}, canceledKey)

	p.RLock()
	require.Empty(t, p.subscribers)
	p.RUnlock()
}

// TestWitnessBeaconInterceptNodeID asserts that for a node-ID next hop the
// on-chain interceptor reports the exit-hop SCID (hop.Exit) together with the
// requested next node's public key, matching the off-chain interceptor. The
// next hop is not resolved against the circuit map; the RPC boundary maps
// hop.Exit to the sentinel.
func TestWitnessBeaconInterceptNodeID(t *testing.T) {
	var interceptedFwd htlcswitch.InterceptedForward
	interceptor := func(fwd htlcswitch.InterceptedForward) error {
		interceptedFwd = fwd

		return nil
	}

	p := newPreimageBeacon(
		&mockWitnessCache{}, interceptor,
		func(models.CircuitKey) error {
			return nil
		},
	)

	var nodeID [33]byte
	nodeID[0] = 0x02

	payload := &hop.Payload{
		FwdInfo: hop.ForwardingInfo{
			NextHop: hop.NewNodeNextHop(nodeID),
		},
	}

	_, err := p.SubscribeUpdates(
		lnwire.NewShortChanIDFromInt(1),
		&chanstate.HTLC{RHash: lntypes.Hash{1}},
		payload, []byte{2},
	)
	require.NoError(t, err)

	packet := interceptedFwd.Packet()
	require.Equal(t, hop.Exit, packet.OutgoingChanID)
	require.Equal(t, fn.Some(nodeID), packet.OutgoingNodeID)
}

// TestWitnessBeaconSubscribePreimagesPassive verifies that passive preimage
// subscribers receive coalesced wake-up signals only for matching hashes
// without triggering or canceling the HTLC interceptor, do not block when a
// signal is already queued, and remove the subscriber idempotently on cancel.
func TestWitnessBeaconSubscribePreimagesPassive(t *testing.T) {
	t.Parallel()

	intercepted := false
	canceled := false
	p := newPreimageBeacon(
		&mockWitnessCache{},
		func(htlcswitch.InterceptedForward) error {
			intercepted = true
			return nil
		},
		func(models.CircuitKey) error {
			canceled = true
			return nil
		},
	)

	target := lntypes.Preimage{7, 8, 9}
	unrelated := lntypes.Preimage{1, 1, 1}

	notify, cancel := p.SubscribePreimages(target.Hash())
	require.False(t, intercepted)

	// Unrelated preimages must not wake the subscriber.
	require.NoError(t, p.AddPreimages(unrelated))
	select {
	case <-notify:
		require.FailNow(t, "unexpected signal for unrelated preimage")
	default:
	}

	// Multiple matching notifications while unread must coalesce into a
	// single buffered wake-up without blocking.
	require.NoError(t, p.AddPreimages(target))
	require.NoError(t, p.AddPreimages(target))
	require.NoError(t, p.AddPreimages(target))

	select {
	case <-notify:
	default:
		require.FailNow(t, "expected coalesced wake-up signal")
	}
	select {
	case <-notify:
		require.FailNow(t, "expected signals to coalesce to one")
	default:
	}

	cancel()
	cancel()
	require.False(t, canceled)

	p.RLock()
	require.Empty(t, p.signalSubscribers)
	p.RUnlock()
}

type mockWitnessCache struct {
	witnessCache
}

func (w *mockWitnessCache) AddSha256Witnesses(
	preimages ...lntypes.Preimage) error {

	return nil
}
