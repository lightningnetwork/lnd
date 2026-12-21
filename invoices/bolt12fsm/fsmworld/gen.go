package fsmworld

import (
	"math/rand"

	fsm "github.com/lightningnetwork/lnd/invoices/bolt12fsm"
	"pgregory.net/rapid"
)

// maxHtlcs bounds the HTLCs of a generated trace.
const maxHtlcs = 6

// keyed reports whether an action names an existing HTLC.
func keyed(kind ActionKind) bool {
	return kind == ActReplay || kind == ActTimer ||
		kind == ActTimerInReplay
}

// GenTrace draws a trace of world actions. The generator knows only the
// Action alphabet and keeps the trace valid (a replay or a timer names an
// HTLC that exists); it states no scenario.
func GenTrace(t *rapid.T) []Action {
	n := rapid.IntRange(1, 24).Draw(t, "len")

	var (
		trace []Action
		keys  []fsm.HtlcKey
	)
	for range n {
		kinds := []ActionKind{
			ActArrive, ActArrive, ActArrive, ActReplay, ActTimer,
			ActTimer, ActCancel, ActForeignRow, ActRestart,
			ActFaultLookup, ActFaultWrite, ActLostAck, ActWriteRace,
			ActDisableOffer, ActAddInvoice, ActTimerInReplay,
		}
		kind := rapid.SampledFrom(kinds).Draw(t, "Action")

		if kind != ActArrive && !keyed(kind) {
			trace = append(trace, Action{Kind: kind})

			continue
		}

		if kind == ActArrive || len(keys) == 0 {
			if len(keys) == maxHtlcs {
				continue
			}

			key := fsm.HtlcKey(len(keys) + 1)
			keys = append(keys, key)
			hk := rapid.SampledFrom([]HtlcKind{
				KindBolt12, KindBolt12, KindBolt12, KindBolt12,
				KindForged, KindPlain, KindAMP,
			}).Draw(t, "kind")
			amt := rapid.IntRange(1, InvoiceAmt).Draw(t, "amt")

			trace = append(trace, Action{
				Kind: ActArrive, Key: key, Htlc: hk, Amt: amt,
			})

			continue
		}

		key := rapid.SampledFrom(keys).Draw(t, "key")
		trace = append(trace, Action{Kind: kind, Key: key})
	}

	return trace
}

// RandomTrace draws a trace like GenTrace from a seeded source.
func RandomTrace(rng *rand.Rand) []Action {
	kinds := []ActionKind{
		ActArrive, ActArrive, ActArrive, ActReplay, ActTimer, ActTimer,
		ActCancel, ActForeignRow, ActRestart, ActFaultLookup,
		ActFaultWrite, ActLostAck, ActWriteRace, ActDisableOffer,
		ActAddInvoice, ActTimerInReplay,
	}
	hks := []HtlcKind{
		KindBolt12, KindBolt12, KindBolt12, KindBolt12, KindForged,
		KindPlain, KindAMP,
	}

	var (
		trace []Action
		keys  []fsm.HtlcKey
	)
	n := 1 + rng.Intn(24)
	for range n {
		kind := kinds[rng.Intn(len(kinds))]
		switch {
		case kind == ActArrive || (keyed(kind) && len(keys) == 0):

			if len(keys) == maxHtlcs {
				continue
			}
			key := fsm.HtlcKey(len(keys) + 1)
			keys = append(keys, key)
			trace = append(trace, Action{
				Kind: ActArrive, Key: key,
				Htlc: hks[rng.Intn(len(hks))],
				Amt:  1 + rng.Intn(InvoiceAmt),
			})

		case keyed(kind):
			trace = append(trace, Action{
				Kind: kind, Key: keys[rng.Intn(len(keys))],
			})

		default:
			trace = append(trace, Action{Kind: kind})
		}
	}

	return trace
}
