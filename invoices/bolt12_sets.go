package invoices

import (
	"context"
	"errors"
	"fmt"
	"time"

	fsm "github.com/lightningnetwork/lnd/invoices/bolt12fsm"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
)

// ErrCanceledBolt12Kept refuses the delete of a canceled BOLT 12 invoice.
var ErrCanceledBolt12Kept = errors.New("a canceled BOLT 12 invoice is kept, " +
	"so that no later HTLC can rebuild it")

// CheckCanceledDelete returns ErrCanceledBolt12Kept for a BOLT 12 invoice. The
// canceled row is the only record that refuses a later HTLC, because an HTLC
// without a row rebuilds the invoice from its envelope.
func CheckCanceledDelete(invoice *Invoice) error {
	if invoice.IsBolt12 {
		return ErrCanceledBolt12Kept
	}

	return nil
}

// memoryInvoiceUpdater is an InvoiceUpdater that writes nothing. UpdateInvoice
// changes the invoice itself, so this updater lets the update logic run on a
// memory set.
type memoryInvoiceUpdater struct{}

// AddHtlc does nothing.
func (memoryInvoiceUpdater) AddHtlc(CircuitKey, *InvoiceHTLC) error {
	return nil
}

// ResolveHtlc does nothing.
func (memoryInvoiceUpdater) ResolveHtlc(CircuitKey, HtlcState,
	time.Time) error {

	return nil
}

// AddAmpHtlcPreimage does nothing.
func (memoryInvoiceUpdater) AddAmpHtlcPreimage([32]byte, CircuitKey,
	lntypes.Preimage) error {

	return nil
}

// UpdateInvoiceState does nothing.
func (memoryInvoiceUpdater) UpdateInvoiceState(ContractState,
	*lntypes.Preimage) error {

	return nil
}

// UpdateInvoiceAmtPaid does nothing.
func (memoryInvoiceUpdater) UpdateInvoiceAmtPaid(lnwire.MilliSatoshi) error {
	return nil
}

// UpdateAmpState does nothing.
func (memoryInvoiceUpdater) UpdateAmpState([32]byte, InvoiceStateAMP,
	CircuitKey) error {

	return nil
}

// Finalize does nothing.
func (memoryInvoiceUpdater) Finalize(UpdateType) error {
	return nil
}

// isInvoiceNotFound returns true for the errors that mean that no single
// invoice row matches a reference.
func isInvoiceNotFound(err error) bool {
	return isNoInvoiceRow(err) || errors.Is(err, ErrInvRefEquivocation)
}

// isNoInvoiceRow returns true for the errors that mean that no invoice row
// exists for a reference. Unlike isInvoiceNotFound, it is false for
// ErrInvRefEquivocation: that error means that a row of another invoice holds
// the payment hash. A BOLT 12 invoice is rebuilt only when no row holds its
// hash, because the write of the complete set needs the hash.
func isNoInvoiceRow(err error) bool {
	return errors.Is(err, ErrInvoiceNotFound) ||
		errors.Is(err, ErrNoInvoicesCreated)
}

// isOwnBolt12Row returns true when row is the row of the BOLT 12 invoice of
// the memory set entry: a BOLT 12 row with the payment path id of the entry.
// Any other row under the hash belongs to another invoice.
func isOwnBolt12Row(row *Invoice, entry *Invoice) bool {
	return row.IsBolt12 &&
		row.Terms.PaymentAddr == entry.Terms.PaymentAddr
}

// rebuildsBolt12 returns true when the HTLC has an invoice envelope and a path
// id, and the registry has a reconstructor to rebuild the invoice.
func (i *InvoiceRegistry) rebuildsBolt12(ctx *invoiceUpdateCtx) bool {
	return ctx.invoiceEnvelope != nil && ctx.pathID != nil &&
		i.cfg.Bolt12Reconstructor != nil
}

// rebuildBolt12Invoice rebuilds the BOLT 12 invoice of the HTLC from its
// invoice envelope, with an empty HTLC set.
func (i *InvoiceRegistry) rebuildBolt12Invoice(
	ctx *invoiceUpdateCtx) (*Invoice, error) {

	// NotifyExitHopHtlc has no context to pass on.
	invoice, err := i.cfg.Bolt12Reconstructor.ReconstructInvoice(
		context.TODO(), ctx.invoiceEnvelope, *ctx.pathID, ctx.hash,
	)
	if err != nil {
		return nil, err
	}

	invoice.Htlcs = make(map[CircuitKey]*InvoiceHTLC)

	return invoice, nil
}

// lookupInvoice returns the invoice row of the reference, or else a copy of
// the memory set of its payment hash. It reports whether the invoice comes
// from a memory set. When neither exists, it returns the error of the row
// lookup.
func (i *InvoiceRegistry) lookupInvoice(ctx context.Context,
	ref InvoiceRef) (Invoice, bool, error) {

	invoice, err := i.idb.LookupInvoice(ctx, ref)
	hash := ref.PayHash()
	if !isNoInvoiceRow(err) || hash == nil {
		return invoice, false, err
	}

	memory, sErr := i.bolt12SetSnapshot(*hash)
	switch {
	case sErr != nil:
		return Invoice{}, false, sErr

	case memory == nil:
		return invoice, false, err
	}

	return *memory, true, nil
}

// updateInvoice updates the invoice of the reference. It is the one place that
// updates a memory set. A memory set that releases the preimage gets its row
// here, before the caller can give out the preimage. A canceled memory set also
// gets its row here.
//
// When the update ran on a memory set, it returns the outcomes of the update
// that the caller executes: the outcome of the HTLC of the request, the
// resolutions of the other HTLCs of the set that depend on the request, and
// the client notifications. Otherwise the update ran on the row, and the
// outcomes are nil.
func (i *InvoiceRegistry) updateInvoice(ctx context.Context, ref InvoiceRef,
	setID *SetID, req bolt12Request, rebuilt *Invoice,
	callback InvoiceUpdateCallback) (*Invoice, *bolt12Outcomes, error) {

	// Only an AMP reference by set id has no payment hash. Memory sets are
	// keyed by payment hash, and a BOLT 12 invoice is never AMP.
	hash := ref.PayHash()
	if hash == nil {
		invoice, err := i.idb.UpdateInvoice(ctx, ref, setID, callback)

		return invoice, nil, err
	}

	reply := i.askBolt12Set(*hash, &bolt12SetMsg{
		kind:     bolt12MsgUpdate,
		req:      req,
		ctx:      ctx,
		rebuilt:  rebuilt,
		callback: callback,
	})
	update := reply.update

	// The fails whose result the states fix go out after the reply of
	// the set actor, as the Open event below: the held HTLCs of a set
	// that goes, and the HTLCs of a canceled set.
	rest := i.notifyBolt12Fails(update.outcomes)
	if reply.err != nil {
		return nil, nil, reply.err
	}
	if update.useRow {
		invoice, err := i.idb.UpdateInvoice(ctx, ref, setID, callback)

		return invoice, nil, err
	}

	// The event loop reads the events, and it can wait for the set
	// actor. So the Open event goes out after the reply.
	if update.opened != nil {
		i.notifyClients(*hash, update.opened, nil)
	}

	return update.invoice, &bolt12Outcomes{list: rest}, nil
}

// bolt12SetUpdate is the result of an update of a memory set.
type bolt12SetUpdate struct {
	// invoice is the updated invoice. It is nil when the update did not
	// evaluate the set, or found a row of another invoice.
	invoice *Invoice

	// opened is the content of the Open event of a new row. It is nil when
	// no row was written.
	opened *Invoice

	// outcomes are the effects of the states that reach the links, the
	// MPP timers and the invoice clients, in order.
	outcomes []bolt12Outcome

	// useRow is true when the update runs on the row: the hash has no
	// memory set and no rebuilt invoice, or the own row of the set
	// exists, which ends the set.
	useRow bool
}

// bolt12Outcomes are the outcomes of an update that ran on a memory set,
// which the caller of the update executes.
type bolt12Outcomes struct {
	list []bolt12Outcome
}

// errBolt12Outcome is returned when an outcome of the states does not match
// the resolution the update logic gave the HTLC of the request.
var errBolt12Outcome = errors.New("BOLT 12 set outcome does not match the " +
	"resolution of the update")

// resolveBolt12Htlc executes the outcomes of an HTLC update that ran on a
// memory set, in the order the states emitted them. It takes the place of
// the generic resolution of notifyExitHopHtlcLocked: the states decided
// which HTLCs settle, fail or are held, whether the MPP timer of the HTLC
// starts, and whether the invoice clients learn of the update. res is the
// resolution the update logic gave the HTLC, which carries the result of a
// fail and the preimage of a settle. It must be called with the registry
// lock held.
func (i *InvoiceRegistry) resolveBolt12Htlc(ctx *invoiceUpdateCtx,
	hodlChan chan<- interface{}, res HtlcResolution, invoice *Invoice,
	outcomes *bolt12Outcomes) (HtlcResolution, []invoiceExpiry, error) {

	var expiries []invoiceExpiry
	for _, o := range outcomes.list {
		mismatch := fmt.Errorf("%w: %T for %T", errBolt12Outcome,
			o.effect, res)

		switch e := o.effect.(type) {
		// A row of another invoice holds the hash.
		case fsm.FailHtlc:
			if e.Current && e.Code == fsm.CodeInvoiceNotFound {
				return ctx.failRes(ResultInvoiceNotFound), nil,
					nil
			}

			fail, ok := res.(*HtlcFailResolution)
			if !ok {
				return nil, nil, mismatch
			}

			// A canceled HTLC of the set fails with the result
			// that applies to the whole set.
			if !e.Current {
				i.notifyHodlSubscribers(NewFailResolution(
					o.circuit, o.acceptHeight,
					fail.Outcome,
				))

				continue
			}

			if htlc, ok := invoice.Htlcs[ctx.circuitKey]; ok {
				fail.AcceptHeight = int32(htlc.AcceptHeight)
			}

		case fsm.SettleHtlc:
			settle, ok := res.(*HtlcSettleResolution)
			if !ok {
				return nil, nil, mismatch
			}

			// Wait for the final outcome of all htlcs we released
			// the preimage for. We hold the registry lock until
			// the links learn the resolutions, so no outcome can
			// arrive before this.
			if e.Current {
				i.trackPendingSettles(ctx.hash, invoice)

				continue
			}

			i.notifyHodlSubscribers(NewSettleResolution(
				settle.Preimage, o.circuit, o.acceptHeight,
				settle.Outcome,
			))

		case fsm.HoldHtlc:
			accept, ok := res.(*htlcAcceptResolution)
			if !ok {
				return nil, nil, mismatch
			}

			if accept.outcome == resultAccepted {
				expiry := makeInvoiceExpiry(ctx.hash, invoice)
				if expiry != nil {
					expiries = append(expiries, expiry)
				}
			}

			if hodlChan == nil {
				continue
			}
			if i.beforeHodlSubscribe != nil {
				i.beforeHodlSubscribe(ctx.circuitKey)
			}

			// The update added the HTLC to the set: a replay of a
			// held HTLC takes the generic path. A resolution kept
			// for the HTLC is then for an earlier acceptance of it
			// that is gone, so the caller does not take it.
			i.hodlSubscribe(hodlChan, ctx.circuitKey, false)

		case fsm.StartTimer:
			accept, ok := res.(*htlcAcceptResolution)
			if !ok {
				return nil, nil, mismatch
			}

			accept.acceptTime = o.acceptTime
			accept.autoRelease = true

		// A BOLT 12 invoice is never AMP, so the event has no set
		// id.
		case fsm.NotifyClients:
			i.notifyClients(ctx.hash, invoice, nil)
		}
	}

	ctx.log(fmt.Sprintf("BOLT 12 set resolution: %T", res))

	return res, expiries, nil
}
