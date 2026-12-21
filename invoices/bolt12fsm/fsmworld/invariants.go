package fsmworld

import (
	"fmt"
	"reflect"

	fsm "github.com/lightningnetwork/lnd/invoices/bolt12fsm"
	"github.com/lightningnetwork/lnd/protofsm"
)

// The invariants below are stated over the core's transitions, the effects
// of their outboxes, and the world. None of them names a scenario: each is a
// rule about every transition or every trace.
//
// Step invariants, checked after every protofsm transition with the effects
// of its outbox, as data:
//
//   - protocol: a transition emits no internal or daemon events and at most
//     one query, as the last effect of its outbox; one with a query goes to
//     a waiting state, one without to an idle state. A request ends within
//     a bound and queues at most one follow-up.
//   - shape: the next state keeps the state shape (fsm.WellFormed).
//   - error: ReturnError with CauseStore only answers a store fault (a
//     lookup or write fault); CauseUpdate only answers the evaluation or a
//     lookup; CauseForeign only answers a cancel; CauseHashHeld only
//     answers a registry add on a memory set. A transition never fails.
//   - settle: SettleHtlc only follows an acknowledged row write.
//   - foreign: a transition that observes a row of another invoice under
//     the hash (equivocation on arrival, a foreign row by hash, a duplicate
//     write) ends with no memory set. A spontaneous AMP invoice is never
//     such a row: it is stored under AMPRowKey of its payment address.
//   - auth: an HTLC whose rebuild cannot succeed (forged, or without
//     envelope) is never held or settled by the core.
//   - busy: a serial caller never gets ErrBusy.
//
// Request invariants, checked when a request ends:
//
//   - set: the memory set that the KeepSet and DeleteSet effects describe,
//     which the world evaluates and the registry keeps, is the one the
//     state holds, and a DeleteSet deletes a set that exists.
//
// World invariants, checked after every Action:
//
//   - outcome: a link that got an outcome never gets another one.
//   - agreement: an HTLC that the own row records as settled is never failed
//     at its link, and one the row records as canceled is never settled.
//   - row: a memory set next to its own row exists only after a write whose
//     acknowledgement was lost.
//
// Action invariants, checked around every Action:
//
//   - hold: an HTLC, a timer or a registry add never gives the hash of a
//     live memory set to another invoice; only a write outside the
//     registry can. No spontaneous AMP invoice is made for an HTLC under
//     the hash of a live memory set. Such an invoice is stored under
//     AMPRowKey of its payment address and would not take the hash, but
//     the registry refuses the HTLC so that it is never taken for a
//     payment of the set.
//   - cancel: a cancel of a memory set fails only after a store fault, a
//     foreign row, or when the own row already released the preimage.
//
// Liveness, checked at the end of a trace after a fair drain (every armed
// timer fires, every errored link replays, no new faults):
//
//   - every HTLC the core is responsible for has an outcome at its link.

// isIdle reports whether s is an idle state.
func isIdle(s fsm.State) bool {
	switch s.(type) {
	case *fsm.NoSet, *fsm.Holding:
		return true
	}

	return false
}

// holdsSetAfter reports whether s keeps a memory set: an idle state with one,
// or a waiting state whose request started from one.
func holdsSetAfter(s fsm.State) bool {
	switch st := s.(type) {
	case *fsm.Holding:
		return true

	case *fsm.AwaitingArrival:
		return st.HtlcSet.Held

	case *fsm.AwaitingRebuild:
		return st.HtlcSet.Held

	case *fsm.AwaitingRow:
		return st.HtlcSet.Held

	case *fsm.AwaitingEvaluation:
		return st.HtlcSet.Held

	case *fsm.AwaitingWrite:
		return st.HtlcSet.Held
	}

	return false
}

// checkProtocol checks that a transition emits what the protocol of the
// state machine says, and returns its outbox.
func (w *World) checkProtocol(ev fsm.Event, tr *fsm.Transition) []fsm.Effect {
	var outbox []fsm.Effect
	tr.NewEvents.WhenSome(func(e protofsm.EmittedEvent[fsm.Event,
		fsm.Effect]) {

		outbox = e.Outbox
		if len(e.InternalEvent) > 0 {
			w.violatef("protocol: %T emits internal events %+v",
				ev, e.InternalEvent)
		}
		if len(e.ExternalEvents) > 0 {
			w.violatef("protocol: %T emits daemon events", ev)
		}
	})

	var queries int
	for _, e := range outbox {
		if fsm.IsQuery(e) {
			queries++
		}
	}

	switch {
	case queries > 1:
		w.violatef("protocol: %T emits %d queries", ev, queries)

	case queries == 1:
		if last := outbox[len(outbox)-1]; !fsm.IsQuery(last) {
			w.violatef("protocol: %T emits %T after its query",
				ev, last)
		}
		if isIdle(tr.NextState) {
			w.violatef("protocol: %T leads to idle state %v "+
				"with a query", ev, tr.NextState)
		}

	default:
		if !isIdle(tr.NextState) {
			w.violatef("protocol: %T leads to waiting state %v "+
				"without a query", ev, tr.NextState)
		}
	}

	return outbox
}

// checkStep checks the step invariants of one transition.
func (w *World) checkStep(from fsm.State, ev fsm.Event, tr *fsm.Transition,
	o origin) {

	outbox := w.checkProtocol(ev, tr)

	next := tr.NextState
	if v := fsm.WellFormed(next); v != fsm.ViolationNone {
		w.violatef("shape: violation %d: state %v", v, next)
	}

	var storeFault, foreign, acked bool
	switch e := ev.(type) {
	case fsm.RowLookedUp:
		storeFault = e.Lookup == fsm.LookupFault

		switch from.(type) {
		case *fsm.AwaitingArrival:
			foreign = e.Lookup == fsm.LookupEquivocation

		case *fsm.AwaitingRow:
			foreign = e.Lookup == fsm.LookupRow && !e.Own
		}

	case fsm.Written:
		storeFault = e.Write == fsm.WriteFault
		acked = e.Write == fsm.WriteOK

		_, waiting := from.(*fsm.AwaitingWrite)
		foreign = waiting && e.Write == fsm.WriteDuplicate

	case fsm.ForeignRowFound:
		foreign = true
	}

	if foreign && holdsSetAfter(next) {
		w.violatef("foreign: memory set survives a foreign row "+
			"(event %+v)", ev)
	}

	for _, effect := range outbox {
		switch e := effect.(type) {
		case fsm.ReturnError:
			w.checkError(from, ev, e.Cause, storeFault, o)

		case fsm.SettleHtlc:
			if !acked {
				w.violatef("settle: HTLC %d settled on event "+
					"%+v without an acknowledged write",
					e.Key, ev)
			}

			if h := w.htlcs[e.Key]; h != nil &&
				h.kind != KindBolt12 {

				w.violatef("auth: %v HTLC %d settled", h.kind,
					e.Key)
			}

		case fsm.HoldHtlc:
			if h := w.htlcs[e.Key]; h != nil &&
				h.kind != KindBolt12 {

				w.violatef("auth: %v HTLC %d held", h.kind,
					e.Key)
			}
		}
	}
}

// checkError checks that an error goes to the caller only for its cause.
func (w *World) checkError(from fsm.State, ev fsm.Event, cause fsm.Cause,
	storeFault bool, o origin) {

	switch cause {
	case fsm.CauseStore:
		if !storeFault {
			w.violatef("error: store error without a store fault "+
				"(event %+v)", ev)
		}

	case fsm.CauseUpdate:
		_, evaluated := ev.(fsm.Evaluated)
		_, looked := ev.(fsm.RowLookedUp)
		if !evaluated && !looked {
			w.violatef("error: update error on event %+v", ev)
		}

	case fsm.CauseForeign:
		if !o.cancel {
			w.violatef("error: foreign error to a non-cancel "+
				"caller %+v", o)
		}

	case fsm.CauseHashHeld:
		if !o.add || !fsm.HoldsSet(from) {
			w.violatef("error: held hash error to %+v in state %v",
				o, from)
		}
	}
}

// checkSet checks, when a request ends, that the memory set the effects
// describe is the one the state holds.
func (w *World) checkSet() {
	holding, ok := w.core.(*fsm.Holding)
	switch {
	case ok != w.setHeld:
		w.violatef("set: effects keep a memory set: %v, state %v",
			w.setHeld, w.core)

	case ok && !reflect.DeepEqual(holding.Htlcs, w.set):
		w.violatef("set: effects keep %v, state %v", w.set, w.core)
	}
}

// CheckWorld checks the world invariants after an action.
func (w *World) CheckWorld() {
	for _, key := range w.keys {
		h := w.htlcs[key]
		if w.row != RowOwn {
			continue
		}

		switch fsm.StateOf(w.rowHtlcs, key) {
		case fsm.HtlcSettled:
			if h.status == LinkFailed {
				w.violatef("agreement: HTLC %d failed at its "+
					"link, settled in the row", key)
			}

		case fsm.HtlcCanceled:
			if h.status == LinkSettled {
				w.violatef("agreement: HTLC %d settled at its "+
					"link, canceled in the row", key)
			}
		}
	}

	if w.setHeld && w.row == RowOwn && !w.lostAckRow {
		w.violatef("row: memory set next to its own row without a " +
			"lost write acknowledgement")
	}
}

// CheckLive drains the world and checks liveness.
func (w *World) CheckLive() {
	if !w.Drain(32) {
		w.violatef("live: drain did not settle within its bound")
	}

	var desc []string
	for _, key := range w.Unresolved() {
		desc = append(desc, formatHtlc(key, w.htlcs[key]))
	}
	if len(desc) > 0 {
		w.violatef("live: HTLCs without an outcome after a fair "+
			"drain: %v", desc)
	}
}

// formatHtlc renders an HTLC for a violation.
func formatHtlc(key fsm.HtlcKey, h *whtlc) string {
	status := [...]string{
		"waiting", "held", "errored", "settled", "failed", "outside",
	}[h.status]

	return fmt.Sprintf("%d:%s/%v", key, status, h.kind)
}

// Run applies a trace, checking the world invariants after each action and
// liveness at the end.
func (w *World) Run(trace []Action) {
	for _, a := range trace {
		w.Apply(a)
		w.CheckWorld()
	}
	w.CheckLive()
	w.CheckWorld()
}
