package invoices_test

import (
	"fmt"
	"math/rand/v2"
	"strings"
	"time"
)

// drawFunc returns a number from zero up to, but not including, n. The random
// swarm, rapid and the fuzzer each have their own.
type drawFunc func(n int) int

// seedDraw returns a source that only depends on the seed.
func seedDraw(seed uint64) drawFunc {
	rng := rand.New(rand.NewPCG(seed, 0x6c6e64))

	return rng.IntN
}

// byteDraw returns a source that reads the numbers from bytes, so that the
// fuzzer can change one decision without the others.
func byteDraw(data []byte) drawFunc {
	return func(n int) int {
		if len(data) == 0 {
			return 0
		}
		b := data[0]
		data = data[1:]

		return int(b) % n
	}
}

// opWeights says how often each kind of step comes.
var opWeights = [numOps]int{
	opPay:         30,
	opReplay:      6,
	opAdd:         6,
	opSettle:      6,
	opCancel:      4,
	opExpire:      3,
	opFinal:       6,
	opTime:        10,
	opBlocks:      3,
	opLinkRestart: 3,
	opNodeRestart: 2,
	opSubAll:      3,
	opSubOne:      3,
	opUnsub:       1,
}

// trace is what a run does.
type trace struct {
	cfg   worldConfig
	steps []worldStep
}

// String returns the trace as text.
func (t trace) String() string {
	lines := []string{fmt.Sprintf("%+v", t.cfg)}
	for n, step := range t.steps {
		lines = append(lines, fmt.Sprintf("%03d %v", n+1, step))
	}

	return strings.Join(lines, "\n")
}

// drawTrace draws a trace. One step out of faults has a fault, or none if that
// is zero.
func drawTrace(draw drawFunc, maxSteps, faults int) trace {
	t := trace{cfg: worldConfig{collect: draw(4) == 0, bolt12: true}}
	if draw(3) == 0 {
		t.cfg.keysendHold = 10 * time.Minute
	}

	// A run uses few invoices, or no set would ever complete. And it leaves
	// out some kinds of steps, so that the others get their turn.
	hot := make([]uint8, 1+draw(3))
	for n := range hot {
		hot[n] = uint8(draw(numSlots))
	}
	weights := opWeights
	for range draw(4) {
		weights[1+draw(int(numOps)-1)] = 0
	}
	var total int
	for _, weight := range weights {
		total += weight
	}

	drawOp := func() worldOp {
		op := worldOp{
			a: uint8(draw(256)), b: uint8(draw(256)),
			c: uint8(draw(256)),
		}
		pick := draw(total)
		for kind, weight := range weights {
			if pick < weight {
				op.kind = opKind(kind)
				break
			}
			pick -= weight
		}

		switch op.kind {
		case opPay, opAdd, opSettle, opCancel, opSubOne:
			if draw(8) != 0 {
				op.a = hot[draw(len(hot))]
			}
		}

		return op
	}

	for _, slot := range hot {
		if draw(8) == 0 {
			continue
		}
		t.steps = append(t.steps, worldStep{
			op: worldOp{
				kind: opAdd, a: slot, b: uint8(draw(256)),
			},
		})
	}
	for range 1 + draw(maxSteps) {
		step := worldStep{op: drawOp()}
		if faults != 0 && draw(faults) == 0 {
			step.chaos = chaosKind(1 + draw(int(numChaos)-1))
			step.nth = uint8(draw(256))
			if draw(2) == 0 {
				step.nth &^= 3
			}
			step.slow = draw(2) == 0
			step.second = drawOp()
		}
		t.steps = append(t.steps, step)
	}

	return t
}
