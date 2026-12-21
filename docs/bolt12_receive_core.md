# A state machine for the BOLT 12 receive path

This document describes how the invoice registry decides what happens to the
HTLCs of a BOLT 12 invoice that has no invoice row yet. The decisions are
written as a `protofsm` state machine per payment hash
(`invoices/bolt12fsm`). Its states are pure: a transition takes the state and
an event and returns the next state and a list of *effects*, its outbox. Two
interpreters execute that outbox: a per-hash actor in the registry, against
the store, the links, the MPP timers and the invoice clients; and a model
world (`invoices/bolt12fsm/fsmworld`) in deterministic simulation tests.

It is written for contributors who change the receive path, and for anyone
who wants to simulate it or model it formally.

## Background

A BOLT 12 invoice is not stored when it is issued. Each HTLC that pays it
carries the invoice envelope in its blinded path, and the registry rebuilds
the invoice from that envelope after it checks the payment path id. The HTLCs
of an incomplete MPP set are kept in memory, in a *memory set* keyed by the
payment hash. The set gets an invoice row only when it releases the preimage
or is canceled; until then a restart forgets it, and the links replay the
HTLCs they still carry.

Before this change the lifecycle of a memory set was spread over several
functions, each mixing a decision with the I/O that feeds it:

| Path | Function | Decision | I/O |
|---|---|---|---|
| HTLC arrival | `notifyExitHopHtlcLocked`, `lookupInvoice` | Use the row, answer a replay, rebuild, join the set, or fail | Row lookup, `ReconstructInvoice` |
| Set update | `updateInvoice`, `updateBolt12Set` | Keep, delete or write the set; drop it next to a foreign row | Row lookup by hash, `AddInvoice` |
| Foreign row | `dropForeignBolt12Set` | Drop the set and fail its held HTLCs | Hodl notifications |
| MPP timer | `cancelSingleHtlc` | Cancel one held HTLC; delete an empty set | As set update |
| Cancel | `cancelInvoiceImpl` | Write a canceled row; fail the held HTLCs | As set update |
| Spontaneous AMP | `hasSpontaneousAMPCollision` | Refuse an AMP HTLC under the hash of a set | Row lookups |
| Invoice add | `AddInvoice` | Refuse a new invoice under the hash of an open set | `AddInvoice` |

Every row of that table could only be exercised by running the registry, its
store, its event loop and its hodl subscriptions. Decisions that depend on the
order of store results (a lost write acknowledgement, a row written by another
caller between a lookup and a write) were reachable only through fault
injection in an integration test.

## Architecture

```mermaid
flowchart LR
    link["htlcswitch link<br/>(exit hop HTLC)"]
    timer["MPP timer<br/>(registry event loop)"]
    rpc["CancelInvoice / AddInvoice"]

    subgraph registry["InvoiceRegistry"]
        classify["arrival classification<br/>notifyExitHopHtlcLocked"]
        caller["caller executes outcomes<br/>resolveBolt12Htlc"]
    end

    subgraph actor["per-hash actor (interpreter)"]
        loop["ApplyEvents, then execute<br/>the outbox in order"]
    end

    subgraph core["bolt12fsm (pure)"]
        states["protofsm states<br/>NoSet, Holding, Awaiting*"]
    end

    outbox[["outbox: []Effect"]]

    subgraph executors["effect executors"]
        sql[("invoice store<br/>LookupInvoice, AddInvoice")]
        update["update callback<br/>(MPP, amount, CLTV checks)"]
        hodl["hodl subscriptions<br/>(settle, fail, hold)"]
        mpp["MPP timers"]
        clients["invoice clients<br/>(Open, update events)"]
    end

    world["fsmworld World<br/>(model interpreter, DST)"]

    link --> classify
    timer --> registry
    rpc --> registry
    classify --> loop
    loop -- "request event, answers" --> states
    states -- "next state + effects" --> outbox
    outbox --> loop
    loop -- "queries" --> sql
    loop -- "queries" --> update
    loop -- "reply: outcomes" --> caller
    caller --> hodl
    caller --> mpp
    caller --> clients
    world -. "same events and effects<br/>in simulation" .-> states
```

The pieces:

- **States** (`invoices/bolt12fsm`) decide. They hold the memory set as
  plain records (HTLC key and state) and make no calls. Every fact they need
  comes in as an event; everything they want done goes out as an effect.
- **The actor** (`invoices/bolt12_set_actor.go`) interprets. One actor per
  payment hash with a memory set owns the protofsm state and the memory set
  invoice. It applies a request, executes the effects in order, feeds the
  answer of a query back as the next event, and replies.
- **The caller** executes the effects that reach a link, an MPP timer or the
  invoice clients, after the reply, from the goroutine that sent the request
  (`invoices/bolt12_sets.go`). The actor takes no registry lock.
- **The world** (`invoices/bolt12fsm/fsmworld`) is the second interpreter.
  It executes the same effects against a model of the store, the links, the
  timers and the rebuild, with injectable faults, and checks invariants on
  the effects as data.

## Why the states return effects

A state that calls its environment hides its effects in the order of those
calls. To check it, a test has to implement the environment and record the
calls; to model it, one has to model the calls. A state that returns its
effects as data has neither problem:

- A transition is a function from (state, event) to (state, effects). It can
  be tabled, enumerated and compared without any environment.
- Queries are effects too (`LookupByHash`, `Evaluate`, `WriteRow`). A
  transition that needs a fact emits the query as its last effect and goes
  to a waiting state; the interpreter executes the query and applies the
  answer as the next event. The waiting states (`Awaiting*`) are the points
  where the world can interleave: a fault, a row written by another invoice,
  a restart.
- The registry and the simulation run the same states and the same effects.
  What the simulation checks is what production does, up to the executors.
- A formal model (TLA+, P, Lean) has a direct alphabet: one transition is
  one step with a list of effects.

## Why fsmworld exists

`fsmworld` is the deterministic simulation world of the receive path. The
production interpreter needs a store, a clock, links and an event loop; the
world replaces all of them with a model that a seed drives:

- **Actions** of the outside world: an HTLC arrives (honest, forged, without
  envelope, spontaneous), a link replays, an MPP timer fires, a link restarts
  and replays a held HTLC while that HTLC's MPP timer fires, a cancel or an
  add comes in, the node restarts, a foreign row is written, a store fault is
  armed (lookup fault, write fault, lost write acknowledgement, a row of
  another invoice written between the lookup and the write). The invoice of
  a spontaneous AMP HTLC is modeled apart from the row of the hash, as the
  registry stores it under `AMPRowKey` of its payment address.
- **Interpretation** of the outbox, effect by effect, as the actor does it.
  A query returns the model's answer; a command changes the model (a link
  gets an outcome, a timer is armed, the memory set is kept or deleted). A
  timer whose request returned an error is armed again, as the registry's
  event loop does.
- **Invariants** over each transition and its effects, over each request,
  and over each trace (below).

Generated traces run millions of transitions per minute, are replayable from
a seed, and shrink to a minimal failing trace. Mutants of `states.go` check
that the invariants are strong enough. The differential test then runs the
same traces through the real registry over SQLite and compares it with the
world after every action, which checks the production interpreter and its
executors against the model.

## The state machine

Each state implements `protofsm.State[Event, Effect, Environment]`:

```go
ProcessEvent(ev Event, env Environment) (
	*protofsm.StateTransition[Event, Effect, Environment], error)
```

`Environment` is the read-only data of the state machine of a hash: values
fixed for its life, such as the hash or configuration. A transition may read
it, but it holds plain values only and has no method other than `Name`, so a
transition cannot reach the world through it. Facts that change come in as
events. The next state and the outbox go in the transition:

```go
&protofsm.StateTransition[Event, Effect, Environment]{
	NextState: next,
	NewEvents: fn.Some(protofsm.EmittedEvent[Event, Effect]{
		Outbox: effects,
	}),
}
```

A transition is deterministic. It reads no store, clock, link or lock, and
emits no internal or daemon events. The package keeps to a small subset of
Go (only the `protofsm`, `fn`, `errors` and `fmt` imports; no maps, closures,
goroutines, panics, interfaces other than `Event` and `Effect`, or package
state other than sentinel errors), which `TestPuritySubset` checks on every
`go test`.

### States

| State | Kind | Holds |
|---|---|---|
| `NoSet` | idle | nothing: the hash has no memory set. A row may or may not exist; the state machine keeps no rows. |
| `Holding` | idle | the records of the memory set: interned HTLC key and state (accepted, canceled, settled). An idle set always holds an accepted HTLC. |
| `AwaitingArrival` | waiting | the set and the request; waits for the row lookup of an arriving HTLC's reference |
| `AwaitingRebuild` | waiting | the set and the request; waits for the rebuild of the invoice from the envelope |
| `AwaitingRow` | waiting | the set and the request; waits for the row lookup by hash that runs before the update of a memory set |
| `AwaitingEvaluation` | waiting | the set and the request; waits for the generic update evaluation |
| `AwaitingWrite` | waiting | the set, the request and the evaluated set; waits for the write of its row |

A request starts in an idle state and its last transition returns to one.
`IsTerminal` is false for every state: a payment hash can always see another
HTLC.

```mermaid
stateDiagram-v2
    [*] --> NoSet

    NoSet --> AwaitingEvaluation: HtlcUpdate (rebuilt) / Evaluate
    NoSet --> NoSet: HtlcUpdate, TimerFired, Cancel / UseRow
    NoSet --> NoSet: AddInvoice, SpontaneousInvoice / UseRow
    Holding --> AwaitingRow: HtlcUpdate, TimerFired, Cancel / LookupByHash
    Holding --> Holding: AddInvoice / ReturnError(HashHeld)
    Holding --> Holding: SpontaneousInvoice / FailHtlc
    Holding --> NoSet: ForeignRowFound / DeleteSet, FailHtlc

    NoSet --> AwaitingArrival: HtlcArrived / LookupReference
    Holding --> AwaitingArrival: HtlcArrived / LookupReference
    AwaitingArrival --> AwaitingRebuild: RowLookedUp(none, material) / Rebuild
    AwaitingArrival --> Holding: RowLookedUp / UseRow, Hold, Fail, Proceed
    AwaitingArrival --> NoSet: RowLookedUp(equivocation) / DeleteSet, FailHtlc
    AwaitingRebuild --> Holding: Rebuilt / Proceed or FailHtlc

    AwaitingRow --> AwaitingEvaluation: RowLookedUp(none) / Evaluate
    AwaitingRow --> NoSet: RowLookedUp(own row) / DeleteSet, UseRow
    AwaitingRow --> NoSet: RowLookedUp(foreign) / DeleteSet, FailHtlc
    AwaitingRow --> Holding: RowLookedUp(fault) / ReturnError(Store)

    AwaitingEvaluation --> AwaitingWrite: Evaluated(released or canceled) / WriteRow
    AwaitingEvaluation --> Holding: Evaluated(open) / KeepSet, HoldHtlc, StartTimer
    AwaitingEvaluation --> NoSet: Evaluated(nothing accepted) / DeleteSet, FailHtlc

    AwaitingWrite --> NoSet: Written(ok) / DeleteSet, NotifyOpen, SettleHtlc
    AwaitingWrite --> NoSet: Written(duplicate) / DeleteSet, FailHtlc
    AwaitingWrite --> Holding: Written(fault) / ReturnError(Store)

    note right of AwaitingWrite
        Restart from any state goes to NoSet.
        A waiting state refuses a request with ErrBusy.
    end note
```

The diagram shows the usual target of each branch. Where a request started
from `NoSet` and ends without a set, its "Holding" target is `NoSet`; the
transition table below is exact.

### Events

| Event | Kind | Carries |
|---|---|---|
| `HtlcArrived` | request | HTLC key; whether it has an envelope and a path id (`Material`); whether its reference has a hash; whether a spontaneous invoice was made. A link replay is the same event. |
| `HtlcUpdate` | request | HTLC key; whether a rebuilt invoice exists. Sent after the generic checks (expiry, interceptor) passed. |
| `TimerFired` | request | HTLC key |
| `CancelRequested` | request | none |
| `SpontaneousInvoice` | request | HTLC key of a spontaneous AMP HTLC under the hash; the invoice it would make is stored under `AMPRowKey` of its payment address, not under the hash |
| `AddInvoice` | request | none; a new invoice under the hash, added through the registry |
| `ForeignRowFound` | request | HTLC key of an arrival whose reference lookup found a row of another invoice |
| `Restart` | request | none; forgets the set and any request |
| `RowLookedUp` | answer | `LookupNone`, `LookupRow` (with `Own` and the row's contract for a lookup by hash), `LookupEquivocation`, `LookupFault` |
| `Rebuilt` | answer | whether the envelope rebuilt |
| `Evaluated` | answer | the evaluated contract and HTLC records, and the generic verdict for the HTLC, or an evaluation error |
| `Written` | answer | `WriteOK`, `WriteDuplicate` (another invoice holds the hash or address), `WriteFault` (any other error; a lost acknowledgement looks the same) |

A waiting state applies only its answer. A request in a waiting state is
refused with `ErrBusy`, which a caller that drives each request to its end
never sees; a stray answer is dropped.

### Effects

`Effect` is a sealed interface (`invoices/bolt12fsm/effects.go`). A *query*
has an answer that the interpreter applies as the next event; a *command*
has none. A transition emits at most one query, as its last effect, and then
goes to the waiting state for its answer. Effects copy the HTLC records they
carry, so an interpreter may keep them.

| Effect | Kind | Registry (actor, then caller) | World |
|---|---|---|---|
| `LookupReference{Key}` | query, `RowLookedUp` | not emitted for the registry (see below) | lookup by the HTLC's reference |
| `LookupByHash{}` | query, `RowLookedUp` | `LookupInvoice` by payment hash; own row or foreign | row model and armed faults |
| `Rebuild{Key}` | query, `Rebuilt` | not emitted for the registry | authentic envelope of a live offer |
| `Evaluate{Key, Base, Set}` | query, `Evaluated` | the update callback on a copy of the memory set or the rebuilt invoice | generic MPP model |
| `WriteRow{Key, Contract, Htlcs}` | query, `Written` | `AddInvoice` of the evaluated invoice | row model and armed faults |
| `KeepSet{Htlcs}` | command | keep the evaluated invoice as the memory set | keep the records |
| `DeleteSet{}` | command | delete the memory set | delete the set; a delete of no set is a violation |
| `FailHtlc{Key, Code, Current, SetEnd}` | command | the HTLC's resolution, or a hodl notification of a held HTLC | link outcome |
| `SettleHtlc{Key, Current}` | command | the settle resolution, or a hodl notification of a held HTLC | link outcome |
| `HoldHtlc{Key}` | command | hodl subscription of the HTLC | held link |
| `StartTimer{Key}` | command | the MPP timer of the HTLC | armed timer |
| `Proceed{Key, Base}` | command | not emitted for the registry | arrival continues to an update |
| `UseRow{Key}` | command | run the request on the row, outside the set | row path of the model |
| `NotifyOpen{}` | command | the Open event of the new row | counted |
| `NotifyClients{}` | command | the updated invoice to invoice clients | counted |
| `ReturnError{Key, Cause}` | command | the error of the request: store, update, foreign row (cancel only), hash held by a set (add only, as `ErrDuplicateInvoice`) | checked against its cause |

The generic invoice update logic (MPP accumulation, amount and CLTV checks,
the interceptor) stays in the registry. Its answer enters as the `Evaluated`
verdict: the state machine decides what the verdict means for the set, not
how it is computed.

### Transitions

| From | Event | Effects | Decision |
|---|---|---|---|
| idle | `HtlcArrived` | `LookupReference` | Look up the HTLC's reference first. |
| `AwaitingArrival` | `RowLookedUp` | `DeleteSet`, `FailHtlc`, `HoldHtlc`, `StartTimer`, `Rebuild`, `Proceed`, `UseRow`, `ReturnError` | A row takes the HTLC. A row of another invoice drops the set and fails its held HTLCs and the HTLC. Without a row: a held HTLC is answered from its record; an HTLC with material is rebuilt; an HTLC without material cannot join a set; a spontaneous HTLC proceeds. A store fault goes to the caller. |
| `AwaitingRebuild` | `Rebuilt` | `FailHtlc`, `Proceed` | A refused rebuild fails the HTLC. |
| idle | `HtlcUpdate`, `TimerFired`, `CancelRequested` | `UseRow`, `LookupByHash`, `Evaluate` | Without a set the request runs on the row (or on the rebuilt invoice); with a set the row is looked up by hash first. |
| `AwaitingRow` | `RowLookedUp` | `DeleteSet`, `FailHtlc`, `Evaluate`, `UseRow`, `ReturnError` | The own row replaces the set, and when it is canceled the held HTLCs fail as canceled; a foreign row drops the set; no row evaluates. |
| idle | `SpontaneousInvoice` | `FailHtlc`, `UseRow` | A spontaneous AMP HTLC under the hash of a set fails. Its invoice would not take the hash, but the HTLC is not taken for a payment of the set. |
| idle | `AddInvoice` | `UseRow`, `ReturnError` | A new invoice cannot take the hash of a set; without a set the store checks run. |
| idle | `ForeignRowFound` | `DeleteSet`, `FailHtlc` | A set next to a foreign row goes, and its held HTLCs and the arriving HTLC fail. |
| `AwaitingEvaluation` | `Evaluated` | `WriteRow`, `KeepSet`, `DeleteSet`, `HoldHtlc`, `StartTimer`, `SettleHtlc`, `FailHtlc`, `NotifyClients`, `ReturnError` | A released or canceled invoice is written first; otherwise the set is kept or deleted and the HTLC held or failed. |
| `AwaitingWrite` | `Written` | `DeleteSet`, `NotifyOpen`, `HoldHtlc`, `SettleHtlc`, `FailHtlc`, `NotifyClients`, `ReturnError` | A written row ends the set and resolves its HTLCs; a duplicate drops the set and fails its HTLCs; a fault keeps the set and goes to the caller. |
| any | `Restart` | none | Forget the set and the request. |

`TestStatesTable` pins one case per branch with the exact next state and
outbox.

## Fit with protofsm

protofsm gains an outbox: effects that the state machine owns, next to the
daemon events that protofsm owns.

- `State`, `StateTransition`, `EmittedEvent`, `StateMachine` and
  `StateMachineCfg` take an `OutboxEvent` type parameter, and
  `EmittedEvent` an `Outbox []OutboxEvent` field. Daemon events are
  unchanged: they stay protofsm's sealed set of chain and peer effects that
  `StateMachine` executes itself.
- `protofsm.ApplyEvents(state, event, env, observe)` applies an event and
  every internal event it leads to, in order, on the calling goroutine, and
  returns the final state, the outbox and the daemon events of all those
  transitions, with an optional observer per transition. The interpreter
  owns the loop over queries: it executes the outbox and calls
  `ApplyEvents` again with the answer.
- `StateMachine`'s event loop drops the outbox; a machine that emits one is
  driven with `ApplyEvents`. The RBF cooperative close machine uses the
  empty `chancloser.ProtocolOutbox` and is otherwise unchanged.

A synchronous `ApplyEvents` rather than an asynchronous ask on
`StateMachine` fits here because the actor already serializes the requests
of a hash and needs the outcome of each one as its reply. A second goroutine
and mailbox per hash would add a lifecycle and nothing else, and the
simulation would have to wait on it instead of stepping it.

`IsTerminal` is unused: a hash can always see another HTLC. The actor of a
hash retires when a request leaves it in `NoSet` instead.

## The registry

### The interpreter loop

`bolt12Set.serve` is the interpreter. For one request:

1. Turn the message into its request event (`HtlcUpdate`, `TimerFired`,
   `CancelRequested`, `AddInvoice`, `SpontaneousInvoice`,
   `ForeignRowFound`), interning circuit keys as HTLC keys.
2. Apply it with `ApplyEvents` and execute the outbox in order. A query runs
   against the store or the update callback and returns its answer;
   `KeepSet`/`DeleteSet` change the memory set; `UseRow` and `ReturnError`
   shape the reply; `FailHtlc`, `SettleHtlc`, `HoldHtlc`, `StartTimer` and
   `NotifyClients` are recorded as *outcomes* for the caller, with the
   circuit key and accept data of the HTLC they name; `NotifyOpen` records
   the Open event.
3. If a query was answered, apply the answer and go to 2.
4. Reply. A request that left the state in `NoSet` retires the actor.

The caller then executes the outcomes in order
(`InvoiceRegistry.resolveBolt12Htlc`): the outcome of the request's own HTLC
becomes its `HtlcResolution` (a settle goes through the pending settle
tracking), the outcomes of the other HTLCs of the set go out through their
hodl subscriptions, a hold subscribes the HTLC, a timer starts its MPP
timer, and `NotifyClients` notifies the invoice clients. A timer, a single
HTLC cancel and an invoice cancel execute the fails of the held HTLCs and the
client notification the same way.

The MPP timer runs on the registry's event loop without the registry lock,
so it can resolve an HTLC after `NotifyExitHopHtlc` read it as held and
before it subscribed the link: a link that restarts replays its held HTLCs
while the timers of the first calls are still armed. `NotifyExitHopHtlc`
watches the HTLC of a caller with a notification channel from before the
read until it returns. A resolution for a watched HTLC that finds no
subscriber is kept, and the subscription of the hold returns it to the
caller instead, without a timer. The kept resolution and the subscription
are under the same mutex, so the link learns the outcome exactly once. Only
the generic replay of a held HTLC takes a kept resolution: the HTLC was in
the invoice or the memory set when the call read it. A `HoldHtlc` of the
states follows an update that added the HTLC to the set. A resolution kept
for it then belongs to an earlier acceptance that is gone, for example the
fail of an MPP timer whose cancel deleted the old set before the read, and
handing it to the link would fail an HTLC that the new set counts.

When the update of an MPP timer returns an error (a store error on a row,
or `ReturnError(Store)` from the states), the event loop arms the timer
again after a backoff that starts at one second and doubles up to a minute.
A retry after the HTLC was resolved in another way does nothing. The states
need no change for this: the retry is the timer's caller, as an error of a
link's request is the link's replay.

```mermaid
sequenceDiagram
    autonumber
    participant L as link
    participant R as InvoiceRegistry (caller)
    participant A as hash actor
    participant S as bolt12fsm states
    participant DB as invoice store

    Note over L,DB: An HTLC update joins an open memory set
    L->>R: NotifyExitHopHtlc
    R->>R: classify arrival (memory set, rebuild)
    R->>A: Ask(update, HTLC, callback)
    A->>S: ApplyEvents(Holding, HtlcUpdate)
    S-->>A: AwaitingRow, [LookupByHash]
    A->>DB: LookupInvoice(hash)
    DB-->>A: no row
    A->>S: ApplyEvents(RowLookedUp(none))
    S-->>A: AwaitingEvaluation, [Evaluate(memory)]
    A->>A: update callback on a copy of the set
    A->>S: ApplyEvents(Evaluated(open, accepted))
    S-->>A: Holding, [KeepSet, HoldHtlc, StartTimer]
    A->>A: keep the evaluated invoice
    A-->>R: reply: outcomes [HoldHtlc, StartTimer]
    R->>R: hodl subscribe, start the MPP timer
    R-->>L: no resolution yet (held)
```

```mermaid
sequenceDiagram
    autonumber
    participant L as link
    participant R as InvoiceRegistry (caller)
    participant A as hash actor
    participant S as bolt12fsm states
    participant DB as invoice store
    participant H as held HTLCs (hodl)

    Note over L,H: The final HTLC releases the preimage
    L->>R: NotifyExitHopHtlc
    R->>A: Ask(update, HTLC, callback)
    A->>S: ApplyEvents(Holding, HtlcUpdate)
    S-->>A: AwaitingRow, [LookupByHash]
    A->>DB: LookupInvoice(hash)
    DB-->>A: no row
    A->>S: ApplyEvents(RowLookedUp(none))
    S-->>A: AwaitingEvaluation, [Evaluate(memory)]
    A->>A: update callback: set complete, preimage released
    A->>S: ApplyEvents(Evaluated(released))
    S-->>A: AwaitingWrite, [WriteRow(released)]
    A->>DB: AddInvoice(evaluated invoice)
    DB-->>A: ok
    A->>S: ApplyEvents(Written(ok))
    S-->>A: NoSet, [DeleteSet, NotifyOpen, SettleHtlc(current), SettleHtlc(held)..., NotifyClients]
    A->>A: delete the memory set, retire
    A-->>R: reply: Open event, outcomes, idle
    R->>R: remove and stop the actor
    R->>R: notify Open
    R->>H: settle each held HTLC with the preimage
    R-->>L: settle resolution (pending settle tracked)
    R->>R: notify invoice clients
```

If the write meets a fault, `Written(fault)` returns the states to `Holding`
with `ReturnError(Store)`: the memory set does not change and the link gets
the error. If the row was committed even so, the next update finds it by hash
in `AwaitingRow` and hands over to it.

### Messages

| Message | Request | Reply |
|---|---|---|
| update | `HtlcUpdate`, `TimerFired`, `CancelRequested` | the updated invoice, the Open event of a new row, the outcomes, whether the request goes to the row, or the error |
| add | `AddInvoice` | whether the add is refused (`ErrDuplicateInvoice`) |
| spontaneous | `SpontaneousInvoice` | whether the spontaneous AMP HTLC fails |
| foreign | `ForeignRowFound` | the outcomes of the set that goes |
| snapshot | none | a copy of the memory set, for `lookupInvoice` |

### What stays in the registry

The arrival classification of `notifyExitHopHtlcLocked` (row by reference,
replay of a held HTLC, rebuild, spontaneous AMP) stays in the registry, so the
registry never sends `HtlcArrived` and the actor treats `LookupReference`,
`Rebuild` and `Proceed` as unexpected. The classification is shared with the
row, keysend and AMP paths and with the generic replay resolution, which
needs the accept height of the replayed HTLC; moving it would also put queries
into the requests that run without an actor. The states still model it
(`AwaitingArrival`, `AwaitingRebuild`), and the differential test checks
that the registry classifies arrivals as those states do.

### Actor lifetime

- An actor starts with the first HTLC update that carries a rebuilt invoice,
  the only request that can start a memory set.
- A hash without an actor is in `NoSet`. A request for it runs the same
  interpreter on `NoSet` in the caller's goroutine; there it makes no query
  and only says that the request goes to the row, or that the hash is free
  (`TestNoSetShortcut`).
- When a request leaves the state machine in `NoSet`, the actor retires: it
  answers every later message as retired without serving it, and the
  registry removes it from `bolt12Sets` and stops it. A caller whose message
  reaches a retired or stopped actor removes it the same way and retries, so
  it finds the hash without an actor or with a fresh one. No request is ever
  served by an actor after the request that ended its set.
- `Stop` of the registry stops every actor and refuses new ones. It waits at
  most a second in total for actors to finish the request they serve.

### Locks

- The registry lock is taken first, then `bolt12SetsMtx`, which is held only
  to find, add or remove an actor and never across an `Ask`.
- An actor takes no registry lock and sends nothing to the event loop. It
  calls only the invoice database and the update callback of the request,
  which is pure invoice logic.
- The outcomes of a request go out from the caller after the reply.
- So a caller that holds the registry lock, and the MPP timer of the event
  loop, which does not, can both wait on an actor, and the actor never waits
  on either. A message is sent and awaited without a deadline, so a request
  an actor took always gets its reply and its outcomes; the store calls of
  the request use the caller's context.

## Invariants

The world applies each request with `ApplyEvents`, executes the outbox, and
checks every transition through the observer. Generated traces of world
actions are checked against these rules, none of which names a scenario.

Per transition, over its outbox:

- *protocol*: a transition emits no internal or daemon events and at most one
  query, as its last effect; one with a query goes to a waiting state, one
  without to an idle state. A request ends within a bound.
- *shape*: the next state keeps its shape (`WellFormed`).
- *error*: `ReturnError` with a store cause follows only a lookup or write
  fault; an update cause follows only the evaluation or a lookup; the
  foreign cause goes only to a cancel; the held-hash cause goes only to an
  add under the hash of a set. No transition fails.
- *settle*: `SettleHtlc` follows only an acknowledged row write.
- *foreign*: a transition that observes a row of another invoice under the
  hash ends without a memory set.
- *auth*: an HTLC whose rebuild cannot succeed is never held or settled.
- *busy*: a serial caller never gets `ErrBusy`.

Per request:

- *set*: the memory set that the `KeepSet` and `DeleteSet` effects describe,
  which the interpreter keeps, is the one the state holds, and a `DeleteSet`
  deletes a set that exists.

Per action:

- *outcome*: a link that got an outcome never gets another one.
- *agreement*: an HTLC the own row records as settled is never failed at its
  link, and one recorded as canceled is never settled.
- *row*: a memory set exists next to its own row only after a write whose
  acknowledgement was lost.
- *hold*: an HTLC, a timer or an add through the registry never gives the
  hash of a memory set to another invoice; only a row written to the store
  outside the registry can. No spontaneous AMP invoice is made for an HTLC
  under the hash of a memory set: the invoice would be stored under
  `AMPRowKey` and not take the hash, but the HTLC is refused so that it is
  never taken for a payment of the set.
- *cancel*: a cancel of a memory set fails only after a store fault, a
  foreign row, or when the own row already released the preimage.

At the end of a trace, after a fair drain (every armed timer fires, every
link that got an error replays, no new faults):

- *live*: every HTLC the state machine is responsible for has an outcome at
  its link.

Liveness holds without exceptions. It rests on two rules of the
interpreters rather than of the states: an MPP timer that meets a store
error is armed again, and the fail of an MPP timer that fires while a
replay of its HTLC is between its read and its subscription reaches the
replay. `TestTimerRetriesAfterStoreError` and `TestTimerInReplayFailsLink`
check each on its shortest trace, and `TestLiveCatchesLostTimer` and
`TestLiveCatchesMissedFail` show that liveness fails on the same traces
without the rule. `TestCanceledHandoverFailsHeld` checks the handover to a
canceled own row, whose held HTLCs fail as canceled.

## Tests

| Test | Checks |
|---|---|
| `TestApplyEvents*` (protofsm) | the order of internal events, the accumulated outbox, the answer loop of a caller, the observer, and the stop on an error |
| `TestStatesTable` | one case per branch: exact next state, outbox and protocol |
| `TestStatesTotal` | every event of a small event space on every state of a small state space: total, deterministic, no mutation of state or event, effects that share no memory with the state, protocol, shape, `ErrBusy` only for a request in a waiting state |
| `TestStatesProtocolCatches` | the protocol check reports bad transitions |
| `TestRequestsEndIdle` | every request from every idle state, under every combination of answers, runs to an idle state without an error |
| `TestNoSetShortcut` | the requests the registry runs without an actor only go to the row or find the hash free |
| `TestPuritySubset`, `TestPuritySubsetCatches` | the package subset, that the environment is plain read-only data, and that the checker reports code outside it |
| `TestTimerRetriesAfterStoreError`, `TestTimerInReplayFailsLink`, `TestLiveCatches*` | liveness after a timer meets a store error and after a timer fires inside a replay; the liveness check fails without the retry or the kept resolution |
| `TestCoreInvariants`, `TestCoreVolume`, `TestCoreDeterministic` | the invariants above on generated traces (rapid, and a seeded volume run, `BOLT12FSM_VOLUME_TRACES`); the same seed gives the same trace and effect counts |
| `TestCoreMutantsCaught` | `BOLT12FSM_MUTANTS=1`: eighteen mutants of `states.go`, applied through `go build -overlay`; the generic harness, not the exact table, must fail each with the invariant it names |
| `TestBolt12CoreDifferential` | the same traces through the registry over a SQLite store with fault injection and through the world, compared after every action (`BOLT12_DIFF_TRACES`, `BOLT12_DIFF_ALL`); the timer inside a replay runs in the registry from a hook right before the subscription, and a timer that returns an error is armed again |
| `TestBolt12CoreDifferentialCatches` | a wrong interpretation on the world side (a hold executed as a fail, a timeout failed as canceled) diverges |
| `TestBolt12SetActorLifetime`, `TestBolt12SetActorRetiredReply` | retirement, the retired reply, the run without an actor, and stop |
| `TestBolt12SetActorConcurrency` | HTLCs, MPP timers through the event loop, single HTLC cancels, an add and lookups of one hash at once: every caller returns, every held HTLC gets its outcome, no actor is left |

Since the registry decides through the same states, the differential test
checks the registry around them (the executors, the arrival classification,
the callers' outcomes), not the states themselves; the invariants and mutants
check the states.

## Using the state machine for simulation and models

- *Simulation* drives the states alone with `ApplyEvents`, with traces and
  effects as plain data. The world is the reference interpreter; a new rule
  of the outside world (a new fault, a new request) is a new world action,
  and a new effect is a new case in both interpreters.
- *Formal models* (TLA+, P, Lean) can take the state, event and effect
  tables above as their alphabet: each transition is one `ProcessEvent`
  that returns the next state and its effects, with at most one query, whose
  answer is the next event.
