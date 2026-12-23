package invoices

import (
	"bytes"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/lightningnetwork/lnd/invoices/invfsm"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/zpay32"
)

// fsmKey converts a circuit key for the core.
func fsmKey(key CircuitKey) invfsm.HtlcKey {
	return invfsm.HtlcKey{
		Chan:  key.ChanID.ToUint64(),
		Index: key.HtlcID,
	}
}

// circuitKey converts an HTLC key of the core.
func circuitKey(key invfsm.HtlcKey) CircuitKey {
	return CircuitKey{
		ChanID: lnwire.NewShortChanIDFromInt(key.Chan),
		HtlcID: key.Index,
	}
}

// fsmTime converts a time for the core, which counts nanoseconds.
func fsmTime(t time.Time) uint64 {
	// The years that the invoice store can hold go past what fits in
	// nanoseconds.
	secs := t.Unix()
	switch {
	case secs <= 0:
		return 0

	case secs >= math.MaxInt64/int64(time.Second):
		return math.MaxInt64
	}

	return uint64(t.UnixNano())
}

// fsmHtlcState converts the state of an HTLC record for the core.
func fsmHtlcState(state HtlcState) invfsm.HtlcState {
	switch state {
	case HtlcStateAccepted:
		return invfsm.HtlcAccepted

	case HtlcStatePendingSettle:
		return invfsm.HtlcPending

	case HtlcStateSettled:
		return invfsm.HtlcSettled

	case HtlcStateFailed:
		return invfsm.HtlcLost

	default:
		return invfsm.HtlcCanceled
	}
}

// fsmInvoiceState converts the state of an invoice for the core.
func fsmInvoiceState(state ContractState) invfsm.InvoiceState {
	switch state {
	case ContractOpen:
		return invfsm.InvoiceOpen

	case ContractAccepted:
		return invfsm.InvoiceAccepted

	case ContractPendingSettle:
		return invfsm.InvoicePending

	case ContractSettled:
		return invfsm.InvoiceSettled

	default:
		return invfsm.InvoiceCanceled
	}
}

// viewRow returns what the core reads of an invoice. The set id names the AMP
// set that a request is about, and is nil for any other invoice.
func viewRow(inv *Invoice, setID *[32]byte, hold time.Duration) *invfsm.Row {
	row := &invfsm.Row{
		State:       fsmInvoiceState(inv.State),
		Hold:        inv.HodlInvoice,
		Amp:         inv.IsAMP(),
		Blinded:     inv.IsBlinded(),
		HasPreimage: inv.Terms.PaymentPreimage != nil,
		Value:       uint64(inv.Terms.Value),
		CltvDelta:   uint64(max(inv.Terms.FinalCltvDelta, 0)),
		Htlcs:       make([]invfsm.Htlc, 0, len(inv.Htlcs)),
	}
	if inv.Terms.Features != nil {
		row.NeedsAddr = inv.Terms.Features.RequiresFeature(
			lnwire.PaymentAddrRequired,
		)
	}

	expiry := inv.Terms.Expiry
	if expiry == 0 {
		expiry = zpay32.DefaultInvoiceExpiry
	}
	row.ExpiresAt = fsmTime(inv.CreationDate.Add(expiry))
	row.ForceExpiry = len(inv.PaymentRequest) == 0

	for _, state := range inv.AMPState {
		row.SetSettle = max(row.SetSettle, state.SettleIndex)
	}

	// An AMP invoice with a settled set can't be canceled anymore.
	if row.SetSettle > 0 {
		row.ExpiresAt = 0
	}

	for _, key := range slices.SortedFunc(
		maps.Keys(inv.Htlcs), compareKeys,
	) {
		htlc := inv.Htlcs[key]
		row.Htlcs = append(row.Htlcs, invfsm.Htlc{
			Key:          fsmKey(key),
			State:        fsmHtlcState(htlc.State),
			Mine:         htlc.IsInHTLCSet(setID),
			Amt:          uint64(htlc.Amt),
			Total:        uint64(htlc.MppTotalAmt),
			Expiry:       uint64(htlc.Expiry),
			AcceptHeight: uint64(htlc.AcceptHeight),
			Deadline:     fsmTime(htlc.AcceptTime.Add(hold)),
		})
	}

	return row
}

// viewPayment returns what the core reads of an HTLC that pays the invoice.
func viewPayment(ctx *invoiceUpdateCtx, inv *Invoice,
	cancelSet bool) invfsm.Payment {

	p := invfsm.Payment{
		Key:         fsmKey(ctx.circuitKey),
		Set:         ctx.mpp != nil || ctx.pathID != nil,
		Amp:         ctx.amp != nil,
		Keysend:     isValidKeySend(ctx),
		CancelSet:   cancelSet,
		Amt:         uint64(ctx.amtPaid),
		Expiry:      uint64(ctx.expiry),
		Height:      uint64(max(ctx.currentHeight, 0)),
		RejectDelta: uint64(max(ctx.finalCltvRejectDelta, 0)),
	}

	addr := inv.Terms.PaymentAddr
	switch {
	case ctx.mpp != nil:
		mppAddr := ctx.mpp.PaymentAddr()
		p.Total = uint64(ctx.mpp.TotalMsat())
		p.AddrOk = bytes.Equal(mppAddr[:], addr[:])

	case ctx.pathID != nil:
		p.Total = uint64(ctx.totalAmtMsat)
		p.AddrOk = bytes.Equal(ctx.pathID[:], addr[:])
	}

	// An AMP record without an MPP record is not a part of a set, also when
	// there is a path id.
	if ctx.amp != nil {
		p.Set = ctx.mpp != nil
		p.BlankSetID = ctx.amp.SetID() == BlankPayAddr
	}

	return p
}

// failResults maps the reasons of the core to the results that links know.
var failResults = map[invfsm.Reason]FailResolutionResult{
	invfsm.ReasonRecorded:      ResultReplayToCanceled,
	invfsm.ReasonNotFound:      ResultInvoiceNotFound,
	invfsm.ReasonNotOpen:       ResultInvoiceNotOpen,
	invfsm.ReasonCanceled:      ResultCanceled,
	invfsm.ReasonWasCanceled:   ResultInvoiceAlreadyCanceled,
	invfsm.ReasonSettled:       ResultInvoiceAlreadySettled,
	invfsm.ReasonTimeout:       ResultMppTimeout,
	invfsm.ReasonExternal:      ExternalValidationFailed,
	invfsm.ReasonAmpError:      ResultAmpError,
	invfsm.ReasonAmpShares:     ResultAmpReconstruction,
	invfsm.ReasonType:          ResultHtlcInvoiceTypeMismatch,
	invfsm.ReasonAddress:       ResultAddressMismatch,
	invfsm.ReasonAmount:        ResultAmountTooLow,
	invfsm.ReasonTotalLow:      ResultHtlcSetTotalTooLow,
	invfsm.ReasonTotalMismatch: ResultHtlcSetTotalMismatch,
	invfsm.ReasonMppInProgress: ResultMppInProgress,
	invfsm.ReasonExpiry:        ResultExpiryTooSoon,
	invfsm.ReasonSetExpiry:     ResultHtlcSetExpiryTooSoon,
}

// failResult returns the result for a reason. A held HTLC whose reason is not
// known was canceled.
func failResult(why invfsm.Reason) FailResolutionResult {
	if result, ok := failResults[why]; ok {
		return result
	}

	return ResultCanceled
}
