package invfsm

import (
	"testing"

	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// drawRow returns a row that the rules can lead to.
func drawRow(t *rapid.T) *Row {
	r := &Row{
		State: InvoiceState(rapid.Uint64Range(
			uint64(InvoiceOpen), uint64(InvoiceCanceled),
		).Draw(t, "state")),
		Hold:        rapid.Bool().Draw(t, "hold"),
		Amp:         rapid.Bool().Draw(t, "amp"),
		HasPreimage: true,
		Value:       rapid.Uint64Range(0, 3).Draw(t, "value"),
		CltvDelta:   3,
	}

	n := rapid.IntRange(0, 3).Draw(t, "htlcs")
	for i := range n {
		// Only an AMP invoice stays open next to a released HTLC.
		states := []HtlcState{HtlcCanceled}
		switch {
		case r.State == InvoiceOpen && r.Amp:
			states = append(
				states, HtlcAccepted, HtlcPending, HtlcSettled,
			)

		case r.State == InvoiceOpen || r.State == InvoiceAccepted:
			states = append(states, HtlcAccepted)

		case r.State == InvoicePending:
			states = append(states, HtlcPending, HtlcLost)

		case r.State == InvoiceSettled:
			states = append(states, HtlcSettled)

		case r.State == InvoiceCanceled:
			states = append(states, HtlcLost)
		}
		state := rapid.SampledFrom(states).Draw(t, "htlc state")
		r.Htlcs = append(r.Htlcs, Htlc{
			Key:    HtlcKey{Index: uint64(i)},
			State:  state,
			Mine:   rapid.Bool().Draw(t, "mine"),
			Amt:    1,
			Total:  2,
			Expiry: 200,
		})
	}

	return r
}

// TestRules checks what every decision has to keep, on rows that the states of
// an entry never pass to a rule as well.
func TestRules(t *testing.T) {
	t.Parallel()

	rapid.Check(t, func(t *rapid.T) {
		r := drawRow(t)
		key := HtlcKey{Index: rapid.Uint64Range(0, 3).Draw(t, "key")}
		h, ok := r.Find(key)
		accepted := ok && h.State == HtlcAccepted

		// S-INV-6: a timer only cancels a part of an incomplete set.
		d := DecideTimeout(r, key)
		require.Equal(
			t, r.State == InvoiceOpen && accepted, d.Act != ActNone,
		)

		// S-INV-7: an accepted HTLC never survives its expiry, and a
		// complete set doesn't lose one of its HTLCs.
		d = DecideExpire(r, key)
		require.Equal(t, accepted, d.Act != ActNone)
		require.Equal(
			t, accepted && r.State == InvoiceAccepted,
			d.Act == ActCancelInvoice,
		)

		// S-INV-3: a canceled invoice let no preimage go.
		d = DecideCancel(r, rapid.Bool().Draw(t, "force"))
		if d.Act != ActNone {
			require.False(t, released(r.Htlcs))
		}

		// Only a held set can be settled by the user.
		d = DecideSettle(r)
		require.Equal(t, r.State == InvoiceAccepted, d.Act != ActNone)

		// S-FIN-1: only a released HTLC gets an outcome, and only one.
		d = DecideOutcome(r, key)
		require.Equal(
			t, ok && h.State == HtlcPending, d.Act != ActNone,
		)

		// S-OUT-4: a recorded HTLC isn't added again.
		d = DecidePay(r, Payment{
			Key: key, Set: true, AddrOk: true, Amt: 3, Total: 3,
			Height: 100, Expiry: 200,
			CancelSet: rapid.Bool().Draw(t, "cancel set"),
		})
		if ok {
			require.Equal(t, refuse(ReasonRecorded), d)
		}
	})
}
