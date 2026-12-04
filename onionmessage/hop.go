package onionmessage

import (
	"bytes"
	"context"

	"github.com/btcsuite/btcd/btcec/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/tlv"
)

// forwardAction contains the information needed to forward an onion message to
// the next node as well as update any subscribers with the payload we received.
type forwardAction struct {
	// nextNodeID is the public key of the peer to forward the message to
	nextNodeID *btcec.PublicKey

	// nextPathKey is the path key for the next hop, used for route
	// blinding.
	nextPathKey *btcec.PublicKey

	// nextPacket is the serialized onion packet to send to the next hop.
	nextPacket []byte

	// payload contains the decoded payload for this hop, which may include
	// custom records and routing information.
	payload *lnwire.OnionMessagePayload
}

// deliverAction contains the information needed to deliver the payload to any
// subscribers.
type deliverAction struct {
	// payload contains the decoded payload for this hop, which may include
	// custom records and routing information.
	payload *lnwire.OnionMessagePayload

	// pathID is the path_id in the recipient data of this hop. The creator
	// of the blinded path sets it, so it is set only when the message
	// arrived on a path that has one.
	pathID []byte
}

type routingAction = fn.Either[forwardAction, deliverAction]

// NodeIDResolver defines an interface to resolve a node public key from a short
// channel ID.
type NodeIDResolver interface {
	RemotePubFromSCID(ctx context.Context,
		scid lnwire.ShortChannelID) (*btcec.PublicKey, error)
}

// processOnionMessage decodes and processes an onion message packet and its
// contents. It assumes route blinding is used, so it also decrypts encrypted
// recipient data, and derives the next path key. It returns a fn.Result type
// containing a routingAction, which contains all the information required to
// execute the next step in the routing process.
func processOnionMessage(ctx context.Context, router OnionRouter,
	resolver NodeIDResolver,
	msg *lnwire.OnionMessage) fn.Result[routingAction] {

	var onionPkt sphinx.OnionPacket
	err := onionPkt.Decode(bytes.NewReader(msg.OnionBlob))
	if err != nil {
		return fn.Err[routingAction](err)
	}

	// TODO(gijs): We should not use the magic value 10 here. It's the
	// incomingCltv value and only has use for the replay protection that we
	// don't need anyway.
	processedPkt, err := router.ProcessOnionPacket(
		&onionPkt, nil, 10, sphinx.WithBlindingPoint(msg.PathKey),
	)
	if err != nil {
		return fn.Err[routingAction](err)
	}

	payload := lnwire.NewOnionMessagePayload()
	parsedTypes, err := payload.Decode(
		bytes.NewReader(processedPkt.Payload.Payload),
	)
	if err != nil {
		return fn.Err[routingAction](err)
	}

	// Intermediate hops may carry only encrypted recipient data. Check the
	// parsed types so unknown odd and empty records are included.
	if isForwarding(processedPkt) {
		if len(parsedTypes) != 1 {
			return fn.Err[routingAction](ErrInvalidForwardPayload)
		}
		if _, ok := parsedTypes[4]; !ok {
			return fn.Err[routingAction](ErrMissingEncryptedData)
		}
	}

	// Create a shallow copy of the payload but deep copy the EncryptedData
	// field, as the decryption below will overwrite the EncryptedData field
	// in-place.
	originalPayload := *payload
	originalPayload.EncryptedData = bytes.Clone(payload.EncryptedData)

	decrypted, err := router.DecryptBlindedHopData(
		msg.PathKey, payload.EncryptedData,
	)
	if err != nil {
		return fn.Err[routingAction](err)
	}

	routeData, err := record.DecodeBlindedRouteData(
		bytes.NewReader(decrypted),
	)
	if err != nil {
		return fn.Err[routingAction](err)
	}

	if isForwarding(processedPkt) && routeData.PathID.IsSome() {
		return fn.Err[routingAction](ErrForwardPathID)
	}

	nextPathKey := deriveNextPathKey(router, msg.PathKey,
		routeData.NextBlindingOverride)

	action, err := createRoutingAction(
		ctx, resolver, processedPkt, &originalPayload, routeData,
		nextPathKey,
	)
	if err != nil {
		return fn.Err[routingAction](err)
	}

	return fn.Ok(action)
}

// createRoutingAction creates the routing action based on whether we are
// forwarding or the receiver of the onion message.
func createRoutingAction(ctx context.Context, resolver NodeIDResolver,
	packet *sphinx.ProcessedPacket, payload *lnwire.OnionMessagePayload,
	routeData *record.BlindedRouteData,
	nextPathKey *btcec.PublicKey) (routingAction, error) {

	if isForwarding(packet) {
		nextNodeID, err := nextNodeID(ctx, resolver, routeData)
		if err != nil {
			return routingAction{}, err
		}

		buf := new(bytes.Buffer)
		err = packet.NextPacket.Encode(buf)
		if err != nil {
			return routingAction{}, err
		}
		nextPacket := buf.Bytes()

		return fn.NewLeft[forwardAction, deliverAction](forwardAction{
			nextNodeID:  nextNodeID,
			nextPathKey: nextPathKey,
			nextPacket:  nextPacket,
			payload:     payload,
		}), nil
	}

	// The final hop of a blinded payment path carries payment data. A
	// message that ends there tries to link that payment path to the
	// messages that this node answers, for example an offer without
	// offer_paths, so the node drops it.
	if isPaymentPathData(routeData) {
		return routingAction{}, ErrPaymentPathMessage
	}

	var pathID []byte
	routeData.PathID.WhenSome(func(r tlv.RecordT[tlv.TlvType6, []byte]) {
		pathID = r.Val
	})

	return fn.NewRight[forwardAction](deliverAction{
		payload: payload,
		pathID:  pathID,
	}), nil
}

// nextNodeID returns the key of the next node that the route data names, by
// its node id or by a channel to it.
func nextNodeID(ctx context.Context, resolver NodeIDResolver,
	routeData *record.BlindedRouteData) (*btcec.PublicKey, error) {

	if routeData.NextNodeID.IsSome() {
		n, err := routeData.NextNodeID.UnwrapOrErr(ErrNextNodeIdEmpty)
		if err != nil {
			return nil, err
		}

		return n.Val, nil
	}

	scid, err := routeData.ShortChannelID.UnwrapOrErr(ErrSCIDEmpty)
	if err != nil {
		return nil, err
	}

	return resolver.RemotePubFromSCID(ctx, scid.Val)
}

// deriveNextPathKey derives the next path key using the router and current
// path key. If an override is provided, it is used instead.
func deriveNextPathKey(router OnionRouter, currentPathKey *btcec.PublicKey,
	override tlv.OptionalRecordT[tlv.TlvType8,
		*btcec.PublicKey]) *btcec.PublicKey {

	// If an override is provided, use it.
	return override.UnwrapOrFunc(func() tlv.RecordT[tlv.TlvType8,
		*btcec.PublicKey] {

		// Otherwise, derive the next path key using the router.
		nextKey, err := router.NextEphemeral(currentPathKey)
		if err != nil {
			// If the derivation fails, log and return a zero key.
			log.Warnf("Failed to derive next path key: %v", err)

			return override.Zero()
		}

		return tlv.NewPrimitiveRecord[tlv.TlvType8](nextKey)
	}).Val
}

// isForwarding checks if the packet is to be forwarded or delivered.
func isForwarding(packet *sphinx.ProcessedPacket) bool {
	return packet.Action != sphinx.ExitNode
}

// isPaymentPathData reports whether route data of a final hop belongs to a
// blinded payment path: it carries payment_relay, payment_constraints or an
// invoice envelope.
func isPaymentPathData(routeData *record.BlindedRouteData) bool {
	return routeData.RelayInfo.IsSome() ||
		routeData.Constraints.IsSome() ||
		routeData.InvoiceEnvelope.IsSome()
}
