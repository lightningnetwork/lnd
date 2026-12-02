package lnd

import (
	"errors"
	"sync"

	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/contractcourt"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/htlcswitch"
	"github.com/lightningnetwork/lnd/htlcswitch/hop"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
)

// preimageSubscriber reprints an active subscription to be notified once the
// daemon discovers new preimages, either on chain or off-chain.
type preimageSubscriber struct {
	updateChan chan lntypes.Preimage

	quit chan struct{}
}

// preimageSignalSubscriber represents a passive subscription that receives
// coalesced wake-up signals when matching preimages are discovered.
type preimageSignalSubscriber struct {
	hashes fn.Set[lntypes.Hash]
	notify chan struct{}
}

type witnessCache interface {
	// LookupSha256Witness attempts to lookup the preimage for a sha256
	// hash. If the witness isn't found, ErrNoWitnesses will be returned.
	LookupSha256Witness(hash lntypes.Hash) (lntypes.Preimage, error)

	// AddSha256Witnesses adds a batch of new sha256 preimages into the
	// witness cache. This is an alias for AddWitnesses that uses
	// Sha256HashWitness as the preimages' witness type.
	AddSha256Witnesses(preimages ...lntypes.Preimage) error
}

// preimageBeacon is an implementation of the contractcourt.WitnessBeacon
// interface, and the lnwallet.PreimageCache interface. This implementation is
// concerned with a single witness type: sha256 hahsh preimages.
type preimageBeacon struct {
	sync.RWMutex

	wCache witnessCache

	clientCounter     uint64
	subscribers       map[uint64]*preimageSubscriber
	signalSubscribers map[uint64]*preimageSignalSubscriber

	interceptor func(htlcswitch.InterceptedForward) error

	cancelInterceptor func(models.CircuitKey) error
}

func newPreimageBeacon(wCache witnessCache,
	interceptor func(htlcswitch.InterceptedForward) error,
	cancelInterceptor func(models.CircuitKey) error) *preimageBeacon {

	return &preimageBeacon{
		wCache:            wCache,
		interceptor:       interceptor,
		cancelInterceptor: cancelInterceptor,
		subscribers:       make(map[uint64]*preimageSubscriber),
		signalSubscribers: make(map[uint64]*preimageSignalSubscriber),
	}
}

// SubscribeUpdates returns a channel that will be sent upon *each* time a new
// preimage is discovered.
func (p *preimageBeacon) SubscribeUpdates(
	chanID lnwire.ShortChannelID, htlc *chanstate.HTLC,
	payload *hop.Payload,
	nextHopOnionBlob []byte) (*contractcourt.WitnessSubscription, error) {

	p.Lock()
	clientID := p.clientCounter
	client := &preimageSubscriber{
		updateChan: make(chan lntypes.Preimage, 10),
		quit:       make(chan struct{}),
	}

	p.subscribers[clientID] = client

	p.clientCounter++
	p.Unlock()

	srvrLog.Debugf("Creating new witness beacon subscriber, id=%v",
		clientID)

	inKey := models.CircuitKey{
		ChanID: chanID,
		HtlcID: htlc.HtlcIndex,
	}

	sub := &contractcourt.WitnessSubscription{
		WitnessUpdates: client.updateChan,
		CancelSubscription: func() {
			p.Lock()

			delete(p.subscribers, clientID)

			close(client.quit)
			p.Unlock()

			err := p.cancelInterceptor(inKey)
			if err != nil {
				srvrLog.Errorf("Cannot remove on-chain "+
					"intercept %v: %v", inKey, err)
			}
		},
	}

	// Report the forwarding next hop to the interceptor. A channel-ID next
	// hop is reported directly; a node-ID next hop has no outgoing channel
	// of its own, so outgoingChanID is hop.Exit and the requested node ID
	// is exposed separately, exactly as the off-chain interceptor does.
	// This is the requested next hop, not the channel that non-strict
	// forwarding eventually selects, so we deliberately do not resolve it
	// against the circuit map. The RPC boundary maps a node-ID hop to the
	// NodeIDForwardSCID sentinel for the client.
	//
	// Notify the htlc interceptor. There may be a client connected
	// and willing to supply a preimage.
	packet := &htlcswitch.InterceptedPacket{
		Hash:            htlc.RHash,
		IncomingExpiry:  htlc.RefundTimeout,
		IncomingAmount:  htlc.Amt,
		IncomingCircuit: inKey,
		OutgoingChanID: payload.FwdInfo.NextHopChannel().UnwrapOr(
			hop.Exit,
		),
		OutgoingNodeID:       payload.FwdInfo.NextHopNode(),
		OutgoingExpiry:       payload.FwdInfo.OutgoingCLTV,
		OutgoingAmount:       payload.FwdInfo.AmountToForward,
		InOnionCustomRecords: payload.CustomRecords(),
		InWireCustomRecords:  htlc.CustomRecords,
		// Keep the on-chain intercept available to the
		// interceptor until the HTLC expires on chain.
		Deadline: fn.NewRight[
			htlcswitch.OffChainAutoFailHeight,
			htlcswitch.OnChainSettleDeadline,
		](htlcswitch.OnChainSettleDeadline(htlc.RefundTimeout)),
	}
	copy(packet.OnionBlob[:], nextHopOnionBlob)

	fwd := newInterceptedForward(packet, p)

	err := p.interceptor(fwd)
	if err != nil {
		sub.CancelSubscription()

		return nil, err
	}

	return sub, nil
}

// SubscribePreimages returns a passive, coalesced wake-up channel signaled
// whenever a preimage matching any of hashes is added to the beacon (or any
// preimage if hashes is empty), without notifying the HTLC interceptor.
func (p *preimageBeacon) SubscribePreimages(
	hashes ...lntypes.Hash) (<-chan struct{}, func()) {

	p.Lock()
	clientID := p.clientCounter
	sub := &preimageSignalSubscriber{
		hashes: fn.NewSet(hashes...),
		notify: make(chan struct{}, 1),
	}
	p.signalSubscribers[clientID] = sub
	p.clientCounter++
	p.Unlock()

	srvrLog.Debugf("Creating passive witness beacon subscriber, id=%v",
		clientID)

	var cancelOnce sync.Once
	cancel := func() {
		cancelOnce.Do(func() {
			p.Lock()
			delete(p.signalSubscribers, clientID)
			p.Unlock()
		})
	}

	return sub.notify, cancel
}

// LookupPreimage attempts to lookup a preimage in the global cache.  True is
// returned for the second argument if the preimage is found.
func (p *preimageBeacon) LookupPreimage(
	payHash lntypes.Hash) (lntypes.Preimage, bool) {

	p.RLock()
	defer p.RUnlock()

	// Otherwise, we'll perform a final check using the witness cache.
	preimage, err := p.wCache.LookupSha256Witness(payHash)
	if errors.Is(err, channeldb.ErrNoWitnesses) {
		ltndLog.Debugf("No witness for payment %v", payHash)
		return lntypes.Preimage{}, false
	}

	if err != nil {
		ltndLog.Errorf("Unable to lookup witness: %v", err)
		return lntypes.Preimage{}, false
	}

	return preimage, true
}

// AddPreimages adds a batch of newly discovered preimages to the global cache,
// and also signals any subscribers of the newly discovered witness.
func (p *preimageBeacon) AddPreimages(preimages ...lntypes.Preimage) error {
	// Exit early if no preimages are presented.
	if len(preimages) == 0 {
		return nil
	}

	// Copy the preimages to ensure the backing area can't be modified by
	// the caller when delivering notifications.
	preimageCopies := make([]lntypes.Preimage, 0, len(preimages))
	for _, preimage := range preimages {
		srvrLog.Infof("Adding preimage=%v to witness cache for %v",
			preimage, preimage.Hash())

		preimageCopies = append(preimageCopies, preimage)
	}

	// First, we'll add the witness to the decaying witness cache.
	err := p.wCache.AddSha256Witnesses(preimages...)
	if err != nil {
		return err
	}

	p.Lock()
	defer p.Unlock()

	// With the preimage added to our state, we'll now send a new
	// notification to all subscribers.
	for _, client := range p.subscribers {
		go func(c *preimageSubscriber) {
			for _, preimage := range preimageCopies {
				select {
				case c.updateChan <- preimage:
				case <-c.quit:
					return
				}
			}
		}(client)
	}

	// Signal passive subscribers with a non-blocking coalesced wake-up so
	// slow subscribers never accumulate blocked delivery goroutines.
	for _, sub := range p.signalSubscribers {
		if sub.hashes.IsEmpty() {
			select {
			case sub.notify <- struct{}{}:
			default:
			}

			continue
		}

		for _, preimage := range preimageCopies {
			if sub.hashes.Contains(preimage.Hash()) {
				select {
				case sub.notify <- struct{}{}:
				default:
				}

				break
			}
		}
	}

	srvrLog.Debugf("Added %d preimage(s) to witness cache",
		len(preimageCopies))

	return nil
}

var (
	_ contractcourt.WitnessBeacon  = (*preimageBeacon)(nil)
	_ contractcourt.PreimageStream = (*preimageBeacon)(nil)
)
