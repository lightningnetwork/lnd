// monitors.p - Safety and liveness specifications.

// LinkErrOnlyOnFault: the registry returns an error to a link only when a
// store fault was injected in the same call. Any other error fails the link
// on every replay of the HTLC.
spec LinkErrOnlyOnFault observes mLinkErr {
    start state Watch {
        on mLinkErr do (e: (h: int, fault: bool, err: tErr)) {
            assert e.fault, format(
                "LINKERR: registry returned {0} to the link of HTLC {1} without a store fault", e.err, e.h);
        }
    }
}

// PreimageDurable: a settle (the preimage) goes out for an HTLC only while a
// durable BOLT 12 row holds that HTLC as PendingSettle or Settled.
spec PreimageDurable observes mDurable, mEmitted {
    var durable: set[int];

    start state Watch {
        on mDurable do (d: set[int]) {
            durable = d;
        }

        on mEmitted do (e: (h: int, res: tRes, reason: tReason)) {
            if (e.res == R_Settle) {
                assert e.h in durable, format(
                    "PREIMAGE: settle of HTLC {0} without a durable PendingSettle/Settled row holding it", e.h);
            }
        }
    }
}

// NoDoubleOutcome: once a running link acted on a final outcome of an HTLC,
// the registry never gives out the other outcome for it. An outcome that
// went only to a stopping link, or to no subscriber, binds nothing: the
// link replays the HTLC and the replay may end otherwise (see README).
spec NoDoubleOutcome observes mLinkActed, mEmitted {
    var acted: map[int, tRes];

    start state Watch {
        on mLinkActed do (e: (h: int, res: tRes)) {
            acted[e.h] = e.res;
        }

        on mEmitted do (e: (h: int, res: tRes, reason: tReason)) {
            if (e.h in acted) {
                assert acted[e.h] == e.res, format(
                    "DOUBLE: HTLC {0} got {1} ({2}) after its link acted on {3}",
                    e.h, e.res, e.reason, acted[e.h]);
            }
        }
    }
}

// PayableUnlessCanceled (informational): a BOLT 12 HTLC never fails because
// another invoice holds its payment hash. A violation is not a registry
// error or a lost HTLC: it shows the cells in which a row of another kind
// under the hash stops the BOLT 12 invoice from being paid.
spec PayableUnlessCanceled observes mEmitted {
    start state Watch {
        on mEmitted do (e: (h: int, res: tRes, reason: tReason)) {
            if (e.h < AmpId() && e.res == R_Fail) {
                assert e.reason != FR_Foreign, format(
                    "UNPAYABLE: BOLT 12 HTLC {0} failed because another invoice holds the hash", e.h);
            }
        }
    }
}

// EveryHeldHtlcResolves: every HTLC a link carries eventually gets a final
// outcome at the link. Fair: the MPP timer, the links, replays after an
// error or restart. Not assumed: expiry, and link flaps or restarts beyond
// the scenario's budget.
spec EveryHeldHtlcResolves observes mHtlcSent, mHtlcFinal {
    var open: set[int];

    start cold state Idle {
        ignore mHtlcFinal;

        on mHtlcSent do (h: int) {
            open += (h);
            goto Pending;
        }
    }

    hot state Pending {
        on mHtlcSent do (h: int) {
            open += (h);
        }

        on mHtlcFinal do (h: int) {
            open -= (h);
            if (sizeof(open) == 0) {
                goto Idle;
            }
        }
    }
}

// SetEndsOnlyByOwnRow: an open memory set never goes because a row of
// another invoice holds its hash. Such a row can exist before the first
// HTLC of the set (a by-design refusal, see PayableUnlessCanceled), but no
// writer may add one while the set is open.
spec SetEndsOnlyByOwnRow observes mSetEnded {
    start state Watch {
        on mSetEnded do (hash: int) {
            assert false, format(
                "SETEND: the memory set of hash {0} went for a row of another invoice", hash);
        }
    }
}
