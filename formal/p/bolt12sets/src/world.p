// world.p - The World machine: every shared fact of the model.
//
// Durable: the invoice rows table (hash -> row, unique on the hash, as the
// invoices table's payment hash index). Volatile, cleared by a crash: the
// BOLT 12 memory sets (InvoiceRegistry.bolt12Sets) and the hodl
// subscriptions (hodlSubscriptions). Each request is one atomic step: one
// store transaction, or one critical section under bolt12SetsMtx (which in
// updateBolt12Set spans the row lookup and the AddInvoice write) or under
// hodlSubscriptionsMux. A crash bumps the epoch; a request of an older
// epoch is dropped without a reply (it committed before the crash, or never).

machine World {
    var cfg: tCfg;
    var epoch: int;
    var rows: map[int, tInv];
    var sets: map[int, tInv];
    var subs: map[int, (link: machine, linkEpoch: int)];
    var writeFails: int;
    var lostAcks: int;
    var forceLostAck: bool;

    start state Serve {
        entry (c: tCfg) {
            cfg = c;
            epoch = 1;
            writeFails = c.writeFailBudget;
            lostAcks = c.lostAckBudget;
        }

        on eCrash do {
            epoch = epoch + 1;
            sets = default(map[int, tInv]);
            subs = default(map[int, (link: machine, linkEpoch: int)]);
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
            if (H0() in rows) {
                send from, eSnapResp, (has = true, row = rows[H0()]);
                return;
            }
            send from, eSnapResp, (has = false, row = FreshInv(K_Bolt12));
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
            subs[r.h] = (link = r.link, linkEpoch = r.linkEpoch);
            return Resp();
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
    // (isInvoiceNotFound before 4385182).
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

    // UpdateSet is updateBolt12Set, atomic under bolt12SetsMtx.
    fun UpdateSet(r: tWReq): tWResp {
        var w: tWResp;
        var ent: tInv;
        var cbo: tCbOut;
        var f: tFault;

        w = Resp();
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

    // DropForeign is dropForeignBolt12Set (V1+).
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
    // resolution and the subscription goes.
    fun Notify(r: tWReq): tWResp {
        announce mEmitted, (h = r.h, res = r.res, reason = r.reason);
        if (r.h in subs) {
            send subs[r.h].link, eResolution, (h = r.h,
                linkEpoch = subs[r.h].linkEpoch, res = r.res,
                reason = r.reason);
            subs -= (r.h);
        }

        return Resp();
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

        w = Resp();
        if (r.hash in rows && rows[r.hash].kind == K_Amp) {
            row = rows[r.hash];
            if (r.h in row.htlcs) {
                w.cbo = ReplayRes(row, r.h);
                w.inv = row;
                return w;
            }
            w.cbo = CbAddHtlc(row, (op = CB_AddHtlc, h = r.h, total = 2,
                isAmp = true));
            if (w.cbo.updated) {
                WriteRow(r.hash, w.cbo.inv);
            }
            w.inv = w.cbo.inv;
            return w;
        }

        // hasSpontaneousAMPCollision: V2+ checks the memory sets first.
        if ((FixAmpSet(cfg) && r.hash in sets) || r.hash in rows) {
            w.cbo.res = R_Fail;
            w.cbo.reason = FR_Foreign;
            return w;
        }

        row = FreshInv(K_Amp);
        row.htlcs[r.h] = H_Accepted;
        WriteRow(r.hash, row);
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
