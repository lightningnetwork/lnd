package bolt12fsm

import (
	"errors"
	"fmt"

	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/protofsm"
)

// State is a state of the BOLT 12 receive state machine of one payment hash.
type State = protofsm.State[Event, Effect, Environment]

// Transition is a transition of the state machine.
type Transition = protofsm.StateTransition[Event, Effect, Environment]

// ErrBusy refuses a request that arrives while a waiting state serves
// another one. A request runs to its end when the caller feeds the answer of
// each query back before the next request, so a caller that serializes the
// requests of a hash never sees it.
var ErrBusy = errors.New("bolt12fsm: request while another one is served")

// The idle states. A request starts in one of them and the last transition
// of the request returns to one of them.
type (
	// NoSet is a hash without a memory set. A row may or may not exist;
	// the state machine keeps no rows.
	NoSet struct{}

	// Holding is a hash with a memory set: a rebuilt BOLT 12 invoice with
	// at least one accepted HTLC and no row.
	Holding struct {
		// Htlcs are the records of the memory set.
		Htlcs []Htlc
	}
)

// The waiting states. Each keeps the set its request started from and the
// request, and applies the answer of the query it emitted.
type (
	// AwaitingArrival waits for the row lookup by the arriving HTLC's
	// reference.
	AwaitingArrival struct {
		HtlcSet Set
		Req     Request
	}

	// AwaitingRebuild waits for the rebuild of the invoice from the
	// arriving HTLC's envelope.
	AwaitingRebuild struct {
		HtlcSet Set
		Req     Request
	}

	// AwaitingRow waits for the row lookup by payment hash that runs
	// before the update of a memory set.
	AwaitingRow struct {
		HtlcSet Set
		Req     Request
	}

	// AwaitingEvaluation waits for the generic update evaluation.
	AwaitingEvaluation struct {
		HtlcSet Set
		Req     Request
	}

	// AwaitingWrite waits for the write of the row of a released or
	// canceled set.
	AwaitingWrite struct {
		HtlcSet Set
		Req     Request

		// Next, Contract and Verdict are the evaluated set.
		Next     []Htlc
		Contract Contract
		Verdict  Verdict
	}
)

// Initial returns the state of a hash that the state machine has not seen.
func Initial() State {
	return &NoSet{}
}

// idle returns the idle state of a set.
func idle(set Set) State {
	if !set.Held {
		return &NoSet{}
	}

	return &Holding{Htlcs: CopyHtlcs(set.Htlcs)}
}

// to is a transition to next that emits effects as its outbox. A transition
// that emits a query goes to the waiting state that applies its answer.
func to(next State, effects ...Effect) *Transition {
	if len(effects) == 0 {
		return &Transition{NextState: next}
	}

	return &Transition{
		NextState: next,
		NewEvents: fn.Some(protofsm.EmittedEvent[Event, Effect]{
			Outbox: effects,
		}),
	}
}

// ProcessEvent serves a request on a hash without a memory set.
func (s *NoSet) ProcessEvent(ev Event, _ Environment) (*Transition,
	error) {

	return processIdle(Set{}, ev), nil
}

// ProcessEvent serves a request on a hash with a memory set.
func (s *Holding) ProcessEvent(ev Event, _ Environment) (*Transition,
	error) {

	return processIdle(Set{Held: true, Htlcs: s.Htlcs}, ev), nil
}

// processIdle serves a request in an idle state. A restart forgets the set;
// a stray answer is dropped.
func processIdle(set Set, ev Event) *Transition {
	switch e := ev.(type) {
	case Restart:
		return to(&NoSet{})

	case HtlcArrived:
		req := Request{
			Op:          OpArrive,
			Key:         e.Key,
			Material:    e.Material,
			RefHasHash:  e.RefHasHash,
			Spontaneous: e.Spontaneous,
		}

		return to(&AwaitingArrival{HtlcSet: set, Req: req},
			LookupReference{Key: e.Key})

	// A spontaneous AMP invoice is stored under its own row key and
	// takes no hash, but an HTLC whose hash names a memory set is not
	// taken for a payment of the set: the newcomer fails and the set
	// stays.
	case SpontaneousInvoice:
		if set.Held {
			return to(idle(set),
				failCurrent(e.Key, CodeInvoiceNotFound))
		}

		return to(idle(set), UseRow{Key: e.Key})

	// A new invoice under the hash of a memory set would take the hash
	// that the set needs for its row, so it is refused as a duplicate.
	case AddInvoice:
		if set.Held {
			return to(idle(set), ReturnError{Cause: CauseHashHeld})
		}

		return to(idle(set), UseRow{})

	case ForeignRowFound:
		next, effects := foreignOnArrival(set, e.Key)

		return to(next, effects...)

	case HtlcUpdate:
		return startUpdate(set, Request{
			Op: OpHtlc, Key: e.Key, Rebuilt: e.Rebuilt,
		})

	case TimerFired:
		return startUpdate(set, Request{Op: OpTimer, Key: e.Key})

	case CancelRequested:
		return startUpdate(set, Request{Op: OpCancel})
	}

	return to(idle(set))
}

// startUpdate starts the update of the set of the hash. Without a memory set
// and without a rebuilt invoice the update runs on the row. With a rebuilt
// invoice it evaluates the rebuilt invoice at once. With a memory set it
// first looks up the row by hash, because a row can exist next to the set
// after a lost write acknowledgement or a write by another invoice.
func startUpdate(set Set, req Request) *Transition {
	if !set.Held {
		if !req.Rebuilt {
			return to(&NoSet{}, UseRow{Key: req.Key})
		}

		return to(&AwaitingEvaluation{HtlcSet: set, Req: req},
			Evaluate{Key: req.Key, Base: BaseRebuilt})
	}

	return to(&AwaitingRow{HtlcSet: set, Req: req}, LookupByHash{})
}

// processWaiting handles what every waiting state does with an event it does
// not apply: a restart forgets the set and the request, a request is
// refused, and a stray answer is dropped.
func processWaiting(self State, ev Event) (*Transition, error) {
	switch ev.(type) {
	case Restart:
		return to(&NoSet{}), nil

	case RowLookedUp, Rebuilt, Evaluated, Written:
		return to(self), nil
	}

	return nil, ErrBusy
}

// ProcessEvent classifies an arriving HTLC by the row lookup of its reference
// and the memory set of its hash.
func (s *AwaitingArrival) ProcessEvent(ev Event, _ Environment) (
	*Transition, error) {

	answer, ok := ev.(RowLookedUp)
	if !ok {
		return processWaiting(s, ev)
	}

	req := s.Req
	switch answer.Lookup {
	case LookupRow:
		return to(idle(s.HtlcSet), UseRow{Key: req.Key}), nil

	// A row of another invoice holds the hash, so a memory set of the
	// hash can never be written.
	case LookupEquivocation:
		next, effects := foreignOnArrival(s.HtlcSet, req.Key)

		return to(next, effects...), nil

	case LookupNone:
		return classifyNoRow(s.HtlcSet, req), nil

	default:
		return to(idle(s.HtlcSet),
			ReturnError{Key: req.Key, Cause: CauseStore}), nil
	}
}

// foreignOnArrival drops the set, when one exists, and fails the arriving
// HTLC: a row of another invoice holds the hash.
func foreignOnArrival(set Set, key HtlcKey) (State, []Effect) {
	next, effects := dropSet(set)
	effects = append(effects, failCurrent(key, CodeInvoiceNotFound))

	return next, effects
}

// classifyNoRow decides for an arriving HTLC without a row.
func classifyNoRow(set Set, req Request) *Transition {
	inMemory := req.RefHasHash && set.Held

	switch {
	// A replay of an HTLC that the memory set holds is answered from its
	// record. A rebuild could refuse an HTLC that the set already counts.
	case inMemory && containsKey(set.Htlcs, req.Key):
		return to(idle(set), replayOutcome(set.Htlcs, req.Key)...)

	// Each HTLC with an envelope is rebuilt, so each passes the checks of
	// the envelope, the expiry and the offer.
	case req.Material:
		req.InMemory = inMemory

		return to(&AwaitingRebuild{HtlcSet: set, Req: req},
			Rebuild{Key: req.Key})

	// Only an HTLC that rebuilds can join a memory set.
	case inMemory:
		return to(idle(set), failCurrent(req.Key, CodeInvoiceNotFound))

	case req.Spontaneous:
		return to(idle(set),
			Proceed{Key: req.Key, Base: BaseSpontaneous})

	default:
		return to(idle(set), failCurrent(req.Key, CodeInvoiceNotFound))
	}
}

// replayOutcome answers the replay of an HTLC of the memory set from its
// record. A memory set is open, so a held HTLC gets its timer again.
func replayOutcome(htlcs []Htlc, key HtlcKey) []Effect {
	switch StateOf(htlcs, key) {
	case HtlcAccepted:
		return []Effect{HoldHtlc{Key: key}, StartTimer{Key: key}}

	case HtlcCanceled:
		return []Effect{failCurrent(key, CodeReplayToCanceled)}

	// A memory set that released the preimage has a row, so it holds no
	// settled record.
	default:
		return []Effect{ReturnError{Key: key, Cause: CauseUpdate}}
	}
}

// ProcessEvent applies the rebuild of an arriving HTLC.
func (s *AwaitingRebuild) ProcessEvent(ev Event, _ Environment) (
	*Transition, error) {

	answer, ok := ev.(Rebuilt)
	if !ok {
		return processWaiting(s, ev)
	}

	req := s.Req
	switch {
	case !answer.OK:
		return to(idle(s.HtlcSet),
			failCurrent(req.Key, CodeInvoiceNotFound)), nil

	case req.InMemory:
		return to(idle(s.HtlcSet),
			Proceed{Key: req.Key, Base: BaseMemory}), nil

	default:
		return to(idle(s.HtlcSet),
			Proceed{Key: req.Key, Base: BaseRebuilt}), nil
	}
}

// ProcessEvent applies the row lookup by hash that runs before the update of
// a memory set.
func (s *AwaitingRow) ProcessEvent(ev Event, _ Environment) (*Transition,
	error) {

	answer, ok := ev.(RowLookedUp)
	if !ok {
		return processWaiting(s, ev)
	}

	req := s.Req
	switch {
	// The row of this set exists, after a lost write acknowledgement.
	// The row has the outcome, so the memory set goes and the update runs
	// on the row. A canceled row gets no later update that resolves the
	// held HTLCs, so they fail here. A released row settles them when the
	// link replays the HTLC whose write lost its acknowledgement.
	case answer.Lookup == LookupRow && answer.Own:
		effects := []Effect{DeleteSet{}}
		if answer.Contract == ContractCanceled {
			effects = append(effects,
				failHeld(s.HtlcSet.Htlcs, CodeCanceled)...)
		}
		effects = append(effects, UseRow{Key: req.Key})

		return to(&NoSet{}, effects...), nil

	// A row of another invoice holds the hash. The set can never be
	// written, so it goes and its held HTLCs fail.
	case answer.Lookup == LookupRow:
		next, effects := dropSet(s.HtlcSet)
		effects = append(effects, foreignOutcome(req)...)

		return to(next, effects...), nil

	case answer.Lookup == LookupEquivocation:
		return to(idle(s.HtlcSet), foreignOutcome(req)...), nil

	case answer.Lookup == LookupNone:
		next := &AwaitingEvaluation{HtlcSet: s.HtlcSet, Req: req}

		return to(next, Evaluate{
			Key: req.Key, Base: BaseMemory,
			Set: CopyHtlcs(s.HtlcSet.Htlcs),
		}), nil

	default:
		return to(idle(s.HtlcSet),
			ReturnError{Key: req.Key, Cause: CauseStore}), nil
	}
}

// ProcessEvent applies the generic update evaluation. A released or canceled
// invoice is written first; any other result changes the memory set at once.
func (s *AwaitingEvaluation) ProcessEvent(ev Event, _ Environment) (
	*Transition, error) {

	answer, ok := ev.(Evaluated)
	if !ok {
		return processWaiting(s, ev)
	}

	req := s.Req
	if answer.Err {
		return to(idle(s.HtlcSet),
			ReturnError{Key: req.Key, Cause: CauseUpdate}), nil
	}

	if answer.Contract == ContractReleased ||
		answer.Contract == ContractCanceled {

		return to(&AwaitingWrite{
			HtlcSet:  s.HtlcSet,
			Req:      req,
			Next:     CopyHtlcs(answer.Htlcs),
			Contract: answer.Contract,
			Verdict:  answer.Verdict,
		}, WriteRow{
			Key: req.Key, Contract: answer.Contract,
			Htlcs: CopyHtlcs(answer.Htlcs),
		}), nil
	}

	// A set without an accepted HTLC holds nothing, so it goes.
	var (
		next    State
		effects []Effect
	)
	if !anyAccepted(answer.Htlcs) {
		if s.HtlcSet.Held {
			effects = append(effects, DeleteSet{})
		}
		next = &NoSet{}
	} else {
		effects = append(effects,
			KeepSet{Htlcs: CopyHtlcs(answer.Htlcs)})
		next = &Holding{Htlcs: CopyHtlcs(answer.Htlcs)}
	}

	effects = append(effects, openOutcome(
		req, s.HtlcSet.Htlcs, answer.Htlcs, answer.Verdict,
	)...)

	return to(next, effects...), nil
}

// ProcessEvent applies the result of the write of the row.
func (s *AwaitingWrite) ProcessEvent(ev Event, _ Environment) (
	*Transition, error) {

	answer, ok := ev.(Written)
	if !ok {
		return processWaiting(s, ev)
	}

	req := s.Req
	switch answer.Write {
	case WriteOK:
		var effects []Effect
		if s.HtlcSet.Held {
			effects = append(effects, DeleteSet{})
		}
		effects = append(effects, NotifyOpen{})
		effects = append(effects,
			writtenOutcome(req, s.Next, s.Contract, s.Verdict)...)

		return to(&NoSet{}, effects...), nil

	// A row of another invoice took the hash or the payment address.
	// The set can never be written, so it goes and its HTLCs fail. This
	// is not an error of the caller.
	case WriteDuplicate:
		next, effects := dropSet(s.HtlcSet)
		effects = append(effects, foreignOutcome(req)...)

		return to(next, effects...), nil

	// The memory set does not change. If the row was committed, the next
	// update finds it by hash.
	default:
		return to(idle(s.HtlcSet),
			ReturnError{Key: req.Key, Cause: CauseStore}), nil
	}
}

// dropSet deletes the memory set, when one exists, and fails its held HTLCs.
func dropSet(set Set) (State, []Effect) {
	if !set.Held {
		return &NoSet{}, nil
	}

	effects := []Effect{DeleteSet{}}
	effects = append(effects, failHeld(set.Htlcs, CodeInvoiceNotFound)...)

	return &NoSet{}, effects
}

// failHeld fails each accepted HTLC of a memory set that goes.
func failHeld(htlcs []Htlc, code FailCode) []Effect {
	var effects []Effect
	for _, h := range htlcs {
		if h.State != HtlcAccepted {
			continue
		}

		effects = append(effects,
			FailHtlc{Key: h.Key, Code: code, SetEnd: true})
	}

	return effects
}

// foreignOutcome answers a request that found a row of another invoice under
// the hash. The HTLC of an update fails; a timer has nothing left to do,
// since its HTLC failed with the set; a cancel reports the foreign row.
func foreignOutcome(req Request) []Effect {
	switch req.Op {
	case OpHtlc:
		return []Effect{failCurrent(req.Key, CodeInvoiceNotFound)}

	case OpCancel:
		return []Effect{ReturnError{Cause: CauseForeign}}
	}

	return nil
}

// openOutcome gives the outcome of an update that left the invoice open.
func openOutcome(req Request, before, after []Htlc, v Verdict) []Effect {
	switch req.Op {
	case OpHtlc:
		return htlcOutcome(req.Key, after, v, false)

	// The timer cancels its HTLC only if the set still held it.
	case OpTimer:
		if StateOf(before, req.Key) == HtlcAccepted &&
			StateOf(after, req.Key) == HtlcCanceled {

			return []Effect{failCurrent(req.Key, CodeMppTimeout)}
		}
	}

	return nil
}

// writtenOutcome gives the outcome of an update whose row was written.
func writtenOutcome(req Request, after []Htlc, c Contract,
	v Verdict) []Effect {

	switch req.Op {
	case OpHtlc:
		return htlcOutcome(req.Key, after, v, c == ContractReleased)

	// Every canceled HTLC learns the cancel, and the invoice clients
	// learn the canceled invoice.
	case OpCancel:
		var effects []Effect
		for _, h := range after {
			if h.State != HtlcCanceled {
				continue
			}

			effects = append(effects,
				FailHtlc{Key: h.Key, Code: CodeCanceled})
		}

		return append(effects, NotifyClients{})
	}

	return nil
}

// htlcOutcome resolves the HTLC of an OpHtlc update by its verdict. A settle
// is applied only when the row that releases the preimage is written; it then
// settles every settled HTLC of the set. A held HTLC of an open invoice gets
// its MPP timer.
func htlcOutcome(key HtlcKey, after []Htlc, v Verdict,
	written bool) []Effect {

	var effects []Effect
	switch v.Res {
	case ResAccept:
		effects = append(effects, HoldHtlc{Key: key})
		if !written {
			effects = append(effects, StartTimer{Key: key})
		}

	case ResSettle:
		if !written {
			return []Effect{
				ReturnError{Key: key, Cause: CauseUpdate},
			}
		}

		effects = append(effects, SettleHtlc{Key: key, Current: true})
		for _, h := range after {
			if h.State != HtlcSettled || h.Key == key {
				continue
			}

			effects = append(effects, SettleHtlc{Key: h.Key})
		}

	case ResFail:
		effects = append(effects, failCurrent(key, CodeVerdict))
		if v.SetFailure {
			for _, h := range after {
				if h.State != HtlcCanceled || h.Key == key {
					continue
				}

				effects = append(effects, FailHtlc{
					Key: h.Key, Code: CodeVerdict,
				})
			}
		}

	default:
		return []Effect{ReturnError{Key: key, Cause: CauseUpdate}}
	}

	if v.Notify {
		effects = append(effects, NotifyClients{})
	}

	return effects
}

// failCurrent fails the HTLC of the request.
func failCurrent(key HtlcKey, code FailCode) FailHtlc {
	return FailHtlc{Key: key, Code: code, Current: true}
}

// IsTerminal returns false: a payment hash can always see another HTLC.
func (s *NoSet) IsTerminal() bool { return false }

// IsTerminal returns false.
func (s *Holding) IsTerminal() bool { return false }

// IsTerminal returns false.
func (s *AwaitingArrival) IsTerminal() bool { return false }

// IsTerminal returns false.
func (s *AwaitingRebuild) IsTerminal() bool { return false }

// IsTerminal returns false.
func (s *AwaitingRow) IsTerminal() bool { return false }

// IsTerminal returns false.
func (s *AwaitingEvaluation) IsTerminal() bool { return false }

// IsTerminal returns false.
func (s *AwaitingWrite) IsTerminal() bool { return false }

// String names the state.
func (s *NoSet) String() string { return "NoSet" }

// String names the state.
func (s *Holding) String() string {
	return fmt.Sprintf("Holding(%v)", s.Htlcs)
}

// String names the state.
func (s *AwaitingArrival) String() string { return "AwaitingArrival" }

// String names the state.
func (s *AwaitingRebuild) String() string { return "AwaitingRebuild" }

// String names the state.
func (s *AwaitingRow) String() string { return "AwaitingRow" }

// String names the state.
func (s *AwaitingEvaluation) String() string { return "AwaitingEvaluation" }

// String names the state.
func (s *AwaitingWrite) String() string { return "AwaitingWrite" }

// HoldsSet reports whether s is an idle state with a memory set.
func HoldsSet(s State) bool {
	_, ok := s.(*Holding)

	return ok
}
