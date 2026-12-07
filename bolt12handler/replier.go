package bolt12handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/tlv"
)

// OnionMessageSender sends an onion message to a peer.
type OnionMessageSender interface {
	// SendOnionMessage sends the onion to the peer with the path key that
	// the peer needs to decrypt its layer.
	SendOnionMessage(ctx context.Context, peerPub [33]byte,
		pathKey *btcec.PublicKey, onion []byte) error
}

// OnionReplier sends an onion message containing an invoice or an
// invoice_error back to the payer via the provided reply path.
type OnionReplier interface {
	// SendInvoiceReply sends the encoded invoice bytes as a type-66 TLV
	// payload via the reply path.
	SendInvoiceReply(ctx context.Context, invoiceBytes []byte,
		replyPath *sphinx.BlindedPath) error

	// SendInvoiceError sends the encoded invoice_error bytes as a type-68
	// TLV payload via the reply path.
	SendInvoiceError(ctx context.Context, errBytes []byte,
		replyPath *sphinx.BlindedPath) error
}

// A compile-time check that ServerOnionReplier implements OnionReplier.
var _ OnionReplier = (*ServerOnionReplier)(nil)

// RouteToIntroNode finds a route of onion message hops from this node to the
// reply path's introduction node. The route excludes this node and ends at the
// introduction node. The search ends when the context ends.
type RouteToIntroNode func(ctx context.Context,
	introNode route.Vertex) ([]route.Vertex, error)

// ServerOnionReplier implements OnionReplier by constructing an onion message
// from the reply path and sending it via the daemon's SendOnionMessage method.
type ServerOnionReplier struct {
	sender    OnionMessageSender
	findRoute RouteToIntroNode
}

// NewServerOnionReplier creates a new OnionReplier backed by the daemon's onion
// message sender. With a nil findRoute, the replier sends only to a reply path
// whose introduction node is a peer.
func NewServerOnionReplier(sender OnionMessageSender,
	findRoute RouteToIntroNode) *ServerOnionReplier {

	return &ServerOnionReplier{
		sender:    sender,
		findRoute: findRoute,
	}
}

// SendInvoiceReply sends the encoded invoice bytes as a type-66 TLV payload via
// the reply path.
//
// NOTE: This is part of the OnionReplier interface.
func (r *ServerOnionReplier) SendInvoiceReply(ctx context.Context,
	invoiceBytes []byte, replyPath *sphinx.BlindedPath) error {

	return r.sendReply(
		ctx, lnwire.InvoiceNamespaceType, invoiceBytes, replyPath,
	)
}

// SendInvoiceError sends the encoded invoice_error bytes as a type-68 TLV
// payload via the reply path.
//
// NOTE: This is part of the OnionReplier interface.
func (r *ServerOnionReplier) SendInvoiceError(ctx context.Context,
	errBytes []byte, replyPath *sphinx.BlindedPath) error {

	return r.sendReply(
		ctx, lnwire.InvoiceErrorNamespaceType, errBytes, replyPath,
	)
}

func (r *ServerOnionReplier) sendReply(ctx context.Context, tlvType tlv.Type,
	payload []byte, replyPath *sphinx.BlindedPath) error {

	if replyPath == nil {
		return fmt.Errorf("no reply path provided")
	}

	if len(replyPath.BlindedHops) == 0 {
		return fmt.Errorf("reply path has no hops")
	}

	if replyPath.IntroductionPoint == nil {
		return fmt.Errorf("reply path has no introduction node key")
	}

	finalHopTLVs := []*lnwire.FinalHopTLV{
		{
			TLVType: tlvType,
			Value:   payload,
		},
	}

	if r.findRoute == nil {
		return r.sendDirect(ctx, replyPath, finalHopTLVs)
	}

	// The introduction node is chosen by the payer and need not be a peer.
	// Without a route, the introduction node can still be a peer that is
	// absent from the graph, so try to send directly.
	introNode := route.NewVertex(replyPath.IntroductionPoint)
	routeHops, err := r.findRoute(ctx, introNode)
	if err != nil {
		log.Debugf("No route to reply path introduction node %v, "+
			"sending directly: %v", introNode, err)

		return r.sendDirect(ctx, replyPath, finalHopTLVs)
	}

	pathInfo, err := BuildForwardPathToBlinded(routeHops, replyPath)
	if err != nil {
		return fmt.Errorf("build path to introduction node: %w", err)
	}

	return r.sendDirect(ctx, pathInfo.Path, finalHopTLVs)
}

// sendDirect sends the reply onion to the path's introduction node, which
// must be a peer. The onion uses the small packet when the payloads fit.
func (r *ServerOnionReplier) sendDirect(ctx context.Context,
	replyPath *sphinx.BlindedPath,
	finalHopTLVs []*lnwire.FinalHopTLV) error {

	sphinxPath, err := route.OnionMessageBlindedPathToSphinxPath(
		replyPath, nil, finalHopTLVs,
	)
	if err != nil {
		return fmt.Errorf("build sphinx path: %w", err)
	}

	sessionKey, err := btcec.NewPrivateKey()
	if err != nil {
		return fmt.Errorf("generate session key: %w", err)
	}

	// BOLT 4 allows both packet sizes. A peer limits onion messages by
	// bytes, so the small packet lets more replies through.
	payloadSize := sphinx.MaxOnionMessagePayloadSize
	if sphinxPath.TotalPayloadSize() <= sphinx.MaxRoutingPayloadSize {
		payloadSize = sphinx.MaxRoutingPayloadSize
	}

	onionPkt, err := sphinx.NewOnionPacket(
		sphinxPath, sessionKey, nil,
		sphinx.DeterministicPacketFiller,
		sphinx.WithMaxPayloadSize(payloadSize),
	)
	if err != nil {
		return fmt.Errorf("build onion packet: %w", err)
	}

	var buf bytes.Buffer
	if err := onionPkt.Encode(&buf); err != nil {
		return fmt.Errorf("encode onion packet: %w", err)
	}

	var peerPub [33]byte
	copy(peerPub[:], replyPath.IntroductionPoint.SerializeCompressed())

	return r.sender.SendOnionMessage(
		ctx, peerPub, replyPath.BlindingPoint, buf.Bytes(),
	)
}

// errRouteEndsElsewhere is returned when a route does not end at the
// introduction node of the blinded path that it joins.
var errRouteEndsElsewhere = errors.New("route does not end at the " +
	"introduction node")

// BuildForwardPathToBlinded joins a route of cleartext hops to a blinded path.
// The route must end at the blinded path's introduction node. The last
// cleartext hop before it carries the blinded path's path key as its next
// path key override. A route of at most one hop returns the blinded path
// unchanged, with a nil SessionKey. For a longer route, SessionKey is the key
// of the cleartext hops only, not of the blinded path.
func BuildForwardPathToBlinded(routeHops []route.Vertex,
	blindedPath *sphinx.BlindedPath) (*sphinx.BlindedPathInfo, error) {

	if len(routeHops) > 0 {
		intro := route.NewVertex(blindedPath.IntroductionPoint)
		if routeHops[len(routeHops)-1] != intro {
			return nil, fmt.Errorf("%w %v", errRouteEndsElsewhere,
				intro)
		}
	}

	if len(routeHops) <= 1 {
		return &sphinx.BlindedPathInfo{
			Path: blindedPath,
		}, nil
	}

	sessionKey, err := btcec.NewPrivateKey()
	if err != nil {
		return nil, fmt.Errorf("generate session key: %w", err)
	}

	numCleartext := len(routeHops) - 1
	cleartextHops := make([]*sphinx.HopInfo, numCleartext)

	for i := range numCleartext {
		hopPub, err := btcec.ParsePubKey(routeHops[i][:])
		if err != nil {
			return nil, fmt.Errorf("parse hop %d: %w", i, err)
		}

		// Each cleartext hop points to the next hop. The last one
		// points to the introduction node and carries the path key
		// override, so the introduction node can read its blinded
		// data.
		nextPub := blindedPath.IntroductionPoint
		var nextPathKey *btcec.PublicKey
		if i == numCleartext-1 {
			nextPathKey = blindedPath.BlindingPoint
		} else {
			nextPub, err = btcec.ParsePubKey(routeHops[i+1][:])
			if err != nil {
				return nil, fmt.Errorf("parse hop %d: %w",
					i+1, err)
			}
		}

		data := record.NewNonFinalBlindedRouteDataOnionMessage(
			fn.NewLeft[*btcec.PublicKey, lnwire.ShortChannelID](
				nextPub,
			),
			nextPathKey, nil,
		)

		plainText, err := record.EncodeBlindedRouteData(data)
		if err != nil {
			return nil, fmt.Errorf("encode hop %d: %w", i, err)
		}

		cleartextHops[i] = &sphinx.HopInfo{
			NodePub:   hopPub,
			PlainText: plainText,
		}
	}

	cleartextPath, err := sphinx.BuildBlindedPath(
		sessionKey, cleartextHops,
	)
	if err != nil {
		return nil, fmt.Errorf("build cleartext path: %w", err)
	}

	combined := &sphinx.BlindedPath{
		IntroductionPoint: cleartextPath.Path.IntroductionPoint,
		BlindingPoint:     cleartextPath.Path.BlindingPoint,
		BlindedHops: append(
			cleartextPath.Path.BlindedHops,
			blindedPath.BlindedHops...,
		),
	}

	return &sphinx.BlindedPathInfo{
		Path:       combined,
		SessionKey: cleartextPath.SessionKey,
	}, nil
}
