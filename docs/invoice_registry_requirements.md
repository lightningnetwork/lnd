# What the invoice registry must do

This document lists what the invoice registry owes to the parts of `lnd` that
call it, as numbered properties. It describes behavior, not code structure, so
it holds for any implementation. Models, simulation invariants and property
tests cite the ids below.

It is written for contributors who change the registry, or who check a second
implementation against the first.

## Who depends on the registry

The registry decides what happens to every HTLC whose final hop is this node.
Five kinds of callers depend on that decision:

- **Links** (`htlcswitch/link.go`) call `NotifyExitHopHtlc` for each exit hop
  HTLC, and again for the same HTLC after a restart (a *replay*). A nil answer
  means "held": the resolution comes later on the channel the link passed in.
  A stopping link calls `HodlUnsubscribeAll`, and then closes its queue. An
  error from `NotifyExitHopHtlc` fails the link, so an error is far more
  expensive than failing the HTLC.
- **Resolvers** (`contractcourt/htlc_incoming_contest_resolver.go`) make the
  same call for an HTLC that is already on chain. When it expires there, they
  call `ResolveExitHopHtlcAtExpiry` to settle the race with a late settle.
- **RPC callers** add, look up, settle and cancel invoices.
- **Invoice clients** subscribe to all invoices, with a backlog
  (`SubscribeNotifications`), or to one invoice (`SubscribeSingleInvoice`).
- **The switch** reports final HTLC outcomes through `FinalHtlcSource`.

And the registry itself relies on:

- **The store** (`InvoiceDB`). A write is atomic, and its callback can run
  more than once. A write that returns an error may still have committed. We
  call that a *lost ack*. The store never loses a committed write.
- **The clock and the chain** for the MPP timer and invoice expiry.
- **The HTLC interceptor**, which can block for as long as its client likes.

## Terms

An *HTLC record* is the entry of an HTLC on an invoice row, named by its
circuit key. A record is *accepted*, *released* (`PendingSettle` or
`Settled`), or *dead* (`Canceled` or `Failed`). *Released* means that we let
go of the preimage. Released and dead records are *resolved*.

A *set* is the group of HTLCs that pay together: all HTLCs of an ordinary
invoice, or the HTLCs of one set id for AMP. A BOLT 12 invoice has no row
until its set completes or is canceled. Until then its records live in memory
only, and we call that a *memory set*.

A *waiter* is a channel that a caller passed to `NotifyExitHopHtlc` for an
HTLC that is held.

## Safety

### Preimages

| Id | Property | Where it comes from |
|---|---|---|
| S-PRE-1 | A settle resolution, or a preimage from `ResolveExitHopHtlcAtExpiry` or `LookupAMPHtlcPreimage`, is given out only for an HTLC whose stored record is released. An AMP preimage is matched by set id and child hash instead of by the record of the HTLC that asks. The row is committed first. | `notifyExitHopHtlcLocked`, `TestBolt12WriteFailKeepsPreimage` |
| S-PRE-2 | A new set is released only when its amounts reach the total that every member declares, that total is at least the invoice value, and every member's expiry leaves both CLTV margins at that height. An HTLC without an MPP record or path id is a set of its own. | `updateMpp`, `updateLegacy`, `TestUpdateMppRejectsStaleShard` |
| S-PRE-3 | A hold invoice is released only by `SettleHodlInvoice`, from `Accepted`, with the matching preimage. | `SettleHodlInvoice`, `testSettleHoldInvoice` |
| S-PRE-4 | A preimage that is given out hashes to the payment hash of that HTLC. | `resolveReplayedHtlc`, `reconstructAMPPreimages` |

### Outcomes

| Id | Property | Where it comes from |
|---|---|---|
| S-OUT-1 | No HTLC is both settled and failed. Once its record is resolved, every later answer agrees with that record. | `resolveReplayedHtlc`, `TestResolveReplayedHtlcSettled` |
| S-OUT-2 | An HTLC that was failed to its caller is in no accepted or released record. | `TestBolt12LostCancelAckFailsHeldParts` |
| S-OUT-3 | A resolution sent to a waiter belongs to the current acceptance of its HTLC, not to an earlier one that is gone. | `TestBolt12ReplayAfterSetGoneSkipsOldFail` |
| S-OUT-4 | A replay of a recorded HTLC changes no row and never reaches the interceptor. It is answered even when the HTLC is past its expiry. | `testReplayedAMPHtlcNearExpiry`, `testReplayedHoldKeysendNearExpiry` |
| S-OUT-5 | An error goes to a link only when the store fails, when a stored record is inconsistent, or when the registry stops. | `testInvoiceRegistryProcessingErrors` |
| S-OUT-6 | A fail caused by a recorded HTLC carries the height at which that HTLC was accepted. | `TestBolt12SetHeldFailsCarryAcceptHeight` |

### Sets

| Id | Property | Where it comes from |
|---|---|---|
| S-SET-1 | A release takes every accepted record of the set in one write. No set is ever part released and part accepted. | `addHTLCs`, `settleHodlInvoice` |
| S-SET-2 | An HTLC joins a set only on an open invoice, with the right payment address or path id, the declared total of the set, and an AMP record exactly when the invoice is AMP. | `updateMpp` |
| S-SET-3 | A settled AMP set takes no further HTLC. | `TestUpdateMppRejectsSettledAmpSet` |
| S-SET-4 | A stale member or a failed AMP reconstruction cancels that set alone. The invoice stays open. | `testAmpReconstructionFailCancelsSetOnly` |
| S-SET-5 | An HTLC without an MPP record cannot join while an MPP set is collecting. One that pays an invoice already accepted or released follows that state. | `updateLegacy` |

### Invoices

| Id | Property | Where it comes from |
|---|---|---|
| S-INV-1 | An invoice only moves along `Open`, `Accepted`, `PendingSettle`, `Settled`, or from any of the first three to `Canceled`. From `PendingSettle` it gets there only when a released HTLC was lost. | `getUpdatedInvoiceState`, `finalizeHTLCs` |
| S-INV-2 | A hash names one invoice: a row or a memory set, never both. | `bolt12SetRefusesAdd`, `TestBolt12AddInvoiceRefusesHashOfSet` |
| S-INV-3 | A cancel resolves every accepted record as canceled, in one write, and touches no released record. An AMP invoice with a released set can no longer be canceled. Canceling a canceled invoice succeeds. | `testCancelInvoice` |
| S-INV-4 | Expiry by time never cancels an `Accepted` invoice, except a keysend one. | `TestAcceptedHodlNotExpired`, `testHoldKeysend` |
| S-INV-5 | Expiry by height cancels an `Accepted` hold invoice once the lowest HTLC expiry is within the configured delta. | `testHeightExpiryWithRegistry` |
| S-INV-6 | The MPP timer cancels a record only while its invoice is open and only after the hold duration. | `cancelSingleHtlc`, `testMppPayment` |
| S-INV-7 | `ResolveExitHopHtlcAtExpiry` either returns the preimage of a released HTLC, or makes sure that the HTLC can never be released. For an `Accepted` invoice that cancels the invoice. | `testResolveExitHopHtlcAtExpiry` |

### Final outcomes

| Id | Property | Where it comes from |
|---|---|---|
| S-FIN-1 | A `PendingSettle` record becomes `Settled` or `Failed` only on a final outcome of that HTLC. | `finalizeHtlc` |
| S-FIN-2 | A recorded outcome wins over an inferred one. | `testPendingSettleRecordedOutcomeWins` |
| S-FIN-3 | An invoice leaves `PendingSettle` when its last pending record does. Any lost record makes it `Canceled`. | `testPendingSettleOnChainLoss`, `testSettleCollection` |

### Interceptor and spontaneous payments

| Id | Property | Where it comes from |
|---|---|---|
| S-INT-1 | The interceptor sees each fresh HTLC that names an invoice, before anything is written for it. An interceptor failure fails that HTLC and writes nothing. | `testInvoiceRegistryProcessingErrors` |
| S-INT-2 | A "cancel set" answer cancels the accepted records of the HTLC's set, and fails the HTLC. | `testFailPartialMPPPaymentExternal`, `TestBolt12CancelSetFreesSet` |
| S-SPO-1 | A spontaneous payment leaves a row only if its HTLC was recorded, unless the node stops between the two writes. | `testInvoiceRegistryProcessingErrors` |
| S-SPO-2 | A spontaneous AMP payment whose child hash or set id belongs to another invoice fails, and leaves no row. | `testAMPRowKeyHashStaysFree`, `TestBolt12SpontaneousAMPDuringSet` |

### BOLT 12

| Id | Property | Where it comes from |
|---|---|---|
| S-B12-1 | Every fresh HTLC of a BOLT 12 set is checked against its own envelope and path id. | `TestBolt12RebuildNeedsEnvelopeAndPathID`, `TestBolt12RefusesShardAfterOfferDisabled` |
| S-B12-2 | A BOLT 12 row is first written when its set is released or canceled, never for a set that is still collecting. | `TestBolt12FailedFirstShardLeavesNoRow` |
| S-B12-3 | A canceled BOLT 12 row is never deleted by canceled invoice cleanup, so the invoice cannot be paid later. | `testDeleteCanceledKeepsBolt12` |
| S-B12-4 | Once a row of another invoice holds the hash, the memory set is dropped and its HTLCs fail. | `TestBolt12ForeignRowDuringSetFailsHeldParts` |

### Waiters

| Id | Property | Where it comes from |
|---|---|---|
| S-SUB-1 | A waiter gets at most one resolution per call that returned "held". | `hodlSubscribe` |
| S-SUB-2 | Nothing is sent to a channel after `HodlUnsubscribeAll` returned for it. | `link.Stop` |
| S-SUB-3 | If several channels wait for one HTLC (a link and a resolver can), each of them is served. | `notifyHodlSubscribers` |

### Clients

| Id | Property | Where it comes from |
|---|---|---|
| S-CLI-1 | A client learns of a state only after it is stored. An `Open` event of a BOLT 12 set comes with its row. | `TestBolt12SendsOpenAtWrite` |
| S-CLI-2 | A client gets new invoices in add order and settled ones in settle order, each at most once. A client that passed no index gets them in the order in which the registry learns of them. | `testSubscribeBacklogNoDuplicate` |
| S-CLI-3 | A single invoice client first gets the current state, then only later states. | `deliverSingleBacklogEvents` |

## Liveness

Each of these holds once the store works again, and as long as the registry
runs. None of them may depend on an ack having arrived.

| Id | Property | Where it comes from |
|---|---|---|
| L-RES-1 | A waiter whose record is resolved gets that resolution. It makes no difference when the waiter came, or which caller resolved the record. | `testReplayCanceledBeforeSubscribe` |
| L-MPP-1 | An accepted record on an open invoice, whose HTLC was handed to the registry since it started, is released or canceled soon after the hold duration. This doesn't cover an HTLC that was accepted before the start, as long as each call for it fails. The registry may not have read its row, and the link hands it in again. | `testMppTimerRetriesStoreError` |
| L-EXP-1 | An open invoice past its expiry time gets canceled, with or without a restart, unless it is an AMP invoice with a released set. | `testInvoiceExpiryWithRegistry`, `testOldInvoiceRemovalOnStart` |
| L-EXP-2 | An `Accepted` hold invoice within the height delta gets canceled. | `testHeightExpiryWithRegistry` |
| L-FIN-1 | A `PendingSettle` record whose outcome is recorded or can be inferred gets finalized, also after a restart. | `testPendingSettleRetryFailedWrite`, `testPendingSettleInferOnTick` |
| L-CLI-1 | A live client learns of every invoice that is added, and of every invoice or AMP set that settles. | `testSettleInvoice` |
| L-CLI-2 | A backlog holds every open or settled invoice after the indexes that the client passed in, and nothing gets lost between the backlog and the live events. | `testSubscribeBacklogNoDuplicate` |
| L-SRV-1 | A client that does not read, or an interceptor that does not answer, stops no timer, settle, cancel or outcome of another invoice. | `NotifyExitHopHtlc` timer comment |
| L-GC-1 | An invoice canceled at runtime is deleted if the config asks for it, except as in S-B12-3, and unless it released a preimage. This is best effort. | `testInvoiceExpiryWithRegistry` |

## What the current registry does not guarantee

The registry of today violates these properties when an ack is lost, a write
fails, or two calls overlap. They are the known bugs a simulation has to find
when we put them back:

| Bug | Violates |
|---|---|
| The MPP timer gives up after a store error (fixed) | L-MPP-1 |
| A retried MPP timer finds the HTLC canceled and sends nothing | L-RES-1 |
| A resolution that comes before the subscription is lost (fixed) | L-RES-1 |
| A stale fail of an earlier acceptance reaches a new one, or a valid one is dropped (fixed) | S-OUT-3, L-RES-1 |
| After a lost ack, retries of settle, cancel and expiry tell no link | L-RES-1 |
| After a lost ack, an accepted hold invoice is not watched by height | L-EXP-2 |
| The expiry watcher drops an invoice after any failed cancel | L-EXP-1, L-EXP-2 |
| After a lost ack in `AddInvoice`, nothing watches the invoice | L-EXP-1 |
| After a lost ack of the last final outcome, no `Settled` event is sent | L-CLI-1 |
| A preimage found at expiry leaves the HTLC untracked | L-FIN-1 |

The comparison with the new registry found three more, which need no fault:

| Bug | Violates |
|---|---|
| An HTLC that pays an accepted hold invoice again is not watched by height | L-EXP-2 |
| After a restart, an accepted keysend invoice has no hold time | L-EXP-1 |
| The timers of a deleted invoice end the next one with the same hash | L-MPP-1 |

One more is in the KV store, so both registries have it. If the invoice at the
index that a client passes in was deleted, then `InvoicesAddedSince` skips the
invoice after it (L-CLI-2).

## Accidental behavior

Nothing should rely on the following. A second implementation may differ here,
and a comparison with the current one has to allow for it. Unless noted, we
found no caller that depends on it.

| Id | Behavior |
|---|---|
| A-1 | The outcome label on the resolutions of sibling HTLCs is the label of the HTLC that completed the set. The link only tells an MPP timeout from everything else. |
| A-2 | A settle or cancel notifies HTLCs that were already resolved again. They have no waiter by then. |
| A-3 | Client events of a BOLT 11 AMP invoice carry the child hash of the HTLC. So a single invoice client of an AMP invoice never hears of its payments. |
| A-4 | A backlog can send a settled invoice twice, once for each index. Both copies come on the channel for settled invoices, since the channel is picked by state. |
| A-5 | A slow backlog query stops the event loop, and all MPP timers with it. |
| A-6 | An index of 0 means "no backlog", not "from the start". This one is documented in the RPC, so callers do rely on it. |
| A-7 | An accepted record gets its MPP timer only when its link replays the HTLC. After a restart, a record whose HTLC never comes back stays accepted. |
| A-8 | The resolution channel gets a value while the registry holds its lock, so a receiver that does not read stops the registry. Links and resolvers pass queues for that reason. |
| A-9 | `SettleHodlInvoice` returns `ErrInvoiceAlreadySettled` when it is retried after a lost ack. The RPC server treats that as success. |
| A-10 | An invoice that a client adds with an expiry in the past is stored, and canceled a moment later. |

## Out of scope

The store schema, the checks of a BOLT 12 envelope (`Bolt12Reconstructor`),
invoice creation in `lnrpc/invoicesrpc`, and offline cleanup of canceled rows
at startup are inputs of the registry here. We take the store at its word: a
committed row is durable, and a write is atomic.
