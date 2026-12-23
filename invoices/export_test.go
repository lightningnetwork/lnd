package invoices

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/lightningnetwork/lnd/invoices/invfsm"
	"github.com/lightningnetwork/lnd/lntypes"
)

// timeoutHtlc runs the MPP timer of a held HTLC, whatever the time is. After an
// unknown write, the registry reads the row before it acts on a timer.
func (r *registryV2) timeoutHtlc(ref InvoiceRef, key CircuitKey) error {
	t := &v2Turn{ctx: r.ctx}
	err := r.ask(&v2Call{call: func() {
		switch {
		case ref.PayHash() != nil:
			t.hash = *ref.PayHash()

		case ref.PayAddr() != nil:
			t.hash = r.addrs[*ref.PayAddr()]
		}
		e, ok := r.entries[t.hash]
		if !ok {
			return
		}

		if inv := idleEntry(e); inv.Stale {
			r.begin(e, t, invfsm.Request{Op: invfsm.OpRefresh})
		}

		// The timer is gone together with the hold.
		inv := idleEntry(e)
		held := slices.ContainsFunc(
			inv.Holds, func(h invfsm.Hold) bool {
				return h.Key == fsmKey(key)
			},
		)
		if held && !inv.Stale {
			r.begin(e, t, invfsm.Request{
				Op: invfsm.OpTimeout, Key: fsmKey(key),
			})
		}
		r.finish(e)
	}})
	if err != nil {
		return err
	}
	if t.fault != nil {
		return t.fault
	}
	if !isNoInvoiceRow(t.err) {
		return t.err
	}

	return nil
}

// idleEntry returns what an entry knows between two messages.
func idleEntry(e *v2Entry) invfsm.Entry {
	if idle, ok := e.state.(*invfsm.Idle); ok {
		return idle.Inv
	}

	return invfsm.Entry{}
}

// CheckIndexes compares the indexes of the registry with its entries. The actor
// does it, since it owns both. A registry that stopped has nothing to check.
func (i *InvoiceRegistry) CheckIndexes() error {
	if i.v2 == nil {
		return nil
	}

	var err error
	stopped := i.v2.ask(&v2Call{call: func() {
		err = i.v2.checkIndexes()
	}})
	if stopped != nil {
		return nil
	}

	return err
}

// checkIndexes returns an error for each index that is not what the entries
// say.
func (r *registryV2) checkIndexes() error {
	var (
		errs    []error
		pending = make(map[CircuitKey]lntypes.Hash)
		waiting = make(map[lntypes.Hash]*v2Entry)
		heights = make(map[lntypes.Hash]*v2Entry)
	)
	fail := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}

	// A client that ended gets no events.
	ended := func(id uint32, kit *invoiceSubscriptionKit) {
		select {
		case <-kit.cancelChan:
			fail("client %d ended", id)
		default:
		}
	}
	r.reg.notificationClientMux.RLock()
	for id, client := range r.reg.notificationClients {
		ended(id, &client.invoiceSubscriptionKit)
	}
	for id, client := range r.reg.singleNotificationClients {
		ended(id, &client.invoiceSubscriptionKit)
	}
	r.reg.notificationClientMux.RUnlock()

	for hash, e := range r.entries {
		idle, ok := e.state.(*invfsm.Idle)
		if !ok {
			fail("entry %v is in state %v", hash, e.state)
			continue
		}
		inv := idle.Inv

		for _, key := range inv.Pending {
			pending[circuitKey(key)] = hash
		}
		if len(inv.Waiters) > 0 {
			waiting[hash] = e
		}
		if inv.HeightBound() {
			heights[hash] = e
		}

		next := inv.NextWake()
		switch {
		case e.hash != hash:
			fail("entry %v is stored as %v", e.hash, hash)

		case inv.Idle():
			fail("entry %v has nothing left to do", hash)

		case inv.Memory != (e.set != nil):
			fail("entry %v lost or kept its memory set", hash)

		case next != 0 && (e.wake == 0 || e.wake > next):
			fail("entry %v wakes at %d, not at %d", hash, e.wake,
				next)
		}

		for _, waiter := range inv.Waiters {
			if _, ok := r.subs[waiter.Sub]; !ok {
				fail("entry %v has a waiter without a channel",
					hash)
			}
		}
		if e.addr != BlankPayAddr {
			if other := r.addrs[e.addr]; other != hash {
				fail("address of entry %v leads to %v", hash,
					other)
			}
		}
	}

	if !maps.Equal(pending, r.pending) {
		fail("pending index has %d HTLCs, not %d", len(r.pending),
			len(pending))
	}
	if !maps.Equal(waiting, r.waiting) {
		fail("waiting index has %d entries, not %d", len(r.waiting),
			len(waiting))
	}
	if !maps.Equal(heights, r.heights) {
		fail("height index has %d entries, not %d", len(r.heights),
			len(heights))
	}
	for addr, hash := range r.addrs {
		if e, ok := r.entries[hash]; !ok || e.addr != addr {
			fail("address index leads to %v", hash)
		}
	}

	// A claim is open until a read says whether the row is there.
	for hash, e := range r.claims {
		if r.entries[hash] != e || !idleEntry(e).Stale {
			fail("claim of %v is settled", hash)
		}
	}
	if len(r.subs) != len(r.subIDs) {
		fail("%d channels with %d numbers", len(r.subs), len(r.subIDs))
	}

	return errors.Join(errs...)
}

// sets returns the hashes of the memory sets.
func (r *registryV2) sets() []lntypes.Hash {
	var hashes []lntypes.Hash
	_ = r.ask(&v2Call{call: func() {
		for hash, e := range r.entries {
			if e.set != nil {
				hashes = append(hashes, hash)
			}
		}
	}})

	return hashes
}

// CancelSingleHtlc runs the cancel of an HTLC timer for the tests.
func (i *InvoiceRegistry) CancelSingleHtlc(ref InvoiceRef, key CircuitKey,
	result FailResolutionResult) error {

	if i.v2 != nil {
		return i.v2.timeoutHtlc(ref, key)
	}

	return i.cancelSingleHtlc(ref, key, result)
}

// HasBolt12Set returns whether the registry holds a BOLT 12 memory set for
// the hash, for the tests.
func (i *InvoiceRegistry) HasBolt12Set(hash lntypes.Hash) bool {
	if i.v2 != nil {
		return slices.Contains(i.v2.sets(), hash)
	}

	snapshot, err := i.bolt12SetSnapshot(hash)

	return err == nil && snapshot != nil
}

// Bolt12SetCount returns the number of BOLT 12 memory sets for the tests. An
// actor that is retiring holds no set, so it is not counted.
func (i *InvoiceRegistry) Bolt12SetCount() int {
	if i.v2 != nil {
		return len(i.v2.sets())
	}

	i.bolt12SetsMtx.Lock()
	hashes := make([]lntypes.Hash, 0, len(i.bolt12Sets))
	for hash := range i.bolt12Sets {
		hashes = append(hashes, hash)
	}
	i.bolt12SetsMtx.Unlock()

	var count int
	for _, hash := range hashes {
		if i.HasBolt12Set(hash) {
			count++
		}
	}

	return count
}

// Bolt12SetActors returns the number of BOLT 12 set actors of the registry.
func (i *InvoiceRegistry) Bolt12SetActors() int {
	if i.v2 != nil {
		return len(i.v2.sets())
	}

	i.bolt12SetsMtx.Lock()
	defer i.bolt12SetsMtx.Unlock()

	return len(i.bolt12Sets)
}

// SetBeforeHodlSubscribe sets a hook that runs right before NotifyExitHopHtlc
// subscribes the caller to the resolution of a held HTLC. It must be set
// before the HTLC is sent to the registry.
func (i *InvoiceRegistry) SetBeforeHodlSubscribe(hook func(CircuitKey)) {
	i.beforeHodlSubscribe = hook
}

// NotifyHodlSubscribers sends a resolution to the subscribers of its HTLC, as
// the registry does after an update. The second implementation only sends a
// resolution to who waits for it in the same turn, so there it does nothing.
func (i *InvoiceRegistry) NotifyHodlSubscribers(res HtlcResolution) {
	if i.v2 != nil {
		return
	}

	i.notifyHodlSubscribers(res)
}
