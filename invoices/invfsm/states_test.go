package invfsm

import (
	"testing"

	"github.com/lightningnetwork/lnd/protofsm"
	"github.com/stretchr/testify/require"
)

// next runs one event, and returns the state and the effects.
func next(t *testing.T, s State, ev Event) (State, []Effect) {
	t.Helper()

	tr, err := s.ProcessEvent(ev, testEnv)
	require.NoError(t, err)

	var out []Effect
	tr.NewEvents.WhenSome(func(e protofsm.EmittedEvent[Event, Effect]) {
		out = e.Outbox
	})

	return tr.NextState, out
}

// entryOf returns the entry of an idle state.
func entryOf(t *testing.T, s State) Entry {
	t.Helper()

	idle, ok := s.(*Idle)
	require.True(t, ok, "state %v", s)

	return idle.Inv
}

// TestForeignRow checks that a memory set ends soon after another invoice took
// its hash, and that its timer leaves the row of that invoice alone.
func TestForeignRow(t *testing.T) {
	t.Parallel()

	held := Hold{Key: HtlcKey{Index: 1}, Deadline: 50}
	set := Entry{
		State:   InvoiceOpen,
		Memory:  true,
		Holds:   []Hold{held},
		Waiters: []Waiter{{Key: held.Key, Sub: 1}},
	}
	foreign := &Row{State: InvoiceOpen}
	fails := []Effect{DropSet{}, FailHtlc{
		Key: held.Key, Sub: 1, Why: ReasonNotFound,
	}}

	// The insert of the released set is refused, so the set ends at once.
	pay := Request{Op: OpPay, Key: HtlcKey{Index: 2}, Sub: 1}
	s, out := next(t, &Adding{Inv: set, Req: pay}, Added{
		Res: ResultRefused, Now: 5,
	})
	require.Equal(t, []Effect{
		fails[1], fails[0],
		Reply{Kind: ReplyFail, Why: ReasonNotFound},
	}, out)
	require.Equal(t, Entry{}, entryOf(t, s))

	// A timer that finds the row does not write to it.
	s, out = next(t, &Idle{Inv: set}, Tick{Now: 50})
	require.Equal(t, []Effect{Load{}}, out)
	s, out = next(t, s, Loaded{Invoice: foreign})
	require.Equal(t, fails, out)
	require.False(t, entryOf(t, s).Stale)
}

// TestUnknownInsertKeepsOtherRow checks that an insert with an unknown result
// doesn't claim a row that was there before. Such a row isn't announced again,
// and it isn't removed together with a spontaneous HTLC.
func TestUnknownInsertKeepsOtherRow(t *testing.T) {
	t.Parallel()

	var (
		add = Request{Op: OpAdd}
		pay = Request{
			Op: OpPay, Key: HtlcKey{Index: 1}, Sub: 1,
			Source: SourceSpontaneous,
		}
		known = Entry{State: InvoiceOpen, Told: InvoiceOpen}
		ended = Entry{State: InvoiceCanceled, Told: InvoiceCanceled}
		open  = &Row{State: InvoiceOpen}
		paid  = &Row{
			State: InvoiceSettled,
			Htlcs: []Htlc{{State: HtlcSettled}},
		}
	)
	cases := []struct {
		name string
		inv  Entry
		req  Request
		row  *Row
		want []Effect
	}{
		{"add, ours", Entry{}, add, open, []Effect{TellAdded{}}},
		{"add, known", known, add, open, nil},
		{"add, settled", Entry{}, add, paid, nil},
		{"add, after a removed one", ended, add, open,
			[]Effect{TellAdded{}}},
		{"pay, ours", Entry{}, pay, open, []Effect{Remove{}}},
		{"pay, known", known, pay, open, nil},
		{"pay, settled", Entry{}, pay, paid, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()

			adding := &Adding{Inv: c.inv, Req: c.req}
			s, out := next(t, adding, Added{
				Res: ResultUnknown, Now: 5,
			})
			require.Equal(t, []Effect{Reply{Kind: ReplyError}}, out)

			s, out = next(t, s, Tick{Now: 5 + testEnv.RetryMax})
			require.Equal(t, []Effect{Load{}}, out)

			_, out = next(t, s, Loaded{Invoice: c.row})
			require.Equal(t, c.want, out)
		})
	}
}

// TestDueWithoutEffect checks what an entry does if something was due, but the
// row had nothing to do. If the whole row shows that nothing is due, then the
// next timer runs on time. If not, then the entry waits before it tries again.
func TestDueWithoutEffect(t *testing.T) {
	t.Parallel()

	cancel := Request{Op: OpCancel, Due: true}
	writing := &Writing{
		Inv: Entry{State: InvoiceOpen, ExpiresAt: 5}, Req: cancel,
	}

	// A set of the AMP invoice settled, so the invoice never expires.
	held := Htlc{Key: HtlcKey{Index: 1}, State: HtlcAccepted, Deadline: 9}
	s, _ := next(t, writing, Wrote{
		Invoice: &Row{
			State: InvoiceOpen, Amp: true, Htlcs: []Htlc{held},
		},
		Done: Decision{Act: ActNone, Why: ReasonSettled},
		Now:  5,
	})
	require.False(t, entryOf(t, s).Stale)

	s, _ = next(t, writing, Wrote{
		Invoice: &Row{State: InvoiceOpen, ExpiresAt: 5},
		Done:    Decision{Act: ActNone},
		Now:     5,
	})
	require.True(t, entryOf(t, s).Stale)
}
