// Package bolt12fsm is the functional core of the BOLT 12 receive lifecycle
// of one payment hash, written as a protofsm state machine.
//
// The invoice registry rebuilds a BOLT 12 invoice from the envelope that each
// HTLC carries, and holds the HTLCs of an incomplete MPP set in memory (a
// memory set). The set gets an invoice row only when it releases the preimage
// or is canceled. The states of this package own every decision about that
// memory set: whether an HTLC joins it, replays against it, or fails; whether
// a row lookup or a write ends it; when the held HTLCs learn their outcome;
// and when a store error is returned to the caller. See
// docs/bolt12_receive_core.md for the design and the invariants.
//
// # States, events and effects
//
// Each state implements protofsm.State[Event, Effect, Environment]. NoSet and
// Holding are the idle states: a hash without a memory set, and one with a
// memory set. A request (HtlcArrived, HtlcUpdate, TimerFired,
// CancelRequested, SpontaneousInvoice, AddInvoice, ForeignRowFound) starts in
// an idle state.
//
// A transition is data in, data out: it returns the next state and an outbox
// of Effects, and makes no call. A query effect (LookupReference,
// LookupByHash, Rebuild, Evaluate, WriteRow) asks for a fact the states do
// not own; the transition that emits it goes to the waiting state that
// applies its answer (AwaitingArrival, AwaitingRebuild, AwaitingRow,
// AwaitingEvaluation or AwaitingWrite), and the caller feeds the answer
// (RowLookedUp, Rebuilt, Evaluated or Written) back as the next event. Every
// other effect is a command: keep or delete the memory set, resolve an HTLC,
// start a timer, hand the request to the row path, notify invoice clients,
// or return an error to the caller. The last transition of a request returns
// to an idle state.
//
// The caller is an interpreter of the effects. It applies an event with
// protofsm.ApplyEvents, executes the outbox in order, and applies the answer
// of a query as the next event, until a transition emits no query. The
// registry's actor of the hash interprets the effects against the store, the
// update logic, the links, the MPP timers and the invoice clients; the
// simulation world of package fsmworld interprets the same effects against a
// model.
//
// The generic invoice update logic (MPP accumulation, amount and CLTV checks,
// the interceptor) stays in the registry; its result enters as an Evaluated
// event, as a verdict.
//
// # Purity rules
//
// The package keeps to a small, mechanically checked subset of Go, so that
// it can be reasoned about one transition at a time:
//
//   - Imports are limited to protofsm, fn/v2, errors and fmt (for String
//     methods); fmt is used only to format values.
//   - Interfaces only for the protofsm form: the sealed Event and Effect
//     sets. The Environment is a struct of plain values (named types and
//     arrays of them) whose only method is Name: a transition may read it,
//     but cannot reach the world through it. No type parameters of its own,
//     function values or closures.
//   - No maps. Lookups are linear scans over slices, in slice order.
//   - No goroutines, channels, select, defer, panics, reflection or init
//     functions. The only package-level variables are sentinel errors.
//   - States are never mutated: a transition does not change its state or
//     event, and nothing changes a state after a transition returned it. A
//     next state may therefore share memory with its input. A stray answer
//     returns the same state, and the transition from Holding to a waiting
//     state keeps the HTLC records of the set. The slices of the effects
//     share no backing array with the input or with each other, so an
//     interpreter may keep them.
//
// TestPuritySubset checks these rules on the package source, so a violation
// fails go test.
package bolt12fsm
