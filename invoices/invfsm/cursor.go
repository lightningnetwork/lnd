package invfsm

// Cursor is how far a client that listens to all invoices got in one of the
// two series of events, the added or the settled invoices. Each event has an
// index, and the indexes grow in the order in which the store commits.
type Cursor struct {
	// Known is false for a client that named no index. It gets the events
	// from now on, and each of them comes once.
	Known bool

	// Last is the highest index that the client has seen.
	Last uint64
}

// Offer is what a client does with an event.
type Offer uint64

const (
	// OfferSkip drops an event that was delivered before.
	OfferSkip Offer = 0

	// OfferDeliver delivers the event.
	OfferDeliver Offer = 1

	// OfferFill reads the events after the cursor from the store, since
	// there are indexes between the cursor and the event.
	OfferFill Offer = 2
)

// NewCursor returns the cursor of a client that has seen all events up to the
// index. Zero stands for a client that wants the events from now on.
func NewCursor(index uint64) Cursor {
	return Cursor{Known: index != 0, Last: index}
}

// Offer decides on an event with the index.
func (c Cursor) Offer(index uint64) Offer {
	if !c.Known || index == c.Last+1 {
		return OfferDeliver
	}
	if index > c.Last {
		return OfferFill
	}

	return OfferSkip
}

// Advance returns the cursor after an event with the index.
func (c Cursor) Advance(index uint64) Cursor {
	if index > c.Last {
		c.Last = index
	}

	return c
}
