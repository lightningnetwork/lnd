package invoices

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lightningnetwork/lnd/amp"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/invoices/invfsm"
	"github.com/lightningnetwork/lnd/queue"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
)

// feedStore is an invoice store for the clients. It returns fixed invoices, in
// the order that they have in the slices.
type feedStore struct {
	InvoiceDB

	added, settled []Invoice
	fails          int
}

// since returns the invoices whose index is after a given one.
func (s *feedStore) since(invoices []Invoice, index func(*Invoice) uint64,
	after uint64) ([]Invoice, error) {

	if s.fails > 0 {
		s.fails--
		return nil, errors.New("store is down")
	}

	// The first index is one. A client without an index gets nothing.
	if after == 0 {
		return nil, nil
	}

	var found []Invoice
	for _, invoice := range invoices {
		if index(&invoice) > after {
			found = append(found, invoice)
		}
	}

	return found, nil
}

// InvoicesAddedSince returns the invoices that were added after an index.
func (s *feedStore) InvoicesAddedSince(_ context.Context,
	after uint64) ([]Invoice, error) {

	return s.since(s.added, func(i *Invoice) uint64 {
		return i.AddIndex
	}, after)
}

// InvoicesSettledSince returns the invoices that settled after an index.
func (s *feedStore) InvoicesSettledSince(_ context.Context,
	after uint64) ([]Invoice, error) {

	return s.since(s.settled, storedSettleIndex, after)
}

// feedEvent is what a client got.
type feedEvent struct {
	settled bool
	index   uint64
	state   ContractState
}

// startFeed starts a client that knows of the events up to the two indexes. It
// returns the queue for the live events, and what the client gets.
func startFeed(t *testing.T, db *feedStore, adds,
	settles uint64) (*feed, *[]feedEvent) {

	quit := make(chan struct{})
	reg := &InvoiceRegistry{
		cfg:  &RegistryConfig{Clock: clock.NewDefaultClock()},
		idb:  db,
		quit: quit,
	}
	client := &InvoiceSubscription{
		NewInvoices:     make(chan *Invoice),
		SettledInvoices: make(chan *Invoice),
		invoiceSubscriptionKit: invoiceSubscriptionKit{
			quit:       quit,
			ntfnQueue:  queue.NewConcurrentQueue(20),
			cancelChan: make(chan struct{}),
		},
	}
	client.ntfnQueue.Start()

	f := &feed{
		r:       &registryV2{reg: reg, ctx: t.Context()},
		client:  client,
		adds:    invfsm.NewCursor(adds),
		settles: invfsm.NewCursor(settles),
		copies:  make(map[uint64]struct{}),
	}
	backlog, err := f.backlog(t.Context())
	require.NoError(t, err)

	var got []feedEvent
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.run(backlog)
	}()
	go func() {
		for {
			select {
			case i := <-client.NewInvoices:
				got = append(got, feedEvent{
					index: i.AddIndex, state: i.State,
				})

			case i := <-client.SettledInvoices:
				got = append(got, feedEvent{
					settled: true, state: i.State,
					index: storedSettleIndex(i),
				})

			case <-quit:
				return
			}
		}
	}()
	t.Cleanup(func() {
		close(quit)
		<-done
		client.ntfnQueue.Stop()
	})

	return f, &got
}

// TestFeedFill checks what a client gets if a live event follows on events that
// it never got. The invoice in between can have moved on in the meantime.
func TestFeedFill(t *testing.T) {
	t.Parallel()

	const last, missed, live = 4, 5, 6
	open := feedEvent{index: missed, state: ContractOpen}

	tests := []struct {
		state ContractState
		want  []feedEvent
	}{
		{state: ContractOpen, want: []feedEvent{open}},

		// A client can wait for the invoice to be paid. So it gets the
		// invoice as it was when it was added.
		{state: ContractAccepted, want: []feedEvent{open}},
		{state: ContractPendingSettle, want: []feedEvent{open}},

		// The other series has the settled ones.
		{state: ContractSettled},
		{state: ContractCanceled},
	}

	for _, test := range tests {
		t.Run(test.state.String(), func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				db := &feedStore{}
				f, got := startFeed(t, db, last, 1)

				// The first read of the store fails.
				db.fails = 1
				db.added = []Invoice{
					{AddIndex: missed, State: test.state},
					{AddIndex: live},
				}
				f.client.enqueue(&v2Event{
					kind: eventAdded, index: live,
					invoice: &db.added[1],
				})
				time.Sleep(time.Minute)

				// An event that comes twice is dropped.
				for _, index := range []uint64{missed, live} {
					f.client.enqueue(&v2Event{
						kind: eventAdded, index: index,
						invoice: &Invoice{
							AddIndex: index,
						},
					})
				}
				synctest.Wait()

				require.Equal(t, append(test.want, feedEvent{
					index: live, state: ContractOpen,
				}), *got)
			})
		})
	}
}

// TestFeedBacklog checks what a client gets that comes back.
func TestFeedBacklog(t *testing.T) {
	t.Parallel()

	setID := SetID{3}
	set := Invoice{
		AddIndex: 2, State: ContractOpen,
		AMPState: AMPInvoiceState{setID: {SettleIndex: 2}},
		Htlcs: map[CircuitKey]*InvoiceHTLC{{}: {
			AMP: &InvoiceHtlcAMPData{
				Record: *record.NewAMP(amp.Share{}, setID, 0),
			},
		}},
	}
	paid := Invoice{AddIndex: 3, SettleIndex: 3, State: ContractSettled}
	db := func() *feedStore {
		return &feedStore{
			added: []Invoice{
				set, paid,
				{AddIndex: 4, State: ContractAccepted},
				{AddIndex: 5, State: ContractCanceled},
				{AddIndex: 6},
			},

			// The SQL stores return the AMP sets last.
			settled: []Invoice{paid, set},
		}
	}

	t.Run("no settle index", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, got := startFeed(t, db(), 1, 0)
			synctest.Wait()

			// Without a settle index, a settled invoice comes with
			// the new ones, but on the channel of the settled ones.
			require.Equal(t, []feedEvent{
				{index: 2},
				{settled: true, index: 3,
					state: ContractSettled},
				{index: 6},
			}, *got)
		})
	})

	t.Run("live copy", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			f, got := startFeed(t, db(), 1, 0)
			synctest.Wait()
			before := len(*got)

			// The invoice settled while the client came, so its
			// event is in the queue too.
			f.client.enqueue(&v2Event{
				kind: eventState, index: 3, invoice: &paid,
			})
			synctest.Wait()
			require.Len(t, *got, before)
			require.Empty(t, f.copies)
		})
	})

	// The events have to come in order, or the cursor would skip some.
	t.Run("settle index", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			_, got := startFeed(t, db(), 6, 1)
			synctest.Wait()

			require.Equal(t, []feedEvent{
				{settled: true, index: 2},
				{settled: true, index: 3,
					state: ContractSettled},
			}, *got)
		})
	})
}

// TestIsNews checks which events a client of one invoice gets.
func TestIsNews(t *testing.T) {
	t.Parallel()

	paid := &Invoice{AddIndex: 2, AMPState: AMPInvoiceState{
		{1}: {SettleIndex: 4}, {2}: {SettleIndex: 7},
	}}
	tests := []struct {
		name      string
		last, now *Invoice
		want      bool
	}{
		{"first", nil, &Invoice{}, true},
		{"same", &Invoice{AddIndex: 2}, &Invoice{AddIndex: 2}, false},
		{"new row", &Invoice{AddIndex: 2, State: ContractCanceled},
			&Invoice{AddIndex: 3}, true},
		{"old row", &Invoice{AddIndex: 3},
			&Invoice{AddIndex: 2, State: ContractCanceled}, false},
		{"further", &Invoice{State: ContractAccepted},
			&Invoice{State: ContractPendingSettle}, true},
		{"behind", &Invoice{State: ContractSettled},
			&Invoice{State: ContractAccepted}, false},
		{"set", &Invoice{AddIndex: 2}, paid, true},
		{"same sets", paid, paid, false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, test.want, isNews(test.last, test.now))
		})
	}
}

// TestOpenView checks that an add event shows nothing of what came after the
// add, also if the registry only saw the row later.
func TestOpenView(t *testing.T) {
	t.Parallel()

	invoice := &Invoice{
		AddIndex: 3, Memo: []byte("memo"), State: ContractSettled,
		SettleIndex: 4, SettleDate: time.Unix(5, 0), AmtPaid: 6,
		Htlcs:    map[CircuitKey]*InvoiceHTLC{{}: {}},
		AMPState: AMPInvoiceState{{}: {}},
	}
	view := openView(invoice)
	require.Equal(t, &Invoice{
		AddIndex: 3, Memo: []byte("memo"),
		Htlcs:    map[CircuitKey]*InvoiceHTLC{},
		AMPState: AMPInvoiceState{},
	}, view)

	// The clients share the invoice.
	require.Equal(t, ContractSettled, invoice.State)
	require.Len(t, invoice.Htlcs, 1)
}
