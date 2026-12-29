package invoices

import (
	"context"
	"errors"
	"fmt"
	"time"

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
// ErrInvRefEquivocation: that error means that a row holds the payment hash,
// with a payment address other than the one of the reference. A BOLT 12 invoice
// is rebuilt only when no row holds its hash, because the write of the complete
// set needs the hash.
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

// heldBolt12Htlcs returns a fail resolution for each accepted HTLC of a memory
// set. A memory set that goes without a row returns them, so that the links
// learn the outcome of the held HTLCs at once.
func heldBolt12Htlcs(entry *Invoice,
	result FailResolutionResult) []HtlcResolution {

	var failed []HtlcResolution
	for key, htlc := range entry.Htlcs {
		if htlc.State != HtlcStateAccepted {
			continue
		}

		failed = append(failed, NewFailResolution(
			key, int32(htlc.AcceptHeight), result,
		))
	}

	return failed
}

// retireBolt12Set removes the memory set of the hash, for which the invoice
// database has a row. It returns a fail resolution for each held HTLC that no
// later update of the row resolves, and whether the row is the set's own. The
// caller must hold bolt12SetsMtx, and it sends the resolutions to the links
// after it releases the mutex.
func (i *InvoiceRegistry) retireBolt12Set(hash lntypes.Hash, entry,
	row *Invoice) ([]HtlcResolution, bool) {

	delete(i.bolt12Sets, hash)

	switch {
	// With a row of another invoice, the set can never be written.
	case !isOwnBolt12Row(row, entry):
		log.Warnf("Dropping BOLT 12 set hash=%v: another invoice "+
			"holds the payment hash", hash)

		return heldBolt12Htlcs(entry, ResultInvoiceNotFound), false

	// A canceled row gets no later update that notifies the held HTLCs, so
	// they fail here.
	case row.State == ContractCanceled:
		return heldBolt12Htlcs(entry, ResultCanceled), true

	// A settled row counts the held HTLCs as paid. It settles them when the
	// link replays the HTLC whose write lost its ack.
	default:
		return nil, true
	}
}

// reconcileBolt12Set checks the memory set of the hash, when one exists,
// against the row under the hash. The caller found that the row does not have
// the payment address of an incoming HTLC. That does not tell whose row it is:
// after a lost commit ack, the set's own row exists next to the set.
func (i *InvoiceRegistry) reconcileBolt12Set(ctx context.Context,
	hash lntypes.Hash) {

	for _, res := range i.reconciledBolt12Htlcs(ctx, hash) {
		i.notifyHodlSubscribers(res)
	}
}

// reconciledBolt12Htlcs retires the memory set of the hash when the hash has a
// row, and returns the fail resolutions of its held HTLCs. On a lookup error
// the set stays, and the next update of the hash looks up the row again.
func (i *InvoiceRegistry) reconciledBolt12Htlcs(ctx context.Context,
	hash lntypes.Hash) []HtlcResolution {

	i.bolt12SetsMtx.Lock()
	defer i.bolt12SetsMtx.Unlock()

	entry, ok := i.bolt12Sets[hash]
	if !ok {
		return nil
	}

	row, err := i.idb.LookupInvoice(ctx, InvoiceRefByHash(hash))
	if err != nil {
		log.Warnf("Keeping BOLT 12 set hash=%v: unable to look up "+
			"its row: %v", hash, err)

		return nil
	}

	failed, _ := i.retireBolt12Set(hash, entry, &row)

	return failed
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

	i.bolt12SetsMtx.Lock()
	entry, ok := i.bolt12Sets[*hash]
	i.bolt12SetsMtx.Unlock()
	if !ok {
		return invoice, false, err
	}

	memory, err := CopyInvoice(entry)
	if err != nil {
		return Invoice{}, false, err
	}

	return *memory, true, nil
}

// updateInvoice updates the invoice of the reference. It is the one place that
// updates a memory set. A memory set that releases the preimage gets its row
// here, before the caller can give out the preimage. A canceled memory set also
// gets its row here.
//
// A caller that does not hold the registry lock passes notify to send the
// resolutions of the update. It runs once with the updated invoice, and for a
// memory set before any other call can read or replace the set.
func (i *InvoiceRegistry) updateInvoice(ctx context.Context, ref InvoiceRef,
	setID *SetID, rebuilt *Invoice, callback InvoiceUpdateCallback,
	notify func(*Invoice)) (*Invoice, error) {

	if notify == nil {
		notify = func(*Invoice) {}
	}

	updateRow := func() (*Invoice, error) {
		invoice, err := i.idb.UpdateInvoice(ctx, ref, setID, callback)
		if err != nil {
			return nil, err
		}
		notify(invoice)

		return invoice, nil
	}

	// Only an AMP reference by set id has no payment hash. Memory sets are
	// keyed by payment hash, and a BOLT 12 invoice is never AMP.
	hash := ref.PayHash()
	if hash == nil {
		return updateRow()
	}

	update, err := i.updateBolt12Set(ctx, *hash, rebuilt, callback, notify)

	// The held HTLCs of a dropped set learn their outcome outside the
	// mutex of the memory sets, as the Open event below.
	for _, res := range update.failed {
		i.notifyHodlSubscribers(res)
	}
	if err != nil {
		return nil, err
	}
	if !update.found {
		return updateRow()
	}

	// The event loop reads the events, and it can wait for the mutex of
	// the memory sets. So the Open event goes out after the update.
	if update.opened != nil {
		i.notifyClients(*hash, update.opened, nil)
	}

	return update.invoice, nil
}

// bolt12SetUpdate is the result of updateBolt12Set.
type bolt12SetUpdate struct {
	// invoice is the updated invoice.
	invoice *Invoice

	// opened is the content of the Open event of a new row. It is nil when
	// no row was written.
	opened *Invoice

	// failed holds a fail resolution for each held HTLC of a memory set
	// that went because a row of another invoice holds its hash, or
	// because its own row is canceled. The caller sends them to the links.
	failed []HtlcResolution

	// found is true when a memory set or a rebuilt invoice existed for the
	// hash. Only then does the update run on a memory set. A memory set
	// next to a row goes, and found is false, so that the update runs on
	// the row.
	found bool
}

// updateBolt12Set runs the update logic on a copy of the memory set of the
// hash, or of the rebuilt invoice when no memory set exists. A result that
// released the preimage or is canceled goes to the invoice database. On an
// error, the memory set does not change. After an update of the set, notify
// runs under the mutex of the memory sets.
func (i *InvoiceRegistry) updateBolt12Set(ctx context.Context,
	hash lntypes.Hash, rebuilt *Invoice, callback InvoiceUpdateCallback,
	notify func(*Invoice)) (bolt12SetUpdate, error) {

	i.bolt12SetsMtx.Lock()
	defer i.bolt12SetsMtx.Unlock()

	entry, ok := i.bolt12Sets[hash]
	switch {
	case !ok && rebuilt == nil:
		return bolt12SetUpdate{}, nil

	case !ok:
		entry = rebuilt

	// The i.idb.AddInvoice call below can commit the row and still return
	// an error, for example when the commit ack is lost. The memory set
	// then stays, but the row has the outcome. The lookup only tells if a
	// row exists and whose it is. With the set's own row, the memory set
	// goes, and i.idb.UpdateInvoice after this call reads the row again and
	// runs the callback in the same transaction as its write.
	//
	// A row of another invoice under the hash means that the set can
	// never be written. The set then goes, its held HTLCs fail, and the
	// HTLC of this update fails through ErrInvRefEquivocation.
	default:
		row, err := i.idb.LookupInvoice(ctx, InvoiceRefByHash(hash))
		switch {
		case err == nil:
			failed, own := i.retireBolt12Set(hash, entry, &row)
			if !own {
				return bolt12SetUpdate{
					failed: failed,
					found:  true,
				}, ErrInvRefEquivocation
			}

			return bolt12SetUpdate{failed: failed}, nil

		case !isNoInvoiceRow(err):
			return bolt12SetUpdate{found: true}, err
		}
	}

	invoice, err := CopyInvoice(entry)
	if err != nil {
		return bolt12SetUpdate{found: true}, err
	}

	invoice, err = UpdateInvoice(
		&hash, invoice, i.cfg.Clock.Now(), callback,
		memoryInvoiceUpdater{},
	)
	if err != nil {
		return bolt12SetUpdate{found: true}, err
	}

	switch {
	// A canceled set gets a canceled row, so that no later HTLC can
	// rebuild the invoice.
	case invoice.State.PreimageReleased(),
		invoice.State == ContractCanceled:

		_, err := i.idb.AddInvoice(ctx, invoice, hash)

		// A row of another invoice took the hash or the payment
		// address. The set can never be written, so it goes and its
		// HTLCs fail.
		if errors.Is(err, ErrDuplicateInvoice) ||
			errors.Is(err, ErrDuplicatePayAddr) {

			delete(i.bolt12Sets, hash)

			update := bolt12SetUpdate{
				failed: heldBolt12Htlcs(
					entry, ResultInvoiceNotFound,
				),
				found: true,
			}

			return update, fmt.Errorf("BOLT 12 invoice %v: %w",
				hash, ErrInvRefEquivocation)
		}
		if err != nil {
			return bolt12SetUpdate{found: true}, fmt.Errorf(
				"unable to write BOLT 12 invoice %v: %w", hash,
				err,
			)
		}
		delete(i.bolt12Sets, hash)
		notify(invoice)

		// The Open event shows the invoice as it was before the
		// update. No one changes the entry, so the event can keep
		// it.
		opened := *entry
		opened.AddIndex = invoice.AddIndex

		return bolt12SetUpdate{
			invoice: invoice,
			opened:  &opened,
			found:   true,
		}, nil

	// A set without an accepted HTLC holds nothing, so it goes.
	case len(invoice.HTLCSet(nil, HtlcStateAccepted)) == 0:
		delete(i.bolt12Sets, hash)

	default:
		i.bolt12Sets[hash] = invoice
	}
	notify(invoice)

	return bolt12SetUpdate{invoice: invoice, found: true}, nil
}
