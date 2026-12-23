// Package invfsm holds the decisions of the invoice registry as pure
// functions. It has three parts:
//
//   - The rules (DecidePay and the others in rules.go) decide what a request
//     does to one invoice row. The registry runs them inside the transaction
//     that updates the row.
//   - The states of an Entry decide which store calls a request makes, and what
//     the links and the clients hear after each of them.
//   - A Cursor decides which events a client gets.
//
// Nothing here reads a store, a clock or a lock, writes a log, or starts a
// goroutine. A state that needs a fact emits a query as its last effect, and
// takes the answer as its next event. To keep the package translatable by Goose
// it uses no maps, closures, panics, floats, or formatting, and it imports only
// errors, fn and protofsm. TestPuritySubset checks this.
//
// docs/invoice_registry_core.md describes the design.
package invfsm
