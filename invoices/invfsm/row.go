package invfsm

// HtlcKey names an HTLC. It is the circuit key: the short channel id of the
// incoming channel and the index of the HTLC on it.
type HtlcKey struct {
	// Chan is the short channel id as an integer.
	Chan uint64

	// Index is the index of the HTLC on the channel.
	Index uint64
}

// HtlcState is the state of the record of an HTLC.
type HtlcState uint64

const (
	// HtlcAccepted is an HTLC that is held.
	HtlcAccepted HtlcState = 1

	// HtlcPending is an HTLC whose preimage was released, and whose final
	// outcome is not known yet.
	HtlcPending HtlcState = 2

	// HtlcSettled is an HTLC whose settle is final.
	HtlcSettled HtlcState = 3

	// HtlcCanceled is an HTLC that was failed.
	HtlcCanceled HtlcState = 4

	// HtlcLost is an HTLC whose preimage was released, and that did not
	// settle.
	HtlcLost HtlcState = 5
)

// Released returns true if the preimage of the HTLC was let go, and the HTLC
// may still pay us.
func (s HtlcState) Released() bool {
	return s == HtlcPending || s == HtlcSettled
}

// Disclosed returns true if the preimage of the HTLC was let go, whether the
// HTLC still pays us or not.
func (s HtlcState) Disclosed() bool {
	return s.Released() || s == HtlcLost
}

// InvoiceState is the state of an invoice.
type InvoiceState uint64

const (
	// InvoiceOpen is an invoice that takes HTLCs.
	InvoiceOpen InvoiceState = 1

	// InvoiceAccepted is a hold invoice with a complete set.
	InvoiceAccepted InvoiceState = 2

	// InvoicePending is an invoice whose preimage was released, and that
	// waits for the final outcome of its HTLCs.
	InvoicePending InvoiceState = 3

	// InvoiceSettled is an invoice whose set is final.
	InvoiceSettled InvoiceState = 4

	// InvoiceCanceled is an invoice that can't be paid.
	InvoiceCanceled InvoiceState = 5
)

// Htlc is the record of an HTLC on an invoice.
type Htlc struct {
	// Key names the HTLC.
	Key HtlcKey

	// State is the recorded state.
	State HtlcState

	// Mine is true if the HTLC is in the set that a request is about. For
	// an invoice that isn't AMP, that is every HTLC.
	Mine bool

	// Amt is the amount of the HTLC.
	Amt uint64

	// Total is the total of the set that the HTLC declared. It is zero
	// for an HTLC without an MPP record or path id.
	Total uint64

	// Expiry is the height at which the HTLC times out.
	Expiry uint64

	// AcceptHeight is the height at which the HTLC was accepted.
	AcceptHeight uint64

	// Deadline is the time at which the MPP timer of the HTLC ends.
	Deadline uint64
}

// Row is what the rules and the entry states read of an invoice.
type Row struct {
	// State is the state of the invoice.
	State InvoiceState

	// Hold is true if only the user can release the preimage.
	Hold bool

	// Amp is true for an AMP invoice.
	Amp bool

	// Blinded is true for a BOLT 11 invoice with blinded paths.
	Blinded bool

	// NeedsAddr is true if the invoice requires a payment address.
	NeedsAddr bool

	// HasPreimage is true if the invoice knows its preimage.
	HasPreimage bool

	// Value is the amount of the invoice. Zero takes any amount.
	Value uint64

	// CltvDelta is the final CLTV delta that the invoice asks for.
	CltvDelta uint64

	// ExpiresAt is the time at which the invoice expires, and zero if it
	// does not expire.
	ExpiresAt uint64

	// ForceExpiry is true if the expiry time also ends an accepted
	// invoice.
	ForceExpiry bool

	// SetSettle is the highest settle index of the AMP sets.
	SetSettle uint64

	// Partial is true if the row holds the HTLCs of one AMP set only.
	Partial bool

	// Htlcs are the records.
	Htlcs []Htlc
}

// Find returns the record of the HTLC, and whether the row has one.
func (r *Row) Find(key HtlcKey) (Htlc, bool) {
	for _, h := range r.Htlcs {
		if h.Key == key {
			return h, true
		}
	}

	return Htlc{}, false
}

// MinExpiry returns the lowest expiry height of the accepted HTLCs, or zero if
// there are none.
func (r *Row) MinExpiry() uint64 {
	var low uint64
	for _, h := range r.Htlcs {
		if h.State != HtlcAccepted {
			continue
		}

		if low == 0 || h.Expiry < low {
			low = h.Expiry
		}
	}

	return low
}

// Disclosed returns true if the preimage of any HTLC was let go.
func (r *Row) Disclosed() bool {
	for _, h := range r.Htlcs {
		if h.State.Disclosed() {
			return true
		}
	}

	return false
}
