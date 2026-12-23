package invfsm

// Act is what a rule does to an invoice.
type Act uint64

const (
	// ActNone leaves the invoice as it is.
	ActNone Act = 0

	// ActJoin records the HTLC, and leaves the state of the invoice. On an
	// open or accepted invoice the HTLC is held. On an invoice that
	// released its preimage, the HTLC is released too.
	ActJoin Act = 1

	// ActAccept records the HTLC, which completes the set of a hold
	// invoice.
	ActAccept Act = 2

	// ActRelease records the HTLC, which completes its set, and releases
	// the preimages of the set.
	ActRelease Act = 3

	// ActCancelSet cancels the accepted HTLCs of the set. The invoice
	// stays open.
	ActCancelSet Act = 4

	// ActCancelHtlc cancels one accepted HTLC. The invoice stays open.
	ActCancelHtlc Act = 5

	// ActCancelInvoice cancels the invoice and its accepted HTLCs.
	ActCancelInvoice Act = 6

	// ActSettle releases the preimage of an accepted invoice.
	ActSettle Act = 7

	// ActFinalize records the final outcome of one HTLC.
	ActFinalize Act = 8
)

// Reason tells why an HTLC failed, or why a request was refused.
type Reason uint64

const (
	// ReasonNone is the reason of a decision that refuses nothing.
	ReasonNone Reason = 0

	// ReasonRecorded means that the invoice has a record of the HTLC, which
	// is the answer.
	ReasonRecorded Reason = 1

	// ReasonNotFound means that no invoice takes the HTLC.
	ReasonNotFound Reason = 2

	// ReasonStillOpen means that the invoice has no complete set.
	ReasonStillOpen Reason = 3

	// ReasonNotOpen means that the invoice takes no more HTLCs.
	ReasonNotOpen Reason = 4

	// ReasonCanceled means that the request canceled the invoice.
	ReasonCanceled Reason = 5

	// ReasonSettled means that the preimage was released before.
	ReasonSettled Reason = 6

	// ReasonTimeout means that the set didn't complete in time.
	ReasonTimeout Reason = 7

	// ReasonExternal means that the interceptor canceled the set.
	ReasonExternal Reason = 8

	// ReasonAmpError means that the AMP record is not usable.
	ReasonAmpError Reason = 9

	// ReasonAmpShares means that the shares of an AMP set don't add up to
	// its payment hashes.
	ReasonAmpShares Reason = 10

	// ReasonType means that the HTLC doesn't fit the type of the invoice.
	ReasonType Reason = 11

	// ReasonAddress means that the payment address is wrong or missing.
	ReasonAddress Reason = 12

	// ReasonAmount means that the HTLC pays less than the invoice asks.
	ReasonAmount Reason = 13

	// ReasonTotalLow means that the total of the set is less than the
	// invoice asks.
	ReasonTotalLow Reason = 14

	// ReasonTotalMismatch means that the HTLCs of a set declare different
	// totals.
	ReasonTotalMismatch Reason = 15

	// ReasonMppInProgress means that an MPP set is being collected.
	ReasonMppInProgress Reason = 16

	// ReasonExpiry means that the HTLC times out too soon.
	ReasonExpiry Reason = 17

	// ReasonSetExpiry means that another HTLC of the set times out too
	// soon.
	ReasonSetExpiry Reason = 18

	// ReasonWasCanceled means that the invoice was canceled before the
	// request.
	ReasonWasCanceled Reason = 19
)

// Decision is what a rule decided.
type Decision struct {
	// Act is what happens to the invoice.
	Act Act

	// Why is the reason of a fail or a refusal.
	Why Reason
}

// refuse is a decision that changes nothing.
func refuse(why Reason) Decision {
	return Decision{Act: ActNone, Why: why}
}

// Payment is a fresh HTLC that pays an invoice.
type Payment struct {
	// Key names the HTLC.
	Key HtlcKey

	// Set is true if the HTLC has an MPP record or a path id, and so names
	// the set that it is a part of.
	Set bool

	// Amp is true if the HTLC has an AMP record.
	Amp bool

	// BlankSetID is true if the set id of the AMP record is all zero.
	BlankSetID bool

	// AddrOk is true if the payment address or path id is the one of the
	// invoice.
	AddrOk bool

	// Keysend is true if the HTLC carries the preimage of its hash.
	Keysend bool

	// CancelSet is true if the interceptor asked to cancel the set.
	CancelSet bool

	// Amt is the amount of the HTLC.
	Amt uint64

	// Total is the declared total of the set.
	Total uint64

	// Expiry is the height at which the HTLC times out.
	Expiry uint64

	// Height is the current height.
	Height uint64

	// RejectDelta is the number of blocks that we need before the expiry
	// of an HTLC to accept it.
	RejectDelta uint64
}

// DecidePay decides on a fresh HTLC. The interceptor was asked before.
func DecidePay(r *Row, p Payment) Decision {
	// The invoice can have changed since it was looked at.
	_, recorded := r.Find(p.Key)
	if recorded {
		return refuse(ReasonRecorded)
	}

	if p.CancelSet {
		if r.State != InvoiceOpen {
			return refuse(ReasonNotOpen)
		}

		return Decision{Act: ActCancelSet, Why: ReasonExternal}
	}

	// An AMP record only has a meaning next to an MPP record.
	if p.Amp && !p.Set {
		return refuse(ReasonAmpError)
	}

	if p.Set {
		return decideSet(r, p)
	}

	return decideSingle(r, p)
}

// decideSet decides on an HTLC that is a part of a set.
func decideSet(r *Row, p Payment) Decision {
	if r.Amp != p.Amp {
		return refuse(ReasonType)
	}

	// The state comes before the address, so that a probe learns the same
	// from an invoice that is paid and from one that isn't.
	if r.State != InvoiceOpen {
		return refuse(ReasonNotOpen)
	}
	if !p.AddrOk {
		return refuse(ReasonAddress)
	}
	if p.Total == 0 || p.Total < r.Value {
		return refuse(ReasonTotalLow)
	}

	// An AMP invoice stays open when a set of it settles.
	if setHas(r.Htlcs, HtlcSettled) {
		return refuse(ReasonNotOpen)
	}
	if !sameTotal(r.Htlcs, p.Total) {
		return refuse(ReasonTotalMismatch)
	}

	low := minExpiry(r, p)
	if p.Expiry < low {
		return refuse(ReasonExpiry)
	}

	complete := setAmt(r.Htlcs)+p.Amt >= p.Total

	// An HTLC that was fine when it was accepted can be too close to its
	// expiry by the time that the set is complete.
	if complete && !allExpireAfter(r.Htlcs, low) {
		return Decision{Act: ActCancelSet, Why: ReasonSetExpiry}
	}
	if p.Amp && p.BlankSetID {
		return refuse(ReasonAmpError)
	}
	if !complete {
		return Decision{Act: ActJoin}
	}
	if r.Hold {
		return Decision{Act: ActAccept}
	}
	if !r.Amp && !r.HasPreimage {
		return refuse(ReasonType)
	}

	return Decision{Act: ActRelease}
}

// decideSingle decides on an HTLC that pays alone: a keysend payment, or a
// payment to an old invoice that doesn't ask for a payment address.
func decideSingle(r *Row, p Payment) Decision {
	// The path id is what authorizes a payment to a blinded invoice, and
	// this HTLC has none.
	if r.Amp || r.Blinded {
		return refuse(ReasonType)
	}
	if r.State == InvoiceCanceled {
		return refuse(ReasonWasCanceled)
	}
	if p.Amt < r.Value {
		return refuse(ReasonAmount)
	}
	if r.NeedsAddr && !p.Keysend {
		return refuse(ReasonAddress)
	}
	if collecting(r.Htlcs) {
		return refuse(ReasonMppInProgress)
	}
	if p.Expiry < minExpiry(r, p) {
		return refuse(ReasonExpiry)
	}

	// A second payment follows the first one.
	if r.State == InvoiceAccepted {
		return Decision{Act: ActJoin}
	}
	if r.State == InvoiceOpen && r.Hold {
		return Decision{Act: ActAccept}
	}
	if !r.HasPreimage {
		return refuse(ReasonType)
	}
	if r.State != InvoiceOpen {
		return Decision{Act: ActJoin}
	}

	return Decision{Act: ActRelease}
}

// minExpiry returns the lowest expiry height at which an HTLC is accepted.
func minExpiry(r *Row, p Payment) uint64 {
	if p.RejectDelta < r.CltvDelta {
		return p.Height + r.CltvDelta
	}

	return p.Height + p.RejectDelta
}

// setHas returns true if an HTLC of the set has the state.
func setHas(htlcs []Htlc, state HtlcState) bool {
	for _, h := range htlcs {
		if h.Mine && h.State == state {
			return true
		}
	}

	return false
}

// sameTotal returns true if the accepted HTLCs of the set declare the total.
func sameTotal(htlcs []Htlc, total uint64) bool {
	for _, h := range htlcs {
		if h.Mine && h.State == HtlcAccepted && h.Total != total {
			return false
		}
	}

	return true
}

// setAmt returns the sum of the accepted HTLCs of the set.
func setAmt(htlcs []Htlc) uint64 {
	var sum uint64
	for _, h := range htlcs {
		if h.Mine && h.State == HtlcAccepted {
			sum += h.Amt
		}
	}

	return sum
}

// allExpireAfter returns true if no accepted HTLC of the set times out below
// the height.
func allExpireAfter(htlcs []Htlc, low uint64) bool {
	for _, h := range htlcs {
		if h.Mine && h.State == HtlcAccepted && h.Expiry < low {
			return false
		}
	}

	return true
}

// collecting returns true if an MPP set waits for more HTLCs.
func collecting(htlcs []Htlc) bool {
	for _, h := range htlcs {
		if h.State == HtlcAccepted && h.Total > 0 {
			return true
		}
	}

	return false
}

// DecideSettle decides on the release of a hold invoice by the user.
func DecideSettle(r *Row) Decision {
	if r.State == InvoiceOpen {
		return refuse(ReasonStillOpen)
	}
	if r.State == InvoiceCanceled {
		return refuse(ReasonWasCanceled)
	}
	if r.State != InvoiceAccepted {
		return refuse(ReasonSettled)
	}

	return Decision{Act: ActSettle}
}

// DecideCancel decides on the cancel of an invoice. An accepted invoice is
// only canceled by force.
func DecideCancel(r *Row, force bool) Decision {
	if r.State == InvoiceCanceled {
		return refuse(ReasonWasCanceled)
	}
	if r.State == InvoicePending || r.State == InvoiceSettled {
		return refuse(ReasonSettled)
	}
	if r.State == InvoiceAccepted && !force {
		return refuse(ReasonNone)
	}

	// An AMP invoice stays open when a set of it settles. The store keeps
	// such an invoice, since a canceled invoice has no settled HTLC.
	if released(r.Htlcs) {
		return refuse(ReasonSettled)
	}

	return Decision{Act: ActCancelInvoice, Why: ReasonCanceled}
}

// released returns true if the preimage of an HTLC was let go.
func released(htlcs []Htlc) bool {
	for _, h := range htlcs {
		if h.State.Released() {
			return true
		}
	}

	return false
}

// DecideTimeout decides on an HTLC whose MPP timer ended.
func DecideTimeout(r *Row, key HtlcKey) Decision {
	h, ok := r.Find(key)
	if r.State != InvoiceOpen || !ok || h.State != HtlcAccepted {
		return refuse(ReasonNone)
	}

	return Decision{Act: ActCancelHtlc, Why: ReasonTimeout}
}

// DecideExpire decides on an HTLC that timed out on chain. If it was not
// released before, then it can't be released after this.
func DecideExpire(r *Row, key HtlcKey) Decision {
	h, ok := r.Find(key)
	if !ok || h.State != HtlcAccepted {
		return refuse(ReasonNone)
	}

	// The set of an accepted invoice is complete, and the user can settle
	// it at any time. Without this HTLC it is no longer worth its price.
	if r.State == InvoiceAccepted {
		return Decision{Act: ActCancelInvoice, Why: ReasonExpiry}
	}

	return Decision{Act: ActCancelHtlc, Why: ReasonExpiry}
}

// DecideOutcome decides on the final outcome of an HTLC.
func DecideOutcome(r *Row, key HtlcKey) Decision {
	h, ok := r.Find(key)
	if !ok || h.State != HtlcPending {
		return refuse(ReasonNone)
	}

	return Decision{Act: ActFinalize}
}
