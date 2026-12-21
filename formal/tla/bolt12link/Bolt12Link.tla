----------------------------- MODULE Bolt12Link -----------------------------
(***************************************************************************)
(* An upstream channel peer pays a BOLT 12 invoice of an lnd node over one *)
(* channel, in one or two HTLCs. lnd's link hands each locked-in HTLC to   *)
(* the invoice registry (exit hop). A registry error fails the link; an    *)
(* error that is not a database error sends lnwire.Error to the peer. The  *)
(* peer either force closes on that Error (LDK, Eclair, per BOLT 1) or     *)
(* waits for a reconnect (lnd). On a reconnect the link replays every      *)
(* unacked add and calls the registry again.                               *)
(*                                                                         *)
(* The registry side abstracts the BOLT 12 receive state machine           *)
(* (invoices/bolt12fsm) and its per-hash actor (bolt12_set_actor.go): a    *)
(* memory set per payment hash (lost on crash), a durable row unique on    *)
(* the hash, a foreign writer that adds a row of another invoice under the *)
(* hash, the MPP timer, and store faults (lost write ack, rejected write). *)
(*                                                                         *)
(* Pure TLA+. Version selects the code: V0 is the parent of 38c3899, V1 is *)
(* 38c3899 without FixAMPSet, V2 is 38c3899, V3 is 1882a8c (#11848), V4 is *)
(* #11857 before #11870, which stores a spontaneous AMP                    *)
(* invoice under AMPRowKey, and V5 is #11857 on #11870                     *)
(* (Current). See README.md for the action to Go code table.               *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Version,     \* "V0" .. "V5" (V5 = Current = #11857)
    Policy,      \* the peer's reaction to lnwire.Error
    MinParts,    \* the payer splits the payment into MinParts..MaxParts
    MaxParts,    \* HTLCs
    ForeignWriters, \* who may add a row of another invoice under the
                    \* hash: "AMP" (spontaneous AMP with AcceptAMP), "App"
                    \* (registry AddInvoice by the operator or an app)
    Faults,      \* "LostAck", "Crash", "Flap", "WriteRejects"
    MaxCrashes,
    Mutation     \* "None" or one canary mutation, see README.md

ASSUME Version \in {"V0", "V1", "V2", "V3", "V4", "V5"}
ASSUME Policy \in {"ForceCloseOnError", "Reconnect"}
ASSUME MaxParts \in {1, 2}
ASSUME MinParts \in 1..MaxParts
ASSUME ForeignWriters \subseteq {"AMP", "App"}
ASSUME Faults \subseteq {"LostAck", "Crash", "Flap", "WriteRejects"}
ASSUME MaxCrashes \in Nat
ASSUME Mutation \in {"None", "DBErrSendsError", "DropSetNoNotify",
                     "SkipReleaseWrite", "SkipReplay", "NoCancelNotify",
                     "AddIgnoresSet", "NoMissedResolution"}

Parts == 1..MaxParts

\* 38c3899: a row of another invoice under the hash is not rebuilt
\* (isNoInvoiceRow), drops the memory set and fails its held HTLCs; a
\* duplicate on the write of a complete set fails the HTLCs instead of
\* returning an error to the link.
FixRebuild == Version \in {"V1", "V2", "V3", "V4", "V5"}

\* 38c3899: hasSpontaneousAMPCollision also refuses a hash with a memory set.
FixAMPSet == Version \in {"V2", "V3", "V4", "V5"}

\* c56ab4f: the own-row branch of the set update fails the held HTLCs of
\* the set when the own row is canceled.
FixCancelAckNotify ==
    Version \in {"V3", "V4", "V5"} /\ Mutation # "NoCancelNotify"

\* 1882a8c: registry AddInvoice refuses a hash with an open memory set.
FixAddRefusesSet ==
    Version \in {"V3", "V4", "V5"} /\ Mutation # "AddIgnoresSet"

\* #11857: the invoice of a spontaneous AMP HTLC is stored under AMPRowKey
\* of its payment address, so it never takes the hash. The AMP writer then
\* adds no row under the hash; hasSpontaneousAMPCollision still refuses an
\* AMP HTLC under a hash with a row or a memory set, which changes nothing
\* that this model tracks.
FixAmpRowKey == Version \in {"V4", "V5"}

\* #11870: NotifyExitHopHtlc watches the circuit key of
\* its HTLC from before the lookup (watchHodl). A resolution that finds no
\* subscriber for the watched key is kept, and hodlSubscribe returns it
\* instead of subscribing, so the call hands it to the link and starts no
\* timer. The other fix of that branch, the retry of an MPP timer that hits
\* a store error, is not modelled: no store fault reaches the timer here.
FixMissedResolution ==
    Version = "V5" /\ Mutation # "NoMissedResolution"

VARIABLES
    n,           \* number of HTLCs of the payment (chosen once)
    htlc,        \* channel state of each HTLC (durable, both ends)
    lnk,         \* link state of an offered HTLC (volatile)
    mailbox,     \* resolution waiting in the link's hodl queue (volatile)
    sub,         \* registry hodl subscription of the link (volatile)
    timer,       \* pending MPP auto-release timer (volatile)
    call,        \* HTLC whose NotifyExitHopHtlc is in flight, 0 if none
    snap,        \* lookupInvoice result of the call in flight
    missed,      \* resolution kept for the watched HTLC of the call
    mset,        \* memory set: state of each HTLC in it (volatile)
    msetOn,      \* a memory set exists for the hash (volatile)
    row,         \* the durable invoice row under the hash
    rowHtlc,     \* HTLC states recorded in our own row
    chan,        \* channel state
    lndUp,       \* lnd process is running
    linkUp,      \* the link is active
    errSent,     \* lnwire.Error sent, peer has not reacted yet
    crashes, lostAcks, flaps, rejects,   \* fault budgets used
    foreignWritten, \* a foreign writer added its row
    opCanceled,  \* the operator called CancelInvoice for the hash
    mppCanceled, \* an MPP timer canceled an accepted HTLC
    dropped      \* a memory set was dropped because of a foreign row

vars == <<n, htlc, lnk, mailbox, sub, timer, call, snap, missed, mset,
          msetOn, row, rowHtlc, chan, lndUp, linkUp, errSent, crashes,
          lostAcks, flaps, rejects, foreignWritten, opCanceled, mppCanceled,
          dropped>>

NoSet == [q \in Parts |-> "no"]
NoSnap == [kind |-> "idle", hp |-> "no"]
OwnRow == {"settled", "canceled"}

TypeOK ==
    /\ n \in MinParts..MaxParts
    /\ htlc \in [Parts -> {"none", "offered", "settled", "failed", "onchain"}]
    /\ lnk \in [Parts -> {"pending", "held", "done", "lost"}]
    /\ mailbox \in [Parts -> {"none", "settle", "fail"}]
    /\ sub \in [Parts -> BOOLEAN]
    /\ timer \in [Parts -> BOOLEAN]
    /\ call \in 0..MaxParts
    /\ snap \in [kind : {"idle", "none", "set", "own", "equiv"},
                 hp : {"no", "acc", "can", "settled", "canceled"}]
    /\ missed \in {"none", "settle", "fail"}
    /\ mset \in [Parts -> {"no", "acc", "can"}]
    /\ msetOn \in BOOLEAN
    /\ row \in {"none", "settled", "canceled", "foreign"}
    /\ rowHtlc \in [Parts -> {"no", "settled", "canceled"}]
    /\ chan \in {"open", "closed_err", "closed_expiry"}
    /\ lndUp \in BOOLEAN /\ linkUp \in BOOLEAN /\ errSent \in BOOLEAN

Init ==
    /\ n \in MinParts..MaxParts
    /\ htlc = [q \in Parts |-> "none"]
    /\ lnk = [q \in Parts |-> "pending"]
    /\ mailbox = [q \in Parts |-> "none"]
    /\ sub = [q \in Parts |-> FALSE]
    /\ timer = [q \in Parts |-> FALSE]
    /\ call = 0
    /\ snap = NoSnap
    /\ missed = "none"
    /\ mset = NoSet
    /\ msetOn = FALSE
    /\ row = "none"
    /\ rowHtlc = [q \in Parts |-> "no"]
    /\ chan = "open"
    /\ lndUp = TRUE
    /\ linkUp = TRUE
    /\ errSent = FALSE
    /\ crashes = 0 /\ lostAcks = 0 /\ flaps = 0 /\ rejects = 0
    /\ foreignWritten = FALSE /\ opCanceled = FALSE
    /\ mppCanceled = FALSE /\ dropped = FALSE

Live(q) == htlc[q] = "offered"

\* Accepted HTLCs of the memory set.
Acc == {q \in Parts : msetOn /\ mset[q] = "acc"}

\* HTLCs recorded in the memory set, in any state.
InSet == {q \in Parts : msetOn /\ mset[q] # "no"}

OnChain == [q \in Parts |-> IF htlc[q] = "offered" THEN "onchain" ELSE htlc[q]]

(***************************************************************************)
(* Registry to link plumbing.                                              *)
(***************************************************************************)

\* notifyHodlSubscribers reaches a held HTLC only through a live
\* subscription; without one the resolution is dropped.
Delivered(S) == {q \in S : sub[q] /\ Live(q)}

\* NotifyExitHopHtlc for p returns dir ("settle", "fail" or "accept");
\* held HTLCs in S learn rs through their subscriptions. An accept holds
\* p, subscribes it and starts its MPP timer (autoRelease: the set is open).
\* With FixMissedResolution an accept of p whose resolution came during the
\* call returns that resolution instead.
LinkOut(p, dir0, S, rs) ==
    LET D == Delivered(S \ {p})
        dir == IF FixMissedResolution /\ dir0 = "accept" /\ missed # "none"
               THEN missed ELSE dir0
    IN
    /\ mailbox' = [q \in Parts |->
                     IF q = p /\ dir \in {"settle", "fail"} THEN dir
                     ELSE IF q \in D THEN rs ELSE mailbox[q]]
    /\ lnk' = [q \in Parts |->
                 IF q = p THEN (IF dir = "accept" THEN "held" ELSE "done")
                 ELSE IF q \in D THEN "done" ELSE lnk[q]]
    /\ sub' = [q \in Parts |->
                 IF q = p THEN dir = "accept"
                 ELSE IF q \in D THEN FALSE ELSE sub[q]]
    /\ timer' = IF dir = "accept" THEN [timer EXCEPT ![p] = TRUE] ELSE timer

\* Notifications without an HTLC call (timer, operator cancel). The HTLC
\* of a call in flight has no subscription yet; with FixMissedResolution
\* its first resolution is kept for the call.
NotifyOnly(S, rs) ==
    LET D == Delivered(S) IN
    /\ mailbox' = [q \in Parts |-> IF q \in D THEN rs ELSE mailbox[q]]
    /\ lnk' = [q \in Parts |-> IF q \in D THEN "done" ELSE lnk[q]]
    /\ sub' = [q \in Parts |-> IF q \in D THEN FALSE ELSE sub[q]]
    /\ missed' = IF FixMissedResolution /\ call \in S /\ ~sub[call]
                     /\ missed = "none"
                  THEN rs ELSE missed

\* The link fails: it leaves the switch, its hodl queue and subscriptions
\* go (HodlUnsubscribeAll), and every unacked add is replayed on restart.
\* sendErr: lnwire.Error goes to the peer (ShouldSendToPeer).
LinkFail(sendErr) ==
    /\ linkUp' = FALSE
    /\ lnk' = [q \in Parts |-> "pending"]
    /\ mailbox' = [q \in Parts |-> "none"]
    /\ sub' = [q \in Parts |-> FALSE]
    /\ call' = 0
    /\ errSent' = sendErr

\* A registry error that is not a database error: ErrInternalError, sent.
ErrLogic == LinkFail(TRUE)

\* A database error: linkFailureForDBErr, a quiet disconnect.
ErrDB == LinkFail(Mutation = "DBErrSendsError")

(***************************************************************************)
(* lookupInvoice (bolt12_sets.go:130-149) as seen by notifyExitHopHtlc.    *)
(* kind: "own" our row, "equiv" a foreign row (ErrInvRefEquivocation:      *)
(* the row's payment address is not the path id), "set" a memory set,      *)
(* "none" nothing. V0 counted ErrInvRefEquivocation as not found, so a     *)
(* memory set next to a foreign row was still returned.                    *)
(***************************************************************************)
Lookup(p) ==
    LET k == IF row \in OwnRow THEN "own"
             ELSE IF row = "foreign" /\ (FixRebuild \/ ~msetOn) THEN "equiv"
             ELSE IF msetOn THEN "set"
             ELSE "none"
        hp == CASE k = "own" -> rowHtlc[p]
                [] k = "set" -> mset[p]
                [] OTHER -> "no"
    IN [kind |-> k, hp |-> hp]

(***************************************************************************)
(* Outcomes of one registry step. Each names every variable it keeps.      *)
(***************************************************************************)
KeepHist == UNCHANGED <<lostAcks, rejects, mppCanceled, dropped>>

Direct(p, dir) ==
    /\ LinkOut(p, dir, {}, "none")
    /\ UNCHANGED <<mset, msetOn, row, rowHtlc, linkUp, errSent>>
    /\ KeepHist

\* dropForeignBolt12Set (bolt12_set_actor.go:955) and the foreign branches
\* of the set update (bolt12fsm/states.go:359-363, :461-465), through
\* dropSet (:476): the set goes, its held HTLCs fail at once, and the HTLC
\* of the call fails.
DropForeign(p) ==
    /\ msetOn' = FALSE
    /\ mset' = NoSet
    /\ dropped' = (dropped \/ msetOn)
    /\ LinkOut(p, "fail",
               IF Mutation = "DropSetNoNotify" THEN {} ELSE Acc, "fail")
    /\ UNCHANGED <<row, rowHtlc, linkUp, errSent, lostAcks, rejects,
                   mppCanceled>>

\* Held HTLCs that the own-row branch of the set update fails when it
\* drops the set: those of a set whose own row is canceled, from V3 on
\* (bolt12fsm/states.go:349-352).
OwnRowFailed == IF FixCancelAckNotify /\ row = "canceled" THEN Acc ELSE {}

\* The set update with a set next to a row it does not fail on: V0 for any
\* row, V1 and later for our own row (bolt12fsm/states.go:347-355). The
\* set goes; before V3 without a word to its held HTLCs. idb.UpdateInvoice
\* then fails the HTLC of the call.
SilentDrop(p) ==
    /\ msetOn' = FALSE
    /\ mset' = NoSet
    /\ dropped' = (dropped \/ (msetOn /\ row = "foreign"))
    /\ LinkOut(p, "fail", OwnRowFailed, "fail")
    /\ UNCHANGED <<row, rowHtlc, linkUp, errSent, lostAcks, rejects,
                   mppCanceled>>

\* The set is complete and releases the preimage: WriteRow
\* (bolt12fsm/states.go:398-410), idb.AddInvoice (bolt12_set_actor.go:661),
\* AwaitingWrite (bolt12fsm/states.go:437-473).
WriteSettle(p, base, acc) ==
    LET newRow == [q \in Parts |->
                     IF q \in acc THEN "settled"
                     ELSE IF base[q] = "can" THEN "canceled" ELSE "no"]
    IN
    IF row = "none" THEN
        \/ /\ row' = IF Mutation = "SkipReleaseWrite" THEN row ELSE "settled"
           /\ rowHtlc' = IF Mutation = "SkipReleaseWrite" THEN rowHtlc
                         ELSE newRow
           /\ msetOn' = FALSE
           /\ mset' = NoSet
           /\ LinkOut(p, "settle", acc, "settle")
           /\ UNCHANGED <<linkUp, errSent>>
           /\ KeepHist
        \* The commit lands, the ack is lost: the set stays as it was.
        \/ /\ "LostAck" \in Faults /\ lostAcks = 0
           /\ lostAcks' = 1
           /\ row' = "settled"
           /\ rowHtlc' = newRow
           /\ UNCHANGED <<mset, msetOn, timer>>
           /\ ErrDB
           /\ UNCHANGED <<rejects, mppCanceled, dropped>>
        \* The store refuses the write with an error that is not a
        \* database error.
        \/ /\ "WriteRejects" \in Faults /\ rejects = 0
           /\ rejects' = 1
           /\ UNCHANGED <<row, rowHtlc, mset, msetOn, timer>>
           /\ ErrLogic
           /\ UNCHANGED <<lostAcks, mppCanceled, dropped>>
    ELSE IF FixRebuild THEN DropForeign(p)
    \* V0: ErrDuplicateInvoice goes back to the link.
    ELSE /\ ErrLogic
         /\ UNCHANGED <<mset, msetOn, row, rowHtlc, timer>>
         /\ KeepHist

\* The update logic adds p to the set (UpdateInvoice on a copy).
AddToSet(p) ==
    LET base == IF msetOn THEN mset ELSE NoSet
        acc == {q \in Parts : base[q] = "acc"} \cup {p}
    IN
    IF Cardinality(acc) = n THEN WriteSettle(p, base, acc)
    ELSE /\ mset' = [base EXCEPT ![p] = "acc"]
         /\ msetOn' = TRUE
         /\ LinkOut(p, "accept", {}, "none")
         /\ UNCHANGED <<row, rowHtlc, linkUp, errSent>>
         /\ KeepHist

\* updateInvoice -> the set actor (bolt12_set_actor.go:398) with a rebuilt
\* invoice, on the current state: only the timer runs between lookup and
\* update.
Update(p) ==
    IF ~msetOn \/ row = "none" THEN AddToSet(p)
    ELSE IF row = "foreign" /\ FixRebuild THEN DropForeign(p)
    ELSE SilentDrop(p)

\* notifyExitHopHtlcLocked (invoiceregistry.go:1485-1574) after the lookup.
Decide(p, s) ==
    CASE s.kind = "set" /\ s.hp = "acc" -> Direct(p, "accept")
      [] s.kind = "set" /\ s.hp = "can" -> Direct(p, "fail")
      [] s.kind \in {"set", "none"} -> Update(p)
      [] s.kind = "equiv" /\ ~FixRebuild -> Update(p)
      [] s.kind = "equiv" -> DropForeign(p)
      [] s.kind = "own" /\ s.hp = "settled" -> Direct(p, "settle")
      [] s.kind = "own" /\ s.hp = "canceled" -> Direct(p, "fail")
      [] s.kind = "own" -> IF msetOn THEN SilentDrop(p)
                           ELSE Direct(p, "fail")

(***************************************************************************)
(* Actions.                                                                *)
(***************************************************************************)

\* The peer adds HTLC p; it locks in and the forwarding package persists.
Offer(p) ==
    /\ chan = "open" /\ linkUp
    /\ p <= n
    /\ htlc[p] = "none"
    /\ IF p = 1 THEN TRUE ELSE htlc[p - 1] # "none"
    /\ htlc' = [htlc EXCEPT ![p] = "offered"]
    /\ lnk' = [lnk EXCEPT ![p] = "pending"]
    /\ UNCHANGED <<n, mailbox, sub, timer, call, snap, missed, mset, msetOn,
                   row, rowHtlc, chan, lndUp, linkUp, errSent, crashes,
                   lostAcks, flaps, rejects, foreignWritten,
                   opCanceled, mppCanceled, dropped>>

\* processExitHop -> NotifyExitHopHtlc, first half: takes the registry
\* lock and looks the invoice up. Adds are handled in package order.
CallLookup(p) ==
    /\ lndUp /\ linkUp /\ call = 0
    /\ Live(p) /\ lnk[p] = "pending"
    /\ \A q \in Parts : q < p => ~(Live(q) /\ lnk[q] = "pending")
    /\ call' = p
    /\ snap' = Lookup(p)
    /\ UNCHANGED <<n, htlc, lnk, mailbox, sub, timer, missed, mset, msetOn, row,
                   rowHtlc, chan, lndUp, linkUp, errSent, crashes, lostAcks,
                   flaps, rejects, foreignWritten,
                   opCanceled, mppCanceled, dropped>>

\* Second half, still under the registry lock: decide, update, write at
\* most one row, subscribe, return to the link.
CallDecide(p) ==
    /\ call = p /\ lndUp /\ linkUp
    /\ call' = 0
    /\ snap' = NoSnap
    /\ missed' = "none"
    /\ Decide(p, snap)
    /\ UNCHANGED <<n, htlc, chan, lndUp, crashes, flaps, foreignWritten,
                   opCanceled>>

\* The link settles or fails the HTLC with the peer.
ApplyRes(p) ==
    /\ linkUp /\ Live(p) /\ mailbox[p] # "none"
    /\ htlc' = [htlc EXCEPT ![p] = IF mailbox[p] = "settle"
                                   THEN "settled" ELSE "failed"]
    /\ mailbox' = [mailbox EXCEPT ![p] = "none"]
    /\ UNCHANGED <<n, lnk, sub, timer, call, snap, missed, mset, msetOn, row,
                   rowHtlc, chan, lndUp, linkUp, errSent, crashes, lostAcks,
                   flaps, rejects, foreignWritten,
                   opCanceled, mppCanceled, dropped>>

\* The MPP timer of p fires: cancelSingleHtlc (invoiceregistry.go:1039).
\* It does not take the registry lock.
Timer(p) ==
    /\ timer[p] /\ lndUp
    /\ timer' = [timer EXCEPT ![p] = FALSE]
    /\ IF ~msetOn \/ (row = "none" /\ mset[p] # "acc") THEN
          \* no set: idb.UpdateInvoice finds no open invoice, no-op
          /\ UNCHANGED <<mailbox, lnk, sub, missed, mset, msetOn, mppCanceled,
                         dropped>>
       ELSE IF row = "none" THEN
          LET m2 == [mset EXCEPT ![p] = "can"]
              left == {q \in Parts : m2[q] = "acc"}
          IN /\ msetOn' = (left # {})
             /\ mset' = IF left # {} THEN m2 ELSE NoSet
             /\ mppCanceled' = TRUE
             /\ NotifyOnly({p}, "fail")
             /\ UNCHANGED dropped
       ELSE IF row = "foreign" /\ FixRebuild THEN
          /\ msetOn' = FALSE /\ mset' = NoSet /\ dropped' = TRUE
          /\ NotifyOnly(IF Mutation = "DropSetNoNotify" THEN {} ELSE Acc,
                        "fail")
          /\ UNCHANGED mppCanceled
       ELSE
          /\ msetOn' = FALSE /\ mset' = NoSet
          /\ dropped' = (dropped \/ row = "foreign")
          /\ NotifyOnly(OwnRowFailed, "fail")
          /\ UNCHANGED mppCanceled
    /\ UNCHANGED <<n, htlc, call, snap, row, rowHtlc, chan, lndUp, linkUp,
                   errSent, crashes, lostAcks, flaps, rejects, foreignWritten,
                   opCanceled>>

\* The operator cancels the invoice of the hash once: cancelInvoiceImpl
\* (invoiceregistry.go:2250), under the registry lock.
OpCancel ==
    /\ ~opCanceled /\ call = 0 /\ lndUp
    /\ opCanceled' = TRUE
    /\ IF ~msetOn THEN
          UNCHANGED <<mailbox, lnk, sub, missed, mset, msetOn, row, rowHtlc,
                      lostAcks, rejects, dropped>>
       ELSE IF row = "none" THEN
          LET can == [q \in Parts |-> IF mset[q] # "no" THEN "canceled"
                                       ELSE "no"]
          IN
          \/ /\ row' = "canceled" /\ rowHtlc' = can
             /\ msetOn' = FALSE /\ mset' = NoSet
             /\ NotifyOnly(InSet, "fail")
             /\ UNCHANGED <<lostAcks, rejects, dropped>>
          \* The canceled row commits, the ack is lost, the set
          \* stays and no held HTLC is told.
          \/ /\ "LostAck" \in Faults /\ lostAcks = 0
             /\ lostAcks' = 1
             /\ row' = "canceled" /\ rowHtlc' = can
             /\ UNCHANGED <<mailbox, lnk, sub, missed, mset, msetOn, rejects,
                            dropped>>
          \/ /\ "WriteRejects" \in Faults /\ rejects = 0
             /\ rejects' = 1
             /\ UNCHANGED <<mailbox, lnk, sub, missed, mset, msetOn, row,
                            rowHtlc, lostAcks, dropped>>
       ELSE IF row = "foreign" /\ FixRebuild THEN
          /\ msetOn' = FALSE /\ mset' = NoSet /\ dropped' = TRUE
          /\ NotifyOnly(IF Mutation = "DropSetNoNotify" THEN {} ELSE Acc,
                        "fail")
          /\ UNCHANGED <<row, rowHtlc, lostAcks, rejects>>
       ELSE
          /\ msetOn' = FALSE /\ mset' = NoSet
          /\ dropped' = (dropped \/ row = "foreign")
          /\ NotifyOnly(OwnRowFailed, "fail")
          /\ UNCHANGED <<row, rowHtlc, lostAcks, rejects>>
    /\ UNCHANGED <<n, htlc, timer, call, snap, chan, lndUp, linkUp, errSent,
                   crashes, flaps, foreignWritten, mppCanceled>>

\* A foreign writer adds a row of another invoice under the hash, once.
\* AMP: a spontaneous AMP HTLC with child hash = our hash that stays
\* accepted (processAMP, addAndUpdateSpontaneousInvoice); refused by
\* hasSpontaneousAMPCollision when a row holds the hash, and from V2 on also
\* when a memory set does. From V4 on its invoice is stored under
\* AMPRowKey and takes no row under the hash. App: registry AddInvoice,
\* which refuses a hash with a memory set from V3 on. A direct store write
\* that bypasses the registry is not modelled.
ForeignRowWrite ==
    /\ ~foreignWritten /\ call = 0 /\ lndUp /\ row = "none"
    /\ \/ "App" \in ForeignWriters /\ ~(FixAddRefusesSet /\ msetOn)
       \/ /\ "AMP" \in ForeignWriters /\ ~FixAmpRowKey
          /\ ~(FixAMPSet /\ msetOn)
    /\ row' = "foreign"
    /\ foreignWritten' = TRUE
    /\ UNCHANGED <<n, htlc, lnk, mailbox, sub, timer, call, snap, missed, mset,
                   msetOn, rowHtlc, chan, lndUp, linkUp, errSent, crashes,
                   lostAcks, flaps, rejects, opCanceled, mppCanceled,
                   dropped>>

\* The peer receives lnwire.Error for the channel.
PeerOnError ==
    /\ errSent /\ chan = "open"
    /\ errSent' = FALSE
    /\ IF Policy = "ForceCloseOnError"
       THEN chan' = "closed_err" /\ htlc' = OnChain
       ELSE UNCHANGED <<chan, htlc>>
    /\ UNCHANGED <<n, lnk, mailbox, sub, timer, call, snap, missed, mset,
                   msetOn, row, rowHtlc, lndUp, linkUp, crashes, lostAcks,
                   flaps, rejects, foreignWritten, opCanceled, mppCanceled,
                   dropped>>

\* The connection comes back and the link starts: resolveFwdPkgs replays
\* every unacked add (link.go:1206-1246).
Reconnect ==
    /\ lndUp /\ ~linkUp /\ ~errSent /\ chan = "open"
    /\ linkUp' = TRUE
    /\ lnk' = [q \in Parts |->
                 IF Live(q) /\ Mutation = "SkipReplay" THEN "lost"
                 ELSE "pending"]
    /\ UNCHANGED <<n, htlc, mailbox, sub, timer, call, snap, missed, mset,
                   msetOn, row, rowHtlc, chan, lndUp, errSent, crashes,
                   lostAcks, flaps, rejects, foreignWritten, opCanceled,
                   mppCanceled, dropped>>

\* The connection drops once, between registry calls.
Flap ==
    /\ "Flap" \in Faults /\ flaps = 0 /\ linkUp /\ call = 0
    /\ flaps' = 1
    /\ LinkFail(FALSE)
    /\ UNCHANGED <<n, htlc, timer, snap, missed, mset, msetOn, row, rowHtlc,
                   chan, lndUp, crashes, lostAcks, rejects, foreignWritten,
                   opCanceled, mppCanceled, dropped>>

\* lnd crashes: memory sets, timers, subscriptions, the link and any call
\* in flight are lost; rows and the channel stay.
Crash ==
    /\ "Crash" \in Faults /\ crashes < MaxCrashes /\ lndUp
    /\ crashes' = crashes + 1
    /\ lndUp' = FALSE
    /\ linkUp' = FALSE
    /\ lnk' = [q \in Parts |-> "pending"]
    /\ mailbox' = [q \in Parts |-> "none"]
    /\ sub' = [q \in Parts |-> FALSE]
    /\ timer' = [q \in Parts |-> FALSE]
    /\ call' = 0
    /\ snap' = NoSnap
    /\ missed' = "none"
    /\ msetOn' = FALSE
    /\ mset' = NoSet
    /\ UNCHANGED <<n, htlc, row, rowHtlc, chan, errSent, lostAcks, flaps,
                   rejects, foreignWritten, opCanceled, mppCanceled, dropped>>

Restart ==
    /\ ~lndUp
    /\ lndUp' = TRUE
    /\ UNCHANGED <<n, htlc, lnk, mailbox, sub, timer, call, snap, missed, mset,
                   msetOn, row, rowHtlc, chan, linkUp, errSent, crashes,
                   lostAcks, flaps, rejects, foreignWritten, opCanceled,
                   mppCanceled, dropped>>

\* An HTLC reaches its expiry: the channel goes on chain.
Expiry ==
    /\ chan = "open"
    /\ \E q \in Parts : Live(q)
    /\ chan' = "closed_expiry"
    /\ htlc' = OnChain
    /\ linkUp' = FALSE
    /\ call' = 0
    /\ snap' = NoSnap
    /\ missed' = "none"
    /\ UNCHANGED <<n, lnk, mailbox, sub, timer, mset, msetOn, row, rowHtlc,
                   lndUp, errSent, crashes, lostAcks, flaps, rejects,
                   foreignWritten, opCanceled, mppCanceled, dropped>>

Next ==
    \/ \E p \in Parts :
          \/ Offer(p) \/ CallLookup(p) \/ CallDecide(p) \/ ApplyRes(p)
          \/ Timer(p)
    \/ OpCancel \/ ForeignRowWrite \/ PeerOnError \/ Reconnect \/ Flap \/ Crash
    \/ Restart

\* Weak fairness for the payer, the link, the registry, the clock, the
\* peer and restarts; none for foreign writers, the operator, faults and
\* expiry.
Fairness ==
    /\ \A p \in Parts :
          /\ WF_vars(Offer(p))
          /\ WF_vars(CallLookup(p))
          /\ WF_vars(CallDecide(p))
          /\ WF_vars(ApplyRes(p))
          /\ WF_vars(Timer(p))
    /\ WF_vars(PeerOnError)
    /\ WF_vars(Reconnect)
    /\ WF_vars(Restart)

Spec == Init /\ [][Next]_vars /\ Fairness

ExpirySpec == Init /\ [][Next \/ Expiry]_vars /\ Fairness /\ WF_vars(Expiry)

(***************************************************************************)
(* Properties. One TLC run per property (check.sh).                        *)
(***************************************************************************)

\* No channel is force closed because a registry error reached the peer.
ChannelNotClosedByReceiverError ==
    chan # "closed_err"

\* A preimage leaves the registry only after our settled row is durable.
NoPreimageWithoutRow ==
    (\E q \in Parts : htlc[q] = "settled" \/ mailbox[q] = "settle")
        => row = "settled"

\* A memory set is never dropped because a row of another invoice took
\* its hash.
OpenSetNeverDroppedByForeignRow ==
    ~dropped

\* Every offered HTLC is settled or failed with the peer, without expiry.
EveryHtlcResolvesOffChain ==
    \A q \in Parts :
        [](htlc[q] = "offered" => <>(htlc[q] \in {"settled", "failed"}))

\* Every offered HTLC is resolved, on chain included (for ExpirySpec).
EveryHtlcResolves ==
    \A q \in Parts :
        [](htlc[q] = "offered" => <>(htlc[q] # "offered"))

\* Without a foreign row, an operator cancel or an MPP timeout, the
\* payment settles.
PaymentEventuallySettlesIfNoForeignRow ==
    [](row # "foreign" /\ ~opCanceled /\ ~mppCanceled)
        => <>(\A q \in 1..n : htlc[q] = "settled")

\* The same with foreign writers allowed.
PaymentEventuallySettles ==
    [](~opCanceled /\ ~mppCanceled)
        => <>(\A q \in 1..n : htlc[q] = "settled")

=============================================================================
