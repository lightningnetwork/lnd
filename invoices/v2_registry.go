package invoices

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/lightningnetwork/lnd/actor"
	"github.com/lightningnetwork/lnd/invoices/invfsm"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/queue"
)

// registryV2 is the second implementation of the invoice registry. One actor
// owns everything that the registry knows about its invoices, and it is the
// only one that writes to the store. It runs the states of package invfsm and
// carries out their effects. The design is in docs/invoice_registry_core.md.
type registryV2 struct {
	// reg is the registry that this one works for. We share its config, its
	// store, its clients and its shutdown.
	reg *InvoiceRegistry

	// ctx ends when the registry stops.
	ctx    context.Context //nolint:containedctx
	cancel context.CancelFunc

	// begun starts the actor with the first message. That one can come
	// before Start, since the contract resolvers of a node start before its
	// registry.
	begun sync.Once

	// act runs the requests, one at a time. Only what goes through begun
	// can use it. It is nil if the registry stopped before the first
	// message.
	act *actor.Actor[v2Msg, struct{}]

	// arrivals is held while an HTLC arrives, from the first look at its
	// invoice to the last write. So the interceptor sees all HTLCs that
	// came before. Only arrivals take it, so a slow interceptor holds up
	// nothing else.
	arrivals sync.Mutex

	// wakes carries the time at which the next entry is due, in Unix
	// nanoseconds. Zero stands for never.
	wakes chan uint64

	// env is the config of the states.
	env invfsm.Environment

	// The rest belongs to the actor.

	// entries holds what we know of each invoice that still needs
	// something, by the hash of its row.
	entries map[lntypes.Hash]*v2Entry

	// addrs finds the entry of a payment address. An AMP HTLC doesn't know
	// the hash of the row.
	addrs map[[32]byte]lntypes.Hash

	// pending finds the entry of an HTLC that waits for its final outcome.
	pending map[CircuitKey]lntypes.Hash

	// claims holds the entries that have a claim.
	claims map[lntypes.Hash]*v2Entry

	// waiting holds the entries that have a waiter.
	waiting map[lntypes.Hash]*v2Entry

	// heights holds the entries that a new block can make due.
	heights map[lntypes.Hash]*v2Entry

	// subs and subIDs number the channels that wait for resolutions.
	subs   map[uint64]chan<- interface{}
	subIDs map[chan<- interface{}]uint64
	lastID uint64

	// queue holds the times at which entries are due. An item whose time
	// is not the one of its entry anymore is skipped.
	queue queue.PriorityQueue

	// height is the current block height.
	height uint32
}

// v2Entry is one invoice.
type v2Entry struct {
	// hash is the hash of the row.
	hash lntypes.Hash

	// state is the state of the invoice. Between two messages it is Idle.
	state invfsm.State

	// set is the content of a BOLT 12 memory set, or nil.
	set *Invoice

	// addr is the payment address, once the store returned the row.
	addr [32]byte

	// claim is the payment address of a row that we tried to add, with an
	// unknown result.
	claim [32]byte

	// pending are the HTLCs of the entry in the pending index.
	pending []invfsm.HtlcKey

	// wake is the time of the item in the queue, or zero.
	wake uint64
}

// v2Wake is an item of the queue.
type v2Wake struct {
	at   uint64
	hash lntypes.Hash
}

// Less orders the queue by time.
func (w *v2Wake) Less(other queue.PriorityQueueItem) bool {
	o, ok := other.(*v2Wake)

	return ok && w.at < o.at
}

// v2Msg is a message to the registry actor.
type v2Msg interface {
	actor.Message
}

type (
	// v2Unsubscribe drops all waiters of a channel.
	v2Unsubscribe struct {
		actor.BaseMessage
		sub chan<- interface{}
	}

	// v2Wakeup runs what is due by now.
	v2Wakeup struct {
		actor.BaseMessage
	}

	// v2Block is a new block height.
	v2Block struct {
		actor.BaseMessage
		height uint32
	}

	// v2Restore fills the entries from the rows that still need something
	// after a restart. The actor reads the rows itself, so no other message
	// can change them in between.
	v2Restore struct {
		actor.BaseMessage
		err error
	}

	// v2Call runs a function that needs the state of the actor.
	v2Call struct {
		actor.BaseMessage
		call func()
	}
)

// MessageType returns the name of the message.
func (*v2Turn) MessageType() string { return "InvoiceRequest" }

// MessageType returns the name of the message.
func (*v2Unsubscribe) MessageType() string { return "Unsubscribe" }

// MessageType returns the name of the message.
func (*v2Wakeup) MessageType() string { return "Wakeup" }

// MessageType returns the name of the message.
func (*v2Block) MessageType() string { return "Block" }

// MessageType returns the name of the message.
func (*v2Restore) MessageType() string { return "Restore" }

// MessageType returns the name of the message.
func (*v2Call) MessageType() string { return "Call" }

// newRegistryV2 creates the second implementation for a registry.
func newRegistryV2(reg *InvoiceRegistry) *registryV2 {
	ctx, cancel := context.WithCancel(context.Background())

	return &registryV2{
		reg:    reg,
		ctx:    ctx,
		cancel: cancel,
		wakes:  make(chan uint64, 1),
		env: invfsm.Environment{
			RetryMin: uint64(htlcReleaseRetryMin),
			RetryMax: uint64(htlcReleaseRetryMax),
			Collect:  reg.cfg.GcCanceledInvoicesOnTheFly,
		},
		entries: make(map[lntypes.Hash]*v2Entry),
		addrs:   make(map[[32]byte]lntypes.Hash),
		pending: make(map[CircuitKey]lntypes.Hash),
		claims:  make(map[lntypes.Hash]*v2Entry),
		waiting: make(map[lntypes.Hash]*v2Entry),
		heights: make(map[lntypes.Hash]*v2Entry),
		subs:    make(map[uint64]chan<- interface{}),
		subIDs:  make(map[chan<- interface{}]uint64),
	}
}

// ask sends a message to the actor, and waits until it is done with it.
func (r *registryV2) ask(msg v2Msg) error {
	r.begun.Do(r.startActor)
	if r.act == nil {
		return ErrShuttingDown
	}

	_, err := r.act.Ref().Ask(r.ctx, msg).Await(r.ctx).Unpack()
	if err != nil {
		return ErrShuttingDown
	}

	return nil
}

// request runs a request on an invoice. The answer is in the turn.
func (r *registryV2) request(t *v2Turn) error {
	if err := r.ask(t); err != nil {
		return err
	}
	if t.fault != nil {
		return t.fault
	}
	if t.answer.Kind != invfsm.ReplyError {
		return nil
	}
	if t.err != nil {
		return t.err
	}

	return errors.New("invoice request failed")
}

// addInvoice adds an invoice, and returns its add index.
func (r *registryV2) addInvoice(ctx context.Context, invoice *Invoice,
	hash lntypes.Hash) (uint64, error) {

	t := &v2Turn{
		ctx:     ctx,
		hash:    hash,
		req:     invfsm.Request{Op: invfsm.OpAdd},
		brought: invoice,
	}
	if err := r.request(t); err != nil {
		return 0, err
	}
	if t.answer.Kind == invfsm.ReplyRefused {
		// A memory set refuses an invoice without a call to the store.
		if t.err == nil {
			return 0, ErrDuplicateInvoice
		}

		return 0, t.err
	}

	return invoice.AddIndex, nil
}

// settleHodlInvoice releases a hold invoice.
func (r *registryV2) settleHodlInvoice(ctx context.Context,
	preimage lntypes.Preimage) error {

	t := &v2Turn{
		ctx:      ctx,
		hash:     preimage.Hash(),
		req:      invfsm.Request{Op: invfsm.OpSettle},
		preimage: &preimage,
	}
	if err := r.request(t); err != nil {
		return err
	}

	return t.refusal()
}

// cancelInvoice cancels an invoice.
func (r *registryV2) cancelInvoice(ctx context.Context,
	hash lntypes.Hash) error {

	t := &v2Turn{
		ctx:  ctx,
		hash: hash,
		req:  invfsm.Request{Op: invfsm.OpCancel, Force: true},
	}
	if err := r.request(t); err != nil {
		return err
	}

	return t.refusal()
}

// resolveAtExpiry ends an HTLC that timed out on chain, or returns the preimage
// if it was released before.
func (r *registryV2) resolveAtExpiry(ctx context.Context, hash lntypes.Hash,
	setID *[32]byte, key CircuitKey) (lntypes.Preimage, bool, error) {

	t := &v2Turn{
		ctx:  ctx,
		hash: hash,
		req: invfsm.Request{
			Op: invfsm.OpExpire, Key: fsmKey(key),
		},
		setID: (*SetID)(setID),
	}
	if err := r.request(t); err != nil {
		return lntypes.Preimage{}, false, err
	}

	switch {
	case t.preimage != nil:
		return *t.preimage, true, nil

	case t.answer.Kind != invfsm.ReplySettle:
		return lntypes.Preimage{}, false, nil
	}

	preimage, err := releasedPreimage(t.row, key)
	if err != nil {
		return lntypes.Preimage{}, false, err
	}
	if !preimage.Matches(hash) {
		return lntypes.Preimage{}, false, ErrInvoicePreimageMismatch
	}

	return preimage, true, nil
}

// finalize writes the final outcome of an HTLC. An HTLC that doesn't wait for
// one is ignored.
func (r *registryV2) finalize(ctx context.Context,
	outcome FinalHtlcOutcome) error {

	t := &v2Turn{
		ctx: ctx,
		req: invfsm.Request{
			Op:   invfsm.OpFinalize,
			Key:  fsmKey(outcome.Key),
			Paid: outcome.Settled,
		},
	}
	if err := r.request(t); err != nil {
		return fmt.Errorf("unable to finalize htlc %v: %w", outcome.Key,
			err)
	}

	return nil
}

// notifyExitHopHtlc resolves an HTLC that pays to us, or holds it.
func (r *registryV2) notifyExitHopHtlc(ctx *invoiceUpdateCtx,
	sub chan<- interface{}) (HtlcResolution, error) {

	r.arrivals.Lock()
	defer r.arrivals.Unlock()

	look := &v2Turn{
		ctx: r.ctx,
		req: invfsm.Request{
			Op: invfsm.OpLook, Key: fsmKey(ctx.circuitKey),
		},
		pay: ctx,
		sub: sub,
	}
	if err := r.request(look); err != nil {
		return nil, err
	}

	switch look.answer.Kind {
	case invfsm.ReplyHeld:
		return r.held(ctx)

	case invfsm.ReplySettle, invfsm.ReplyFail:
		return replayResolution(ctx, look.row)
	}

	// The HTLC is fresh. If it can bring its own invoice, then that one has
	// to be valid, also if there is a row already.
	candidate, refused := r.candidate(ctx)
	if refused != nil {
		return refused, nil
	}

	pay := &v2Turn{
		ctx: r.ctx,
		req: invfsm.Request{
			Op: invfsm.OpPay, Key: fsmKey(ctx.circuitKey),
		},
		pay: ctx,
		sub: sub,
	}

	hasRow := look.answer.Kind == invfsm.ReplyFresh && !look.memory
	invoice := look.row
	switch {
	// The hash is of another invoice.
	case look.equivocal:
		return ctx.failRes(ResultInvoiceNotFound), nil

	case hasRow:

	// Each HTLC of a BOLT 12 set runs the rebuild, so each one passes the
	// checks of the envelope, the expiry and the offer.
	case r.reg.rebuildsBolt12(ctx):
		rebuilt, err := r.reg.rebuildBolt12Invoice(ctx)
		if err != nil {
			log.Debugf("BOLT 12 reconstruction failed for "+
				"hash=%v: %v", ctx.hash, err)

			return ctx.failRes(ResultInvoiceNotFound), nil
		}
		pay.req.Source = invfsm.SourceRebuilt
		pay.brought = rebuilt
		if !look.memory {
			invoice = rebuilt
		}

	case candidate != nil && !look.memory:
		pay.req.Source = invfsm.SourceSpontaneous
		pay.brought = candidate
		invoice = candidate

	default:
		log.Debugf("No invoice for htlc %v with hash=%v",
			ctx.circuitKey, ctx.hash)

		return ctx.failRes(ResultInvoiceNotFound), nil
	}

	// Reject an expired HTLC before the interceptor. The rules check the
	// rest of the CLTV window.
	if ctx.currentHeight >= 0 && uint32(ctx.currentHeight) >= ctx.expiry {
		return ctx.failRes(ResultExpiryTooSoon), nil
	}

	cancelSet, err := r.reg.intercept(ctx, invoice)
	if err != nil {
		log.Errorf("Invoice HTLC interceptor failed for invoice %v, "+
			"circuit %v: %v", ctx.invoiceRef(), ctx.circuitKey, err)

		return ctx.failRes(ResultInvoiceInterceptorError), nil
	}
	pay.cancelSet = cancelSet

	// A row is only added for an HTLC that should pass.
	if pay.req.Source == invfsm.SourceSpontaneous {
		_, d, err := pay.decide(
			pay.req, candidate, r.reg.cfg.HtlcHoldDuration,
		)
		if err != nil {
			return nil, err
		}
		if d.Act == invfsm.ActNone || d.Act == invfsm.ActCancelSet {
			return ctx.failRes(failResult(d.Why)), nil
		}
	}

	if err := r.request(pay); err != nil {
		ctx.log(err.Error())

		return nil, err
	}

	switch pay.answer.Kind {
	case invfsm.ReplyHeld:
		return r.held(ctx)

	case invfsm.ReplySettle:
		preimage, err := releasedPreimage(pay.row, ctx.circuitKey)
		if err != nil {
			return nil, err
		}

		outcome := ResultSettled
		if pay.again {
			outcome = ResultDuplicateToSettled
		}

		return ctx.settleRes(preimage, outcome), nil

	default:
		return failResolution(ctx, pay.row, pay.answer.Why), nil
	}
}

// held returns the resolution of an HTLC that is held, which is nil.
func (r *registryV2) held(ctx *invoiceUpdateCtx) (HtlcResolution, error) {
	if r.reg.beforeHodlSubscribe != nil {
		r.reg.beforeHodlSubscribe(ctx.circuitKey)
	}

	return nil, nil
}

// candidate returns the invoice that a spontaneous payment brings, or nil if
// the HTLC is no such payment. If the payment is not valid, it returns the
// resolution that fails the HTLC.
func (r *registryV2) candidate(ctx *invoiceUpdateCtx) (*Invoice,
	*HtlcFailResolution) {

	switch {
	case r.reg.cfg.AcceptAMP && ctx.amp != nil:
		invoice, err := r.reg.processAMP(*ctx)
		if err != nil {
			ctx.log(fmt.Sprintf("amp error: %v", err))

			return nil, ctx.failRes(ResultAmpError)
		}

		return invoice, nil

	case r.reg.cfg.AcceptKeySend && ctx.amp == nil:
		invoice, err := r.reg.processKeySend(*ctx)
		if err != nil {
			ctx.log(fmt.Sprintf("keysend error: %v", err))

			return nil, ctx.failRes(ResultKeySendError)
		}

		return invoice, nil

	default:
		return nil, nil
	}
}

// intercept lets the client of the interceptor change what the HTLC pays. It
// returns true if the client wants the set of the HTLC canceled.
func (i *InvoiceRegistry) intercept(ctx *invoiceUpdateCtx,
	invoice *Invoice) (bool, error) {

	var cancelSet bool
	err := i.cfg.HtlcInterceptor.Intercept(HtlcModifyRequest{
		WireCustomRecords:  ctx.wireCustomRecords,
		ExitHtlcCircuitKey: ctx.circuitKey,
		ExitHtlcAmt:        ctx.amtPaid,
		ExitHtlcExpiry:     ctx.expiry,
		CurrentHeight:      uint32(ctx.currentHeight),
		Invoice:            *invoice,
	}, func(resp HtlcModifyResponse) {
		log.Debugf("Received invoice HTLC interceptor response: %v",
			resp)

		if resp.AmountPaid != 0 {
			ctx.amtPaid = resp.AmountPaid
		}

		cancelSet = resp.CancelSet
	})

	return cancelSet, err
}

// replayResolution returns the outcome that the invoice has recorded for an
// HTLC.
func replayResolution(ctx *invoiceUpdateCtx,
	invoice *Invoice) (HtlcResolution, error) {

	_, resolution, err := resolveReplayedHtlc(ctx, invoice)
	if err != nil {
		return nil, err
	}
	if fail, ok := resolution.(*HtlcFailResolution); ok {
		fail.AcceptHeight = int32(
			invoice.Htlcs[ctx.circuitKey].AcceptHeight,
		)
	}

	return resolution, nil
}

// failResolution returns the resolution that fails the HTLC of a request. The
// invoice has a record of the HTLC only if it was accepted before.
func failResolution(ctx *invoiceUpdateCtx, invoice *Invoice,
	why invfsm.Reason) *HtlcFailResolution {

	res := ctx.failRes(failResult(why))
	if invoice != nil {
		if htlc, ok := invoice.Htlcs[ctx.circuitKey]; ok {
			res.AcceptHeight = int32(htlc.AcceptHeight)
		}
	}

	return res
}

// releasedPreimage returns the preimage that settles an HTLC of the invoice.
func releasedPreimage(invoice *Invoice,
	key CircuitKey) (lntypes.Preimage, error) {

	htlc, ok := invoice.Htlcs[key]
	switch {
	case !ok || !htlc.State.PreimageReleased():
		return lntypes.Preimage{}, fmt.Errorf("htlc %v is not released",
			key)

	case htlc.AMP != nil && htlc.AMP.Preimage != nil:
		return *htlc.AMP.Preimage, nil

	case htlc.AMP != nil || invoice.Terms.PaymentPreimage == nil:
		return lntypes.Preimage{}, ErrHTLCPreimageMissing

	default:
		return *invoice.Terms.PaymentPreimage, nil
	}
}
