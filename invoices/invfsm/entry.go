package invfsm

// Hold is an HTLC that a link or a resolver handed in since the start, and
// that is accepted.
type Hold struct {
	// Key names the HTLC.
	Key HtlcKey

	// AcceptHeight is the height at which the HTLC was accepted.
	AcceptHeight uint64

	// Deadline is the time at which the MPP timer of the HTLC ends. It
	// only counts while the invoice is open.
	Deadline uint64
}

// Waiter is a subscriber that waits for the resolution of a held HTLC.
type Waiter struct {
	// Key names the HTLC.
	Key HtlcKey

	// Sub names the subscriber.
	Sub uint64
}

// Entry is what the registry knows about one invoice. Apart from the holds, the
// waiters and what the clients were told, it is a copy of the row.
type Entry struct {
	// State is the state of the invoice as we last saw it. It is zero if
	// there is no invoice.
	State InvoiceState

	// ExpiresAt is the expiry time of the invoice, or zero.
	ExpiresAt uint64

	// ForceExpiry is true if the expiry time also ends an accepted
	// invoice.
	ForceExpiry bool

	// MinExpiry is the lowest expiry height of the accepted HTLCs.
	MinExpiry uint64

	// Memory is true if the content is a memory set, which has no row yet.
	Memory bool

	// Unpaid is true if we added the row for an HTLC, and the HTLC is not
	// recorded on it.
	Unpaid bool

	// Stale is true if the row can differ from this entry, since a read or
	// a write failed.
	Stale bool

	// RetryAt is the time of the next read of a stale entry.
	RetryAt uint64

	// Fails counts the failures since the last read that worked.
	Fails uint64

	// Cause is why the write that made this entry stale canceled HTLCs, if
	// it did.
	Cause Reason

	// Fresh is true if this registry added the invoice, and the clients
	// were not told yet.
	Fresh bool

	// Doubt is true if the insert of the row had an unknown result. The row
	// that we find may be one that was there before.
	Doubt bool

	// Told is the last state of the invoice that the clients were told. It
	// is zero if they weren't told any.
	Told InvoiceState

	// ToldSet is the highest settle index of the AMP sets that the clients
	// were told.
	ToldSet uint64

	// Holds are the held HTLCs.
	Holds []Hold

	// Waiters wait for the held HTLCs.
	Waiters []Waiter

	// Pending are the HTLCs that wait for their final outcome.
	Pending []HtlcKey
}

// Idle returns true if nothing is left to do for the invoice, so that the
// entry can go.
func (e Entry) Idle() bool {
	if e.Stale || e.Memory {
		return false
	}
	if e.State == InvoiceOpen || e.State == InvoiceAccepted {
		return false
	}

	return len(e.Holds) == 0 && len(e.Pending) == 0
}

// HeightBound returns true if a new block can make something due.
func (e Entry) HeightBound() bool {
	return e.State == InvoiceAccepted && !e.Stale
}

// NextWake returns the time at which something becomes due, or zero if no time
// is.
func (e Entry) NextWake() uint64 {
	if e.Stale {
		return e.RetryAt
	}

	var next uint64
	if e.expires() {
		next = e.ExpiresAt
	}
	if e.State == InvoiceOpen {
		for _, h := range e.Holds {
			if next == 0 || h.Deadline < next {
				next = h.Deadline
			}
		}
	}

	return next
}

// expires returns true if the expiry time of the invoice counts. The MPP
// timers of its HTLCs end a memory set.
func (e Entry) expires() bool {
	if e.Memory || e.ExpiresAt == 0 {
		return false
	}

	return e.State == InvoiceOpen ||
		e.State == InvoiceAccepted && e.ForceExpiry
}

// due returns the request that is due at the time and height. The operation of
// the request is OpNone if there is none.
func (e Entry) due(now, height uint64) Request {
	if e.Stale {
		if now >= e.RetryAt {
			return Request{Op: OpRefresh}
		}

		return Request{}
	}

	if e.State == InvoiceOpen {
		for _, h := range e.Holds {
			if now >= h.Deadline {
				return Request{Op: OpTimeout, Key: h.Key}
			}
		}
	}

	if e.expires() && now >= e.ExpiresAt {
		return Request{Op: OpCancel, Force: e.ForceExpiry, Due: true}
	}

	if e.State == InvoiceAccepted && height >= e.MinExpiry {
		return Request{Op: OpCancel, Force: true, Due: true}
	}

	return Request{}
}

// attach adds the hold of an accepted HTLC and its waiter. A subscriber of zero
// adds no waiter.
func (e Entry) attach(h Htlc, sub uint64) Entry {
	e = e.hold(Hold{
		Key:          h.Key,
		AcceptHeight: h.AcceptHeight,
		Deadline:     h.Deadline,
	})

	w := Waiter{Key: h.Key, Sub: sub}
	if sub == 0 || hasWaiter(e.Waiters, w) {
		return e
	}

	// The slice of the entry that we were given stays as it is.
	var waiters []Waiter
	waiters = append(waiters, e.Waiters...)
	waiters = append(waiters, w)
	e.Waiters = waiters

	return e
}

// hold adds a hold, unless the HTLC has one.
func (e Entry) hold(h Hold) Entry {
	if hasHold(e.Holds, h.Key) {
		return e
	}

	// The slice of the entry that we were given stays as it is.
	var holds []Hold
	holds = append(holds, e.Holds...)
	holds = append(holds, h)
	e.Holds = holds

	return e
}

// hasHold returns true if the HTLC is held.
func hasHold(holds []Hold, key HtlcKey) bool {
	for _, h := range holds {
		if h.Key == key {
			return true
		}
	}

	return false
}

// hasWaiter returns true if the waiter is in the list.
func hasWaiter(waiters []Waiter, w Waiter) bool {
	for _, have := range waiters {
		if have == w {
			return true
		}
	}

	return false
}

// detach drops the waiters of a subscriber. The holds stay, and so do their MPP
// timers.
func (e Entry) detach(sub uint64) Entry {
	var waiters []Waiter
	for _, w := range e.Waiters {
		if w.Sub != sub {
			waiters = append(waiters, w)
		}
	}
	e.Waiters = waiters

	return e
}

// unsure keeps a hold for a fresh HTLC whose write has an unknown result. If
// the HTLC turns out to be accepted, then its MPP timer runs even if the link
// never comes back.
func (e Entry) unsure(req Request) Entry {
	if req.Op != OpPay {
		return e
	}

	return e.hold(Hold{Key: req.Key})
}

// failed marks the entry stale after a read or a write that failed.
func (e Entry) failed(now uint64, env Environment) Entry {
	delay := env.RetryMin
	for i := uint64(0); i < e.Fails && delay < env.RetryMax; i++ {
		delay = 2 * delay
	}
	if delay > env.RetryMax {
		delay = env.RetryMax
	}

	e.Stale = true
	e.RetryAt = now + delay
	e.Fails++

	return e
}

// publish brings the entry in line with a row, and returns the effects that
// make the links and the clients follow. The cause is why the last write
// canceled HTLCs.
func (e Entry) publish(r *Row, cause Reason, env Environment) (Entry,
	[]Effect) {

	e, effects := e.resolve(r, cause)

	e.State = r.State
	e.ExpiresAt = r.ExpiresAt
	e.ForceExpiry = r.ForceExpiry
	if !r.Partial {
		e.MinExpiry = r.MinExpiry()
		e.Pending = pendingOf(r)
	}

	// The clients learn of a memory set once it has a row.
	if e.Memory {
		return e, effects
	}

	return e.tell(r, effects, env)
}

// resolve resolves the held HTLCs that the row resolved.
func (e Entry) resolve(r *Row, cause Reason) (Entry, []Effect) {
	var (
		holds   []Hold
		waiters []Waiter
		effects []Effect
	)
	for _, h := range e.Holds {
		rec, ok := r.Find(h.Key)
		switch {
		// The HTLC is still held. A row of one AMP set says nothing
		// about the HTLCs of the other sets.
		case ok && rec.State == HtlcAccepted, !ok && r.Partial:
			if ok {
				h.AcceptHeight = rec.AcceptHeight
				h.Deadline = rec.Deadline
			}
			holds = append(holds, h)
			for _, w := range e.Waiters {
				if w.Key == h.Key {
					waiters = append(waiters, w)
				}
			}

		case ok && rec.State.Released():
			for _, w := range e.Waiters {
				if w.Key == h.Key {
					effects = append(effects, SettleHtlc{
						Key: h.Key, Sub: w.Sub,
					})
				}
			}

		default:
			why := cause
			if !ok {
				why = ReasonNotFound
			}
			effects = append(
				effects, failWaiters(h, e.Waiters, why)...,
			)
		}
	}

	e.Holds = holds
	e.Waiters = waiters

	return e, effects
}

// failWaiters fails a held HTLC to its waiters.
func failWaiters(h Hold, waiters []Waiter, why Reason) []Effect {
	var effects []Effect
	for _, w := range waiters {
		if w.Key == h.Key {
			effects = append(effects, FailHtlc{
				Key:          h.Key,
				Sub:          w.Sub,
				AcceptHeight: h.AcceptHeight,
				Why:          why,
			})
		}
	}

	return effects
}

// pendingOf returns the HTLCs of a row that wait for their final outcome.
func pendingOf(r *Row) []HtlcKey {
	var pending []HtlcKey
	for _, h := range r.Htlcs {
		if h.State == HtlcPending {
			pending = append(pending, h.Key)
		}
	}

	return pending
}

// tell adds the effects that tell the clients of a new state.
func (e Entry) tell(r *Row, effects []Effect, env Environment) (Entry,
	[]Effect) {

	// An invoice that was there before us is not news.
	if e.Told == 0 && !e.Fresh {
		e.Told = r.State
		e.ToldSet = r.SetSettle

		return e, effects
	}

	if e.Fresh {
		e.Fresh = false
		e.Told = InvoiceOpen
		effects = append(effects, TellAdded{})
	}

	if r.State != e.Told {
		e.Told = r.State
		effects = append(effects, TellState{})

		// The row has to answer replays if a preimage was let go.
		if r.State == InvoiceCanceled && env.Collect &&
			!r.Disclosed() {

			effects = append(effects, CollectRow{})
		}
	}

	if r.SetSettle > e.ToldSet {
		effects = append(effects, TellSets{After: e.ToldSet})
		e.ToldSet = r.SetSettle
	}

	return e, effects
}

// gone fails the held HTLCs of an invoice that is no longer there, and returns
// an empty entry.
func (e Entry) gone() (Entry, []Effect) {
	var effects []Effect
	for _, h := range e.Holds {
		effects = append(
			effects, failWaiters(h, e.Waiters, ReasonNotFound)...,
		)
	}

	return Entry{}, effects
}
