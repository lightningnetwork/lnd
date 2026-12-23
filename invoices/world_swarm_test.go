package invoices_test

import (
	"flag"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lightningnetwork/lnd/clock"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

var (
	// worldSeeds is how many seeds TestWorldSwarm runs, and worldSeed the
	// first one.
	worldSeeds = flag.Int("world.seeds", 2000, "seeds of the swarm")
	worldSeed  = flag.Uint64("world.seed", 1, "first seed of the swarm")

	// worldTrace prints everything that a run did.
	worldTrace = flag.Bool("world.trace", false, "print the runs")
)

const (
	// swarmSteps is the length of the longest trace.
	swarmSteps = 60

	// swarmFaults is the share of the steps that have a fault: one of so
	// many.
	swarmFaults = 3
)

// simulate runs a trace on the new registry over a store in memory, and returns
// the world after it.
func simulate(t *testing.T, tr trace) *world {
	var w *world
	synctest.Test(t, func(t *testing.T) {
		w = simulateHere(tr)
	})

	return w
}

// simulateHere is simulate for a caller that is in a bubble.
func simulateHere(tr trace) *world {
	cfg := tr.cfg
	cfg.v2, cfg.check = true, true
	w := newWorld(cfg, newMemStore(clock.NewDefaultClock()))
	for _, step := range tr.steps {
		w.run(step)
		if len(w.failures) > 0 {
			break
		}
	}
	if len(w.failures) == 0 {
		w.heal()
	}
	w.close()

	return w
}

// report returns what went wrong in a run.
func (w *world) report(tr trace) string {
	return fmt.Sprintf("broken:\n%s\n\ntrace:\n%v\n\nlog:\n%s",
		strings.Join(w.failures, "\n"), tr, strings.Join(w.log, "\n"))
}

// shrinkTrace removes the steps that a failure doesn't need. It returns the
// last run that failed, so that a failure that doesn't repeat isn't lost.
func shrinkTrace(t *testing.T, tr trace, failed *world) (trace, *world) {
	fails := func(tr trace) bool {
		w := simulate(t, tr)
		if len(w.failures) == 0 {
			return false
		}
		failed = w

		return true
	}
	for size := len(tr.steps) / 2; size > 0; size /= 2 {
		for at := 0; at+size <= len(tr.steps); {
			less := tr
			less.steps = append(
				append([]worldStep{}, tr.steps[:at]...),
				tr.steps[at+size:]...,
			)
			if fails(less) {
				tr = less
			} else {
				at += size
			}
		}
	}
	for n := range tr.steps {
		less := tr
		less.steps = append([]worldStep{}, tr.steps...)
		less.steps[n].chaos = chaosNone
		if tr.steps[n].chaos != chaosNone && fails(less) {
			tr = less
		}
	}

	return tr, failed
}

// TestWorldSwarm simulates random traces, and checks the properties of the
// registry after each step and after the heal. Run one seed again with
// -world.seed=<n> -world.seeds=1 -world.trace.
func TestWorldSwarm(t *testing.T) {
	t.Cleanup(func() { logStats(t) })

	var (
		next   atomic.Uint64
		failed atomic.Bool
		wg     sync.WaitGroup
	)
	workers := max(1, min(8, runtime.GOMAXPROCS(0)))
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !failed.Load() {
				n := next.Add(1) - 1
				if n >= uint64(*worldSeeds) {
					return
				}

				seed := *worldSeed + n
				tr := drawTrace(
					seedDraw(seed), swarmSteps, swarmFaults,
				)
				w := simulate(t, tr)
				if *worldTrace {
					t.Logf("seed %d\n%s", seed,
						w.report(tr))
				}
				if len(w.failures) == 0 {
					continue
				}
				if failed.Swap(true) {
					return
				}
				tr, w = shrinkTrace(t, tr, w)
				t.Errorf("seed %d: %s", seed, w.report(tr))
			}
		}()
	}
	wg.Wait()
}

// TestWorldSwarmRepeats runs traces twice, and checks that the runs are the
// same.
func TestWorldSwarmRepeats(t *testing.T) {
	for seed := range uint64(1000) {
		tr := drawTrace(seedDraw(seed), swarmSteps, swarmFaults)
		first, second := simulate(t, tr), simulate(t, tr)
		for n := range min(len(first.log), len(second.log)) {
			require.Equal(t, first.log[n], second.log[n], "seed %d",
				seed)
		}
		require.Len(t, second.log, len(first.log), "seed %d", seed)
	}
}

// TestWorldProperties lets rapid draw the traces.
func TestWorldProperties(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		tr := drawTrace(func(n int) int {
			return rapid.IntRange(0, n-1).Draw(rt, "n")
		}, 20, swarmFaults)

		rapid.SyncTest(rt, func(rt *rapid.T) {
			w := simulateHere(tr)
			if len(w.failures) > 0 {
				rt.Fatal(w.report(tr))
			}
		})
	})
}

// FuzzWorld lets the fuzzer pick the calls to the registry and the faults.
func FuzzWorld(f *testing.F) {
	for seed := range uint64(20) {
		draw := seedDraw(seed)
		data := make([]byte, 200+draw(400))
		for n := range data {
			data[n] = byte(draw(256))
		}
		f.Add(data)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		tr := drawTrace(
			byteDraw(data), min(len(data)/8+1, swarmSteps),
			swarmFaults,
		)
		w := simulate(t, tr)
		if len(w.failures) > 0 {
			t.Fatal(w.report(tr))
		}
	})
}

// TestWorldTraces runs the shortened traces of the bugs that the swarm found in
// the new registry. Each of them fails without its fix.
func TestWorldTraces(t *testing.T) {
	t.Parallel()

	step := func(kind opKind, a, b, c uint8) worldStep {
		return worldStep{op: worldOp{kind: kind, a: a, b: b, c: c}}
	}
	fault := func(s worldStep, chaos chaosKind, nth uint8) worldStep {
		s.chaos, s.nth = chaos, nth
		return s
	}
	with := func(s worldStep, chaos chaosKind, nth uint8, slow bool,
		second worldStep) worldStep {

		s = fault(s, chaos, nth)
		s.slow, s.second = slow, second.op

		return s
	}

	cases := []struct {
		name  string
		cfg   worldConfig
		steps []worldStep
	}{{
		// An invoice whose HTLC was released and then lost on chain
		// was collected like one that never got paid.
		name: "lost htlc is not collected",
		cfg:  worldConfig{collect: true},
		steps: []worldStep{
			step(opPay, 8, 241, 176),
			step(opFinal, 0, 0, 2),
		},
	}, {
		// An add with an unknown result claimed the row that was there
		// before, and the clients heard of it again.
		name: "failed add is not announced",
		steps: []worldStep{
			step(opSubAll, 27, 152, 132),
			step(opAdd, 1, 252, 201),
			fault(step(opAdd, 1, 40, 101), chaosOutage, 20),
		},
	}, {
		// An add with an unknown result has to claim its row if the one
		// before was removed.
		name: "add after a removed invoice is announced",
		cfg:  worldConfig{collect: true},
		steps: []worldStep{
			step(opAdd, 7, 0, 0),
			step(opSubAll, 158, 72, 137),
			fault(step(opCancel, 7, 187, 124), chaosLostAck, 240),
			fault(step(opAdd, 7, 182, 147), chaosLostAck, 214),
		},
	}, {
		// The second payment of a settled invoice was tracked under the
		// hash that a stranger's AMP HTLC with the same address has.
		name: "address of a paid invoice is known",
		cfg:  worldConfig{collect: true},
		steps: []worldStep{
			step(opAdd, 8, 134, 0),
			step(opPay, 9, 255, 214),
			step(opPay, 180, 192, 186),
			step(opFinal, 57, 163, 226),
			step(opPay, 120, 23, 178),
			step(opPay, 9, 117, 18),
		},
	}, {
		// A failed insert took over the address of a row that was there
		// before, and an AMP HTLC to that row was handled as one of the
		// invoice that was never added.
		name: "failed add doesn't take an address",
		cfg:  worldConfig{keysendHold: 10 * time.Minute, bolt12: true},
		steps: []worldStep{
			step(opPay, 5, 197, 4),
			step(opPay, 54, 149, 153),
			step(opPay, 9, 87, 172),
			step(opTime, 224, 35, 133),
			with(
				step(opSubAll, 57, 171, 162), chaosIntercept, 8,
				false, step(opPay, 9, 91, 98),
			),
			fault(step(opPay, 46, 19, 102), chaosOutage, 138),
			step(opPay, 119, 151, 105),
			step(opCancel, 9, 40, 164),
			step(opPay, 5, 149, 155),
		},
	}, {
		// A client got a settled invoice with the backlog of new ones,
		// and once more as a live event.
		// The settle comes with the reconcile that runs while the
		// client subscribes.
		name: "settle in the backlog of new invoices",
		cfg:  worldConfig{keysendHold: 10 * time.Minute, bolt12: true},
		steps: []worldStep{
			step(opAdd, 7, 11, 0),
			step(opAdd, 0, 42, 0),
			step(opPay, 6, 145, 37),
			with(
				step(opTime, 226, 106, 162), chaosIntercept,
				224, false, step(opPay, 0, 16, 16),
			),
			step(opFinal, 87, 126, 236),
			with(
				step(opPay, 0, 74, 160), chaosOverlapAfter, 98,
				false, step(opTime, 58, 156, 63),
			),
			with(
				step(opSubAll, 152, 165, 33), chaosOverlap, 160,
				true, step(opSubOne, 7, 38, 206),
			),
		},
	}, {
		// A new invoice that was canceled at once was left out if the
		// client had missed another one before it.
		name: "new invoice after a gap",
		cfg:  worldConfig{collect: true, bolt12: true},
		steps: []worldStep{
			step(opAdd, 2, 28, 0),
			step(opAdd, 7, 48, 0),
			step(opPay, 2, 175, 187),
			with(
				step(opPay, 7, 34, 153), chaosIntercept, 152,
				true, step(opFinal, 160, 136, 189),
			),
			with(
				step(opTime, 61, 203, 132), chaosIntercept, 204,
				false, step(opPay, 7, 14, 123),
			),
			step(opSubAll, 56, 187, 20),
			step(opCancel, 7, 152, 92),
		},
	}, {
		// The registry doesn't know yet that it added the second
		// invoice when the third one comes.
		name: "missed new invoice",
		steps: []worldStep{
			step(opAdd, 0, 2, 0),
			step(opSubAll, 1, 0, 0),
			fault(step(opAdd, 1, 2, 0), chaosLostAck, 0),
			step(opAdd, 3, 2, 0),
		},
	}, {
		// An AMP HTLC with the address of an invoice that we may have
		// added has to find that invoice.
		name: "address of an invoice with a lost ack",
		steps: []worldStep{
			step(opAdd, 1, 2, 0),
			fault(step(opAdd, 0, 2, 0), chaosLostAck, 0),
			step(opPay, 9, 5, 10),
		},
	}, {
		// The same if the first reads after the lost ack fail.
		name: "address of an invoice with a lost ack and an outage",
		steps: []worldStep{
			fault(step(opAdd, 0, 2, 0), chaosLostAck, 0),
			fault(step(opPay, 9, 5, 10), chaosFail, 0),
			step(opPay, 9, 5, 10),
		},
	}, {
		// The other parts of a memory set complete it after one of them
		// expired on chain. The expired one must stay failed.
		name: "expired part of a memory set",
		cfg:  worldConfig{bolt12: true},
		steps: []worldStep{
			step(opPay, 6, 2, 6),
			step(opPay, 6, 2, 6),
			step(opExpire, 1, 0, 6),
			step(opPay, 6, 8, 6),
			step(opPay, 6, 2, 6),
		},
	}, {
		// A resolver asked for an HTLC before the registry started, and
		// the store failed. The start then has to tell the entry which
		// address the invoice has.
		name: "address of an invoice after a failed early call",
		cfg:  worldConfig{bolt12: true},
		steps: []worldStep{
			step(opAdd, 0, 203, 0),
			step(opPay, 0, 128, 209),
			fault(step(opNodeRestart, 70, 16, 74), chaosFail, 208),
			step(opPay, 149, 53, 21),
		},
	}}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			tr := trace{cfg: c.cfg, steps: c.steps}
			w := simulate(t, tr)
			if *worldTrace {
				t.Log(w.report(tr))
			}
			require.Empty(t, w.failures, w.report(tr))
		})
	}
}
