package bolt12fsm

// HtlcKey identifies an HTLC inside the state machine. It stands for the
// circuit key (channel id and HTLC id); the caller interns circuit keys
// into HtlcKeys.
type HtlcKey uint64

// HtlcState is the state of an HTLC of a memory set, as the invoice records
// it.
type HtlcState uint64

const (
	// HtlcAccepted is an HTLC that the set holds and that waits for its
	// outcome.
	HtlcAccepted HtlcState = 1

	// HtlcCanceled is an HTLC that the set canceled. Its record stays in
	// the set.
	HtlcCanceled HtlcState = 2

	// HtlcSettled is an HTLC that got the preimage (PendingSettle or
	// Settled).
	HtlcSettled HtlcState = 3
)

// Htlc is one HTLC record of a memory set.
type Htlc struct {
	// Key is the interned circuit key.
	Key HtlcKey

	// State is the recorded state of the HTLC.
	State HtlcState
}

// Set is the memory set a request starts from: none, or a held set with the
// records of its HTLCs.
type Set struct {
	// Held reports that the hash has a memory set.
	Held bool

	// Htlcs are the records of the memory set. It is empty when Held is
	// false.
	Htlcs []Htlc
}

// Contract is the contract state of the evaluated invoice, reduced to what
// the state machine decides on.
type Contract uint64

const (
	// ContractOpen is an invoice that still takes HTLCs.
	ContractOpen Contract = 0

	// ContractReleased is an invoice that released its preimage
	// (PendingSettle or Settled).
	ContractReleased Contract = 1

	// ContractCanceled is a canceled invoice.
	ContractCanceled Contract = 2
)

// Op is the kind of request the state machine serves.
type Op uint64

const (
	// OpNone is no request.
	OpNone Op = 0

	// OpArrive is the classification of an arriving HTLC: which invoice
	// it is for, and whether it may join the memory set.
	OpArrive Op = 1

	// OpHtlc is the update of the set by an HTLC that the generic checks
	// passed.
	OpHtlc Op = 2

	// OpTimer is the cancel of one held HTLC by its MPP timer.
	OpTimer Op = 3

	// OpCancel is the cancel of the invoice of the hash.
	OpCancel Op = 4
)

// Request is the request a waiting state serves.
type Request struct {
	// Op is the request kind.
	Op Op

	// Key is the HTLC of the request. It is zero for OpCancel.
	Key HtlcKey

	// Material reports that the HTLC carries an invoice envelope and a
	// path id and that the caller can rebuild invoices.
	Material bool

	// RefHasHash reports that the HTLC's invoice reference has a payment
	// hash, so its lookup can see the memory set.
	RefHasHash bool

	// Spontaneous reports that the caller made a new spontaneous
	// invoice for the HTLC (keysend or AMP).
	Spontaneous bool

	// InMemory records that the arrival lookup found no row and the
	// memory set of the hash.
	InMemory bool

	// Rebuilt reports that the update runs with a rebuilt invoice, which
	// becomes the set when no memory set exists.
	Rebuilt bool
}

// ResKind is the kind of resolution the generic evaluation gave the HTLC of
// an OpHtlc update.
type ResKind uint64

const (
	// ResNone is no resolution.
	ResNone ResKind = 0

	// ResAccept holds the HTLC.
	ResAccept ResKind = 1

	// ResSettle settles the HTLC.
	ResSettle ResKind = 2

	// ResFail fails the HTLC with the verdict's own result.
	ResFail ResKind = 3
)

// Verdict is what the generic update logic decided for the HTLC of the
// request.
type Verdict struct {
	// Res is the resolution of the HTLC.
	Res ResKind

	// SetFailure reports a fail result that applies to the whole HTLC
	// set, so the canceled HTLCs of the set are failed too.
	SetFailure bool

	// Notify reports that the invoice clients learn the update.
	Notify bool
}

// LookupResult is the result of a row lookup.
type LookupResult uint64

const (
	// LookupNone means no row matches (not found, or no invoices).
	LookupNone LookupResult = 0

	// LookupRow means a row matches. For a lookup by payment hash, the
	// event's Own field says whether it is the row of this set.
	LookupRow LookupResult = 1

	// LookupEquivocation means the reference matches rows of different
	// invoices: a row of another invoice holds the payment hash.
	LookupEquivocation LookupResult = 2

	// LookupFault is any other store error.
	LookupFault LookupResult = 3
)

// WriteResult is the result of the write of a set's row.
type WriteResult uint64

const (
	// WriteOK means the row was committed and the commit was
	// acknowledged.
	WriteOK WriteResult = 0

	// WriteDuplicate means a row of another invoice holds the payment hash
	// or the payment address, so the set's row can never be written.
	WriteDuplicate WriteResult = 1

	// WriteFault is any other store error. The row may or may not have
	// been committed (a lost acknowledgement looks the same).
	WriteFault WriteResult = 2
)

// Base is the invoice an arrival or an update continues with.
type Base uint64

const (
	// BaseRow is the invoice row (or the absence of one): the request
	// continues on the store, outside the set.
	BaseRow Base = 1

	// BaseSpontaneous is the new spontaneous invoice of the caller.
	BaseSpontaneous Base = 2

	// BaseMemory is a copy of the memory set.
	BaseMemory Base = 3

	// BaseRebuilt is the rebuilt invoice.
	BaseRebuilt Base = 4
)

// FailCode is the result an HTLC fails with.
type FailCode uint64

const (
	// CodeInvoiceNotFound is ResultInvoiceNotFound.
	CodeInvoiceNotFound FailCode = 1

	// CodeReplayToCanceled is ResultReplayToCanceled.
	CodeReplayToCanceled FailCode = 2

	// CodeCanceled is ResultCanceled.
	CodeCanceled FailCode = 3

	// CodeMppTimeout is ResultMppTimeout.
	CodeMppTimeout FailCode = 4

	// CodeVerdict is the fail result of the generic evaluation.
	CodeVerdict FailCode = 5
)

// Cause says why an error goes to the caller.
type Cause uint64

const (
	// CauseStore is a store error of a lookup or a write.
	CauseStore Cause = 1

	// CauseUpdate is an error of the generic evaluation, or a verdict the
	// state machine cannot apply.
	CauseUpdate Cause = 2

	// CauseForeign is ErrInvRefEquivocation for a cancel: a row of
	// another invoice holds the hash. It never goes to a link.
	CauseForeign Cause = 3

	// CauseHashHeld refuses AddInvoice: a memory set holds the hash, so a
	// new row under it is a duplicate. It never goes to a link.
	CauseHashHeld Cause = 4
)

// StateOf returns the recorded state of key in htlcs, or zero when the set
// has no record of it.
func StateOf(htlcs []Htlc, key HtlcKey) HtlcState {
	for _, h := range htlcs {
		if h.Key == key {
			return h.State
		}
	}

	return 0
}

// CopyHtlcs returns a copy of htlcs that shares no backing array with it.
func CopyHtlcs(htlcs []Htlc) []Htlc {
	if len(htlcs) == 0 {
		return nil
	}

	out := make([]Htlc, len(htlcs))
	copy(out, htlcs)

	return out
}

// containsKey reports whether htlcs has a record of key.
func containsKey(htlcs []Htlc, key HtlcKey) bool {
	return StateOf(htlcs, key) != 0
}

// anyAccepted reports whether htlcs has an accepted record.
func anyAccepted(htlcs []Htlc) bool {
	for _, h := range htlcs {
		if h.State == HtlcAccepted {
			return true
		}
	}

	return false
}
