# An invoice registry built from pure state machines

This document describes the design of the second invoice registry
(`invoices.registry-v2`, off by default). It has the same exported API and the
same store as the current one. The rules it must keep are in
[invoice_registry_requirements.md](invoice_registry_requirements.md), and we
cite them by id.

It is written for contributors who change the registry, and for anyone who
wants to simulate or model it.

## The idea

The invoice row is the truth, and everything else the registry holds is a
cache of it: who waits for an HTLC, which MPP timers run, which invoices
expire, which HTLCs wait for a final outcome, and what the clients were told.

The current registry updates each of those caches at the moment that it makes
a write. If the write returns an error but was committed (a lost ack), then
the update of the cache never happens, and a retry finds nothing left to do.
Every known bug in the requirements has that shape.

So the new registry never acts on "I just did X". After each store call it
looks at the row it got back, and brings its caches in line with that row. We
call this step *publish*. A write with an unknown result makes the cache
*stale*, and a stale cache is read again before it is used for anything else.
Whether a row changed through this call, an earlier call with a lost ack, or
before a restart makes no difference: publish does the same thing.

## Pieces

```mermaid
flowchart LR
    link["links, resolvers"]
    rpc["RPC callers"]
    clients["invoice clients"]

    subgraph reg["registry v2"]
        arrive["arrival<br/>(caller's goroutine)"]
        subgraph act["registry actor"]
            interp["interpreter"]
            core["invfsm (pure)<br/>entry states, rules"]
        end
        feed["feeders: wake timer,<br/>blocks, final outcomes"]
        cur["client feeds<br/>one per client, pure cursor"]
    end

    store[("InvoiceDB")]
    icpt["HTLC interceptor<br/>BOLT 12 rebuild"]

    link --> arrive
    arrive --> icpt
    arrive -- "Ask: look, pay" --> interp
    rpc -- "Ask: add, settle,<br/>cancel, expire" --> interp
    feed -- "tick, finalize" --> interp
    interp -- "events" --> core
    core -- "effects" --> interp
    interp --> store
    interp -- "resolutions" --> link
    interp -- "invoice events" --> cur
    cur -- "fill a gap" --> store
    cur --> clients
```

- **The core** (`invoices/invfsm`) decides. It is pure: no store, clock, lock,
  log or goroutine. It has three parts: the *rules* for one invoice row, the
  *entry* states for one invoice, and the *cursor* of one client.
- **The registry actor** interprets. It owns all entries, and it is the only
  goroutine of the registry that writes to the store. (The RPC server deletes
  canceled invoices on its own, and nothing here depends on those.) It runs one
  request at a time, to the end, store calls included. That is the same
  serialization that the lock of the current registry gives.
- **The arrival path** runs in the goroutine of the link. It talks to the
  interceptor and the BOLT 12 rebuild, which can block, so the actor doesn't.
- **The feeders** turn time, blocks and final HTLC outcomes into messages.
- **The client feeds** hand events to clients at the pace of each client.

There is no lock around registry state. One mutex remains: arrivals run one at
a time, from the first look at the invoice to the last write, so the invoice
that the interceptor saw misses no HTLC that arrived in between. It is held
only by arrivals. Timers, settles, cancels and outcomes don't take it, so an
interceptor that never answers stops only other arrivals (L-SRV-1).

## What is durable

Only the row is. After a restart, the entries are rebuilt from
`FetchPendingInvoices` and `FetchPendingSettleInvoices`. Holds and waiters come
back when the links replay their HTLCs, and memory sets are forgotten, as
today.

| Fact | Durable form | Volatile form |
|---|---|---|
| Invoice state, HTLC records, preimage | row | copy in the entry |
| BOLT 12 set that is still collecting | none | memory set in the entry |
| Who waits for an HTLC | none, replays restore it | holds and waiters |
| MPP deadline | accept time in the record | deadline in the hold |
| Expiry by time, by height | terms, HTLC expiries | derived from the entry |
| HTLCs that await a final outcome | `PendingSettle` records | list in the entry |
| What clients were told | add and settle index | last told state, cursors |

## The entry

An *entry* is what the registry knows about one invoice. It holds:

- the last seen invoice state, expiry time and lowest accepted HTLC expiry;
- the *holds*: the HTLCs that were handed in since the start and are accepted,
  each with its deadline, accept height and waiters. A waiter exists only as
  part of a hold;
- the *pending* HTLCs, which wait for their final outcome;
- `Told`, the last state that the clients were told, and the highest AMP
  settle index that they were told;
- `Stale`, with the time of the next read, when the last write or read failed;
- `Memory`, when the content is a memory set rather than a row;
- `Unpaid`, when we added the row for a spontaneous HTLC that isn't recorded;
- `Fresh`, when we added the row and the clients weren't told yet;
- `Doubt`, when the insert had an unknown result. The next read may find a row
  that was there before. If that row isn't new, or if we knew of an open row
  before the insert, then the row isn't ours: the clients don't hear of it
  again, and it is never removed with an HTLC.

Entries exist for invoices that still need something. An entry with a final
state, no holds, no pending HTLCs and no stale flag is dropped.

### Keys

Entries are keyed by the hash of the row. An AMP HTLC doesn't know that hash,
only the payment address, so the actor keeps an index from address to hash for
AMP invoices. It is filled by the startup scan and whenever the store returns a
row, since an AMP HTLC can also name the address of an ordinary invoice that is
paid already. Such an HTLC must find the entry of that invoice. With an entry of
its own, there would be two for one row, and a final outcome could go to the
wrong one. An insert with an unknown result only *claims* its address, since the
address can belong to another row. If an AMP HTLC finds nothing but a claim, then
the claiming entry reads its row first. A final outcome names only an HTLC, so
there is an index from circuit key to entry for the pending ones.

`ResolveExitHopHtlcAtExpiry` can come for an HTLC that nobody handed in since
the restart. So it finds its row in the store, by the hash or by the AMP set
id, and the row leads to the entry.

### States

Each state is a `protofsm` state, driven with `ApplyEvents` as in
`bolt12fsm`. A transition that needs a fact emits one query as its last effect
and moves to a waiting state. The interpreter runs the query and feeds back
the answer.

| State | Waits for |
|---|---|
| `Idle` | a request |
| `Loading` | the row (`Load` → `Loaded`) |
| `Evaluating` | the rules on a memory set (`Evaluate` → `Evaluated`) |
| `Adding` | an insert (`AddRow` → `Added`) |
| `Writing` | an update (`Write` → `Wrote`) |
| `Removing` | a delete of an unpaid row (`Remove` → `Removed`) |

The waiting states live only within one turn of the actor. They are the points
where a fault can hit, so the simulation and the Lean model work on them.

```mermaid
stateDiagram-v2
    Idle --> Loading: stale, memory set, or a look
    Idle --> Writing: any other write
    Idle --> Adding: add an invoice
    Loading --> Idle: read failed, or the request is a look
    Loading --> Writing: the row is there
    Loading --> Evaluating: memory set, no row
    Loading --> Adding: add an invoice
    Loading --> Removing: spontaneous HTLC not recorded
    Evaluating --> Idle: still collecting, or refused
    Evaluating --> Adding: released or canceled
    Adding --> Writing: spontaneous HTLC
    Adding --> Idle: done, refused, or unknown
    Writing --> Removing: spontaneous HTLC not recorded
    Writing --> Idle: done, refused, or unknown
    Removing --> Idle
```

### Requests

| Request | From | Result |
|---|---|---|
| `Look` | arrival, first step | recorded outcome, or "fresh" with the invoice |
| `Pay` | arrival, second step | settle, fail or hold |
| `Add` | `AddInvoice` | the add index |
| `Settle` | `SettleHodlInvoice` | done or refused |
| `Cancel` | `CancelInvoice` | done or refused |
| `Expire` | `ResolveExitHopHtlcAtExpiry` | preimage or canceled |
| `Finalize` | final outcome feeder | done or error |
| `Tick` | wake timer, block feeder, and after every request | none |

All of them start in one function, `begin`, that decides between reading and
writing. That is the only place that looks at `Stale` and `Memory`, so no
request can forget to.

### Publish

Publish takes an entry and a row and returns the new entry and effects. For
each hold it looks up the record in the row:

| Record | Effect |
|---|---|
| accepted | the hold stays |
| released | settle to every waiter, and the hold goes. A `PendingSettle` record joins the pending list. |
| dead | fail to every waiter, and the hold goes |
| missing | fail to every waiter, and the hold goes. This is a row of another invoice (S-B12-4), or a deleted one. |

An update of one AMP set returns only the HTLCs of that set. Such a row is
marked as partial, and a record that is missing from a partial row says
nothing.

Then publish compares the row with `Told`. If the clients haven't heard of an
invoice that we added, then they first get its `Open` event. That covers a BOLT
12 row, which is already released or canceled when it is written, and a
spontaneous one, which is only announced once its HTLC is on it. If the state
moved, they get one event for the new state. The state of an AMP invoice stays
open, so for those we compare the settle index, and send one event for each new
set.

If the config wants canceled rows gone, then the row is deleted here as well,
best effort (L-GC-1). A row that released a preimage stays, since it has to
answer replays. A BOLT 12 row stays too.

A fail has a reason (MPP timeout, canceled, too close to expiry), and the row
doesn't store it. So an entry keeps the *cause* of the one write that is
outstanding. If that write turns out to be committed, then the HTLCs that it
canceled still fail with the right reason. More than one write can't be
outstanding, since a stale entry reads before it writes.

### Tick

A tick asks what is due, given the time and the height. The first match wins:

1. The entry is stale: read it, once the retry time has come.
2. The invoice is open and a hold is past its deadline: cancel that HTLC.
3. The invoice is open and past its expiry time: cancel it. This doesn't apply
   to a memory set, which the MPP timers of its HTLCs end, or to an AMP invoice
   with a released set, which the store can't cancel.
4. The invoice is accepted, and its lowest HTLC expiry is within the delta, or
   it is a keysend invoice past its expiry time: cancel it.

The interpreter ticks an entry after each request, until nothing is due. If a
write that a tick started is refused, then our copy of the row was wrong, and
the entry turns stale. A failed read or write doubles the retry delay, from a
second to a minute. So a tick can't spin. If a tick has to read the row first,
then the request ends with the read, and the next tick decides anew.

### Refused or unknown

A store call can fail in two ways. It is *refused* if the store or our callback
rejected it, so nothing was written: a duplicate invoice, a missing one, an
ambiguous reference, or an error of our own rules. Any other error is
*unknown*, and the write may have been committed. Then the entry turns stale.

A fresh HTLC whose write has an unknown result gets a hold without a waiter. If
the next read finds it accepted, then its MPP timer runs even if the link never
comes back (L-MPP-1). If the read doesn't find it, the hold goes.

A failed *read* for an HTLC leaves no hold. After a restart, the row can have
this HTLC as accepted, and its timer only runs once a call for it works. The
link gets an error, fails the channel, and hands the HTLC in again later, or the
resolver does. The current registry behaves the same.

Nothing is ever "scheduled" and then lost. The time of the next wake is a
function of the entry, and an early or duplicate wake finds nothing due.

## The rules

A write to an ordinary row runs inside the transaction of the store, in the
callback of `UpdateInvoice`. The rules decide there, on the row that the
transaction read. They are pure functions over a plain view of the row:

| Rule | Decides |
|---|---|
| `DecidePay` | refuse, cancel the set, join, accept, or release |
| `DecideSettle` | release, or refuse by state |
| `DecideCancel` | cancel, leave alone, or refuse by state |
| `DecideTimeout` | cancel one HTLC on an open invoice |
| `DecideExpire` | give the preimage, cancel the HTLC, cancel the invoice |
| `DecideOutcome` | finalize one pending HTLC |

The interpreter builds the view and turns the decision into the existing
`InvoiceUpdateDesc`. The AMP secret sharing stays in the interpreter: it runs
when a release of an AMP set is decided, and if it fails then the set is
canceled (S-SET-4).

A callback can run more than once, so it only assigns its result, and never
adds to it.

## An HTLC arrives

1. The caller takes the arrival mutex and sends `Look`. The actor reads the row
   by the reference of the HTLC. This is the one lookup that a payment makes.
2. If the HTLC is recorded, the actor answers from the record. For an accepted
   one it attaches the waiter in the same step. We're done.
3. Otherwise the caller decides what the HTLC may pay: the row, a memory set or
   a rebuilt BOLT 12 invoice, or a candidate for a spontaneous invoice. An HTLC
   past its expiry fails. Then it asks the interceptor.
4. It sends `Pay`. The actor writes, publishes, and answers. If the HTLC is
   held, then the hold and its waiter are created in that same step.

There is no point where an HTLC is held and its waiter is unknown. So we need
no store of missed resolutions, and an old fail can't reach a new acceptance
(S-OUT-3): it was sent, or its hold is gone.

`HodlUnsubscribeAll` is an Ask. When it returns, the actor has dropped the
channel, so nothing is sent to it anymore (S-SUB-2).

## BOLT 12 sets

A memory set is an entry whose content is not in the store yet. It absorbs
`bolt12fsm`: what were separate states for the row, the rebuild and the write
are now `Loading` and `Adding`, which every invoice has.

- Every request on a memory set reads the row first. If there is one, the set
  is over, and publish does the rest: our own row resolves the holds as
  recorded, and a foreign row has no record of them, so they fail.
- The rules run on the memory content. While the set is collecting, the result
  replaces the content. When its last HTLC times out, the set is dropped
  without a row. When it is released or canceled, it is inserted with all its
  records, and only then published (S-B12-2, S-PRE-1).
- If the insert has an unknown result, then the entry is stale and keeps the
  old content. The next read finds the row, or the set goes on collecting.
- If the insert is refused, then another invoice has the hash or the payment
  address. The set can never be written, so it ends and its HTLCs fail.

An `Add` for the hash of a memory set is refused as a duplicate (S-INV-2).

## Spontaneous payments

The stores can't insert a keysend or AMP invoice together with its first HTLC,
so we add the row, then update it. The candidate is checked against the rules
first, which means that a row is only added for an HTLC that should pass. An AMP
row is stored under a hash made from its payment address, so the insert doesn't
notice that the child hash or the set id of the HTLC is taken. The actor checks
both right before the insert, in the same turn (S-SPO-2).

Until the HTLC is recorded, the entry is marked `Unpaid`. If the update fails,
whether refused or unknown, the row is removed in the same turn. No link was
told anything about the HTLC, so that is safe even if it was recorded. If the
removal has an unknown result, or if an ack got lost on the way, then the entry
is stale, and the read that follows either finds the HTLC on the row or removes
the row (S-SPO-1). If the node stops between the insert and the update, nothing
remembers why the row is there. It stays until the sender retries or it
expires, as today.

## Clients

The actor sends each client event once, in the order of its writes. For a
client of all invoices, that isn't enough. If the ack of a settle is lost, the
event of that invoice comes after the events of later ones, and a client that
only compares indexes would drop it.

So each client has a *cursor* for the add index and one for the settle index.
An event with the next index is delivered. An older one was delivered before,
and is skipped. If there is a gap, the feed queries the store for everything
after the cursor, sorts it by index, and delivers what comes before the event,
and then the event. Then the cursor moves to the index of the event.
(The SQL store hands out one index per HTLC of an AMP set and keeps the first,
so the index of the event can be higher than the stored one.) The backlog of a
new client is the same query. It runs in the goroutine of the client, so a slow
query or a slow client stops nothing else (L-SRV-1).

A client that passes no index has no cursor. It gets each event as the actor
sends it, which is once. The exception is a client that passes an add index and
no settle index: it gets the invoices that settled already with the backlog of
new ones, so the feed remembers those and skips their live event.

A client of one invoice gets the current state from a lookup, and then each
state that is further along. For an AMP invoice, that is each set with a higher
settle index.

## Final outcomes

The source of final outcomes scans channels, which is slow. So its feeder is a
goroutine of its own. It subscribes, and on start and at each interval it asks
the actor for the pending HTLCs and looks them up, as today: recorded outcomes
first, inferred ones for the rest, then the records once more (S-FIN-2). The
first of these passes runs before `Start` returns, as today. It sends what it
finds to the actor, and keeps an outcome until the actor says that it is
written. This code is taken over from the current registry.

## Start and shutdown

A node starts its contract resolvers before the registry, and a resolver can
ask for an expired HTLC right away. So the actor starts with the first message,
which can come before `Start`. An early request reads its row like any other.
`Start` then has the actor read the rows that still need something, in one
message, so no request can change a row in between. The timers and the block
heights only run from then on.

`Stop` closes the quit channel, waits for the feeders and the client feeds,
and stops the actor after its current turn. A caller that waits for an answer
then gets `ErrShuttingDown`. A send to a waiter also selects on quit, so a
receiver that is gone can't block the stop.

## Why each known bug can't happen

| Known bug | What removes it |
|---|---|
| MPP timer gives up after a store error | The deadline is part of the hold. While the hold exists, it is due. |
| Timer retry finds the HTLC canceled, sends nothing | The read of a stale entry publishes the canceled record. |
| Resolution before the subscription | Hold and waiter are created in one step. |
| Stale fail reaches a new acceptance | Resolutions aren't kept anywhere. |
| Retries of settle, cancel and expiry tell no link | They read a stale entry first, and that publishes. |
| Accepted hold invoice isn't watched by height | Watching is a function of the row. |
| Watcher drops an invoice after a failed cancel | As above. The entry stays due. |
| Lost ack in `AddInvoice` leaves it unwatched | The entry exists, stale, before the insert is known. |
| Lost ack of the last outcome loses `Settled` | `Told` differs from the row at the next read. |
| Preimage at expiry leaves the HTLC untracked | The pending list comes from the row. |

## Differences from the current registry

These are intended. `TestWorldDiff` runs the same traces on both registries and
fails on any difference that isn't in this list. It has no faults, so it never
gets to D-1, D-5 and D-7. The simulation checks the properties behind those.

| Id | Difference | Reason |
|---|---|---|
| D-1 | After a lost ack, the waiters, clients and timers catch up without a replay. | L-RES-1, L-CLI-1 |
| D-2 | No resolution or client event is sent again for an unchanged state. | A-2 |
| D-3 | Client events of an AMP invoice carry the hash of its row, so a client of that invoice sees each settled set. | A-3 |
| D-4 | A backlog never delivers a settled invoice twice. If the client passed no settle index, it gets the copy of the add series. | A-4 |
| D-5 | An interceptor that doesn't answer no longer blocks settles, cancels and expiry. | L-SRV-1 |
| D-6 | `ResolveExitHopHtlcAtExpiry` also cancels an HTLC of a memory set. | S-INV-7 |
| D-7 | If someone else writes a row under the hash of an open memory set, the next call ends the set and is then served from that row. Today that call is refused. No path of lnd does this. | S-INV-3 |
| D-8 | An accepted hold invoice that gets one more HTLC is watched by the expiry of that HTLC too. The current registry only looks at the HTLCs that completed the set until it restarts, so it can hold an HTLC past its expiry. | L-EXP-2 |
| D-9 | A keysend invoice keeps its hold time after a restart. The current registry then only cancels it by height. | L-EXP-1 |
| D-10 | If an HTLC that expired on chain cancels its invoice, then the row is deleted like after any other cancel. | L-GC-1 |
| D-11 | Some refusals have another label or error, see `diffLabels` in the test. Each one refuses in both. | A-1 |
| D-12 | If the row of an invoice comes with its HTLCs, then the "new invoice" event has none of them yet, like the one of any other invoice. | |
| D-13 | The timers of a deleted row never end a new row or memory set with the same hash. The MPP timer of an HTLC that failed never ends its next hold after a replay. | L-MPP-1, L-EXP-1 |
| D-14 | A client that passed in no index hears of an invoice that got the add index of a deleted one, which SQLite can give out again. A client that passed one in still misses it, like today. | L-CLI-1 |

One change is in the SQL store, so both registries have it. The store took a new
settle index for each HTLC of an AMP set, kept the first in the row, and
returned the last. It now takes one per set, like the KV store. Otherwise the
event of a set has an index that no row has, and a client that compares the two
gets the set twice.

## What we decided against

- **One actor per invoice.** It would let two invoices write at once. But add
  indexes would then commit out of order, a circuit key could move between
  actors, and the store runs one writer at a time on two of three backends.
- **Reuse of the rules in `update.go`.** That would be less code. But those
  functions work on store types and logs, so they can't be translated, and the
  proofs would be about a copy. We compare the two with random invoices
  instead.
- **Clients that only read the store.** A cursor over the store without live
  events can't miss anything either. It costs a query per settled invoice, and
  a client would see an invoice as settled in its "new invoice" event.
- **A write-ahead record of notifications.** This would need a schema change,
  and the row already says everything.

## How it is checked

The core, the interpreter and the feeds are checked at different levels. The
rules are compared with the current functions on random rows. Both registries
run the same traces over the three stores. The simulation runs the production
registry in virtual time with faults at the store, the links, the clock and
the outcomes, and checks the properties after every event. The Lean model has
the same states and events as the entry, and the Goose proofs tie the Go
functions of the core to it.

Known gaps: no itest runs a full node with the new registry, and no test kills
a real process between a commit and its notification. The new registry reads
all HTLCs of an AMP invoice for each HTLC that arrives, where the current one
reads those of one set. An invoice that is reused for thousands of payments
gets slower with each one. A read of one set would need a core that accepts a
partial row from a load.
