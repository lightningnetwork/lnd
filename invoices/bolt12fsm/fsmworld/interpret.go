package fsmworld

import (
	"fmt"

	fsm "github.com/lightningnetwork/lnd/invoices/bolt12fsm"
)

// This file is the world as an interpreter of the effects of the states. It
// executes each effect of an outbox against the model, in order, as the
// registry's actor executes the same effects against the store, the update
// logic, the links, the MPP timers and the invoice clients. A query returns
// its answer, which the world feeds back to the states as the next event.

// worldEnv is the environment the world passes to the states.
var worldEnv = fsm.Environment{Hash: [32]byte{0xb1, 0x12}}

// effectName names an effect for the counts of the world.
func effectName(e fsm.Effect) string {
	return fmt.Sprintf("%T", e)
}

// execute executes one effect of an outbox and returns the answer of a query,
// or nil for a command.
func (w *World) execute(e fsm.Effect) fsm.Event {
	w.effects[effectName(e)]++

	switch e := e.(type) {
	// The row lookup by the reference of the arriving HTLC.
	case fsm.LookupReference:
		return w.lookup(false)

	// The row lookup by payment hash.
	case fsm.LookupByHash:
		return w.lookup(true)

	// Only an authentic envelope of an offer that still takes payments
	// rebuilds.
	case fsm.Rebuild:
		h := w.htlcs[e.Key]

		return fsm.Rebuilt{
			OK: h.kind == KindBolt12 && !w.offerDisabled,
		}

	case fsm.Evaluate:
		return w.evaluate(e.Key, e.Base)

	case fsm.WriteRow:
		return w.write(e.Contract, e.Htlcs)

	// The world keeps the memory set the effects describe, as the
	// registry's actor keeps the evaluated invoice.
	case fsm.KeepSet:
		w.setHeld = true
		w.set = fsm.CopyHtlcs(e.Htlcs)

	case fsm.DeleteSet:
		if !w.setHeld {
			w.violatef("set: delete without a memory set")
		}
		w.setHeld = false
		w.set = nil

	case fsm.FailHtlc:
		w.resolve(e.Key, outFail, codeName(e.Code), e.Current, w.cur)

	case fsm.SettleHtlc:
		w.resolve(e.Key, outSettle, "", e.Current, w.cur)

	// A hold reaches the link of the request. The MPP timer of a
	// replayed HTLC can fire right before it (ActTimerInReplay).
	case fsm.HoldHtlc:
		if e.Key == w.raceKey && w.cur.link && w.cur.key == e.Key &&
			w.timerInWindow(e.Key) {

			break
		}
		if h := w.htlcs[e.Key]; h != nil && w.cur.link {
			h.status = LinkHeld
		}

	// An HTLC whose replay got its resolution instead of the hold needs
	// no timer.
	case fsm.StartTimer:
		if e.Key == w.raceResolved {
			w.raceResolved = 0

			break
		}
		if h := w.htlcs[e.Key]; h != nil {
			h.timer = true
		}

	// The generic pipeline's replay, expiry and interceptor checks pass
	// in this world, so the follow-up request comes next.
	case fsm.Proceed:
		if e.Base == fsm.BaseSpontaneous {
			w.followWith(fsm.SpontaneousInvoice{Key: e.Key})

			break
		}

		w.followWith(fsm.HtlcUpdate{Key: e.Key, Rebuilt: true})

	case fsm.UseRow:
		w.rowPath(e.Key, w.cur)

	// The world has no invoice clients; the counts record the
	// notifications.
	case fsm.NotifyOpen, fsm.NotifyClients:

	case fsm.ReturnError:
		w.returnError()

	default:
		w.violatef("protocol: unknown effect %T", e)
	}

	return nil
}

// returnError returns an error to the caller of the request.
func (w *World) returnError() {
	o := w.cur
	switch {
	case o.link:
		w.htlcs[o.key].status = LinkErrored

	case o.cancel:
		w.cancelErrs++

	// The registry's event loop arms the timer again after an error, so
	// it fires again later.
	case o.isTimer:
		w.timerErrs++
		if h := w.htlcs[o.key]; h != nil && !w.dropTimerOnError {
			h.timer = true
		}

	case o.add:
		w.addRefused++
	}
}
