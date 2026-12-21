// Package bolt12handler implements the BOLT 12 receiver side: handling incoming
// invoice requests, generating signed invoices, and replying via onion
// messages.
package bolt12handler

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/offers"
	"github.com/lightningnetwork/lnd/routing"
	"github.com/lightningnetwork/lnd/tlv"
	"golang.org/x/time/rate"
)

const (
	// bestHeightWait is the longest time that an invoice request waits for
	// the best block height. The height is unknown for a moment after
	// startup, until the first block notification arrives.
	bestHeightWait = 30 * time.Second

	// bestHeightPoll is the interval at which a waiting invoice request
	// asks for the best block height again.
	bestHeightPoll = 100 * time.Millisecond
)

// Handler processes incoming BOLT 12 invoice requests and generates signed
// invoices in response.
type Handler struct {
	offerStore         offers.Store
	replier            OnionReplier
	signer             Signer
	pathIDKeys         PathIDKeyRing
	paymentPathBuilder PaymentPathBuilder
	clock              clock.Clock
	bestHeight         BestHeightFunc

	// heightWait and heightPoll are the longest wait for the best block
	// height and the interval of its polls, see waitBestHeight.
	heightWait time.Duration
	heightPoll time.Duration

	// activeChain is the genesis hash of the chain this handler serves.
	// It gates the spec invreq_chain reader rule.
	activeChain [32]byte

	// finalCLTVDelta is the final CLTV delta that this node requires for a
	// BOLT 12 invoice payment.
	finalCLTVDelta uint16

	// maxInflight is the number of invoice requests that the handler
	// answers at the same time.
	maxInflight int

	// requestLimiter limits the rate of the answered invoice requests.
	requestLimiter *rate.Limiter

	// dropWarning limits the warnings about dropped invoice requests, so
	// that a flood of requests does not flood the log.
	dropWarning rate.Sometimes

	// introResolver resolves a sciddir introduction node of a reply path.
	// Start sets it before the dispatch starts.
	introResolver IntroNodeResolver

	// hopPeeler removes the hops of this node at the start of a reply
	// path. Start sets it before the dispatch starts.
	hopPeeler HopPeeler

	started atomic.Bool

	// gm runs the dispatch and the invoice requests. Its Stop cancels them
	// and waits for them.
	gm *fn.GoroutineManager
}

// NewHandler creates a new BOLT 12 invoice request handler. It returns an error
// when the offer store, the replier, the signer, the clock or the best height
// source is nil. It also
// returns an error when the path id key ring is the zero ring. The path
// builder can be nil. The handler then uses a single-hop blinded path. The
// final CLTV delta must be at least routing.MinCLTVDelta. It must also leave
// room for routing.BlockPadding in a uint16.
func NewHandler(offerStore offers.Store, replier OnionReplier,
	signer Signer, pathIDKeys PathIDKeyRing,
	paymentPathBuilder PaymentPathBuilder, clk clock.Clock,
	bestHeight BestHeightFunc, activeChain [32]byte,
	finalCLTVDelta uint16) (*Handler, error) {

	switch {
	case offerStore == nil:
		return nil, errors.New("handler has no offer store")

	case replier == nil:
		return nil, errors.New("handler has no replier")

	case signer == nil:
		return nil, errors.New("handler has no signer")

	case pathIDKeys.IsZero():
		return nil, errors.New("handler has no path id key")

	case clk == nil:
		return nil, errors.New("handler has no clock")

	case bestHeight == nil:
		return nil, errors.New("handler has no best height source")
	}

	// The payment paths add routing.BlockPadding to the delta in a
	// uint16, so a larger delta overflows there.
	maxDelta := uint16(math.MaxUint16) - routing.BlockPadding
	if finalCLTVDelta < routing.MinCLTVDelta || finalCLTVDelta > maxDelta {
		return nil, fmt.Errorf("final CLTV delta %d is outside the "+
			"range [%d, %d]", finalCLTVDelta, routing.MinCLTVDelta,
			maxDelta)
	}

	return &Handler{
		offerStore:         offerStore,
		replier:            replier,
		signer:             signer,
		pathIDKeys:         pathIDKeys,
		paymentPathBuilder: paymentPathBuilder,
		clock:              clk,
		bestHeight:         bestHeight,
		heightWait:         bestHeightWait,
		heightPoll:         bestHeightPoll,
		activeChain:        activeChain,
		finalCLTVDelta:     finalCLTVDelta,
		maxInflight:        maxInflightRequests,
		requestLimiter:     rate.NewLimiter(requestRate, requestBurst),
		dropWarning:        rate.Sometimes{Interval: time.Minute},
		gm:                 fn.NewGoroutineManager(),
	}, nil
}

// errNoReplyPath is returned for an invoice request that arrived without a
// reply path, because the invoice then has no way back to the payer.
var errNoReplyPath = errors.New("invoice request has no reply path")

// textInternalError is the invoice_error text for a failure that is not the
// payer's fault, so its detail stays on this node.
const textInternalError = "internal error"

// silentErrors are the failures that get no invoice_error. BOLT 12 says to
// ignore a request on the wrong path. An unknown offer gets no reply either,
// else the silence for a wrong path links a blinded offer to this node.
var silentErrors = []error{
	offers.ErrOfferNotFound,
	ErrWrongArrivalPath,
	ErrArrivedOnBlindedPath,
}

// offerStateErrors are the rejections that depend on the offer. The payer gets
// the text of the sentinel, so a later wrap with node detail does not reach the
// payer.
var offerStateErrors = []error{
	ErrOfferDisabled,
	bolt12.ErrOfferExpired,
	errCurrencyConversion,
}

// generateRejectErrors are the rejections of GenerateInvoice that the payer
// causes or may learn about.
var generateRejectErrors = []error{
	errNoBlindedOfferPath,
	errAmountOverflow,
}

// rejectSentinel turns err into a rejection with the text of the first
// sentinel that it matches, and returns any other err unchanged.
func rejectSentinel(err error, sentinels []error) error {
	for _, sentinel := range sentinels {
		if errors.Is(err, sentinel) {
			return reject(sentinel.Error(), err)
		}
	}

	return err
}

// rejectError marks an error that rejects an invoice request with a text that
// the payer may see in the invoice_error.
type rejectError struct {
	text string
	err  error
}

// Error returns the text of the cause, so the log keeps the detail.
func (e *rejectError) Error() string {
	return e.err.Error()
}

// Unwrap returns the cause.
func (e *rejectError) Unwrap() error {
	return e.err
}

// reject marks err as a rejection that sends text in the invoice_error.
func reject(text string, err error) error {
	return &rejectError{text: text, err: err}
}

// HandleInvoiceRequest is the top-level entry point called when an onion
// message with TLV type 64 (invoice request) arrives. It answers a request
// that decodes but fails a later step with an invoice_error. A request that
// does not decode, that has no reply path, that is for an unknown offer, or
// that arrived on a wrong path gets no answer.
//
// pathKey is the route-blinding ephemeral key the request arrived under, or
// nil when it reached us unblinded. The invoice for an offer that published
// offer_paths is signed under the blinded identity that this key gives, which
// is the identity the payer expects. pathID is the path_id of the final hop, if
// the request arrived on a path that has one.
func (h *Handler) HandleInvoiceRequest(ctx context.Context, invreqBytes []byte,
	replyPath *sphinx.BlindedPath, pathKey *btcec.PublicKey,
	pathID []byte) error {

	// Check the reply path first, so that a request without one costs no
	// decode and no signature.
	if replyPath == nil {
		return errNoReplyPath
	}

	ir, err := bolt12.DecodeInvoiceRequest(invreqBytes)
	if err != nil {
		return fmt.Errorf("decode invoice request: %w", err)
	}

	result, invoiceBytes, offer, err := h.issueInvoice(
		ctx, ir, pathKey, pathID,
	)
	switch {
	case isSilent(err):
		log.Debugf("Ignoring invoice request: %v", err)

		return err

	case err != nil:
		h.sendInvoiceError(ctx, err, replyPath)

		return err
	}

	// Send the invoice before the log line, so that it does not announce
	// an invoice that never left this node.
	err = h.replier.SendInvoiceReply(ctx, invoiceBytes, replyPath)
	if err != nil {
		return fmt.Errorf("send reply: %w", err)
	}

	log.Debugf("Issued BOLT 12 invoice for offer %d: payment_hash=%v, "+
		"amount=%v", offer.ID, result.PaymentHash,
		lnwire.MilliSatoshi(getInvoiceAmount(result.Invoice)))

	// The handler writes no invoice row. The invoice registry rebuilds the
	// invoice from the invoice envelope of each HTLC, and writes it with
	// its Open event when the HTLC set completes.
	//
	// TODO: send the lni1 invoice to the clients that opt in to a new
	// issued state on SubscribeInvoices.

	return nil
}

// issueInvoice validates the decoded invoice request and generates its invoice.
// A rejection that the payer may learn about is a rejectError.
func (h *Handler) issueInvoice(ctx context.Context, ir *bolt12.InvoiceRequest,
	pathKey *btcec.PublicKey, pathID []byte) (*InvoiceResult, []byte,
	*offers.Offer, error) {

	// An offer with offer_paths answers only requests that arrived on one
	// of those paths, and an offer without them only requests that did not
	// arrive on a path of this node. The check needs no state and runs
	// first, so a prober cannot use the store lookup or the state of a
	// blinded offer to link the offer to this node. Like an unknown offer,
	// a request on a wrong path gets no reply.
	arrivalKey, pathEpoch, err := CheckArrivalPath(
		ir, h.signer, h.pathIDKeys, pathKey, pathID,
	)
	if err != nil {
		return nil, nil, nil, err
	}

	offer, err := h.lookupOffer(ctx, ir)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("lookup offer: %w", err)
	}

	// The offer path id must be the one that the key of the offer's
	// stored epoch made. A path id under another key of the ring is a
	// wrong path, and gets no reply either.
	if arrivalKey.IsSome() && pathEpoch != offer.KeyEpoch {
		return nil, nil, nil, fmt.Errorf("offer path id of key epoch "+
			"%d, offer has key epoch %d: %w", pathEpoch,
			offer.KeyEpoch, ErrWrongArrivalPath)
	}

	// The reader rules run after the checks that drop a request silently,
	// so a malformed request for an unknown offer or on a wrong path gets
	// no reply either.
	err = bolt12.ValidateInvoiceRequestRead(
		ir, h.activeChain, bolt12.Bolt12Features,
	)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("validate invoice request: %w",
			reject(err.Error(), err))
	}

	now := uint64(h.clock.Now().Unix())
	err = validateInvoiceRequestForOffer(ir, offer, now)
	err = rejectSentinel(err, offerStateErrors)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("validate against offer: %w",
			err)
	}

	// A request that arrives before the best block height is known waits
	// for it, instead of failing for a node that just started.
	height, err := h.waitBestHeight(ctx)
	if err != nil {
		return nil, nil, nil, err
	}

	result, err := GenerateInvoice(ctx, &InvoiceConfig{
		Signer:      h.signer,
		PathIDKeys:  h.pathIDKeys,
		PathBuilder: h.paymentPathBuilder,
		Clock:       h.clock,
		BestHeight: func() (uint32, error) {
			return height, nil
		},
		FinalCLTVDelta: h.finalCLTVDelta,
	}, ir, offer.Hash, arrivalKey)
	err = rejectSentinel(err, generateRejectErrors)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("generate invoice: %w", err)
	}

	invoiceBytes, err := result.Invoice.EncodeSigned()
	if err != nil {
		return nil, nil, nil, fmt.Errorf("encode reply: %w", err)
	}

	return result, invoiceBytes, offer, nil
}

// isSilent reports whether err is a failure that gets no invoice_error.
func isSilent(err error) bool {
	for _, sentinel := range silentErrors {
		if errors.Is(err, sentinel) {
			return true
		}
	}

	return false
}

// sendInvoiceError answers the rejected invoice request with an invoice_error
// over the reply path. The error carries the text of a rejectError, and the
// fixed internal text for any other error. A send failure is only logged,
// because the request has failed already.
func (h *Handler) sendInvoiceError(ctx context.Context, err error,
	replyPath *sphinx.BlindedPath) {

	text := textInternalError
	var rejectErr *rejectError
	if errors.As(err, &rejectErr) {
		text = rejectErr.text
	}

	ie := &bolt12.InvoiceError{
		Error: tlv.SomeRecordT(
			tlv.NewPrimitiveRecord[tlv.TlvType5](tlv.Blob(text)),
		),
	}
	errBytes, err := ie.Encode()
	if err != nil {
		log.Debugf("Failed to encode invoice_error: %v", err)

		return
	}

	err = h.replier.SendInvoiceError(ctx, errBytes, replyPath)
	if err != nil {
		log.Debugf("Failed to send invoice_error: %v", err)
	}
}

// waitBestHeight returns the best block height. The height is unknown for a
// moment after startup, so it asks again every heightPoll until the height is
// known, ctx ends (Stop ends it) or heightWait passes. The request waits in its
// own goroutine and holds its in-flight slot, so the dispatch of other
// requests goes on.
func (h *Handler) waitBestHeight(ctx context.Context) (uint32, error) {
	height, err := h.bestHeight()
	if err == nil {
		return height, nil
	}

	timeout := time.NewTimer(h.heightWait)
	defer timeout.Stop()

	poll := time.NewTicker(h.heightPoll)
	defer poll.Stop()

	for {
		select {
		case <-poll.C:
			height, err = h.bestHeight()
			if err == nil {
				return height, nil
			}

		case <-timeout.C:
			return 0, fmt.Errorf("best block height still unknown "+
				"after %v: %w", h.heightWait, err)

		case <-ctx.Done():
			return 0, fmt.Errorf("wait for the best block "+
				"height: %w", ctx.Err())
		}
	}
}

// lookupOffer finds the stored offer that matches the invoice request's offer
// fields. It computes the offer hash from the offer fields in the request and
// looks it up in the store.
func (h *Handler) lookupOffer(ctx context.Context, ir *bolt12.InvoiceRequest) (
	*offers.Offer, error) {

	// The codec hashes the request's offer-range records, so an unknown TLV
	// the payer mirrored also moves the id. A hit therefore proves the
	// offer fields match the stored offer exactly, which is the check the
	// reader requirements ask for.
	offerHash, err := bolt12.OfferHash(ir)
	if err != nil {
		return nil, fmt.Errorf("offer hash: %w", err)
	}

	return h.offerStore.GetOfferByHash(ctx, offerHash)
}

// getInvoiceAmount returns the invoice_amount in msat, or zero if the invoice
// has none.
func getInvoiceAmount(inv *bolt12.Invoice) uint64 {
	var amt uint64
	inv.InvoiceAmount.WhenSome(
		func(r tlv.RecordT[tlv.TlvType170, bolt12.TUint64]) {
			amt = uint64(r.Val)
		},
	)

	return amt
}
