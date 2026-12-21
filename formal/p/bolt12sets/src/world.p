// world.p - The World machine: every shared fact of the model.
//
// Durable: the invoice rows table (hash -> row, unique on the hash, as the
// invoices table's payment hash index). Volatile, cleared by a crash: the
// BOLT 12 memory sets (the state of the set actor of each hash, #11855) and
// the hodl subscriptions (hodlSubscriptions) with the watched keys and the
// resolutions kept for them (hodlWatches). Each request is one atomic
// step: one store transaction, or one message served by the set actor of the
// hash (which spans the row lookup and the AddInvoice write, as the
// AwaitingRow and AwaitingWrite states of invoices/bolt12fsm) or one critical
// section under hodlSubscriptionsMux. A crash bumps the epoch; a request of an older
// epoch is dropped without a reply (it committed before the crash, or never).

machine World {
    var cfg: tCfg;
    var epoch: int;
    var rows: map[int, tInv];
    var sets: map[int, tInv];
    var subs: map[int, (link: machine, linkEpoch: int)];
    var watched: set[int];
    var missed: map[int, (res: tRes, reason: tReason)];
    var writeFails: int;
    var timerFaults: int;
    var lostAcks: int;
    var forceLostAck: bool;

    start state Serve {
        entry (c: tCfg) {
            cfg = c;
            epoch = 1;
            writeFails = c.writeFailBudget;
            lostAcks = c.lostAckBudget;
            timerFaults = c.timerFaultBudget;
        }

        on eCrash do {
            epoch = epoch + 1;
            sets = default(map[int, tInv]);
            subs = default(map[int, (link: machine, linkEpoch: int)]);
            watched = default(set[int]);
            missed = default(map[int, (res: tRes, reason: tReason)]);
        }

        on eUnsubAll do (link: machine) {
            var k: int;
            var drop: seq[int];

            foreach (k in keys(subs)) {
                if (subs[k].link == link) {
                    drop += (sizeof(drop), k);
                }
            }
            foreach (k in drop) {
                subs -= (k);
            }
        }

        on eForceLostAck do (b: bool) {
            forceLostAck = b;
        }

        on eSnap do (from: machine) {
            var has: bool;
            var row: tInv;
            var ampHas: bool;
            var ampRow: tInv;

            row = FreshInv(K_Bolt12);
            if (H0() in rows) {
                has = true;
                row = rows[H0()];
            }
            ampRow = FreshInv(K_Amp);
            if (AmpRowKey() in rows) {
                ampHas = true;
                ampRow = rows[AmpRowKey()];
            }
            send from, eSnapResp, (has = has, row = row, ampHas = ampHas,
                ampRow = ampRow);
        }

        on eWReq do (r: tWReq) {
            if (r.epoch != epoch) {
                return;
            }
            send r.from, eWResp, Handle(r);
        }
    }

    fun Handle(r: tWReq): tWResp {
        if (r.op == W_Lookup) {
            return Lookup(r);
        }
        if (r.op == W_UpdateSet) {
            return UpdateSet(r);
        }
        if (r.op == W_UpdateRow) {
            return UpdateRow(r);
        }
        if (r.op == W_DropForeign) {
            return DropForeign(r);
        }
        if (r.op == W_Notify) {
            return Notify(r);
        }
        if (r.op == W_Subscribe) {
            return Subscribe(r);
        }
        if (r.op == W_Watch || r.op == W_Unwatch) {
            return Watch(r.h, r.op == W_Watch);
        }
        if (r.op == W_AmpArrive) {
            return AmpArrive(r);
        }

        return AddHold(r);
    }

    fun Resp(): tWResp {
        var w: tWResp;

        w.lk = L_None;
        w.err = E_None;
        w.failReason = FR_Foreign;
        w.cbo = MkOut(FreshInv(K_Bolt12));

        return w;
    }

    // WriteRow is the one place that changes a durable row. It announces
    // the PendingSettle/Settled HTLCs of BOLT 12 rows for PREIMAGE.
    fun WriteRow(hash: int, inv: tInv) {
        var done: set[int];
        var k: int;
        var hh: int;

        rows[hash] = inv;
        foreach (hh in keys(rows)) {
            if (rows[hh].kind != K_Bolt12) {
                continue;
            }
            foreach (k in keys(rows[hh].htlcs)) {
                if (rows[hh].htlcs[k] == H_PendingSettle ||
                    rows[hh].htlcs[k] == H_Settled) {

                    done += (k);
                }
            }
        }
        announce mDurable, done;
    }

    // TimerFault draws a store error for a request of the MPP timer
    // (cancelSingleHtlc): the store fails it before any change.
    fun TimerFault(r: tWReq): bool {
        if (r.cb.op != CB_CancelHtlc || timerFaults == 0) {
            return false;
        }
        if ($) {
            timerFaults = timerFaults - 1;
            return true;
        }

        return false;
    }

    // WriteFault draws the store fault of one write.
    fun WriteFault(): tFault {
        if (forceLostAck) {
            forceLostAck = false;
            return F_LostAck;
        }
        if (cfg.permanentWriteFail) {
            return F_Fail;
        }
        if (writeFails > 0 && $) {
            writeFails = writeFails - 1;
            return F_Fail;
        }
        if (lostAcks > 0 && $) {
            lostAcks = lostAcks - 1;
            return F_LostAck;
        }

        return F_None;
    }

    // Lookup is lookupInvoice (bolt12_sets.go) for the BOLT 12 reference
    // InvoiceRefByHashAndAddr: getInvoiceByRef returns the row, or
    // ErrInvRefEquivocation for a row with another payment address, or
    // ErrInvoiceNotFound; without a row the memory set answers. V0 also
    // falls back to the memory set on ErrInvRefEquivocation
    // (isInvoiceNotFound before 38c3899).
    fun Lookup(r: tWReq): tWResp {
        var w: tWResp;
        var noRow: bool;

        w = Resp();
        if (r.hash in rows) {
            if (rows[r.hash].kind == K_Bolt12) {
                w.lk = L_Own;
                w.inv = rows[r.hash];
                return w;
            }
            w.lk = L_Foreign;
            noRow = cfg.version == V0;
        } else {
            w.lk = L_None;
            noRow = true;
        }

        if (noRow && r.hash in sets) {
            w.lk = L_Memory;
            w.inv = sets[r.hash];
        }

        return w;
    }

    // UpdateSet is one HTLC served by the set actor (bolt12Set.serve), from
    // HtlcArrived to the write of the set.
    fun UpdateSet(r: tWReq): tWResp {
        var w: tWResp;
        var ent: tInv;
        var cbo: tCbOut;
        var f: tFault;

        w = Resp();
        if (TimerFault(r)) {
            w.err = E_Write;
            w.fault = true;
            return w;
        }
        if (!(r.hash in sets)) {
            if (!r.rebuilt) {
                return w;
            }
            ent = FreshInv(K_Bolt12);
        } else {
            ent = sets[r.hash];
            if (r.hash in rows) {
                // V0: any row deletes the set and the update runs on
                // the row. V1+: only the own BOLT 12 row does. V3: a
                // canceled own row fails the held HTLCs.
                if (cfg.version == V0 ||
                    rows[r.hash].kind == K_Bolt12) {

                    if (rows[r.hash].kind != K_Bolt12) {
                        announce mSetEnded, r.hash;
                    }
                    sets -= (r.hash);
                    if (FixCancelAckNotify(cfg) &&
                        rows[r.hash].st == S_Canceled) {

                        w.failed = HeldHtlcs(ent);
                        w.failReason = FR_Canceled;
                    }
                    return w;
                }

                announce mSetEnded, r.hash;
                sets -= (r.hash);
                w.found = true;
                w.failed = HeldHtlcs(ent);
                w.err = E_Equivocation;
                return w;
            }
        }

        w.found = true;
        cbo = ApplyCb(ent, r.cb);
        w.cbo = cbo;
        if (cbo.err != E_None) {
            w.err = cbo.err;
            return w;
        }
        w.inv = cbo.inv;

        if (PreimageReleased(cbo.inv.st) ||
            cbo.inv.st == S_Canceled) {

            // i.idb.AddInvoice of the set: unique on the hash.
            if (r.hash in rows) {
                if (cfg.version == V0) {
                    w.err = E_Write;
                    return w;
                }
                sets -= (r.hash);
                w.failed = HeldHtlcs(ent);
                w.err = E_Equivocation;
                return w;
            }

            f = WriteFault();
            if (f == F_Fail) {
                if (cfg.mutation == M_SettleOnWriteError) {
                    sets -= (r.hash);
                    return w;
                }
                w.err = E_Write;
                w.fault = true;
                return w;
            }

            WriteRow(r.hash, cbo.inv);
            if (f == F_LostAck) {
                w.err = E_Write;
                w.fault = true;
                return w;
            }
            sets -= (r.hash);
            return w;
        }

        if (AcceptedCount(cbo.inv) == 0) {
            sets -= (r.hash);
        } else {
            sets[r.hash] = cbo.inv;
        }

        return w;
    }

    // UpdateRow is SQLStore.UpdateInvoice: fetch by reference, run the
    // callback, write in the same transaction.
    fun UpdateRow(r: tWReq): tWResp {
        var w: tWResp;
        var row: tInv;
        var cbo: tCbOut;
        var f: tFault;

        w = Resp();
        if (TimerFault(r)) {
            w.err = E_Write;
            w.fault = true;
            return w;
        }
        if (!(r.hash in rows)) {
            w.err = E_NotFound;
            return w;
        }
        row = rows[r.hash];
        if (r.ref == REF_B12 && row.kind != K_Bolt12) {
            w.err = E_Equivocation;
            return w;
        }
        if (r.ref == REF_Amp && row.kind != K_Amp) {
            w.err = E_NotFound;
            return w;
        }

        cbo = ApplyCb(row, r.cb);
        if (cfg.mutation == M_TimerFailsSettled && r.cb.op == CB_CancelHtlc &&
            r.cb.h in row.htlcs && row.htlcs[r.cb.h] != H_Canceled) {

            cbo.inv.htlcs[r.cb.h] = H_Canceled;
            cbo.updated = true;
        }
        w.cbo = cbo;
        if (cbo.err != E_None) {
            w.err = cbo.err;
            return w;
        }
        w.inv = cbo.inv;
        if (!cbo.updated) {
            return w;
        }

        f = F_None;
        if (cfg.faultRowUpdate) {
            f = WriteFault();
        }
        if (f == F_Fail) {
            w.err = E_Write;
            w.fault = true;
            return w;
        }
        WriteRow(r.hash, cbo.inv);
        if (f == F_LostAck) {
            w.err = E_Write;
            w.fault = true;
        }

        return w;
    }

    // DropForeign is dropForeignBolt12Set -> ForeignRowFound (V1+).
    fun DropForeign(r: tWReq): tWResp {
        var w: tWResp;

        w = Resp();
        if (r.hash in sets) {
            announce mSetEnded, r.hash;
            w.failed = HeldHtlcs(sets[r.hash]);
            sets -= (r.hash);
        }

        return w;
    }

    // Notify is notifyHodlSubscribers: the subscriber of the HTLC gets the
    // resolution and the subscription goes. Without a subscriber, the first
    // resolution of a watched key is kept (FixMissedResolution).
    fun Notify(r: tWReq): tWResp {
        if (!Gone(r)) {
            announce mEmitted, (h = r.h, res = r.res, reason = r.reason);
        }
        if (r.h in subs) {
            send subs[r.h].link, eResolution, (h = r.h,
                linkEpoch = subs[r.h].linkEpoch, res = r.res,
                reason = r.reason);
            subs -= (r.h);
        } else if (r.h in watched && !(r.h in missed)) {
            missed[r.h] = (res = r.res, reason = r.reason);
        }

        return Resp();
    }

    // Gone is true for a fail that no subscriber hears, of a BOLT 12 HTLC
    // that the store now holds as not canceled. The fail is for an
    // acceptance of the HTLC that is gone: the MPP timer canceled the HTLC
    // in a memory set that went with it, and before the timer notified,
    // the link replayed the HTLC and the replay added it again. Such a fail
    // reaches no link (notifyHodlSubscribers finds no subscriber), so it
    // is not an outcome the registry gave out for the HTLC.
    fun Gone(r: tWReq): bool {
        var inv: tInv;

        if (r.res != R_Fail || r.h >= AmpId() || r.h in subs) {
            return false;
        }
        if (r.hash in rows) {
            if (rows[r.hash].kind != K_Bolt12) {
                return false;
            }
            inv = rows[r.hash];
        } else if (r.hash in sets) {
            inv = sets[r.hash];
        } else {
            return false;
        }

        return r.h in inv.htlcs && inv.htlcs[r.h] != H_Canceled;
    }

    // Watch is watchHodl if add is set, else unwatchHodl: NotifyExitHopHtlc
    // watches the key of its HTLC for the length of the call. Either way a
    // resolution kept for the key goes.
    fun Watch(h: int, add: bool): tWResp {
        if (h in missed) {
            missed -= (h);
        }
        if (add) {
            watched += (h);
        } else if (h in watched) {
            watched -= (h);
        }

        return Resp();
    }

    // Subscribe is hodlSubscribe. For an HTLC that the invoice held when
    // the call read it, a resolution kept for the watched key is returned
    // in cbo instead of a subscription. For an HTLC that the call added, a
    // kept resolution is for an earlier acceptance that is gone.
    fun Subscribe(r: tWReq): tWResp {
        var w: tWResp;

        w = Resp();
        if (r.replayed && r.h in missed) {
            w.cbo.res = missed[r.h].res;
            w.cbo.reason = missed[r.h].reason;
            missed -= (r.h);
            return w;
        }
        subs[r.h] = (link = r.link, linkEpoch = r.linkEpoch);

        return w;
    }

    // AmpArrive is a spontaneous AMP HTLC under the hash, collapsed into one
    // step (NotifyExitHopHtlc with AcceptAMP: isReplayedHtlc, processAMP,
    // hasSpontaneousAMPCollision, addAndUpdateSpontaneousInvoice). All of
    // it runs under the registry lock; the MPP timer path writes no row, so
    // only the memory set read of the collision check can interleave, and
    // it is under bolt12SetsMtx. The AMP HTLC is a partial shard (total
    // above its amount), so it is held and its row stays.
    fun AmpArrive(r: tWReq): tWResp {
        var w: tWResp;
        var row: tInv;
        var key: int;

        // The AMP invoice is found by its payment address: under the hash
        // before V4, under AmpRowKey from V4 on.
        key = AmpRow(cfg);
        w = Resp();
        if (key in rows && rows[key].kind == K_Amp) {
            row = rows[key];
            if (r.h in row.htlcs) {
                w.cbo = ReplayRes(row, r.h);
                w.inv = row;
                return w;
            }
            w.cbo = CbAddHtlc(row, (op = CB_AddHtlc, h = r.h, total = 2,
                isAmp = true));
            if (w.cbo.updated) {
                WriteRow(key, w.cbo.inv);
            }
            w.inv = w.cbo.inv;
            return w;
        }

        // hasSpontaneousAMPCollision: V2+ checks the memory sets first.
        // From V4 on the check of the HTLC's hash stays, though the new
        // row does not take the hash.
        if ((FixAmpSet(cfg) && r.hash in sets) || r.hash in rows) {
            w.cbo.res = R_Fail;
            w.cbo.reason = FR_Foreign;
            return w;
        }

        row = FreshInv(K_Amp);
        row.htlcs[r.h] = H_Accepted;
        WriteRow(key, row);
        w.inv = row;
        w.cbo = MkOut(row);
        w.cbo.res = R_Accept;
        w.cbo.updated = true;

        return w;
    }

    // AddHold is InvoiceRegistry.AddInvoice of a hold invoice with an
    // operator-chosen hash. Before V3 it does not look at memory sets.
    fun AddHold(r: tWReq): tWResp {
        var w: tWResp;

        w = Resp();
        if (FixAddRefusesSet(cfg) && r.hash in sets) {
            w.err = E_Duplicate;
            return w;
        }
        if (r.hash in rows) {
            w.err = E_Duplicate;
            return w;
        }
        WriteRow(r.hash, FreshInv(K_Hold));

        return w;
    }
}
