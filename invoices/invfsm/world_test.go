package invfsm

import (
	"slices"
	"testing"

	"github.com/lightningnetwork/lnd/protofsm"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// The model world runs the states of one invoice against a model of the store,
// the links and the clients. It checks the properties of
// docs/invoice_registry_requirements.md after every request.

const (
	testHold  = 100
	testDelta = 5
)

var testEnv = Environment{RetryMin: 10, RetryMax: 40}

// kind is the kind of the invoice in a model world.
type kind int

const (
	kindRegular kind = iota
	kindHold
	kindRebuilt
	kindSpontaneous
)

// fault is what the next store call does.
type fault int

const (
	faultNone fault = iota
	faultFail
	faultLostAck

	// faultForeign writes a row of another invoice under the hash right
	// before the insert of a memory set.
	faultForeign
)

// world is a model of what is around the states of one invoice.
type world struct {
	*rapid.T

	kind  kind
	env   Environment
	now   uint64
	h     uint64
	fault fault

	// foreign is true if the row is of another invoice.
	foreign bool

	// added is true if this run of the node added the row.
	added bool

	// why is why each HTLC was canceled.
	why map[HtlcKey]Reason

	// handed are the HTLCs that were handed in since the node started.
	handed map[HtlcKey]bool

	// orphan is true after a restart of the node between the insert of a
	// spontaneous invoice and its HTLC. Nothing remembers then that the row
	// was added for an HTLC, so it stays until it expires.
	orphan bool

	// healed is true once no more faults come.
	healed bool

	// row is the committed row, set is the content of the memory set, and
	// next is the evaluated content that is not kept or written yet.
	row  *Row
	set  *Row
	next *Row

	state State

	// pay is the fresh HTLC of the current request.
	pay Payment

	// reply is the answer to the current request.
	reply *Reply

	// waiting are the HTLCs that a link was told are held, and that it
	// waits for.
	waiting map[HtlcKey]bool

	// settled and failed are the HTLCs that a link was told are.
	settled map[HtlcKey]bool
	failed  map[HtlcKey]bool

	// htlcs are all HTLCs that the links carry.
	htlcs map[HtlcKey]Payment

	// told are the states that the clients heard of, in order.
	told []InvoiceState

	// writes counts the changes of the row.
	writes int
}

func newWorld(t *rapid.T) *world {
	w := &world{
		T:       t,
		kind:    kind(rapid.IntRange(0, 3).Draw(t, "kind")),
		env:     testEnv,
		now:     1000,
		h:       100,
		state:   &Idle{},
		waiting: make(map[HtlcKey]bool),
		settled: make(map[HtlcKey]bool),
		failed:  make(map[HtlcKey]bool),
		htlcs:   make(map[HtlcKey]Payment),
		why:     make(map[HtlcKey]Reason),
		handed:  make(map[HtlcKey]bool),
	}
	w.env.Collect = rapid.Bool().Draw(t, "collect")

	return w
}

// fresh returns a new invoice.
func (w *world) fresh() *Row {
	r := &Row{
		State:       InvoiceOpen,
		Hold:        w.kind == kindHold,
		HasPreimage: w.kind != kindHold,
		Value:       2,
		CltvDelta:   3,
		ExpiresAt:   w.now + 500,
	}
	if w.kind == kindSpontaneous {
		r.Value = 1
		r.ForceExpiry = true
	}

	return r
}

// copyRow returns a copy that shares nothing.
func copyRow(r *Row) *Row {
	if r == nil {
		return nil
	}
	c := *r
	c.Htlcs = slices.Clone(r.Htlcs)

	return &c
}

// decide runs the rules of a request.
func (w *world) decide(r *Row, req Request) Decision {
	switch req.Op {
	case OpPay:
		return DecidePay(r, w.pay)

	case OpSettle:
		return DecideSettle(r)

	case OpCancel:
		return DecideCancel(r, req.Force)

	case OpTimeout:
		return DecideTimeout(r, req.Key)

	case OpExpire:
		return DecideExpire(r, req.Key)

	case OpFinalize:
		return DecideOutcome(r, req.Key)

	default:
		w.Fatalf("no rules for %v", req)
		return Decision{}
	}
}

// apply does to an invoice what the store does for a decision.
func (w *world) apply(r *Row, req Request, d Decision) *Row {
	r = copyRow(r)

	add := func(state HtlcState) {
		r.Htlcs = append(r.Htlcs, Htlc{
			Key:          w.pay.Key,
			State:        state,
			Mine:         true,
			Amt:          w.pay.Amt,
			Total:        w.pay.Total,
			Expiry:       w.pay.Expiry,
			AcceptHeight: w.pay.Height,
			Deadline:     w.now + testHold,
		})
	}
	move := func(from, to HtlcState) {
		for i := range r.Htlcs {
			if r.Htlcs[i].State == from {
				r.Htlcs[i].State = to
				w.why[r.Htlcs[i].Key] = d.Why
			}
		}
	}

	switch d.Act {
	case ActNone:

	case ActJoin:
		state := HtlcAccepted
		if r.State == InvoicePending || r.State == InvoiceSettled {
			state = HtlcPending
		}
		add(state)

	case ActAccept:
		add(HtlcAccepted)
		r.State = InvoiceAccepted

	case ActRelease:
		add(HtlcAccepted)
		move(HtlcAccepted, HtlcPending)
		r.State = InvoicePending

	case ActCancelSet:
		move(HtlcAccepted, HtlcCanceled)

	case ActCancelHtlc:
		require.Equal(w, InvoiceOpen, r.State, "S-INV-6, S-INV-7")
		for i := range r.Htlcs {
			if r.Htlcs[i].Key == req.Key {
				if req.Op == OpTimeout {
					require.GreaterOrEqual(
						w, w.now, r.Htlcs[i].Deadline,
						"S-INV-6",
					)
				}
				r.Htlcs[i].State = HtlcCanceled
				w.why[req.Key] = d.Why
			}
		}

	case ActCancelInvoice:
		if req.Due && r.State == InvoiceAccepted && !r.ForceExpiry {
			require.LessOrEqual(
				w, r.MinExpiry(), w.h+testDelta, "S-INV-5",
			)
		}
		move(HtlcAccepted, HtlcCanceled)
		r.State = InvoiceCanceled

	case ActSettle:
		require.GreaterOrEqual(w, setAmt(r.Htlcs), r.Value, "S-PRE-2")
		move(HtlcAccepted, HtlcPending)
		r.State = InvoicePending

	case ActFinalize:
		lost, pending := false, false
		for i := range r.Htlcs {
			if r.Htlcs[i].Key == req.Key {
				r.Htlcs[i].State = HtlcSettled
				if !req.Paid {
					r.Htlcs[i].State = HtlcLost
				}
			}
			lost = lost || r.Htlcs[i].State == HtlcLost
			pending = pending || r.Htlcs[i].State == HtlcPending
		}
		if r.State == InvoicePending && !pending {
			r.State = InvoiceSettled
			if lost {
				r.State = InvoiceCanceled
			}
		}
	}

	return r
}

// store runs a write with the current fault.
func (w *world) store(write func()) Result {
	f := w.fault
	w.fault = faultNone
	if f != faultFail {
		write()
		w.writes++
	}
	if f == faultFail || f == faultLostAck {
		return ResultUnknown
	}

	return ResultOk
}

// query runs a query, and returns its answer.
func (w *world) query(e Effect) Event {
	switch q := e.(type) {
	case Load:
		if w.fault == faultFail || w.fault == faultLostAck {
			w.fault = faultNone
			return Loaded{Res: ResultUnknown, Now: w.now}
		}
		if w.row == nil {
			return Loaded{
				Res: ResultMissing, Invoice: copyRow(w.set),
				Now: w.now,
			}
		}

		return Loaded{Invoice: copyRow(w.row), Now: w.now}

	case Evaluate:
		set := w.set
		if set == nil {
			set = w.fresh()
		}
		d := w.decide(set, q.Req)
		w.next = w.apply(set, q.Req, d)

		return Evaluated{Invoice: copyRow(w.next), Why: d.Why}

	case AddRow:
		if w.fault == faultForeign {
			w.fault = faultNone
			w.writeForeign()
		}
		if w.fault == faultFail {
			w.fault = faultNone
			return Added{Res: ResultUnknown, Now: w.now}
		}
		if w.row != nil {
			return Added{Res: ResultRefused, Now: w.now}
		}
		row := w.next
		if row == nil || w.kind != kindRebuilt {
			row = w.fresh()
		}
		res := w.store(func() {
			w.row = copyRow(row)
			w.added = true
		})

		return Added{Res: res, Invoice: copyRow(row), Now: w.now}

	case Write:
		if w.row == nil || w.foreign && q.Req.Op == OpPay {
			return Wrote{Res: ResultMissing, Now: w.now}
		}
		d := w.decide(w.row, q.Req)
		next := w.apply(w.row, q.Req, d)
		if d.Act == ActNone {
			return Wrote{Invoice: next, Done: d, Now: w.now}
		}
		res := w.store(func() { w.row = next })

		return Wrote{
			Res: res, Invoice: copyRow(next), Done: d, Now: w.now,
		}

	case Remove:
		res := w.store(func() {
			w.row = nil
			w.added = false
		})

		return Removed{Res: res, Now: w.now}

	default:
		return nil
	}
}

// writeForeign writes a row of another invoice under the hash.
func (w *world) writeForeign() {
	if w.row != nil {
		return
	}
	w.row = w.fresh()
	w.foreign = true
}

// command runs a command, and checks what the links and clients may hear.
func (w *world) command(e Effect) {
	switch c := e.(type) {
	case KeepSet:
		w.set = w.next

	case DropSet:
		w.set = nil

	case SettleHtlc:
		require.True(w, w.waiting[c.Key], "S-SUB-1: %v", c)
		delete(w.waiting, c.Key)
		w.settle(c.Key)

	case FailHtlc:
		require.True(w, w.waiting[c.Key], "S-SUB-1: %v", c)
		delete(w.waiting, c.Key)
		w.fail(c.Key)
		if w.row != nil {
			if _, ok := w.row.Find(c.Key); ok {
				require.Equal(w, w.why[c.Key], c.Why)
			} else if w.foreign {
				require.Equal(w, ReasonNotFound, c.Why)
			}
		}

	case TellAdded:
		w.tell(InvoiceOpen)

	case TellState:
		w.tell(w.row.State)

	case CollectRow:
		require.Equal(w, InvoiceCanceled, w.row.State, "L-GC-1")
		for _, h := range w.row.Htlcs {
			require.Equal(w, HtlcCanceled, h.State, "L-GC-1")
		}

		// S-B12-3: the row of a BOLT 12 invoice stays.
		if w.kind != kindRebuilt || w.foreign {
			w.deleteRow()
		}

	case Reply:
		require.Nil(w, w.reply, "second reply")
		w.reply = &c
		if c.Kind == ReplyHeld {
			w.waiting[w.pay.Key] = true
		}
	}
}

// deleteRow deletes the row. One that comes later under the hash is a new
// invoice.
func (w *world) deleteRow() {
	w.row = nil
	w.foreign = false
	w.added = false
	w.told = nil
}

// tell is a client event.
func (w *world) tell(s InvoiceState) {
	require.NotNil(w, w.row, "S-CLI-1: told without a row")
	if n := len(w.told); n > 0 {
		require.Greater(w, s, w.told[n-1], "S-CLI-2")
	}
	w.told = append(w.told, s)
}

// settle is a settle that reaches a link.
func (w *world) settle(key HtlcKey) {
	require.NotNil(w, w.row, "S-PRE-1: released without a row")
	h, ok := w.row.Find(key)
	require.True(w, ok && h.State.Released(), "S-PRE-1: %v", h)
	require.False(w, w.failed[key], "S-OUT-1")
	w.settled[key] = true
}

// fail is a fail that reaches a link.
func (w *world) fail(key HtlcKey) {
	require.False(w, w.settled[key], "S-OUT-1")
	w.failed[key] = true
}

// apply runs an event to the end.
func (w *world) run(ev Event) {
	w.reply = nil
	for ev != nil {
		before := w.state
		next, out, _, err := protofsm.ApplyEvents(
			w.state, ev, w.env, nil,
		)
		require.NoError(w, err, "%v", before)
		w.state = next
		w.Logf("%v + %T%+v -> %v %T%+v", before, ev, ev, next, out, out)

		ev = nil
		for i, e := range out {
			answer := w.query(e)
			if answer != nil {
				require.Equal(w, len(out)-1, i, "query order")
				ev = answer

				continue
			}
			w.command(e)
		}
	}

	// The registry drops an entry that has nothing to do.
	if w.inv().Idle() {
		w.state = &Idle{}
	}
	w.check()
}

// inv returns the entry.
func (w *world) inv() Entry {
	idle, ok := w.state.(*Idle)
	require.True(w, ok, "state %v", w.state)

	return idle.Inv
}

// check checks what holds between requests.
func (w *world) check() {
	inv := w.inv()

	require.False(
		w, w.row != nil && w.set != nil && !inv.Stale && !w.foreign,
		"S-INV-2",
	)
	require.False(w, inv.Memory && w.set == nil, "memory without a set")
	require.False(w, inv.Memory != (w.set != nil), "set without an entry")

	for key := range w.waiting {
		require.True(w, hasHold(inv.Holds, key), "L-RES-1: no hold")
	}
	require.Len(w, inv.Waiters, len(w.waiting))

	// S-OUT-2: a failed HTLC is not on the invoice.
	for _, r := range []*Row{w.row, w.set} {
		if r == nil {
			continue
		}
		var accepted, released bool
		for _, h := range r.Htlcs {
			live := h.State == HtlcAccepted || h.State.Released()
			require.False(w, live && w.failed[h.Key],
				"S-OUT-2: %v of %+v", h, r)
			accepted = accepted || h.State == HtlcAccepted
			released = released || h.State.Released()
		}
		require.False(w, accepted && released, "S-SET-1")
	}

	if inv.Stale || w.row == nil {
		return
	}

	// A memory set learns of a foreign row at its next read.
	if inv.Memory && w.foreign {
		return
	}

	// An entry that isn't stale matches the row, or it is gone.
	if inv.State != 0 {
		require.Equal(w, w.row.State, inv.State)
	}
	for key := range w.waiting {
		h, _ := w.row.Find(key)
		require.Equal(w, HtlcAccepted, h.State, "L-RES-1")
	}
}

// arrive hands an HTLC to the registry, as the arrival path does.
func (w *world) arrive(p Payment) {
	p.Height = w.h
	w.pay = p
	writes := w.writes
	w.run(Start{Req: Request{Op: OpLook, Key: p.Key, Sub: 1}})
	if w.reply.Kind != ReplyError {
		w.handed[p.Key] = true
	}
	if w.reply.Kind != ReplyFresh && w.reply.Kind != ReplyMissing {
		if !w.inv().Unpaid && w.reply.Kind != ReplyError {
			require.Equal(w, writes, w.writes, "S-OUT-4")
		}
		w.resolve(p.Key)

		return
	}

	// A fault can also come between the two steps.
	req := Request{Op: OpPay, Key: p.Key, Sub: 1}
	switch {
	case w.kind == kindRebuilt && w.row == nil:
		req.Source = SourceRebuilt

	case w.kind == kindSpontaneous && w.reply.Kind == ReplyMissing:
		req.Source = SourceSpontaneous
	}
	w.drawFault()
	w.run(Start{Req: req})
	w.resolve(p.Key)

	// S-SPO-1: a spontaneous row has an HTLC, or it is about to go.
	if w.kind == kindSpontaneous && w.row != nil &&
		len(w.row.Htlcs) == 0 && !w.orphan {

		require.True(w, w.inv().Stale && w.inv().Unpaid, "S-SPO-1")
	}
}

// resolve handles the answer that a link got for an HTLC.
func (w *world) resolve(key HtlcKey) {
	switch w.reply.Kind {
	case ReplySettle:
		w.settle(key)

	case ReplyFail:
		w.fail(key)
		w.check()

	case ReplyHeld:

	// The link fails, and replays its HTLCs when it is back.
	case ReplyError:
		w.unsubscribe()

	default:
		w.Fatalf("unexpected reply %v", w.reply)
	}
}

// unsubscribe stops the link.
func (w *world) unsubscribe() {
	w.waiting = make(map[HtlcKey]bool)
	w.run(Unsubscribe{Sub: 1})
}

// drawFault arms a fault now and then.
func (w *world) drawFault() {
	if w.healed {
		return
	}
	w.fault = rapid.SampledFrom([]fault{
		faultNone, faultNone, faultNone, faultFail, faultLostAck,
		faultForeign,
	}).Draw(w.T, "fault")
	if w.fault == faultForeign && w.kind != kindRebuilt {
		w.fault = faultNone
	}
}

// tick runs everything that is due.
func (w *world) tick() {
	for i := 0; ; i++ {
		inv := w.inv()
		if inv.due(w.now, w.h+testDelta).Op == OpNone {
			return
		}
		require.Less(w, i, 100, "tick does not end")
		w.run(Tick{Now: w.now, Height: w.h + testDelta})
	}
}

// replay hands in all HTLCs that the links still carry.
func (w *world) replay() {
	keys := make([]HtlcKey, 0, len(w.htlcs))
	for key := range w.htlcs {
		if !w.failed[key] && !w.settled[key] {
			keys = append(keys, key)
		}
	}
	slices.SortFunc(keys, func(a, b HtlcKey) int {
		return int(a.Index) - int(b.Index)
	})
	for _, key := range keys {
		// The replay of another HTLC can have failed this one.
		if !w.failed[key] && !w.settled[key] {
			w.arrive(w.htlcs[key])
		}
	}
}

// step runs one random action.
func (w *world) step() {
	w.drawFault()

	t := w.T
	action := rapid.SampledFrom([]string{
		"pay", "pay", "pay", "replay", "restart link", "restart node",
		"time", "block", "add", "settle", "cancel", "expire",
		"outcome", "delete", "foreign",
	}).Draw(t, "action")

	switch action {
	case "pay":
		p := Payment{
			Key:     HtlcKey{Index: uint64(len(w.htlcs) + 1)},
			Set:     w.kind != kindSpontaneous,
			AddrOk:  true,
			Keysend: w.kind == kindSpontaneous,
			Amt:     rapid.Uint64Range(1, 2).Draw(t, "amt"),
			Total:   rapid.Uint64Range(2, 3).Draw(t, "total"),
			Expiry: w.h +
				rapid.Uint64Range(2, 20).Draw(t, "e"),
			RejectDelta: 4,
			CancelSet: rapid.IntRange(0, 9).Draw(
				t, "cancel set",
			) == 0,
		}
		if !p.Set {
			p.Total = 0
		}
		w.htlcs[p.Key] = p
		w.arrive(p)

	case "replay":
		if len(w.htlcs) == 0 {
			return
		}
		i := rapid.IntRange(1, len(w.htlcs)).Draw(t, "htlc")
		p := w.htlcs[HtlcKey{Index: uint64(i)}]
		if !w.failed[p.Key] && !w.settled[p.Key] {
			w.arrive(p)
		}

	case "restart link":
		w.unsubscribe()
		w.replay()

	case "restart node":
		w.orphan = w.row != nil && len(w.row.Htlcs) == 0
		w.waiting = make(map[HtlcKey]bool)
		w.handed = make(map[HtlcKey]bool)
		w.added = false
		w.state = &Idle{}
		w.set = nil
		w.fault = faultNone
		w.restore()
		w.told = nil
		w.replay()

	case "time":
		w.now += rapid.Uint64Range(1, 200).Draw(t, "time")
		w.tick()

	case "block":
		w.h += rapid.Uint64Range(1, 5).Draw(t, "blocks")
		w.tick()

	case "add":
		if w.kind == kindRegular || w.kind == kindHold {
			w.run(Start{Req: Request{Op: OpAdd}})
		}

	case "settle":
		if w.kind == kindHold {
			w.run(Start{Req: Request{Op: OpSettle}})
		}

	case "cancel":
		w.run(Start{Req: Request{Op: OpCancel, Force: true}})

	case "expire":
		if len(w.htlcs) == 0 {
			return
		}
		i := rapid.IntRange(1, len(w.htlcs)).Draw(t, "htlc")
		key := HtlcKey{Index: uint64(i)}
		w.run(Start{Req: Request{Op: OpExpire, Key: key}})
		switch w.reply.Kind {
		case ReplySettle:
			w.settle(key)

		// S-INV-7: the HTLC can't be released after this.
		case ReplyDone:
			w.failed[key] = true
			delete(w.waiting, key)
			w.check()
		}

	// The user can delete a canceled invoice, unless a preimage was let
	// go for it.
	case "delete":
		if w.row != nil && w.row.State == InvoiceCanceled &&
			!released(w.row.Htlcs) {

			w.deleteRow()
		}

	case "foreign":
		if w.kind == kindRebuilt {
			w.writeForeign()
		}

	case "outcome":
		w.outcomes(rapid.Bool().Draw(t, "paid"))
	}
}

// restore rebuilds the entry of a pending invoice after a restart of the node.
func (w *world) restore() {
	if w.row == nil {
		return
	}
	w.run(Start{Req: Request{Op: OpRefresh}})
}

// outcomes delivers the final outcome of all HTLCs that settled.
func (w *world) outcomes(paid bool) {
	for _, key := range w.inv().Pending {
		w.run(Start{Req: Request{
			Op: OpFinalize, Key: key, Paid: paid,
		}})
	}
}

// heal lets everything work again, and checks the liveness properties.
func (w *world) heal() {
	w.fault = faultNone
	w.healed = true

	// Without a replay or a new request, the waiters hear of everything
	// that the row says.
	w.now += testEnv.RetryMax
	w.h++
	w.tick()
	require.False(w, w.inv().Stale, "still stale")
	w.check()
	if n := len(w.told); n > 0 && w.row != nil && !w.foreign {
		require.Equal(w, w.row.State, w.told[n-1], "L-CLI-1")
	}
	if w.added {
		require.NotEmpty(w, w.told, "L-CLI-1: not told of the add")
		require.Equal(w, InvoiceOpen, w.told[0], "L-CLI-1")
	}

	// The MPP timers run even if no link comes back.
	if rapid.Bool().Draw(w.T, "links gone") {
		w.now += testHold
		w.tick()
		for _, r := range []*Row{w.row, w.set} {
			if r == nil || r.State != InvoiceOpen {
				continue
			}
			for _, h := range r.Htlcs {
				late := h.State == HtlcAccepted &&
					w.handed[h.Key]
				require.False(w, late, "L-MPP-1")
			}
		}
	}

	w.replay()
	w.now += testHold
	w.tick()
	w.outcomes(true)
	if w.row != nil {
		require.False(w, setHas(w.row.Htlcs, HtlcPending), "L-FIN-1")
	}
	if w.row != nil && w.row.State == InvoiceOpen {
		require.Empty(w, w.waiting, "L-MPP-1")
	}

	w.now += 1000
	w.h += 1000
	w.tick()
	require.Empty(w, w.waiting, "L-EXP-2")
	require.True(w, w.inv().Idle(), "L-EXP-1: %+v", w.inv())
	for key := range w.htlcs {
		require.True(w, w.settled[key] || w.failed[key], "L-RES-1")
	}
	if w.kind == kindSpontaneous && w.row != nil && !w.orphan {
		require.NotEmpty(w, w.row.Htlcs, "S-SPO-1")
	}
}

// TestEntryWorld runs random requests with faults against the model world.
func TestEntryWorld(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		w := newWorld(t)
		steps := rapid.IntRange(1, 25).Draw(t, "steps")
		for range steps {
			w.step()
		}
		w.heal()
	})
}
