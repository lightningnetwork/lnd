package invoices

import (
	"fmt"

	"github.com/lightningnetwork/lnd/invoices/invfsm"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
)

// acceptDesc returns the record of a fresh HTLC.
func acceptDesc(ctx *invoiceUpdateCtx) *HtlcAcceptDesc {
	// It makes no difference where the custom records came from, so they
	// share one field.
	records := lnwire.CustomRecords(
		ctx.customRecords,
	).MergedCopy(ctx.wireCustomRecords)

	desc := &HtlcAcceptDesc{
		Amt:           ctx.amtPaid,
		Expiry:        ctx.expiry,
		AcceptHeight:  ctx.currentHeight,
		CustomRecords: record.CustomSet(records),
	}

	switch {
	case ctx.mpp != nil:
		desc.MppTotalAmt = ctx.mpp.TotalMsat()

	case ctx.pathID != nil:
		desc.MppTotalAmt = ctx.totalAmtMsat
	}

	if ctx.amp != nil {
		desc.AMP = &InvoiceHtlcAMPData{
			Record: *ctx.amp,
			Hash:   ctx.hash,
		}
	}

	return desc
}

// describePay turns the decision on a fresh HTLC into an update of the
// invoice. The release of an AMP set also needs the shares of its HTLCs to add
// up. If they don't, then the set is canceled, and the returned decision says
// so.
func describePay(ctx *invoiceUpdateCtx, inv *Invoice,
	d invfsm.Decision) (*InvoiceUpdateDesc, invfsm.Decision, error) {

	setID := ctx.setID()
	update := &InvoiceUpdateDesc{
		UpdateType: AddHTLCsUpdate,
		AddHtlcs: map[CircuitKey]*HtlcAcceptDesc{
			ctx.circuitKey: acceptDesc(ctx),
		},
	}

	switch d.Act {
	case invfsm.ActNone:
		return nil, d, nil

	case invfsm.ActCancelSet:
		accepted := inv.HTLCSet(setID, HtlcStateAccepted)

		return cancelHtlcSetUpdate(accepted, setID), d, nil

	case invfsm.ActJoin:

	case invfsm.ActAccept:
		update.State = &InvoiceStateUpdateDesc{
			NewState: ContractAccepted,
		}

	case invfsm.ActRelease:
		if ctx.amp == nil {
			update.State = &InvoiceStateUpdateDesc{
				NewState: ContractPendingSettle,
				Preimage: inv.Terms.PaymentPreimage,
			}

			break
		}

		accepted := inv.HTLCSet(setID, HtlcStateAccepted)
		preimages, fail := reconstructAMPPreimages(ctx, accepted)
		if fail != nil {
			return cancelHtlcSetUpdate(accepted, setID),
				invfsm.Decision{
					Act: invfsm.ActCancelSet,
					Why: invfsm.ReasonAmpShares,
				}, nil
		}

		update.State = &InvoiceStateUpdateDesc{
			NewState:      ContractSettled,
			HTLCPreimages: preimages,
			SetID:         setID,
		}

	default:
		return nil, d, fmt.Errorf("unexpected act %d for htlc %v",
			d.Act, ctx.circuitKey)
	}

	return update, d, nil
}
