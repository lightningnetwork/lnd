package invoices

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/lightningnetwork/lnd/actor"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/fn/v2"
	fsm "github.com/lightningnetwork/lnd/invoices/bolt12fsm"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/protofsm"
)

// This file runs the BOLT 12 state machine of a payment hash (package
// bolt12fsm) for the registry. The state machine decides what happens to the
// memory set of the hash: when the update runs on the row instead, when the
// set is kept, deleted, written or dropped, which HTLCs are held, settled or
// failed, when an MPP timer starts, and when the invoice clients learn of it.
// Its states make no calls: each transition returns its effects as data, in
// the outbox of the transition.
//
// Each hash with a memory set has one actor (package actor) that owns the
// protofsm state of the hash and the memory set, and interprets the effects.
// The registry sends it a message per request and gets the reply through
// Ask; it never reads or changes a memory set itself. The actor applies the
// request with protofsm.ApplyEvents and executes the outbox in order: it
// answers each query (a row lookup by hash, the update logic, the write of
// the row) and applies the answer as the next event, and it keeps or deletes
// the memory set. The effects that reach a link, an MPP timer or the invoice
// clients go back to the caller in the reply, which executes them after the
// reply (see bolt12Outcome).
//
// Lifetime: an actor is created by an HTLC update that carries a rebuilt
// invoice, the only request that can start a memory set. A hash without an
// actor is in the NoSet state, so a request for it runs on that state in the
// caller's goroutine; there it makes no query and only says whether the
// request goes to the row. When a request leaves the state machine in NoSet,
// the actor retires: it answers every later message as retired, and the
// registry removes it from bolt12Sets and stops it. A caller whose message
// reaches a retired or stopped actor removes it in the same way and retries,
// so a later request finds the hash without an actor, or a fresh one. Stop of
// the registry stops every actor.
//
// Locks: the registry lock is taken first, then bolt12SetsMtx, only to find,
// add or remove an actor; bolt12SetsMtx is never held across an Ask. An actor
// takes no registry lock and sends nothing to the event loop: it only calls
// the invoice database and the update callback of the request. The outcomes
// of a request (the resolutions of its HTLCs, the hodl subscription, the MPP
// timer, the Open event of a new row and the client notifications) go out
// from the caller after the reply. So a
// caller that holds the registry lock, and the MPP timer of the event loop,
// which does not, can both wait on an actor, and the actor never waits on
// either.

// errBolt12SettleWithoutRow is returned when the update logic settles the HTLC
// of a memory set without releasing the preimage. The state machine then
// refuses the settle, since only a written row can release the preimage.
var errBolt12SettleWithoutRow = errors.New("BOLT 12 set settled an HTLC " +
	"without a row")

// errBolt12SetRetries is returned when a request keeps meeting retired set
// actors.
var errBolt12SetRetries = errors.New("BOLT 12 set actor retired too often")

// bolt12SetAttempts bounds the attempts of a request that meets a retired
// actor. Each retry follows the retirement of another actor of the hash, so a
// request needs more than two attempts only under a stream of sets that end.
const bolt12SetAttempts = 16

// bolt12SetMailboxSize is the mailbox capacity of a set actor.
const bolt12SetMailboxSize = 16

// bolt12SetStopTimeout bounds the wait of the registry's Stop for its set
// actors to finish the request they serve.
const bolt12SetStopTimeout = time.Second

// bolt12RequestKind is the kind of an update request of a BOLT 12 set.
type bolt12RequestKind uint8

const (
	// bolt12ReqHtlc is an HTLC update.
	bolt12ReqHtlc bolt12RequestKind = iota

	// bolt12ReqTimer is the MPP timer of an HTLC.
	bolt12ReqTimer

	// bolt12ReqCancel is an invoice cancel.
	bolt12ReqCancel
)

// bolt12Request is the request an update of a BOLT 12 set serves.
type bolt12Request struct {
	kind bolt12RequestKind

	// circuit is the HTLC of an HTLC update or of a timer.
	circuit CircuitKey

	// verdict is filled by the update callback of an HTLC update with
	// what the generic update logic decided for the HTLC. It can be nil.
	verdict *bolt12Verdict
}

// bolt12Verdict is what the generic update logic decided for the HTLC of an
// HTLC update: its resolution, and whether the invoice clients learn the
// update. The update callback fills it when the actor runs the update; the
// actor reads it for the verdict of the states.
type bolt12Verdict struct {
	res    HtlcResolution
	notify bool
}

// bolt12HtlcRequest is the request of an HTLC update, whose callback fills
// verdict.
func bolt12HtlcRequest(circuit CircuitKey,
	verdict *bolt12Verdict) bolt12Request {

	return bolt12Request{
		kind: bolt12ReqHtlc, circuit: circuit, verdict: verdict,
	}
}

// bolt12TimerRequest is the request of the MPP timer of an HTLC.
func bolt12TimerRequest(circuit CircuitKey) bolt12Request {
	return bolt12Request{kind: bolt12ReqTimer, circuit: circuit}
}

// bolt12CancelRequest is the request of an invoice cancel.
func bolt12CancelRequest() bolt12Request {
	return bolt12Request{kind: bolt12ReqCancel}
}

// bolt12Keys gives circuit keys the HTLC keys of the state machine. Key n is
// circuits[n-1]. The keys of an actor live as long as the actor, so the HTLC
// keys in its state stay valid between requests.
type bolt12Keys struct {
	circuits []CircuitKey
}

// key returns the HTLC key of a circuit key, adding it when it is new.
func (k *bolt12Keys) key(circuit CircuitKey) fsm.HtlcKey {
	for n, c := range k.circuits {
		if c == circuit {
			return fsm.HtlcKey(n + 1)
		}
	}
	k.circuits = append(k.circuits, circuit)

	return fsm.HtlcKey(len(k.circuits))
}

// circuit returns the circuit key of an HTLC key.
func (k *bolt12Keys) circuit(key fsm.HtlcKey) (CircuitKey, bool) {
	if key == 0 || int(key) > len(k.circuits) {
		return CircuitKey{}, false
	}

	return k.circuits[key-1], true
}

// htlcs returns the HTLCs of an invoice as HTLCs of the state machine, in
// circuit key order, so that the same invoice always gives the same records.
func (k *bolt12Keys) htlcs(invoice *Invoice) []fsm.Htlc {
	circuits := make([]CircuitKey, 0, len(invoice.Htlcs))
	for c := range invoice.Htlcs {
		circuits = append(circuits, c)
	}
	sort.Slice(circuits, func(a, b int) bool {
		ca, cb := circuits[a], circuits[b]
		if ca.ChanID != cb.ChanID {
			return ca.ChanID.ToUint64() < cb.ChanID.ToUint64()
		}

		return ca.HtlcID < cb.HtlcID
	})

	htlcs := make([]fsm.Htlc, 0, len(circuits))
	for _, c := range circuits {
		var state fsm.HtlcState
		switch invoice.Htlcs[c].State {
		case HtlcStateAccepted:
			state = fsm.HtlcAccepted

		case HtlcStateCanceled:
			state = fsm.HtlcCanceled

		case HtlcStateSettled, HtlcStatePendingSettle:
			state = fsm.HtlcSettled
		}

		htlcs = append(htlcs, fsm.Htlc{Key: k.key(c), State: state})
	}

	return htlcs
}

// bolt12MsgKind is the kind of a message to a set actor.
type bolt12MsgKind uint8

const (
	// bolt12MsgUpdate is an update request: an HTLC update, a timer or a
	// cancel.
	bolt12MsgUpdate bolt12MsgKind = iota

	// bolt12MsgAdd asks whether a new invoice may take the hash.
	bolt12MsgAdd

	// bolt12MsgSpontaneous asks whether a spontaneous AMP HTLC under
	// the hash must fail because a memory set holds the hash.
	bolt12MsgSpontaneous

	// bolt12MsgForeign reports a row of another invoice under the hash,
	// found by the reference lookup of an arriving HTLC.
	bolt12MsgForeign

	// bolt12MsgSnapshot asks for a copy of the memory set.
	bolt12MsgSnapshot
)

// bolt12SetMsg is a message to the set actor of a payment hash.
type bolt12SetMsg struct {
	actor.BaseMessage

	kind bolt12MsgKind

	// req is the request of an update.
	req bolt12Request

	// circuit is the HTLC of a spontaneous invoice or of a foreign row.
	circuit CircuitKey

	// ctx is the context of the store calls of an update. The message
	// itself is sent and awaited without it, so that a request the actor
	// started always gets its reply.
	ctx context.Context //nolint:containedctx

	// rebuilt is the rebuilt invoice of an HTLC update, if any.
	rebuilt *Invoice

	// callback is the update callback of an update.
	callback InvoiceUpdateCallback
}

// MessageType names the message for the actor package.
func (m *bolt12SetMsg) MessageType() string {
	return "bolt12SetMsg"
}

// bolt12SetReply is the reply of a set actor.
type bolt12SetReply struct {
	// retired reports that the actor had retired before the message, so
	// the message was not served.
	retired bool

	// idle reports that the request left the hash without a memory set,
	// so the actor retired after it.
	idle bool

	// update is the result of an update or of a foreign row.
	update bolt12SetUpdate

	// err is the error the states returned to the caller.
	err error

	// refused reports that a new invoice may not take the hash, or that a
	// spontaneous AMP HTLC under the hash must fail.
	refused bool

	// dropped reports that the request deleted the memory set.
	dropped bool

	// snapshot is a copy of the memory set.
	snapshot *Invoice
}

// bolt12Outcome is an effect of the states that reaches a link, an MPP timer
// or the invoice clients: FailHtlc, SettleHtlc, HoldHtlc, StartTimer or
// NotifyClients. The actor takes no registry lock and sends nothing to the
// event loop, so it hands these effects to the caller in the reply, with the
// circuit and the accept data of the HTLC they name, and the caller executes
// them after the reply.
type bolt12Outcome struct {
	// effect is the effect of the states.
	effect fsm.Effect

	// circuit is the circuit key of the HTLC the effect names.
	circuit CircuitKey

	// acceptHeight and acceptTime are the accept data of the HTLC, as
	// the invoice records them.
	acceptHeight int32
	acceptTime   time.Time
}

// current reports whether the outcome is the one of the HTLC of the request.
func (o bolt12Outcome) current() bool {
	switch e := o.effect.(type) {
	case fsm.FailHtlc:
		return e.Current

	case fsm.SettleHtlc:
		return e.Current

	case fsm.HoldHtlc, fsm.StartTimer:
		return true
	}

	return false
}

// failResult returns the result of an outcome that fails an HTLC with a
// result the states fix, and false for any other outcome: a fail with the
// verdict of the update or with the MPP timeout takes its result from the
// caller.
func (o bolt12Outcome) failResult() (FailResolutionResult, bool) {
	f, ok := o.effect.(fsm.FailHtlc)
	if !ok {
		return 0, false
	}

	switch f.Code {
	case fsm.CodeInvoiceNotFound:
		return ResultInvoiceNotFound, true

	case fsm.CodeCanceled:
		return ResultCanceled, true
	}

	return 0, false
}

// bolt12Set is what the actor of a payment hash owns: the protofsm state of
// the hash, the memory set, and the HTLC keys of the states. The memory set
// is the invoice that the KeepSet and DeleteSet effects of the states keep
// and delete.
type bolt12Set struct {
	idb   InvoiceDB
	clock clock.Clock
	hash  lntypes.Hash

	state fsm.State
	keys  bolt12Keys

	// entry is the memory set of the hash, or nil.
	entry *Invoice
}

// newBolt12Set returns the set of a hash without a memory set.
func newBolt12Set(i *InvoiceRegistry, hash lntypes.Hash) *bolt12Set {
	return &bolt12Set{
		idb:   i.idb,
		clock: i.cfg.Clock,
		hash:  hash,
		state: fsm.Initial(),
	}
}

// bolt12Exec interprets the effects of the states for one request of a set:
// it answers the queries from the store and the update logic, keeps or
// deletes the memory set, and collects the rest for the reply. It takes no
// registry lock and sends no event.
type bolt12Exec struct {
	set *bolt12Set
	msg *bolt12SetMsg

	// ctx is the context of the store calls of the request.
	ctx context.Context //nolint:containedctx

	// start is the memory set when the request started.
	start *Invoice

	// current is the HTLC key of the HTLC of the request, if any.
	current fsm.HtlcKey

	// base is the invoice the update logic ran on, and updated is its
	// result.
	base    *Invoice
	updated *Invoice

	// err is the error of the last answer the states may not proceed
	// on: a store error, an update error, or ErrInvRefEquivocation for a
	// row of another invoice under the hash.
	err error

	// useRow is set when the request goes to the row.
	useRow bool

	reply bolt12SetReply
}

// serve applies the request of msg to the states of the set and interprets
// their effects: it applies an event with protofsm.ApplyEvents, executes the
// outbox in order, and applies the answer of a query as the next event,
// until a transition emits no query. It returns the reply of the request.
func (s *bolt12Set) serve(msg *bolt12SetMsg) *bolt12SetReply {
	ctx := msg.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	x := &bolt12Exec{set: s, msg: msg, ctx: ctx, start: s.entry}

	env := fsm.Environment{Hash: s.hash}
	for ev := x.event(); ev != nil; {
		next, outbox, daemon, err := protofsm.ApplyEvents(
			s.state, ev, env, nil,
		)
		s.state = next

		switch {
		case err != nil:
			return &bolt12SetReply{
				err: fmt.Errorf("BOLT 12 set %v: %w", s.hash,
					err),
			}

		case len(daemon) > 0:
			return &bolt12SetReply{
				err: fmt.Errorf("BOLT 12 set %v: unexpected "+
					"daemon events", s.hash),
			}
		}

		ev = nil
		for _, e := range outbox {
			log.Tracef("BOLT 12 set %v: effect %T", s.hash, e)

			if answer := x.execute(e); answer != nil {
				ev = answer
			}
		}
	}

	reply := x.finish()
	reply.idle = !fsm.HoldsSet(s.state)

	return reply
}

// event returns the request event of the message.
func (x *bolt12Exec) event() fsm.Event {
	msg := x.msg
	switch msg.kind {
	case bolt12MsgAdd:
		return fsm.AddInvoice{}

	case bolt12MsgSpontaneous:
		x.current = x.set.keys.key(msg.circuit)

		return fsm.SpontaneousInvoice{Key: x.current}

	case bolt12MsgForeign:
		x.current = x.set.keys.key(msg.circuit)

		return fsm.ForeignRowFound{Key: x.current}
	}

	switch msg.req.kind {
	case bolt12ReqHtlc:
		x.current = x.set.keys.key(msg.req.circuit)

		return fsm.HtlcUpdate{
			Key: x.current, Rebuilt: msg.rebuilt != nil,
		}

	case bolt12ReqTimer:
		x.current = x.set.keys.key(msg.req.circuit)

		return fsm.TimerFired{Key: x.current}
	}

	return fsm.CancelRequested{}
}

// execute executes one effect and returns the answer of a query, or nil for
// a command.
func (x *bolt12Exec) execute(e fsm.Effect) fsm.Event {
	switch e := e.(type) {
	case fsm.LookupByHash:
		return x.lookupByHash()

	case fsm.Evaluate:
		return x.evaluate(e.Base)

	case fsm.WriteRow:
		return x.writeRow()

	case fsm.KeepSet:
		x.set.entry = x.updated

	case fsm.DeleteSet:
		x.set.entry = nil
		x.reply.dropped = true

	case fsm.FailHtlc:
		x.outcome(e, e.Key)

	case fsm.SettleHtlc:
		x.outcome(e, e.Key)

	case fsm.HoldHtlc:
		x.outcome(e, e.Key)

	case fsm.StartTimer:
		x.outcome(e, e.Key)

	case fsm.NotifyClients:
		x.outcome(e, 0)

	case fsm.NotifyOpen:
		x.notifyOpen()

	case fsm.UseRow:
		x.useRow = true

	case fsm.ReturnError:
		x.returnError(e.Cause)

	// The registry classifies an arriving HTLC itself, before it sends
	// the update, so the states never emit these for it.
	case fsm.LookupReference:
		x.unexpected(e)

		return fsm.RowLookedUp{Lookup: fsm.LookupFault}

	case fsm.Rebuild:
		x.unexpected(e)

		return fsm.Rebuilt{}

	default:
		x.unexpected(e)
	}

	return nil
}

// unexpected records an effect the registry never needs.
func (x *bolt12Exec) unexpected(e fsm.Effect) {
	x.err = fmt.Errorf("BOLT 12 set %v: unexpected effect %T",
		x.set.hash, e)
}

// lookupByHash looks up the row of the hash. The lookup only checks if a row
// exists and whose it is, so its invoice is not used.
func (x *bolt12Exec) lookupByHash() fsm.RowLookedUp {
	var ans fsm.RowLookedUp

	row, err := x.set.idb.LookupInvoice(x.ctx, InvoiceRefByHash(x.set.hash))
	switch {
	case err == nil && x.start != nil && isOwnBolt12Row(&row, x.start):
		ans.Lookup = fsm.LookupRow
		ans.Own = true

		switch {
		case row.State == ContractCanceled:
			ans.Contract = fsm.ContractCanceled

		case row.State.PreimageReleased():
			ans.Contract = fsm.ContractReleased
		}

	case err == nil:
		ans.Lookup = fsm.LookupRow
		x.err = ErrInvRefEquivocation

	case isNoInvoiceRow(err):
		ans.Lookup = fsm.LookupNone

	case errors.Is(err, ErrInvRefEquivocation):
		ans.Lookup = fsm.LookupEquivocation
		x.err = err

	default:
		ans.Lookup = fsm.LookupFault
		x.err = err
	}

	return ans
}

// evaluate runs the update logic on a copy of the memory set or of the
// rebuilt invoice.
func (x *bolt12Exec) evaluate(base fsm.Base) fsm.Evaluated {
	var ans fsm.Evaluated

	x.base = x.start
	if base == fsm.BaseRebuilt {
		x.base = x.msg.rebuilt
	}
	if x.base == nil {
		ans.Err = true
		x.err = fmt.Errorf("BOLT 12 set %v: no invoice to update",
			x.set.hash)

		return ans
	}

	invoice, err := CopyInvoice(x.base)
	if err == nil {
		invoice, err = UpdateInvoice(
			&x.set.hash, invoice, x.set.clock.Now(),
			x.msg.callback, memoryInvoiceUpdater{},
		)
	}
	if err != nil {
		ans.Err = true
		x.err = err

		return ans
	}
	x.updated = invoice

	switch {
	case invoice.State.PreimageReleased():
		ans.Contract = fsm.ContractReleased

	case invoice.State == ContractCanceled:
		ans.Contract = fsm.ContractCanceled
	}
	ans.Htlcs = x.set.keys.htlcs(invoice)

	if x.msg.req.kind == bolt12ReqHtlc && x.msg.kind == bolt12MsgUpdate {
		ans.Verdict = x.verdict(invoice)
	}

	return ans
}

// verdict returns the verdict of an HTLC update: the state the update gave
// the HTLC, and what the update logic decided for the HTLC set and the
// invoice clients. An HTLC that the update did not add was refused.
func (x *bolt12Exec) verdict(invoice *Invoice) fsm.Verdict {
	var v fsm.Verdict

	circuit, _ := x.set.keys.circuit(x.current)
	htlc, ok := invoice.Htlcs[circuit]
	switch {
	case ok && htlc.State == HtlcStateAccepted:
		v.Res = fsm.ResAccept

	case ok && htlc.State.PreimageReleased():
		v.Res = fsm.ResSettle

	default:
		v.Res = fsm.ResFail
	}

	if decided := x.msg.req.verdict; decided != nil {
		fail, ok := decided.res.(*HtlcFailResolution)
		v.SetFailure = ok && fail.Outcome.IsSetFailure()
		v.Notify = decided.notify
	}

	return v
}

// writeRow writes the row of a released or canceled set.
func (x *bolt12Exec) writeRow() fsm.Written {
	var ans fsm.Written

	_, err := x.set.idb.AddInvoice(x.ctx, x.updated, x.set.hash)
	switch {
	// A row of another invoice took the hash or the payment address.
	// This is not an error of the link: another invoice can be added
	// under the hash.
	case errors.Is(err, ErrDuplicateInvoice),
		errors.Is(err, ErrDuplicatePayAddr):

		ans.Write = fsm.WriteDuplicate
		x.err = fmt.Errorf("BOLT 12 invoice %v: %w", x.set.hash,
			ErrInvRefEquivocation)

	// The row can be committed even so, for example when the commit
	// acknowledgement is lost. The next update finds it by hash.
	case err != nil:
		ans.Write = fsm.WriteFault
		x.err = fmt.Errorf("unable to write BOLT 12 invoice %v: %w",
			x.set.hash, err)
	}

	return ans
}

// outcome records an effect for the caller, with the circuit and the accept
// data of the HTLC it names, as the updated invoice or else the memory set
// records them.
func (x *bolt12Exec) outcome(e fsm.Effect, key fsm.HtlcKey) {
	o := bolt12Outcome{effect: e}
	if circuit, ok := x.set.keys.circuit(key); ok {
		o.circuit = circuit
		for _, inv := range []*Invoice{x.updated, x.start} {
			if inv == nil {
				continue
			}
			if htlc, ok := inv.Htlcs[circuit]; ok {
				o.acceptHeight = int32(htlc.AcceptHeight)
				o.acceptTime = htlc.AcceptTime

				break
			}
		}
	}

	x.reply.update.outcomes = append(x.reply.update.outcomes, o)
}

// notifyOpen records the Open event of the new row. The event shows the
// invoice as it was before the update. No one changes the base, so the event
// can keep it.
func (x *bolt12Exec) notifyOpen() {
	opened := *x.base
	opened.AddIndex = x.updated.AddIndex
	x.reply.update.opened = &opened
}

// returnError records the error the states return to the caller.
func (x *bolt12Exec) returnError(cause fsm.Cause) {
	switch {
	case cause == fsm.CauseHashHeld:
		x.reply.refused = true

	case cause == fsm.CauseForeign && x.err == nil:
		x.reply.err = fmt.Errorf("BOLT 12 set %v: %w", x.set.hash,
			ErrInvRefEquivocation)

	// The update logic settled the HTLC of a memory set without
	// releasing the preimage.
	case x.err == nil:
		x.reply.err = errBolt12SettleWithoutRow

	default:
		x.reply.err = x.err
	}
}

// finish returns the reply of the request.
func (x *bolt12Exec) finish() *bolt12SetReply {
	reply := x.reply
	reply.update.useRow = x.useRow

	switch x.msg.kind {
	// A spontaneous invoice fails when the states fail its HTLC.
	case bolt12MsgSpontaneous:
		for _, o := range reply.update.outcomes {
			if _, ok := o.effect.(fsm.FailHtlc); ok && o.current() {
				reply.refused = true
			}
		}

	case bolt12MsgUpdate:
		if !x.useRow && reply.err == nil {
			reply.update.invoice = x.updated
		}
	}

	return &reply
}

// bolt12SetBehavior is the behavior of the set actor of a payment hash. It
// owns the set of the hash: its protofsm state and its memory set.
type bolt12SetBehavior struct {
	set *bolt12Set

	// retired is set once a request left the hash without a memory set.
	retired bool
}

// Receive serves one message.
func (b *bolt12SetBehavior) Receive(_ context.Context,
	msg *bolt12SetMsg) fn.Result[*bolt12SetReply] {

	if b.retired {
		return fn.Ok(&bolt12SetReply{retired: true})
	}

	// A new actor has no memory set until the request that created it
	// arrives.
	if msg.kind == bolt12MsgSnapshot {
		if b.set.entry == nil {
			return fn.Ok(&bolt12SetReply{})
		}

		snapshot, err := CopyInvoice(b.set.entry)
		if err != nil {
			return fn.Err[*bolt12SetReply](err)
		}

		return fn.Ok(&bolt12SetReply{snapshot: snapshot})
	}

	reply := b.set.serve(msg)
	b.retired = reply.idle

	return fn.Ok(reply)
}

// bolt12SetActor is the set actor of a payment hash.
type bolt12SetActor struct {
	actor *actor.Actor[*bolt12SetMsg, *bolt12SetReply]
}

// bolt12SetActorOf returns the actor of the hash. When the hash has none, it
// starts one if create is set, and returns nil otherwise.
func (i *InvoiceRegistry) bolt12SetActorOf(hash lntypes.Hash,
	create bool) (*bolt12SetActor, error) {

	i.bolt12SetsMtx.Lock()
	defer i.bolt12SetsMtx.Unlock()

	if a, ok := i.bolt12Sets[hash]; ok || !create {
		return a, nil
	}
	if i.bolt12SetsStopped {
		return nil, ErrShuttingDown
	}

	i.bolt12SetSeq++
	a, err := actor.NewActor(actor.ActorConfig[*bolt12SetMsg,
		*bolt12SetReply]{

		ID: fmt.Sprintf("bolt12-set-%v-%d", hash, i.bolt12SetSeq),
		Behavior: &bolt12SetBehavior{
			set: newBolt12Set(i, hash),
		},
		MailboxSize: bolt12SetMailboxSize,
	})
	if err != nil {
		return nil, err
	}
	a.Start()

	setActor := &bolt12SetActor{actor: a}
	i.bolt12Sets[hash] = setActor

	return setActor, nil
}

// retireBolt12SetActor removes a retired or stopped actor of the hash, unless
// another actor already replaced it, and stops it.
func (i *InvoiceRegistry) retireBolt12SetActor(hash lntypes.Hash,
	a *bolt12SetActor) {

	i.bolt12SetsMtx.Lock()
	if i.bolt12Sets[hash] == a {
		delete(i.bolt12Sets, hash)
	}
	i.bolt12SetsMtx.Unlock()

	a.actor.Stop()
}

// askBolt12Set serves msg on the state machine of the hash: through its
// actor, or in the caller when the hash has none and msg cannot start a
// memory set. It must not be called with bolt12SetsMtx held.
func (i *InvoiceRegistry) askBolt12Set(hash lntypes.Hash,
	msg *bolt12SetMsg) *bolt12SetReply {

	create := msg.kind == bolt12MsgUpdate && msg.rebuilt != nil

	for range bolt12SetAttempts {
		a, err := i.bolt12SetActorOf(hash, create)
		if err != nil {
			return &bolt12SetReply{err: err}
		}

		// Without an actor the hash is in NoSet, and msg makes no
		// query there.
		if a == nil {
			if msg.kind == bolt12MsgSnapshot {
				return &bolt12SetReply{}
			}

			return newBolt12Set(i, hash).serve(msg)
		}

		// The message is sent and awaited without a deadline: an
		// actor that took a request always replies, so its outcome
		// and notifications are never lost.
		reply, err := a.actor.Ref().Ask(
			context.Background(), msg,
		).Await(context.Background()).Unpack()

		switch {
		case errors.Is(err, actor.ErrActorTerminated) ||
			(err == nil && reply.retired):

			i.retireBolt12SetActor(hash, a)

			continue

		case err != nil:
			return &bolt12SetReply{err: err}
		}

		if reply.idle {
			i.retireBolt12SetActor(hash, a)
		}

		return reply
	}

	return &bolt12SetReply{
		err: fmt.Errorf("BOLT 12 set %v: %w", hash,
			errBolt12SetRetries),
	}
}

// stopBolt12Sets stops every set actor and refuses new ones.
func (i *InvoiceRegistry) stopBolt12Sets() {
	i.bolt12SetsMtx.Lock()
	i.bolt12SetsStopped = true
	actors := make([]*bolt12SetActor, 0, len(i.bolt12Sets))
	for hash, a := range i.bolt12Sets {
		actors = append(actors, a)
		delete(i.bolt12Sets, hash)
	}
	i.bolt12SetsMtx.Unlock()

	// Stop every actor first, so that they wind down together, and then
	// wait a bounded time for each to finish the request it serves.
	for _, a := range actors {
		a.actor.Stop()
	}

	ctx, cancel := context.WithTimeout(
		context.Background(), bolt12SetStopTimeout,
	)
	defer cancel()

	for _, a := range actors {
		if err := a.actor.StopAndWait(ctx); err != nil {
			log.Debugf("BOLT 12 set actor did not stop: %v", err)

			return
		}
	}
}

// bolt12SetSnapshot returns a copy of the memory set of the hash, or nil.
func (i *InvoiceRegistry) bolt12SetSnapshot(hash lntypes.Hash) (*Invoice,
	error) {

	reply := i.askBolt12Set(hash, &bolt12SetMsg{kind: bolt12MsgSnapshot})

	return reply.snapshot, reply.err
}

// dropForeignBolt12Set tells the state machine of the hash that the reference
// lookup of the HTLC of circuit found a row of another invoice under the
// hash. A memory set of the hash can then never be written, so it goes and
// its held HTLCs fail.
func (i *InvoiceRegistry) dropForeignBolt12Set(hash lntypes.Hash,
	circuit CircuitKey) {

	reply := i.askBolt12Set(hash, &bolt12SetMsg{
		kind: bolt12MsgForeign, circuit: circuit,
	})
	if reply.err != nil {
		log.Errorf("BOLT 12 set hash=%v: %v", hash, reply.err)
	}
	if !reply.dropped {
		return
	}

	log.Warnf("Dropping BOLT 12 set hash=%v: another invoice holds the "+
		"payment hash", hash)

	// The caller fails the arriving HTLC itself.
	i.notifyBolt12Fails(reply.update.outcomes)
}

// notifyBolt12Fails sends the fails among the outcomes of a set whose result
// the states fix to the hodl subscriptions of their HTLCs: the held HTLCs of
// a set that goes, and the HTLCs of a canceled set. It returns the other
// outcomes, in order, for the caller of the request: the outcome of its HTLC,
// the fails with the verdict of the update, the settles, and the client
// notifications.
func (i *InvoiceRegistry) notifyBolt12Fails(
	outcomes []bolt12Outcome) []bolt12Outcome {

	var rest []bolt12Outcome
	for _, o := range outcomes {
		result, ok := o.failResult()
		if !ok || o.current() {
			rest = append(rest, o)

			continue
		}

		i.notifyHodlSubscribers(NewFailResolution(
			o.circuit, o.acceptHeight, result,
		))
	}

	return rest
}

// bolt12SetRefusesAdd asks the state machine of the hash whether a new
// invoice under the hash must be refused because a memory set holds the hash.
func (i *InvoiceRegistry) bolt12SetRefusesAdd(hash lntypes.Hash) bool {
	reply := i.askBolt12Set(hash, &bolt12SetMsg{kind: bolt12MsgAdd})

	return reply.refused
}

// bolt12SetHoldsHash asks the state machine of the hash whether a spontaneous
// HTLC under the hash must fail because a memory set holds the hash.
func (i *InvoiceRegistry) bolt12SetHoldsHash(hash lntypes.Hash,
	circuit CircuitKey) bool {

	reply := i.askBolt12Set(hash, &bolt12SetMsg{
		kind: bolt12MsgSpontaneous, circuit: circuit,
	})

	return reply.refused
}
