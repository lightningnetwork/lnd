package bolt12handler

import (
	"context"
	"errors"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/onionmessage"
	"github.com/lightningnetwork/lnd/subscribe"
	"golang.org/x/time/rate"
)

// maxInflightRequests is the number of invoice requests that the node
// handles at the same time. A reply can wait for a slow peer, so the limit
// keeps one peer from stalling the other requests.
const maxInflightRequests = 8

const (
	// requestRate is the number of invoice requests per second that the
	// node answers. Each answer costs a signature, and any peer can send
	// a request. A payer needs one invoice per payment.
	requestRate = 10

	// requestBurst is the number of invoice requests that the node answers
	// at once before requestRate applies.
	requestBurst = 20

	// peerRequestRate is the number of invoice requests per second that
	// the node answers from one incoming peer. It is below requestRate,
	// so that one peer cannot take the whole node-wide budget from the
	// payers that reach this node through other peers.
	peerRequestRate = requestRate / 2

	// peerRequestBurst is the number of invoice requests from one incoming
	// peer that the node answers at once before peerRequestRate applies.
	peerRequestBurst = requestBurst / 2

	// maxPeerLimiters is the number of per-peer limiters above which the
	// dispatch removes the limiters of the peers that are idle.
	maxPeerLimiters = 1024
)

// OnionMessageSubscriber gives a stream of incoming onion message updates.
type OnionMessageSubscriber interface {
	// SubscribeOnionMessages returns a client that receives an
	// OnionMessageUpdate for each incoming onion message.
	SubscribeOnionMessages() (*subscribe.Client, error)
}

// errHandlerStopped is returned by Start after Stop.
var errHandlerStopped = errors.New("handler is stopped")

// HopPeeler removes the hops of this node at the start of a reply
// path, so that the reply goes to a peer.
type HopPeeler interface {
	// PeelOwnHops returns path without the hops of this node at its
	// start, or path as it is when another node is its introduction node.
	PeelOwnHops(ctx context.Context,
		path *sphinx.BlindedPath) (*sphinx.BlindedPath, error)
}

// Start subscribes to onion messages and answers the invoice requests in
// them until Stop or until ctx ends. The subscriber must already run. The
// resolver finds the introduction node of a reply path in the sciddir form,
// and the peeler removes the hops of this node at its start. Start after
// Stop returns an error.
func (h *Handler) Start(ctx context.Context,
	subscriber OnionMessageSubscriber, resolver IntroNodeResolver,
	peeler HopPeeler) error {

	select {
	case <-h.gm.Done():
		return errHandlerStopped

	default:
	}

	if !h.started.CompareAndSwap(false, true) {
		return nil
	}

	client, err := subscriber.SubscribeOnionMessages()
	if err != nil {
		return fmt.Errorf("subscribe to onion messages: %w", err)
	}
	h.introResolver = resolver
	h.hopPeeler = peeler

	started := h.gm.Go(ctx, func(ctx context.Context) {
		h.dispatch(ctx, client)
	})
	if !started {
		client.Cancel()

		// Go also refuses a goroutine when ctx has already ended.
		if err := ctx.Err(); err != nil {
			return err
		}

		return errHandlerStopped
	}

	return nil
}

// Stop cancels the running requests and waits until they return.
func (h *Handler) Stop() {
	h.gm.Stop()
}

// dispatch answers each invoice request from client until Stop, the end of
// ctx, or the end of the subscription. It drops a request above the request
// rate of its incoming peer or of the node, or when maxInflight requests
// already run, so that the subscriber queue does not grow. The context of a
// running request ends when the dispatch ends.
func (h *Handler) dispatch(ctx context.Context, client *subscribe.Client) {
	defer client.Cancel()

	slots := make(chan struct{}, h.maxInflight)

	for {
		select {
		case update, ok := <-client.Updates():
			if !ok {
				return
			}

			req, ok := invoiceRequest(update)
			if !ok {
				continue
			}

			// The peer limit goes first, so that the requests
			// that a flooding peer sends above its share do not
			// use up the node-wide budget.
			if !h.allowPeer(req.peer) {
				log.Debugf("Dropping invoice request: peer " +
					"rate limit reached")
				h.warnDrop()

				continue
			}

			if !h.requestLimiter.Allow() {
				log.Debugf("Dropping invoice request: rate " +
					"limit reached")
				h.warnDrop()

				continue
			}

			if !acquireSlot(slots) {
				log.Debugf("Dropping invoice request: too " +
					"many requests in flight")
				h.warnDrop()

				continue
			}

			started := h.gm.Go(ctx, func(ctx context.Context) {
				defer func() { <-slots }()

				h.answerInvoiceRequest(
					ctx, req,
				)
			})
			if !started {
				<-slots

				return
			}

		// The subscribe server ends a subscription with Quit, and it
		// does not close the updates.
		case <-client.Quit():
			return

		case <-ctx.Done():
			return
		}
	}
}

// incomingRequest is an invoice request that arrived in an onion message.
type incomingRequest struct {
	// peer is the peer that sent the onion message to this node.
	peer [33]byte

	// invreq is the encoded invoice request.
	invreq []byte

	// replyPath is the path for the reply.
	replyPath *lnwire.BlindedPath

	// pathKey is the route-blinding key the message arrived under. An
	// invoice for an offer published as offer_paths is signed under the
	// blinded identity that this key gives.
	pathKey *btcec.PublicKey

	// pathID is the path_id of the final hop, if the message arrived on a
	// blinded path that has one.
	pathID []byte
}

// invoiceRequest returns the invoice request and the reply path of an onion
// message update. It returns false when this node must not answer the
// update, for example when the node only forwards the message.
func invoiceRequest(update any) (*incomingRequest, bool) {
	msg, ok := update.(*onionmessage.OnionMessageUpdate)
	if !ok || !msg.Delivered {
		return nil, false
	}

	invreq, ok := msg.CustomRecords[uint64(
		lnwire.InvoiceRequestNamespaceType,
	)]
	if !ok {
		return nil, false
	}

	// The handler answers only through the reply path. A request without
	// one is the sender's choice and not a fault of this node, so it gets
	// no warning.
	if msg.ReplyPath == nil {
		log.Debugf("Skipping invoice request without a reply path")

		return nil, false
	}

	pathKey, err := btcec.ParsePubKey(msg.PathKey[:])
	if err != nil {
		log.Debugf("Skipping invoice request with an invalid path "+
			"key: %v", err)

		return nil, false
	}

	return &incomingRequest{
		peer:      msg.Peer,
		invreq:    invreq,
		replyPath: msg.ReplyPath,
		pathKey:   pathKey,
		pathID:    msg.PathID,
	}, true
}

// allowPeer reports whether the request limit of the incoming peer allows one
// more invoice request. Only the dispatch calls it, so the limiters need no
// lock.
func (h *Handler) allowPeer(peer [33]byte) bool {
	limiter, ok := h.peerLimiters[peer]
	if !ok {
		if len(h.peerLimiters) >= maxPeerLimiters {
			h.prunePeerLimiters()
		}

		limiter = rate.NewLimiter(h.peerRate, h.peerBurst)
		h.peerLimiters[peer] = limiter
	}

	return limiter.Allow()
}

// prunePeerLimiters removes the limiters whose bucket is full again. A new
// limiter for such a peer starts with the same full bucket, so the removal
// does not give the peer more requests.
func (h *Handler) prunePeerLimiters() {
	for peer, limiter := range h.peerLimiters {
		if limiter.Tokens() >= float64(limiter.Burst()) {
			delete(h.peerLimiters, peer)
		}
	}
}

// acquireSlot takes a slot from slots without blocking. It returns false
// when every slot is taken.
func acquireSlot(slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true

	default:
		return false
	}
}

// answerInvoiceRequest answers one invoice request over its reply path.
func (h *Handler) answerInvoiceRequest(ctx context.Context,
	req *incomingRequest) {

	// A payer can name the introduction node by a channel to keep the
	// reply path short.
	replyPath, err := resolveIntroNode(ctx, req.replyPath, h.introResolver)
	if err != nil {
		log.Debugf("Failed to resolve reply path: %v", err)

		return
	}

	sphinxReplyPath, err := replyPath.ToSphinx()
	if err != nil {
		log.Debugf("Failed to convert reply path: %v", err)

		return
	}

	// A payer whose only peer is this node names this node as the
	// introduction node, to hide its own node id.
	sphinxReplyPath, err = h.hopPeeler.PeelOwnHops(
		ctx, sphinxReplyPath,
	)
	if err != nil {
		log.Debugf("Failed to peel own hops off reply path: %v", err)

		return
	}

	err = h.HandleInvoiceRequest(
		ctx, req.invreq, sphinxReplyPath, req.pathKey, req.pathID,
	)
	if err != nil {
		log.Debugf("Failed to handle invoice request: %v", err)
	}
}

// warnDrop logs at most one warning per minute about dropped invoice requests.
// A payer whose request is dropped gets no invoice.
func (h *Handler) warnDrop() {
	h.dropWarning.Do(func() {
		log.Warnf("Dropping invoice requests above the peer or " +
			"node-wide limit, so some payers get no invoice")
	})
}
