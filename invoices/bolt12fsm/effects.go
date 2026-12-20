package bolt12fsm

import "fmt"

// Environment is the read-only data of the state machine of a payment hash:
// values fixed for its life, such as the hash itself or configuration. A
// transition may read it, but it holds plain values only and has no method
// other than Name, so no transition can reach the world through it.
// Everything else the states need from the world comes in as an event, and
// everything they want done goes out as an Effect in the outbox of their
// transition.
type Environment struct {
	// Hash is the payment hash of the state machine.
	Hash [32]byte
}

// Name names the environment, as protofsm.Environment requires.
func (e Environment) Name() string {
	return fmt.Sprintf("bolt12fsm-%x", e.Hash[:])
}

// Effect is an outbox event of the state machine: something the caller that
// applied the event must do. A query asks for a fact the states do not own;
// the transition that emits it goes to a waiting state, and the caller feeds
// the answer back as the next event. A command changes the world and has no
// answer. A transition emits at most one query, as its last effect.
//
// The invoice registry executes the effects against the store, the update
// logic, the links, the MPP timers and the invoice clients; the test world
// executes the same effects against its model.
type Effect interface {
	// effectSealed seals the set of effects to this package.
	effectSealed()
}

// LookupReference is a query for the row of the arriving HTLC's invoice
// reference. It is answered by RowLookedUp.
type LookupReference struct {
	// Key is the arriving HTLC.
	Key HtlcKey
}

// LookupByHash is a query for the row under the payment hash. It is answered
// by RowLookedUp.
type LookupByHash struct{}

// Rebuild is a query for the rebuild of the invoice from the HTLC's
// envelope. It is answered by Rebuilt.
type Rebuild struct {
	// Key is the arriving HTLC.
	Key HtlcKey
}

// Evaluate is a query for the generic update of the request on a copy of the
// base: the memory set, whose records are Set, or the rebuilt invoice. It is
// answered by Evaluated.
type Evaluate struct {
	// Key is the HTLC of the request. It is zero for a cancel.
	Key HtlcKey

	// Base is the invoice the update runs on.
	Base Base

	// Set are the records of the memory set for BaseMemory.
	Set []Htlc
}

// WriteRow is a query for the write of the evaluated invoice, whose records
// are Htlcs, as the row of the hash. It is answered by Written.
type WriteRow struct {
	// Key is the HTLC of the request. It is zero for a cancel.
	Key HtlcKey

	// Contract is the contract of the evaluated invoice.
	Contract Contract

	// Htlcs are the records of the evaluated invoice.
	Htlcs []Htlc
}

// KeepSet stores the evaluated invoice, whose records are Htlcs, as the
// memory set.
type KeepSet struct {
	// Htlcs are the records of the evaluated invoice.
	Htlcs []Htlc
}

// DeleteSet deletes the memory set.
type DeleteSet struct{}

// FailHtlc fails an HTLC.
type FailHtlc struct {
	// Key is the HTLC that fails.
	Key HtlcKey

	// Code is its fail result.
	Code FailCode

	// Current reports that Key is the HTLC of the request, whose outcome
	// is the answer to the request.
	Current bool

	// SetEnd reports that the fail ends a held HTLC of a memory set that
	// goes without a row that resolves it: a set dropped next to a row of
	// another invoice, or handed over to its own canceled row.
	SetEnd bool
}

// SettleHtlc settles an HTLC with the preimage.
type SettleHtlc struct {
	// Key is the HTLC that settles.
	Key HtlcKey

	// Current reports that Key is the HTLC of the request.
	Current bool
}

// HoldHtlc holds the HTLC of the request until its outcome.
type HoldHtlc struct {
	// Key is the HTLC of the request.
	Key HtlcKey
}

// StartTimer starts the MPP timer of a held HTLC.
type StartTimer struct {
	// Key is the held HTLC.
	Key HtlcKey
}

// Proceed hands the arriving HTLC to the generic pipeline on the base.
type Proceed struct {
	// Key is the arriving HTLC.
	Key HtlcKey

	// Base is the invoice the pipeline continues with.
	Base Base
}

// UseRow hands the request to the row path: it runs on the store, outside
// the set.
type UseRow struct {
	// Key is the HTLC of the request, or zero.
	Key HtlcKey
}

// NotifyOpen sends the Open event of the new row.
type NotifyOpen struct{}

// NotifyClients sends the updated invoice to invoice clients.
type NotifyClients struct{}

// ReturnError returns an error to the caller of the request.
type ReturnError struct {
	// Key is the HTLC of the request, or zero.
	Key HtlcKey

	// Cause says why the error goes to the caller.
	Cause Cause
}

func (LookupReference) effectSealed() {}
func (LookupByHash) effectSealed()    {}
func (Rebuild) effectSealed()         {}
func (Evaluate) effectSealed()        {}
func (WriteRow) effectSealed()        {}
func (KeepSet) effectSealed()         {}
func (DeleteSet) effectSealed()       {}
func (FailHtlc) effectSealed()        {}
func (SettleHtlc) effectSealed()      {}
func (HoldHtlc) effectSealed()        {}
func (StartTimer) effectSealed()      {}
func (Proceed) effectSealed()         {}
func (UseRow) effectSealed()          {}
func (NotifyOpen) effectSealed()      {}
func (NotifyClients) effectSealed()   {}
func (ReturnError) effectSealed()     {}

// IsQuery reports whether e is a query, whose answer the caller feeds back
// as the next event.
func IsQuery(e Effect) bool {
	switch e.(type) {
	case LookupReference, LookupByHash, Rebuild, Evaluate, WriteRow:
		return true
	}

	return false
}
