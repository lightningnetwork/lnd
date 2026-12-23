package invfsm

// Op is what a request asks for.
type Op uint64

const (
	// OpNone is no request.
	OpNone Op = 0

	// OpLook asks for the recorded outcome of an HTLC, and waits for it if
	// the HTLC is held.
	OpLook Op = 1

	// OpPay pays the invoice with a fresh HTLC.
	OpPay Op = 2

	// OpAdd adds the invoice.
	OpAdd Op = 3

	// OpSettle releases a hold invoice.
	OpSettle Op = 4

	// OpCancel cancels the invoice.
	OpCancel Op = 5

	// OpExpire ends an HTLC that timed out on chain.
	OpExpire Op = 6

	// OpFinalize writes the final outcome of an HTLC.
	OpFinalize Op = 7

	// OpTimeout cancels an HTLC whose MPP timer ended.
	OpTimeout Op = 8

	// OpRefresh reads the row of a stale entry.
	OpRefresh Op = 9
)

// Source is where the invoice of a fresh HTLC comes from if it has no row.
type Source uint64

const (
	// SourceNone is an HTLC that needs a row.
	SourceNone Source = 0

	// SourceRebuilt is an HTLC with the BOLT 12 invoice that it pays. It
	// joins the memory set of the invoice, or starts one.
	SourceRebuilt Source = 1

	// SourceSpontaneous is a keysend or AMP HTLC that brings its own
	// invoice.
	SourceSpontaneous Source = 2
)

// Request is a request for one invoice.
type Request struct {
	// Op is what the request asks for.
	Op Op

	// Key names the HTLC of the request, if it has one.
	Key HtlcKey

	// Sub names the subscriber that waits if the HTLC is held. It is zero
	// if none does.
	Sub uint64

	// Source is where the invoice of OpPay comes from.
	Source Source

	// Force is true if OpCancel also cancels an accepted invoice.
	Force bool

	// Paid is the outcome of OpFinalize.
	Paid bool

	// Due is true for an OpCancel that the entry itself asked for.
	Due bool
}

// own returns true if the entry itself asked for the request, so that no
// caller waits for a reply.
func (r Request) own() bool {
	return r.Due || r.Op == OpTimeout || r.Op == OpRefresh
}

// Result is how a call to the store ended.
type Result uint64

const (
	// ResultOk means that the call did what it was asked to.
	ResultOk Result = 0

	// ResultMissing means that there is no row, or that the reference and
	// the row don't match.
	ResultMissing Result = 1

	// ResultRefused means that the store refused the call, and that
	// nothing was written.
	ResultRefused Result = 2

	// ResultUnknown means that the call failed. A write may have been
	// committed all the same.
	ResultUnknown Result = 3
)

// Event is an input of the state machine of an invoice.
type Event interface {
	eventSealed()
}

type (
	// Start starts a request.
	Start struct {
		// Req is the request.
		Req Request
	}

	// Tick asks what is due.
	Tick struct {
		// Now is the current time.
		Now uint64

		// Height is the lowest HTLC expiry that is still safe: the
		// current height plus the expiry delta.
		Height uint64
	}

	// Unsubscribe drops a subscriber.
	Unsubscribe struct {
		// Sub names the subscriber.
		Sub uint64
	}

	// Loaded answers Load.
	Loaded struct {
		// Res is how the read ended.
		Res Result

		// Invoice is the row. If there is none, then it is the content
		// of the memory set, if the entry has one.
		Invoice *Row

		// Now is the current time.
		Now uint64
	}

	// Evaluated answers Evaluate.
	Evaluated struct {
		// Invoice is the content of the memory set after the request.
		Invoice *Row

		// Why is the reason of a fail or refusal.
		Why Reason
	}

	// Added answers AddRow.
	Added struct {
		// Res is how the insert ended.
		Res Result

		// Invoice is the new row.
		Invoice *Row

		// Now is the current time.
		Now uint64
	}

	// Wrote answers Write.
	Wrote struct {
		// Res is how the write ended.
		Res Result

		// Invoice is the row after the write. It is only there for
		// ResultOk.
		Invoice *Row

		// Done is what the rules decided. For a write that failed, it
		// is what the last run of the rules decided.
		Done Decision

		// Now is the current time.
		Now uint64
	}

	// Removed answers Remove.
	Removed struct {
		// Res is how the delete ended.
		Res Result

		// Now is the current time.
		Now uint64
	}
)

func (Start) eventSealed()       {}
func (Tick) eventSealed()        {}
func (Unsubscribe) eventSealed() {}
func (Loaded) eventSealed()      {}
func (Evaluated) eventSealed()   {}
func (Added) eventSealed()       {}
func (Wrote) eventSealed()       {}
func (Removed) eventSealed()     {}

// Effect is an output of the state machine of an invoice.
type Effect interface {
	effectSealed()
}

// The queries. A transition emits at most one, as its last effect. The caller
// runs it and applies the answer as the next event.
type (
	// Load reads the row.
	Load struct{}

	// Evaluate runs the rules of the request on the memory set. The memory
	// set changes only with KeepSet.
	Evaluate struct {
		// Req is the request.
		Req Request
	}

	// AddRow inserts an invoice: the one of OpAdd, the one that a
	// spontaneous HTLC brought, or the evaluated memory set.
	AddRow struct {
		// Req is the request.
		Req Request
	}

	// Write runs the rules of the request on the row, in one transaction.
	Write struct {
		// Req is the request.
		Req Request
	}

	// Remove deletes the row that was added for an HTLC.
	Remove struct{}
)

// The commands. The caller runs them in order.
type (
	// KeepSet makes the evaluated invoice the content of the memory set.
	KeepSet struct{}

	// DropSet forgets the memory set.
	DropSet struct{}

	// SettleHtlc settles a held HTLC to a waiter.
	SettleHtlc struct {
		// Key names the HTLC.
		Key HtlcKey

		// Sub names the waiter.
		Sub uint64
	}

	// FailHtlc fails a held HTLC to a waiter.
	FailHtlc struct {
		// Key names the HTLC.
		Key HtlcKey

		// Sub names the waiter.
		Sub uint64

		// AcceptHeight is the height at which the HTLC was accepted.
		AcceptHeight uint64

		// Why is the reason.
		Why Reason
	}

	// TellAdded tells the clients of a new invoice.
	TellAdded struct{}

	// TellState tells the clients of a new state of the invoice.
	TellState struct{}

	// TellSets tells the clients of the AMP sets that settled with an index
	// after the given one.
	TellSets struct {
		// After is the last index that they were told.
		After uint64
	}

	// CollectRow deletes the row of a canceled invoice, if that works.
	CollectRow struct{}

	// Reply ends a request.
	Reply struct {
		// Kind is the answer.
		Kind ReplyKind

		// Why is the reason of ReplyFail and ReplyRefused.
		Why Reason
	}
)

func (Load) effectSealed()       {}
func (Evaluate) effectSealed()   {}
func (AddRow) effectSealed()     {}
func (Write) effectSealed()      {}
func (Remove) effectSealed()     {}
func (KeepSet) effectSealed()    {}
func (DropSet) effectSealed()    {}
func (SettleHtlc) effectSealed() {}
func (FailHtlc) effectSealed()   {}
func (TellAdded) effectSealed()  {}
func (TellState) effectSealed()  {}
func (TellSets) effectSealed()   {}
func (CollectRow) effectSealed() {}
func (Reply) effectSealed()      {}

// ReplyKind is the kind of an answer to a request.
type ReplyKind uint64

const (
	// ReplyDone means that the request did what it asked for, or that
	// there was nothing left to do.
	ReplyDone ReplyKind = 1

	// ReplyRefused means that the state of the invoice does not allow the
	// request.
	ReplyRefused ReplyKind = 2

	// ReplyError means that the store failed.
	ReplyError ReplyKind = 3

	// ReplyFresh means that there is an invoice, and that it has no record
	// of the HTLC.
	ReplyFresh ReplyKind = 4

	// ReplyMissing means that there is no invoice.
	ReplyMissing ReplyKind = 5

	// ReplySettle settles the HTLC of the request.
	ReplySettle ReplyKind = 6

	// ReplyFail fails the HTLC of the request.
	ReplyFail ReplyKind = 7

	// ReplyHeld holds the HTLC of the request. Its waiter hears the rest.
	ReplyHeld ReplyKind = 8
)

// Environment is the configuration. It holds plain values only, so a
// transition can't reach the world through it.
type Environment struct {
	// RetryMin is the delay before the first read of a stale entry.
	RetryMin uint64

	// RetryMax bounds that delay after more failures.
	RetryMax uint64

	// Collect is true if the row of a canceled invoice is deleted.
	Collect bool
}

// Name returns the name of the state machine.
func (e Environment) Name() string {
	return "invoice"
}
