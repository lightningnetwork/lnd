package sweep

import (
	"errors"
	"fmt"
	"math"
	"sync"
	"sync/atomic"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/rpcclient"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	"github.com/lightningnetwork/lnd/chainio"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/labels"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnutils"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/tlv"
)

var (
	// ErrInvalidBumpResult is returned when the bump result is invalid.
	ErrInvalidBumpResult = errors.New("invalid bump result")

	// ErrNotEnoughBudget is returned when the fee bumper decides the
	// current budget cannot cover the fee.
	ErrNotEnoughBudget = errors.New("not enough budget")

	// ErrLocktimeImmature is returned when sweeping an input whose
	// locktime is not reached.
	ErrLocktimeImmature = errors.New("immature input")

	// ErrTxNoOutput is returned when an output cannot be created during tx
	// preparation, usually due to the output being dust.
	ErrTxNoOutput = errors.New("tx has no output")

	// ErrUnknownSpent is returned when an unknown tx has spent an input in
	// the sweeping tx.
	ErrUnknownSpent = errors.New("unknown spend of input")

	// ErrInputMissing is returned when a given input no longer exists,
	// e.g., spending from an orphan tx.
	ErrInputMissing = errors.New("input no longer exists")

	// errSpendCheckFailed identifies an inconclusive spend check.
	errSpendCheckFailed = errors.New("spend check failed")

	// errMempoolRejected separates backend rejection of a constructed
	// candidate from failures that cannot provide diagnostic evidence.
	errMempoolRejected = errors.New("mempool rejected tx")

	// errProbeTxConstruction means the selected inputs cannot supply an
	// independently testable probe, so rejection cannot identify its
	// target.
	errProbeTxConstruction = errors.New("unable to construct probe tx")

	// errBadInputNotFound distinguishes a completed search with no
	// attributable singleton from a probe that could not be tested.
	errBadInputNotFound = errors.New("bad input not found")
)

var (
	// dummyChangePkScript is a dummy tapscript change script that's used
	// when we don't need a real address, just something that can be used
	// for fee estimation.
	dummyChangePkScript = []byte{
		0x51, 0x20,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
)

// Bumper defines an interface that can be used by other subsystems for fee
// bumping.
type Bumper interface {
	// Broadcast is used to publish the tx created from the given inputs
	// specified in the request. It handles the tx creation, broadcasts it,
	// and monitors its confirmation status for potential fee bumping. It
	// returns a chan that the caller can use to receive updates about the
	// broadcast result and potential RBF attempts.
	Broadcast(req *BumpRequest) <-chan *BumpResult

	// NotifyExclusiveGroup excludes alternatives to the winning input,
	// including requests whose tracked input has already been removed.
	NotifyExclusiveGroup(uint64, wire.OutPoint)
}

// BumpEvent represents the event of a fee bumping attempt.
type BumpEvent uint8

const (
	// TxPublished is sent when the broadcast attempt is finished.
	TxPublished BumpEvent = iota

	// TxFailed is sent when creation or broadcast fails but its inputs can
	// be retried, including fee constraints and transient mempool failures.
	// Retry can regroup inputs or adjust fees within the budget. A supplied
	// retry fee rate applies to the next attempt. Initialization can still
	// reject a zero rate delta and trigger re-estimation.
	// BadInput scopes an attributable failure; a mempool conflict keeps
	// that input retryable instead of terminal.
	//
	// TODO(yy): Remove the above usage once we remove sweeping non-CPFP
	// anchors.
	TxFailed

	// TxReplaced is sent when the original tx is replaced by a new one.
	TxReplaced

	// TxConfirmed is sent when the tx is confirmed.
	TxConfirmed

	// TxUnknownSpend is sent when at least one of the inputs is spent but
	// not by the current sweeping tx, this can happen when,
	// - a remote party has replaced our sweeping tx by spending the
	//   input(s), e.g., via the direct preimage spend on our outgoing HTLC.
	// - a third party has replaced our sweeping tx, e.g., the anchor output
	//   after 16 blocks.
	// - A previous sweeping tx has confirmed but the fee bumper is not
	//   aware of it, e.g., a restart happens right after the sweeping tx is
	//   broadcast and confirmed.
	TxUnknownSpend

	// TxFatal is sent when an error prevents retrying the inputs, such as a
	// known non-retryable rejection or a local initialization failure.
	// Unknown and transient mempool acceptance errors use TxFailed.
	// Per-input outcomes instead use TxFailed with BadInput set.
	TxFatal

	// sentinelEvent is used to check if an event is unknown.
	sentinelEvent
)

// String returns a human-readable string for the event.
func (e BumpEvent) String() string {
	switch e {
	case TxPublished:
		return "Published"
	case TxFailed:
		return "Failed"
	case TxReplaced:
		return "Replaced"
	case TxConfirmed:
		return "Confirmed"
	case TxUnknownSpend:
		return "UnknownSpend"
	case TxFatal:
		return "Fatal"
	default:
		return "Unknown"
	}
}

// Unknown returns true if the event is unknown.
func (e BumpEvent) Unknown() bool {
	return e >= sentinelEvent
}

// BumpRequest is used by the caller to give the Bumper the necessary info to
// create and manage potential fee bumps for a set of inputs.
type BumpRequest struct {
	// Budget gives the total amount that can be used as fees by these
	// inputs.
	Budget btcutil.Amount

	// TargetBudget is the set's full configured fee budget when it exceeds
	// Budget due to partial wallet funding. Zero when the request is
	// already funded to its configured budget.
	TargetBudget btcutil.Amount

	// TrackedCapacity is the fee capacity contributed by non-wallet inputs
	// in this request after accounting for required outputs. Populated
	// when TargetBudget exceeds Budget.
	TrackedCapacity btcutil.Amount

	// HasRequiredOutput reports whether any input in this request carries
	// a required output. Populated when TargetBudget exceeds Budget.
	HasRequiredOutput bool

	// Inputs is the set of inputs to sweep.
	Inputs []input.Input

	// ExclusiveGroup retains the input's mutually exclusive group after
	// its tracked sweeper entry is removed. Nil means no group membership.
	ExclusiveGroup *uint64

	// SoleTrackedInput identifies the tracked input when this request
	// sweeps exactly one tracked input (with or without wallet funders).
	// Nil when multiple tracked inputs are batched together.
	SoleTrackedInput *wire.OutPoint

	// DeadlineHeight is the block height at which the tx should be
	// confirmed.
	DeadlineHeight int32

	// DeliveryAddress is the script to send the change output to.
	DeliveryAddress lnwallet.AddrWithKey

	// MaxFeeRate is the maximum fee rate that can be used for fee bumping.
	MaxFeeRate chainfee.SatPerKWeight

	// StartingFeeRate is an optional parameter that can be used to specify
	// the initial fee rate to use for the fee function.
	StartingFeeRate fn.Option[chainfee.SatPerKWeight]

	// ExtraTxOut tracks if this bump request has an optional set of extra
	// outputs to add to the transaction.
	ExtraTxOut fn.Option[SweepOutput]

	// Immediate is used to specify that the tx should be broadcast
	// immediately.
	Immediate bool
}

// MaxFeeRateAllowed returns the maximum fee rate allowed for the given
// request. It calculates the feerate using the supplied budget and the weight,
// compares it with the specified MaxFeeRate, and returns the smaller of the
// two.
func (r *BumpRequest) MaxFeeRateAllowed() (chainfee.SatPerKWeight, error) {
	// We'll want to know if we have any blobs, as we need to factor this
	// into the max fee rate for this bump request.
	hasBlobs := fn.Any(r.Inputs, func(i input.Input) bool {
		return fn.MapOptionZ(
			i.ResolutionBlob(), func(b tlv.Blob) bool {
				return len(b) > 0
			},
		)
	})

	sweepAddrs := [][]byte{
		r.DeliveryAddress.DeliveryAddress,
	}

	// If we have blobs, then we'll add an extra sweep addr for the size
	// estimate below. We know that these blobs will also always be based on
	// p2tr addrs.
	if hasBlobs {
		// We need to pass in a real address, so we'll use a dummy
		// tapscript change script that's used elsewhere for tests.
		sweepAddrs = append(sweepAddrs, dummyChangePkScript)
	}

	// Get the size of the sweep tx, which will be used to calculate the
	// budget fee rate.
	size, err := calcSweepTxWeight(
		r.Inputs, sweepAddrs,
	)
	if err != nil {
		return 0, err
	}

	// Use the budget and MaxFeeRate to decide the max allowed fee rate.
	// This is needed as, when the input has a large value and the user
	// sets the budget to be proportional to the input value, the fee rate
	// can be very high and we need to make sure it doesn't exceed the max
	// fee rate.
	maxFeeRateAllowed := feeRateForBudget(r.Budget, size)

	if maxFeeRateAllowed > r.MaxFeeRate {
		log.Debugf("Budget feerate %v exceeds MaxFeeRate %v, use "+
			"MaxFeeRate instead, txWeight=%v", maxFeeRateAllowed,
			r.MaxFeeRate, size)

		return r.MaxFeeRate, nil
	}

	log.Debugf("Budget feerate %v below MaxFeeRate %v, use budget feerate "+
		"instead, txWeight=%v", maxFeeRateAllowed, r.MaxFeeRate, size)

	return maxFeeRateAllowed, nil
}

// feeRateForBudget returns the greatest nearest-rounded fee rate whose
// integral fee does not exceed the supplied budget.
func feeRateForBudget(budget btcutil.Amount,
	weight lntypes.WeightUnit) chainfee.SatPerKWeight {

	feeRate := chainfee.NewSatPerKWeight(budget, weight)
	if feeRate.FeeForWeight(weight) > budget {
		feeRate--
	}

	return feeRate
}

// calcSweepTxWeight calculates the weight of the sweep tx. It assumes a
// sweeping tx always has a single output(change).
func calcSweepTxWeight(inputs []input.Input,
	outputPkScript [][]byte) (lntypes.WeightUnit, error) {

	// Use a const fee rate as we only use the weight estimator to
	// calculate the size.
	const feeRate = 1

	// Initialize the tx weight estimator with,
	// - nil outputs as we only have one single change output.
	// - const fee rate as we don't care about the fees here.
	// - 0 maxfeerate as we don't care about fees here.
	//
	// TODO(yy): we should refactor the weight estimator to not require a
	// fee rate and max fee rate and make it a pure tx weight calculator.
	_, estimator, err := getWeightEstimate(
		inputs, nil, feeRate, 0, outputPkScript,
	)
	if err != nil {
		return 0, err
	}

	return estimator.weight(), nil
}

// BumpResult is used by the Bumper to send updates about the tx being
// broadcast.
type BumpResult struct {
	// Event is the type of event that the result is for.
	Event BumpEvent

	// Tx is the tx being broadcast.
	Tx *wire.MsgTx

	// ReplacedTx is the old, replaced tx if a fee bump is attempted.
	ReplacedTx *wire.MsgTx

	// FeeRate is the fee rate used for the new tx.
	FeeRate chainfee.SatPerKWeight

	// Fee is the fee paid by the new tx.
	Fee btcutil.Amount

	// Err is the error that occurred during the broadcast.
	Err error

	// SpentInputs are the inputs spent by another tx which caused the
	// current tx to be failed.
	SpentInputs map[wire.OutPoint]*wire.MsgTx

	// BadInput identifies a singleton rejected by a diagnostic probe. When
	// Err is a mempool conflict it remains retryable; other attributable
	// failures are terminal or quarantined. Nil means no input was
	// isolated.
	BadInput *wire.OutPoint

	// requestID is the ID of the request that created this record.
	requestID uint64
}

// String returns a human-readable string for the result.
func (b *BumpResult) String() string {
	desc := fmt.Sprintf("Event=%v", b.Event)
	if b.Tx != nil {
		desc += fmt.Sprintf(", Tx=%v", b.Tx.TxHash())
	}

	return fmt.Sprintf("[%s]", desc)
}

// Validate validates the BumpResult so it's safe to use.
func (b *BumpResult) Validate() error {
	isFailureEvent := b.Event == TxFailed || b.Event == TxFatal ||
		b.Event == TxUnknownSpend

	// Every result must have a tx except the fatal or failed case.
	if b.Tx == nil && !isFailureEvent {
		return fmt.Errorf("%w: nil tx", ErrInvalidBumpResult)
	}

	// Every result must have a known event.
	if b.Event.Unknown() {
		return fmt.Errorf("%w: unknown event", ErrInvalidBumpResult)
	}

	// If it's a replacing event, it must have a replaced tx.
	if b.Event == TxReplaced && b.ReplacedTx == nil {
		return fmt.Errorf("%w: nil replacing tx", ErrInvalidBumpResult)
	}

	// If it's a failed or fatal event, it must have an error.
	if isFailureEvent && b.Err == nil {
		return fmt.Errorf("%w: nil error", ErrInvalidBumpResult)
	}

	// If it's a confirmed event, it must have a fee rate and fee.
	if b.Event == TxConfirmed && (b.FeeRate == 0 || b.Fee == 0) {
		return fmt.Errorf("%w: missing fee rate or fee",
			ErrInvalidBumpResult)
	}

	return nil
}

// TxPublisherConfig is the config used to create a new TxPublisher.
type TxPublisherConfig struct {
	// Signer is used to create the tx signature.
	Signer input.Signer

	// Wallet is used primarily to publish the tx.
	Wallet Wallet

	// Estimator is used to estimate the fee rate for the new tx based on
	// its deadline conf target.
	Estimator chainfee.Estimator

	// Notifier is used to monitor the confirmation status of the tx.
	Notifier chainntnfs.ChainNotifier

	// AuxSweeper is an optional interface that can be used to modify the
	// way sweep transaction are generated.
	AuxSweeper fn.Option[AuxSweeper]

	// Store persists published sweep txns for conflict attribution.
	Store SweeperStore
}

// TxPublisher is an implementation of the Bumper interface. It utilizes the
// `testmempoolaccept` RPC to bump the fee of txns it created based on
// different fee function selected or configed by the caller. Its purpose is to
// take a list of inputs specified, and create a tx that spends them to a
// specified output. It will then monitor the confirmation status of the tx,
// and if it's not confirmed within a certain time frame, it will attempt to
// bump the fee of the tx by creating a new tx that spends the same inputs to
// the same output, but with a higher fee rate. It will continue to do this
// until the tx is confirmed or the fee rate reaches the maximum fee rate
// specified by the caller.
type TxPublisher struct {
	started atomic.Bool
	stopped atomic.Bool

	// Embed the blockbeat consumer struct to get access to the method
	// `NotifyBlockProcessed` and the `BlockbeatChan`.
	chainio.BeatConsumer

	wg sync.WaitGroup

	// cfg specifies the configuration of the TxPublisher.
	cfg *TxPublisherConfig

	// currentHeight is the current block height.
	currentHeight atomic.Int32

	// records is a map keyed by the requestCounter and the value is the tx
	// being monitored.
	records lnutils.SyncMap[uint64, *monitorRecord]

	// requestCounter is a monotonically increasing counter used to keep
	// track of how many requests have been made.
	requestCounter atomic.Uint64

	// subscriberChans is a map keyed by the requestCounter, each item is
	// the chan that the publisher sends the fee bump result to.
	subscriberChans lnutils.SyncMap[uint64, chan *BumpResult]

	// quit is used to signal the publisher to stop.
	quit chan struct{}
}

// Compile-time constraint to ensure TxPublisher implements Bumper.
var _ Bumper = (*TxPublisher)(nil)

// Compile-time check for the chainio.Consumer interface.
var _ chainio.Consumer = (*TxPublisher)(nil)

// NewTxPublisher creates a new TxPublisher.
func NewTxPublisher(cfg TxPublisherConfig) *TxPublisher {
	tp := &TxPublisher{
		cfg:             &cfg,
		records:         lnutils.SyncMap[uint64, *monitorRecord]{},
		subscriberChans: lnutils.SyncMap[uint64, chan *BumpResult]{},
		quit:            make(chan struct{}),
	}

	// Mount the block consumer.
	tp.BeatConsumer = chainio.NewBeatConsumer(tp.quit, tp.Name())

	return tp
}

// isNeutrinoBackend checks if the wallet backend is neutrino.
func (t *TxPublisher) isNeutrinoBackend() bool {
	return t.cfg.Wallet.BackEnd() == "neutrino"
}

// Broadcast is used to publish the tx created from the given inputs. It will
// register the broadcast request and return a chan to the caller to subscribe
// the broadcast result. The initial broadcast is guaranteed to be
// RBF-compliant unless the budget specified cannot cover the fee.
//
// NOTE: part of the Bumper interface.
func (t *TxPublisher) Broadcast(req *BumpRequest) <-chan *BumpResult {
	log.Tracef("Received broadcast request: %s",
		lnutils.SpewLogClosure(req))

	// Store the request.
	record := t.storeInitialRecord(req)

	// Create a chan to send the result to the caller.
	subscriber := make(chan *BumpResult, 1)
	t.subscriberChans.Store(record.requestID, subscriber)

	// Publish the tx immediately if specified, holding bumpRunning until
	// the initial result is delivered and the live record is registered.
	if req.Immediate {
		record.bumpRunning.Store(true)
		t.handleInitialBroadcast(record)
	} else {
		// Delayed requests must be visible to the block loop. Immediate
		// requests publish themselves only after their fee function and
		// transaction state are initialized.
		t.records.Store(record.requestID, record)
	}

	return subscriber
}

// storeInitialRecord initializes a monitor record.
func (t *TxPublisher) storeInitialRecord(req *BumpRequest) *monitorRecord {
	// Increase the request counter.
	//
	// NOTE: this is the only place where we increase the counter.
	requestID := t.requestCounter.Add(1)

	return &monitorRecord{
		requestID: requestID,
		req:       req,
	}
}

// updateRecord updates the given record's accepted transaction state. The
// caller controls when a new record becomes visible to block processing.
func (t *TxPublisher) updateRecord(r *monitorRecord,
	sweepCtx *sweepTxCtx) *monitorRecord {

	// A valid candidate ends the rejected-replacement retention phase.
	r.retainedReplacement.Store(false)
	r.retryCandidate.Store(false)
	r.tx = sweepCtx.tx
	r.fee = sweepCtx.fee
	r.outpointToTxIndex = sweepCtx.outpointToTxIndex
	r.req.ExtraTxOut = sweepCtx.extraTxOut

	return r
}

// NotifyExclusiveGroup records conclusive exclusion using request membership,
// independent of the sweeper's live inputs. The winning request stays valid.
func (t *TxPublisher) NotifyExclusiveGroup(group uint64,
	winner wire.OutPoint) {

	t.records.ForEach(func(_ uint64, r *monitorRecord) error {
		if r.req.ExclusiveGroup == nil ||
			*r.req.ExclusiveGroup != group {

			return nil
		}

		for _, inp := range r.req.Inputs {
			if inp.OutPoint() == winner {
				return nil
			}
		}

		r.inputExcluded.Store(true)

		return nil
	})
}

// Name returns the name of the transaction publisher consumer.
func (t *TxPublisher) Name() string {
	return "TxPublisher"
}

// initializeTx initializes a fee function and creates an RBF-compliant tx. If
// succeeded, the initial tx is stored in the records map.
func (t *TxPublisher) initializeTx(r *monitorRecord) (*monitorRecord, error) {
	// Create a fee bumping algorithm to be used for future RBF.
	feeAlgo, err := t.initializeFeeFunction(r.req)
	if err != nil {
		return nil, fmt.Errorf("init fee function: %w", err)
	}

	// Attach the newly created fee function.
	//
	// TODO(yy): current we'd initialize a monitorRecord before creating the
	// fee function, while we could instead create the fee function first
	// then save it to the record. To make this happen we need to change the
	// conf target calculation below since we would be initializing the fee
	// function one block before.
	r.feeFunction = feeAlgo

	// Create the initial tx to be broadcasted. This tx is guaranteed to
	// comply with the RBF restrictions.
	record, err := t.createRBFCompliantTx(r)
	if err != nil {
		return nil, fmt.Errorf("create RBF-compliant tx: %w", err)
	}

	return record, nil
}

// initializeFeeFunction initializes a fee function to be used for this request
// for future fee bumping.
func (t *TxPublisher) initializeFeeFunction(
	req *BumpRequest) (FeeFunction, error) {

	// Get the max allowed feerate.
	maxFeeRateAllowed, err := req.MaxFeeRateAllowed()
	if err != nil {
		return nil, err
	}

	// Get the initial conf target.
	confTarget := calcCurrentConfTarget(
		t.currentHeight.Load(), req.DeadlineHeight,
	)

	log.Debugf("Initializing fee function with conf target=%v, budget=%v, "+
		"maxFeeRateAllowed=%v", confTarget, req.Budget,
		maxFeeRateAllowed)

	// Initialize the fee function and return it.
	//
	// TODO(yy): return based on differet req.Strategy?
	return NewLinearFeeFunction(
		maxFeeRateAllowed, confTarget, t.cfg.Estimator,
		req.StartingFeeRate,
	)
}

// isMempoolFeeError shares full-candidate fee policy with diagnostic probes.
// None of these refusals proves that an individual input is invalid.
func isMempoolFeeError(err error) bool {
	return isReplacementFeeError(err) ||
		errors.Is(err, chain.ErrMinRelayFeeNotMet) ||
		errors.Is(err, chain.ErrMempoolMinFeeNotMet)
}

// isReplacementFeeError reports whether a replacement rejection is an RBF fee
// refusal that can be retried at a higher fee rate on a subsequent block.
func isReplacementFeeError(err error) bool {
	return errors.Is(err, chain.ErrInsufficientFee) ||
		errors.Is(err, lnwallet.ErrMempoolFee)
}

// foreignConflictError preserves the attributed foreign-conflict BumpResult
// across createRBFCompliantTx and handleInitialTxError so strict mempool
// lookups are never repeated for the same fee refusal.
type foreignConflictError struct {
	result *BumpResult
	cause  error
}

// Error returns the underlying failure description.
func (e *foreignConflictError) Error() string {
	return e.cause.Error()
}

// Unwrap returns the underlying cause error, which owns the
// chain.ErrMempoolConflict identity.
func (e *foreignConflictError) Unwrap() error {
	return e.cause
}

// isForeignMempoolSpend reports whether a mempool spend of op exists and is
// missing from store. Owned spends and store errors fail closed.
func isForeignMempoolSpend(store SweeperStore,
	spends map[wire.OutPoint]wire.MsgTx, op wire.OutPoint) bool {

	spender, ok := spends[op]
	if !ok {
		return false
	}

	_, storeErr := store.GetTx(spender.TxHash())

	return errors.Is(storeErr, ErrTxNotFound)
}

// hasForeignConflict queries a strict mempool watcher for op and returns true
// only when the observed spender is absent from the sweeper store.
func (t *TxPublisher) hasForeignConflict(op wire.OutPoint) bool {
	watcher, ok := t.cfg.Notifier.(chainntnfs.MempoolWatcherWithError)
	if !ok {
		return false
	}

	spends, err := watcher.LookupMempoolSpendsErr([]wire.OutPoint{op})
	if err != nil {
		return false
	}

	return isForeignMempoolSpend(t.cfg.Store, spends, op)
}

// lookupMempoolSpends queries watcher in one batch and falls back to per-item
// queries if a multi-outpoint batch fails, scoping any inconclusive backend
// lookup error strictly to its own outpoint.
func lookupMempoolSpends(watcher chainntnfs.MempoolWatcherWithError,
	outpoints []wire.OutPoint) map[wire.OutPoint]wire.MsgTx {

	spends, err := watcher.LookupMempoolSpendsErr(outpoints)
	if err == nil {
		return spends
	}
	if len(outpoints) <= 1 {
		return nil
	}

	spends = make(map[wire.OutPoint]wire.MsgTx, len(outpoints))
	for _, op := range outpoints {
		single, singleErr := watcher.LookupMempoolSpendsErr(
			[]wire.OutPoint{op},
		)
		if singleErr != nil {
			continue
		}
		if tx, ok := single[op]; ok {
			spends[op] = tx
		}
	}

	return spends
}

// findForeignMempoolConflict attributes a batch rejection or fee stall to the
// first input spent in the mempool by a tx absent from SweeperStore. When
// skipSoleTracked is true and the request sweeps a single tracked input, that
// sole tracked input is excluded so fee rejections continue RBF escalation to
// outbid replaceable competitors while still isolating multi-tracked batches
// and conflicted wallet funders promptly.
//
// Backends without MempoolWatcherWithError (such as neutrino BIP 157/158 light
// clients without mempool access) skip mempool-conflict attribution
// and resolve competing spends on-chain instead.
func (t *TxPublisher) findForeignMempoolConflict(
	r *monitorRecord, skipSoleTracked bool) *BumpResult {

	watcher, ok := t.cfg.Notifier.(chainntnfs.MempoolWatcherWithError)
	if !ok {
		return nil
	}

	// Exclude the sole tracked input during early fee-error checks so a
	// singleton can RBF-outbid a lower-fee foreign spend while any wallet
	// funder in the same request is still checked and isolated promptly.
	outpoints := make([]wire.OutPoint, 0, len(r.req.Inputs))
	for _, inp := range r.req.Inputs {
		op := inp.OutPoint()
		if skipSoleTracked && r.req.SoleTrackedInput != nil &&
			op == *r.req.SoleTrackedInput {

			continue
		}
		outpoints = append(outpoints, op)
	}
	if len(outpoints) == 0 {
		return nil
	}

	spends := lookupMempoolSpends(watcher, outpoints)
	if len(spends) == 0 {
		return nil
	}

	var feeRate chainfee.SatPerKWeight
	if r.feeFunction != nil {
		feeRate = r.feeFunction.FeeRate()
	}

	for _, op := range outpoints {
		if !isForeignMempoolSpend(t.cfg.Store, spends, op) {
			continue
		}

		conflictOp := op

		return &BumpResult{
			Event:     TxFailed,
			Tx:        r.tx,
			FeeRate:   feeRate,
			Err:       chain.ErrMempoolConflict,
			BadInput:  &conflictOp,
			requestID: r.requestID,
		}
	}

	return nil
}

// createRBFCompliantTx creates a tx that is compliant with RBF rules. It does
// so by creating a tx, validate it using `TestMempoolAccept`, and bump its fee
// and redo the process until the tx is valid, or return an error when non-RBF
// related errors occur or the budget has been used up.
func (t *TxPublisher) createRBFCompliantTx(
	r *monitorRecord) (*monitorRecord, error) {

	f := r.feeFunction

	for {
		// Create a new tx with the given fee rate and check its
		// mempool acceptance.
		sweepCtx, err := t.createAndCheckTx(r)

		switch {
		// An accepted initial tx still needs idempotent publication to
		// register rebroadcasting and confirmation tracking.
		case err == nil, isKnownTransaction(err):

			// The tx is valid, store it.
			record := t.updateRecord(r, sweepCtx)

			log.Infof("Created initial sweep tx=%v for %v inputs: "+
				"feerate=%v, fee=%v, inputs:\n%v",
				sweepCtx.tx.TxHash(), len(r.req.Inputs),
				f.FeeRate(), sweepCtx.fee,
				inputTypeSummary(r.req.Inputs))

			return record, nil

		// Fee policy can reject a healthy candidate. Reuse the same
		// family for full candidates and no-broadcast subset probes.
		case isMempoolFeeError(err):
			// Stop escalating fees if a foreign mempool spend is
			// already competing for a multi-tracked batch or wallet
			// funder, while letting a sole tracked input escalate
			// to outbid a replaceable lower-fee foreign spend.
			conflict := t.findForeignMempoolConflict(r, true)
			if conflict != nil {
				return nil, &foreignConflictError{
					result: conflict,
					cause: fmt.Errorf("%w: %w",
						chain.ErrMempoolConflict, err),
				}
			}

			if !errors.Is(err, chain.ErrInsufficientFee) {
				// Non-RBF refusal means the starting rate was
				// below the backend's current relay floor.
				log.Errorf("Current fee=%v, feerate=%v, %v",
					sweepCtx.fee, f.FeeRate(), err)
			}

			increased := false

			// Keep calling the fee function until the fee rate is
			// increased or maxed out.
			for !increased {
				log.Debugf("Increasing fee for next round, "+
					"current fee=%v, feerate=%v",
					sweepCtx.fee, f.FeeRate())

				// If the fee function tells us that we have
				// used up the budget, we will return an error
				// indicating this tx cannot be made. The
				// sweeper should handle this error and try to
				// cluster these inputs differently.
				var feeErr error
				increased, feeErr = f.Increment()
				if feeErr != nil {
					return nil, fmt.Errorf(
						"%w: %w", feeErr, err,
					)
				}
			}

		default:
			log.Debugf("Failed to create RBF-compliant tx: %v", err)
			return nil, err
		}
	}
}

// isKnownTransaction reports whether the backend already accepted or
// confirmed the exact candidate transaction.
func isKnownTransaction(err error) bool {
	return errors.Is(err, chain.ErrTxAlreadyInMempool) ||
		errors.Is(err, chain.ErrTxAlreadyKnown) ||
		errors.Is(err, chain.ErrTxAlreadyConfirmed)
}

// checkFeeBudget verifies that transaction construction did not spend more
// than the request budget after folding trimmed change into the fee.
func checkFeeBudget(budget, fee btcutil.Amount) error {
	if fee > budget {
		return fmt.Errorf("%w: budget=%v, fee=%v", ErrNotEnoughBudget,
			budget, fee)
	}

	return nil
}

// createAndCheckTx creates a tx based on the given inputs, change output
// script, and the fee rate. In addition, it validates the tx's mempool
// acceptance before returning a tx that can be published directly, along with
// its fee.
// Unknown backend failures retain their causes under chain.ErrUndefined.
func (t *TxPublisher) createAndCheckTx(r *monitorRecord) (*sweepTxCtx, error) {
	req := r.req
	f := r.feeFunction

	// Create the sweep tx with max fee rate of 0 as the fee function
	// guarantees the fee rate used here won't exceed the max fee rate.
	sweepCtx, err := t.createSweepTx(
		req.Inputs, req.DeliveryAddress, f.FeeRate(),
	)
	if err != nil {
		return sweepCtx, fmt.Errorf("create sweep tx: %w", err)
	}

	// Sanity check the budget still covers the fee.
	if err := checkFeeBudget(req.Budget, sweepCtx.fee); err != nil {
		return sweepCtx, err
	}

	// Validate the tx's mempool acceptance.
	err = t.checkMempoolAcceptance(sweepCtx)

	// Exit early if the tx is valid.
	if err == nil {
		return sweepCtx, nil
	}

	// Print an error log if the chain backend doesn't support the mempool
	// acceptance test RPC.
	if errors.Is(err, rpcclient.ErrBackendVersion) {
		log.Errorf("TestMempoolAccept not supported by backend, " +
			"consider upgrading it to a newer version")
		return sweepCtx, nil
	}

	// We are running on a backend that doesn't implement the RPC
	// testmempoolaccept, eg, neutrino, so we'll skip the check.
	if errors.Is(err, chain.ErrUnimplemented) {
		log.Debug("Skipped testmempoolaccept due to not implemented")
		return sweepCtx, nil
	}

	// If the inputs are spent by another tx, we will exit with the latest
	// sweepCtx and an error.
	if errors.Is(err, ErrInputMissing) {
		log.Debugf("Tx %v missing inputs, it's likely the input has "+
			"been spent by others", sweepCtx.tx.TxHash())

		// Initial missing-input attribution needs its candidate
		// context. A rejected replacement must leave the accepted
		// record intact.
		if r.tx == nil {
			t.updateRecord(r, sweepCtx)
		}

		return sweepCtx, ErrInputMissing
	}

	return sweepCtx, fmt.Errorf("%w: tx=%v failed mempool check: %w",
		errMempoolRejected, sweepCtx.tx.TxHash(), err)
}

// shouldDiagnoseBadInputs returns true if a mempool rejection should be
// isolated with no-broadcast subset probes.
func (t *TxPublisher) shouldDiagnoseBadInputs(r *monitorRecord,
	err error) bool {

	// Bad-input probes must use the same fee rate as the rejected tx. A
	// record can be missing its fee function if tx initialization failed
	// before fee selection completed, which means any probe tx would use a
	// made-up feerate. Skip diagnosis and let handleBadInputs keep the
	// original error as a whole-set failure.
	if r.feeFunction == nil {
		return false
	}

	// Only a concrete mempool rejection proves the fully constructed tx was
	// invalid under mempool policy. Construction, signing and fee-selection
	// errors do not have a candidate tx to bisect, so handleBadInputs keeps
	// them on the existing whole-set fatal path instead of probing subsets.
	if !errors.Is(err, errMempoolRejected) &&
		!errors.Is(err, ErrInputMissing) {

		return false
	}

	// A singleton rejection already identifies the only input in the batch.
	// There is no subset left to probe, so the caller preserves existing
	// singleton fatal behavior.
	if len(r.req.Inputs) <= 1 {
		return false
	}

	// Aux sweepers may derive addresses or other sweep details from the
	// complete input set. Subset probes would bypass that logic and could
	// misattribute aux failures, so keep them on the whole-set path.
	if t.cfg.AuxSweeper.IsSome() {
		log.Infof("Skipping bad-input diagnosis for requestID=%v: aux "+
			"sweeper is active", r.requestID)

		return false
	}

	return true
}

// checkMempoolAcceptance checks a candidate without publishing or recording it,
// preserving the same backend classification for full candidates and probes.
func (t *TxPublisher) checkMempoolAcceptance(sweepCtx *sweepTxCtx) error {
	err := t.cfg.Wallet.CheckMempoolAcceptance(sweepCtx.tx)
	// Unsupported checks must reach the initial-candidate bypass unchanged
	// and unlogged, including every Neutrino sweep attempt.
	if err == nil || errors.Is(err, chain.ErrUnimplemented) ||
		errors.Is(err, rpcclient.ErrBackendVersion) {

		return err
	}

	// Missing-input failures use a dedicated sentinel so callers can run
	// spend attribution instead of treating them as script failures.
	if errors.Is(err, chain.ErrMissingInputs) {
		log.Debugf("Tx %v missing inputs", sweepCtx.tx.TxHash())

		return ErrInputMissing
	}

	// Unknown backend errors, including transport failures, do not prove an
	// input invalid. Reuse ErrUndefined while retaining the original cause;
	// mapped script and policy errors keep their existing classification.
	var rpcErr chain.RPCErr
	if !errors.As(err, &rpcErr) && !errors.Is(err, chain.ErrUndefined) {
		err = fmt.Errorf("%w: %w", chain.ErrUndefined, err)
	}

	log.Infof("Tx=%v with %v inputs failed mempool check: %v",
		sweepCtx.tx.TxHash(), len(sweepCtx.tx.TxIn), err)

	return err
}

// isTransientMempoolError shares the existing initial-attempt retry policy with
// diagnosis so a temporary backend failure cannot permanently discard inputs.
func isTransientMempoolError(err error) bool {
	return errors.Is(err, chain.ErrUndefined) ||
		errors.Is(err, chain.ErrMempoolFull) ||
		errors.Is(err, chain.ErrMempoolChainTooLong) ||
		errors.Is(err, chain.ErrTooManyReplacements) ||
		errors.Is(err, chain.ErrReplacementAddsUnconfirmed) ||
		errors.Is(err, chain.ErrMempoolConflict)
}

// probeInputSet tests a subset without publishing, storing, or monitoring it.
// Underfunded subsets borrow normal companions to pay the same attempt fee.
func (t *TxPublisher) probeInputSet(r *monitorRecord,
	inputs []input.Input) error {

	// Keep construction policy identical to the rejected candidate. These
	// temporary contexts never update the publisher's real monitor record.
	feeRate := r.feeFunction.FeeRate()
	createProbe := func(probeInputs []input.Input) (*sweepTxCtx, error) {
		return t.createSweepTx(
			probeInputs, r.req.DeliveryAddress, feeRate,
		)
	}
	sweepCtx, err := createProbe(inputs)
	if err == nil {
		return t.checkMempoolAcceptance(sweepCtx)
	}

	// Small anchors and required outputs may need borrowed funding. Other
	// construction failures cannot be resolved by adding companion value.
	if !errors.Is(err, ErrNotEnoughInputs) &&
		!errors.Is(err, ErrTxNoOutput) {

		return fmt.Errorf("%w: %w", errProbeTxConstruction, err)
	}

	selected := fn.NewSet[wire.OutPoint]()
	for _, inp := range inputs {
		selected.Add(inp.OutPoint())
	}
	probeInputs := append([]input.Input(nil), inputs...)
	var companions []input.Input
	for _, companion := range r.req.Inputs {
		if companion.RequiredTxOut() != nil ||
			selected.Contains(companion.OutPoint()) {

			continue
		}

		// Small companions can fund a target collectively even if none
		// can create a standalone output. Stop at the first built
		// probe.
		companions = append(companions, companion)
		probeInputs = append(probeInputs, companion)
		sweepCtx, err = createProbe(probeInputs)
		if err != nil {
			continue
		}
		probeErr := t.checkMempoolAcceptance(sweepCtx)
		if probeErr == nil {
			return nil
		}

		// A combined rejection could come from a newly spent funder.
		// Test the funding group separately after that rejection.
		fundingCtx, fundingErr := createProbe(companions)
		if fundingErr == nil {
			fundingErr = t.checkMempoolAcceptance(fundingCtx)
		}
		// Input lookup precedes fee policy in both RPC backends. A
		// funding fee rejection proves availability only, so use it
		// solely to attribute a combined missing-input rejection.
		if errors.Is(probeErr, ErrInputMissing) &&
			errors.Is(fundingErr, chain.ErrInsufficientFee) {

			return probeErr
		}
		// A combined transient failure stays reversible when funding
		// cannot independently establish which input caused rejection.
		if fundingErr != nil &&
			isTransientMempoolError(probeErr) {

			// A failed RPC cannot clear an independently observed
			// funding conflict or justify escalating its retry fee.
			if errors.Is(fundingErr, chain.ErrMempoolConflict) {
				fundingErr = fmt.Errorf("%w: %w", fundingErr,
					probeErr)
			} else {
				fundingErr = probeErr
			}
		}
		// Funding uncertainty cannot clear a combined fee refusal.
		// Keep backend/conflict priority while preserving that cause.
		if fundingErr != nil &&
			!isTransientMempoolError(fundingErr) &&
			isMempoolFeeError(probeErr) {

			fundingErr = probeErr
		}
		if isTransientMempoolError(fundingErr) ||
			isMempoolFeeError(fundingErr) {

			// Retain a retryable cause without attributing its
			// funder rejection to the selected target.
			return fmt.Errorf("%w: %w", errProbeTxConstruction,
				fundingErr)
		}
		if fundingErr != nil {
			// Do not expose a funder's script/missing sentinel as
			// rejection evidence for the target singleton.
			log.Debugf("Inconclusive probe funding: %v", fundingErr)
			return errProbeTxConstruction
		}

		return probeErr
	}

	return fmt.Errorf("%w: %w", errProbeTxConstruction, err)
}

// isInputScriptFailure returns true for mempool failures that can be attributed
// to a single input's script or witness data.
func isInputScriptFailure(err error) bool {
	// Only witness/script-specific rejection proves a singleton is bad; fee
	// and transaction-wide policy errors must stay inconclusive.
	return errors.Is(err, chain.ErrScriptVerifyFlag) ||
		errors.Is(err, chain.ErrNonMandatoryScriptVerifyFlag) ||
		errors.Is(err, chain.ErrBadWitnessNonStandard) ||
		errors.Is(err, chain.ErrScriptSigNotPushOnly) ||
		errors.Is(err, chain.ErrScriptSigSize) ||
		errors.Is(err, chain.ErrNonStandardInputs)
}

// findBadInputInSet searches the given input set for a single input that fails
// mempool acceptance by itself.
func (t *TxPublisher) findBadInputInSet(r *monitorRecord,
	inputs []input.Input) (wire.OutPoint, error) {

	// Halving a rejected subset makes progress without publishing a probe.
	// Only a concrete singleton rejection can identify its input.
	if len(inputs) > 1 {
		mid := len(inputs) / 2
		left := inputs[:mid]

		err := t.probeInputSet(r, left)
		switch {
		case err == nil:
			// An accepted left half leaves only the right half to
			// inspect.
			return t.findBadInputInSet(r, inputs[mid:])

		case errors.Is(err, errProbeTxConstruction):
			// An untestable half cannot hide a rejected later
			// singleton.
			return t.findBadInputBySingleton(r, inputs)

		case errors.Is(err, ErrInputMissing),
			errors.Is(err, chain.ErrMempoolConflict):
			if len(left) == 1 {
				return left[0].OutPoint(), err
			}

			// Preserve whether narrowing found a permanent missing
			// input or a reversible conflict; consumers apply
			// different policies.
			return t.findBadInputInSet(r, left)

		case isInputScriptFailure(err):
			if len(left) == 1 {
				return left[0].OutPoint(), err
			}

			return t.findBadInputInSet(r, left)

		default:
			return wire.OutPoint{}, err
		}
	}

	if len(inputs) == 0 {
		return wire.OutPoint{}, errBadInputNotFound
	}

	err := t.probeInputSet(r, inputs)
	switch {
	case err == nil:
		return wire.OutPoint{}, errBadInputNotFound

	// A failed funding group never identifies the target singleton, even
	// when its wrapped cause is a transient conflict.
	case errors.Is(err, errProbeTxConstruction):
		return wire.OutPoint{}, err

	case errors.Is(err, ErrInputMissing),
		errors.Is(err, chain.ErrMempoolConflict):
		return inputs[0].OutPoint(), err

	case isInputScriptFailure(err):
		return inputs[0].OutPoint(), err

	default:
		return wire.OutPoint{}, err
	}
}

// findBadInputBySingleton scans candidates after a subset cannot be built.
func (t *TxPublisher) findBadInputBySingleton(r *monitorRecord,
	inputs []input.Input) (wire.OutPoint, error) {

	// Keep scanning after untestable candidates so a later independently
	// rejected singleton can still release unrelated valid inputs.
	var constructionErr error
	for _, inp := range inputs {
		err := t.probeInputSet(r, []input.Input{inp})
		switch {
		case err == nil:
			continue

		case errors.Is(err, errProbeTxConstruction):
			// Retain backend or fee evidence over bare construction
			// uncertainty. Conflicts keep their higher priority and
			// no-escalation policy.
			retryable := isTransientMempoolError(err) ||
				isMempoolFeeError(err)
			if constructionErr == nil ||
				errors.Is(err, chain.ErrMempoolConflict) ||
				!isTransientMempoolError(constructionErr) &&
					retryable {

				constructionErr = err
			}

			continue

		case errors.Is(err, ErrInputMissing),
			errors.Is(err, chain.ErrMempoolConflict):
			return inp.OutPoint(), err

		case isInputScriptFailure(err):
			return inp.OutPoint(), err

		default:
			// Later policy cannot clear an interrupted probe
			// or justify permanently failing unproven inputs.
			if isTransientMempoolError(constructionErr) {
				return wire.OutPoint{}, constructionErr
			}

			return wire.OutPoint{}, err
		}
	}

	if constructionErr != nil {
		return wire.OutPoint{}, constructionErr
	}

	return wire.OutPoint{}, errBadInputNotFound
}

// inputDiagnosisOutcome describes whether diagnosis changed the input set or
// left it unchanged, and whether an unchanged result is conclusive.
type inputDiagnosisOutcome uint8

const (
	diagnosisSkipped inputDiagnosisOutcome = iota
	diagnosisCompleted
	diagnosisAborted
	diagnosisAttributed
)

// inputDiagnosis carries the explicit result of singleton attribution.
type inputDiagnosis struct {
	outcome  inputDiagnosisOutcome
	badInput wire.OutPoint

	// probeErr preserves reversible backend failures on abort, as well as
	// attribution causes, so uncertainty cannot permanently fail inputs.
	probeErr error
}

// diagnoseInputSet runs singleton attribution and classifies its outcome.
func (t *TxPublisher) diagnoseInputSet(r *monitorRecord) inputDiagnosis {
	badInput, err := t.findBadInputInSet(r, r.req.Inputs)
	switch {
	// An untestable funded probe must remain inconclusive even if its cause
	// would identify an input in an independently tested singleton.
	case errors.Is(err, errProbeTxConstruction):
		return inputDiagnosis{outcome: diagnosisAborted, probeErr: err}

	case errors.Is(err, ErrInputMissing), isInputScriptFailure(err):
		return inputDiagnosis{
			outcome:  diagnosisAttributed,
			badInput: badInput,
			probeErr: err,
		}

	// Only blame an input for a mempool conflict if strict lookup and store
	// absence prove the competing spender is foreign.
	case errors.Is(err, chain.ErrMempoolConflict):
		if !t.hasForeignConflict(badInput) {
			return inputDiagnosis{
				outcome:  diagnosisAborted,
				probeErr: err,
			}
		}

		return inputDiagnosis{
			outcome:  diagnosisAttributed,
			badInput: badInput,
			probeErr: err,
		}

	// A completed search differs from an interrupted one for retry policy.
	case errors.Is(err, errBadInputNotFound):
		return inputDiagnosis{outcome: diagnosisCompleted}

	default:
		return inputDiagnosis{outcome: diagnosisAborted, probeErr: err}
	}
}

// resultForDiagnosis converts explicit diagnosis metadata into retry policy.
func (t *TxPublisher) resultForDiagnosis(r *monitorRecord, err error,
	diagnosis inputDiagnosis) *BumpResult {

	result := &BumpResult{
		Event:     TxFatal,
		Err:       err,
		requestID: r.requestID,
	}
	// Changed membership restarts survivors without the aggregate fee.
	if diagnosis.outcome == diagnosisAttributed {
		result.Event = TxFailed
		result.BadInput = &diagnosis.badInput
		// The singleton's rejection describes this input; the aggregate
		// may have failed for a different reason before probing.
		result.Err = diagnosis.probeErr

		return result
	}

	// Backend or fee uncertainty cannot identify an input. Keep an earlier
	// conflict too: an inconclusive check does not prove it has cleared.
	if isTransientMempoolError(diagnosis.probeErr) ||
		isMempoolFeeError(diagnosis.probeErr) {

		if errors.Is(err, chain.ErrMempoolConflict) {
			diagnosis.probeErr = fmt.Errorf("%w: %w", err,
				diagnosis.probeErr)
		}

		return t.createUnchangedSetRetryResult(r, diagnosis.probeErr)
	}
	if errors.Is(err, chain.ErrMempoolConflict) ||
		diagnosis.outcome == diagnosisAborted {

		return t.createUnchangedSetRetryResult(r, err)
	}

	return result
}

// handleMissingInputs handles the case when the chain backend reports back a
// missing inputs error, which could happen when one of the input has been spent
// in another tx, or the input is referencing an orphan. When the input is
// spent, it will be handled via the TxUnknownSpend flow by creating a
// TxUnknownSpend bump result, otherwise, a TxFatal bump result is returned.
// A failed spend check yields a retryable TxFailed result.
func (t *TxPublisher) handleMissingInputs(r *monitorRecord) *BumpResult {
	// Get the spending txns.
	spends, err := t.getSpentInputs(r)
	if err != nil {
		return &BumpResult{
			Event:     TxFailed,
			Tx:        r.tx,
			requestID: r.requestID,
			Err: fmt.Errorf(
				"%w: %w", errSpendCheckFailed, err,
			),
		}
	}

	// Attach the spending txns.
	r.spentInputs = spends

	// Empty historical channels do not establish that the whole batch is
	// orphaned. Probe multi-input membership before classifying it.
	if len(spends) == 0 &&
		t.shouldDiagnoseBadInputs(r, ErrInputMissing) {

		return t.resultForDiagnosis(
			r, ErrInputMissing, t.diagnoseInputSet(r),
		)
	}

	// If there are no spending txns found and the input is missing, the
	// input is referencing an orphan tx that's no longer valid, e.g., the
	// spending the anchor output from the remote commitment after the local
	// commitment has confirmed. In this case we will mark it as fatal and
	// exit.
	if len(spends) == 0 {
		log.Warnf("Failing record=%v: found orphan inputs: %v\n",
			r.requestID, inputTypeSummary(r.req.Inputs))

		// Create a result that will be sent to the resultChan which is
		// listened by the caller.
		result := &BumpResult{
			Event:     TxFatal,
			Tx:        r.tx,
			requestID: r.requestID,
			Err:       ErrInputMissing,
		}

		return result
	}

	// Check that the spending tx matches the sweeping tx - given that the
	// current sweeping tx has been failed due to missing inputs, the
	// spending tx must be a different tx, thus it should NOT be matched. We
	// perform a sanity check here to catch the unexpected state.
	if !t.isUnknownSpent(r, spends) {
		log.Errorf("Sweeping tx %v has missing inputs, yet the "+
			"spending tx is the sweeping tx itself: %v",
			r.tx.TxHash(), r.spentInputs)
	}

	return t.createUnknownSpentBumpResult(r)
}

// broadcast takes a monitored tx and publishes it to the network. Prior to the
// broadcast, it will subscribe the tx's confirmation notification and attach
// the event channel to the record. Any broadcast-related errors will not be
// returned here, instead, they will be put inside the `BumpResult` and
// returned to the caller.
func (t *TxPublisher) broadcast(record *monitorRecord) (*BumpResult, error) {
	txid := record.tx.TxHash()

	tx := record.tx
	log.Debugf("Publishing sweep tx %v, num_inputs=%v, height=%v",
		txid, len(tx.TxIn), t.currentHeight.Load())

	// Before we go to broadcast, we'll notify the aux sweeper, if it's
	// present of this new broadcast attempt.
	err := fn.MapOptionZ(t.cfg.AuxSweeper, func(aux AuxSweeper) error {
		return aux.NotifyBroadcast(
			record.req, tx, record.fee, record.outpointToTxIndex,
		)
	})
	if err != nil {
		return nil, fmt.Errorf("unable to notify aux sweeper: %w", err)
	}

	// Persist ownership before publication. A successful publication must
	// never become observable without a durable sweeper record.
	err = t.cfg.Store.StoreTx(&TxRecord{
		Txid:      txid,
		FeeRate:   uint64(record.feeFunction.FeeRate()),
		Fee:       uint64(record.fee),
		Published: false,
	})
	if err != nil {
		return nil, fmt.Errorf("persist sweep tx %v: %w", txid, err)
	}

	// Set the event, and change it to TxFailed if the wallet fails to
	// publish it.
	event := TxPublished

	// Publish the sweeping tx with customized label. If the publish fails,
	// this error will be saved in the `BumpResult` and it will be removed
	// from being monitored.
	err = t.cfg.Wallet.PublishTransaction(
		tx, labels.MakeLabel(labels.LabelTypeSweepTransaction, nil),
	)
	if err != nil {
		// NOTE: we decide to attach this error to the result instead
		// of returning it here because by the time the tx reaches
		// here, it should have passed the mempool acceptance check. If
		// it still fails to be broadcast, it's likely a non-RBF
		// related error happened. So we send this error back to the
		// caller so that it can handle it properly.
		//
		// TODO(yy): find out which input is causing the failure.
		log.Errorf("Failed to publish tx %v: %v", txid, err)
		event = TxFailed
	}

	result := &BumpResult{
		Event:     event,
		Tx:        record.tx,
		Fee:       record.fee,
		FeeRate:   record.feeFunction.FeeRate(),
		Err:       err,
		requestID: record.requestID,
	}

	return result, nil
}

// notifyResult sends the result to the resultChan specified by the requestID.
// This channel is expected to be read by the caller.
func (t *TxPublisher) notifyResult(result *BumpResult) {
	id := result.requestID
	subscriber, ok := t.subscriberChans.Load(id)
	if !ok {
		log.Errorf("Result chan for id=%v not found", id)
		return
	}

	log.Debugf("Sending result %v for requestID=%v", result, id)

	select {
	// Send the result to the subscriber.
	//
	// TODO(yy): Add timeout in case it's blocking?
	case subscriber <- result:
	case <-t.quit:
		log.Debug("Fee bumper stopped")
	}
}

// isTerminalBumpEvent reports whether event concludes the lifetime of a monitor
// record in TxPublisher.
func isTerminalBumpEvent(event BumpEvent) bool {
	switch event {
	case TxFailed, TxConfirmed, TxFatal, TxUnknownSpend:
		return true

	default:
		return false
	}
}

// handleResult handles the result of a tx broadcast. For terminal events, it
// tombstones bumpRunning and removes the monitor record before notifying the
// subscriber, then deletes the subscriber channel afterward.
func (t *TxPublisher) handleResult(result *BumpResult) {
	id := result.requestID
	terminal := isTerminalBumpEvent(result.Event)
	if terminal {
		var txid chainhash.Hash
		if result.Tx != nil {
			txid = result.Tx.TxHash()
		}

		log.Debugf("Removing monitor record=%v, event=%v, tx=%v, "+
			"err=%v", id, result.Event, txid, result.Err)

		if record, ok := t.records.Load(id); ok {
			record.bumpRunning.Store(true)
		}
		t.records.Delete(id)
	}

	t.notifyResult(result)

	if terminal {
		t.subscriberChans.Delete(id)
	}
}

// handleInitialResult delivers the first result before making a live record
// visible to block processing. This preserves the result order promised by
// Broadcast and prevents an overlapping block from filling the subscriber
// channel with a replacement first.
func (t *TxPublisher) handleInitialResult(r *monitorRecord,
	result *BumpResult) {

	if result.Event == TxPublished {
		t.notifyResult(result)
		t.records.Store(r.requestID, r)
		r.bumpRunning.Store(false)
		if r.pendingBlock.Swap(false) {
			t.dispatchPendingRecord(r)
		}

		return
	}

	t.handleResult(result)
}

// monitorRecord is used to keep track of the tx being monitored by the
// publisher internally.
type monitorRecord struct {
	// bumpRunning prevents block processing from inspecting or dispatching
	// this record while a worker is active, and stays true as a tombstone
	// once the record reaches a terminal result.
	bumpRunning atomic.Bool

	// pendingBlock records that a new block arrived while a worker held
	// bumpRunning so the worker immediately re-processes the missed block
	// upon completion instead of dropping it.
	pendingBlock atomic.Bool

	// retryCandidate records an attempted replacement rate that did not
	// displace the accepted transaction and must be retried when the fee
	// curve cannot advance.
	retryCandidate atomic.Bool

	// requestID is the ID of the request that created this record.
	requestID uint64

	// tx is the tx being monitored.
	tx *wire.MsgTx

	// req is the original request.
	req *BumpRequest

	// feeFunction is the fee bumping algorithm used by the publisher.
	feeFunction FeeFunction

	// fee is the fee paid by the tx.
	fee btcutil.Amount

	// outpointToTxIndex is a map of outpoint to tx index.
	outpointToTxIndex map[wire.OutPoint]int

	// spentInputs are the inputs spent by another tx which caused the
	// current tx failed.
	spentInputs map[wire.OutPoint]*wire.MsgTx

	// retainedReplacement limits exclusion cleanup to the rejection
	// retention introduced here, preserving legacy fee-only monitoring.
	retainedReplacement atomic.Bool

	// inputExcluded carries the sweeper's conclusive decision across
	// goroutines, regardless of which fact arrives first.
	inputExcluded atomic.Bool
}

// Start starts the publisher by subscribing to block epoch updates and kicking
// off the monitor loop.
func (t *TxPublisher) Start(beat chainio.Blockbeat) error {
	log.Info("TxPublisher starting...")

	if t.started.Swap(true) {
		return fmt.Errorf("TxPublisher started more than once")
	}

	// Set the current height.
	t.currentHeight.Store(beat.Height())

	t.wg.Add(1)
	go t.monitor()

	log.Debugf("TxPublisher started")

	return nil
}

// Stop stops the publisher and waits for the monitor loop to exit.
func (t *TxPublisher) Stop() error {
	log.Info("TxPublisher stopping...")

	if t.stopped.Swap(true) {
		return fmt.Errorf("TxPublisher stopped more than once")
	}

	close(t.quit)
	t.wg.Wait()

	log.Debug("TxPublisher stopped")

	return nil
}

// monitor is the main loop driven by new blocks. Whevenr a new block arrives,
// it will examine all the txns being monitored, and check if any of them needs
// to be bumped. If so, it will attempt to bump the fee of the tx.
//
// NOTE: Must be run as a goroutine.
func (t *TxPublisher) monitor() {
	defer t.wg.Done()

	for {
		select {
		case beat := <-t.BlockbeatChan:
			height := beat.Height()
			log.Debugf("TxPublisher received new block: %v", height)

			// Update the best known height for the publisher.
			t.currentHeight.Store(height)

			// Check all monitored txns to see if any of them needs
			// to be bumped.
			t.processRecords()

			// Notify we've processed the block.
			t.NotifyBlockProcessed(beat, nil)

		case <-t.quit:
			log.Debug("Fee bumper stopped, exit monitor")
			return
		}
	}
}

// processRecords checks all the txns being monitored, and checks if any of
// them needs to be bumped. If so, it will attempt to bump the fee of the tx.
func (t *TxPublisher) processRecords() {
	// confirmedRecords stores a map of the records which have been
	// confirmed.
	confirmedRecords := make(map[uint64]*monitorRecord)

	// feeBumpRecords stores a map of records which need to be bumped.
	feeBumpRecords := make(map[uint64]*monitorRecord)

	// failedRecords stores a map of records which has inputs being spent
	// by a third party.
	failedRecords := make(map[uint64]*monitorRecord)

	// initialRecords stores a map of records which are being created and
	// published for the first time.
	initialRecords := make(map[uint64]*monitorRecord)

	// visitor is a helper closure that visits each record and divides them
	// into two groups.
	visitor := func(requestID uint64, r *monitorRecord) error {
		log.Tracef("Checking monitor recordID=%v", requestID)
		if !r.bumpRunning.CompareAndSwap(false, true) {
			r.pendingBlock.Store(true)
			if !r.bumpRunning.CompareAndSwap(false, true) {
				return nil
			}
		}
		r.pendingBlock.Store(false)

		// Check whether the inputs have already been spent.
		//
		// An inconclusive check doesn't show that any input was spent,
		// so we proceed as if none were. Skipping the record instead
		// would stop fee bumps for as long as the check keeps failing,
		// which a deadline sweep can't afford. If an input was in fact
		// spent, the mempool rejects the attempt for missing inputs
		// and the missing input handling takes over.
		spends, err := t.getSpentInputs(r)
		if err != nil {
			log.Errorf("Unable to check spends for record %v, "+
				"proceeding as unspent: %v", requestID, err)
		}

		// If the any of the inputs has been spent, the record will be
		// marked as failed or confirmed.
		if len(spends) != 0 {
			// Attach the spending txns.
			r.spentInputs = spends

			// When tx is nil, it means we haven't tried the initial
			// broadcast yet the input is already spent. This could
			// happen when the node shuts down, a previous sweeping
			// tx confirmed, then the node comes back online and
			// reoffers the inputs. Another case is the remote node
			// spends the input quickly before we even attempt the
			// sweep. In either case we will fail the record and let
			// the sweeper handles it.
			if r.tx == nil {
				failedRecords[requestID] = r
				return nil
			}

			// Check whether the inputs has been spent by a unknown
			// tx.
			if t.isUnknownSpent(r, spends) {
				failedRecords[requestID] = r

				// Move to the next record.
				return nil
			}

			// The tx is ours, we can move it to the confirmed queue
			// and stop monitoring it.
			confirmedRecords[requestID] = r

			// Move to the next record.
			return nil
		}

		// This is the first time we see this record, so we put it in
		// the initial queue.
		if r.tx == nil {
			initialRecords[requestID] = r

			return nil
		}

		// We can only get here when the inputs are not spent and a
		// previous sweeping tx has been attempted. In this case we will
		// perform an RBF on it in the current block.
		feeBumpRecords[requestID] = r

		// Return nil to move to the next record.
		return nil
	}

	// Iterate through all the records and divide them into four groups.
	t.records.ForEach(visitor)

	// Handle the initial broadcast.
	for _, r := range initialRecords {
		t.handleInitialBroadcast(r)
	}

	// For records that are confirmed, we'll notify the caller about this
	// result.
	for _, r := range confirmedRecords {
		t.wg.Add(1)
		go t.handleTxConfirmed(r)
	}

	// Get the current height to be used in the following goroutines.
	currentHeight := t.currentHeight.Load()

	// For records that are not confirmed, we perform a fee bump if needed.
	// visitor already claimed bumpRunning for every queued record.
	for _, r := range feeBumpRecords {
		t.wg.Add(1)
		go t.handleFeeBumpTx(r, currentHeight)
	}

	// For records that are failed, we'll notify the caller about this
	// result.
	for _, r := range failedRecords {
		t.wg.Add(1)
		go t.handleUnknownSpent(r)
	}
}

// handleTxConfirmed is called when a monitored tx is confirmed. It will
// notify the subscriber then remove the record from the maps .
//
// NOTE: Must be run as a goroutine to avoid blocking on sending the result.
func (t *TxPublisher) handleTxConfirmed(r *monitorRecord) {
	defer t.wg.Done()

	log.Debugf("Record %v is spent in tx=%v", r.requestID, r.tx.TxHash())

	// Create a result that will be sent to the resultChan which is
	// listened by the caller.
	result := &BumpResult{
		Event:     TxConfirmed,
		Tx:        r.tx,
		requestID: r.requestID,
		Fee:       r.fee,
		FeeRate:   r.feeFunction.FeeRate(),
	}

	// Notify that this tx is confirmed and remove the record from the map.
	t.handleResult(result)
}

// createUnchangedSetRetryResult preserves backend and fee retries at the cap
// while bounding other diagnosis retries. The gate supplies a fee function.
func (t *TxPublisher) createUnchangedSetRetryResult(r *monitorRecord,
	err error) *BumpResult {

	result := &BumpResult{
		Event:     TxFailed,
		Err:       err,
		requestID: r.requestID,
	}

	// A higher fee cannot displace a non-replaceable conflicting spend.
	// Leave ordinary initialization and zero-delta retry policy intact.
	if errors.Is(err, chain.ErrMempoolConflict) {
		if r.feeFunction != nil {
			result.FeeRate = r.feeFunction.FeeRate()
		}

		return result
	}

	// Backend or fee uncertainty follows ordinary retries: keep the current
	// rate usable at the cap instead of failing unproven batch members.
	if isTransientMempoolError(err) ||
		isMempoolFeeError(err) {

		feeRate, feeErr := t.calculateRetryFeeRate(r)
		result.FeeRate = feeRate
		if feeErr != nil {
			result.Event = TxFatal
			result.Err = feeErr
		}

		return result
	}

	// Only inconclusive non-conflict diagnosis requires actual advancement.
	// Keep this ceiling policy out of the generic budget/RBF retry helper.
	for {
		increased, feeErr := r.feeFunction.Increment()
		if feeErr != nil {
			result.Event = TxFatal
			result.Err = feeErr
			result.FeeRate = r.feeFunction.FeeRate()

			return result
		}
		if increased {
			result.FeeRate = r.feeFunction.FeeRate()

			return result
		}
	}
}

// handleBadInputs handles a non-fee mempool rejection by trying to identify a
// single input that fails mempool acceptance by itself.
func (t *TxPublisher) handleBadInputs(r *monitorRecord,
	err error) *BumpResult {

	if !t.shouldDiagnoseBadInputs(r, err) {
		return t.resultForDiagnosis(r, err, inputDiagnosis{
			outcome: diagnosisSkipped,
		})
	}

	return t.resultForDiagnosis(r, err, t.diagnoseInputSet(r))
}

// handleInitialTxError maps initialization failures to retry or terminal
// results. Backend uncertainty retains inputs and the next retry fee.
func (t *TxPublisher) handleInitialTxError(r *monitorRecord, err error) {
	// Attribute any competing foreign mempool spend before escalating fees
	// or falling back to whole-set retries.
	var foreignErr *foreignConflictError
	if errors.As(err, &foreignErr) {
		t.handleInitialResult(r, foreignErr.result)
		return
	}
	if conflict := t.findForeignMempoolConflict(r, false); conflict != nil {
		t.handleInitialResult(r, conflict)
		return
	}

	// Create a bump result to be sent to the sweeper.
	result := &BumpResult{
		Err:       err,
		requestID: r.requestID,
	}

	// We now decide what type of event to send.
	switch {
	// When the error is due to a dust output, we'll send a TxFailed so
	// these inputs can be retried with a different group in the next
	// block.
	case errors.Is(err, ErrTxNoOutput):
		result.Event = TxFailed

	// An infeasible starting rate or zero fee rate delta is retryable.
	// Do not try to initialize the same fee function again here.
	case errors.Is(err, ErrZeroFeeRateDelta),
		errors.Is(err, errStartingFeeRateTooHigh):
		result.Event = TxFailed

	// Diagnose eligible conflicts before the generic retry arm so their
	// healthy siblings can progress as a separate set.
	case errors.Is(err, chain.ErrMempoolConflict) &&
		t.shouldDiagnoseBadInputs(r, err):

		result = t.resultForDiagnosis(
			r, err, t.diagnoseInputSet(r),
		)

	// When the error is due to budget being used up, we'll send a TxFailed
	// so these inputs can be retried with a different group in the next
	// block.
	case errors.Is(err, ErrMaxPosition):
		fallthrough

	// Budget constraints and reversible or unknown backend failures leave
	// inputs available for a later block. Preserve their fee trajectory so
	// re-clustering does not restart at the same insufficient rate.
	case errors.Is(err, ErrNotEnoughInputs),
		errors.Is(err, ErrNotEnoughBudget),
		isTransientMempoolError(err):

		result.Event = TxFailed

		// Calculate the starting fee rate to be used when retry
		// sweeping these inputs.
		feeRate, err := t.calculateRetryFeeRate(r)
		if err != nil {
			result.Event = TxFatal
			result.Err = err
		}

		// Attach the new fee rate.
		result.FeeRate = feeRate

	// When the tx exceeds the standardness weight limit, we'll send a
	// TxFailed so the inputs are retried rather than dropped. Input sets
	// and the wallet inputs added to them are bounded by weight, so this
	// should be unreachable and points to a weight estimation bug.
	// Dropping the inputs could lose funds, while retrying costs one
	// rejected attempt per block.
	case errors.Is(err, chain.ErrTxTooLarge):
		log.Errorf("Sweep tx with %v inputs exceeds the standardness "+
			"weight limit, which indicates a weight estimation "+
			"bug, retrying: %v", len(r.req.Inputs), err)

		result.Event = TxFailed

		// The fee rate is unrelated to the rejection, so we keep the
		// current fee trajectory for the next attempt. The fee
		// function is always set at this point, as the rejection can
		// only happen after the tx is created.
		result.FeeRate = r.feeFunction.FeeRate()

	// When there are missing inputs, we'll create a TxUnknownSpend bump
	// result here so the rest of the inputs can be retried.
	case errors.Is(err, ErrInputMissing):
		result = t.handleMissingInputs(r)

	// Concrete mempool rejections can identify individual failures;
	// diagnosis keeps permanent evidence separate from transient conflicts.
	default:
		result = t.handleBadInputs(r, err)
	}

	t.handleInitialResult(r, result)
}

// handleInitialBroadcast is called when a new request is received. It will
// handle the initial tx creation and broadcast. In details,
// 1. init a fee function based on the given strategy.
// 2. create an RBF-compliant tx and monitor it for confirmation.
// 3. notify the initial broadcast result back to the caller.
func (t *TxPublisher) handleInitialBroadcast(r *monitorRecord) {
	log.Debugf("Initial broadcast for requestID=%v", r.requestID)

	var (
		result *BumpResult
		err    error
	)

	// Attempt an initial broadcast which is guaranteed to comply with the
	// RBF rules.
	//
	// Create the initial tx to be broadcasted.
	record, err := t.initializeTx(r)
	if err != nil {
		log.Warnf("Initial broadcast failed: %v", err)

		// We now handle the initialization error and exit.
		t.handleInitialTxError(r, err)

		return
	}

	// Successfully created the first tx, now broadcast it.
	result, err = t.broadcast(record)
	if err != nil {
		// The broadcast failed, which can only happen if the tx record
		// cannot be stored or the aux sweeper returns an error. In
		// either case, we will send back a TxFailed event so these
		// inputs can be retried.
		result = &BumpResult{
			Event:     TxFailed,
			Err:       err,
			requestID: r.requestID,
		}
	} else if result.Event == TxFailed {
		conflict := t.findForeignMempoolConflict(record, false)
		if conflict != nil {
			conflict.Tx = result.Tx
			result = conflict
		}
	}

	t.handleInitialResult(r, result)
}

// handleFeeBumpTx checks if the tx needs to be bumped, and if so, it will
// attempt to bump the fee of the tx. Callers must hold the record's bumpRunning
// claim, which is released on non-terminal exit and left set on termination.
//
// NOTE: Must be run as a goroutine to avoid blocking on sending the result.
func (t *TxPublisher) handleFeeBumpTx(r *monitorRecord, currentHeight int32) {
	defer t.wg.Done()

	terminal := false
	defer func() {
		if !terminal {
			r.bumpRunning.Store(false)
			if r.pendingBlock.Swap(false) {
				t.dispatchPendingRecord(r)
			}
		}
	}()

	// Confirmed exclusive-group evidence retires rejected retained attempts
	// even when fee growth has stopped. Bare rejection cannot do so.
	if r.retainedReplacement.Load() && r.inputExcluded.Load() {
		terminal = true
		t.handleResult(&BumpResult{
			Event:     TxFailed,
			Tx:        r.tx,
			Err:       ErrExclusiveGroupSpend,
			FeeRate:   r.feeFunction.FeeRate(),
			requestID: r.requestID,
		})

		return
	}

	log.Debugf("Attempting to fee bump tx=%v in record %v", r.tx.TxHash(),
		r.requestID)

	oldTxid := r.tx.TxHash()

	// Get the current conf target for this record.
	confTarget := calcCurrentConfTarget(currentHeight, r.req.DeadlineHeight)

	// Ask the fee function whether a bump is needed. We expect the fee
	// function to increase its returned fee rate after calling this
	// method.
	increased, err := r.feeFunction.IncreaseFeeRate(confTarget)
	if err != nil {
		if errors.Is(err, ErrMaxPosition) {
			var handled bool
			handled, terminal = t.handleStalledBump(r, false)
			if handled {
				return
			}

			// If this sweep was partially funded below its
			// configured budget and the wallet now holds confirmed
			// outputs that can raise the effective budget, return
			// TxFailed so the sweeper re-clusters with the new
			// wallet inputs.
			if t.hasAdditionalWalletFunding(r) {
				terminal = true
				t.handleResult(&BumpResult{
					Event:     TxFailed,
					Tx:        r.tx,
					Err:       ErrNotEnoughBudget,
					FeeRate:   r.feeFunction.FeeRate(),
					requestID: r.requestID,
				})

				return
			}
		}

		// TODO(yy): send this error back to the sweeper so it can
		// re-group the inputs?
		log.Errorf("Failed to increase fee rate for tx %v at "+
			"height=%v: %v", oldTxid, t.currentHeight.Load(), err)

		return
	}

	// If the fee rate was not increased, there's no need to bump the fee.
	// Still check for foreign mempool conflicts so an evicted batch does
	// not stall while the schedule catches up, skipping a sole tracked
	// input until the deadline confirmation target is reached.
	if !increased {
		var handled bool
		handled, terminal = t.handleStalledBump(r, confTarget > 1)
		if handled {
			return
		}

		log.Tracef("Skip bumping tx %v at height=%v", oldTxid,
			t.currentHeight.Load())

		return
	}

	// The fee function now has a new fee rate, we will use it to bump the
	// fee of the tx.
	resultOpt := t.createAndPublishTx(r)

	// If there's a result, we will notify the caller about the result.
	resultOpt.WhenSome(func(result BumpResult) {
		terminal = isTerminalBumpEvent(result.Event)

		// Notify the new result.
		t.handleResult(&result)
	})
}

// dispatchPendingRecord re-processes a record that missed a block epoch while
// a prior worker held bumpRunning.
func (t *TxPublisher) dispatchPendingRecord(r *monitorRecord) {
	select {
	case <-t.quit:
		return
	default:
	}

	if _, ok := t.records.Load(r.requestID); !ok {
		return
	}
	if !r.bumpRunning.CompareAndSwap(false, true) {
		return
	}
	if _, ok := t.records.Load(r.requestID); !ok {
		return
	}

	t.wg.Add(1)
	go func() {
		defer t.wg.Done()

		spends, err := t.getSpentInputs(r)
		if err != nil {
			log.Errorf("Unable to check spends for record %v, "+
				"proceeding as unspent: %v", r.requestID, err)
		}

		if len(spends) != 0 {
			r.spentInputs = spends
			if r.tx == nil || t.isUnknownSpent(r, spends) {
				t.wg.Add(1)
				t.handleUnknownSpent(r)
				return
			}

			t.wg.Add(1)
			t.handleTxConfirmed(r)

			return
		}

		if r.tx == nil {
			t.handleInitialBroadcast(r)
			return
		}

		t.wg.Add(1)
		t.handleFeeBumpTx(r, t.currentHeight.Load())
	}()
}

// hasAdditionalWalletFunding reports whether the wallet currently holds
// confirmed unspent outputs that can raise the effective fee budget of an
// underfunded sweep above r.req.Budget.
func (t *TxPublisher) hasAdditionalWalletFunding(r *monitorRecord) bool {
	if t.cfg.Wallet == nil || r.req.TargetBudget <= r.req.Budget {
		return false
	}

	utxos, err := t.cfg.Wallet.ListUnspentWitnessFromDefaultAccount(
		1, math.MaxInt32,
	)
	if err != nil {
		log.Warnf("Unable to check wallet UTXOs for underfunded "+
			"record %v: %v", r.requestID, err)

		return false
	}

	existing := make(map[wire.OutPoint]struct{}, len(r.req.Inputs))
	for _, inp := range r.req.Inputs {
		existing[inp.OutPoint()] = struct{}{}
	}

	relayFeeRate := chainfee.FeePerKwFloor
	if t.cfg.Estimator != nil {
		relayFeeRate = t.cfg.Estimator.RelayFeePerKW()
	}

	var extraValue btcutil.Amount
	for _, utxo := range utxos {
		if _, ok := existing[utxo.OutPoint]; ok {
			continue
		}

		walletInp, err := createWalletTxInput(utxo)
		if err != nil {
			continue
		}

		var est input.TxWeightEstimator
		err = walletInp.WitnessType().AddWeightEstimation(&est)
		if err != nil {
			continue
		}

		if utxo.Value <= relayFeeRate.FeeForWeight(est.Weight()) {
			continue
		}

		extraValue += utxo.Value
	}
	if extraValue == 0 {
		return false
	}

	newBudget, constructible := effectiveBudgetForCapacity(
		r.req.TargetBudget, r.req.TrackedCapacity+extraValue,
		r.req.HasRequiredOutput, r.req.DeliveryAddress.DeliveryAddress,
	)

	return constructible && newBudget > r.req.Budget
}

// handleStalledBump resolves a fee-bump stall at the fee curve ceiling or when
// no increase is scheduled, first checking for foreign mempool conflicts and
// otherwise retrying any pending candidate rate. When skipSoleTracked is true,
// a sole tracked input is skipped so it can keep RBF-escalating until the
// deadline confirmation target or ceiling is reached.
func (t *TxPublisher) handleStalledBump(r *monitorRecord,
	skipSoleTracked bool) (bool, bool) {

	conflict := t.findForeignMempoolConflict(r, skipSoleTracked)
	if conflict != nil {
		t.handleResult(conflict)
		return true, true
	}

	return t.retryPendingCandidate(r)
}

// retryPendingCandidate retries an ambiguous or fee-rejected rate that did
// not displace the accepted transaction. Conflict attribution always runs
// before this helper.
func (t *TxPublisher) retryPendingCandidate(r *monitorRecord) (bool, bool) {
	if !r.retryCandidate.Load() {
		return false, false
	}

	terminal := false
	resultOpt := t.createAndPublishTx(r)
	resultOpt.WhenSome(func(result BumpResult) {
		terminal = isTerminalBumpEvent(result.Event)
		t.handleResult(&result)
	})

	return true, terminal
}

// handleUnknownSpent is called when the inputs are spent by a unknown tx. It
// will notify the subscriber then remove the record from the maps and send a
// TxUnknownSpend event to the subscriber.
//
// NOTE: Must be run as a goroutine to avoid blocking on sending the result.
func (t *TxPublisher) handleUnknownSpent(r *monitorRecord) {
	defer t.wg.Done()

	log.Debugf("Record %v has inputs spent by a tx unknown to the fee "+
		"bumper, failing it now:\n%v", r.requestID,
		inputTypeSummary(r.req.Inputs))

	// Create a result that will be sent to the resultChan which is listened
	// by the caller.
	result := t.createUnknownSpentBumpResult(r)

	// Notify the sweeper about this result in the end.
	t.handleResult(result)
}

// createUnknownSpentBumpResult creates and returns a BumpResult given the
// monitored record has unknown spends.
func (t *TxPublisher) createUnknownSpentBumpResult(
	r *monitorRecord) *BumpResult {

	// Create a result that will be sent to the resultChan which is listened
	// by the caller.
	result := &BumpResult{
		Event:       TxUnknownSpend,
		Tx:          r.tx,
		requestID:   r.requestID,
		Err:         ErrUnknownSpent,
		SpentInputs: r.spentInputs,
	}

	// Calculate the next fee rate for the retry.
	feeRate, err := t.calculateRetryFeeRate(r)
	if err != nil {
		// Overwrite the event and error so the sweeper will
		// remove this input.
		result.Event = TxFatal
		result.Err = err
	}

	// Attach the new fee rate to be used for the next sweeping attempt.
	result.FeeRate = feeRate

	return result
}

// createAndPublishTx creates a new tx with a higher fee rate and publishes it
// to the network. It will update the record with the new tx and fee rate if
// successfully created, and return the result when published successfully.
func (t *TxPublisher) createAndPublishTx(
	r *monitorRecord) fn.Option[BumpResult] {

	// Fetch the old tx.
	oldTx := r.tx

	// Create a new tx with the new fee rate.
	//
	// NOTE: The fee function is expected to have increased its returned
	// fee rate after calling the SkipFeeBump method. So we can use it
	// directly here.
	sweepCtx, err := t.createAndCheckTx(r)

	// An exact transaction already known to the backend is an accepted
	// candidate. Continue through idempotent wallet publication so the
	// monitor can adopt it after an earlier ambiguous publication error.
	if err != nil && !isKnownTransaction(err) {
		return t.handleReplacementTxError(r, oldTx, err)
	}

	// Publish from a temporary record. The monitored record must continue
	// to describe the last accepted transaction until this candidate has
	// actually been published.
	candidateReq := *r.req
	candidateReq.ExtraTxOut = sweepCtx.extraTxOut
	record := &monitorRecord{
		requestID:         r.requestID,
		tx:                sweepCtx.tx,
		req:               &candidateReq,
		feeFunction:       r.feeFunction,
		fee:               sweepCtx.fee,
		outpointToTxIndex: sweepCtx.outpointToTxIndex,
	}

	// Attempt to broadcast this new tx. Leave r.tx intact and mark
	// retryCandidate so a persistence failure can retry at this rate.
	result, err := t.broadcast(record)
	if err != nil {
		log.Infof("Failed to broadcast replacement tx %v: %v",
			sweepCtx.tx.TxHash(), err)
		r.retryCandidate.Store(true)

		return fn.None[BumpResult]()
	}

	isFeeErr := isReplacementFeeError(result.Err)
	if result.Err != nil {
		conflict := t.findForeignMempoolConflict(r, isFeeErr)
		if conflict != nil {
			conflict.Tx = oldTx
			return fn.Some(*conflict)
		}
	}

	// If the result error is fee related, we will return no error and let
	// the fee bumper retry it at next block.
	//
	// NOTE: we may get this error if we've bypassed the mempool check,
	// which means we are using neutrino backend.
	if isFeeErr {
		log.Debugf("Failed to bump tx %v: %v", oldTx.TxHash(),
			result.Err)

		return fn.None[BumpResult]()
	}

	// A successful replacement tx is created, attach the old tx.
	result.ReplacedTx = oldTx

	// A wallet publication error is ambiguous: the transaction may already
	// be accepted by the backend or rebroadcaster. Keep monitoring the last
	// accepted transaction and retry this candidate rate instead of
	// retiring its inputs.
	if result.Event == TxFailed {
		r.retryCandidate.Store(true)

		return fn.None[BumpResult]()
	}

	// The candidate is accepted. It is now safe to replace the monitored
	// transaction and its auxiliary output metadata.
	t.updateRecord(r, sweepCtx)

	log.Debugf("Replaced tx=%v with new tx=%v", oldTx.TxHash(),
		sweepCtx.tx.TxHash())

	// Otherwise, it's a successful RBF, set the event and return.
	result.Event = TxReplaced

	return fn.Some(*result)
}

// isUnknownSpent checks whether the inputs of the tx has already been spent by
// a tx not known to us. When a tx is not confirmed, yet its inputs has been
// spent, then it must be spent by a different tx other than the sweeping tx
// here.
func (t *TxPublisher) isUnknownSpent(r *monitorRecord,
	spends map[wire.OutPoint]*wire.MsgTx) bool {

	txid := r.tx.TxHash()

	// Iterate all the spending txns and check if they match the sweeping
	// tx.
	for op, spendingTx := range spends {
		spendingTxID := spendingTx.TxHash()

		// If the spending tx is the same as the sweeping tx then we are
		// good.
		if spendingTxID == txid {
			continue
		}

		log.Warnf("Detected unknown spend of input=%v in tx=%v", op,
			spendingTx.TxHash())

		return true
	}

	return false
}

// getSpentInputs performs a non-blocking read on the spending subscriptions to
// see whether any of the monitored inputs has been spent. A map of inputs with
// their spending txns are returned if found. An error indicates that the
// inputs could not be checked reliably.
func (t *TxPublisher) getSpentInputs(
	r *monitorRecord) (map[wire.OutPoint]*wire.MsgTx, error) {

	// Create a slice to record the inputs spent.
	spentInputs := make(map[wire.OutPoint]*wire.MsgTx, len(r.req.Inputs))

	// Iterate all the inputs and check if they have been spent already.
	for _, inp := range r.req.Inputs {
		op := inp.OutPoint()

		// For wallet utxos, the height hint is not set - we don't need
		// to monitor them for third party spend.
		//
		// TODO(yy): We need to properly lock wallet utxos before
		// skipping this check as the same wallet utxo can be used by
		// different sweeping txns.
		heightHint := inp.HeightHint()
		if heightHint == 0 {
			heightHint = uint32(t.currentHeight.Load())
			log.Debugf("Checking wallet input %v using heightHint "+
				"%v", op, heightHint)
		}

		// If the input has already been spent after the height hint, a
		// spend event is sent back immediately.
		spendEvent, err := t.cfg.Notifier.RegisterSpendNtfn(
			&op, inp.SignDesc().Output.PkScript, heightHint,
		)
		if err != nil {
			return nil, fmt.Errorf(
				"register spend notification for %v: %w",
				op, err,
			)
		}

		// Remove the subscription when exit.
		defer spendEvent.Cancel()

		// Do a non-blocking read to see if the output has been spent.
		select {
		case spend, ok := <-spendEvent.Spend:
			if !ok {
				return nil, fmt.Errorf(
					"spend notification for %v closed", op,
				)
			}

			spendingTx := spend.SpendingTx

			log.Debugf("Detected spent of input=%v in tx=%v", op,
				spendingTx.TxHash())

			spentInputs[op] = spendingTx

		// Move to the next input.
		default:
			log.Tracef("Input %v not spent yet", op)
		}
	}

	return spentInputs, nil
}

// calcCurrentConfTarget calculates the current confirmation target based on
// the deadline height. The conf target is capped at 0 if the deadline has
// already been past.
func calcCurrentConfTarget(currentHeight, deadline int32) uint32 {
	var confTarget uint32

	// Calculate how many blocks left until the deadline.
	deadlineDelta := deadline - currentHeight

	// If we are already past the deadline, we will set the conf target to
	// be 1.
	if deadlineDelta < 0 {
		log.Warnf("Deadline is %d blocks behind current height %v",
			-deadlineDelta, currentHeight)

		confTarget = 0
	} else {
		confTarget = uint32(deadlineDelta)
	}

	return confTarget
}

// sweepTxCtx houses a sweep transaction with additional context.
type sweepTxCtx struct {
	tx *wire.MsgTx

	fee btcutil.Amount

	extraTxOut fn.Option[SweepOutput]

	// outpointToTxIndex maps the outpoint of the inputs to their index in
	// the sweep transaction.
	outpointToTxIndex map[wire.OutPoint]int
}

// createSweepTx creates a sweeping tx based on the given inputs, change
// address and fee rate.
func (t *TxPublisher) createSweepTx(inputs []input.Input,
	changePkScript lnwallet.AddrWithKey,
	feeRate chainfee.SatPerKWeight) (*sweepTxCtx, error) {

	// Validate and calculate the fee and change amount.
	txFee, changeOutputsOpt, locktimeOpt, err := prepareSweepTx(
		inputs, changePkScript, feeRate, t.currentHeight.Load(),
		t.cfg.AuxSweeper,
	)
	if err != nil {
		return nil, err
	}

	var (
		// Create the sweep transaction that we will be building. We
		// use version 2 as it is required for CSV.
		sweepTx = wire.NewMsgTx(2)

		// We'll add the inputs as we go so we know the final ordering
		// of inputs to sign.
		idxs []input.Input
	)

	// We start by adding all inputs that commit to an output. We do this
	// since the input and output index must stay the same for the
	// signatures to be valid.
	outpointToTxIndex := make(map[wire.OutPoint]int)
	for _, o := range inputs {
		if o.RequiredTxOut() == nil {
			continue
		}

		idxs = append(idxs, o)
		sweepTx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: o.OutPoint(),
			Sequence:         o.BlocksToMaturity(),
		})
		sweepTx.AddTxOut(o.RequiredTxOut())

		outpointToTxIndex[o.OutPoint()] = len(sweepTx.TxOut) - 1
	}

	// Sum up the value contained in the remaining inputs, and add them to
	// the sweep transaction.
	for _, o := range inputs {
		if o.RequiredTxOut() != nil {
			continue
		}

		idxs = append(idxs, o)
		sweepTx.AddTxIn(&wire.TxIn{
			PreviousOutPoint: o.OutPoint(),
			Sequence:         o.BlocksToMaturity(),
		})
	}

	// If we have change outputs to add, then add it the sweep transaction
	// here.
	changeOutputsOpt.WhenSome(func(changeOuts []SweepOutput) {
		for i := range changeOuts {
			sweepTx.AddTxOut(&changeOuts[i].TxOut)
		}
	})

	// We'll default to using the current block height as locktime, if none
	// of the inputs commits to a different locktime.
	sweepTx.LockTime = uint32(locktimeOpt.UnwrapOr(t.currentHeight.Load()))

	prevInputFetcher, err := input.MultiPrevOutFetcher(inputs)
	if err != nil {
		return nil, fmt.Errorf("error creating prev input fetcher "+
			"for hash cache: %v", err)
	}
	hashCache := txscript.NewTxSigHashes(sweepTx, prevInputFetcher)

	// With all the inputs in place, use each output's unique input script
	// function to generate the final witness required for spending.
	addInputScript := func(idx int, tso input.Input) error {
		inputScript, err := tso.CraftInputScript(
			t.cfg.Signer, sweepTx, hashCache, prevInputFetcher, idx,
		)
		if err != nil {
			return err
		}

		sweepTx.TxIn[idx].Witness = inputScript.Witness

		if len(inputScript.SigScript) == 0 {
			return nil
		}

		sweepTx.TxIn[idx].SignatureScript = inputScript.SigScript

		return nil
	}

	for idx, inp := range idxs {
		if err := addInputScript(idx, inp); err != nil {
			return nil, err
		}
	}

	log.Debugf("Created sweep tx %v for inputs:\n%v", sweepTx.TxHash(),
		inputTypeSummary(inputs))

	// Try to locate the extra change output, though there might be None.
	extraTxOut := fn.MapOption(
		func(sweepOuts []SweepOutput) fn.Option[SweepOutput] {
			for _, sweepOut := range sweepOuts {
				if !sweepOut.IsExtra {
					continue
				}

				// If we sweep outputs of a custom channel, the
				// custom leaves in those outputs will be merged
				// into a single output, even if we sweep
				// multiple outputs (e.g. to_remote and breached
				// to_local of a breached channel) at the same
				// time. So there will only ever be one extra
				// output.
				log.Debugf("Sweep produced extra_sweep_out=%v",
					lnutils.SpewLogClosure(sweepOut))

				return fn.Some(sweepOut)
			}

			return fn.None[SweepOutput]()
		},
	)(changeOutputsOpt)

	return &sweepTxCtx{
		tx:                sweepTx,
		fee:               txFee,
		extraTxOut:        fn.FlattenOption(extraTxOut),
		outpointToTxIndex: outpointToTxIndex,
	}, nil
}

// prepareSweepTx returns the tx fee, a set of optional change outputs and an
// optional locktime after a series of validations:
// 1. check the locktime has been reached.
// 2. check the locktimes are the same.
// 3. check the inputs cover the outputs.
//
// NOTE: if the change amount is below dust, it will be added to the tx fee.
func prepareSweepTx(inputs []input.Input, changePkScript lnwallet.AddrWithKey,
	feeRate chainfee.SatPerKWeight, currentHeight int32,
	auxSweeper fn.Option[AuxSweeper]) (
	btcutil.Amount, fn.Option[[]SweepOutput], fn.Option[int32], error) {

	noChange := fn.None[[]SweepOutput]()
	noLocktime := fn.None[int32]()

	// Given the set of inputs we have, if we have an aux sweeper, then
	// we'll attempt to see if we have any other change outputs we'll need
	// to add to the sweep transaction.
	changePkScripts := [][]byte{changePkScript.DeliveryAddress}

	var extraChangeOut fn.Option[SweepOutput]
	err := fn.MapOptionZ(
		auxSweeper, func(aux AuxSweeper) error {
			extraOut := aux.DeriveSweepAddr(inputs, changePkScript)
			if err := extraOut.Err(); err != nil {
				return err
			}

			extraChangeOut = extraOut.LeftToSome()

			return nil
		},
	)
	if err != nil {
		return 0, noChange, noLocktime, err
	}

	// We also add the extra change output to the change pk scripts.
	//
	// NOTE: The weight estimation will not be quite accurate because the
	// witness data is greater when overlay channels are used. But that
	// shouldn't be a problem since we will increase the fee rate
	// incrementally via the fee function.
	extraChangeOut.WhenSome(func(o SweepOutput) {
		changePkScripts = append(changePkScripts, o.TxOut.PkScript)
	})

	// Creating a weight estimator with nil outputs and zero max fee rate.
	// We don't allow adding customized outputs in the sweeping tx, and the
	// fee rate is already being managed before we get here.
	inputs, estimator, err := getWeightEstimate(
		inputs, nil, feeRate, 0, changePkScripts,
	)
	if err != nil {
		return 0, noChange, noLocktime, err
	}

	txFee := estimator.fee()

	var (
		// Track whether any of the inputs require a certain locktime.
		locktime = int32(-1)

		// We keep track of total input amount, and required output
		// amount to use for calculating the change amount below.
		totalInput     btcutil.Amount
		requiredOutput btcutil.Amount
	)

	// If we have an extra change output, then we'll add it as a required
	// output amt.
	extraChangeOut.WhenSome(func(o SweepOutput) {
		requiredOutput += btcutil.Amount(o.Value)
	})

	// Go through each input and check if the required lock times have
	// reached and are the same.
	for _, o := range inputs {
		// If the input has a required output, we'll add it to the
		// required output amount.
		if o.RequiredTxOut() != nil {
			requiredOutput += btcutil.Amount(
				o.RequiredTxOut().Value,
			)
		}

		// Update the total input amount.
		totalInput += btcutil.Amount(o.SignDesc().Output.Value)

		lt, ok := o.RequiredLockTime()

		// Skip if the input doesn't require a lock time.
		if !ok {
			continue
		}

		// Check if the lock time has reached
		if lt > uint32(currentHeight) {
			return 0, noChange, noLocktime,
				fmt.Errorf("%w: current height is %v, "+
					"locktime is %v", ErrLocktimeImmature,
					currentHeight, lt)
		}

		// If another input commits to a different locktime, they
		// cannot be combined in the same transaction.
		if locktime != -1 && locktime != int32(lt) {
			return 0, noChange, noLocktime, ErrLocktimeConflict
		}

		// Update the locktime for next iteration.
		locktime = int32(lt)
	}

	// Make sure total output amount is less than total input amount.
	if requiredOutput+txFee > totalInput {
		log.Errorf("Insufficient input to create sweep tx: "+
			"input_sum=%v, output_sum=%v", totalInput,
			requiredOutput+txFee)

		return 0, noChange, noLocktime, ErrNotEnoughInputs
	}

	// The value remaining after the required output and fees is the
	// change output.
	changeAmt := totalInput - requiredOutput - txFee
	changeOuts := make([]SweepOutput, 0, 2)

	extraChangeOut.WhenSome(func(o SweepOutput) {
		changeOuts = append(changeOuts, o)
	})

	// We'll calculate the dust limit for the given changePkScript since it
	// is variable.
	changeFloor := lnwallet.DustLimitForSize(
		len(changePkScript.DeliveryAddress),
	)

	switch {
	// If the change amount is dust, we'll move it into the fees, and
	// ignore it.
	case changeAmt < changeFloor:
		log.Infof("Change amt %v below dustlimit %v, not adding "+
			"change output", changeAmt, changeFloor)

		// If there's no required output, and the change output is a
		// dust, it means we are creating a tx without any outputs. In
		// this case we'll return an error. This could happen when
		// creating a tx that has an anchor as the only input.
		if requiredOutput == 0 {
			return 0, noChange, noLocktime, ErrTxNoOutput
		}

		// The dust amount is added to the fee.
		txFee += changeAmt

	// Otherwise, we'll actually recognize it as a change output.
	default:
		changeOuts = append(changeOuts, SweepOutput{
			TxOut: wire.TxOut{
				Value:    int64(changeAmt),
				PkScript: changePkScript.DeliveryAddress,
			},
			IsExtra:     false,
			InternalKey: changePkScript.InternalKey,
		})
	}

	// Optionally set the locktime.
	locktimeOpt := fn.Some(locktime)
	if locktime == -1 {
		locktimeOpt = noLocktime
	}

	var changeOutsOpt fn.Option[[]SweepOutput]
	if len(changeOuts) > 0 {
		changeOutsOpt = fn.Some(changeOuts)
	}

	log.Debugf("Creating sweep tx for %v inputs (%s) using %v, "+
		"tx_weight=%v, tx_fee=%v, locktime=%v, parents_count=%v, "+
		"parents_fee=%v, parents_weight=%v, current_height=%v",
		len(inputs), inputTypeSummary(inputs), feeRate,
		estimator.weight(), txFee, locktimeOpt, len(estimator.parents),
		estimator.parentsFee, estimator.parentsWeight, currentHeight)

	return txFee, changeOutsOpt, locktimeOpt, nil
}

// handleReplacementTxError handles the error returned from creating the
// replacement tx. It returns a BumpResult that should be notified to the
// sweeper.
func (t *TxPublisher) handleReplacementTxError(r *monitorRecord,
	oldTx *wire.MsgTx, err error) fn.Option[BumpResult] {

	// Check for a competing foreign mempool spend before fee-retry or
	// retention branches so an active conflict isolates promptly. On
	// replacement fee refusals, skip a sole tracked input so the deadline
	// fee function can keep escalating to outbid a replaceable competitor.
	isFeeErr := isReplacementFeeError(err)
	conflict := t.findForeignMempoolConflict(r, isFeeErr)
	if conflict != nil {
		conflict.Tx = oldTx
		return fn.Some(*conflict)
	}

	// If the error is fee related, we will return no error and let the fee
	// bumper retry it at next block.
	//
	// NOTE: we can check the RBF error here and ask the fee function to
	// recalculate the fee rate. However, this would defeat the purpose of
	// using a deadline based fee function:
	// - if the deadline is far away, there's no rush to RBF the tx.
	// - if the deadline is close, we expect the fee function to give us a
	//   higher fee rate. If the fee rate cannot satisfy the RBF rules, it
	//   means the budget is not enough.
	if isFeeErr {
		log.Debugf("Failed to bump tx %v: %v", oldTx.TxHash(), err)
		return fn.None[BumpResult]()
	}

	// Rejection did not displace oldTx. Keep its existing monitoring and
	// rebroadcast instead of diagnosing standalone probes against it.
	if errors.Is(err, errMempoolRejected) {
		r.retainedReplacement.Store(true)
		return fn.None[BumpResult]()
	}

	if errors.Is(err, ErrInputMissing) {
		// An inconclusive check cannot displace the accepted tx.
		// Existing block processing will observe a later actual spend.
		spends, spendErr := t.getSpentInputs(r)
		if spendErr != nil || len(spends) == 0 {
			r.retainedReplacement.Store(true)
			return fn.None[BumpResult]()
		}
		r.spentInputs = spends
		result := t.createUnknownSpentBumpResult(r)
		result.Tx = oldTx

		return fn.Some(*result)
	}

	// Return a failed event to retry the sweep.
	event := TxFailed

	// Calculate the next fee rate for the retry.
	feeRate, ferr := t.calculateRetryFeeRate(r)
	if ferr != nil {
		// If there's an error with the fee calculation, we need to
		// abort the sweep.
		event = TxFatal
	}

	// If the error is not fee related, we will return a `TxFailed` event so
	// this input can be retried.
	result := fn.Some(BumpResult{
		Event:     event,
		Tx:        oldTx,
		Err:       err,
		requestID: r.requestID,
		FeeRate:   feeRate,
	})

	// If the tx doesn't not have enough budget, or if the inputs amounts
	// are not sufficient to cover the budget, we will return a result so
	// the sweeper can handle it by re-clustering the utxos.
	if errors.Is(err, ErrNotEnoughBudget) ||
		errors.Is(err, ErrNotEnoughInputs) {

		log.Warnf("Fail to fee bump tx %v: %v", oldTx.TxHash(), err)
		return result
	}

	// Otherwise, an unexpected error occurred, we will log an error and let
	// the sweeper retry the whole process.
	log.Errorf("Failed to bump tx %v: %v", oldTx.TxHash(), err)

	return result
}

// calculateRetryFeeRate calculates a new fee rate to be used as the starting
// fee rate for the next sweep attempt if the inputs are to be retried. When the
// fee function is nil it will be created here, and an error is returned if the
// fee func cannot be initialized.
func (t *TxPublisher) calculateRetryFeeRate(
	r *monitorRecord) (chainfee.SatPerKWeight, error) {

	// Get the fee function, which will be used to decided the next fee rate
	// to use if the sweeper decides to retry sweeping this input.
	feeFunc := r.feeFunction

	// When the record is failed before the initial broadcast is attempted,
	// it will have a nil fee func. In this case, we'll create the fee func
	// here.
	//
	// NOTE: Since the current record is failed and will be deleted, we
	// don't need to update the record on this fee function. We only need
	// the fee rate data so the sweeper can pick up where we left off.
	if feeFunc == nil {
		f, err := t.initializeFeeFunction(r.req)
		if errors.Is(err, errStartingFeeRateTooHigh) {
			// Retry using an estimated rate without modifying the
			// monitored record's request.
			req := *r.req
			req.StartingFeeRate = fn.None[chainfee.SatPerKWeight]()
			f, err = t.initializeFeeFunction(&req)
		}

		// Propagate any remaining initialization error to the caller.
		if err != nil {
			log.Errorf("Failed to create fee func for record %v: "+
				"%v", r.requestID, err)

			return 0, err
		}

		feeFunc = f
	}

	// Since we failed to sweep the inputs, either the sweeping tx has been
	// replaced by another party's tx, or the current output values cannot
	// cover the budget, we missed this block window to increase its fee
	// rate. To make sure the fee rate stays in the initial line, we now ask
	// the fee function to give us the next fee rate as if the sweeping tx
	// were RBFed. This new fee rate will be used as the starting fee rate
	// if the upper system decides to continue sweeping the rest of the
	// inputs.
	_, err := feeFunc.Increment()
	if err != nil {
		// At its ceiling the existing rate remains usable for retry,
		// for example after a temporary mempool restriction clears.
		log.Warnf("Failed to calculate the next fee rate for "+
			"Record(%v): %v", r.requestID, err)
	}

	return feeFunc.FeeRate(), nil
}
