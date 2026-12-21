// registry.p - One incarnation of the invoice registry, and its event loop.
//
// The Registry machine serializes its requests as the registry lock (i.Lock)
// does: NotifyExitHopHtlc, CancelInvoice and AddInvoice each hold it for
// their whole run. The EventLoop machine is invoiceEventLoop: it runs the
// MPP hold timer's cancelSingleHtlc without the registry lock, so its World
// steps interleave with a locked request between that request's steps.

machine Registry {
    var cfg: tCfg;
    var world: machine;
    var loop: machine;
    var epoch: int;

    start state Init {
        entry (p: (cfg: tCfg, world: machine, loop: machine, epoch: int)) {
            cfg = p.cfg;
            world = p.world;
            loop = p.loop;
            epoch = p.epoch;
            goto Serve;
        }
    }

    state Serve {
        on eHtlcAdd do (r: (link: machine, linkEpoch: int, h: int,
            isAmp: bool)) {

            // notifyExitHopHtlcLocked watches the key of the HTLC from
            // before its lookup until it returns (FixMissedResolution).
            if (FixMissedResolution(cfg)) {
                Watch(r.h, W_Watch);
            }
            if (r.isAmp) {
                HandleAmp(r);
            } else {
                HandleB12(r);
            }
            if (FixMissedResolution(cfg)) {
                Watch(r.h, W_Unwatch);
            }
        }

        on eOpCancel do (r: (op: machine, hash: int)) {
            HandleCancel(r);
        }

        on eOpAddHold do (r: (op: machine, hash: int)) {
            var w: tWResp;

            w = Call(Req(W_AddHold, r.hash, REF_Hash, false,
                NoCb(), 0, R_None, FR_None));
            send r.op, eOpReply, (isErr = w.err != E_None, err = w.err);
        }
    }

    fun NoCb(): tCb {
        return (op = CB_AddHtlc, h = 0, total = 0, isAmp = false);
    }

    fun Req(op: tWOp, hash: int, ref: tRef, rebuilt: bool, cb: tCb, h: int,
        res: tRes, reason: tReason): tWReq {

        return (epoch = epoch, from = this, op = op, hash = hash, ref = ref,
            rebuilt = rebuilt, cb = cb, h = h, link = this, linkEpoch = 0,
            res = res, reason = reason, replayed = false);
    }

    fun Call(req: tWReq): tWResp {
        var out: tWResp;

        send world, eWReq, req;
        receive {
            case eWResp: (w: tWResp) {
                out = w;
            }
        }

        return out;
    }

    fun Notify(h: int, res: tRes, reason: tReason) {
        Call(Req(W_Notify, H0(), REF_B12, false, NoCb(), h, res, reason));
    }

    // NotifyFailed notifies the HTLCs that an update of a memory set failed.
    fun NotifyFailed(u: tWResp) {
        var k: int;

        foreach (k in u.failed) {
            Notify(k, R_Fail, u.failReason);
        }
    }

    fun Watch(h: int, op: tWOp) {
        Call(Req(op, H0(), REF_B12, false, NoCb(), h, R_None, FR_None));
    }

    // Subscribe returns the resolution that hodlSubscribe returns in place
    // of a subscription (res R_None if it subscribed). replayed tells that
    // the HTLC was in the invoice when the call read it.
    fun Subscribe(link: machine, linkEpoch: int, h: int,
        replayed: bool): tCbOut {

        var req: tWReq;

        req = Req(W_Subscribe, H0(), REF_B12, false, NoCb(), h, R_None,
            FR_None);
        req.link = link;
        req.linkEpoch = linkEpoch;
        req.replayed = replayed;

        return Call(req).cbo;
    }

    // Reply returns NotifyExitHopHtlc's direct result to the link.
    fun Reply(r: (link: machine, linkEpoch: int, h: int, isAmp: bool),
        res: tRes, reason: tReason) {

        if (res == R_Settle || res == R_Fail) {
            announce mEmitted, (h = r.h, res = res, reason = reason);
        }
        send r.link, eHtlcReply, (h = r.h, linkEpoch = r.linkEpoch,
            res = res, reason = reason, isErr = false);
    }

    // LinkError returns an error to the link (link.go fails the link and the
    // HTLC replays on reconnect).
    fun LinkError(r: (link: machine, linkEpoch: int, h: int, isAmp: bool),
        fault: bool, err: tErr) {

        announce mLinkErr, (h = r.h, fault = fault, err = err);
        send r.link, eHtlcReply, (h = r.h, linkEpoch = r.linkEpoch,
            res = R_None, reason = FR_None, isErr = true);
    }

    // Finish is the tail of notifyExitHopHtlcLocked and NotifyExitHopHtlc:
    // settle every PendingSettle/Settled HTLC of the invoice, or subscribe
    // the link and start the MPP timer of an accepted HTLC of an open
    // invoice. For a replay of an HTLC the invoice held, a resolution of
    // the HTLC that came between the lookup and the subscription goes to
    // the link instead, without a timer.
    fun Finish(r: (link: machine, linkEpoch: int, h: int, isAmp: bool),
        res: tRes, reason: tReason, inv: tInv, ref: tRef, hash: int,
        replayed: bool) {

        var k: int;
        var missed: tCbOut;

        if (res == R_Settle) {
            foreach (k in keys(inv.htlcs)) {
                if (inv.htlcs[k] == H_PendingSettle ||
                    inv.htlcs[k] == H_Settled) {

                    Notify(k, R_Settle, FR_None);
                }
            }
            Reply(r, R_Settle, FR_None);
            return;
        }
        if (res == R_Fail) {
            Reply(r, R_Fail, reason);
            return;
        }

        missed = Subscribe(r.link, r.linkEpoch, r.h, replayed);
        if (missed.res != R_None) {
            Reply(r, missed.res, missed.reason);
            return;
        }
        if (inv.st == S_Open) {
            send loop, eStartTimer, (h = r.h, ref = ref, hash = hash);
        }
        Reply(r, R_Accept, FR_None);
    }

    // HandleB12 is NotifyExitHopHtlc -> notifyExitHopHtlcLocked for an HTLC
    // with an invoice envelope and a path id.
    fun HandleB12(r: (link: machine, linkEpoch: int, h: int, isAmp: bool)) {
        var lk: tWResp;
        var u: tWResp;
        var w: tWResp;
        var existing: tInv;
        var rebuilt: bool;
        var inMemory: bool;
        var held: bool;
        var rr: tCbOut;
        var cb: tCb;

        cb = (op = CB_AddHtlc, h = r.h, total = cfg.parts, isAmp = false);

        // lookupInvoice.
        lk = Call(Req(W_Lookup, H0(), REF_B12, false, NoCb(), r.h, R_None,
            FR_None));
        inMemory = lk.lk == L_Memory;
        held = inMemory && r.h in lk.inv.htlcs;

        if (inMemory && held) {
            existing = lk.inv;
        } else if (inMemory || lk.lk == L_None) {
            rebuilt = true;
            existing = FreshInv(K_Bolt12);
            if (inMemory) {
                existing = lk.inv;
            }
        } else if (lk.lk == L_Foreign && cfg.version == V0) {
            // isInvoiceNotFound(ErrInvRefEquivocation) was true.
            rebuilt = true;
            existing = FreshInv(K_Bolt12);
        } else if (lk.lk == L_Foreign) {
            if (cfg.mutation == M_LookupErrToLink) {
                LinkError(r, false, E_Equivocation);
                return;
            }
            w = Call(Req(W_DropForeign, H0(), REF_B12, false, NoCb(), r.h,
                R_None, FR_None));
            NotifyFailed(w);
            Reply(r, R_Fail, FR_Foreign);
            return;
        } else {
            existing = lk.inv;
        }

        // resolveReplayedHtlc before the interceptor.
        if (r.h in existing.htlcs) {
            rr = ReplayRes(existing, r.h);
            Finish(r, rr.res, rr.reason, existing, REF_B12, H0(),
                rr.replayed);
            return;
        }

        // updateInvoice -> askBolt12Set: the set actor of the hash.
        u = Call(Req(W_UpdateSet, H0(), REF_B12, rebuilt, cb, r.h, R_None,
            FR_None));
        NotifyFailed(u);
        if (u.err != E_None) {
            Fail(r, u);
            return;
        }

        // A set next to its own row went: the update runs on the row.
        if (!u.found) {
            u = Call(Req(W_UpdateRow, H0(), REF_B12, false, cb, r.h, R_None,
                FR_None));
            if (u.err != E_None) {
                Fail(r, u);
                return;
            }
        }

        Finish(r, u.cbo.res, u.cbo.reason, u.cbo.inv, REF_B12, H0(),
            u.cbo.replayed);
    }

    // Fail maps an update error: isInvoiceUpdateNotFoundErr fails the HTLC,
    // anything else goes to the link as an error.
    fun Fail(r: (link: machine, linkEpoch: int, h: int, isAmp: bool),
        u: tWResp) {

        if (IsUpdateNotFound(u.err)) {
            Reply(r, R_Fail, FR_Foreign);
            return;
        }
        LinkError(r, u.fault, u.err);
    }

    fun HandleAmp(r: (link: machine, linkEpoch: int, h: int, isAmp: bool)) {
        var w: tWResp;

        w = Call(Req(W_AmpArrive, H0(), REF_Amp, false, NoCb(), r.h,
            R_None, FR_None));
        // The MPP timer of the AMP HTLC names its invoice by payment
        // address, so it reaches the row wherever it is stored.
        Finish(r, w.cbo.res, w.cbo.reason, w.inv, REF_Amp, AmpRow(cfg),
            w.cbo.replayed);
    }

    // HandleCancel is CancelInvoice -> cancelInvoiceImpl(cancelAccepted).
    fun HandleCancel(r: (op: machine, hash: int)) {
        var u: tWResp;
        var cb: tCb;
        var k: int;

        cb = (op = CB_CancelInvoice, h = 0, total = 0, isAmp = false);
        u = Call(Req(W_UpdateSet, r.hash, REF_Hash, false, cb, 0, R_None,
            FR_None));
        NotifyFailed(u);
        if (u.err == E_None && !u.found) {
            u = Call(Req(W_UpdateRow, r.hash, REF_Hash, false, cb, 0, R_None,
                FR_None));
        }
        if (u.err == E_AlreadyCanceled) {
            send r.op, eOpReply, (isErr = false, err = E_None);
            return;
        }
        if (u.err != E_None) {
            send r.op, eOpReply, (isErr = true, err = u.err);
            return;
        }

        foreach (k in keys(u.cbo.inv.htlcs)) {
            if (u.cbo.inv.htlcs[k] == H_Canceled) {
                Notify(k, R_Fail, FR_Canceled);
            }
        }
        send r.op, eOpReply, (isErr = false, err = E_None);
    }
}

// EventLoop is invoiceEventLoop's auto-release heap: each started timer fires
// once, after a nondeterministic number of delays, and runs cancelSingleHtlc
// without the registry lock. With FixTimerRetry a timer whose
// cancelSingleHtlc returns an error is put back and fires again.
machine EventLoop {
    var cfg: tCfg;
    var world: machine;
    var epoch: int;

    start state Serve {
        entry (p: (cfg: tCfg, world: machine, epoch: int)) {
            cfg = p.cfg;
            world = p.world;
            epoch = p.epoch;
        }

        on eStartTimer do (t: (h: int, ref: tRef, hash: int)) {
            // The table export runs without timers, as the Go replay's
            // test clock does not advance.
            if (!cfg.timers) {
                return;
            }
            send this, eTimerFire, (h = t.h, ref = t.ref, hash = t.hash,
                delays = choose(3));
        }

        on eTimerNow do (t: (op: machine, h: int)) {
            var isErr: bool;

            isErr = CancelSingle(t.h, REF_B12, H0());
            send t.op, eOpReply, (isErr = isErr, err = E_None);
        }

        on eTimerFire do (t: (h: int, ref: tRef, hash: int, delays: int)) {
            if (t.delays > 0) {
                send this, eTimerFire, (h = t.h, ref = t.ref,
                    hash = t.hash, delays = t.delays - 1);
                return;
            }
            if (CancelSingle(t.h, t.ref, t.hash) && FixTimerRetry(cfg)) {
                send this, eTimerFire, (h = t.h, ref = t.ref,
                    hash = t.hash, delays = choose(3));
            }
        }
    }

    fun Req(op: tWOp, hash: int, ref: tRef, cb: tCb, h: int, res: tRes,
        reason: tReason): tWReq {

        return (epoch = epoch, from = this, op = op, hash = hash, ref = ref,
            rebuilt = false, cb = cb, h = h, link = this, linkEpoch = 0,
            res = res, reason = reason, replayed = false);
    }

    fun Call(req: tWReq): tWResp {
        var out: tWResp;

        send world, eWReq, req;
        receive {
            case eWResp: (w: tWResp) {
                out = w;
            }
        }

        return out;
    }

    fun Notify(h: int, res: tRes, reason: tReason) {
        Call(Req(W_Notify, H0(), REF_B12,
            (op = CB_AddHtlc, h = 0, total = 0, isAmp = false), h, res,
            reason));
    }

    // CancelSingle is cancelSingleHtlc(ref, key, ResultMppTimeout).
    // It returns whether cancelSingleHtlc returns an error: one that
    // isInvoiceNotFound does not swallow.
    fun CancelSingle(h: int, ref: tRef, hash: int): bool {
        var u: tWResp;
        var cb: tCb;
        var k: int;

        cb = (op = CB_CancelHtlc, h = h, total = 0, isAmp = ref == REF_Amp);
        u.found = false;
        if (ref != REF_Amp) {
            u = Call(Req(W_UpdateSet, hash, ref, cb, h, R_None, FR_None));
            foreach (k in u.failed) {
                Notify(k, R_Fail, u.failReason);
            }
            if (u.err != E_None) {
                return CancelErr(u.err);
            }
        }
        if (!u.found) {
            u = Call(Req(W_UpdateRow, hash, ref, cb, h, R_None, FR_None));
            if (u.err != E_None) {
                return CancelErr(u.err);
            }
        }
        if (!u.cbo.updated) {
            return false;
        }
        if (cfg.mutation == M_TimerNoNotify) {
            return false;
        }
        if (h in u.cbo.inv.htlcs && u.cbo.inv.htlcs[h] == H_Canceled) {
            Notify(h, R_Fail, FR_Timeout);
        }

        return false;
    }

    fun CancelErr(err: tErr): bool {
        return err != E_NotFound && err != E_Equivocation;
    }
}
