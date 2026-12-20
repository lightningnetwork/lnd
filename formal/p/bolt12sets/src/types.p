// types.p - Types, events and pure functions of the BOLT 12 memory set model.
//
// The model covers the receive path of lnd's invoice registry for BOLT 12
// HTLC sets: in-memory MPP sets keyed by payment hash (invoices/bolt12_sets.go)
// next to durable invoice rows that are unique on the payment hash
// (invoices/sql_store.go). See ../README.md for the step-to-code table.

// tVersion selects the registry code under test.
//   V0: before 38c3899. A row of another invoice under the hash counts as
//       "no row", so the HTLC rebuilds the invoice; a duplicate on the write
//       of a complete set is an error to the link.
//   V1: 38c3899 without its hasSpontaneousAMPCollision change. A row of
//       another invoice fails the HTLC and drops the set.
//   V2: 38c3899. V1 plus: a spontaneous AMP HTLC under the hash of an open
//       memory set fails.
//   V3: 2fe5dbe, the head of #11848. V2 plus the gates FixCancelAckNotify
//       (c56ab4f) and FixAddRefusesSet (1882a8c) below.
//   V4: #11857 before #11870. V3 plus FixAmpRowKey below.
//   V5: #11857 on #11870 (Current). V4 plus the gates
//       FixTimerRetry and FixMissedResolution below.
enum tVersion { V0, V1, V2, V3, V4, V5 }

// tMutation breaks one rule each, so that each monitor has a cell that must
// fire it.
//   M_None: production.
//   M_LookupErrToLink: a row of another invoice under the hash is returned to
//       the link as an error (LINKERR canary).
//   M_SettleOnWriteError: a failed write of a complete set still releases the
//       preimage (PREIMAGE canary).
//   M_TimerFailsSettled: the MPP timer cancels its HTLC whatever the state
//       of the invoice and the HTLC (DOUBLE canary).
//   M_TimerNoNotify: the MPP timer cancels its HTLC without telling the link
//       (liveness canary).
//   M_NoCancelNotify: FixCancelAckNotify off from V3 on (liveness canary
//       of the gate).
//   M_AddIgnoresSet: FixAddRefusesSet off from V3 on (SETEND canary of
//       the gate).
//   M_TimerNoRetry: FixTimerRetry off in V5 (liveness canary of the gate).
//   M_NoMissedResolution: FixMissedResolution off in V5 (liveness canary
//       of the gate).
enum tMutation {
    M_None,
    M_LookupErrToLink,
    M_SettleOnWriteError,
    M_TimerFailsSettled,
    M_TimerNoNotify,
    M_NoCancelNotify,
    M_AddIgnoresSet,
    M_TimerNoRetry,
    M_NoMissedResolution
}

// tKind is the kind of an invoice row or memory set.
enum tKind { K_Bolt12, K_Amp, K_Hold }

// tState mirrors ContractState.
enum tState { S_Open, S_Accepted, S_PendingSettle, S_Settled, S_Canceled }

// tHState mirrors HtlcState.
enum tHState { H_Accepted, H_Canceled, H_PendingSettle, H_Settled }

// tInv is an invoice row or a memory set: kind, contract state and the HTLC
// set (HTLC id -> state).
type tInv = (kind: tKind, st: tState, htlcs: map[int, tHState]);

// tRes is the resolution kind given to a link.
enum tRes { R_None, R_Settle, R_Fail, R_Accept }

// tReason is the FailResolutionResult of a fail.
//   FR_Foreign: ResultInvoiceNotFound (no row, another invoice's row, or a
//       spontaneous collision).
//   FR_Timeout: ResultMppTimeout.  FR_Canceled: ResultCanceled.
//   FR_NotOpen: ResultInvoiceNotOpen.  FR_Replay: ResultReplayToCanceled.
//   FR_Other: type mismatch and other callback fails.
enum tReason {
    FR_None,
    FR_Foreign,
    FR_Timeout,
    FR_Canceled,
    FR_NotOpen,
    FR_Replay,
    FR_Other
}

// tErr is an error returned by a store call or by the set actor.
enum tErr {
    E_None,
    E_NotFound,
    E_Equivocation,
    E_Duplicate,
    E_Write,
    E_AlreadyCanceled,
    E_AlreadySettled,
    E_HtlcNotFound
}

// tRef is the invoice reference of a store call.
//   REF_B12: InvoiceRefByHashAndAddr(hash, pathID) (invoiceUpdateCtx.invoiceRef).
//   REF_Hash: InvoiceRefByHash (CancelInvoice).
//   REF_Amp: by payment address / set id (AMP HTLCs and their timers).
enum tRef { REF_B12, REF_Hash, REF_Amp }

// tLook is the outcome of lookupInvoice.
enum tLook { L_Own, L_Foreign, L_Memory, L_None }

// tCbOp is the update callback: evaluateHtlcUpdate (add), the cancelSingleHtlc
// callback, and the cancelInvoiceImpl callback.
enum tCbOp { CB_AddHtlc, CB_CancelHtlc, CB_CancelInvoice }

type tCb = (op: tCbOp, h: int, total: int, isAmp: bool);

// tCbOut is the result of running a callback through UpdateInvoice.
type tCbOut = (
    inv: tInv,
    err: tErr,
    res: tRes,
    reason: tReason,
    replayed: bool,
    updated: bool
);

// tFault is a store fault on one write.
enum tFault { F_None, F_Fail, F_LostAck }

// tWOp is one atomic World step. Each is a critical section of production:
// a single store transaction, or a section under bolt12SetsMtx or
// hodlSubscriptionsMux.
enum tWOp {
    W_Lookup,
    W_UpdateSet,
    W_UpdateRow,
    W_DropForeign,
    W_Notify,
    W_Subscribe,
    W_AmpArrive,
    W_AddHold,
    W_Watch,
    W_Unwatch
}

type tWReq = (
    epoch: int,
    from: machine,
    op: tWOp,
    hash: int,
    ref: tRef,
    rebuilt: bool,
    cb: tCb,
    h: int,
    link: machine,
    linkEpoch: int,
    res: tRes,
    reason: tReason,
    replayed: bool
);

type tWResp = (
    lk: tLook,
    inv: tInv,
    found: bool,
    err: tErr,
    fault: bool,
    failed: seq[int],
    failReason: tReason,
    cbo: tCbOut
);

// tCfg is one matrix cell.
type tCfg = (
    version: tVersion,
    mutation: tMutation,
    parts: int,
    sameLink: bool,
    foreignAmp: int,
    holdAdd: int,
    cancels: int,
    crashBudget: int,
    flapBudget: int,
    writeFailBudget: int,
    lostAckBudget: int,
    permanentWriteFail: bool,
    faultRowUpdate: bool,
    linkRetries: int,
    timers: bool,
    timerFaultBudget: int
);

// The payment hash of the BOLT 12 invoice. Every other writer uses it too.
fun H0(): int { return 1; }

// AmpRowKey is the row key of the spontaneous AMP invoice from V4 on:
// AMPRowKey of its payment address, which is never a payment hash.
fun AmpRowKey(): int { return 2; }

// HTLC ids: BOLT 12 parts are 1..parts; the spontaneous AMP HTLC is AmpId().
fun AmpId(): int { return 100; }

// FixCancelAckNotify (c56ab4f): the own row of a set that is canceled fails
// the held HTLCs of the set with ResultCanceled.
fun FixCancelAckNotify(cfg: tCfg): bool {
    return (cfg.version == V3 || cfg.version == V4 || cfg.version == V5) &&
        cfg.mutation != M_NoCancelNotify;
}

// FixAddRefusesSet (1882a8c): registry AddInvoice refuses a hash that an
// open memory set holds.
fun FixAddRefusesSet(cfg: tCfg): bool {
    return (cfg.version == V3 || cfg.version == V4 || cfg.version == V5) &&
        cfg.mutation != M_AddIgnoresSet;
}

// FixAmpSet (38c3899): hasSpontaneousAMPCollision also sees memory sets.
fun FixAmpSet(cfg: tCfg): bool {
    return cfg.version == V2 || cfg.version == V3 || cfg.version == V4 ||
        cfg.version == V5;
}

// FixAmpRowKey (#11857): the invoice of a spontaneous AMP HTLC is stored
// under AMPRowKey of its payment address, not under the HTLC's hash. The
// check of the HTLC's hash against rows and open sets stays.
fun FixAmpRowKey(cfg: tCfg): bool {
    return cfg.version == V4 || cfg.version == V5;
}

// FixTimerRetry (#11870): an MPP timer whose
// cancelSingleHtlc returns a store error runs again after a delay, instead
// of being dropped with its HTLC still held.
fun FixTimerRetry(cfg: tCfg): bool {
    return cfg.version == V5 && cfg.mutation != M_TimerNoRetry;
}

// FixMissedResolution (#11870): NotifyExitHopHtlc watches
// the circuit key of its HTLC from before the lookup. A resolution that
// finds no subscriber for a watched key is kept, and hodlSubscribe returns
// it instead of subscribing, so the call hands it to the link.
fun FixMissedResolution(cfg: tCfg): bool {
    return cfg.version == V5 && cfg.mutation != M_NoMissedResolution;
}

// AmpRow is the key under which the registry stores the invoice of a
// spontaneous AMP HTLC.
fun AmpRow(cfg: tCfg): int {
    if (FixAmpRowKey(cfg)) {
        return AmpRowKey();
    }

    return H0();
}

// ---------------------------------------------------------------------------
// Machine messages.
// ---------------------------------------------------------------------------

event eWReq: tWReq;
event eWResp: tWResp;
event eCrash;

// eSnap asks the World for the row under the payment hash and the row under
// AmpRowKey (table export only).
event eSnap: machine;
event eSnapResp: (has: bool, row: tInv, ampHas: bool, ampRow: tInv);

// eForceLostAck makes the next write of a memory set commit and fail, as
// the Go replay's store does for one call (table export only).
event eForceLostAck: bool;

// eTimerNow runs the MPP timer of an HTLC at once and answers with
// eOpReply (table export only).
event eTimerNow: (op: machine, h: int);

// eUnsubAll is HodlUnsubscribeAll of a link that stops.
event eUnsubAll: machine;

event eHtlcAdd: (link: machine, linkEpoch: int, h: int, isAmp: bool);
event eHtlcReply: (
    h: int, linkEpoch: int, res: tRes, reason: tReason, isErr: bool
);
event eResolution: (h: int, linkEpoch: int, res: tRes, reason: tReason);
event eRestart: (reg: machine, loop: machine);
event eFlap;
event eLinkTick: int;

event eOpCancel: (op: machine, hash: int);
event eOpAddHold: (op: machine, hash: int);
event eOpReply: (isErr: bool, err: tErr);
event eOpTick: int;
event eEnvTick;

event eStartTimer: (h: int, ref: tRef, hash: int);
event eTimerFire: (h: int, ref: tRef, hash: int, delays: int);

// ---------------------------------------------------------------------------
// Monitor events (announced only).
// ---------------------------------------------------------------------------

// mHtlcSent / mHtlcFinal: a link carries the HTLC / learned its final outcome.
event mHtlcSent: int;
event mHtlcFinal: int;

// mEmitted: the registry gave out a final outcome for an HTLC, to a link
// (direct return) or to the hodl subscribers (whether or not one listens,
// save a fail of an acceptance that is gone: see World.Gone).
event mEmitted: (h: int, res: tRes, reason: tReason);

// mLinkActed: a running link acted on a final outcome of its HTLC.
event mLinkActed: (h: int, res: tRes);

// mLinkErr: NotifyExitHopHtlc returned an error to a link. fault is true when
// a store fault was injected in the same call.
event mLinkErr: (h: int, fault: bool, err: tErr);

// mDurable: the BOLT 12 HTLC ids that a durable BOLT 12 row holds as
// PendingSettle or Settled, after each row write.
event mDurable: set[int];

// mSetEnded: a memory set went because a row of another invoice holds its
// hash.
event mSetEnded: int;

// ---------------------------------------------------------------------------
// Pure functions: the update logic (invoices/update.go, update_invoice.go).
// ---------------------------------------------------------------------------

fun FreshInv(kind: tKind): tInv {
    var inv: tInv;

    inv.kind = kind;
    inv.st = S_Open;
    inv.htlcs = default(map[int, tHState]);

    return inv;
}

fun AcceptedCount(inv: tInv): int {
    var n: int;
    var k: int;

    foreach (k in keys(inv.htlcs)) {
        if (inv.htlcs[k] == H_Accepted) {
            n = n + 1;
        }
    }

    return n;
}

// HeldHtlcs is the accepted HTLCs of a memory set (failHeld in
// invoices/bolt12fsm).
fun HeldHtlcs(inv: tInv): seq[int] {
    var out: seq[int];
    var k: int;

    foreach (k in keys(inv.htlcs)) {
        if (inv.htlcs[k] == H_Accepted) {
            out += (sizeof(out), k);
        }
    }

    return out;
}

fun PreimageReleased(s: tState): bool {
    return s == S_PendingSettle || s == S_Settled;
}

fun MkOut(inv: tInv): tCbOut {
    var out: tCbOut;

    out.inv = inv;
    out.err = E_None;
    out.res = R_None;
    out.reason = FR_None;

    return out;
}

// ReplayRes is resolveReplayedHtlc.
fun ReplayRes(inv: tInv, h: int): tCbOut {
    var out: tCbOut;

    out = MkOut(inv);
    out.replayed = true;
    if (inv.htlcs[h] == H_Canceled) {
        out.res = R_Fail;
        out.reason = FR_Replay;
    } else if (inv.htlcs[h] == H_Accepted) {
        out.res = R_Accept;
    } else {
        out.res = R_Settle;
    }

    return out;
}

// CbAddHtlc is evaluateHtlcUpdate -> updateMpp, applied through
// UpdateInvoice: the replay recheck, the open check, and the set completion
// that moves every accepted HTLC to PendingSettle.
fun CbAddHtlc(inv: tInv, cb: tCb): tCbOut {
    var out: tCbOut;
    var k: int;

    if (cb.h in inv.htlcs) {
        return ReplayRes(inv, cb.h);
    }

    out = MkOut(inv);
    if ((inv.kind == K_Amp) != cb.isAmp) {
        out.res = R_Fail;
        out.reason = FR_Other;
        return out;
    }
    if (inv.st != S_Open) {
        out.res = R_Fail;
        out.reason = FR_NotOpen;
        return out;
    }

    out.inv.htlcs[cb.h] = H_Accepted;
    out.updated = true;
    if (AcceptedCount(out.inv) < cb.total) {
        out.res = R_Accept;
        return out;
    }

    out.inv.st = S_PendingSettle;
    foreach (k in keys(out.inv.htlcs)) {
        if (out.inv.htlcs[k] == H_Accepted) {
            out.inv.htlcs[k] = H_PendingSettle;
        }
    }
    out.res = R_Settle;

    return out;
}

// CbCancelHtlc is the callback of cancelSingleHtlc.
fun CbCancelHtlc(inv: tInv, cb: tCb): tCbOut {
    var out: tCbOut;

    out = MkOut(inv);
    if (inv.st != S_Open) {
        return out;
    }
    if (!(cb.h in inv.htlcs)) {
        if (inv.kind == K_Bolt12) {
            return out;
        }
        out.err = E_HtlcNotFound;
        return out;
    }
    if (inv.htlcs[cb.h] != H_Accepted) {
        return out;
    }

    out.inv.htlcs[cb.h] = H_Canceled;
    out.updated = true;

    return out;
}

// CbCancelInvoice is the callback of cancelInvoiceImpl with cancelAccepted,
// through cancelInvoice/getUpdatedInvoiceState.
fun CbCancelInvoice(inv: tInv): tCbOut {
    var out: tCbOut;
    var k: int;

    out = MkOut(inv);
    if (inv.st == S_Canceled) {
        out.err = E_AlreadyCanceled;
        return out;
    }
    if (PreimageReleased(inv.st)) {
        out.err = E_AlreadySettled;
        return out;
    }

    out.inv.st = S_Canceled;
    foreach (k in keys(out.inv.htlcs)) {
        if (out.inv.htlcs[k] == H_Accepted) {
            out.inv.htlcs[k] = H_Canceled;
        }
    }
    out.updated = true;

    return out;
}

fun ApplyCb(inv: tInv, cb: tCb): tCbOut {
    if (cb.op == CB_AddHtlc) {
        return CbAddHtlc(inv, cb);
    }
    if (cb.op == CB_CancelHtlc) {
        return CbCancelHtlc(inv, cb);
    }

    return CbCancelInvoice(inv);
}

// IsUpdateNotFound is isInvoiceUpdateNotFoundErr / isInvoiceNotFound.
fun IsUpdateNotFound(err: tErr): bool {
    return err == E_NotFound || err == E_Equivocation;
}
