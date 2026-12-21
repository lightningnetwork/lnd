package fsmworld

import (
	"errors"
	"fmt"
	"strings"

	fsm "github.com/lightningnetwork/lnd/invoices/bolt12fsm"
	"github.com/lightningnetwork/lnd/protofsm"
)

// This file is the deterministic simulation world of the core: a model of
// everything the core does not own (the store row of the hash, the memory
// set, the links that carry the HTLCs, the MPP timers, the rebuild, the
// generic invoice update and the faults of the store), and an interpreter
// that applies each request to the state machine with protofsm.ApplyEvents,
// executes the effects of each outbox against the model and feeds the answer
// of a query back as the next event, as the registry's actor does against
// the real store. The world is not part of the core; the core sees it only
// through the events the world feeds it. Nothing here uses goroutines, a
// clock or a store, so a trace is a list of world actions and a
// counterexample replays exactly.

// HtlcKind is what an HTLC of the world carries.
type HtlcKind int

const (
	// KindBolt12 pays through the BOLT 12 blinded path with an authentic
	// envelope.
	KindBolt12 HtlcKind = iota

	// KindForged carries an envelope and a path id that do not
	// authenticate, so its rebuild fails.
	KindForged

	// KindPlain has no envelope and no path id; its reference is by hash.
	KindPlain

	// KindAMP is a spontaneous AMP HTLC under the hash; its reference is
	// by payment address. The invoice it makes is stored under AMPRowKey
	// of its own payment address, never under the hash.
	KindAMP
)

// String names the kind for traces.
func (k HtlcKind) String() string {
	return [...]string{"bolt12", "forged", "plain", "amp"}[k]
}

// LinkStatus is what the link of an HTLC knows.
type LinkStatus int

const (
	// LinkWaiting is an HTLC whose request is being served.
	LinkWaiting LinkStatus = iota

	// LinkHeld is an HTLC the registry holds; its link waits on the hodl
	// subscription.
	LinkHeld

	// LinkErrored is an HTLC whose request returned an error. The link
	// went down and replays the HTLC when it comes back.
	LinkErrored

	// LinkSettled is an HTLC the link settled.
	LinkSettled

	// LinkFailed is an HTLC the link failed.
	LinkFailed

	// LinkOutside is an HTLC that another invoice holds (a spontaneous
	// AMP invoice); its outcome is not the core's business.
	LinkOutside
)

// RowKind is the store row under the hash.
type RowKind int

const (
	RowNone RowKind = iota
	RowOwn
	RowForeign
)

// Outcome names used by the world.
const (
	outSettle = "settle"
	outFail   = "fail"
)

// whtlc is one HTLC of the world.
type whtlc struct {
	kind   HtlcKind
	amt    int
	status LinkStatus

	// code is the fail result the link got.
	code string

	// timer reports that the HTLC's MPP timer is armed.
	timer bool

	// outcomes lists every outcome kind any path decided for the HTLC.
	outcomes []string
}

// InvoiceAmt is the amount of the invoice and the MPP total of each HTLC.
const InvoiceAmt = 2

// World is the model around the core of one payment hash.
type World struct {
	core fsm.State

	htlcs map[fsm.HtlcKey]*whtlc
	keys  []fsm.HtlcKey

	row         RowKind
	rowContract fsm.Contract
	rowHtlcs    []fsm.Htlc

	// ampRows lists the HTLCs that made a spontaneous AMP invoice. Each
	// such invoice is stored under AMPRowKey of its own payment address,
	// so it never holds the hash and no lookup by hash finds it.
	ampRows []fsm.HtlcKey

	offerDisabled bool

	// Armed faults, each consumed by the next matching store call.
	faultLookup bool
	faultWrite  bool
	lostAck     bool
	writeRace   bool

	// lostAckRow reports that the own row was committed by a write whose
	// result was a fault.
	lostAckRow bool

	// cancelErrs counts errors returned to cancel callers.
	cancelErrs int

	// raceKey is the HTLC of an ActTimerInReplay whose MPP timer fires
	// when the replay is about to subscribe its link, or zero.
	raceKey fsm.HtlcKey

	// watching is the HTLC whose replay reads it before the timer of
	// ActTimerInReplay fires, or zero. A resolution for it that finds its
	// link between the read and the subscription is kept in missed, as
	// the registry keeps it for the subscription.
	watching fsm.HtlcKey
	missed   *missedOutcome

	// raceResolved is the HTLC whose replay got the kept resolution
	// instead of a hold, or zero.
	raceResolved fsm.HtlcKey

	// dropTimerOnError and dropMissed turn off the retry of an MPP timer
	// after an error and the hand-over of a kept resolution. Checks use
	// them to show that liveness fails without either.
	dropTimerOnError bool
	dropMissed       bool

	// faultsUsed counts armed faults and races that fired.
	faultsUsed int

	// addRefused counts registry adds that the core refused.
	addRefused int

	// setHeld and set are the memory set as the effects describe it:
	// KeepSet stores the records, DeleteSet deletes them.
	setHeld bool
	set     []fsm.Htlc

	// steps counts state transitions; effects counts the effects the
	// world executed, by type.
	steps   int
	effects map[string]int

	// cur is the origin of the request being served.
	cur origin

	// follow is the request that an effect queued for after the
	// current one: the update after an arrival, or the spontaneous
	// invoice.
	follow fsm.Event

	trace      []string
	violations []string

	// req is the kind of the request being served.
	req reqKind

	// timerErrs counts errors returned to timers.
	timerErrs int

	// OnAction, when set, is called after each action the world applies,
	// including the actions of Drain, so that a differential test can
	// apply the same action to the registry in lockstep.
	OnAction func(Action)

	// rewrite, when set, replaces each effect before the world executes
	// it. Checks use it to show that a test fails on a wrong core.
	rewrite func(fsm.Effect) fsm.Effect
}

// reqKind is the kind of a request served by the world.
type reqKind int

const (
	reqNone reqKind = iota
	reqArrive
	reqUpdate
	reqTimer
	reqCancel
	reqSpontaneous
	reqAdd
)

// kindOf returns the kind of a request event.
func kindOf(ev fsm.Event) reqKind {
	switch ev.(type) {
	case fsm.HtlcArrived:
		return reqArrive

	case fsm.HtlcUpdate:
		return reqUpdate

	case fsm.TimerFired:
		return reqTimer

	case fsm.CancelRequested:
		return reqCancel

	case fsm.SpontaneousInvoice:
		return reqSpontaneous

	case fsm.AddInvoice:
		return reqAdd
	}

	return reqNone
}

// NewWorld returns an empty World around the initial state.
func NewWorld() *World {
	return &World{
		core:    fsm.Initial(),
		htlcs:   make(map[fsm.HtlcKey]*whtlc),
		effects: make(map[string]int),
	}
}

// SetEffectRewriter makes the world execute rewrite(e) instead of each effect
// e of the states. Checks use it to show that a test fails on a wrong core.
func (w *World) SetEffectRewriter(rewrite func(fsm.Effect) fsm.Effect) {
	w.rewrite = rewrite
}

// violatef records an invariant violation with the trace so far.
func (w *World) violatef(format string, args ...interface{}) {
	w.violations = append(w.violations, fmt.Sprintf(format, args...))
}

// logf appends to the trace.
func (w *World) logf(format string, args ...interface{}) {
	w.trace = append(w.trace, fmt.Sprintf(format, args...))
}

// report returns the trace and the violations for a failure message.
func (w *World) report() string {
	return "trace:\n  " + strings.Join(w.trace, "\n  ") +
		"\nviolations:\n  " + strings.Join(w.violations, "\n  ")
}

// origin is who sent the request the core serves.
type origin struct {
	key     fsm.HtlcKey
	link    bool
	isTimer bool
	cancel  bool
	add     bool
}

// Action is one World event of a trace.
type Action struct {
	// Kind tags the action.
	Kind ActionKind

	// Key is the HTLC of an arrival, a replay or a timer.
	Key fsm.HtlcKey

	// Htlc and Amt describe a new HTLC: what it carries and its amount
	// in units of half the invoice amount.
	Htlc HtlcKind
	Amt  int
}

// ActionKind tags an Action.
type ActionKind int

const (
	ActArrive ActionKind = iota
	ActReplay
	ActTimer
	ActCancel

	// ActForeignRow writes a row of another invoice under the hash
	// straight to the store, outside the registry, which refuses one
	// while a memory set holds the hash (see ActAddInvoice).
	ActForeignRow
	ActRestart
	ActFaultLookup
	ActFaultWrite
	ActLostAck
	ActWriteRace
	ActDisableOffer

	// ActDisarm clears every armed fault and race. Drain applies it
	// first, so that a differential test disarms its store too.
	ActDisarm

	// ActAddInvoice adds an invoice of another payer under the hash
	// through the registry. The core decides whether the hash is free.
	ActAddInvoice

	// ActTimerInReplay restarts the link of a held HTLC, which replays
	// it, and fires the armed MPP timer of the HTLC after the replay read
	// the HTLC as held and before it subscribed the link.
	ActTimerInReplay
)

// String renders an action for traces.
func (a Action) String() string {
	switch a.Kind {
	case ActArrive:
		return fmt.Sprintf("arrive(%d, %v, amt=%d)", a.Key, a.Htlc,
			a.Amt)
	case ActReplay:
		return fmt.Sprintf("replay(%d)", a.Key)
	case ActTimer:
		return fmt.Sprintf("timer(%d)", a.Key)
	case ActTimerInReplay:
		return fmt.Sprintf("timerInReplay(%d)", a.Key)
	}

	return [...]string{
		"", "", "", "cancel", "foreignRow", "restart", "faultLookup",
		"faultWrite", "lostAck", "writeRace", "disableOffer", "disarm",
		"addInvoice",
	}[a.Kind]
}

// Apply runs one world action to quiescence and checks the action
// invariants.
func (w *World) Apply(a Action) {
	held, row, faults, errs := w.setHeld, w.row, w.faultsUsed,
		w.cancelErrs
	amps := len(w.ampRows)

	w.applyAction(a)

	// hold: an HTLC, a timer or a registry add never gives the hash of a
	// live memory set to another invoice. Only a write outside the
	// registry (a foreign row, or one that races the write) can.
	payer := a.Kind == ActArrive || a.Kind == ActReplay ||
		a.Kind == ActTimer || a.Kind == ActAddInvoice ||
		a.Kind == ActTimerInReplay
	if payer && held && row == RowNone &&
		w.row == RowForeign && faults == w.faultsUsed {

		w.violatef("hold: %v gave the hash of a memory set to another "+
			"invoice", a)
	}

	// hold: no spontaneous AMP invoice is made for an HTLC under the
	// hash of a live memory set. The AMP invoice would not take the
	// hash, as it is stored under its own row key, but the registry
	// refuses an AMP HTLC whose hash names a memory set, so that it is
	// never taken for a payment of the set.
	if held && len(w.ampRows) > amps {
		w.violatef("hold: %v made a spontaneous AMP invoice under the "+
			"hash of a memory set", a)
	}

	// cancel: a cancel of a memory set reaches its caller as an error
	// only after a store fault, a foreign row, or when the own row
	// already released the preimage.
	released := w.row == RowOwn && w.rowContract == fsm.ContractReleased
	if a.Kind == ActCancel && held &&
		w.cancelErrs > errs && faults == w.faultsUsed &&
		w.row != RowForeign && !released {

		w.violatef("cancel: cancel of a memory set failed without a " +
			"fault")
	}
}

// applyAction runs one action to quiescence and calls OnAction.
func (w *World) applyAction(a Action) {
	w.applyOne(a)

	if w.OnAction != nil {
		w.OnAction(a)
	}
}

// applyOne runs one action to quiescence.
func (w *World) applyOne(a Action) {
	w.logf("%v", a)

	switch a.Kind {
	case ActArrive:
		w.htlcs[a.Key] = &whtlc{kind: a.Htlc, amt: a.Amt}
		w.keys = append(w.keys, a.Key)
		w.arrive(a.Key)

	case ActReplay:
		h := w.htlcs[a.Key]
		if h == nil || (h.status != LinkHeld &&
			h.status != LinkErrored) {

			return
		}
		w.arrive(a.Key)

	case ActTimer:
		h := w.htlcs[a.Key]
		if h == nil || !h.timer {
			return
		}
		h.timer = false
		w.serve(fsm.TimerFired{Key: a.Key},
			origin{key: a.Key, isTimer: true})

	case ActTimerInReplay:
		h := w.htlcs[a.Key]
		if h == nil || h.status != LinkHeld || !h.timer {
			return
		}
		w.raceKey = a.Key
		w.arrive(a.Key)
		w.raceKey, w.raceResolved = 0, 0

	case ActCancel:
		w.serve(fsm.CancelRequested{}, origin{cancel: true})

	case ActAddInvoice:
		w.serve(fsm.AddInvoice{}, origin{add: true})

	case ActForeignRow:
		if w.row == RowNone {
			w.row = RowForeign
		}

	case ActRestart:
		w.restart()

	case ActFaultLookup:
		w.faultLookup = true

	case ActFaultWrite:
		w.faultWrite = true

	case ActLostAck:
		w.lostAck = true

	case ActWriteRace:
		w.writeRace = true

	case ActDisableOffer:
		w.offerDisabled = true

	case ActDisarm:
		w.faultLookup, w.faultWrite = false, false
		w.lostAck, w.writeRace = false, false
	}
}

// restart forgets the memory set and the timers. Every HTLC the links still
// carry is replayed when they come back, so held HTLCs count as errored.
func (w *World) restart() {
	w.cur = origin{}
	w.req = reqNone
	w.setHeld, w.set = false, nil
	w.applyEvent(fsm.Restart{})
	for _, key := range w.keys {
		h := w.htlcs[key]
		h.timer = false
		if h.status == LinkHeld || h.status == LinkWaiting {
			h.status = LinkErrored
		}
	}
}

// arrive sends an HTLC (new or replayed) to the core.
func (w *World) arrive(key fsm.HtlcKey) {
	h := w.htlcs[key]
	h.status = LinkWaiting

	ev := fsm.HtlcArrived{Key: key}
	switch h.kind {
	case KindBolt12, KindForged:
		ev.Material = true
		ev.RefHasHash = true

	case KindPlain:
		ev.RefHasHash = true

	case KindAMP:
		ev.Spontaneous = true
	}

	w.serve(ev, origin{key: key, link: true})

	if h.status == LinkWaiting {
		w.violatef("request of HTLC %d ended without an answer", key)
	}
}

// serve runs a request through the state machine, and then each follow-up
// request an effect queued, as the registry's pipeline does.
func (w *World) serve(ev fsm.Event, o origin) {
	for ev != nil {
		w.cur = o
		w.req = kindOf(ev)
		w.follow = nil

		w.applyEvent(ev)

		ev = w.follow
	}
}

// followWith queues the follow-up request of the current one.
func (w *World) followWith(ev fsm.Event) {
	if w.follow != nil {
		w.violatef("protocol: second follow-up %T after %T", ev,
			w.follow)
	}
	w.follow = ev
}

// maxSteps bounds the transitions of one request. A request makes at most
// three queries, so a request that needs more never ends.
const maxSteps = 8

// applyEvent runs one request to its end: it applies the event with
// protofsm.ApplyEvents, checking the step invariants after each transition,
// executes the outbox in order, and applies the answer of a query as the next
// event, until a transition emits no query.
func (w *World) applyEvent(ev fsm.Event) {
	request := ev
	for step := range maxSteps + 1 {
		if ev == nil {
			break
		}
		if step == maxSteps {
			w.violatef("protocol: %T does not end", request)

			return
		}

		next, outbox, daemon, err := protofsm.ApplyEvents(
			w.core, ev, worldEnv, w.observe,
		)
		w.core = next

		switch {
		case errors.Is(err, fsm.ErrBusy):
			w.violatef("busy: %T refused in state %v", ev, next)

		case err != nil:
			w.violatef("error: transition of %T failed: %v", ev,
				err)
		}

		if len(daemon) > 0 {
			w.violatef("protocol: daemon events %v", daemon)
		}

		ev = nil
		for _, e := range outbox {
			if w.rewrite != nil {
				e = w.rewrite(e)
			}

			if answer := w.execute(e); answer != nil {
				ev = answer
			}
		}
	}

	w.checkSet()
}

// observe checks the step invariants of one transition with the effects of
// its outbox.
func (w *World) observe(from fsm.State, ev fsm.Event, tr *fsm.Transition) {
	w.steps++

	w.checkStep(from, ev, tr, w.cur)
}

// codeName names a core fail code for the world.
func codeName(c fsm.FailCode) string {
	return [...]string{
		"", "NotFound", "ReplayToCanceled", "Canceled", "MppTimeout",
		"Verdict",
	}[c]
}

// missedOutcome is a resolution kept for the subscription of a replay.
type missedOutcome struct {
	out  string
	code string
}

// timerInWindow fires the armed MPP timer of the HTLC of the current replay
// after the replay read the HTLC as held and before its link subscribes. The
// timer does not take the registry lock, so it can run there. It reports
// whether the link got the resolution of the timer instead of the hold.
func (w *World) timerInWindow(key fsm.HtlcKey) bool {
	w.raceKey = 0

	h := w.htlcs[key]
	if !h.timer {
		return false
	}
	h.timer = false

	cur, req, follow := w.cur, w.req, w.follow
	w.watching, w.missed = key, nil
	w.serve(fsm.TimerFired{Key: key}, origin{key: key, isTimer: true})
	w.cur, w.req, w.follow = cur, req, follow
	w.watching = 0

	missed := w.missed
	w.missed = nil
	if missed == nil || w.dropMissed {
		return false
	}

	// The subscription hands the kept resolution to the link.
	if missed.out == outSettle {
		h.status = LinkSettled
	} else {
		h.status = LinkFailed
		h.code = missed.code
	}
	w.raceResolved = key

	return true
}

// resolve delivers an outcome. The answer to a link's request goes to that
// link. Any other outcome goes through the hodl subscription, which reaches
// only a held HTLC and only once.
func (w *World) resolve(key fsm.HtlcKey, out, code string, cur bool, o origin) {
	h := w.htlcs[key]
	if h == nil {
		return
	}
	h.outcomes = append(h.outcomes, out)

	// The link is between the read of its replay and its subscription.
	if key == w.watching && h.status == LinkWaiting {
		if w.missed == nil {
			w.missed = &missedOutcome{out: out, code: code}
		}

		return
	}

	if !(cur && o.link) && h.status != LinkHeld {
		return
	}

	if h.status == LinkSettled || h.status == LinkFailed {
		w.violatef("outcome: HTLC %d got %s after its outcome", key,
			out)

		return
	}

	if out == outSettle {
		h.status = LinkSettled
	} else {
		h.status = LinkFailed
		h.code = code
	}
	h.timer = false
}

// lookup answers a row lookup by hash or by the reference of the arriving
// HTLC of the current request.
func (w *World) lookup(byHash bool) fsm.RowLookedUp {
	if w.faultLookup {
		w.faultLookup = false
		w.faultsUsed++

		return fsm.RowLookedUp{Lookup: fsm.LookupFault}
	}

	if byHash {
		switch w.row {
		case RowOwn:
			return fsm.RowLookedUp{
				Lookup: fsm.LookupRow, Own: true,
				Contract: w.rowContract,
			}

		case RowForeign:
			return fsm.RowLookedUp{Lookup: fsm.LookupRow}
		}

		return fsm.RowLookedUp{Lookup: fsm.LookupNone}
	}

	// The reference of the arriving HTLC.
	h := w.htlcs[w.cur.key]
	switch {
	case w.row == RowNone:
		return fsm.RowLookedUp{Lookup: fsm.LookupNone}

	// An AMP reference is by its own payment address, which no row of
	// this hash has: an AMP invoice is stored under its own row key.
	case h.kind == KindAMP:
		return fsm.RowLookedUp{Lookup: fsm.LookupNone}

	// A reference by hash finds any row under the hash.
	case h.kind == KindPlain:
		return fsm.RowLookedUp{Lookup: fsm.LookupRow}

	// A reference by hash and path id finds the own row, and the
	// foreign row has another address.
	case w.row == RowOwn:
		return fsm.RowLookedUp{Lookup: fsm.LookupRow}

	default:
		return fsm.RowLookedUp{Lookup: fsm.LookupEquivocation}
	}
}

// evaluate runs the generic update of the world on a copy of the base, the
// memory set of the world or the rebuilt invoice: MPP accumulation for an
// HTLC, the cancel of one HTLC for a timer, and the cancel of every accepted
// HTLC for a cancel.
func (w *World) evaluate(key fsm.HtlcKey, b fsm.Base) fsm.Evaluated {
	var base []fsm.Htlc
	if b == fsm.BaseMemory {
		base = fsm.CopyHtlcs(w.set)
	}

	var ev fsm.Evaluated
	o := w.cur
	switch {
	case o.link:
		base = append(base, fsm.Htlc{
			Key: key, State: fsm.HtlcAccepted,
		})

		sum := 0
		for _, h := range base {
			if h.State == fsm.HtlcAccepted {
				sum += w.htlcs[h.Key].amt
			}
		}

		if sum < InvoiceAmt {
			ev.Verdict = fsm.Verdict{Res: fsm.ResAccept}
			ev.Htlcs = base

			return ev
		}

		for i := range base {
			if base[i].State == fsm.HtlcAccepted {
				base[i].State = fsm.HtlcSettled
			}
		}
		ev.Contract = fsm.ContractReleased
		ev.Verdict = fsm.Verdict{Res: fsm.ResSettle, Notify: true}
		ev.Htlcs = base

	case o.isTimer:
		for i := range base {
			if base[i].Key == key &&
				base[i].State == fsm.HtlcAccepted {

				base[i].State = fsm.HtlcCanceled
			}
		}
		ev.Htlcs = base

	default:
		for i := range base {
			if base[i].State == fsm.HtlcAccepted {
				base[i].State = fsm.HtlcCanceled
			}
		}
		ev.Contract = fsm.ContractCanceled
		ev.Htlcs = base
	}

	return ev
}

// write answers the write of the row.
func (w *World) write(contract fsm.Contract, htlcs []fsm.Htlc) fsm.Written {
	if w.writeRace && w.row == RowNone {
		w.row = RowForeign
		w.faultsUsed++
	}
	w.writeRace = false

	if w.faultWrite {
		w.faultWrite = false
		w.faultsUsed++

		return fsm.Written{Write: fsm.WriteFault}
	}

	if w.row != RowNone {
		return fsm.Written{Write: fsm.WriteDuplicate}
	}

	w.row = RowOwn
	w.rowContract = contract
	w.rowHtlcs = fsm.CopyHtlcs(htlcs)

	if w.lostAck {
		w.lostAck = false
		w.lostAckRow = true
		w.faultsUsed++

		return fsm.Written{Write: fsm.WriteFault}
	}

	return fsm.Written{Write: fsm.WriteOK}
}

// rowPath runs a request on the store row, outside the set, as the generic
// registry code does. Rows the core writes are never open. For an arrival it
// queues the update request the generic pipeline sends next.
func (w *World) rowPath(key fsm.HtlcKey, o origin) {
	switch {
	case o.cancel:
		switch w.row {
		case RowNone:
			w.cancelErrs++

		case RowOwn:
			if w.rowContract == fsm.ContractReleased {
				w.cancelErrs++
			}

		// The cancel by hash cancels the foreign invoice, which is
		// not this set's business.
		case RowForeign:
		}

		return

	// cancelSingleHtlc on a row that is not open changes nothing.
	case o.isTimer:
		return

	// The store refuses a second row under the hash; otherwise the new
	// invoice takes it.
	case o.add:
		if w.row == RowNone {
			w.row = RowForeign
		}

		return
	}

	h := w.htlcs[key]
	switch w.req {
	// A row under the hash refuses the spontaneous AMP HTLC, as the
	// registry looks up the HTLC's hash before it makes the invoice.
	// Otherwise the invoice is made under AMPRowKey of the HTLC's
	// payment address and holds the HTLC; the hash stays free.
	case reqSpontaneous:
		if w.row != RowNone {
			w.resolve(key, outFail, "NotFound", true, o)

			return
		}

		w.ampRows = append(w.ampRows, key)
		h.status = LinkOutside

		return

	// The generic pipeline answers a replay from the row, and sends any
	// other HTLC to the update, which looks at the memory set first.
	case reqArrive:
		switch {
		case w.row == RowOwn &&
			fsm.StateOf(w.rowHtlcs, key) == fsm.HtlcSettled:

			// The settle reaches every held HTLC the row
			// settled.
			w.resolve(key, outSettle, "", true, o)
			for _, r := range w.rowHtlcs {
				if r.State == fsm.HtlcSettled && r.Key != key {
					w.resolve(r.Key, outSettle, "", false,
						o)
				}
			}

			return

		case w.row == RowOwn &&
			fsm.StateOf(w.rowHtlcs, key) == fsm.HtlcCanceled:

			w.resolve(key, outFail, "ReplayToCanceled", true, o)

			return
		}

		w.followWith(fsm.HtlcUpdate{Key: key})

		return
	}

	// The update runs on the row.
	switch {
	// An HTLC without a path id that a row takes is the generic invoice
	// logic's business: the core only routed it there.
	case h.kind == KindPlain:
		h.status = LinkOutside

	case w.row == RowOwn:
		w.resolve(key, outFail, "NotOpen", true, o)

	default:
		w.resolve(key, outFail, "Foreign", true, o)
	}
}

// Drain runs the world to quiescence under fair scheduling and no faults:
// every armed timer fires and every errored link replays, until nothing
// changes. It reports whether the bound was enough.
func (w *World) Drain(rounds int) bool {
	w.applyAction(Action{Kind: ActDisarm})

	for range rounds {
		acted := false
		for _, key := range w.keys {
			h := w.htlcs[key]
			if h.timer {
				w.applyAction(Action{
					Kind: ActTimer, Key: key,
				})
				acted = true
			}
		}
		for _, key := range w.keys {
			h := w.htlcs[key]
			if h.status == LinkErrored {
				w.applyAction(Action{
					Kind: ActReplay, Key: key,
				})
				acted = true
			}
		}
		if !acted {
			return true
		}
	}

	return false
}

// Unresolved lists the HTLCs the core is responsible for that have no
// outcome at their link.
func (w *World) Unresolved() []fsm.HtlcKey {
	var out []fsm.HtlcKey
	for _, key := range w.keys {
		h := w.htlcs[key]
		switch h.status {
		case LinkSettled, LinkFailed, LinkOutside:
			continue
		}
		out = append(out, key)
	}

	return out
}

// LinkObs is what the link of an HTLC knows.
type LinkObs struct {
	// Status is the link's view of the HTLC.
	Status LinkStatus

	// Code names the fail result of a failed HTLC.
	Code string
}

// Observation is the part of the world that a registry run can be compared
// with after each action.
type Observation struct {
	// Links maps each HTLC to its link's view.
	Links map[fsm.HtlcKey]LinkObs

	// Row is the row under the hash, and RowContract its contract when
	// it is the own row.
	Row         RowKind
	RowContract fsm.Contract

	// SetHeld reports that the hash has a memory set.
	SetHeld bool

	// AMPRows counts the spontaneous AMP invoices, each under AMPRowKey
	// of the payment address of the HTLC that made it.
	AMPRows int

	// CancelErrs and TimerErrs count the errors returned to cancels and
	// to MPP timers.
	CancelErrs int
	TimerErrs  int
}

// Observe returns the observation of the world.
func (w *World) Observe() Observation {
	obs := Observation{
		Links:      make(map[fsm.HtlcKey]LinkObs),
		Row:        w.row,
		SetHeld:    w.setHeld,
		AMPRows:    len(w.ampRows),
		CancelErrs: w.cancelErrs,
		TimerErrs:  w.timerErrs,
	}
	if w.row == RowOwn {
		obs.RowContract = w.rowContract
	}
	for _, key := range w.keys {
		h := w.htlcs[key]
		obs.Links[key] = LinkObs{Status: h.status, Code: h.code}
	}

	return obs
}

// Violations returns the invariant violations found so far.
func (w *World) Violations() []string {
	return w.violations
}

// Report returns the trace and the violations for a failure message.
func (w *World) Report() string {
	return w.report()
}

// String names a link status.
func (s LinkStatus) String() string {
	return [...]string{
		"waiting", "held", "errored", "settled", "failed", "outside",
	}[s]
}
