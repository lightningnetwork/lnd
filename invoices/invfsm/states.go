package invfsm

import (
	"errors"

	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/protofsm"
)

// State is a state of the state machine of an invoice.
type State = protofsm.State[Event, Effect, Environment]

// Transition is a transition of the state machine.
type Transition = protofsm.StateTransition[Event, Effect, Environment]

// ErrUnexpected refuses an event that the state doesn't take: a request while
// another one is served, or an answer that no query asked for. A caller that
// runs each request to its end never sees it.
var ErrUnexpected = errors.New("invfsm: event does not fit the state")

type (
	// Idle serves no request.
	Idle struct {
		// Inv is the invoice.
		Inv Entry
	}

	// Loading waits for the row.
	Loading struct {
		// Inv is the invoice.
		Inv Entry

		// Req is the request.
		Req Request
	}

	// Evaluating waits for the rules on a memory set.
	Evaluating struct {
		// Inv is the invoice.
		Inv Entry

		// Req is the request.
		Req Request
	}

	// Adding waits for an insert.
	Adding struct {
		// Inv is the invoice.
		Inv Entry

		// Req is the request.
		Req Request

		// Why is the reason of the decision that wrote a memory set.
		Why Reason
	}

	// Writing waits for an update of the row.
	Writing struct {
		// Inv is the invoice.
		Inv Entry

		// Req is the request.
		Req Request
	}

	// Removing waits for the delete of a row that no HTLC paid.
	Removing struct {
		// Inv is the invoice.
		Inv Entry

		// Req is the request.
		Req Request

		// Answer is the reply once the row is gone. A Kind of zero
		// means that the request goes on without a row.
		Answer Reply
	}
)

// to is a transition to the next state that emits effects.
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

// ProcessEvent starts a request.
func (s *Idle) ProcessEvent(ev Event, _ Environment) (*Transition, error) {
	switch e := ev.(type) {
	case Start:
		return begin(s.Inv, e.Req), nil

	case Tick:
		req := s.Inv.due(e.Now, e.Height)
		if req.Op == OpNone {
			return to(s), nil
		}

		return begin(s.Inv, req), nil

	case Unsubscribe:
		return to(&Idle{Inv: s.Inv.detach(e.Sub)}), nil

	default:
		return nil, ErrUnexpected
	}
}

// begin starts a request. It is the only place that chooses between a read and
// a write.
func begin(e Entry, req Request) *Transition {
	// A memory set has no row, so nothing keeps a row of another invoice
	// from taking its hash.
	if e.Stale || e.Memory || req.Source == SourceRebuilt ||
		req.Op == OpLook || req.Op == OpRefresh {

		return to(&Loading{Inv: e, Req: req}, Load{})
	}

	if req.Source == SourceSpontaneous && e.State == 0 {
		return without(e, req, nil)
	}

	return issue(e, req, nil)
}

// issue emits the write of a request on an entry that matches the row.
func issue(e Entry, req Request, effects []Effect) *Transition {
	if req.Op == OpAdd {
		effects = append(effects, AddRow{Req: req})

		return to(&Adding{Inv: e, Req: req}, effects...)
	}

	effects = append(effects, Write{Req: req})

	return to(&Writing{Inv: e, Req: req}, effects...)
}

// reply ends a request.
func reply(e Entry, req Request, effects []Effect, kind ReplyKind,
	why Reason) *Transition {

	if !req.own() {
		effects = append(effects, Reply{Kind: kind, Why: why})
	}

	return to(&Idle{Inv: e}, effects...)
}

// answer ends a request whose HTLC is on the row: the record is the answer. An
// accepted HTLC starts to be held here, together with its waiter.
func answer(e Entry, req Request, effects []Effect, h Htlc) *Transition {
	if h.State == HtlcAccepted {
		return reply(
			e.attach(h, req.Sub), req, effects, ReplyHeld,
			ReasonNone,
		)
	}
	if h.State.Released() {
		return reply(e, req, effects, ReplySettle, ReasonNone)
	}

	return reply(e, req, effects, ReplyFail, ReasonRecorded)
}

// conclude ends a request after the rules ran on the row or the memory set.
func conclude(e Entry, req Request, effects []Effect, r *Row,
	why Reason) *Transition {

	h, ok := r.Find(req.Key)

	switch req.Op {
	case OpPay:
		if ok {
			return answer(e, req, effects, h)
		}

		return reply(e, req, effects, ReplyFail, why)

	case OpExpire:
		if ok && h.State.Released() {
			return reply(e, req, effects, ReplySettle, ReasonNone)
		}

		return reply(e, req, effects, ReplyDone, ReasonNone)

	case OpSettle:
		if why != ReasonNone {
			return reply(e, req, effects, ReplyRefused, why)
		}

		return reply(e, req, effects, ReplyDone, ReasonNone)

	case OpCancel:
		// Canceling twice is fine.
		if why == ReasonSettled {
			return reply(e, req, effects, ReplyRefused, why)
		}

		return reply(e, req, effects, ReplyDone, ReasonNone)

	default:
		return reply(e, req, effects, ReplyDone, ReasonNone)
	}
}

// ProcessEvent takes the row.
func (s *Loading) ProcessEvent(ev Event, env Environment) (*Transition,
	error) {

	e, ok := ev.(Loaded)
	if !ok {
		return nil, ErrUnexpected
	}

	if e.Res == ResultOk {
		return s.found(e.Invoice, env), nil
	}
	if e.Res == ResultMissing {
		return s.missing(e.Invoice), nil
	}

	return reply(
		s.Inv.failed(e.Now, env), s.Req, nil, ReplyError, ReasonNone,
	), nil
}

// settleDoubt is the entry once the row is known. It holds no memory set, and
// it tells whether a row that we may have added is ours.
func (e Entry) settleDoubt(r *Row) Entry {
	e.Memory = false
	e.Stale = false
	e.Fails = 0

	// Nobody could touch the row that we may have added. So one that is
	// not new was there before.
	if e.Doubt && (r.State != InvoiceOpen || len(r.Htlcs) != 0) {
		e.Fresh = false
		e.Unpaid = false
	}
	e.Doubt = false

	return e
}

// found goes on with the row. A memory set ends here: its HTLCs are on the row,
// or the row is of another invoice.
func (s *Loading) found(r *Row, env Environment) *Transition {
	inv := s.Inv.settleDoubt(r)

	// The row was added for an HTLC that isn't on it.
	if inv.Unpaid && len(r.Htlcs) == 0 {
		return to(&Removing{Inv: inv, Req: s.Req}, Remove{})
	}
	inv.Unpaid = false

	cause := inv.Cause
	if cause == ReasonNone {
		cause = ReasonCanceled
	}
	inv.Cause = ReasonNone

	var effects []Effect
	if s.Inv.Memory {
		effects = append(effects, DropSet{})
	}
	inv, news := inv.publish(r, cause, env)
	effects = append(effects, news...)

	// The next tick decides anew what is due on the row.
	if s.Req.own() {
		return reply(inv, s.Req, effects, ReplyDone, ReasonNone)
	}
	if s.Req.Op == OpLook {
		h, ok := r.Find(s.Req.Key)
		if ok {
			return answer(inv, s.Req, effects, h)
		}

		return reply(inv, s.Req, effects, ReplyFresh, ReasonNone)
	}

	return issue(inv, s.Req, effects)
}

// missing goes on without a row. The set is the content of the memory set, if
// there is one.
func (s *Loading) missing(set *Row) *Transition {
	if !s.Inv.Memory {
		inv, effects := s.Inv.gone()

		// The first HTLC of a BOLT 12 invoice starts a memory set.
		if s.Req.Op == OpPay && s.Req.Source == SourceRebuilt {
			effects = append(effects, Evaluate{Req: s.Req})

			return to(&Evaluating{Inv: inv, Req: s.Req}, effects...)
		}

		return without(inv, s.Req, effects)
	}

	inv := s.Inv
	inv.Stale = false
	inv.Fails = 0
	inv.Cause = ReasonNone
	inv.Fresh = false

	if s.Req.Op == OpRefresh {
		return reply(inv, s.Req, nil, ReplyDone, ReasonNone)
	}

	// The set holds the hash.
	if s.Req.Op == OpAdd {
		return reply(inv, s.Req, nil, ReplyRefused, ReasonRecorded)
	}
	if s.Req.Op == OpLook {
		h, ok := set.Find(s.Req.Key)
		if ok {
			return answer(inv, s.Req, nil, h)
		}

		return reply(inv, s.Req, nil, ReplyFresh, ReasonNone)
	}

	return to(&Evaluating{Inv: inv, Req: s.Req}, Evaluate{Req: s.Req})
}

// without goes on with a request that found no row and no memory set.
func without(e Entry, req Request, effects []Effect) *Transition {
	if req.Op == OpAdd ||
		req.Op == OpPay && req.Source == SourceSpontaneous {

		effects = append(effects, AddRow{Req: req})

		return to(&Adding{Inv: e, Req: req}, effects...)
	}
	if req.Op == OpLook {
		return reply(e, req, effects, ReplyMissing, ReasonNone)
	}
	if req.Op == OpPay {
		return reply(e, req, effects, ReplyFail, ReasonNotFound)
	}

	// An HTLC without a record can't be released.
	if req.Op == OpExpire {
		return reply(e, req, effects, ReplyDone, ReasonNone)
	}

	return reply(e, req, effects, ReplyRefused, ReasonNotFound)
}

// ProcessEvent takes the memory set after the rules ran on it.
func (s *Evaluating) ProcessEvent(ev Event, env Environment) (*Transition,
	error) {

	e, ok := ev.(Evaluated)
	if !ok {
		return nil, ErrUnexpected
	}

	// A set that is released or canceled is written before anyone hears of
	// it.
	if e.Invoice.State != InvoiceOpen {
		return to(
			&Adding{Inv: s.Inv, Req: s.Req, Why: e.Why},
			AddRow{Req: s.Req},
		), nil
	}

	inv := s.Inv
	inv.Memory = true
	inv, effects := inv.publish(e.Invoice, e.Why, env)
	if holdsAny(e.Invoice.Htlcs) {
		effects = append(effects, KeepSet{})

		return conclude(
			inv, s.Req, effects, e.Invoice, e.Why,
		), nil
	}

	// Nothing is left of the set, or the first HTLC was refused.
	if s.Inv.Memory {
		effects = append(effects, DropSet{})
	}

	return conclude(Entry{}, s.Req, effects, e.Invoice, e.Why), nil
}

// holdsAny returns true if an HTLC is accepted.
func holdsAny(htlcs []Htlc) bool {
	for _, h := range htlcs {
		if h.State == HtlcAccepted {
			return true
		}
	}

	return false
}

// ProcessEvent takes the result of an insert.
func (s *Adding) ProcessEvent(ev Event, env Environment) (*Transition,
	error) {

	e, ok := ev.(Added)
	if !ok {
		return nil, ErrUnexpected
	}

	inv := s.Inv
	spontaneous := s.Req.Op == OpPay &&
		s.Req.Source == SourceSpontaneous

	switch {
	// The invoice is there, and its HTLC comes next.
	case e.Res == ResultOk && spontaneous:
		inv.Fresh = true
		inv.Unpaid = true

		return issue(inv, s.Req, nil), nil

	case e.Res == ResultOk:
		var effects []Effect
		if inv.Memory {
			effects = append(effects, DropSet{})
		}
		inv.Memory = false
		inv.Fresh = true

		inv, news := inv.publish(e.Invoice, s.Why, env)
		effects = append(effects, news...)

		return conclude(inv, s.Req, effects, e.Invoice, s.Why), nil

	// Another invoice has the hash or the address. A memory set can never
	// be written then, so it ends here.
	case e.Res != ResultUnknown:
		var effects []Effect
		if inv.Memory {
			inv, effects = inv.gone()
			effects = append(effects, DropSet{})
		}
		if s.Req.Op == OpPay {
			return reply(
				inv, s.Req, effects, ReplyFail, ReasonNotFound,
			), nil
		}

		return reply(
			inv, s.Req, effects, ReplyRefused, ReasonRecorded,
		), nil

	// The row may be there. It needs no hold for the HTLC: the row of a set
	// is only added once the set is done, and a spontaneous row without its
	// HTLC is removed. If we knew of an open row, then that one has the
	// hash, and we added nothing.
	default:
		if inv.Told != InvoiceOpen {
			inv.Fresh = true
			inv.Unpaid = spontaneous
			inv.Doubt = s.Req.Op == OpAdd || spontaneous
		}

		return reply(
			inv.failed(e.Now, env), s.Req, nil, ReplyError,
			ReasonNone,
		), nil
	}
}

// ProcessEvent takes the result of an update.
func (s *Writing) ProcessEvent(ev Event, env Environment) (*Transition,
	error) {

	e, ok := ev.(Wrote)
	if !ok {
		return nil, ErrUnexpected
	}

	inv := s.Inv
	if e.Res == ResultOk {
		_, recorded := e.Invoice.Find(s.Req.Key)
		if inv.Unpaid && !recorded {
			return s.unpaid(ReplyFail, e.Done.Why), nil
		}
		inv.Unpaid = false

		inv, effects := inv.publish(e.Invoice, e.Done.Why, env)

		// The entry can think that something is due since it knew a
		// part of the row only. If the whole row doesn't change its
		// mind, then it has to wait before it tries again.
		again := inv.due(e.Now, ^uint64(0)) == s.Req
		if e.Done.Act == ActNone && again {
			inv = inv.failed(e.Now, env)
		}

		return conclude(
			inv, s.Req, effects, e.Invoice, e.Done.Why,
		), nil
	}

	// No caller knows of the HTLC yet, so the row can go even if the HTLC
	// is on it.
	if inv.Unpaid {
		if e.Res == ResultMissing {
			return s.unpaid(ReplyFail, ReasonNotFound), nil
		}

		return s.unpaid(ReplyError, ReasonNone), nil
	}

	if e.Res == ResultUnknown || s.Req.own() {
		inv.Cause = e.Done.Why
		inv = inv.unsure(s.Req).failed(e.Now, env)
	}
	if e.Res == ResultMissing {
		return without(inv, s.Req, nil), nil
	}

	return reply(inv, s.Req, nil, ReplyError, ReasonNone), nil
}

// unpaid removes the row that was added for the HTLC of the request, and then
// replies.
func (s *Writing) unpaid(kind ReplyKind, why Reason) *Transition {
	return to(&Removing{
		Inv: s.Inv, Req: s.Req, Answer: Reply{Kind: kind, Why: why},
	}, Remove{})
}

// ProcessEvent takes the result of a delete.
func (s *Removing) ProcessEvent(ev Event, env Environment) (*Transition,
	error) {

	e, ok := ev.(Removed)
	if !ok {
		return nil, ErrUnexpected
	}

	if e.Res != ResultOk {
		return reply(
			s.Inv.failed(e.Now, env), s.Req, nil, ReplyError,
			ReasonNone,
		), nil
	}

	inv, effects := s.Inv.gone()
	if s.Answer.Kind != 0 {
		return reply(
			inv, s.Req, effects, s.Answer.Kind, s.Answer.Why,
		), nil
	}

	return without(inv, s.Req, effects), nil
}

// IsTerminal returns false, since an invoice can always get another request.
func (s *Idle) IsTerminal() bool { return false }

// IsTerminal returns false for a waiting state.
func (s *Loading) IsTerminal() bool { return false }

// IsTerminal returns false for a waiting state.
func (s *Evaluating) IsTerminal() bool { return false }

// IsTerminal returns false for a waiting state.
func (s *Adding) IsTerminal() bool { return false }

// IsTerminal returns false for a waiting state.
func (s *Writing) IsTerminal() bool { return false }

// IsTerminal returns false for a waiting state.
func (s *Removing) IsTerminal() bool { return false }

// String returns the name of the state.
func (s *Idle) String() string { return "Idle" }

// String returns the name of the state.
func (s *Loading) String() string { return "Loading" }

// String returns the name of the state.
func (s *Evaluating) String() string { return "Evaluating" }

// String returns the name of the state.
func (s *Adding) String() string { return "Adding" }

// String returns the name of the state.
func (s *Writing) String() string { return "Writing" }

// String returns the name of the state.
func (s *Removing) String() string { return "Removing" }
