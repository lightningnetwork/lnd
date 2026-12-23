package invoices

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/fn/v2"
	fsm "github.com/lightningnetwork/lnd/invoices/bolt12fsm"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/queue"
	"github.com/lightningnetwork/lnd/record"
)

var (
	// ErrInvoiceExpiryTooSoon is returned when an invoice is attempted to
	// be accepted or settled with not enough blocks remaining.
	ErrInvoiceExpiryTooSoon = errors.New("invoice expiry too soon")

	// ErrInvoiceAmountTooLow is returned  when an invoice is attempted to
	// be accepted or settled with an amount that is too low.
	ErrInvoiceAmountTooLow = errors.New(
		"paid amount less than invoice amount",
	)

	// ErrShuttingDown is returned when an operation failed because the
	// invoice registry is shutting down.
	ErrShuttingDown = errors.New("invoice registry shutting down")
)

const (
	// DefaultHtlcHoldDuration defines the default for how long mpp htlcs
	// are held while waiting for the other set members to arrive.
	DefaultHtlcHoldDuration = 120 * time.Second
)

// RegistryConfig contains the configuration parameters for invoice registry.
type RegistryConfig struct {
	// FinalCltvRejectDelta defines the number of blocks before the expiry
	// of the htlc where we no longer settle it as an exit hop and instead
	// cancel it back. Normally this value should be lower than the cltv
	// expiry of any invoice we create and the code effectuating this should
	// not be hit.
	FinalCltvRejectDelta int32

	// HtlcHoldDuration defines for how long mpp htlcs are held while
	// waiting for the other set members to arrive.
	HtlcHoldDuration time.Duration

	// Clock holds the clock implementation that is used to provide
	// Now() and TickAfter() and is useful to stub out the clock functions
	// during testing.
	Clock clock.Clock

	// AcceptKeySend indicates whether we want to accept spontaneous key
	// send payments.
	AcceptKeySend bool

	// AcceptAMP indicates whether we want to accept spontaneous AMP
	// payments.
	AcceptAMP bool

	// GcCanceledInvoicesOnStartup if set, we'll attempt to garbage collect
	// all canceled invoices upon start.
	GcCanceledInvoicesOnStartup bool

	// GcCanceledInvoicesOnTheFly if set, we'll garbage collect all newly
	// canceled invoices on the fly.
	GcCanceledInvoicesOnTheFly bool

	// KeysendHoldTime indicates for how long we want to accept and hold
	// spontaneous keysend payments.
	KeysendHoldTime time.Duration

	// HtlcInterceptor is an interface that allows the invoice registry to
	// let clients intercept invoices before they are settled.
	HtlcInterceptor HtlcInterceptor

	// FinalHtlcSource supplies final outcomes for ordinary invoices after
	// their preimages were released, including missed live notifications.
	FinalHtlcSource FinalHtlcSource

	// SettleReconcileInterval retries pending outcome discovery. Zero
	// uses DefaultSettleReconcileInterval, and idle passes skip scans.
	SettleReconcileInterval time.Duration

	// Bolt12Reconstructor rebuilds BOLT 12 invoices from the invoice
	// envelopes of their HTLCs. When nil, the registry rebuilds no
	// invoice.
	Bolt12Reconstructor Bolt12Reconstructor

	// RegistryV2 selects the second implementation of the registry, which
	// is described in docs/invoice_registry_core.md.
	RegistryV2 bool
}

// htlcReleaseEvent describes an htlc auto-release event. It is used to release
// mpp htlcs for which the complete set didn't arrive in time.
type htlcReleaseEvent struct {
	// invoiceRef identifiers the invoice this htlc belongs to.
	invoiceRef InvoiceRef

	// key is the circuit key of the htlc to release.
	key CircuitKey

	// releaseTime is the time at which to release the htlc.
	releaseTime time.Time

	// attempts is the number of times that the release failed.
	attempts int
}

const (
	// htlcReleaseRetryMin is the delay before the first retry of an htlc
	// release that failed.
	htlcReleaseRetryMin = time.Second

	// htlcReleaseRetryMax bounds the delay between two retries of an htlc
	// release.
	htlcReleaseRetryMax = time.Minute
)

// errHtlcNotOnInvoice is returned when the invoice that an htlc release
// refers to does not hold the htlc. A retry cannot change that.
var errHtlcNotOnInvoice = errors.New("htlc not found on invoice")

// retryRelease tells whether a release that failed with err can succeed
// when it is tried again. Only store errors can: an invoice that does not
// hold the htlc will not hold it later either.
func retryRelease(err error) bool {
	return !errors.Is(err, errHtlcNotOnInvoice)
}

// retryDelay returns the delay before the next try of a release that failed
// the given number of times. It doubles with each failure, up to
// htlcReleaseRetryMax.
func retryDelay(attempts int) time.Duration {
	delay := htlcReleaseRetryMin
	for range attempts - 1 {
		if delay >= htlcReleaseRetryMax/2 {
			return htlcReleaseRetryMax
		}
		delay *= 2
	}

	return delay
}

// Less is used to order PriorityQueueItem's by their release time such that
// items with the older release time are at the top of the queue.
//
// NOTE: Part of the queue.PriorityQueueItem interface.
func (r *htlcReleaseEvent) Less(other queue.PriorityQueueItem) bool {
	return r.releaseTime.Before(other.(*htlcReleaseEvent).releaseTime)
}

// InvoiceRegistry is a central registry of all the outstanding invoices
// created by the daemon. The registry is a thin wrapper around a map in order
// to ensure that all updates/reads are thread safe.
type InvoiceRegistry struct {
	started atomic.Bool
	stopped atomic.Bool

	sync.RWMutex

	nextClientID uint32 // must be used atomically

	idb InvoiceDB

	// cfg contains the registry's configuration parameters.
	cfg *RegistryConfig

	// notificationClientMux locks notificationClients and
	// singleNotificationClients. Using a separate mutex for these maps is
	// necessary to avoid deadlocks in the registry when processing invoice
	// events.
	notificationClientMux sync.RWMutex

	notificationClients map[uint32]*InvoiceSubscription

	// TODO(yy): use map[lntypes.Hash]*SingleInvoiceSubscription for better
	// performance.
	singleNotificationClients map[uint32]*SingleInvoiceSubscription

	// invoiceEvents is a single channel over which invoice updates are
	// carried.
	invoiceEvents chan *invoiceEvent

	// hodlSubscriptionsMux locks the hodlSubscriptions and
	// hodlReverseSubscriptions. Using a separate mutex for these maps is
	// necessary to avoid deadlocks in the registry when processing invoice
	// events.
	hodlSubscriptionsMux sync.RWMutex

	// hodlSubscriptions is a map from a circuit key to a list of
	// subscribers. It is used for efficient notification of links.
	hodlSubscriptions map[CircuitKey]map[chan<- interface{}]struct{}

	// reverseSubscriptions tracks circuit keys subscribed to per
	// subscriber. This is used to unsubscribe from all hashes efficiently.
	hodlReverseSubscriptions map[chan<- interface{}]map[CircuitKey]struct{}

	// hodlWatches holds the htlcs that NotifyExitHopHtlc is processing for
	// a caller with a notification channel. The value is the first
	// resolution that came for the htlc while it had no subscriber, or nil.
	// The MPP timer cancels htlcs without the registry lock, so it can
	// resolve an htlc after NotifyExitHopHtlc read it as accepted and
	// before it subscribed the caller. The subscription then hands that
	// resolution to the caller instead of losing it. It is protected by
	// hodlSubscriptionsMux.
	hodlWatches map[CircuitKey]HtlcResolution

	// htlcAutoReleaseChan contains the new htlcs that need to be
	// auto-released.
	htlcAutoReleaseChan chan *htlcReleaseEvent

	expiryWatcher *InvoiceExpiryWatcher

	// pendingSettles maps ordinary pending circuits to their invoice hash.
	// The registry lock protects it through preimage release/finalization.
	pendingSettles map[CircuitKey]lntypes.Hash

	// bolt12SetsMtx protects bolt12Sets, bolt12SetsStopped and
	// bolt12SetSeq. It is held only to find, add or remove a set actor,
	// never across a message to one. A caller that takes both takes the
	// registry lock first. See bolt12_set_actor.go.
	bolt12SetsMtx sync.Mutex

	// bolt12Sets maps the payment hash of a rebuilt BOLT 12 invoice
	// without a row to the actor that owns its memory set: the invoice
	// and its HTLC set. A payment hash never has both an invoice row and
	// a memory set, because the actor deletes the set in the same step
	// that writes the row.
	bolt12Sets map[lntypes.Hash]*bolt12SetActor

	// bolt12SetsStopped is set by Stop. No set actor starts after it.
	bolt12SetsStopped bool

	// bolt12SetSeq numbers the set actors, so that each has its own id.
	bolt12SetSeq uint64

	// beforeHodlSubscribe, when set, runs right before NotifyExitHopHtlc
	// subscribes the caller to the resolution of a held htlc. Only the
	// tests set it.
	beforeHodlSubscribe func(CircuitKey)

	// v2 is the second implementation of the registry. If it is set, then
	// it does all the work.
	v2 *registryV2

	wg   sync.WaitGroup
	quit chan struct{}
}

// NewRegistry creates a new invoice registry. The invoice registry
// wraps the persistent on-disk invoice storage with an additional in-memory
// layer. The in-memory layer is in place such that debug invoices can be added
// which are volatile yet available system wide within the daemon.
func NewRegistry(idb InvoiceDB, expiryWatcher *InvoiceExpiryWatcher,
	cfg *RegistryConfig) *InvoiceRegistry {

	notificationClients := make(map[uint32]*InvoiceSubscription)
	singleNotificationClients := make(map[uint32]*SingleInvoiceSubscription)
	registry := &InvoiceRegistry{
		idb:                       idb,
		notificationClients:       notificationClients,
		singleNotificationClients: singleNotificationClients,
		invoiceEvents:             make(chan *invoiceEvent, 100),
		hodlSubscriptions: make(
			map[CircuitKey]map[chan<- interface{}]struct{},
		),
		hodlReverseSubscriptions: make(
			map[chan<- interface{}]map[CircuitKey]struct{},
		),
		hodlWatches:         make(map[CircuitKey]HtlcResolution),
		cfg:                 cfg,
		htlcAutoReleaseChan: make(chan *htlcReleaseEvent),
		bolt12Sets:          make(map[lntypes.Hash]*bolt12SetActor),
		expiryWatcher:       expiryWatcher,
		pendingSettles:      make(map[CircuitKey]lntypes.Hash),
		quit:                make(chan struct{}),
	}
	if cfg.RegistryV2 {
		registry.v2 = newRegistryV2(registry)
	}

	return registry
}

// scanInvoicesOnStart will scan all invoices on start and add active invoices
// to the invoice expiry watcher while also attempting to delete all canceled
// invoices. It also restores ordinary HTLCs awaiting their final outcomes.
func (i *InvoiceRegistry) scanInvoicesOnStart(ctx context.Context) error {
	pendingInvoices, err := i.idb.FetchPendingInvoices(ctx)
	if err != nil {
		return err
	}

	// Parent state alone misses duplicate payments whose invoice was
	// already settled before a later HTLC awaited its final outcome.
	pendingSettle, err := i.idb.FetchPendingSettleInvoices(ctx)
	if err != nil {
		return err
	}
	if err := i.startSettleFinalizer(ctx, pendingSettle); err != nil {
		return err
	}

	var pending []invoiceExpiry
	for paymentHash, invoice := range pendingInvoices {
		expiryRef := makeInvoiceExpiry(paymentHash, &invoice)
		if expiryRef != nil {
			pending = append(pending, expiryRef)
		}
	}

	log.Debugf("Adding %d pending invoices to the expiry watcher",
		len(pending))
	i.expiryWatcher.AddInvoices(pending...)

	if i.cfg.GcCanceledInvoicesOnStartup {
		log.Infof("Deleting canceled invoices")
		err = i.idb.DeleteCanceledInvoices(ctx)
		if err != nil {
			log.Warnf("Deleting canceled invoices failed: %v", err)
			return err
		}
	}

	return nil
}

// Start starts the registry and all goroutines it needs to carry out its task.
func (i *InvoiceRegistry) Start() error {
	var err error

	log.Info("InvoiceRegistry starting...")

	if i.started.Swap(true) {
		return fmt.Errorf("InvoiceRegistry started more than once")
	}
	if i.v2 != nil {
		err := i.v2.start(context.Background())
		if err != nil {
			_ = i.Stop()
		}

		return err
	}

	// Start InvoiceExpiryWatcher and prepopulate it with existing
	// active invoices.
	err = i.expiryWatcher.Start(
		func(hash lntypes.Hash, force bool) error {
			return i.cancelInvoiceImpl(
				context.Background(), hash, force,
			)
		})
	if err != nil {
		return err
	}

	i.wg.Add(1)
	go i.invoiceEventLoop()

	// Now scan all pending and removable invoices to the expiry
	// watcher or delete them.
	err = i.scanInvoicesOnStart(context.Background())
	if err != nil {
		_ = i.Stop()
	}

	log.Debug("InvoiceRegistry started")

	return err
}

// Stop signals the registry for a graceful shutdown.
func (i *InvoiceRegistry) Stop() error {
	log.Info("InvoiceRegistry shutting down...")

	if i.stopped.Swap(true) {
		return fmt.Errorf("InvoiceRegistry stopped more than once")
	}

	log.Info("InvoiceRegistry shutting down...")
	defer log.Debug("InvoiceRegistry shutdown complete")

	var err error
	if i.expiryWatcher == nil {
		err = fmt.Errorf("InvoiceRegistry expiryWatcher is not " +
			"initialized")
	} else {
		i.expiryWatcher.Stop()
	}

	close(i.quit)
	if i.v2 != nil {
		i.v2.cancel()
	}

	i.wg.Wait()

	if i.v2 != nil {
		i.v2.stop()
	}
	i.stopBolt12Sets()

	log.Debug("InvoiceRegistry shutdown complete")

	return err
}

// invoiceEvent represents a new event that has modified on invoice on disk.
// Only two event types are currently supported: newly created invoices, and
// instance where invoices are settled.
type invoiceEvent struct {
	hash    lntypes.Hash
	invoice *Invoice
	setID   *[32]byte
}

// tickAt returns a channel that ticks at the specified time. If the time has
// already passed, it will tick immediately.
//
// See clock.Clock.TickAt for deadline scheduling semantics.
func (i *InvoiceRegistry) tickAt(t time.Time) <-chan time.Time {
	return i.cfg.Clock.TickAt(t)
}

// invoiceEventLoop is the dedicated goroutine responsible for accepting
// new notification subscriptions, cancelling old subscriptions, and
// dispatching new invoice events.
func (i *InvoiceRegistry) invoiceEventLoop() {
	defer i.wg.Done()

	// Set up a heap for htlc auto-releases.
	autoReleaseHeap := &queue.PriorityQueue{}

	for {
		// If there is something to release, set up a release tick
		// channel.
		var nextReleaseTick <-chan time.Time
		if autoReleaseHeap.Len() > 0 {
			head := autoReleaseHeap.Top().(*htlcReleaseEvent)
			nextReleaseTick = i.tickAt(head.releaseTime)
		}

		select {
		// A sub-systems has just modified the invoice state, so we'll
		// dispatch notifications to all registered clients.
		case event := <-i.invoiceEvents:
			// For backwards compatibility, do not notify all
			// invoice subscribers of cancel and accept events.
			state := event.invoice.State
			if state != ContractCanceled &&
				state != ContractAccepted &&
				state != ContractPendingSettle {

				i.dispatchToClients(event)
			}
			i.dispatchToSingleClients(event)

		// A new htlc came in for auto-release.
		case event := <-i.htlcAutoReleaseChan:
			log.Debugf("Scheduling auto-release for htlc: "+
				"ref=%v, key=%v at %v",
				event.invoiceRef, event.key, event.releaseTime)

			// We use an independent timer for every htlc rather
			// than a set timer that is reset with every htlc coming
			// in. Otherwise the sender could keep resetting the
			// timer until the broadcast window is entered and our
			// channel is force closed.
			autoReleaseHeap.Push(event)

		// The htlc at the top of the heap needs to be auto-released.
		case <-nextReleaseTick:
			event := autoReleaseHeap.Pop().(*htlcReleaseEvent)
			err := i.cancelSingleHtlc(
				event.invoiceRef, event.key, ResultMppTimeout,
			)
			if err == nil {
				continue
			}

			if !retryRelease(err) {
				log.Errorf("HTLC timer of %v on invoice %v: %v",
					event.key, event.invoiceRef, err)

				continue
			}

			// The htlc stays accepted in the invoice until the
			// cancel is written, and its link learns nothing
			// until then. Without a retry it would be held until
			// its expiry. Failing it back without the write is not
			// an option either: a later htlc could complete the
			// set and settle the invoice with it. So the release
			// is tried again after a bounded backoff. A retry
			// after the htlc was resolved in another way does
			// nothing.
			event.attempts++
			event.releaseTime = i.cfg.Clock.Now().Add(
				retryDelay(event.attempts),
			)
			log.Errorf("HTLC timer of %v on invoice %v: %v, "+
				"retrying at %v", event.key, event.invoiceRef,
				err, event.releaseTime)

			autoReleaseHeap.Push(event)

		case <-i.quit:
			return
		}
	}
}

// dispatchToSingleClients passes the supplied event to all notification
// clients that subscribed to all the invoice this event applies to.
func (i *InvoiceRegistry) dispatchToSingleClients(event *invoiceEvent) {
	// Dispatch to single invoice subscribers.
	clients := i.copySingleClients()
	for _, client := range clients {
		payHash := client.invoiceRef.PayHash()

		if payHash == nil || *payHash != event.hash {
			continue
		}

		select {
		case <-client.backlogDelivered:
			// We won't deliver any events until the backlog has
			// went through first.
		case <-i.quit:
			return
		}

		client.notify(event)
	}
}

// dispatchToClients passes the supplied event to all notification clients that
// subscribed to all invoices. Add and settle indices are used to make sure
// that clients don't receive duplicate or unwanted events.
func (i *InvoiceRegistry) dispatchToClients(event *invoiceEvent) {
	invoice := event.invoice

	clients := i.copyClients()
	for clientID, client := range clients {
		// We won't deliver any events until the backlog has been
		// processed. This must come before the index checks below, as
		// the backlog advances the indices of the client to those it
		// delivered.
		select {
		case <-client.backlogDelivered:
		case <-i.quit:
			return
		}

		// Before we dispatch this event, we'll check
		// to ensure that this client hasn't already
		// received this notification in order to
		// ensure we don't duplicate any events.

		// TODO(joostjager): Refactor switches.
		state := event.invoice.State
		switch {
		// If we've already sent this settle event to
		// the client, then we can skip this.
		case state == ContractSettled &&
			client.settleIndex >= invoice.SettleIndex:
			continue

		// Similarly, if we've already sent this add to
		// the client then we can skip this one, but only if this isn't
		// an AMP invoice. AMP invoices always remain in the settle
		// state as a base invoice.
		case event.setID == nil && state == ContractOpen &&
			client.addIndex >= invoice.AddIndex:
			continue

		// These two states should never happen, but we
		// log them just in case so we can detect this
		// instance.
		case state == ContractOpen &&
			client.addIndex+1 != invoice.AddIndex:
			log.Warnf("client=%v for invoice "+
				"notifications missed an update, "+
				"add_index=%v, new add event index=%v",
				clientID, client.addIndex,
				invoice.AddIndex)

		case state == ContractSettled &&
			client.settleIndex+1 != invoice.SettleIndex:
			log.Warnf("client=%v for invoice "+
				"notifications missed an update, "+
				"settle_index=%v, new settle event index=%v",
				clientID, client.settleIndex,
				invoice.SettleIndex)
		}

		err := client.notify(&invoiceEvent{
			invoice: invoice,
			setID:   event.setID,
		})
		if err != nil {
			log.Errorf("Failed dispatching to client: %v", err)
			return
		}

		// Each time we send a notification to a client, we'll record
		// the latest add/settle index it has. We'll use this to ensure
		// we don't send a notification twice, which can happen if a new
		// event is added while we're catching up a new client.
		invState := event.invoice.State
		switch {
		case invState == ContractSettled:
			client.settleIndex = invoice.SettleIndex

		case invState == ContractOpen && event.setID == nil:
			client.addIndex = invoice.AddIndex

		// If this is an AMP invoice, then we'll need to use the set ID
		// to keep track of the settle index of the client. AMP
		// invoices never go to the open state, but if a setID is
		// passed, then we know it was just settled and will track the
		// highest settle index so far.
		case invState == ContractOpen && event.setID != nil:
			setID := *event.setID
			client.settleIndex = invoice.AMPState[setID].SettleIndex

		default:
			log.Errorf("unexpected invoice state: %v",
				event.invoice.State)
		}
	}
}

// deliverBacklogEvents will attempts to query the invoice database for any
// notifications that the client has missed since it reconnected last.
func (i *InvoiceRegistry) deliverBacklogEvents(ctx context.Context,
	client *InvoiceSubscription) error {

	log.Debugf("Collecting added invoices since %v for client %v",
		client.addIndex, client.id)

	addEvents, err := i.idb.InvoicesAddedSince(ctx, client.addIndex)
	if err != nil {
		return err
	}

	log.Debugf("Collecting settled invoices since %v for client %v",
		client.settleIndex, client.id)

	settleEvents, err := i.idb.InvoicesSettledSince(ctx, client.settleIndex)
	if err != nil {
		return err
	}

	log.Debugf("Delivering %d added invoices and %d settled invoices "+
		"for client %v", len(addEvents), len(settleEvents), client.id)

	// A live event for an invoice that is part of the backlog may already
	// be waiting for the backlog to finish, as the client is registered
	// before the database is read. Advance the indices of the client to
	// the last events we deliver, so that dispatchToClients skips those
	// events instead of delivering them a second time. The indices are
	// only read by the dispatcher once backlogDelivered is closed. The
	// backlog of added invoices holds invoices in any state, but only
	// open and settled ones are forwarded to the client. We don't advance
	// past the others, so that a live add event for them is still
	// delivered.
	for _, addEvent := range addEvents {
		if addEvent.State != ContractOpen &&
			addEvent.State != ContractSettled {

			continue
		}

		client.addIndex = max(client.addIndex, addEvent.AddIndex)
	}
	for _, settleEvent := range settleEvents {
		client.settleIndex = max(
			client.settleIndex, settleEvent.SettleIndex,
		)
	}

	// If we have any to deliver, then we'll append them to the end of the
	// notification queue in order to catch up the client before delivering
	// any new notifications.
	for _, addEvent := range addEvents {
		// We re-bind the loop variable to ensure we don't hold onto
		// the loop reference causing is to point to the same item.

		select {
		case client.ntfnQueue.ChanIn() <- &invoiceEvent{
			invoice: &addEvent,
		}:
		case <-i.quit:
			return ErrShuttingDown
		}
	}

	for _, settleEvent := range settleEvents {
		// We re-bind the loop variable to ensure we don't hold onto
		// the loop reference causing is to point to the same item.

		select {
		case client.ntfnQueue.ChanIn() <- &invoiceEvent{
			invoice: &settleEvent,
		}:
		case <-i.quit:
			return ErrShuttingDown
		}
	}

	return nil
}

// deliverSingleBacklogEvents will attempt to query the invoice database to
// retrieve the current invoice state and deliver this to the subscriber. Single
// invoice subscribers will always receive the current state right after
// subscribing. Only in case the invoice does not yet exist, nothing is sent
// yet.
func (i *InvoiceRegistry) deliverSingleBacklogEvents(ctx context.Context,
	client *SingleInvoiceSubscription) error {

	invoice, err := i.idb.LookupInvoice(ctx, client.invoiceRef)

	// It is possible that the invoice does not exist yet, but the client is
	// already watching it in anticipation.
	isNotFound := errors.Is(err, ErrInvoiceNotFound)
	isNotCreated := errors.Is(err, ErrNoInvoicesCreated)
	if isNotFound || isNotCreated {
		return nil
	}
	if err != nil {
		return err
	}

	payHash := client.invoiceRef.PayHash()
	if payHash == nil {
		return nil
	}

	err = client.notify(&invoiceEvent{
		hash:    *payHash,
		invoice: &invoice,
	})
	if err != nil {
		return err
	}

	log.Debugf("Client(id=%v) delivered single backlog event: payHash=%v",
		client.id, payHash)

	return nil
}

// AddInvoice adds a regular invoice for the specified amount, identified by
// the passed preimage. Additionally, any memo or receipt data provided will
// also be stored on-disk. Once this invoice is added, subsystems within the
// daemon add/forward HTLCs are able to obtain the proper preimage required for
// redemption in the case that we're the final destination. We also return the
// addIndex of the newly created invoice which monotonically increases for each
// new invoice added.  A side effect of this function is that it also sets
// AddIndex on the invoice argument.
func (i *InvoiceRegistry) AddInvoice(ctx context.Context, invoice *Invoice,
	paymentHash lntypes.Hash) (uint64, error) {

	if i.v2 != nil {
		return i.v2.addInvoice(ctx, invoice, paymentHash)
	}

	i.Lock()

	ref := InvoiceRefByHash(paymentHash)
	log.Debugf("Invoice%v: added with terms %v", ref, invoice.Terms)

	// An open BOLT 12 memory set has no row yet, but it holds the hash. A
	// row of another invoice would end the set, so the newcomer fails, as
	// it does against a row.
	if i.bolt12SetRefusesAdd(paymentHash) {
		i.Unlock()
		return 0, ErrDuplicateInvoice
	}

	addIndex, err := i.idb.AddInvoice(ctx, invoice, paymentHash)
	if err != nil {
		i.Unlock()
		return 0, err
	}

	// Now that we've added the invoice, we'll send dispatch a message to
	// notify the clients of this new invoice.
	i.notifyClients(paymentHash, invoice, nil)
	i.Unlock()

	// InvoiceExpiryWatcher.AddInvoice must not be locked by InvoiceRegistry
	// to avoid deadlock when a new invoice is added while an other is being
	// canceled.
	invoiceExpiryRef := makeInvoiceExpiry(paymentHash, invoice)
	if invoiceExpiryRef != nil {
		i.expiryWatcher.AddInvoices(invoiceExpiryRef)
	}

	return addIndex, nil
}

// LookupInvoice looks up an invoice by its payment hash (R-Hash), if found
// then we're able to pull the funds pending within an HTLC.
//
// TODO(roasbeef): ignore if settled?
func (i *InvoiceRegistry) LookupInvoice(ctx context.Context,
	rHash lntypes.Hash) (Invoice, error) {

	// We'll check the database to see if there's an existing matching
	// invoice.
	ref := InvoiceRefByHash(rHash)
	return i.idb.LookupInvoice(ctx, ref)
}

// LookupInvoiceByRef looks up an invoice by the given reference, if found
// then we're able to pull the funds pending within an HTLC.
func (i *InvoiceRegistry) LookupInvoiceByRef(ctx context.Context,
	ref InvoiceRef) (Invoice, error) {

	return i.idb.LookupInvoice(ctx, ref)
}

// LookupAMPHtlcPreimage returns the child preimage of a settled AMP HTLC that
// pays to the given hash within the given set. Unlike NotifyExitHopHtlc, this
// is a pure read without any side effects on the invoice. False is returned
// if no matching settled HTLC is found.
func (i *InvoiceRegistry) LookupAMPHtlcPreimage(ctx context.Context,
	setID [32]byte, hash lntypes.Hash) (lntypes.Preimage, bool, error) {

	invoice, err := i.idb.LookupInvoice(
		ctx, InvoiceRefBySetIDFiltered(setID),
	)
	switch {
	case errors.Is(err, ErrInvoiceNotFound) ||
		errors.Is(err, ErrNoInvoicesCreated):

		return lntypes.Preimage{}, false, nil

	case err != nil:
		return lntypes.Preimage{}, false, err
	}

	settled := invoice.HTLCSet(&setID, HtlcStateSettled)
	for _, htlc := range settled {
		if htlc.AMP == nil || htlc.AMP.Hash != hash {
			continue
		}

		if htlc.AMP.Preimage == nil {
			return lntypes.Preimage{}, false, ErrHTLCPreimageMissing
		}

		preimage := *htlc.AMP.Preimage
		if !preimage.Matches(hash) {
			return lntypes.Preimage{}, false,
				ErrHTLCPreimageMismatch
		}

		return preimage, true, nil
	}

	return lntypes.Preimage{}, false, nil
}

// ResolveExitHopHtlcAtExpiry atomically resolves the race between invoice
// settlement and an on-chain resolver abandoning an expired exit-hop HTLC. If
// the registry already released the HTLC's preimage, it is returned. Otherwise
// an accepted HTLC is canceled before the method returns, so a later invoice
// settlement cannot count it as paid. For AMP, this also prevents release of
// the canceled HTLC's child preimage.
func (i *InvoiceRegistry) ResolveExitHopHtlcAtExpiry(ctx context.Context,
	hash lntypes.Hash, setID *[32]byte, key CircuitKey) (
	lntypes.Preimage, bool, error) {

	if i.v2 != nil {
		return i.v2.resolveAtExpiry(ctx, hash, setID, key)
	}

	i.Lock()
	defer i.Unlock()

	invoiceRef := InvoiceRefByHash(hash)
	setIDHint := (*SetID)(nil)
	if setID != nil {
		invoiceRef = InvoiceRefBySetIDFiltered(*setID)
		setIDHint = (*SetID)(setID)
	}

	var (
		preimage        lntypes.Preimage
		preimageFound   bool
		canceledKeys    map[CircuitKey]struct{}
		invoiceCanceled bool
	)

	updateInvoice := func(invoice *Invoice) (*InvoiceUpdateDesc, error) {
		// Reset closure outputs on each attempt in case the underlying
		// SQL transaction retries after a serialization conflict.
		preimage = lntypes.Preimage{}
		preimageFound = false
		canceledKeys = nil
		invoiceCanceled = false

		// AMP child preimages are scoped to the set and hash. A regular
		// invoice releases its invoice-level preimage for the exact
		// HTLC
		// once that HTLC enters a preimage-released state.
		if setID != nil {
			settled := invoice.HTLCSet(setID, HtlcStateSettled)
			for _, htlc := range settled {
				if htlc.AMP == nil || htlc.AMP.Hash != hash {
					continue
				}

				if htlc.AMP.Preimage == nil {
					return nil, ErrHTLCPreimageMissing
				}

				preimage = *htlc.AMP.Preimage
				if !preimage.Matches(hash) {
					return nil, ErrHTLCPreimageMismatch
				}

				preimageFound = true

				return nil, nil
			}
		} else {
			htlc, ok := invoice.Htlcs[key]
			if ok && htlc.State.PreimageReleased() {
				if invoice.Terms.PaymentPreimage == nil {
					return nil, fmt.Errorf("released "+
						"invoice htlc "+
						"%v missing payment preimage",
						key)
				}

				preimage = *invoice.Terms.PaymentPreimage
				if !preimage.Matches(hash) {
					return nil, ErrInvoicePreimageMismatch
				}

				preimageFound = true

				return nil, nil
			}
		}

		// An HTLC absent from the invoice, or one already terminally
		// failed or canceled, cannot be included by a later settlement.
		htlc, ok := invoice.Htlcs[key]
		if !ok || htlc.State == HtlcStateCanceled ||
			htlc.State == HtlcStateFailed {

			return nil, nil
		}
		if htlc.State != HtlcStateAccepted {
			return nil, fmt.Errorf(
				"cannot expire htlc %v in state %v", key,
				htlc.State,
			)
		}

		canceledKeys = make(map[CircuitKey]struct{})
		if invoice.State == ContractAccepted {
			// A fully accepted hold invoice cannot remain accepted
			// after one of its HTLCs expires. Cancel it atomically
			// so
			// a concurrent SettleHodlInvoice cannot release the
			// preimage afterward.
			for htlcKey, invoiceHtlc := range invoice.Htlcs {
				if invoiceHtlc.State == HtlcStateAccepted {
					canceledKeys[htlcKey] = struct{}{}
				}
			}
			invoiceCanceled = true

			return &InvoiceUpdateDesc{
				UpdateType: CancelInvoiceUpdate,
				State: &InvoiceStateUpdateDesc{
					NewState: ContractCanceled,
				},
			}, nil
		}

		if invoice.State != ContractOpen {
			return nil, fmt.Errorf("cannot expire htlc %v on "+
				"invoice in state %v", key, invoice.State)
		}

		canceledKeys[key] = struct{}{}

		return &InvoiceUpdateDesc{
			UpdateType:  CancelHTLCsUpdate,
			CancelHtlcs: canceledKeys,
			SetID:       setIDHint,
		}, nil
	}

	invoice, err := i.idb.UpdateInvoice(
		ctx, invoiceRef, setIDHint, updateInvoice,
	)
	switch {
	case errors.Is(err, ErrInvoiceNotFound) ||
		errors.Is(err, ErrNoInvoicesCreated):

		return lntypes.Preimage{}, false, nil

	case err != nil:
		return lntypes.Preimage{}, false, err
	}

	if preimageFound {
		return preimage, true, nil
	}

	for canceledKey := range canceledKeys {
		htlc, ok := invoice.Htlcs[canceledKey]
		if !ok || htlc.State != HtlcStateCanceled {
			continue
		}

		i.notifyHodlSubscribers(NewFailResolution(
			canceledKey, int32(htlc.AcceptHeight),
			ResultExpiryTooSoon,
		))
	}

	if invoiceCanceled {
		i.notifyClients(hash, invoice, nil)
	}

	return lntypes.Preimage{}, false, nil
}

// startHtlcTimer starts a new timer via the invoice registry main loop that
// cancels a single htlc on an invoice when the htlc hold duration has passed.
func (i *InvoiceRegistry) startHtlcTimer(invoiceRef InvoiceRef,
	key CircuitKey, acceptTime time.Time) error {

	releaseTime := acceptTime.Add(i.cfg.HtlcHoldDuration)
	event := &htlcReleaseEvent{
		invoiceRef:  invoiceRef,
		key:         key,
		releaseTime: releaseTime,
	}

	select {
	case i.htlcAutoReleaseChan <- event:
		return nil

	case <-i.quit:
		return ErrShuttingDown
	}
}

// cancelSingleHtlc cancels a single accepted htlc on an invoice. It takes
// a resolution result which will be used to notify subscribed links and
// resolvers of the details of the htlc cancellation.
func (i *InvoiceRegistry) cancelSingleHtlc(invoiceRef InvoiceRef,
	key CircuitKey, result FailResolutionResult) error {

	updateInvoice := func(invoice *Invoice, setID *SetID) (
		*InvoiceUpdateDesc, error) {

		// Only allow individual htlc cancellation on open invoices.
		if invoice.State != ContractOpen {
			log.Debugf("CancelSingleHtlc: cannot cancel htlc %v "+
				"on invoice %v, invoice is no longer open", key,
				invoiceRef)

			return nil, nil
		}

		htlc, ok := invoice.Htlcs[key]

		// A memory set is deleted when its last HTLC is canceled, and
		// the payer can start a new set for the same hash. The timer
		// of an HTLC of the old set then does not find its HTLC here.
		if !ok && invoice.IsBolt12 {
			log.Debugf("CancelSingleHtlc: htlc %v not in BOLT 12 "+
				"set %v", key, invoiceRef)

			return nil, nil
		}

		// Also for AMP invoices we fetch the relevant HTLCs, so
		// the HTLC should be found, otherwise we return an error.
		if !ok {
			return nil, fmt.Errorf("%w: htlc %v on invoice %v",
				errHtlcNotOnInvoice, key, invoiceRef)
		}

		htlcState := htlc.State

		// Cancellation is only possible if the htlc wasn't already
		// resolved.
		if htlcState != HtlcStateAccepted {
			log.Debugf("CancelSingleHtlc: htlc %v on invoice %v "+
				"is already resolved", key, invoiceRef)

			return nil, nil
		}

		log.Debugf("CancelSingleHtlc: cancelling htlc %v on invoice %v",
			key, invoiceRef)

		// Return an update descriptor that cancels htlc and keeps
		// invoice open.
		canceledHtlcs := map[CircuitKey]struct{}{
			key: {},
		}

		return &InvoiceUpdateDesc{
			UpdateType:  CancelHTLCsUpdate,
			CancelHtlcs: canceledHtlcs,
			SetID:       setID,
		}, nil
	}

	// Try to mark the specified htlc as canceled in the invoice database.
	// Intercept the update descriptor to set the local updated variable. If
	// no invoice update is performed, we can return early.
	// setID is only set for AMP HTLCs, so it can be nil and it is expected
	// to be nil for non-AMP HTLCs.
	setID := (*SetID)(invoiceRef.SetID())

	var updated bool
	invoice, outcomes, err := i.updateInvoice(
		context.Background(), invoiceRef, setID,
		bolt12TimerRequest(key), nil, func(invoice *Invoice) (
			*InvoiceUpdateDesc, error) {

			updateDesc, err := updateInvoice(invoice, setID)
			if err != nil {
				return nil, err
			}
			updated = updateDesc != nil

			return updateDesc, err
		},
	)

	// The timer of a memory set can fire after the set is gone.
	if isInvoiceNotFound(err) {
		log.Debugf("CancelSingleHtlc: no invoice %v for htlc %v",
			invoiceRef, key)

		return nil
	}
	if err != nil {
		return err
	}

	// On a memory set, the states decided whether the timer fails its
	// HTLC.
	if outcomes != nil {
		for _, o := range outcomes.list {
			if _, ok := o.effect.(fsm.FailHtlc); !ok {
				continue
			}

			i.notifyHodlSubscribers(NewFailResolution(
				o.circuit, o.acceptHeight, result,
			))
		}

		return nil
	}

	if !updated {
		return nil
	}

	// The invoice has been updated. Notify subscribers of the htlc
	// resolution.
	htlc, ok := invoice.Htlcs[key]
	if !ok {
		return fmt.Errorf("%w: htlc %v", errHtlcNotOnInvoice, key)
	}
	if htlc.State == HtlcStateCanceled {
		resolution := NewFailResolution(
			key, int32(htlc.AcceptHeight), result,
		)

		log.Debugf("Signaling htlc(%v) cancellation of invoice(%v) "+
			"with resolution(%v) to the link subsystem", key,
			invoiceRef, result)

		i.notifyHodlSubscribers(resolution)
	}

	return nil
}

// processKeySend creates a just-in-time invoice candidate if this HTLC is a
// keysend HTLC. The candidate is persisted only after settlement validation.
func (i *InvoiceRegistry) processKeySend(ctx invoiceUpdateCtx) (*Invoice,
	error) {
	// Retrieve keysend record if present.
	preimageSlice, ok := ctx.customRecords[record.KeySendType]
	if !ok {
		return nil, nil
	}

	// Cancel htlc is preimage is invalid.
	preimage, err := lntypes.MakePreimage(preimageSlice)
	if err != nil {
		return nil, err
	}
	if preimage.Hash() != ctx.hash {
		return nil, fmt.Errorf(
			"invalid keysend preimage %v for hash %v", preimage,
			ctx.hash,
		)
	}

	// Only allow keysend for non-mpp payments.
	if ctx.mpp != nil {
		return nil, errors.New("no mpp keysend supported")
	}

	// Create an invoice for the htlc amount.
	amt := ctx.amtPaid

	// Set tlv required feature vector on the invoice. Otherwise we wouldn't
	// be able to pay to it with keysend.
	rawFeatures := lnwire.NewRawFeatureVector(
		lnwire.TLVOnionPayloadRequired,
	)
	features := lnwire.NewFeatureVector(rawFeatures, lnwire.Features)

	// Use the minimum block delta that we require for settling htlcs.
	finalCltvDelta := i.cfg.FinalCltvRejectDelta

	// Pre-check expiry here to prevent inserting an invoice that will not
	// be settled.
	if ctx.expiry < uint32(ctx.currentHeight+finalCltvDelta) {
		return nil, errors.New("final expiry too soon")
	}

	// The invoice database indexes all invoices by payment address, however
	// legacy keysend payment do not have one. In order to avoid a new
	// payment type on-disk wrt. to indexing, we'll continue to insert a
	// blank payment address which is special cased in the insertion logic
	// to not be indexed. In the future, once AMP is merged, this should be
	// replaced by generating a random payment address on the behalf of the
	// sender.
	payAddr := BlankPayAddr

	// Create placeholder invoice.
	invoice := &Invoice{
		CreationDate: i.cfg.Clock.Now(),
		Terms: ContractTerm{
			FinalCltvDelta:  finalCltvDelta,
			Value:           amt,
			PaymentPreimage: &preimage,
			PaymentAddr:     payAddr,
			Features:        features,
		},
	}

	if i.cfg.KeysendHoldTime != 0 {
		invoice.HodlInvoice = true
		invoice.Terms.Expiry = i.cfg.KeysendHoldTime
	}

	if err := ValidateInvoice(invoice, ctx.hash); err != nil {
		return nil, err
	}

	return invoice, nil
}

// processAMP creates a just-in-time invoice candidate for a spontaneous AMP
// HTLC. The candidate is persisted only after settlement validation.
func (i *InvoiceRegistry) processAMP(ctx invoiceUpdateCtx) (*Invoice, error) {
	// AMP payments MUST also include an MPP record.
	if ctx.mpp == nil {
		return nil, errors.New("no MPP record for AMP")
	}

	// Create an invoice for the total amount expected, provided in the MPP
	// record.
	amt := ctx.mpp.TotalMsat()

	// Set the TLV required and MPP optional features on the invoice. We'll
	// also make the AMP features required so that it can't be paid by
	// legacy or MPP htlcs.
	rawFeatures := lnwire.NewRawFeatureVector(
		lnwire.TLVOnionPayloadRequired,
		lnwire.PaymentAddrOptional,
		lnwire.AMPRequired,
	)
	features := lnwire.NewFeatureVector(rawFeatures, lnwire.Features)

	// Use the minimum block delta that we require for settling htlcs.
	finalCltvDelta := i.cfg.FinalCltvRejectDelta

	// Pre-check expiry here to prevent inserting an invoice that will not
	// be settled.
	if ctx.expiry < uint32(ctx.currentHeight+finalCltvDelta) {
		return nil, errors.New("final expiry too soon")
	}

	// We'll use the sender-generated payment address provided in the HTLC
	// to create our AMP invoice.
	payAddr := ctx.mpp.PaymentAddr()
	if payAddr == BlankPayAddr {
		return nil, errors.New("AMP payment address is blank")
	}

	// Create placeholder invoice.
	invoice := &Invoice{
		CreationDate: i.cfg.Clock.Now(),
		Terms: ContractTerm{
			FinalCltvDelta:  finalCltvDelta,
			Value:           amt,
			PaymentPreimage: nil,
			PaymentAddr:     payAddr,
			Features:        features,
		},
	}

	if err := ValidateInvoice(invoice, ctx.hash); err != nil {
		return nil, err
	}

	return invoice, nil
}

// isReplayedHtlc returns true if the HTLC is already recorded on the invoice
// it pays to. For AMP HTLCs, only the HTLC set of the payment's set ID is
// loaded.
func (i *InvoiceRegistry) isReplayedHtlc(ctx *invoiceUpdateCtx) (bool,
	error) {

	ref := ctx.invoiceRef()
	if setID := ctx.setID(); setID != nil {
		ref = InvoiceRefBySetIDFiltered(*setID)
	}

	invoice, err := i.idb.LookupInvoice(context.Background(), ref)
	switch {
	case errors.Is(err, ErrInvoiceNotFound) ||
		errors.Is(err, ErrNoInvoicesCreated) ||
		errors.Is(err, ErrInvRefEquivocation):

		return false, nil

	case err != nil:
		return false, err
	}

	_, ok := invoice.Htlcs[ctx.circuitKey]

	return ok, nil
}

// NotifyExitHopHtlc attempts to mark an invoice as settled. The return value
// describes how the htlc should be resolved.
//
// When the preimage of the invoice is not yet known (hodl invoice), this
// function moves the invoice to the accepted state. When SettleHoldInvoice is
// called later, a resolution message will be send back to the caller via the
// provided hodlChan. Invoice registry sends on this channel what action needs
// to be taken on the htlc (settle or cancel). The caller needs to ensure that
// the channel is either buffered or received on from another goroutine to
// prevent deadlock.
//
// In the case that the htlc is part of a larger set of htlcs that pay to the
// same invoice (multi-path payment), the htlc is held until the set is
// complete. If the set doesn't fully arrive in time, a timer will cancel the
// held htlc.
func (i *InvoiceRegistry) NotifyExitHopHtlc(rHash lntypes.Hash,
	amtPaid lnwire.MilliSatoshi, expiry uint32, currentHeight int32,
	circuitKey CircuitKey, hodlChan chan<- interface{},
	wireCustomRecords lnwire.CustomRecords,
	payload Payload) (HtlcResolution, error) {

	// Create the update context containing the relevant details of the
	// incoming htlc.
	ctx := invoiceUpdateCtx{
		hash:                 rHash,
		circuitKey:           circuitKey,
		amtPaid:              amtPaid,
		expiry:               expiry,
		currentHeight:        currentHeight,
		finalCltvRejectDelta: i.cfg.FinalCltvRejectDelta,
		wireCustomRecords:    wireCustomRecords,
		customRecords:        payload.CustomRecords(),
		mpp:                  payload.MultiPath(),
		amp:                  payload.AMPRecord(),
		metadata:             payload.Metadata(),
		pathID:               payload.PathID(),
		totalAmtMsat:         payload.TotalAmtMsat(),
		invoiceEnvelope:      payload.InvoiceEnvelope(),
	}
	if i.v2 != nil {
		return i.v2.notifyExitHopHtlc(&ctx, hodlChan)
	}

	// Only spontaneous AMP and keysend processing needs replay detection
	// before taking the registry lock. Its expiry checks apply to new HTLCs
	// and could otherwise fail a recorded replay near expiry. Ordinary
	// invoice payments skip this early lookup and use the existing replay
	// check in notifyExitHopHtlcLocked below.
	_, isKeysend := ctx.customRecords[record.KeySendType]
	checkReplay := i.cfg.AcceptAMP && ctx.amp != nil ||
		i.cfg.AcceptKeySend && ctx.amp == nil && isKeysend

	var replayed bool
	if checkReplay {
		var err error
		replayed, err = i.isReplayedHtlc(&ctx)
		if err != nil {
			return nil, err
		}
	}

	var newInvoice *Invoice
	switch {
	// Replays are handled by the locked notify logic below.
	case replayed:

	// If we are accepting spontaneous AMP payments and this payload
	// contains an AMP record, create an AMP invoice that will be settled
	// below.
	case i.cfg.AcceptAMP && ctx.amp != nil:
		var err error
		newInvoice, err = i.processAMP(ctx)
		if err != nil {
			ctx.log(fmt.Sprintf("amp error: %v", err))

			return NewFailResolution(
				circuitKey, currentHeight, ResultAmpError,
			), nil
		}

	// If we are accepting spontaneous keysend payments, create a regular
	// invoice that will be settled below. We also enforce that this is only
	// done when no AMP payload is present since it will only be settle-able
	// by regular HTLCs.
	case i.cfg.AcceptKeySend && ctx.amp == nil:
		var err error
		newInvoice, err = i.processKeySend(ctx)
		if err != nil {
			ctx.log(fmt.Sprintf("keysend error: %v", err))

			return NewFailResolution(
				circuitKey, currentHeight, ResultKeySendError,
			), nil
		}
	}

	// Execute locked notify exit hop logic.
	i.Lock()
	resolution, invoicesToExpire, err := i.notifyExitHopHtlcLocked(
		&ctx, hodlChan, newInvoice,
	)
	i.Unlock()
	if err != nil {
		return nil, err
	}

	if len(invoicesToExpire) != 0 {
		i.expiryWatcher.AddInvoices(invoicesToExpire...)
	}

	switch r := resolution.(type) {
	// The htlc is held. Start a timer outside the lock if the htlc should
	// be auto-released, because otherwise a deadlock may happen with the
	// main event loop.
	case *htlcAcceptResolution:
		if r.autoRelease {
			var invRef InvoiceRef
			if ctx.amp != nil {
				invRef = InvoiceRefBySetID(*ctx.setID())
			} else {
				invRef = ctx.invoiceRef()
			}

			err := i.startHtlcTimer(
				invRef, circuitKey, r.acceptTime,
			)
			if err != nil {
				return nil, err
			}
		}

		// We return a nil resolution because htlc acceptances are
		// represented as nil resolutions externally.
		// TODO(carla) update calling code to handle accept resolutions.
		return nil, nil

	// A direct resolution was received for this htlc.
	case HtlcResolution:
		return r, nil

	// Fail if an unknown resolution type was received.
	default:
		return nil, errors.New("invalid resolution type")
	}
}

// notifyExitHopHtlcLocked is the internal implementation of NotifyExitHopHtlc
// that should be executed inside the registry lock. The returned invoice
// expiries need to be added to the expiry watcher outside of the lock.
func (i *InvoiceRegistry) notifyExitHopHtlcLocked(
	ctx *invoiceUpdateCtx, hodlChan chan<- interface{},
	newInvoice *Invoice) (HtlcResolution, []invoiceExpiry, error) {

	invoiceRef := ctx.invoiceRef()

	// A replay of a held htlc reads it as accepted below and subscribes
	// the caller at the end. The MPP timer of the earlier call can cancel
	// the htlc in between, because it does not take the registry lock.
	// Its resolution then finds no subscriber, so it is kept for the
	// subscription.
	if hodlChan != nil {
		i.watchHodl(ctx.circuitKey)
		defer i.unwatchHodl(ctx.circuitKey)
	}

	// Look up the current invoice state to detect replays and provide
	// existing HTLCs to the interceptor.
	// inMemory is true when the invoice has no row and comes from the
	// memory set of a BOLT 12 HTLC set that is not complete. The error is
	// then nil.
	existingInvoice, inMemory, err := i.lookupInvoice(
		context.Background(), invoiceRef,
	)

	// rebuilt is the invoice of an HTLC with an invoice envelope and no
	// invoice row. The update adds it as a memory set if none exists.
	var rebuilt *Invoice
	isNewInvoice := false
	_, held := existingInvoice.Htlcs[ctx.circuitKey]
	switch {
	// A replay of an HTLC that the memory set holds takes the replay path.
	// Its rebuild could refuse an HTLC that the set already counts.
	case inMemory && held:

	// A row of another invoice under the hash (ErrInvRefEquivocation) is
	// not rebuilt: the write of the complete set would fail on the hash.
	case (inMemory || isNoInvoiceRow(err)) && i.rebuildsBolt12(ctx):
		// Each HTLC of a set runs the rebuild, so each HTLC passes
		// the checks of the envelope, the expiry and the offer.
		var rErr error
		rebuilt, rErr = i.rebuildBolt12Invoice(ctx)
		if rErr != nil {
			log.Debugf("BOLT 12 reconstruction failed for "+
				"hash=%v: %v", ctx.hash, rErr)

			return ctx.failRes(ResultInvoiceNotFound), nil, nil
		}

		if !inMemory {
			existingInvoice = *rebuilt
		}

	// Only an HTLC with an envelope that rebuilds can join a memory set.
	case inMemory:
		log.Debugf("HTLC without invoice envelope or path id for "+
			"BOLT 12 set hash=%v, failing htlc", ctx.hash)

		return ctx.failRes(ResultInvoiceNotFound), nil, nil

	// A row of another invoice holds the hash. A memory set of the hash
	// can then never be written, so it goes and its held HTLCs fail. A
	// spontaneous HTLC fails here too: its write would fail on the hash.
	case errors.Is(err, ErrInvRefEquivocation):
		i.dropForeignBolt12Set(ctx.hash, ctx.circuitKey)

		return NewFailResolution(
			ctx.circuitKey, ctx.currentHeight,
			ResultInvoiceNotFound,
		), nil, nil

	case isInvoiceNotFound(err) && newInvoice != nil:
		existingInvoice = *newInvoice
		isNewInvoice = true

	// The HTLC has no row, no memory set and no envelope that rebuilds.
	case isInvoiceNotFound(err):
		log.Debugf("Invoice not found with error: %v, failing htlc",
			err)

		// If the invoice was not found, return a failure resolution
		// with an invoice not found result.
		return NewFailResolution(
			ctx.circuitKey, ctx.currentHeight,
			ResultInvoiceNotFound,
		), nil, nil

	case err != nil:
		ctx.log(fmt.Sprintf("unable to look up invoice: %v", err))
		return nil, nil, err
	}

	// Resolve known replays before invoking the interceptor. An interceptor
	// failure must not change an HTLC's recorded outcome.
	isReplayed, replayResolution, err := resolveReplayedHtlc(
		ctx, &existingInvoice,
	)
	if err != nil {
		return nil, nil, err
	}

	resolution := replayResolution
	invoice := &existingInvoice
	var updateSubscribers bool
	var addedInvoice *Invoice
	switch {
	case isReplayed:
		// A recorded outcome remains authoritative after expiry.

	case ctx.currentHeight >= 0 && uint32(ctx.currentHeight) >= ctx.expiry:
		// Reject an expired, fresh HTLC before the interceptor. Keep
		// the normal CLTV-window checks in the invoice update below.
		return ctx.failRes(ResultExpiryTooSoon), nil, nil

	default:
		setID := (*SetID)(ctx.setID())
		var cancelSet bool

		// A spontaneous AMP invoice is looked up by payment address
		// and stored under AMPRowKey of that address, so its child
		// hash takes no slot in the hash index. A child hash that
		// names another invoice or an open BOLT 12 set, or a set ID
		// that another invoice holds, still fails the HTLC before a
		// row is added, so such an HTLC never creates an invoice.
		if isNewInvoice && ctx.amp != nil {
			collision, err := i.hasSpontaneousAMPCollision(
				ctx, setID,
			)
			if err != nil {
				return nil, nil, err
			}
			if collision {
				return ctx.failRes(
					ResultInvoiceNotFound,
				), nil, nil
			}
		}

		// Let the settlement interceptor's client manipulate the
		// settlement process.
		err = i.cfg.HtlcInterceptor.Intercept(HtlcModifyRequest{
			WireCustomRecords:  ctx.wireCustomRecords,
			ExitHtlcCircuitKey: ctx.circuitKey,
			ExitHtlcAmt:        ctx.amtPaid,
			ExitHtlcExpiry:     ctx.expiry,
			CurrentHeight:      uint32(ctx.currentHeight),
			Invoice:            existingInvoice,
		}, func(resp HtlcModifyResponse) {
			log.Debugf("Received invoice HTLC interceptor "+
				"response: %v", resp)

			if resp.AmountPaid != 0 {
				ctx.amtPaid = resp.AmountPaid
			}

			cancelSet = resp.CancelSet
		})
		if err != nil {
			log.Errorf("Invoice HTLC interceptor failed for "+
				"invoice %v, circuit %v: %v", invoiceRef,
				ctx.circuitKey, err)

			return ctx.failRes(
				ResultInvoiceInterceptorError,
			), nil, nil
		}

		if isNewInvoice {
			invoice, addedInvoice, resolution, updateSubscribers,
				err = i.addAndUpdateSpontaneousInvoice(
				ctx, invoiceRef, setID, &existingInvoice,
				cancelSet,
			)
			if err != nil {
				return nil, nil, err
			}
		} else {
			var verdict bolt12Verdict
			callback := func(inv *Invoice) (*InvoiceUpdateDesc,
				error) {

				desc, res, notify, cbErr := evaluateHtlcUpdate(
					ctx, inv, setID, cancelSet,
				)
				if cbErr != nil {
					return nil, cbErr
				}

				resolution = res
				updateSubscribers = notify
				verdict = bolt12Verdict{
					res: res, notify: notify,
				}

				return desc, nil
			}

			var outcomes *bolt12Outcomes
			invoice, outcomes, err = i.updateInvoice(
				context.Background(), invoiceRef, setID,
				bolt12HtlcRequest(ctx.circuitKey, &verdict),
				rebuilt, callback,
			)
			if err != nil {
				if isInvoiceUpdateNotFoundErr(err) {
					return ctx.failRes(
						ResultInvoiceNotFound,
					), nil, nil
				}

				ctx.log(err.Error())

				return nil, nil, err
			}

			// An update of a memory set resolves the HTLCs as the
			// states of the set decided.
			if outcomes != nil {
				return i.resolveBolt12Htlc(
					ctx, hodlChan, resolution, invoice,
					outcomes,
				)
			}
		}
	}

	var invoicesToExpire []invoiceExpiry

	log.Tracef("Settlement resolution: %T %v", resolution, resolution)

	// Wait for the final outcome of all htlcs we released the preimage
	// for. We hold the registry lock until the links learn the
	// resolutions below, so no outcome can arrive before this.
	if _, ok := resolution.(*HtlcSettleResolution); ok {
		i.trackPendingSettles(ctx.hash, invoice)
	}

	switch res := resolution.(type) {
	case *HtlcFailResolution:
		// Inspect latest htlc state on the invoice. If it is found,
		// we will update the accept height as it was recorded in the
		// invoice database (which occurs in the case where the htlc
		// reached the database in a previous call). If the htlc was
		// not found on the invoice, it was immediately failed so we
		// send the failure resolution as is, which has the current
		// height set as the accept height.
		invoiceHtlc, ok := invoice.Htlcs[ctx.circuitKey]
		if ok {
			res.AcceptHeight = int32(invoiceHtlc.AcceptHeight)
		}

		ctx.log(fmt.Sprintf("failure resolution result "+
			"outcome: %v, at accept height: %v",
			res.Outcome, res.AcceptHeight))

		// Some failures apply to the entire HTLC set. Break here if
		// this isn't one of them.
		if !res.Outcome.IsSetFailure() {
			break
		}

		// Also cancel any HTLCs in the HTLC set that are also in the
		// canceled state with the same failure result.
		setID := ctx.setID()
		canceledHtlcSet := invoice.HTLCSet(setID, HtlcStateCanceled)
		for key, htlc := range canceledHtlcSet {
			htlcFailResolution := NewFailResolution(
				key, int32(htlc.AcceptHeight), res.Outcome,
			)

			i.notifyHodlSubscribers(htlcFailResolution)
		}

	// If the htlc was settled, we will settle any previously accepted
	// htlcs and notify our peer to settle them.
	case *HtlcSettleResolution:
		ctx.log(fmt.Sprintf("settle resolution result "+
			"outcome: %v, at accept height: %v",
			res.Outcome, res.AcceptHeight))

		// Also settle any previously accepted htlcs. If we released
		// the preimage of an htlc, we should follow now and settle the
		// htlc with our peer.
		setID := ctx.setID()
		settledHtlcSet := invoice.HTLCSet(setID, HtlcStatePendingSettle)
		finalHtlcSet := invoice.HTLCSet(setID, HtlcStateSettled)
		maps.Copy(settledHtlcSet, finalHtlcSet)
		for key, htlc := range settledHtlcSet {
			preimage := res.Preimage
			if htlc.AMP != nil && htlc.AMP.Preimage != nil {
				preimage = *htlc.AMP.Preimage
			}

			// Notify subscribers that the htlcs should be settled
			// with our peer. Note that the outcome of the
			// resolution is set based on the outcome of the single
			// htlc that we just settled, so may not be accurate
			// for all htlcs.
			htlcSettleResolution := NewSettleResolution(
				preimage, key,
				int32(htlc.AcceptHeight), res.Outcome,
			)

			// Notify subscribers that the htlc should be settled
			// with our peer.
			i.notifyHodlSubscribers(htlcSettleResolution)
		}

		// If concurrent payments were attempted to this invoice before
		// the current one was ultimately settled, cancel back any of
		// the HTLCs immediately. As a result of the settle, the HTLCs
		// in other HTLC sets are automatically converted to a canceled
		// state when updating the invoice.
		//
		// TODO(roasbeef): can remove now??
		canceledHtlcSet := invoice.HTLCSetCompliment(
			setID, HtlcStateCanceled,
		)
		for key, htlc := range canceledHtlcSet {
			htlcFailResolution := NewFailResolution(
				key, int32(htlc.AcceptHeight),
				ResultInvoiceAlreadySettled,
			)

			i.notifyHodlSubscribers(htlcFailResolution)
		}

	// If we accepted the htlc, subscribe to the hodl invoice and return
	// an accept resolution with the htlc's accept time on it.
	case *htlcAcceptResolution:
		invoiceHtlc, ok := invoice.Htlcs[ctx.circuitKey]
		if !ok {
			return nil, nil, fmt.Errorf("accepted htlc: %v not"+
				" present on invoice: %x", ctx.circuitKey,
				ctx.hash[:])
		}

		// Determine accepted height of this htlc. If the htlc reached
		// the invoice database (possibly in a previous call to the
		// invoice registry), we'll take the original accepted height
		// as it was recorded in the database.
		acceptHeight := int32(invoiceHtlc.AcceptHeight)

		ctx.log(fmt.Sprintf("accept resolution result "+
			"outcome: %v, at accept height: %v",
			res.outcome, acceptHeight))

		// Auto-release the htlc if the invoice is still open. It can
		// only happen for mpp payments that there are htlcs in state
		// Accepted while the invoice is Open.
		if invoice.State == ContractOpen {
			res.acceptTime = invoiceHtlc.AcceptTime
			res.autoRelease = true
		}

		// If we have fully accepted the set of htlcs for this invoice,
		// we can now add it to our invoice expiry watcher. We do not
		// add invoices before they are fully accepted, because it is
		// possible that we MppTimeout the htlcs, and then our relevant
		// expiry height could change.
		if res.outcome == resultAccepted {
			invoiceExpiry := makeInvoiceExpiry(
				ctx.invoiceHash(invoice), invoice,
			)
			if invoiceExpiry != nil {
				invoicesToExpire = append(
					invoicesToExpire, invoiceExpiry,
				)
			}
		}

		// Subscribe to the resolution if the caller specified a
		// notification channel.
		if hodlChan == nil {
			break
		}

		if i.beforeHodlSubscribe != nil {
			i.beforeHodlSubscribe(ctx.circuitKey)
		}

		// The htlc was resolved since it was read, so the caller
		// gets that resolution now. This holds only for an htlc that
		// was in the invoice when it was read. When a memory set loses
		// its last htlc, the set goes and a replay of the htlc adds it
		// to a new set. The fail of the old acceptance can still come
		// during the call, and the new set counts the htlc.
		missed := i.hodlSubscribe(
			hodlChan, ctx.circuitKey, isReplayed,
		)
		if missed != nil {
			ctx.log(fmt.Sprintf("htlc resolved before the "+
				"subscription: %T", missed))

			resolution = missed
		}

	default:
		panic("unknown action")
	}

	// Now that the links have been notified of any state changes to their
	// HTLCs, we'll go ahead and notify any clients waiting on the invoice
	// state changes.
	if addedInvoice != nil {
		addedHash := ctx.invoiceHash(addedInvoice)
		i.notifyClients(addedHash, addedInvoice, nil)

		invoiceExpiry := makeInvoiceExpiry(addedHash, addedInvoice)
		if invoiceExpiry != nil {
			invoicesToExpire = append(
				invoicesToExpire, invoiceExpiry,
			)
		}
	}

	if updateSubscribers {
		// We'll add a setID onto the notification, but only if this is
		// an AMP invoice being settled.
		var setID *[32]byte
		if _, ok := resolution.(*HtlcSettleResolution); ok {
			setID = ctx.setID()
		}

		i.notifyClients(ctx.invoiceHash(invoice), invoice, setID)
	}

	return resolution, invoicesToExpire, nil
}

// hasSpontaneousAMPCollision checks whether a spontaneous AMP candidate's child
// hash or set ID is already owned by an existing invoice.
//
// The row of a spontaneous AMP invoice is stored under AMPRowKey, so its child
// hash no longer competes with another invoice for the hash index. The check of
// the child hash stays as a second line of defence: an AMP payment whose child
// hash names another invoice or an open BOLT 12 set is refused, so it cannot
// be mistaken for that invoice's payment. The set ID check is needed, since
// set IDs are unique across invoices.
func (i *InvoiceRegistry) hasSpontaneousAMPCollision(ctx *invoiceUpdateCtx,
	setID *SetID) (bool, error) {

	// A BOLT 12 memory set has no row yet, so the lookups below do not
	// see it. The newcomer fails and the set stays.
	if i.bolt12SetHoldsHash(ctx.hash, ctx.circuitKey) {
		return true, nil
	}

	refs := []InvoiceRef{InvoiceRefByHash(ctx.hash)}
	if setID != nil {
		refs = append(refs, InvoiceRefBySetIDFiltered(*setID))
	}

	for _, ref := range refs {
		_, err := i.idb.LookupInvoice(context.Background(), ref)
		switch {
		case err == nil, errors.Is(err, ErrInvRefEquivocation):
			return true, nil

		case errors.Is(err, ErrInvoiceNotFound),
			errors.Is(err, ErrNoInvoicesCreated):

		default:
			return false, err
		}
	}

	return false, nil
}

// evaluateHtlcUpdate computes the invoice update descriptor, HTLC resolution,
// and whether subscribers should be notified for an HTLC against inv without
// mutating outer state.
func evaluateHtlcUpdate(ctx *invoiceUpdateCtx, inv *Invoice, setID *SetID,
	cancelSet bool) (*InvoiceUpdateDesc, HtlcResolution, bool, error) {

	// Recheck for a replay inside the atomic update. We cannot change an
	// already-processed HTLC's outcome.
	isReplayed, res, err := resolveReplayedHtlc(ctx, inv)
	if err != nil {
		return nil, nil, false, err
	}
	if isReplayed {
		return nil, res, false, nil
	}

	// The interceptor can cancel the HTLC set while leaving the invoice
	// open.
	if cancelSet {
		// If the invoice is not open, fail this HTLC.
		if inv.State != ContractOpen {
			log.Errorf("Invoice state (%v) is not OPEN, "+
				"cancelling HTLC set not allowed by external "+
				"source", inv.State)

			return nil, ctx.failRes(ResultInvoiceNotOpen), false,
				nil
		}

		// Pack `ExternalValidationFailed` in `FailIncorrectDetails`.
		// BOLT 04 defines the codes but allows arbitrary text. Return
		// a custom message.
		failRes := ctx.failRes(ExternalValidationFailed)

		// Cancel all accepted HTLCs.
		//
		// NOTE: The current HTLC is excluded because it was never
		// accepted.
		htlcs := inv.HTLCSet(ctx.setID(), HtlcStateAccepted)
		htlcKeys := fn.KeySet[CircuitKey](htlcs)

		// Cancel the set, but keep the invoice open.
		//
		// NOTE: The invoice event loop will still call
		// `cancelSingleHTLC` for MPP payments. They are already
		// canceled, so it will be a NOOP.
		update := &InvoiceUpdateDesc{
			UpdateType:  CancelHTLCsUpdate,
			CancelHtlcs: htlcKeys,
			SetID:       setID,
		}

		return update, failRes, false, nil
	}

	updateDesc, res, err := updateInvoice(ctx, inv)
	if err != nil {
		return nil, nil, false, err
	}

	// Only send an update if the invoice state was changed.
	updateSubscribers := updateDesc != nil && updateDesc.State != nil

	return updateDesc, res, updateSubscribers, nil
}

// isInvoiceUpdateNotFoundErr reports whether an UpdateInvoice error maps to
// ResultInvoiceNotFound.
func isInvoiceUpdateNotFoundErr(err error) bool {
	var duplicateSetIDErr ErrDuplicateSetID
	return errors.As(err, &duplicateSetIDErr) ||
		errors.Is(err, ErrInvoiceNotFound) ||
		errors.Is(err, ErrInvRefEquivocation)
}

// deleteSpontaneousInvoice removes an invoice that was just added for a
// spontaneous HTLC using the exact hash it was stored under, its add index,
// and its optional payment address.
func (i *InvoiceRegistry) deleteSpontaneousInvoice(payHash lntypes.Hash,
	invoice *Invoice) error {

	deleteRef := InvoiceDeleteRef{
		PayHash:  payHash,
		AddIndex: invoice.AddIndex,
	}
	if invoice.Terms.PaymentAddr != BlankPayAddr {
		payAddr := invoice.Terms.PaymentAddr
		deleteRef.PayAddr = &payAddr
	}

	return i.idb.DeleteInvoice(
		context.Background(), []InvoiceDeleteRef{deleteRef},
	)
}

// addAndUpdateSpontaneousInvoice validates a spontaneous invoice candidate in
// memory, inserts it only if the first HTLC is accepted or settled, and
// removes the inserted row if the following update fails or turns into a
// failure resolution.
func (i *InvoiceRegistry) addAndUpdateSpontaneousInvoice(
	ctx *invoiceUpdateCtx, invoiceRef InvoiceRef, setID *SetID,
	candidate *Invoice, cancelSet bool) (
	*Invoice, *Invoice, HtlcResolution, bool, error) {

	updateDesc, dryRes, _, err := evaluateHtlcUpdate(
		ctx, candidate, setID, cancelSet,
	)
	if err != nil {
		return nil, nil, nil, false, err
	}
	if _, failed := dryRes.(*HtlcFailResolution); failed {
		return candidate, nil, dryRes, false, nil
	}
	if updateDesc == nil {
		return nil, nil, nil, false, errors.New(
			"accepted spontaneous invoice has no update",
		)
	}

	added := *candidate
	addedHash := ctx.invoiceHash(&added)
	addIndex, err := i.idb.AddInvoice(
		context.Background(), &added, addedHash,
	)
	if err != nil {
		if errors.Is(err, ErrDuplicateInvoice) ||
			errors.Is(err, ErrDuplicatePayAddr) {

			return candidate, nil,
				ctx.failRes(ResultInvoiceNotFound), false, nil
		}

		return nil, nil, nil, false, err
	}
	if added.AddIndex == 0 {
		added.AddIndex = addIndex
	}

	var (
		resolution        HtlcResolution
		updateSubscribers bool
	)
	callback := func(inv *Invoice) (*InvoiceUpdateDesc, error) {
		desc, res, notify, cbErr := evaluateHtlcUpdate(
			ctx, inv, setID, cancelSet,
		)
		if cbErr != nil {
			return nil, cbErr
		}

		resolution = res
		updateSubscribers = notify

		return desc, nil
	}

	updated, err := i.idb.UpdateInvoice(
		context.Background(), invoiceRef, setID, callback,
	)
	if err != nil {
		cleanupErr := i.deleteSpontaneousInvoice(addedHash, &added)
		if cleanupErr != nil {
			return nil, nil, nil, false, errors.Join(
				err, fmt.Errorf("unable to remove rejected "+
					"spontaneous invoice: %w", cleanupErr),
			)
		}

		if isInvoiceUpdateNotFoundErr(err) {
			return candidate, nil,
				ctx.failRes(ResultInvoiceNotFound), false, nil
		}

		ctx.log(err.Error())

		return nil, nil, nil, false, err
	}

	if _, failed := resolution.(*HtlcFailResolution); failed {
		cleanupErr := i.deleteSpontaneousInvoice(addedHash, &added)
		if cleanupErr != nil {
			return nil, nil, nil, false, fmt.Errorf(
				"unable to remove rejected spontaneous "+
					"invoice: %w", cleanupErr,
			)
		}

		return candidate, nil, resolution, false, nil
	}

	return updated, &added, resolution, updateSubscribers, nil
}

// SettleHodlInvoice sets the preimage of a hodl invoice.
func (i *InvoiceRegistry) SettleHodlInvoice(ctx context.Context,
	preimage lntypes.Preimage) error {

	if i.v2 != nil {
		return i.v2.settleHodlInvoice(ctx, preimage)
	}

	i.Lock()
	defer i.Unlock()

	updateInvoice := func(invoice *Invoice) (*InvoiceUpdateDesc, error) {
		switch invoice.State {
		case ContractOpen:
			return nil, ErrInvoiceStillOpen

		case ContractCanceled:
			return nil, ErrInvoiceAlreadyCanceled

		case ContractSettled, ContractPendingSettle:
			return nil, ErrInvoiceAlreadySettled
		}

		return &InvoiceUpdateDesc{
			UpdateType: SettleHodlInvoiceUpdate,
			State: &InvoiceStateUpdateDesc{
				NewState: ContractPendingSettle,
				Preimage: &preimage,
			},
		}, nil
	}

	hash := preimage.Hash()
	invoiceRef := InvoiceRefByHash(hash)

	// AMP hold invoices are not supported so we set the setID to nil.
	// For non-AMP invoices this parameter is ignored during the fetching
	// of the database state.
	setID := (*SetID)(nil)

	invoice, err := i.idb.UpdateInvoice(
		ctx, invoiceRef, setID, updateInvoice,
	)
	if err != nil {
		log.Errorf("SettleHodlInvoice with preimage %v: %v",
			preimage, err)

		return err
	}

	log.Debugf("Invoice%v: settled with preimage %v", invoiceRef,
		invoice.Terms.PaymentPreimage)

	// Wait for the final outcome of the htlcs before the links and
	// resolvers learn the preimage.
	i.trackPendingSettles(hash, invoice)

	// In the callback, we marked the invoice as pending settle.
	// UpdateInvoice will have seen this and should have moved all htlcs
	// that were accepted to the pending settle state. In the loop below,
	// we go through all of these and notify links and resolvers that are
	// waiting for resolution. Any htlcs that were already settled before,
	// will be notified again. This isn't necessary but doesn't hurt
	// either.
	for key, htlc := range invoice.Htlcs {
		if !htlc.State.PreimageReleased() {
			continue
		}

		resolution := NewSettleResolution(
			preimage, key, int32(htlc.AcceptHeight), ResultSettled,
		)

		i.notifyHodlSubscribers(resolution)
	}
	i.notifyClients(hash, invoice, nil)

	return nil
}

// CancelInvoice attempts to cancel the invoice corresponding to the passed
// payment hash.
func (i *InvoiceRegistry) CancelInvoice(ctx context.Context,
	payHash lntypes.Hash) error {

	if i.v2 != nil {
		return i.v2.cancelInvoice(ctx, payHash)
	}

	return i.cancelInvoiceImpl(ctx, payHash, true)
}

// shouldCancel examines the state of an invoice and whether we want to
// cancel already accepted invoices, taking our force cancel boolean into
// account. This is pulled out into its own function so that tests that mock
// cancelInvoiceImpl can reuse this logic.
func shouldCancel(state ContractState, cancelAccepted bool) bool {
	if state != ContractAccepted {
		return true
	}

	// If the invoice is accepted, we should only cancel if we want to
	// force cancellation of accepted invoices.
	return cancelAccepted
}

// cancelInvoice attempts to cancel the invoice corresponding to the passed
// payment hash. Accepted invoices will only be canceled if explicitly
// requested to do so. It notifies subscribing links and resolvers that
// the associated htlcs were canceled if they change state.
func (i *InvoiceRegistry) cancelInvoiceImpl(ctx context.Context,
	payHash lntypes.Hash, cancelAccepted bool) error {

	i.Lock()
	defer i.Unlock()

	ref := InvoiceRefByHash(payHash)
	log.Debugf("Invoice%v: canceling invoice", ref)

	updateInvoice := func(invoice *Invoice) (*InvoiceUpdateDesc, error) {
		if !shouldCancel(invoice.State, cancelAccepted) {
			return nil, nil
		}

		// Move invoice to the canceled state. Rely on validation in
		// channeldb to return an error if the invoice is already
		// settled or canceled.
		return &InvoiceUpdateDesc{
			UpdateType: CancelInvoiceUpdate,
			State: &InvoiceStateUpdateDesc{
				NewState: ContractCanceled,
			},
		}, nil
	}

	// If it's an AMP invoice we need to fetch all AMP HTLCs here so that
	// we can cancel all of HTLCs which are in the accepted state across
	// different setIDs.
	setID := (*SetID)(nil)
	invoiceRef := InvoiceRefByHash(payHash)
	invoice, outcomes, err := i.updateInvoice(
		ctx, invoiceRef, setID, bolt12CancelRequest(), nil,
		updateInvoice,
	)

	// Implement idempotency by returning success if the invoice was already
	// canceled.
	if errors.Is(err, ErrInvoiceAlreadyCanceled) {
		log.Debugf("Invoice%v: already canceled", ref)
		return nil
	}
	if err != nil {
		return err
	}

	// Return without cancellation if the invoice state is ContractAccepted.
	if invoice.State == ContractAccepted {
		log.Debugf("Invoice%v: remains accepted as cancel wasn't"+
			"explicitly requested.", ref)
		return nil
	}

	log.Debugf("Invoice%v: canceled", ref)

	// On a memory set, the update already failed the HTLCs of the
	// canceled set, and the states decided whether the clients learn of
	// the cancel.
	if outcomes != nil {
		for _, o := range outcomes.list {
			if _, ok := o.effect.(fsm.NotifyClients); ok {
				i.notifyClients(payHash, invoice, nil)
			}
		}

		return nil
	}

	// In the callback, some htlcs may have been moved to the canceled
	// state. We now go through all of these and notify links and resolvers
	// that are waiting for resolution. Any htlcs that were already canceled
	// before, will be notified again. This isn't necessary but doesn't hurt
	// either.
	// For AMP invoices we fetched all AMP HTLCs for all sub AMP invoices
	// here so we can clean up all of them.
	for key, htlc := range invoice.Htlcs {
		if htlc.State != HtlcStateCanceled {
			continue
		}

		i.notifyHodlSubscribers(
			NewFailResolution(
				key, int32(htlc.AcceptHeight), ResultCanceled,
			),
		)
	}

	i.notifyClients(payHash, invoice, nil)

	// Attempt to also delete the invoice if requested through the registry
	// config. A BOLT 12 invoice keeps its canceled row.
	if i.cfg.GcCanceledInvoicesOnTheFly &&
		CheckCanceledDelete(invoice) == nil {

		// Assemble the delete reference and attempt to delete through
		// the invocice from the DB.
		deleteRef := InvoiceDeleteRef{
			PayHash:     payHash,
			AddIndex:    invoice.AddIndex,
			SettleIndex: invoice.SettleIndex,
		}
		if invoice.Terms.PaymentAddr != BlankPayAddr {
			deleteRef.PayAddr = &invoice.Terms.PaymentAddr
		}

		err = i.idb.DeleteInvoice(ctx, []InvoiceDeleteRef{deleteRef})
		// If by any chance deletion failed, then log it instead of
		// returning the error, as the invoice itself has already been
		// canceled.
		if err != nil {
			log.Warnf("Invoice %v could not be deleted: %v", ref,
				err)
		}
	}

	return nil
}

// notifyClients notifies all currently registered invoice notification clients
// of a newly added/settled invoice.
func (i *InvoiceRegistry) notifyClients(hash lntypes.Hash,
	invoice *Invoice, setID *[32]byte) {

	event := &invoiceEvent{
		invoice: invoice,
		hash:    hash,
		setID:   setID,
	}

	select {
	case i.invoiceEvents <- event:
	case <-i.quit:
	}
}

// invoiceSubscriptionKit defines that are common to both all invoice
// subscribers and single invoice subscribers.
type invoiceSubscriptionKit struct {
	id uint32

	// quit is a chan mouted to InvoiceRegistry that signals a shutdown.
	quit chan struct{}

	ntfnQueue *queue.ConcurrentQueue

	canceled   uint32 // To be used atomically.
	cancelChan chan struct{}

	// backlogDelivered is closed when the backlog events have been
	// delivered.
	backlogDelivered chan struct{}
}

// InvoiceSubscription represents an intent to receive updates for newly added
// or settled invoices. For each newly added invoice, a copy of the invoice
// will be sent over the NewInvoices channel. Similarly, for each newly settled
// invoice, a copy of the invoice will be sent over the SettledInvoices
// channel.
type InvoiceSubscription struct {
	invoiceSubscriptionKit

	// NewInvoices is a channel that we'll use to send all newly created
	// invoices with an invoice index greater than the specified
	// StartingInvoiceIndex field.
	NewInvoices chan *Invoice

	// SettledInvoices is a channel that we'll use to send all settled
	// invoices with an invoices index greater than the specified
	// StartingInvoiceIndex field.
	SettledInvoices chan *Invoice

	// addIndex is the highest add index the caller knows of. We'll use
	// this information to send out an event backlog to the notifications
	// subscriber. Any new add events with an index greater than this will
	// be dispatched before any new notifications are sent out.
	addIndex uint64

	// settleIndex is the highest settle index the caller knows of. We'll
	// use this information to send out an event backlog to the
	// notifications subscriber. Any new settle events with an index
	// greater than this will be dispatched before any new notifications
	// are sent out.
	settleIndex uint64
}

// SingleInvoiceSubscription represents an intent to receive updates for a
// specific invoice.
type SingleInvoiceSubscription struct {
	invoiceSubscriptionKit

	invoiceRef InvoiceRef

	// Updates is a channel that we'll use to send all invoice events for
	// the invoice that is subscribed to.
	Updates chan *Invoice
}

// PayHash returns the optional payment hash of the target invoice.
//
// TODO(positiveblue): This method is only supposed to be used in tests. It will
// be deleted as soon as invoiceregistery_test is in the same module.
func (s *SingleInvoiceSubscription) PayHash() *lntypes.Hash {
	return s.invoiceRef.PayHash()
}

// Cancel unregisters the InvoiceSubscription, freeing any previously allocated
// resources.
func (i *invoiceSubscriptionKit) Cancel() {
	if !atomic.CompareAndSwapUint32(&i.canceled, 0, 1) {
		return
	}

	i.ntfnQueue.Stop()
	close(i.cancelChan)
}

func (i *invoiceSubscriptionKit) notify(event *invoiceEvent) error {
	select {
	case i.ntfnQueue.ChanIn() <- event:

	case <-i.cancelChan:
		// This can only be triggered by delivery of non-backlog
		// events.
		return ErrShuttingDown
	case <-i.quit:
		return ErrShuttingDown
	}

	return nil
}

// SubscribeNotifications returns an InvoiceSubscription which allows the
// caller to receive async notifications when any invoices are settled or
// added. The invoiceIndex parameter is a streaming "checkpoint". We'll start
// by first sending out all new events with an invoice index _greater_ than
// this value. Afterwards, we'll send out real-time notifications.
func (i *InvoiceRegistry) SubscribeNotifications(ctx context.Context,
	addIndex, settleIndex uint64) (*InvoiceSubscription, error) {

	if i.v2 != nil {
		return i.v2.subscribeAll(ctx, addIndex, settleIndex)
	}

	client := &InvoiceSubscription{
		NewInvoices:     make(chan *Invoice),
		SettledInvoices: make(chan *Invoice),
		addIndex:        addIndex,
		settleIndex:     settleIndex,
		invoiceSubscriptionKit: invoiceSubscriptionKit{
			quit:             i.quit,
			ntfnQueue:        queue.NewConcurrentQueue(20),
			cancelChan:       make(chan struct{}),
			backlogDelivered: make(chan struct{}),
		},
	}
	client.ntfnQueue.Start()

	// This notifies other goroutines that the backlog phase is over.
	defer close(client.backlogDelivered)

	// Always increment by 1 first, and our client ID will start with 1,
	// not 0.
	client.id = atomic.AddUint32(&i.nextClientID, 1)

	// Before we register this new invoice subscription, we'll launch a new
	// goroutine that will proxy all notifications appended to the end of
	// the concurrent queue to the two client-side channels the caller will
	// feed off of.
	i.wg.Add(1)
	go func() {
		defer i.wg.Done()
		defer i.deleteClient(client.id)

		for {
			select {
			// A new invoice event has been sent by the
			// invoiceRegistry! We'll figure out if this is an add
			// event or a settle event, then dispatch the event to
			// the client.
			case ntfn := <-client.ntfnQueue.ChanOut():
				invoiceEvent := ntfn.(*invoiceEvent)

				var targetChan chan *Invoice
				state := invoiceEvent.invoice.State
				switch {
				// AMP invoices never move to settled, but will
				// be sent with a set ID if an HTLC set is
				// being settled.
				case state == ContractOpen &&
					invoiceEvent.setID != nil:
					fallthrough

				case state == ContractSettled:
					targetChan = client.SettledInvoices

				case state == ContractOpen:
					targetChan = client.NewInvoices

				default:
					log.Errorf("unknown invoice state: %v",
						state)

					continue
				}

				select {
				case targetChan <- invoiceEvent.invoice:

				case <-client.cancelChan:
					return

				case <-i.quit:
					return
				}

			case <-client.cancelChan:
				return

			case <-i.quit:
				return
			}
		}
	}()

	i.notificationClientMux.Lock()
	i.notificationClients[client.id] = client
	i.notificationClientMux.Unlock()

	// Query the database to see if based on the provided addIndex and
	// settledIndex we need to deliver any backlog notifications.
	err := i.deliverBacklogEvents(ctx, client)
	if err != nil {
		return nil, err
	}

	log.Infof("New invoice subscription client: id=%v", client.id)

	return client, nil
}

// SubscribeSingleInvoice returns an SingleInvoiceSubscription which allows the
// caller to receive async notifications for a specific invoice.
func (i *InvoiceRegistry) SubscribeSingleInvoice(ctx context.Context,
	hash lntypes.Hash) (*SingleInvoiceSubscription, error) {

	if i.v2 != nil {
		return i.v2.subscribeSingle(ctx, hash)
	}

	client := &SingleInvoiceSubscription{
		Updates: make(chan *Invoice),
		invoiceSubscriptionKit: invoiceSubscriptionKit{
			quit:             i.quit,
			ntfnQueue:        queue.NewConcurrentQueue(20),
			cancelChan:       make(chan struct{}),
			backlogDelivered: make(chan struct{}),
		},
		invoiceRef: InvoiceRefByHash(hash),
	}
	client.ntfnQueue.Start()

	// This notifies other goroutines that the backlog phase is done.
	defer close(client.backlogDelivered)

	// Always increment by 1 first, and our client ID will start with 1,
	// not 0.
	client.id = atomic.AddUint32(&i.nextClientID, 1)

	// Before we register this new invoice subscription, we'll launch a new
	// goroutine that will proxy all notifications appended to the end of
	// the concurrent queue to the two client-side channels the caller will
	// feed off of.
	i.wg.Add(1)
	go func() {
		defer i.wg.Done()
		defer i.deleteClient(client.id)

		for {
			select {
			// A new invoice event has been sent by the
			// invoiceRegistry. We will dispatch the event to the
			// client.
			case ntfn := <-client.ntfnQueue.ChanOut():
				invoiceEvent := ntfn.(*invoiceEvent)

				select {
				case client.Updates <- invoiceEvent.invoice:

				case <-client.cancelChan:
					return

				case <-i.quit:
					return
				}

			case <-client.cancelChan:
				return

			case <-i.quit:
				return
			}
		}
	}()

	i.notificationClientMux.Lock()
	i.singleNotificationClients[client.id] = client
	i.notificationClientMux.Unlock()

	err := i.deliverSingleBacklogEvents(ctx, client)
	if err != nil {
		return nil, err
	}

	log.Infof("New single invoice subscription client: id=%v, ref=%v",
		client.id, client.invoiceRef)

	return client, nil
}

// notifyHodlSubscribers sends out the htlc resolution to all current
// subscribers.
func (i *InvoiceRegistry) notifyHodlSubscribers(htlcResolution HtlcResolution) {
	i.hodlSubscriptionsMux.Lock()
	defer i.hodlSubscriptionsMux.Unlock()

	key := htlcResolution.CircuitKey()
	subscribers := i.hodlSubscriptions[key]

	// An htlc that NotifyExitHopHtlc is processing keeps the resolution
	// for the subscription of its caller.
	if len(subscribers) == 0 {
		if res, ok := i.hodlWatches[key]; ok && res == nil {
			i.hodlWatches[key] = htlcResolution
		}
		delete(i.hodlSubscriptions, key)

		return
	}

	// Notify all interested subscribers and remove subscription from both
	// maps. The subscription can be removed as there only ever will be a
	// single resolution for each hash.
	for subscriber := range subscribers {
		select {
		case subscriber <- htlcResolution:
		case <-i.quit:
			return
		}

		delete(
			i.hodlReverseSubscriptions[subscriber],
			htlcResolution.CircuitKey(),
		)
	}

	delete(i.hodlSubscriptions, htlcResolution.CircuitKey())
}

// watchHodl starts to keep the first resolution of the htlc that finds no
// subscriber, until unwatchHodl.
func (i *InvoiceRegistry) watchHodl(circuitKey CircuitKey) {
	i.hodlSubscriptionsMux.Lock()
	defer i.hodlSubscriptionsMux.Unlock()

	i.hodlWatches[circuitKey] = nil
}

// unwatchHodl stops to keep the resolution of the htlc.
func (i *InvoiceRegistry) unwatchHodl(circuitKey CircuitKey) {
	i.hodlSubscriptionsMux.Lock()
	defer i.hodlSubscriptionsMux.Unlock()

	delete(i.hodlWatches, circuitKey)
}

// hodlSubscribe adds a new invoice subscription. If replayed is set, the htlc
// is watched and it got a resolution since watchHodl, it returns that
// resolution and adds no subscription. replayed tells that the htlc was in the
// invoice when the caller read it: a resolution kept for an htlc that the
// caller added is for an earlier acceptance of the htlc that is gone.
func (i *InvoiceRegistry) hodlSubscribe(subscriber chan<- interface{},
	circuitKey CircuitKey, replayed bool) HtlcResolution {

	i.hodlSubscriptionsMux.Lock()
	defer i.hodlSubscriptionsMux.Unlock()

	missed := i.hodlWatches[circuitKey]
	if replayed && missed != nil {
		log.Debugf("Hodl subscribe for %v: already resolved",
			circuitKey)

		return missed
	}

	log.Debugf("Hodl subscribe for %v", circuitKey)

	subscriptions, ok := i.hodlSubscriptions[circuitKey]
	if !ok {
		subscriptions = make(map[chan<- interface{}]struct{})
		i.hodlSubscriptions[circuitKey] = subscriptions
	}
	subscriptions[subscriber] = struct{}{}

	reverseSubscriptions, ok := i.hodlReverseSubscriptions[subscriber]
	if !ok {
		reverseSubscriptions = make(map[CircuitKey]struct{})
		i.hodlReverseSubscriptions[subscriber] = reverseSubscriptions
	}
	reverseSubscriptions[circuitKey] = struct{}{}

	return nil
}

// HodlUnsubscribeAll cancels the subscription.
func (i *InvoiceRegistry) HodlUnsubscribeAll(subscriber chan<- interface{}) {
	if i.v2 != nil {
		// This only fails on shutdown, and then nothing is sent
		// anymore.
		_ = i.v2.ask(&v2Unsubscribe{sub: subscriber})

		return
	}

	i.hodlSubscriptionsMux.Lock()
	defer i.hodlSubscriptionsMux.Unlock()

	hashes := i.hodlReverseSubscriptions[subscriber]
	for hash := range hashes {
		delete(i.hodlSubscriptions[hash], subscriber)
	}

	delete(i.hodlReverseSubscriptions, subscriber)
}

// copySingleClients copies i.SingleInvoiceSubscription inside a lock. This is
// useful when we need to iterate the map to send notifications.
func (i *InvoiceRegistry) copySingleClients() map[uint32]*SingleInvoiceSubscription { //nolint:ll
	i.notificationClientMux.RLock()
	defer i.notificationClientMux.RUnlock()

	clients := make(map[uint32]*SingleInvoiceSubscription)
	for k, v := range i.singleNotificationClients {
		clients[k] = v
	}
	return clients
}

// copyClients copies i.notificationClients inside a lock. This is useful when
// we need to iterate the map to send notifications.
func (i *InvoiceRegistry) copyClients() map[uint32]*InvoiceSubscription {
	i.notificationClientMux.RLock()
	defer i.notificationClientMux.RUnlock()

	clients := make(map[uint32]*InvoiceSubscription)
	for k, v := range i.notificationClients {
		clients[k] = v
	}
	return clients
}

// deleteClient removes a client by its ID inside a lock. Noop if the client is
// not found.
func (i *InvoiceRegistry) deleteClient(clientID uint32) {
	i.notificationClientMux.Lock()
	defer i.notificationClientMux.Unlock()

	log.Infof("Cancelling invoice subscription for client=%v", clientID)
	delete(i.notificationClients, clientID)
	delete(i.singleNotificationClients, clientID)
}
