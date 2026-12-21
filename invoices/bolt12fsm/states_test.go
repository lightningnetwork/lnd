package bolt12fsm

import (
	"fmt"
	"testing"

	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/protofsm"
	"github.com/stretchr/testify/require"
)

// The current HTLC of the table cases.
const k HtlcKey = 9

// acc, can and set are shorthands for HTLC records.
func acc(key HtlcKey) Htlc { return Htlc{Key: key, State: HtlcAccepted} }
func can(key HtlcKey) Htlc { return Htlc{Key: key, State: HtlcCanceled} }
func set(key HtlcKey) Htlc { return Htlc{Key: key, State: HtlcSettled} }

// memory returns a memory set of htlcs.
func memory(htlcs ...Htlc) Set {
	return Set{Held: true, Htlcs: htlcs}
}

// holding returns the idle state of a memory set of htlcs.
func holding(htlcs ...Htlc) State {
	return &Holding{Htlcs: htlcs}
}

// The requests of the table cases.
var (
	arriveReq = Request{
		Op: OpArrive, Key: k, Material: true, RefHasHash: true,
	}
	arriveMemReq = Request{
		Op: OpArrive, Key: k, Material: true, RefHasHash: true,
		InMemory: true,
	}
	htlcReq   = Request{Op: OpHtlc, Key: k, Rebuilt: true}
	timerReq  = Request{Op: OpTimer, Key: k}
	cancelReq = Request{Op: OpCancel}

	arrive = HtlcArrived{Key: k, Material: true, RefHasHash: true}
)

// Names of the enum values, for the recorded calls.
var (
	codeNames = [...]string{
		"", "InvoiceNotFound", "ReplayToCanceled", "Canceled",
		"MppTimeout", "Verdict",
	}
	causeNames = [...]string{"", "Store", "Update", "Foreign", "HashHeld"}
	baseNames  = [...]string{
		"", "Row", "Spontaneous", "Memory", "Rebuilt",
	}
	contractNames = [...]string{"Open", "Released", "Canceled"}
)

// keyName renders a key of the table cases.
func keyName(key HtlcKey) string {
	if key == k {
		return "k"
	}

	return fmt.Sprint(uint64(key))
}

// testEnv is the environment of the tests.
var testEnv = Environment{Hash: [32]byte{1}}

// render renders each effect of an outbox as a string, for the table.
func render(effects []Effect) []string {
	var out []string
	for _, e := range effects {
		out = append(out, renderEffect(e))
	}

	return out
}

// renderEffect renders one effect.
func renderEffect(e Effect) string {
	switch e := e.(type) {
	case LookupReference:
		return fmt.Sprintf("LookupReference(%s)", keyName(e.Key))

	case LookupByHash:
		return "LookupByHash"

	case Rebuild:
		return fmt.Sprintf("Rebuild(%s)", keyName(e.Key))

	case Evaluate:
		return fmt.Sprintf("Evaluate(%s, %s)", keyName(e.Key),
			baseNames[e.Base])

	case WriteRow:
		return fmt.Sprintf("WriteRow(%s, %s)", keyName(e.Key),
			contractNames[e.Contract])

	case KeepSet:
		return "KeepSet"

	case DeleteSet:
		return "DeleteSet"

	case FailHtlc:
		s := fmt.Sprintf("Fail(%s, %s", keyName(e.Key),
			codeNames[e.Code])
		if e.Current {
			s += ", current"
		}
		if e.SetEnd {
			s += ", setEnd"
		}

		return s + ")"

	case SettleHtlc:
		if e.Current {
			return fmt.Sprintf("Settle(%s, current)",
				keyName(e.Key))
		}

		return fmt.Sprintf("Settle(%s)", keyName(e.Key))

	case HoldHtlc:
		return fmt.Sprintf("Hold(%s)", keyName(e.Key))

	case StartTimer:
		return fmt.Sprintf("StartTimer(%s)", keyName(e.Key))

	case Proceed:
		return fmt.Sprintf("Proceed(%s, %s)", keyName(e.Key),
			baseNames[e.Base])

	case UseRow:
		return fmt.Sprintf("UseRow(%s)", keyName(e.Key))

	case NotifyOpen:
		return "NotifyOpen"

	case NotifyClients:
		return "NotifyClients"

	case ReturnError:
		return fmt.Sprintf("ReturnError(%s, %s)", keyName(e.Key),
			causeNames[e.Cause])
	}

	return fmt.Sprintf("unknown %T", e)
}

// emitted returns the internal events, the daemon events and the outbox of a
// transition.
func emitted(tr *Transition) ([]Event, protofsm.DaemonEventSet, []Effect) {
	var (
		internal []Event
		daemon   protofsm.DaemonEventSet
		outbox   []Effect
	)
	tr.NewEvents.WhenSome(func(e protofsm.EmittedEvent[Event, Effect]) {
		internal = e.InternalEvent
		daemon = e.ExternalEvents
		outbox = e.Outbox
	})

	return internal, daemon, outbox
}

// outboxOf returns the outbox of a transition.
func outboxOf(tr *Transition) []Effect {
	_, _, outbox := emitted(tr)

	return outbox
}

// stateCase is one row of the table: a state, an event, and the exact next
// state and environment calls, or a refusal as busy.
type stateCase struct {
	name  string
	state State
	event Event
	next  State
	calls []string
	busy  bool
}

// stateCases lists one case per branch of the transitions.
//
//nolint:lll // One entry per branch.
func stateCases() []stateCase {
	return []stateCase{
		{
			name:  "add under the hash of a memory set is refused",
			state: holding(acc(1)),
			event: AddInvoice{},
			next:  holding(acc(1)),
			calls: []string{"ReturnError(0, HashHeld)"},
		},
		{
			name:  "add without a memory set goes to the store",
			state: &NoSet{},
			event: AddInvoice{},
			next:  &NoSet{},
			calls: []string{"UseRow(0)"},
		},
		{
			name: "add while busy is refused",
			state: &AwaitingRow{
				HtlcSet: memory(acc(1)), Req: cancelReq,
			},
			event: AddInvoice{},
			busy:  true,
		},
		{
			name:  "arrival looks up its reference",
			state: &NoSet{},
			event: arrive,
			next:  &AwaitingArrival{HtlcSet: Set{}, Req: arriveReq},
			calls: []string{"LookupReference(k)"},
		},
		{
			name: "request while busy is refused",
			state: &AwaitingRebuild{
				HtlcSet: memory(acc(1)), Req: arriveReq,
			},
			event: arrive,
			busy:  true,
		},
		{
			name:  "spontaneous under a memory set fails",
			state: holding(acc(1)),
			event: SpontaneousInvoice{Key: k},
			next:  holding(acc(1)),
			calls: []string{"Fail(k, InvoiceNotFound, current)"},
		},
		{
			name:  "spontaneous without a memory set uses the row",
			state: &NoSet{},
			event: SpontaneousInvoice{Key: k},
			next:  &NoSet{},
			calls: []string{"UseRow(k)"},
		},
		{
			name:  "update without set or rebuild uses the row",
			state: &NoSet{},
			event: HtlcUpdate{Key: k},
			next:  &NoSet{},
			calls: []string{"UseRow(k)"},
		},
		{
			name:  "update of a rebuilt invoice evaluates it",
			state: &NoSet{},
			event: HtlcUpdate{Key: k, Rebuilt: true},
			next: &AwaitingEvaluation{
				HtlcSet: Set{}, Req: htlcReq,
			},
			calls: []string{"Evaluate(k, Rebuilt)"},
		},
		{
			name:  "update of a memory set looks up its row",
			state: holding(acc(1)),
			event: HtlcUpdate{Key: k, Rebuilt: true},
			next: &AwaitingRow{
				HtlcSet: memory(acc(1)), Req: htlcReq,
			},
			calls: []string{"LookupByHash"},
		},
		{
			name:  "timer without a set uses the row",
			state: &NoSet{},
			event: TimerFired{Key: k},
			next:  &NoSet{},
			calls: []string{"UseRow(k)"},
		},
		{
			name:  "timer of a memory set looks up the row by hash",
			state: holding(acc(k)),
			event: TimerFired{Key: k},
			next: &AwaitingRow{
				HtlcSet: memory(acc(k)), Req: timerReq,
			},
			calls: []string{"LookupByHash"},
		},
		{
			name:  "cancel without a set uses the row",
			state: &NoSet{},
			event: CancelRequested{},
			next:  &NoSet{},
			calls: []string{"UseRow(0)"},
		},
		{
			name:  "cancel of a memory set looks up its row",
			state: holding(acc(1)),
			event: CancelRequested{},
			next: &AwaitingRow{
				HtlcSet: memory(acc(1)), Req: cancelReq,
			},
			calls: []string{"LookupByHash"},
		},
		{
			name: "restart forgets the set and the request",
			state: &AwaitingWrite{
				HtlcSet: memory(acc(1)), Req: htlcReq,
				Contract: ContractOpen, Verdict: Verdict{},
			},
			event: Restart{},
			next:  &NoSet{},
		},
		{
			name: "arrival with a row uses the row",
			state: &AwaitingArrival{
				HtlcSet: memory(acc(1)), Req: arriveReq,
			},
			event: RowLookedUp{Lookup: LookupRow},
			next:  holding(acc(1)),
			calls: []string{"UseRow(k)"},
		},
		{
			name: "arrival under a foreign row drops the set",
			state: &AwaitingArrival{
				HtlcSet: memory(acc(1), can(2)), Req: arriveReq,
			},
			event: RowLookedUp{Lookup: LookupEquivocation},
			next:  &NoSet{},
			calls: []string{
				"DeleteSet", "Fail(1, InvoiceNotFound, setEnd)",
				"Fail(k, InvoiceNotFound, current)",
			},
		},
		{
			name: "arrival under a foreign row without a set " +
				"fails",
			state: &AwaitingArrival{HtlcSet: Set{}, Req: arriveReq},
			event: RowLookedUp{Lookup: LookupEquivocation},
			next:  &NoSet{},
			calls: []string{"Fail(k, InvoiceNotFound, current)"},
		},
		{
			name: "arrival lookup fault goes to the caller",
			state: &AwaitingArrival{
				HtlcSet: memory(acc(1)), Req: arriveReq,
			},
			event: RowLookedUp{Lookup: LookupFault},
			next:  holding(acc(1)),
			calls: []string{"ReturnError(k, Store)"},
		},
		{
			name: "replay of a held HTLC is held again",
			state: &AwaitingArrival{
				HtlcSet: memory(acc(k)), Req: arriveReq,
			},
			event: RowLookedUp{Lookup: LookupNone},
			next:  holding(acc(k)),
			calls: []string{"Hold(k)", "StartTimer(k)"},
		},
		{
			name: "replay of a canceled record fails",
			state: &AwaitingArrival{
				HtlcSet: memory(acc(1), can(k)), Req: arriveReq,
			},
			event: RowLookedUp{Lookup: LookupNone},
			next:  holding(acc(1), can(k)),
			calls: []string{"Fail(k, ReplayToCanceled, current)"},
		},
		{
			name: "replay of a settled record is refused",
			state: &AwaitingArrival{
				HtlcSet: memory(acc(1), set(k)), Req: arriveReq,
			},
			event: RowLookedUp{Lookup: LookupNone},
			next:  holding(acc(1), set(k)),
			calls: []string{"ReturnError(k, Update)"},
		},
		{
			name: "new HTLC of a memory set is rebuilt",
			state: &AwaitingArrival{
				HtlcSet: memory(acc(1)), Req: arriveReq,
			},
			event: RowLookedUp{Lookup: LookupNone},
			next: &AwaitingRebuild{
				HtlcSet: memory(acc(1)), Req: arriveMemReq,
			},
			calls: []string{"Rebuild(k)"},
		},
		{
			name: "HTLC without material cannot join a memory set",
			state: &AwaitingArrival{
				HtlcSet: memory(acc(1)),
				Req: Request{
					Op: OpArrive, Key: k, RefHasHash: true,
				},
			},
			event: RowLookedUp{Lookup: LookupNone},
			next:  holding(acc(1)),
			calls: []string{"Fail(k, InvoiceNotFound, current)"},
		},
		{
			name: "reference without hash does not see the set",
			state: &AwaitingArrival{
				HtlcSet: memory(acc(1)),
				Req: Request{
					Op: OpArrive, Key: k, Material: true,
				},
			},
			event: RowLookedUp{Lookup: LookupNone},
			next: &AwaitingRebuild{
				HtlcSet: memory(acc(1)),
				Req: Request{
					Op: OpArrive, Key: k, Material: true,
				},
			},
			calls: []string{"Rebuild(k)"},
		},
		{
			name: "spontaneous arrival proceeds",
			state: &AwaitingArrival{
				HtlcSet: memory(acc(1)),
				Req: Request{
					Op: OpArrive, Key: k, Spontaneous: true,
				},
			},
			event: RowLookedUp{Lookup: LookupNone},
			next:  holding(acc(1)),
			calls: []string{"Proceed(k, Spontaneous)"},
		},
		{
			name: "HTLC without row or material fails",
			state: &AwaitingArrival{
				HtlcSet: Set{},
				Req: Request{
					Op: OpArrive, Key: k, RefHasHash: true,
				},
			},
			event: RowLookedUp{Lookup: LookupNone},
			next:  &NoSet{},
			calls: []string{"Fail(k, InvoiceNotFound, current)"},
		},
		{
			name:  "refused rebuild fails the HTLC",
			state: &AwaitingRebuild{HtlcSet: Set{}, Req: arriveReq},
			event: Rebuilt{},
			next:  &NoSet{},
			calls: []string{"Fail(k, InvoiceNotFound, current)"},
		},
		{
			name:  "rebuild without set proceeds on the rebuilt",
			state: &AwaitingRebuild{HtlcSet: Set{}, Req: arriveReq},
			event: Rebuilt{OK: true},
			next:  &NoSet{},
			calls: []string{"Proceed(k, Rebuilt)"},
		},
		{
			name: "rebuild with set proceeds on the set",
			state: &AwaitingRebuild{
				HtlcSet: memory(acc(1)), Req: arriveMemReq,
			},
			event: Rebuilt{OK: true},
			next:  holding(acc(1)),
			calls: []string{"Proceed(k, Memory)"},
		},
		{
			name: "own row replaces the memory set",
			state: &AwaitingRow{
				HtlcSet: memory(acc(1)), Req: htlcReq,
			},
			event: RowLookedUp{Lookup: LookupRow, Own: true},
			next:  &NoSet{},
			calls: []string{"DeleteSet", "UseRow(k)"},
		},
		{
			name: "own canceled row fails the held HTLCs",
			state: &AwaitingRow{
				HtlcSet: memory(acc(1), can(2), acc(k)),
				Req:     timerReq,
			},
			event: RowLookedUp{
				Lookup: LookupRow, Own: true,
				Contract: ContractCanceled,
			},
			next: &NoSet{},
			calls: []string{
				"DeleteSet", "Fail(1, Canceled, setEnd)",
				"Fail(k, Canceled, setEnd)", "UseRow(k)",
			},
		},
		{
			name: "own released row leaves the held HTLCs to " +
				"replays",
			state: &AwaitingRow{
				HtlcSet: memory(acc(1)), Req: cancelReq,
			},
			event: RowLookedUp{
				Lookup: LookupRow, Own: true,
				Contract: ContractReleased,
			},
			next:  &NoSet{},
			calls: []string{"DeleteSet", "UseRow(0)"},
		},
		{
			name: "foreign row drops the set for an HTLC",
			state: &AwaitingRow{
				HtlcSet: memory(acc(1), can(2)), Req: htlcReq,
			},
			event: RowLookedUp{Lookup: LookupRow},
			next:  &NoSet{},
			calls: []string{
				"DeleteSet", "Fail(1, InvoiceNotFound, setEnd)",
				"Fail(k, InvoiceNotFound, current)",
			},
		},
		{
			name: "foreign row drops the set for a timer",
			state: &AwaitingRow{
				HtlcSet: memory(acc(k)), Req: timerReq,
			},
			event: RowLookedUp{Lookup: LookupRow},
			next:  &NoSet{},
			calls: []string{
				"DeleteSet", "Fail(k, InvoiceNotFound, setEnd)",
			},
		},
		{
			name: "foreign row drops the set for a cancel",
			state: &AwaitingRow{
				HtlcSet: memory(acc(1)), Req: cancelReq,
			},
			event: RowLookedUp{Lookup: LookupRow},
			next:  &NoSet{},
			calls: []string{
				"DeleteSet", "Fail(1, InvoiceNotFound, setEnd)",
				"ReturnError(0, Foreign)",
			},
		},
		{
			name: "equivocation by hash fails without a drop",
			state: &AwaitingRow{
				HtlcSet: memory(acc(1)), Req: htlcReq,
			},
			event: RowLookedUp{Lookup: LookupEquivocation},
			next:  holding(acc(1)),
			calls: []string{"Fail(k, InvoiceNotFound, current)"},
		},
		{
			name: "no row evaluates the memory set",
			state: &AwaitingRow{
				HtlcSet: memory(acc(1)), Req: htlcReq,
			},
			event: RowLookedUp{Lookup: LookupNone},
			next: &AwaitingEvaluation{
				HtlcSet: memory(acc(1)), Req: htlcReq,
			},
			calls: []string{"Evaluate(k, Memory)"},
		},
		{
			name: "update lookup fault goes to the caller",
			state: &AwaitingRow{
				HtlcSet: memory(acc(1)), Req: htlcReq,
			},
			event: RowLookedUp{Lookup: LookupFault},
			next:  holding(acc(1)),
			calls: []string{"ReturnError(k, Store)"},
		},
		{
			name: "evaluation error goes to the caller",
			state: &AwaitingEvaluation{
				HtlcSet: memory(acc(1)), Req: htlcReq,
			},
			event: Evaluated{Err: true},
			next:  holding(acc(1)),
			calls: []string{"ReturnError(k, Update)"},
		},
		{
			name: "released invoice is written first",
			state: &AwaitingEvaluation{
				HtlcSet: memory(acc(1)), Req: htlcReq,
			},
			event: Evaluated{
				Contract: ContractReleased,
				Htlcs:    []Htlc{set(1), set(k)},
				Verdict:  Verdict{Res: ResSettle},
			},
			next: &AwaitingWrite{
				HtlcSet: memory(acc(1)), Req: htlcReq,
				Next:     []Htlc{set(1), set(k)},
				Contract: ContractReleased,
				Verdict:  Verdict{Res: ResSettle},
			},
			calls: []string{"WriteRow(k, Released)"},
		},
		{
			name: "accepted HTLC joins the memory set",
			state: &AwaitingEvaluation{
				HtlcSet: memory(acc(1)), Req: htlcReq,
			},
			event: Evaluated{
				Htlcs:   []Htlc{acc(1), acc(k)},
				Verdict: Verdict{Res: ResAccept},
			},
			next:  holding(acc(1), acc(k)),
			calls: []string{"KeepSet", "Hold(k)", "StartTimer(k)"},
		},
		{
			name: "first accepted HTLC starts a memory set",
			state: &AwaitingEvaluation{
				HtlcSet: Set{}, Req: htlcReq,
			},
			event: Evaluated{
				Htlcs:   []Htlc{acc(k)},
				Verdict: Verdict{Res: ResAccept, Notify: true},
			},
			next: holding(acc(k)),
			calls: []string{
				"KeepSet", "Hold(k)", "StartTimer(k)",
				"NotifyClients",
			},
		},
		{
			name: "set failure fails the canceled records",
			state: &AwaitingEvaluation{
				HtlcSet: memory(acc(1), acc(2)), Req: htlcReq,
			},
			event: Evaluated{
				Htlcs: []Htlc{can(1), acc(2), can(k)},
				Verdict: Verdict{
					Res: ResFail, SetFailure: true,
				},
			},
			next: holding(can(1), acc(2), can(k)),
			calls: []string{
				"KeepSet", "Fail(k, Verdict, current)",
				"Fail(1, Verdict)",
			},
		},
		{
			name: "set without accepted HTLCs goes",
			state: &AwaitingEvaluation{
				HtlcSet: memory(acc(1)), Req: htlcReq,
			},
			event: Evaluated{
				Htlcs:   []Htlc{can(1)},
				Verdict: Verdict{Res: ResFail},
			},
			next: &NoSet{},
			calls: []string{
				"DeleteSet", "Fail(k, Verdict, current)",
			},
		},
		{
			name: "failed first HTLC leaves no set",
			state: &AwaitingEvaluation{
				HtlcSet: Set{}, Req: htlcReq,
			},
			event: Evaluated{Verdict: Verdict{Res: ResFail}},
			next:  &NoSet{},
			calls: []string{"Fail(k, Verdict, current)"},
		},
		{
			name: "timer cancels its held HTLC",
			state: &AwaitingEvaluation{
				HtlcSet: memory(acc(k), acc(2)), Req: timerReq,
			},
			event: Evaluated{Htlcs: []Htlc{can(k), acc(2)}},
			next:  holding(can(k), acc(2)),
			calls: []string{
				"KeepSet", "Fail(k, MppTimeout, current)",
			},
		},
		{
			name: "timer of the last held HTLC deletes the set",
			state: &AwaitingEvaluation{
				HtlcSet: memory(acc(k)), Req: timerReq,
			},
			event: Evaluated{Htlcs: []Htlc{can(k)}},
			next:  &NoSet{},
			calls: []string{
				"DeleteSet", "Fail(k, MppTimeout, current)",
			},
		},
		{
			name: "timer of an HTLC the set does not hold",
			state: &AwaitingEvaluation{
				HtlcSet: memory(acc(1)), Req: timerReq,
			},
			event: Evaluated{Htlcs: []Htlc{acc(1)}},
			next:  holding(acc(1)),
			calls: []string{"KeepSet"},
		},
		{
			name: "settle verdict without a row is refused",
			state: &AwaitingEvaluation{
				HtlcSet: memory(acc(1)), Req: htlcReq,
			},
			event: Evaluated{
				Htlcs:   []Htlc{acc(1), acc(k)},
				Verdict: Verdict{Res: ResSettle},
			},
			next:  holding(acc(1), acc(k)),
			calls: []string{"KeepSet", "ReturnError(k, Update)"},
		},
		{
			name: "missing verdict is refused",
			state: &AwaitingEvaluation{
				HtlcSet: memory(acc(1)), Req: htlcReq,
			},
			event: Evaluated{Htlcs: []Htlc{acc(1)}},
			next:  holding(acc(1)),
			calls: []string{"KeepSet", "ReturnError(k, Update)"},
		},
		{
			name: "written row settles the whole set",
			state: &AwaitingWrite{
				HtlcSet: memory(acc(1)), Req: htlcReq,
				Next:     []Htlc{set(1), set(k)},
				Contract: ContractReleased,
				Verdict:  Verdict{Res: ResSettle, Notify: true},
			},
			event: Written{Write: WriteOK},
			next:  &NoSet{},
			calls: []string{
				"DeleteSet", "NotifyOpen", "Settle(k, current)",
				"Settle(1)", "NotifyClients",
			},
		},
		{
			name: "written row of a single HTLC settles it",
			state: &AwaitingWrite{
				HtlcSet: Set{}, Req: htlcReq,
				Next:     []Htlc{set(k)},
				Contract: ContractReleased,
				Verdict:  Verdict{Res: ResSettle},
			},
			event: Written{Write: WriteOK},
			next:  &NoSet{},
			calls: []string{"NotifyOpen", "Settle(k, current)"},
		},
		{
			name: "written canceled row fails the set",
			state: &AwaitingWrite{
				HtlcSet: memory(acc(1), acc(2)), Req: cancelReq,
				Next:     []Htlc{can(1), can(2)},
				Contract: ContractCanceled, Verdict: Verdict{},
			},
			event: Written{Write: WriteOK},
			next:  &NoSet{},
			calls: []string{
				"DeleteSet", "NotifyOpen", "Fail(1, Canceled)",
				"Fail(2, Canceled)", "NotifyClients",
			},
		},
		{
			name: "duplicate write drops the set",
			state: &AwaitingWrite{
				HtlcSet: memory(acc(1)), Req: htlcReq,
				Next:     []Htlc{set(1), set(k)},
				Contract: ContractReleased,
				Verdict:  Verdict{Res: ResSettle},
			},
			event: Written{Write: WriteDuplicate},
			next:  &NoSet{},
			calls: []string{
				"DeleteSet", "Fail(1, InvoiceNotFound, setEnd)",
				"Fail(k, InvoiceNotFound, current)",
			},
		},
		{
			name: "duplicate cancel write reports the foreign row",
			state: &AwaitingWrite{
				HtlcSet: memory(acc(1)), Req: cancelReq,
				Next:     []Htlc{can(1)},
				Contract: ContractCanceled, Verdict: Verdict{},
			},
			event: Written{Write: WriteDuplicate},
			next:  &NoSet{},
			calls: []string{
				"DeleteSet", "Fail(1, InvoiceNotFound, setEnd)",
				"ReturnError(0, Foreign)",
			},
		},
		{
			name: "write fault keeps the set",
			state: &AwaitingWrite{
				HtlcSet: memory(acc(1)), Req: htlcReq,
				Next:     []Htlc{set(1), set(k)},
				Contract: ContractReleased,
				Verdict:  Verdict{Res: ResSettle},
			},
			event: Written{Write: WriteFault},
			next:  holding(acc(1)),
			calls: []string{"ReturnError(k, Store)"},
		},
		{
			name:  "write result while idle is dropped",
			state: holding(acc(1)),
			event: Written{Write: WriteOK},
			next:  holding(acc(1)),
		},
		{
			name: "lookup result during a rebuild is dropped",
			state: &AwaitingRebuild{
				HtlcSet: memory(acc(1)), Req: arriveReq,
			},
			event: RowLookedUp{Lookup: LookupRow, Own: true},
			next: &AwaitingRebuild{
				HtlcSet: memory(acc(1)), Req: arriveReq,
			},
		},
	}
}

// isIdle reports whether s is an idle state.
func isIdle(s State) bool {
	switch s.(type) {
	case *NoSet, *Holding:
		return true
	}

	return false
}

// isRequest reports whether ev is a request, as opposed to an answer of the
// environment or a restart.
func isRequest(ev Event) bool {
	switch ev.(type) {
	case RowLookedUp, Rebuilt, Evaluated, Written, Restart:
		return false
	}

	return true
}

// checkProtocol returns an error when a transition does not keep the
// protocol of the state machine: a transition emits no internal and no
// daemon events, and at most one query, as the last effect of its outbox; a
// transition with a query goes to a waiting state, whose answer the caller
// feeds back; any other transition goes to an idle state, except that a
// waiting state keeps itself on a stray answer.
func checkProtocol(from State, tr *Transition) error {
	internal, daemon, outbox := emitted(tr)

	var queries int
	for _, e := range outbox {
		if IsQuery(e) {
			queries++
		}
	}

	switch {
	case len(daemon) > 0:
		return fmt.Errorf("daemon events %v", daemon)

	case len(internal) > 0:
		return fmt.Errorf("internal events %+v", internal)

	case queries > 1:
		return fmt.Errorf("%d queries", queries)

	case queries == 1:
		if !IsQuery(outbox[len(outbox)-1]) {
			return fmt.Errorf("query is not the last effect of "+
				"%v", render(outbox))
		}
		if isIdle(tr.NextState) {
			return fmt.Errorf("query leads to idle %v",
				tr.NextState)
		}

	default:
		if !isIdle(tr.NextState) && tr.NextState != from {
			return fmt.Errorf("leads to waiting %v without a "+
				"query", tr.NextState)
		}
	}

	return nil
}

// cloneSet returns a copy of set that shares no slice with it.
func cloneSet(s Set) Set {
	return Set{Held: s.Held, Htlcs: CopyHtlcs(s.Htlcs)}
}

// cloneState returns a copy of s that shares no slice with it.
func cloneState(s State) State {
	switch st := s.(type) {
	case *Holding:
		return &Holding{Htlcs: CopyHtlcs(st.Htlcs)}

	case *AwaitingArrival:
		return &AwaitingArrival{
			HtlcSet: cloneSet(st.HtlcSet), Req: st.Req,
		}

	case *AwaitingRebuild:
		return &AwaitingRebuild{
			HtlcSet: cloneSet(st.HtlcSet), Req: st.Req,
		}

	case *AwaitingRow:
		return &AwaitingRow{HtlcSet: cloneSet(st.HtlcSet), Req: st.Req}

	case *AwaitingEvaluation:
		return &AwaitingEvaluation{
			HtlcSet: cloneSet(st.HtlcSet), Req: st.Req,
		}

	case *AwaitingWrite:
		return &AwaitingWrite{
			HtlcSet: cloneSet(st.HtlcSet), Req: st.Req,
			Next: CopyHtlcs(st.Next), Contract: st.Contract,
			Verdict: st.Verdict,
		}
	}

	return &NoSet{}
}

// cloneEvent returns a copy of ev that shares no slice with it.
func cloneEvent(ev Event) Event {
	if e, ok := ev.(Evaluated); ok {
		e.Htlcs = CopyHtlcs(e.Htlcs)

		return e
	}

	return ev
}

// TestStatesTable checks every branch of the transitions against its exact
// next state and outbox, and that each transition keeps the protocol and does
// not mutate its inputs.
func TestStatesTable(t *testing.T) {
	t.Parallel()

	for _, tc := range stateCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			before := cloneState(tc.state)
			tr, err := tc.state.ProcessEvent(tc.event, testEnv)

			require.Equal(t, before, tc.state, "ProcessEvent "+
				"mutated its state")

			if tc.busy {
				require.ErrorIs(t, err, ErrBusy)
				require.Nil(t, tr)

				return
			}

			require.NoError(t, err)
			require.Equal(t, tc.next, tr.NextState)
			require.Equal(t, tc.calls, render(outboxOf(tr)))
			require.NoError(t, checkProtocol(tc.state, tr))
		})
	}
}

// smallStates enumerates states over HTLC keys {1, k}: each set shape, idle
// and in each waiting state with a request of each op.
func smallStates() []State {
	sets := [][]Htlc{
		nil, {acc(1)}, {acc(k)}, {acc(1), can(k)}, {acc(1), acc(k)},
		{can(1), acc(k)},
	}
	reqs := []Request{
		arriveReq,
		{Op: OpArrive, Key: k, RefHasHash: true},
		{Op: OpArrive, Key: k, Spontaneous: true},
		arriveMemReq,
		htlcReq,
		{Op: OpHtlc, Key: k},
		timerReq,
		cancelReq,
	}

	var out []State
	for _, htlcs := range sets {
		s := Set{}
		if len(htlcs) > 0 {
			s = memory(htlcs...)
			out = append(out, holding(htlcs...))
		} else {
			out = append(out, &NoSet{})
		}

		for _, req := range reqs {
			out = append(out,
				&AwaitingArrival{
					HtlcSet: cloneSet(s), Req: req,
				},
				&AwaitingRebuild{
					HtlcSet: cloneSet(s), Req: req,
				},
				&AwaitingRow{HtlcSet: cloneSet(s), Req: req},
				&AwaitingEvaluation{
					HtlcSet: cloneSet(s), Req: req,
				},
				&AwaitingWrite{
					HtlcSet: cloneSet(s), Req: req,
					Next:     []Htlc{set(1), set(k)},
					Contract: ContractReleased,
					Verdict:  Verdict{Res: ResSettle},
				},
			)
		}
	}

	return out
}

// smallEvents enumerates every event type with each result variant.
func smallEvents() []Event {
	out := []Event{
		Restart{},
		CancelRequested{},
		TimerFired{Key: k},
		TimerFired{Key: 1},
		SpontaneousInvoice{Key: k},
		AddInvoice{},
		ForeignRowFound{Key: k},
		HtlcUpdate{Key: k},
		HtlcUpdate{Key: k, Rebuilt: true},
		Rebuilt{},
		Rebuilt{OK: true},
		Evaluated{Err: true},
	}
	for _, m := range []bool{false, true} {
		for _, h := range []bool{false, true} {
			for _, sp := range []bool{false, true} {
				out = append(out, HtlcArrived{
					Key: k, Material: m, RefHasHash: h,
					Spontaneous: sp,
				})
			}
		}
	}
	for r := LookupNone; r <= LookupFault; r++ {
		for _, own := range []bool{false, true} {
			for c := ContractOpen; c <= ContractCanceled; c++ {
				out = append(out, RowLookedUp{
					Lookup: r, Own: own, Contract: c,
				})
			}
		}
	}
	for w := WriteOK; w <= WriteFault; w++ {
		out = append(out, Written{Write: w})
	}

	afters := [][]Htlc{
		nil, {acc(1)}, {acc(1), acc(k)}, {can(1), can(k)},
		{set(1), set(k)}, {can(1), acc(k)},
	}
	for c := ContractOpen; c <= ContractCanceled; c++ {
		for res := ResNone; res <= ResFail; res++ {
			for _, sf := range []bool{false, true} {
				for _, htlcs := range afters {
					out = append(out, Evaluated{
						Contract: c,
						Htlcs:    htlcs,
						Verdict: Verdict{
							Res:        res,
							SetFailure: sf,
							Notify:     sf,
						},
					})
				}
			}
		}
	}

	return out
}

// TestStatesTotal applies every event of a small event space to every state
// of a small state space, and checks that each transition is total and
// deterministic, mutates neither input, keeps the protocol and the state
// shape, emits no slice that shares memory with its inputs, and refuses only
// a request in a waiting state, with ErrBusy.
func TestStatesTotal(t *testing.T) {
	t.Parallel()

	var n int
	for _, s := range smallStates() {
		for _, ev := range smallEvents() {
			n++

			before, evBefore := cloneState(s), cloneEvent(ev)
			tr1, err1 := s.ProcessEvent(ev, testEnv)
			tr2, err2 := s.ProcessEvent(ev, testEnv)

			require.Equal(t, before, s)
			require.Equal(t, evBefore, ev)
			require.Equal(t, err1, err2)

			if err1 != nil {
				require.ErrorIs(t, err1, ErrBusy)
				require.False(t, isIdle(s), "state %v event "+
					"%+v", s, ev)
				require.True(t, isRequest(ev), "state %v "+
					"event %+v", s, ev)

				continue
			}

			require.Equal(t, tr1, tr2)
			require.NoError(t, checkProtocol(s, tr1),
				"state %v event %+v", s, ev)
			require.Equal(t, ViolationNone,
				WellFormed(tr1.NextState),
				"state %v event %+v", s, ev)

			// A caller may change the slices of an effect, so
			// none may alias an input or the next state.
			scribble(outboxOf(tr1))
			require.Equal(t, tr2.NextState, tr1.NextState,
				"state %v event %+v", s, ev)
			require.Equal(t, before, s)
			require.Equal(t, evBefore, ev)
		}
	}

	t.Logf("checked %d (state, event) pairs", n)
}

// scribble overwrites the HTLC records of each effect that carries any.
func scribble(effects []Effect) {
	for _, e := range effects {
		var htlcs []Htlc
		switch e := e.(type) {
		case Evaluate:
			htlcs = e.Set

		case WriteRow:
			htlcs = e.Htlcs

		case KeepSet:
			htlcs = e.Htlcs
		}

		for i := range htlcs {
			htlcs[i] = Htlc{Key: 77, State: HtlcCanceled}
		}
	}
}

// TestStatesProtocolCatches shows that checkProtocol fails on a transition
// that breaks the protocol, so TestStatesTotal can fail.
func TestStatesProtocolCatches(t *testing.T) {
	t.Parallel()

	from := holding(acc(1))
	waiting := &AwaitingRow{HtlcSet: memory(acc(1)), Req: timerReq}
	for _, tr := range []*Transition{
		// A waiting state without a query.
		to(waiting),

		// A query that leads to an idle state.
		to(&NoSet{}, LookupByHash{}),

		// A query that is not the last effect.
		to(waiting, LookupByHash{}, DeleteSet{}),

		// Two queries.
		to(waiting, LookupByHash{}, LookupReference{Key: k}),

		// An answer emitted as an internal event.
		{
			NextState: &NoSet{},
			NewEvents: fn.Some(protofsm.EmittedEvent[Event, Effect]{
				InternalEvent: []Event{Written{}},
			}),
		},
	} {
		require.Error(t, checkProtocol(from, tr))
	}
}

// script answers the queries of the states from fixed results.
type script struct {
	lookup  RowLookedUp
	rebuilt Rebuilt
	eval    Evaluated
	written Written
}

// answer returns the answer of the query of an outbox, if it has one.
func (s script) answer(outbox []Effect) fn.Option[Event] {
	for _, e := range outbox {
		switch e.(type) {
		case LookupReference, LookupByHash:
			return fn.Some[Event](s.lookup)

		case Rebuild:
			return fn.Some[Event](s.rebuilt)

		case Evaluate:
			return fn.Some[Event](s.eval)

		case WriteRow:
			return fn.Some[Event](s.written)
		}
	}

	return fn.None[Event]()
}

// TestRequestsEndIdle drives each request from each idle state under every
// combination of query answers, as an interpreter does: it applies the
// request with protofsm.ApplyEvents, answers the query of each outbox, and
// feeds the answer back as the next event. It checks that every request runs
// to an idle state without an error within five transitions: a request never
// leaves the state machine waiting.
func TestRequestsEndIdle(t *testing.T) {
	t.Parallel()

	idles := []State{
		&NoSet{}, holding(acc(1)), holding(acc(k)),
		holding(acc(1), can(k)),
	}

	var requests []Event
	for _, ev := range smallEvents() {
		if isRequest(ev) {
			requests = append(requests, ev)
		}
	}

	evals := []Evaluated{
		{Err: true},
		{Htlcs: []Htlc{acc(1), acc(k)},
			Verdict: Verdict{Res: ResAccept}},
		{Contract: ContractReleased, Htlcs: []Htlc{set(1), set(k)},
			Verdict: Verdict{Res: ResSettle, Notify: true}},
		{Contract: ContractCanceled, Htlcs: []Htlc{can(1), can(k)}},
		{Htlcs: []Htlc{can(1)}},
	}

	var lookups []RowLookedUp
	for l := LookupNone; l <= LookupFault; l++ {
		lookups = append(lookups, RowLookedUp{Lookup: l},
			RowLookedUp{Lookup: l, Own: true})
	}

	var scripts []script
	for _, lookup := range lookups {
		for _, eval := range evals {
			for w := WriteOK; w <= WriteFault; w++ {
				for _, ok := range []bool{false, true} {
					scripts = append(scripts, script{
						lookup:  lookup,
						eval:    eval,
						rebuilt: Rebuilt{OK: ok},
						written: Written{Write: w},
					})
				}
			}
		}
	}

	var n int
	for _, s := range idles {
		for _, ev := range requests {
			for _, sc := range scripts {
				n++

				next := drive(t, sc, s, ev)
				require.True(t, isIdle(next), "%v %+v: %v", s,
					ev, next)
				require.Equal(t, ViolationNone,
					WellFormed(next))
			}
		}
	}

	t.Logf("drove %d requests", n)
}

// drive runs a request to its end under a script and returns the final
// state.
func drive(t *testing.T, sc script, s State, ev Event) State {
	next := fn.Some(ev)
	for range 5 {
		if next.IsNone() {
			return s
		}

		var (
			outbox []Effect
			daemon protofsm.DaemonEventSet
			err    error
		)
		s, outbox, daemon, err = protofsm.ApplyEvents(
			s, next.UnsafeFromSome(), testEnv, nil,
		)
		require.NoError(t, err)
		require.Empty(t, daemon)

		next = sc.answer(outbox)
	}

	require.True(t, next.IsNone(), "request %+v does not end", ev)

	return s
}

// TestNoSetShortcut checks the shortcut the registry takes for a hash without
// an actor: on NoSet, a request without a rebuilt invoice emits one effect
// and no query: it only goes to the row, and an add or a spontaneous invoice
// finds the hash free.
func TestNoSetShortcut(t *testing.T) {
	t.Parallel()

	for _, ev := range []Event{
		HtlcUpdate{Key: k}, TimerFired{Key: k}, CancelRequested{},
		AddInvoice{}, SpontaneousInvoice{Key: k},
	} {
		next, outbox, _, err := protofsm.ApplyEvents(Initial(), ev,
			testEnv, nil)
		require.NoError(t, err)
		require.Equal(t, &NoSet{}, next)
		require.Len(t, outbox, 1, "%T", ev)
		require.IsType(t, UseRow{}, outbox[0], "%T", ev)
	}
}
