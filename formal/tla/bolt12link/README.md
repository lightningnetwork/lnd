# Bolt12Link: link and invoice registry for a BOLT 12 receive

A pure TLA+ model of one channel between an upstream peer and an lnd node
that receives a BOLT 12 payment in one or two HTLCs. The link hands each
locked-in HTLC to the invoice registry; the registry keeps an incomplete
HTLC set in memory and writes the invoice row when the set completes or is
canceled. A registry error fails the link. The peer reacts to an
`lnwire.Error` either by force closing (`ForceCloseOnError`, as LDK and
Eclair do per BOLT 1) or by waiting for a reconnect (`Reconnect`, as lnd
does). On a reconnect the link replays every unacked add.

Files:

| File | What |
|---|---|
| `Bolt12Link.tla` | the model: one spec, a `Version` constant, `Spec` and `ExpirySpec` |
| `*.cfg` | scenarios: peer policy, HTLC count, foreign writers, faults, canary mutation |
| `expected.txt` | the contract: one line per TLC run, exact outcome |
| `check.sh` | runs every line, checks exact violation text and the result count |

## Running

```
TLA2TOOLS_JAR=/path/to/tla2tools.jar formal/tla/bolt12link/check.sh
TLA2TOOLS_JAR=... formal/tla/bolt12link/check.sh 'V5 Flap'     # a subset
TLA2TOOLS_JAR=... formal/tla/bolt12link/check.sh --trace V4 FlapRC Spec PROPERTY EveryHtlcResolvesOffChain
formal/tla/bolt12link/check.sh --coverage                      # the table below
```

The jar is pinned by SHA-256 in `check.sh` (TLC2 2026.12.16, rev 7c00e6c);
Java 17 or newer. `TLC_JOBS` sets parallel runs (default 4); every run is a
single TLC worker under `nice`, with its own metadir and `java.io.tmpdir`,
and `-deadlock` (deadlock checking off: a finished payment is a terminal
state; a wedge is caught by the liveness properties).

`check.sh` fails when:

- a run's outcome differs from `expected.txt`: `holds` needs exit 0 and
  "No error has been found"; `violated` needs a non-zero exit and the exact
  text `Invariant P is violated` or `Temporal property P was violated` for
  the property of the line (a different violation or a TLC error fails);
- the number of results differs from the number of lines, or a line is
  malformed;
- a `PROPERTY` has no temporal operator (TLC would check it on the initial
  state only) or an `INVARIANT` has one;
- a `.cfg` is not used by any line;
- the coverage table below is not the one `check.sh --coverage` prints.

## Versions

| Version | Code | Gates |
|---|---|---|
| `V0` | parent of 38c3899 | none |
| `V1` | 38c3899 without its `hasSpontaneousAMPCollision` change | `FixRebuild`: no rebuild under `ErrInvRefEquivocation` (`isNoInvoiceRow`), foreign row drops the set and fails held HTLCs, duplicate on the set write fails HTLCs |
| `V2` | 38c3899 | `FixRebuild`, `FixAMPSet`: `hasSpontaneousAMPCollision` also sees a memory set |
| `V3` | 1882a8c (#11848) | `FixRebuild`, `FixAMPSet`, `FixCancelAckNotify` (c56ab4f): the own-row branch of the set update fails the held HTLCs when the own row is canceled; `FixAddRefusesSet` (1882a8c): registry `AddInvoice` refuses a hash with an open memory set |
| `V4` | #11857 before #11870 | the gates of `V3`, and `FixAmpRowKey`: a spontaneous AMP invoice is stored under `AMPRowKey` of its payment address, so the `AMP` writer adds no row under the hash |
| `V5` | #11857 on #11870 (Current) | the gates of `V4`, and `FixMissedResolution`: `NotifyExitHopHtlc` watches the circuit key of its HTLC from before the lookup (`watchHodl`, invoiceregistry.go:1497), a resolution that finds no subscriber for a watched key is kept (:2671-2675), and `hodlSubscribe` returns it instead of subscribing (:2727-2733), so the call hands it to the link and starts no timer. The code takes a kept resolution only for an HTLC the invoice held when the call read it; here a notification is one step with its update, so a kept resolution is always for the acceptance the call sees and the model needs no such check |

`check.sh` appends `CONSTANT Version = "Vn"`, so every version runs the
same transition system with the same scenario.

#11855 moved the decisions of the set update into a pure state machine
(`invoices/bolt12fsm`), interpreted by one actor per payment hash
(`invoices/bolt12_set_actor.go`). It changed no outcome that this model
tracks, so it adds no version: the step-to-code table below points at the
states and the actor where the rules of `updateBolt12Set` and
`dropForeignBolt12Set` now live. `hasSpontaneousAMPCollision` still refuses
a spontaneous AMP HTLC under a hash with a row or a memory set from `V4`
on; the refusal fails only the AMP HTLC, which this model does not track.

The PR #11870 also retries an MPP timer whose `cancelSingleHtlc`
returns a store error (invoiceregistry.go:458-489). This model has no store
fault on the timer path, so that fix has no gate here; the P model
(`formal/p/bolt12sets`, scenario `TimerFault`) covers it.

## Model step to Go code (anchor #11857, V5)

`invoiceregistry.go`, `update.go`, `bolt12_sets.go` and
`bolt12_set_actor.go` are in `invoices/`; `states.go` is
`invoices/bolt12fsm/states.go`.

| Action / operator | Go |
|---|---|
| `Offer(p)` | peer `update_add_htlc` locked in; forwarding package persisted (`processRemoteAdds`, htlcswitch/link.go:3338; `SetFwdFilter` :3864) |
| `CallLookup(p)` | `processExitHop` (link.go:3949) -> `NotifyExitHopHtlc` (invoiceregistry.go:1354) takes `i.Lock`, `lookupInvoice` (bolt12_sets.go:130-149) |
| `Lookup(p)` | `lookupInvoice`; V0 used `isInvoiceNotFound` there (equivocation counted as not found) |
| `CallDecide(p)` / `Decide` | `notifyExitHopHtlcLocked` (invoiceregistry.go:1485-1574): replay of a held HTLC (:1518), rebuild (`rebuildBolt12Invoice`, bolt12_sets.go:110), equivocation case (invoiceregistry.go:1548-1554), `resolveReplayedHtlc` (update.go:128), then `updateInvoice` (bolt12_sets.go:161), which asks the set actor of the hash (`askBolt12Set`, bolt12_set_actor.go:858; `serve` :398) |
| `Update`, `AddToSet` | the `HtlcUpdate` request on the states: `startUpdate` (states.go:189), `AwaitingRow` (:332), `AwaitingEvaluation` (:384), `AwaitingWrite` (:437); the actor runs the update logic on a copy of the set (`evaluate`, bolt12_set_actor.go:586) |
| `DropForeign` | `dropForeignBolt12Set` (bolt12_set_actor.go:955) -> `ForeignRowFound`, `foreignOnArrival` (states.go:250); a row of another invoice found by the set update (states.go:359-363) or by its write (`WriteDuplicate`, :461-465); `dropSet` (:476) |
| `SilentDrop`, `OwnRowFailed` | the own-row branch of `AwaitingRow` (states.go:347-355): the set goes and the update runs on the row; in V0 any row; from V3 a canceled own row fails the held HTLCs (`FixCancelAckNotify`, :349-352) |
| `WriteSettle` | a released set is written first (`WriteRow`, states.go:398-410), by `idb.AddInvoice` (`writeRow`, bolt12_set_actor.go:661); `AwaitingWrite` (states.go:437-473) |
| `LinkOut`, `NotifyOnly` | `notifyHodlSubscribers` / `hodlSubscribe` (invoiceregistry.go:2662, :2721); the caller executes the outcomes of the states (`resolveBolt12Htlc`, bolt12_sets.go:244; `notifyBolt12Fails`, bolt12_set_actor.go:981); accept starts the MPP timer (`startHtlcTimer`, invoiceregistry.go:1017, called at :1459); `missed` is the resolution kept for the watched HTLC of the call in flight (`hodlWatches`, `FixMissedResolution`) |
| `ErrLogic` | registry error -> `failf` (link.go:3879-3891, :4261) with `ErrInternalError`; `ShouldSendToPeer` (htlcswitch/linkfailure.go:160); `handleLinkFailure` sends `lnwire.Error`, no force close (peer/brontide.go:5487-5564) |
| `ErrDB` | `linkFailureForDBErr` (linkfailure.go:203) -> `dbErrLinkFailure` (:188): disconnect, nothing sent |
| `LinkFail` | `WipeChannel`; link `Stop` -> `HodlUnsubscribeAll` (link.go:698) |
| `ApplyRes(p)` | `processHtlcResolution` (link.go:1602) settles or fails with the peer |
| `Timer(p)` | event loop auto-release (invoiceregistry.go:412-497) -> `cancelSingleHtlc` (:1039), no `i.Lock`; a `TimerFired` request on the states |
| `OpCancel` | `CancelInvoice` -> `cancelInvoiceImpl` (invoiceregistry.go:2250), under `i.Lock`; a `CancelRequested` request on the states |
| `ForeignRowWrite` | `AMP`: spontaneous AMP invoice (`processAMP`, invoiceregistry.go:1256, `hasSpontaneousAMPCollision` :1924, `addAndUpdateSpontaneousInvoice` :2054); refused under a hash with a memory set from V2 (`bolt12SetHoldsHash`, invoiceregistry.go:1929; `SpontaneousInvoice`, states.go:147-153); from V4 stored under `AMPRowKey` (`invoiceHash`, update.go:66), so it takes no row under the hash. `App`: registry `AddInvoice` (invoiceregistry.go:747), which refuses a hash with an open memory set from V3 (`FixAddRefusesSet`: `bolt12SetRefusesAdd`, :758; `AddInvoice`, states.go:157-160). A direct store write that bypasses the registry is not modelled. |
| `PeerOnError` | the peer's reaction to `lnwire.Error` (`ForceCloseOnError`; lnd: `processRemoteError`, link.go:5211, no close) |
| `Reconnect` | link restart: `resolveFwdPkgs` / `resolveFwdPkg` (link.go:1180, :1206-1246) replays unacked adds |
| `Flap` | connection drop between registry calls |
| `Crash`, `Restart` | lnd process crash: memory sets, timers, subscriptions, link state lost |
| `Expiry` | HTLC expiry: the channel resolves on chain (only in `ExpirySpec`) |

## Abstractions

- One channel, one payment hash, one or two HTLCs of equal amount; the set
  completes when all `n` are accepted. Parts are offered in order.
- The commitment dance is atomic: `Offer` and `ApplyRes` are one step each.
- `NotifyExitHopHtlc` is two steps (`CallLookup`, `CallDecide`) because
  the MPP timer runs without `i.Lock` and can fire between them; foreign
  writers and the operator take `i.Lock` and cannot.
- A foreign row has a payment address other than the path id, so a lookup
  by hash and path id returns `ErrInvRefEquivocation`. A foreign row with
  the path id as its address is not modelled.
- The reconstructor always rebuilds; expiry and amount checks, the HTLC
  interceptor and `cancelSet` are not modelled.
- `LostAck` is a commit whose error `sqldb.IsInternalDBError` recognises;
  the `DBErrSendsError` mutation shows the outcome when it does not.
  `WriteRejects` is one write failing with any other error.
- `Reconnect` has weak fairness: lnd does not disconnect after sending
  `lnwire.Error`, so in practice the link stays inactive until the
  connection cycles for another reason.
- Two MPP timers for one HTLC collapse into one boolean.
- Fault budgets: one crash, one lost ack, one flap, one rejected write, one
  foreign row, one operator cancel.
- Fairness: weak for the payer, the link, the registry, the clock, the
  peer, `Reconnect` and `Restart`; none for foreign writers, the operator,
  faults and expiry. `ExpirySpec` adds `WF_vars(Expiry)`.

## Properties

| Property | Kind | Spec |
|---|---|---|
| `ChannelNotClosedByReceiverError` | invariant: no force close caused by an `lnwire.Error` from a registry error | Spec |
| `NoPreimageWithoutRow` | invariant: a settle leaves the registry only with our settled row durable | Spec |
| `OpenSetNeverDroppedByForeignRow` | invariant: no memory set is dropped because a row of another invoice holds the hash | Spec |
| `EveryHtlcResolvesOffChain` | every offered HTLC is settled or failed with the peer, no expiry | Spec |
| `EveryHtlcResolves` | every offered HTLC resolves, on chain included | ExpirySpec |
| `PaymentEventuallySettlesIfNoForeignRow` | no foreign row, operator cancel or MPP cancel implies the payment settles | Spec |
| `PaymentEventuallySettles` | the same with foreign rows allowed | Spec |
| `TypeOK` | invariant | Spec (Combined scenarios) |

## Canaries

Each mutation is a `Mutation` constant that weakens one production rule;
its target property must be violated, and holds in the same scenario
without the mutation:

| Scenario | Mutation (Go rule weakened) | Target | Holds without it in |
|---|---|---|---|
| `CanaryDBErrFC` | `DBErrSendsError` (linkfailure.go:206: DB errors sent to the peer) | `ChannelNotClosedByReceiverError` | `LostAckFC` |
| `CanaryNoNotifyRC` | `DropSetNoNotify` (`dropSet`, states.go:476-485; `notifyBolt12Fails`, bolt12_set_actor.go:981: held HTLCs of a dropped set not failed) | `EveryHtlcResolvesOffChain`; `EveryHtlcResolves` under `Spec` (V2) | `AppRC`; same scenario under `ExpirySpec` |
| `CanarySkipWriteRC` | `SkipReleaseWrite` (states.go:398-410: settle without `WriteRow`) | `NoPreimageWithoutRow` | every scenario |
| `CanarySkipReplayRC` | `SkipReplay` (link.go:1236-1237: no replay of unacked adds) | `PaymentEventuallySettlesIfNoForeignRow` | `LostAckRC` |
| `CanaryNoCancelNotifyRC` | `NoCancelNotify` (states.go:349-352: `FixCancelAckNotify` off) | `EveryHtlcResolvesOffChain` (V3 to V5) | `LostAckRC` |
| `CanaryAddIgnoresSetRC` | `AddIgnoresSet` (invoiceregistry.go:758-761, states.go:157-160: `FixAddRefusesSet` off) | `OpenSetNeverDroppedByForeignRow` (V3 to V5) | `AppRC` |
| `CanaryNoMissedResolutionRC` | `NoMissedResolution` (invoiceregistry.go:1497-1498, :2671-2675, :2727-2733: `FixMissedResolution` off) | `EveryHtlcResolvesOffChain` (V5) | `FlapRC` |

The canaries run at V3 to V5 unless noted. `DropSetNoNotify` runs at V2
only: from V3 on no modelled writer can add a foreign row while a set is
open, so the foreign drop paths are not reached and `CanaryNoNotifyRC`
holds from V3 on (expected lines record that). `NoMissedResolution` runs
at V5 only, the version with its gate. `PaymentEventuallySettles` is
violated in unmutated scenarios (`AMPRC` up to V3, `AppRC` from V4), which
serves as its can-fail evidence.

## Coverage

Generated from the cfg files by `check.sh --coverage`; `check.sh` fails if
this table is stale.

<!-- coverage:begin -->
| Scenario | Policy | HTLCs | ForeignWriters | Faults | Mutation |
|---|---|---|---|---|---|
| AMPFC | ForceCloseOnError | 1..2 | AMP | - | None |
| AMPRC | Reconnect | 1..2 | AMP | - | None |
| AMPSetRC | Reconnect | 2 | AMP | - | None |
| AppFC | ForceCloseOnError | 1..2 | App | - | None |
| AppRC | Reconnect | 1..2 | App | - | None |
| BaseFC | ForceCloseOnError | 1..2 | - | - | None |
| BaseRC | Reconnect | 1..2 | - | - | None |
| CanaryAddIgnoresSetRC | Reconnect | 1..2 | App | - | AddIgnoresSet |
| CanaryDBErrFC | ForceCloseOnError | 1..2 | - | LostAck | DBErrSendsError |
| CanaryNoCancelNotifyRC | Reconnect | 1..2 | - | LostAck | NoCancelNotify |
| CanaryNoMissedResolutionRC | Reconnect | 1..2 | - | Flap | NoMissedResolution |
| CanaryNoNotifyRC | Reconnect | 1..2 | App | - | DropSetNoNotify |
| CanarySkipReplayRC | Reconnect | 1..2 | - | LostAck | SkipReplay |
| CanarySkipWriteRC | Reconnect | 1..2 | - | - | SkipReleaseWrite |
| CombinedFC | ForceCloseOnError | 1..2 | AMP, App | LostAck, Crash, Flap, WriteRejects | None |
| CombinedRC | Reconnect | 1..2 | AMP, App | LostAck, Crash, Flap, WriteRejects | None |
| CrashFC | ForceCloseOnError | 1..2 | - | Crash | None |
| CrashRC | Reconnect | 1..2 | - | Crash | None |
| FlapFC | ForceCloseOnError | 1..2 | - | Flap | None |
| FlapRC | Reconnect | 1..2 | - | Flap | None |
| LostAckFC | ForceCloseOnError | 1..2 | - | LostAck | None |
| LostAckRC | Reconnect | 1..2 | - | LostAck | None |
| RejectFC | ForceCloseOnError | 1..2 | - | WriteRejects | None |
| RejectRC | Reconnect | 1..2 | - | WriteRejects | None |
<!-- coverage:end -->

## V5 (Current) lines that are violated

Each is reproduced with `check.sh --trace V5 <scenario> <spec> <kind>
<property>`. Triage of each is kept with the campaign notes, not here.

| Property | Scenarios | Code |
|---|---|---|
| `ChannelNotClosedByReceiverError` | `RejectFC`, `CombinedFC` | write fault to the caller (states.go:469-471, bolt12_set_actor.go:678-681), invoiceregistry.go:1688-1697, link.go:3879-3891 |
| `EveryHtlcResolvesOffChain` | `RejectFC`, `CombinedFC`, `CanaryDBErrFC` | follows from the force close |
| `PaymentEventuallySettles` | `App*`, `Combined*` | invoiceregistry.go:747 |
| `PaymentEventuallySettlesIfNoForeignRow`, `PaymentEventuallySettles` | `RejectFC`, `CombinedFC` | follows from the force close |

Lines that flip from V2 to V3: `EveryHtlcResolvesOffChain` in `LostAckFC/RC`
(`FixCancelAckNotify`) and `OpenSetNeverDroppedByForeignRow` in
`AppFC/RC` and `CombinedFC/RC` (`FixAddRefusesSet`). Lines that flip from
V3 to V4: `PaymentEventuallySettles` in `AMPFC`, `AMPRC` and `AMPSetRC`
(`FixAmpRowKey`): a spontaneous AMP payment under the hash no longer stops
the BOLT 12 invoice from being paid. In `Combined*` the `App` writer still
does. Lines that flip from V4 to V5: `EveryHtlcResolvesOffChain` in
`FlapFC/RC`, `RejectRC` and `CombinedRC` (`FixMissedResolution`). In V4 a
link that comes back after a flap or an error replays its held HTLC; the
MPP timer of that HTLC can fire between the lookup (`CallLookup`), which
still sees it accepted, and the subscription (`CallDecide`), so its fail
finds no subscriber, the call accepts the HTLC again and the link holds it
for good (invoiceregistry.go:1516-1518, :1039, :1459).
