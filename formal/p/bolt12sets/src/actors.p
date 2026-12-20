// actors.p - Links, the operator, the environment and the harness.

// Link is one channel link at the exit hop. It hands its HTLCs to the
// registry one at a time (NotifyExitHopHtlc is a synchronous call in the link
// goroutine), keeps a held HTLC until its hodl resolution arrives, and on a
// reconnect (an error from the registry, a link flap, or a restart of the
// node) replays every unresolved HTLC with a new subscription (the old one
// is gone with HodlUnsubscribeAll). A flap stops the link: its in-flight
// call returns first and its result is dropped, then the link unsubscribes
// and the new link replays. A final outcome is durable at the link.
// Reconnects after an error are bounded by linkRetries, so a permanent error
// leaves the HTLC unresolved at the end of the run.
machine Link {
    var cfg: tCfg;
    var reg: machine;
    var world: machine;
    var stopping: bool;
    var htlcs: seq[int];
    var isAmp: bool;
    var linkEpoch: int;
    var started: bool;
    var busy: bool;
    var queue: seq[int];
    var resolved: set[int];
    var retries: int;

    start state Run {
        entry (p: (cfg: tCfg, reg: machine, world: machine, htlcs: seq[int],
            isAmp: bool, delay: int)) {

            cfg = p.cfg;
            reg = p.reg;
            world = p.world;
            htlcs = p.htlcs;
            isAmp = p.isAmp;
            retries = p.cfg.linkRetries;
            send this, eLinkTick, p.delay;
        }

        on eLinkTick do (d: int) {
            var h: int;

            if (d > 0) {
                send this, eLinkTick, d - 1;
                return;
            }
            started = true;
            foreach (h in htlcs) {
                announce mHtlcSent, h;
            }
            queue = htlcs;
            SendNext();
        }

        on eHtlcReply do (r: (h: int, linkEpoch: int, res: tRes,
            reason: tReason, isErr: bool)) {

            if (r.linkEpoch != linkEpoch) {
                return;
            }
            busy = false;
            if (stopping) {
                stopping = false;
                Reconnect();
                return;
            }
            if (r.isErr) {
                if (retries > 0) {
                    retries = retries - 1;
                    Reconnect();
                }
                return;
            }
            if (r.res != R_Accept) {
                Resolve(r.h, r.res);
            }
            SendNext();
        }

        on eResolution do (r: (h: int, linkEpoch: int, res: tRes,
            reason: tReason)) {

            // A stopping link no longer reads its hodl queue.
            if (r.linkEpoch != linkEpoch || stopping) {
                return;
            }
            Resolve(r.h, r.res);
        }

        on eRestart do (p: (reg: machine, loop: machine)) {
            reg = p.reg;
            stopping = false;
            if (started) {
                Reconnect();
            }
        }

        on eFlap do {
            if (!started || stopping) {
                return;
            }
            if (busy) {
                stopping = true;
                return;
            }
            Reconnect();
        }
    }

    fun Resolve(h: int, res: tRes) {
        if (!(h in resolved)) {
            resolved += (h);
            announce mLinkActed, (h = h, res = res);
            announce mHtlcFinal, h;
        }
    }

    fun Reconnect() {
        var h: int;

        send world, eUnsubAll, this;
        linkEpoch = linkEpoch + 1;
        busy = false;
        queue = default(seq[int]);
        foreach (h in htlcs) {
            if (!(h in resolved)) {
                queue += (sizeof(queue), h);
            }
        }
        SendNext();
    }

    fun SendNext() {
        var h: int;

        while (!busy && sizeof(queue) > 0) {
            h = queue[0];
            queue -= (0);
            if (h in resolved) {
                continue;
            }
            busy = true;
            send reg, eHtlcAdd, (link = this, linkEpoch = linkEpoch, h = h,
                isAmp = isAmp);
        }
    }
}

// Operator is the node operator (or an app with invoice rights): AddInvoice
// of a hold invoice under an operator-chosen hash, and CancelInvoice of the
// hash. Each move comes after a nondeterministic delay; a move whose reply
// is lost to a restart counts as done. A failed CancelInvoice is retried
// while the cancel budget lasts.
machine Operator {
    var reg: machine;
    var holds: int;
    var cancels: int;
    var pending: bool;

    start state Run {
        entry (p: (cfg: tCfg, reg: machine)) {
            reg = p.reg;
            holds = p.cfg.holdAdd;
            cancels = p.cfg.cancels;
            send this, eOpTick, choose(4);
        }

        on eOpTick do (d: int) {
            if (pending) {
                return;
            }
            if (d > 0) {
                send this, eOpTick, d - 1;
                return;
            }
            Move();
        }

        on eOpReply do (r: (isErr: bool, err: tErr)) {
            pending = false;
            send this, eOpTick, choose(3);
        }

        on eRestart do (p: (reg: machine, loop: machine)) {
            reg = p.reg;
            if (pending) {
                pending = false;
                send this, eOpTick, choose(3);
            }
        }
    }

    fun Move() {
        if (holds > 0 && (cancels == 0 || $)) {
            holds = holds - 1;
            pending = true;
            send reg, eOpAddHold, (op = this, hash = H0());
            return;
        }
        if (cancels > 0) {
            cancels = cancels - 1;
            pending = true;
            send reg, eOpCancel, (op = this, hash = H0());
        }
    }
}

// Env injects node restarts (crashBudget) and link flaps (flapBudget) at
// nondeterministic points of the run. A restart bumps the World epoch, starts
// a new Registry and EventLoop, and makes every link and the operator use
// them; the links replay their unresolved HTLCs.
machine Env {
    var cfg: tCfg;
    var world: machine;
    var links: seq[machine];
    var others: seq[machine];
    var crashes: int;
    var flaps: int;
    var ticks: int;
    var epoch: int;
    var curReg: machine;
    var curLoop: machine;

    start state Run {
        entry (p: (cfg: tCfg, world: machine, reg: machine, loop: machine,
            links: seq[machine], others: seq[machine])) {

            curReg = p.reg;
            curLoop = p.loop;
            cfg = p.cfg;
            world = p.world;
            links = p.links;
            others = p.others;
            crashes = p.cfg.crashBudget;
            flaps = p.cfg.flapBudget;
            ticks = 10;
            epoch = 1;
            send this, eEnvTick;
        }

        on eEnvTick do {
            var loop: machine;
            var reg: machine;
            var m: machine;

            if (ticks == 0) {
                return;
            }
            ticks = ticks - 1;
            if (crashes > 0 && $) {
                crashes = crashes - 1;
                epoch = epoch + 1;
                send world, eCrash;
                send curReg, halt;
                send curLoop, halt;
                loop = new EventLoop((cfg = cfg, world = world,
                    epoch = epoch));
                reg = new Registry((cfg = cfg, world = world, loop = loop,
                    epoch = epoch));
                curReg = reg;
                curLoop = loop;
                foreach (m in links) {
                    send m, eRestart, (reg = reg, loop = loop);
                }
                foreach (m in others) {
                    send m, eRestart, (reg = reg, loop = loop);
                }
            } else if (flaps > 0 && $) {
                flaps = flaps - 1;
                send links[choose(sizeof(links))], eFlap;
            }
            send this, eEnvTick;
        }
    }
}

// Harness builds one run from a matrix cell.
machine Harness {
    start state Init {
        entry (cfg: tCfg) {
            var world: machine;
            var loop: machine;
            var reg: machine;
            var links: seq[machine];
            var others: seq[machine];
            var hs: seq[int];
            var i: int;
            var link: machine;

            world = new World(cfg);
            loop = new EventLoop((cfg = cfg, world = world, epoch = 1));
            reg = new Registry((cfg = cfg, world = world, loop = loop,
                epoch = 1));

            i = 1;
            while (i <= cfg.parts) {
                hs += (sizeof(hs), i);
                if (!cfg.sameLink) {
                    link = new Link((cfg = cfg, reg = reg, world = world,
                        htlcs = hs,
                        isAmp = false, delay = choose(3)));
                    links += (sizeof(links), link);
                    hs = default(seq[int]);
                }
                i = i + 1;
            }
            if (cfg.sameLink) {
                link = new Link((cfg = cfg, reg = reg, world = world,
                        htlcs = hs,
                    isAmp = false, delay = choose(3)));
                links += (sizeof(links), link);
            }

            if (cfg.foreignAmp > 0) {
                hs = default(seq[int]);
                hs += (0, AmpId());
                link = new Link((cfg = cfg, reg = reg, world = world,
                        htlcs = hs,
                    isAmp = true, delay = choose(5)));
                links += (sizeof(links), link);
            }

            if (cfg.holdAdd > 0 || cfg.cancels > 0) {
                others += (0, new Operator((cfg = cfg, reg = reg)));
            }

            if (cfg.crashBudget > 0 || cfg.flapBudget > 0) {
                new Env((cfg = cfg, world = world, reg = reg, loop = loop,
                    links = links,
                    others = others));
            }
        }
    }
}
