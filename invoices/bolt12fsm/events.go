package bolt12fsm

// Event is an input of the state machine. Requests come from the invoice
// registry; answers are the results of the query effects, which the caller
// feeds back as the next event, for the waiting state to apply.
type Event interface {
	// eventSealed seals the set of events to this package.
	eventSealed()
}

// HtlcArrived is an HTLC under the hash, before any lookup. A replay by the
// link is the same event.
type HtlcArrived struct {
	// Key is the HTLC.
	Key HtlcKey

	// Material reports that the HTLC carries an invoice envelope and a
	// path id and that the caller can rebuild invoices.
	Material bool

	// RefHasHash reports that the HTLC's invoice reference has a payment
	// hash.
	RefHasHash bool

	// Spontaneous reports that the caller made a new spontaneous
	// invoice for the HTLC.
	Spontaneous bool
}

// HtlcUpdate asks to update the set with the HTLC after the generic checks
// passed.
type HtlcUpdate struct {
	// Key is the HTLC.
	Key HtlcKey

	// Rebuilt reports that the caller holds a rebuilt invoice for
	// the HTLC.
	Rebuilt bool
}

// TimerFired is the MPP timer of a held HTLC.
type TimerFired struct {
	// Key is the HTLC of the timer.
	Key HtlcKey
}

// CancelRequested is a cancel of the invoice of the hash.
type CancelRequested struct{}

// SpontaneousInvoice is a spontaneous AMP HTLC under the hash that would make
// a new invoice. The invoice is stored under its own row key, not under the
// hash; the event asks whether a memory set holds the hash.
type SpontaneousInvoice struct {
	// Key is the HTLC that would make the invoice.
	Key HtlcKey
}

// AddInvoice is a new invoice row under the hash, added through the
// registry, that asks whether the hash is free.
type AddInvoice struct{}

// ForeignRowFound reports that the reference lookup of an arriving HTLC found
// a row of another invoice under the hash. It is the arrival lookup that
// LookupEquivocation answers, made by the registry itself.
type ForeignRowFound struct {
	// Key is the arriving HTLC.
	Key HtlcKey
}

// Restart is a restart of the node. Memory sets do not survive it.
type Restart struct{}

// RowLookedUp is the answer of a row lookup.
type RowLookedUp struct {
	// Lookup is the result of the lookup.
	Lookup LookupResult

	// Own reports, for a lookup by payment hash, that the row is the
	// BOLT 12 row of this set.
	Own bool

	// Contract is the contract of the own row.
	Contract Contract
}

// Rebuilt is the answer of a rebuild.
type Rebuilt struct {
	// OK reports that the envelope is authentic and that the offer and
	// the invoice still take payments.
	OK bool
}

// Evaluated is the answer of the generic update evaluation.
type Evaluated struct {
	// Err reports that the evaluation returned an error.
	Err bool

	// Contract and Htlcs are the evaluated invoice.
	Contract Contract
	Htlcs    []Htlc

	// Verdict is the evaluated verdict for the HTLC of the request.
	Verdict Verdict
}

// Written is the answer of the write of a set's row.
type Written struct {
	// Write is the result of the write.
	Write WriteResult
}

func (HtlcArrived) eventSealed()        {}
func (HtlcUpdate) eventSealed()         {}
func (TimerFired) eventSealed()         {}
func (CancelRequested) eventSealed()    {}
func (SpontaneousInvoice) eventSealed() {}
func (AddInvoice) eventSealed()         {}
func (ForeignRowFound) eventSealed()    {}
func (Restart) eventSealed()            {}
func (RowLookedUp) eventSealed()        {}
func (Rebuilt) eventSealed()            {}
func (Evaluated) eventSealed()          {}
func (Written) eventSealed()            {}
