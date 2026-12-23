package invoices

import (
	"cmp"
	"context"
	"slices"
	"sync/atomic"
	"time"

	"github.com/lightningnetwork/lnd/invoices/invfsm"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/queue"
)

// v2EventKind is what a client event is about.
type v2EventKind uint8

const (
	// eventAdded is a new invoice.
	eventAdded v2EventKind = iota

	// eventState is a new state of an invoice.
	eventState

	// eventSet is an AMP set that settled. Its invoice stays open.
	eventSet
)

// v2Event is an event for the invoice clients.
type v2Event struct {
	kind    v2EventKind
	hash    lntypes.Hash
	invoice *Invoice

	// index is the place of the event in its series: the add index, or the
	// settle index of the invoice or the AMP set.
	index uint64
}

// openView returns an invoice as it was when it was added.
func openView(invoice *Invoice) *Invoice {
	view := *invoice
	view.State = ContractOpen
	view.Htlcs = make(map[CircuitKey]*InvoiceHTLC)
	view.AMPState = make(AMPInvoiceState)
	view.AmtPaid = 0
	view.SettleIndex = 0
	view.SettleDate = time.Time{}

	return &view
}

// tellSets tells the clients of the AMP sets that settled after an index.
func (r *registryV2) tellSets(e *v2Entry, t *v2Turn, after uint64) {
	var indexes []uint64
	for _, state := range t.row.AMPState {
		if state.SettleIndex > after {
			indexes = append(indexes, state.SettleIndex)
		}
	}
	slices.Sort(indexes)

	for _, index := range indexes {
		r.tell(&v2Event{
			kind: eventSet, hash: e.hash, invoice: t.row,
			index: index,
		})
	}
}

// tell hands an event to the queues of the clients. The clients take it from
// there at their own pace.
func (r *registryV2) tell(ev *v2Event) {
	for _, client := range r.reg.copySingleClients() {
		hash := client.invoiceRef.PayHash()
		if hash != nil && *hash == ev.hash {
			client.enqueue(ev)
		}
	}

	// The clients of all invoices hear of new and of settled ones.
	if ev.kind == eventState && ev.invoice.State != ContractSettled {
		return
	}
	for _, client := range r.reg.copyClients() {
		client.enqueue(ev)
	}
}

// enqueue adds an event to the queue of a client. A client that is gone gets
// nothing.
func (i *invoiceSubscriptionKit) enqueue(ev *v2Event) {
	select {
	case i.ntfnQueue.ChanIn() <- ev:
	case <-i.cancelChan:
	case <-i.quit:
	}
}

// newSubscriptionKit returns the parts that both kinds of clients share.
func (r *registryV2) newSubscriptionKit() invoiceSubscriptionKit {
	kit := invoiceSubscriptionKit{
		id:         atomic.AddUint32(&r.reg.nextClientID, 1),
		quit:       r.reg.quit,
		ntfnQueue:  queue.NewConcurrentQueue(20),
		cancelChan: make(chan struct{}),
	}
	kit.ntfnQueue.Start()

	return kit
}

// feed is what hands the events to one client of all invoices.
type feed struct {
	r      *registryV2
	client *InvoiceSubscription

	// adds and settles are how far the client got in each series.
	adds    invfsm.Cursor
	settles invfsm.Cursor

	// copies holds the settle indexes of the settled invoices that came in
	// the backlog of new invoices. Their live event can still follow.
	copies map[uint64]struct{}
}

// subscribeAll adds a client of all invoices.
func (r *registryV2) subscribeAll(ctx context.Context, addIndex,
	settleIndex uint64) (*InvoiceSubscription, error) {

	client := &InvoiceSubscription{
		NewInvoices:            make(chan *Invoice),
		SettledInvoices:        make(chan *Invoice),
		addIndex:               addIndex,
		settleIndex:            settleIndex,
		invoiceSubscriptionKit: r.newSubscriptionKit(),
	}
	f := &feed{
		r:       r,
		client:  client,
		adds:    invfsm.NewCursor(addIndex),
		settles: invfsm.NewCursor(settleIndex),
		copies:  make(map[uint64]struct{}),
	}

	// The live events wait in the queue until the backlog is out. So we
	// register first, and then read the store.
	r.reg.notificationClientMux.Lock()
	r.reg.notificationClients[client.id] = client
	r.reg.notificationClientMux.Unlock()

	backlog, err := f.backlog(ctx)
	if err != nil {
		client.Cancel()
		r.reg.deleteClient(client.id)

		return nil, err
	}

	r.reg.wg.Add(1)
	go func() {
		defer r.reg.wg.Done()
		defer r.reg.deleteClient(client.id)

		f.run(backlog)
	}()

	log.Infof("New invoice subscription client: id=%v", client.id)

	return client, nil
}

// backlog returns what the client missed, and moves the cursors past it.
func (f *feed) backlog(ctx context.Context) ([]*v2Event, error) {
	added, err := f.added(ctx)
	if err != nil {
		return nil, err
	}
	settled, err := f.settled(ctx)
	if err != nil {
		return nil, err
	}

	var events []*v2Event
	for _, ev := range added {
		f.adds = f.adds.Advance(ev.index)

		switch ev.invoice.State {
		case ContractOpen:

		// It also comes in the series of settled invoices, unless the
		// client asked for none of those.
		case ContractSettled:
			if f.settles.Known {
				continue
			}
			ev.kind = eventState
			f.copies[ev.invoice.SettleIndex] = struct{}{}

		// The client learns of these if they settle.
		default:
			continue
		}

		events = append(events, ev)
	}
	for _, ev := range settled {
		f.settles = f.settles.Advance(ev.index)
		events = append(events, ev)
	}

	return events, nil
}

// added returns the invoices after the cursor that were added. The store
// returns them in the order of their indexes.
func (f *feed) added(ctx context.Context) ([]*v2Event, error) {
	invoices, err := f.r.reg.idb.InvoicesAddedSince(ctx, f.adds.Last)
	if err != nil {
		return nil, err
	}

	events := make([]*v2Event, 0, len(invoices))
	for _, invoice := range invoices {
		events = append(events, &v2Event{
			kind: eventAdded, invoice: &invoice,
			index: invoice.AddIndex,
		})
	}

	return events, nil
}

// settled returns the invoices and AMP sets after the cursor that settled.
func (f *feed) settled(ctx context.Context) ([]*v2Event, error) {
	invoices, err := f.r.reg.idb.InvoicesSettledSince(ctx, f.settles.Last)
	if err != nil {
		return nil, err
	}

	events := make([]*v2Event, 0, len(invoices))
	for _, invoice := range invoices {
		events = append(events, &v2Event{
			kind: eventSet, invoice: &invoice,
			index: storedSettleIndex(&invoice),
		})
	}
	slices.SortFunc(events, func(a, b *v2Event) int {
		return cmp.Compare(a.index, b.index)
	})

	return events, nil
}

// storedSettleIndex returns the settle index of an invoice that came from
// InvoicesSettledSince. An AMP invoice comes with the HTLCs of the set that
// settled, and only one store fills in the index of the set.
func storedSettleIndex(invoice *Invoice) uint64 {
	if invoice.SettleIndex != 0 {
		return invoice.SettleIndex
	}
	for _, htlc := range invoice.Htlcs {
		if htlc.AMP != nil {
			setID := htlc.AMP.Record.SetID()

			return invoice.AMPState[setID].SettleIndex
		}
	}

	return 0
}

// run delivers the backlog, and then the live events until the client is gone.
func (f *feed) run(backlog []*v2Event) {
	for _, ev := range backlog {
		if !f.deliver(ev) {
			return
		}
	}

	for {
		select {
		case item := <-f.client.ntfnQueue.ChanOut():
			ev, ok := item.(*v2Event)
			if ok && !f.live(ev) {
				return
			}

		case <-f.client.cancelChan:
			return

		case <-f.client.quit:
			return
		}
	}
}

// live handles a live event. It returns false if the client is gone.
func (f *feed) live(ev *v2Event) bool {
	cursor, index, read := &f.settles, ev.index, f.settled
	if ev.kind == eventAdded {
		cursor, read = &f.adds, f.added
	} else if _, ok := f.copies[index]; ok {
		delete(f.copies, index)
		return true
	}

	switch cursor.Offer(index) {
	case invfsm.OfferSkip:
		return true

	// The store has the events in between. The registry may still remove
	// their rows, if it added them for an HTLC that didn't pay.
	case invfsm.OfferFill:
		events, ok := f.fill(read)
		if !ok {
			return false
		}
		for _, missed := range events {
			if missed.index >= index {
				break
			}
			if stale(missed) {
				continue
			}
			if !f.deliver(missed) {
				return false
			}
		}
	}
	*cursor = cursor.Advance(index)

	return f.deliver(ev)
}

// stale returns true if an add event that came too late has nothing to say
// anymore. If the invoice settled, then the client gets the settle event. If it
// was canceled, then there is nothing to wait for. An invoice that is being
// paid is shown as it was added.
func stale(ev *v2Event) bool {
	if ev.kind != eventAdded {
		return false
	}

	switch ev.invoice.State {
	case ContractSettled, ContractCanceled:
		return true

	case ContractOpen:

	default:
		ev.invoice = openView(ev.invoice)
	}

	return false
}

// fill reads the events after the cursor. It tries until the store answers or
// the client is gone.
func (f *feed) fill(read func(context.Context) ([]*v2Event, error)) ([]*v2Event,
	bool) {

	for attempts := 1; ; attempts++ {
		events, err := read(f.r.ctx)
		if err == nil {
			return events, true
		}

		delay := retryDelay(attempts)
		log.Errorf("Unable to read missed events of invoice client "+
			"%v, retrying in %v: %v", f.client.id, delay, err)

		select {
		case <-f.r.reg.cfg.Clock.TickAfter(delay):
		case <-f.client.cancelChan:
			return nil, false

		case <-f.client.quit:
			return nil, false
		}
	}
}

// deliver hands an event to the client. It returns false if the client is gone.
func (f *feed) deliver(ev *v2Event) bool {
	target := f.client.SettledInvoices
	if ev.kind == eventAdded {
		target = f.client.NewInvoices
	}

	select {
	case target <- ev.invoice:
		return true

	case <-f.client.cancelChan:
		return false

	case <-f.client.quit:
		return false
	}
}

// subscribeSingle adds a client of one invoice.
func (r *registryV2) subscribeSingle(ctx context.Context,
	hash lntypes.Hash) (*SingleInvoiceSubscription, error) {

	client := &SingleInvoiceSubscription{
		Updates:                make(chan *Invoice),
		invoiceRef:             InvoiceRefByHash(hash),
		invoiceSubscriptionKit: r.newSubscriptionKit(),
	}

	// As above, the live events wait until the current state is out.
	r.reg.notificationClientMux.Lock()
	r.reg.singleNotificationClients[client.id] = client
	r.reg.notificationClientMux.Unlock()

	// The invoice may not exist yet.
	var current *Invoice
	invoice, err := r.reg.idb.LookupInvoice(ctx, client.invoiceRef)
	switch {
	case err == nil:
		current = &invoice

	case !isNoInvoiceRow(err):
		client.Cancel()
		r.reg.deleteClient(client.id)

		return nil, err
	}

	r.reg.wg.Add(1)
	go func() {
		defer r.reg.wg.Done()
		defer r.reg.deleteClient(client.id)

		client.run(current)
	}()

	log.Infof("New single invoice subscription client: id=%v, ref=%v",
		client.id, client.invoiceRef)

	return client, nil
}

// run delivers the current state of the invoice if it exists, and then each
// state that is further along.
func (s *SingleInvoiceSubscription) run(current *Invoice) {
	last := current
	next := current

	// live is true once an event came out of the queue, which holds them in
	// the order of the writes. The state that we start with can be ahead
	// of the first ones.
	var live bool
	for {
		if next != nil {
			select {
			case s.Updates <- next:
			case <-s.cancelChan:
				return

			case <-s.quit:
				return
			}
			last, next = next, nil
		}

		select {
		case item := <-s.ntfnQueue.ChanOut():
			ev, ok := item.(*v2Event)
			if !ok {
				continue
			}

			// The hash can get a new invoice after the old one was
			// deleted. SQLite can give it the same add index.
			added := live && ev.kind == eventAdded
			if added || isNews(last, ev.invoice) {
				next = ev.invoice
				live = true
			}

		case <-s.cancelChan:
			return

		case <-s.quit:
			return
		}
	}
}

// isNews returns true if an invoice is further along than the last one that a
// client saw.
func isNews(last, invoice *Invoice) bool {
	switch {
	case last == nil:
		return true

	// The hash can get a new invoice after the old one was deleted.
	case last.AddIndex != invoice.AddIndex:
		return invoice.AddIndex > last.AddIndex

	case last.State != invoice.State:
		return fsmInvoiceState(invoice.State) >
			fsmInvoiceState(last.State)

	default:
		return lastSetIndex(invoice) > lastSetIndex(last)
	}
}

// lastSetIndex returns the highest settle index of the AMP sets of an invoice.
func lastSetIndex(invoice *Invoice) uint64 {
	var index uint64
	for _, state := range invoice.AMPState {
		index = max(index, state.SettleIndex)
	}

	return index
}
