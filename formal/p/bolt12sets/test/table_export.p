// table_export.p - Export of the registry table for the Go replay.
//
// For every script of one to three registry calls (two BOLT 12 shards of one
// invoice, a spontaneous AMP HTLC under the same hash, AddInvoice of a hold
// invoice under the hash, CancelInvoice of the hash, CancelInvoice whose
// write of a memory set commits and returns an error, and the MPP timer of
// the first shard), the driver runs the calls one at a time on a fresh World
// and Registry of one version (V5 for the checked-in replay; V3, V2 and V0
// for replays against the code before the changes they model; V4 gives the
// same table as V5, as the fixes of V5 change no call run alone), without
// other faults and without timers of their own, and announces one row per
// call: the result, the HTLCs that got a hodl resolution during the call,
// the row under the hash afterwards, and the row under AmpRowKey (from V4
// on, the row of the spontaneous AMP invoice).
// invoices/pmodel_bolt12sets_test.go replays each script against the real
// registry over the SQLite store.

enum tTOp {
    T_B12a,
    T_B12b,
    T_Amp,
    T_Hold,
    T_Cancel,
    T_CancelLostAck,
    T_Timer1
}

// eTableRow is one exported row. Bitmasks: HTLC 1 -> 1, HTLC 2 -> 2, the
// AMP HTLC -> 4. HTLC states: -1 when the row lacks the HTLC, else the
// tHState ordinal. hasRow to hAmp describe the row under the hash; ampRow,
// ampSt and ampHtlc the row under AmpRowKey and its AMP HTLC.
event eTableRow: (script: int, step: int, op: tTOp, res: tRes,
    reason: tReason, isErr: bool, settled: int, failed: int, hasRow: bool,
    kind: tKind, st: tState, h1: int, h2: int, hAmp: int, ampRow: bool,
    ampSt: tState, ampHtlc: int);

fun HtlcBit(h: int): int {
    if (h == 1) {
        return 1;
    }
    if (h == 2) {
        return 2;
    }

    return 4;
}

fun HtlcCode(row: tInv, h: int): int {
    if (!(h in row.htlcs)) {
        return -1;
    }
    if (row.htlcs[h] == H_Accepted) {
        return 0;
    }
    if (row.htlcs[h] == H_Canceled) {
        return 1;
    }
    if (row.htlcs[h] == H_PendingSettle) {
        return 2;
    }

    return 3;
}

machine TableExport {
    var cfg: tCfg;
    var world: machine;
    var reg: machine;
    var loop: machine;
    var script: int;

    start state Run {
        entry (version: tVersion) {
            var ops: seq[tTOp];
            var all: seq[tTOp];
            var a: tTOp;
            var b: tTOp;
            var c: tTOp;

            cfg = (version = version, mutation = M_None, parts = 2,
                sameLink = false, foreignAmp = 0, holdAdd = 0, cancels = 0,
                crashBudget = 0, flapBudget = 0, writeFailBudget = 0,
                lostAckBudget = 0, permanentWriteFail = false,
                faultRowUpdate = false, linkRetries = 0, timers = false,
                timerFaultBudget = 0);

            all += (0, T_B12a);
            all += (1, T_B12b);
            all += (2, T_Amp);
            all += (3, T_Hold);
            all += (4, T_Cancel);
            all += (5, T_CancelLostAck);
            all += (6, T_Timer1);

            foreach (a in all) {
                ops = default(seq[tTOp]);
                ops += (0, a);
                RunScript(ops);
            }
            foreach (a in all) {
                foreach (b in all) {
                    ops = default(seq[tTOp]);
                    ops += (0, a);
                    ops += (1, b);
                    RunScript(ops);
                }
            }
            foreach (a in all) {
                foreach (b in all) {
                    foreach (c in all) {
                        ops = default(seq[tTOp]);
                        ops += (0, a);
                        ops += (1, b);
                        ops += (2, c);
                        RunScript(ops);
                    }
                }
            }

            assert false, "REGISTRY_TABLE_EXPORT_COMPLETE";
        }
    }

    fun RunScript(ops: seq[tTOp]) {
        var i: int;

        world = new World(cfg);
        loop = new EventLoop((cfg = cfg, world = world, epoch = 1));
        reg = new Registry((cfg = cfg, world = world, loop = loop,
            epoch = 1));

        i = 0;
        while (i < sizeof(ops)) {
            RunStep(i, ops[i]);
            i = i + 1;
        }
        script = script + 1;
    }

    fun RunStep(step: int, op: tTOp) {
        var res: tRes;
        var reason: tReason;
        var isErr: bool;
        var settled: int;
        var failed: int;
        var done: bool;
        var snap: (has: bool, row: tInv, ampHas: bool, ampRow: tInv);
        var h: int;

        if (op == T_Hold) {
            send reg, eOpAddHold, (op = this, hash = H0());
        } else if (op == T_Cancel) {
            send reg, eOpCancel, (op = this, hash = H0());
        } else if (op == T_CancelLostAck) {
            // The World takes eForceLostAck before the registry's request,
            // which this send causes.
            send world, eForceLostAck, true;
            send reg, eOpCancel, (op = this, hash = H0());
        } else if (op == T_Timer1) {
            send loop, eTimerNow, (op = this, h = 1);
        } else {
            h = AmpId();
            if (op == T_B12a) {
                h = 1;
            } else if (op == T_B12b) {
                h = 2;
            }
            send reg, eHtlcAdd, (link = this, linkEpoch = 0, h = h,
                isAmp = op == T_Amp);
        }

        while (!done) {
            receive {
                case eResolution: (r: (h: int, linkEpoch: int, res: tRes,
                    reason: tReason)) {

                    if (r.res == R_Settle) {
                        settled = settled + HtlcBit(r.h);
                    } else {
                        failed = failed + HtlcBit(r.h);
                    }
                }
                case eHtlcReply: (r: (h: int, linkEpoch: int, res: tRes,
                    reason: tReason, isErr: bool)) {

                    res = r.res;
                    reason = r.reason;
                    isErr = r.isErr;
                    done = true;
                }
                case eOpReply: (r: (isErr: bool, err: tErr)) {
                    isErr = r.isErr;
                    done = true;
                }
            }
        }

        if (op == T_CancelLostAck) {
            send world, eForceLostAck, false;
        }

        send world, eSnap, this;
        receive {
            case eSnapResp: (s: (has: bool, row: tInv, ampHas: bool,
                ampRow: tInv)) {

                snap = s;
            }
        }

        announce eTableRow, (script = script, step = step, op = op,
            res = res, reason = reason, isErr = isErr, settled = settled,
            failed = failed, hasRow = snap.has, kind = snap.row.kind,
            st = snap.row.st, h1 = HtlcCode(snap.row, 1),
            h2 = HtlcCode(snap.row, 2), hAmp = HtlcCode(snap.row, AmpId()),
            ampRow = snap.ampHas, ampSt = snap.ampRow.st,
            ampHtlc = HtlcCode(snap.ampRow, AmpId()));
    }
}

machine TableExportV5 {
    start state Init {
        entry {
            new TableExport(V5);
        }
    }
}

machine TableExportV4 {
    start state Init {
        entry {
            new TableExport(V4);
        }
    }
}

machine TableExportV3 {
    start state Init {
        entry {
            new TableExport(V3);
        }
    }
}

machine TableExportV2 {
    start state Init {
        entry {
            new TableExport(V2);
        }
    }
}

machine TableExportV0 {
    start state Init {
        entry {
            new TableExport(V0);
        }
    }
}

test tcRegistryTableExport [main=TableExportV5]:
  union B12Module, { TableExport, TableExportV5 };

test tcRegistryTableExportV4 [main=TableExportV4]:
  union B12Module, { TableExport, TableExportV4 };

test tcRegistryTableExportV3 [main=TableExportV3]:
  union B12Module, { TableExport, TableExportV3 };

test tcRegistryTableExportV2 [main=TableExportV2]:
  union B12Module, { TableExport, TableExportV2 };

test tcRegistryTableExportV0 [main=TableExportV0]:
  union B12Module, { TableExport, TableExportV0 };
