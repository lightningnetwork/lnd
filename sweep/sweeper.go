package sweep

import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/btcsuite/btcwallet/chain"
	base "github.com/btcsuite/btcwallet/wallet"
	"github.com/lightningnetwork/lnd/chainio"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lnutils"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
)

var (
	// ErrRemoteSpend is returned in case an output that we try to sweep is
	// confirmed in a tx of the remote party.
	ErrRemoteSpend = errors.New("remote party swept utxo")

	// ErrFeePreferenceTooLow is returned when the fee preference gives a
	// fee rate that's below the relay fee rate.
	ErrFeePreferenceTooLow = errors.New("fee preference too low")

	// ErrExclusiveGroupSpend is returned in case a different input of the
	// same exclusive group was spent.
	ErrExclusiveGroupSpend = errors.New("other member of exclusive group " +
		"was spent")

	// ErrSweeperShuttingDown is an error returned when a client attempts to
	// make a request to the UtxoSweeper, but it is unable to handle it as
	// it is/has already been stopped.
	ErrSweeperShuttingDown = errors.New("utxo sweeper shutting down")

	// DefaultDeadlineDelta defines a default deadline delta (1 week) to be
	// used when sweeping inputs with no deadline pressure.
	DefaultDeadlineDelta = int32(1008)
)

// Params contains the parameters that control the sweeping process.
type Params struct {
	// StrengthenOnly merges strictly higher budgets and earlier deadlines
	// without adding a result listener or weakening existing settings.
	StrengthenOnly bool

	// ExclusiveGroup identifies mutually exclusive inputs. Each member is
	// swept in a transaction by itself. Spending one member, or offering it
	// to the sweeper again, excludes all other members from the sweeper.
	// Use NoInputBatch when an independent input only needs transaction
	// isolation.
	ExclusiveGroup *uint64

	// ParentConfirmed records caller-known parent confirmation. For an
	// exclusive group, it excludes alternatives even if this input was
	// previously removed and is now offered as new.
	ParentConfirmed bool

	// NoInputBatch prevents this input from being batched with other sweep
	// inputs. Wallet inputs may still be added to fund the sweep. Unlike an
	// exclusive group, this does not create a relationship with any other
	// input, so spending it never excludes another input.
	NoInputBatch bool

	// DeadlineHeight specifies an absolute block height that this input
	// should be confirmed by. This value is used by the fee bumper to
	// decide its urgency and adjust its feerate used.
	DeadlineHeight fn.Option[int32]

	// Budget specifies the maximum amount of satoshis that can be spent on
	// fees for this sweep.
	Budget btcutil.Amount

	// Immediate indicates that the input should be swept immediately
	// without waiting for blocks to come to trigger the sweeping of
	// inputs.
	Immediate bool

	// StartingFeeRate is an optional parameter that can be used to specify
	// the initial fee rate to use for the fee function.
	StartingFeeRate fn.Option[chainfee.SatPerKWeight]
}

// String returns a human readable interpretation of the sweep parameters.
func (p Params) String() string {
	deadline := "none"
	p.DeadlineHeight.WhenSome(func(d int32) {
		deadline = fmt.Sprintf("%d", d)
	})

	exclusiveGroup := "none"
	if p.ExclusiveGroup != nil {
		exclusiveGroup = fmt.Sprintf("%d", *p.ExclusiveGroup)
	}

	return fmt.Sprintf("startingFeeRate=%v, immediate=%v, "+
		"exclusive_group=%v, no_input_batch=%v, budget=%v, "+
		"deadline=%v", p.StartingFeeRate, p.Immediate, exclusiveGroup,
		p.NoInputBatch, p.Budget, deadline)
}

// SweepState represents the current state of a pending input.
//
//nolint:revive
type SweepState uint8

const (
	// Init is the initial state of a pending input. This is set when a new
	// sweeping request for a given input is made.
	Init SweepState = iota

	// PendingPublish specifies an input's state where it's already been
	// included in a sweeping tx but the tx is not published yet.  Inputs
	// in this state should not be used for grouping again.
	PendingPublish

	// Published is the state where the input's sweeping tx has
	// successfully been published. Inputs in this state can only be
	// updated via RBF.
	Published

	// PublishFailed is the state when an error is returned from publishing
	// the sweeping tx. Inputs in this state can be re-grouped in to a new
	// sweeping tx.
	PublishFailed

	// Swept is the final state of a pending input. This is set when the
	// input has been successfully swept.
	Swept

	// Excluded is the state of a pending input that has been excluded and
	// can no longer be swept. For instance, when one of the three anchor
	// sweeping transactions confirmed, the remaining two will be excluded.
	Excluded

	// Fatal is the final state of a pending input. Inputs ending in this
	// state won't be retried. This could happen,
	// - when a pending input has too many failed publish attempts;
	// - the input has been spent by another party;
	// - a singleton mempool probe isolated an input-attributable failure;
	// - unknown broadcast error is returned.
	Fatal
)

// String gives a human readable text for the sweep states.
func (s SweepState) String() string {
	switch s {
	case Init:
		return "Init"

	case PendingPublish:
		return "PendingPublish"

	case Published:
		return "Published"

	case PublishFailed:
		return "PublishFailed"

	case Swept:
		return "Swept"

	case Excluded:
		return "Excluded"

	case Fatal:
		return "Fatal"

	default:
		return "Unknown"
	}
}

// RBFInfo stores the information required to perform a RBF bump on a pending
// sweeping tx.
type RBFInfo struct {
	// Txid is the txid of the sweeping tx.
	Txid chainhash.Hash

	// FeeRate is the fee rate of the sweeping tx.
	FeeRate chainfee.SatPerKWeight

	// Fee is the total fee of the sweeping tx.
	Fee btcutil.Amount
}

// SweeperInput is created when an input reaches the main loop for the first
// time. It wraps the input and tracks all relevant state that is needed for
// sweeping.
type SweeperInput struct {
	input.Input

	// state tracks the current state of the input.
	state SweepState

	// refreshAfterPublish records parameters that changed after the current
	// publication request was sent.
	refreshAfterPublish bool

	// refreshImmediately schedules that follow-up between blockbeats.
	refreshImmediately bool

	// manualUpdatePending protects a new fee preference from the result
	// of a publication that used the previous one.
	manualUpdatePending bool

	// listeners is a list of channels over which the final outcome of the
	// sweep needs to be broadcasted.
	listeners []chan Result

	// ntfnRegCancel is populated with a function that cancels the chain
	// notifier spend registration.
	ntfnRegCancel func()

	// publishAttempts records the number of attempts that have already been
	// made to sweep this tx.
	publishAttempts int

	// params contains the parameters that control the sweeping process.
	params Params

	// lastFeeRate is the most recent fee rate used for this input within a
	// transaction broadcast to the network.
	lastFeeRate chainfee.SatPerKWeight

	// rbf records the RBF constraints.
	rbf fn.Option[RBFInfo]

	// DeadlineHeight is the deadline height for this input. This is
	// different from the DeadlineHeight in its params as it's an actual
	// value than an option.
	DeadlineHeight int32
}

// String returns a human readable interpretation of the pending input.
func (p *SweeperInput) String() string {
	return fmt.Sprintf("%v (%v)", p.Input.OutPoint(), p.Input.WitnessType())
}

// terminated returns a boolean indicating whether the input has reached a
// final state.
func (p *SweeperInput) terminated() bool {
	switch p.state {
	// If the input has reached a final state, that it's either
	// been swept, or failed, or excluded, we will remove it from
	// our sweeper.
	case Fatal, Swept, Excluded:
		return true

	default:
		return false
	}
}

// isMature returns a boolean indicating whether the input has a timelock that
// has been reached or not. The locktime found is also returned.
func (p *SweeperInput) isMature(currentHeight uint32) (bool, uint32) {
	locktime, _ := p.RequiredLockTime()
	if currentHeight < locktime {
		log.Debugf("Input %v has locktime=%v, current height is %v",
			p, locktime, currentHeight)

		return false, locktime
	}

	// If the input has a CSV that's not yet reached, we will skip
	// this input and wait for the expiry.
	//
	// NOTE: We need to consider whether this input can be included in the
	// next block or not, which means the CSV will be checked against the
	// currentHeight plus one.
	locktime = p.BlocksToMaturity() + p.HeightHint()
	if currentHeight+1 < locktime {
		log.Debugf("Input %v has CSV expiry=%v, current height is %v, "+
			"skipped sweeping", p, locktime, currentHeight)

		return false, locktime
	}

	return true, locktime
}

// InputsMap is a type alias for a set of pending inputs.
type InputsMap = map[wire.OutPoint]*SweeperInput

// inputsMapToString returns a human readable interpretation of the pending
// inputs.
func inputsMapToString(inputs InputsMap) string {
	if len(inputs) == 0 {
		return ""
	}

	inps := make([]input.Input, 0, len(inputs))
	for _, in := range inputs {
		inps = append(inps, in)
	}

	return "\n" + inputTypeSummary(inps)
}

// pendingSweepsReq is an internal message we'll use to represent an external
// caller's intent to retrieve all of the pending inputs the UtxoSweeper is
// attempting to sweep.
type pendingSweepsReq struct {
	respChan chan map[wire.OutPoint]*PendingInputResponse
	errChan  chan error
}

// PendingInputResponse contains information about an input that is currently
// being swept by the UtxoSweeper.
type PendingInputResponse struct {
	// OutPoint is the identify outpoint of the input being swept.
	OutPoint wire.OutPoint

	// WitnessType is the witness type of the input being swept.
	WitnessType input.WitnessType

	// Amount is the amount of the input being swept.
	Amount btcutil.Amount

	// LastFeeRate is the most recent fee rate used for the input being
	// swept within a transaction broadcast to the network.
	LastFeeRate chainfee.SatPerKWeight

	// BroadcastAttempts is the number of attempts we've made to sweept the
	// input.
	BroadcastAttempts int

	// Params contains the sweep parameters for this pending request.
	Params Params

	// DeadlineHeight records the deadline height of this input.
	DeadlineHeight uint32

	// MaturityHeight is the block height that this input's locktime will
	// be expired at. For inputs with no locktime this value is zero.
	MaturityHeight uint32
}

// updateReq is an internal message we'll use to represent an external caller's
// intent to update the sweep parameters of a given input.
type updateReq struct {
	input        wire.OutPoint
	params       Params
	responseChan chan *updateResp
}

// updateResp is an internal message we'll use to hand off the response of a
// updateReq from the UtxoSweeper's main event loop back to the caller.
type updateResp struct {
	resultChan chan Result
	err        error
}

// UtxoSweeper is responsible for sweeping outputs back into the wallet
type UtxoSweeper struct {
	started uint32 // To be used atomically.
	stopped uint32 // To be used atomically.

	// Embed the blockbeat consumer struct to get access to the method
	// `NotifyBlockProcessed` and the `BlockbeatChan`.
	chainio.BeatConsumer

	cfg *UtxoSweeperConfig

	newInputs chan *sweepInputMessage
	spendChan chan *chainntnfs.SpendDetail

	// pendingSweepsReq is a channel that will be sent requests by external
	// callers in order to retrieve the set of pending inputs the
	// UtxoSweeper is attempting to sweep.
	pendingSweepsReqs chan *pendingSweepsReq

	// updateReqs is a channel that will be sent requests by external
	// callers who wish to bump the fee rate of a given input.
	updateReqs chan *updateReq

	// inputs is the total set of inputs the UtxoSweeper has been requested
	// to sweep.
	inputs InputsMap

	// excludedWalletInputs contains wallet UTXOs diagnosed as invalid. They
	// remain excluded from coin selection for the lifetime of the sweeper.
	excludedWalletInputs fn.Set[wire.OutPoint]

	currentOutputScript fn.Option[lnwallet.AddrWithKey]

	relayFeeRate chainfee.SatPerKWeight

	quit chan struct{}
	wg   sync.WaitGroup

	// currentHeight is the best known height of the main chain. This is
	// updated whenever a new block epoch is received.
	currentHeight int32

	// bumpRespChan is a channel that receives broadcast results from the
	// TxPublisher.
	bumpRespChan chan *bumpResp

	// preSignedReqs delivers PublishPreSignedTx requests into the main
	// event loop.
	preSignedReqs chan *preSignedTxMessage

	// preSignedAnchorResults delivers the final result of a pre-signed
	// tx's anchor sweep back into the main event loop.
	preSignedAnchorResults chan *preSignedAnchorResult

	// preSignedSpends delivers confirmed spends of the inputs of
	// pre-signed txs into the main event loop.
	preSignedSpends chan *preSignedSpend

	// preSigned tracks the pre-signed transactions whose lifecycle the
	// sweeper currently owns, keyed by txid.
	preSigned map[chainhash.Hash]*preSignedTxState
}

// Compile-time check for the chainio.Consumer interface.
var _ chainio.Consumer = (*UtxoSweeper)(nil)

// UtxoSweeperConfig contains dependencies of UtxoSweeper.
type UtxoSweeperConfig struct {
	// GenSweepScript generates a P2WKH script belonging to the wallet where
	// funds can be swept.
	GenSweepScript func() fn.Result[lnwallet.AddrWithKey]

	// FeeEstimator is used when crafting sweep transactions to estimate
	// the necessary fee relative to the expected size of the sweep
	// transaction.
	FeeEstimator chainfee.Estimator

	// Wallet contains the wallet functions that sweeper requires.
	Wallet Wallet

	// Notifier is an instance of a chain notifier we'll use to watch for
	// certain on-chain events.
	Notifier chainntnfs.ChainNotifier

	// Mempool is the mempool watcher that will be used to query whether a
	// given input is already being spent by a transaction in the mempool.
	Mempool chainntnfs.MempoolWatcher

	// Store stores the published sweeper txes.
	Store SweeperStore

	// Signer is used by the sweeper to generate valid witnesses at the
	// time the incubated outputs need to be spent.
	Signer input.Signer

	// MaxInputsPerTx specifies the default maximum number of inputs allowed
	// in a single sweep tx. If more need to be swept, multiple txes are
	// created and published.
	MaxInputsPerTx uint32

	// MaxFeeRate is the maximum fee rate allowed within the UtxoSweeper.
	MaxFeeRate chainfee.SatPerVByte

	// Aggregator is used to group inputs into clusters based on its
	// implemention-specific strategy.
	Aggregator UtxoAggregator

	// Publisher is used to publish the sweep tx crafted here and monitors
	// it for potential fee bumps.
	Publisher Bumper

	// NoDeadlineConfTarget is the conf target to use when sweeping
	// non-time-sensitive outputs.
	NoDeadlineConfTarget uint32
}

// Result is the struct that is pushed through the result channel. Callers can
// use this to be informed of the final sweep result. In case of a remote
// spend, Err will be ErrRemoteSpend.
type Result struct {
	// Err is the final result of the sweep. It is nil when the input is
	// swept successfully by us. ErrRemoteSpend is returned when another
	// party took the input.
	Err error

	// Tx is the transaction that spent the input.
	Tx *wire.MsgTx
}

// sweepInputMessage structs are used in the internal channel between the
// SweepInput call and the sweeper main loop.
type sweepInputMessage struct {
	input      input.Input
	params     Params
	resultChan chan Result
}

// New returns a new Sweeper instance.
func New(cfg *UtxoSweeperConfig) *UtxoSweeper {
	s := &UtxoSweeper{
		cfg:                  cfg,
		newInputs:            make(chan *sweepInputMessage),
		spendChan:            make(chan *chainntnfs.SpendDetail),
		updateReqs:           make(chan *updateReq),
		pendingSweepsReqs:    make(chan *pendingSweepsReq),
		quit:                 make(chan struct{}),
		inputs:               make(InputsMap),
		excludedWalletInputs: fn.NewSet[wire.OutPoint](),
		bumpRespChan:         make(chan *bumpResp, 100),
		preSignedReqs:        make(chan *preSignedTxMessage),
		preSignedAnchorResults: make(
			chan *preSignedAnchorResult, 100,
		),
		preSignedSpends: make(chan *preSignedSpend, 100),
		preSigned:       make(map[chainhash.Hash]*preSignedTxState),
	}

	// Mount the block consumer.
	s.BeatConsumer = chainio.NewBeatConsumer(s.quit, s.Name())

	return s
}

// Start starts the process of constructing and publish sweep txes.
func (s *UtxoSweeper) Start(beat chainio.Blockbeat) error {
	if !atomic.CompareAndSwapUint32(&s.started, 0, 1) {
		return nil
	}

	log.Info("Sweeper starting")

	// Retrieve relay fee for dust limit calculation. Assume that this will
	// not change from here on.
	s.relayFeeRate = s.cfg.FeeEstimator.RelayFeePerKW()

	// Set the current height.
	s.currentHeight = beat.Height()

	// Start sweeper main loop.
	s.wg.Add(1)
	go s.collector()

	return nil
}

// RelayFeePerKW returns the minimum fee rate required for transactions to be
// relayed.
func (s *UtxoSweeper) RelayFeePerKW() chainfee.SatPerKWeight {
	return s.relayFeeRate
}

// Stop stops sweeper from listening to block epochs and constructing sweep
// txes.
func (s *UtxoSweeper) Stop() error {
	if !atomic.CompareAndSwapUint32(&s.stopped, 0, 1) {
		return nil
	}

	log.Info("Sweeper shutting down...")
	defer log.Debug("Sweeper shutdown complete")

	close(s.quit)
	s.wg.Wait()

	return nil
}

// Name returns the name of the UTXO sweeper consumer.
func (s *UtxoSweeper) Name() string {
	return "UtxoSweeper"
}

// SweepInput sweeps inputs back into the wallet. The inputs will be batched and
// swept after the batch time window ends. A custom fee preference can be
// provided to determine what fee rate should be used for the input. Note that
// the input may not always be swept with this exact value, as its possible for
// it to be batched under the same transaction with other similar fee rate
// inputs.
//
// NOTE: Extreme care needs to be taken that input isn't changed externally.
// Because it is an interface and we don't know what is exactly behind it, we
// cannot make a local copy in sweeper.
//
// TODO(yy): make sure the caller is using the Result chan.
func (s *UtxoSweeper) SweepInput(inp input.Input,
	params Params) (chan Result, error) {

	if inp == nil || inp.OutPoint() == input.EmptyOutPoint ||
		inp.SignDesc() == nil {

		return nil, errors.New("nil input received")
	}

	absoluteTimeLock, _ := inp.RequiredLockTime()
	log.Debugf("Sweep request received: out_point=%v, witness_type=%v, "+
		"relative_time_lock=%v, absolute_time_lock=%v, amount=%v, "+
		"parent=(%v), params=(%v)", inp.OutPoint(), inp.WitnessType(),
		inp.BlocksToMaturity(), absoluteTimeLock,
		btcutil.Amount(inp.SignDesc().Output.Value),
		inp.UnconfParent(), params)

	sweeperInput := &sweepInputMessage{
		input:      inp,
		params:     params,
		resultChan: make(chan Result, 1),
	}

	// Deliver input to the main event loop.
	select {
	case s.newInputs <- sweeperInput:
	case <-s.quit:
		return nil, ErrSweeperShuttingDown
	}

	return sweeperInput.resultChan, nil
}

// removeConflictSweepDescendants removes any transactions from the wallet that
// spend outputs included in the passed outpoint set. This needs to be done in
// cases where we're not the only ones that can sweep an output, but there may
// exist unconfirmed spends that spend outputs created by a sweep transaction.
// The most common case for this is when someone sweeps our anchor outputs
// after 16 blocks. Moreover this is also needed for wallets which use neutrino
// as a backend when a channel is force closed and anchor cpfp txns are
// created to bump the initial commitment transaction. In this case an anchor
// cpfp is broadcasted for up to 3 commitment transactions (local,
// remote-dangling, remote). Using neutrino all of those transactions will be
// accepted (the commitment tx will be different in all of those cases) and have
// to be removed as soon as one of them confirmes (they do have the same
// ExclusiveGroup). For neutrino backends the corresponding BIP 157 serving full
// nodes do not signal invalid transactions anymore.
func (s *UtxoSweeper) removeConflictSweepDescendants(
	outpoints map[wire.OutPoint]struct{}) error {

	// Obtain all the past sweeps that we've done so far. We'll need these
	// to ensure that if the spendingTx spends any of the same inputs, then
	// we remove any transaction that may be spending those inputs from the
	// wallet.
	//
	// TODO(roasbeef): can be last sweep here if we remove anything confirmed
	// from the store?
	pastSweepHashes, err := s.cfg.Store.ListSweeps()
	if err != nil {
		return err
	}

	// We'll now go through each past transaction we published during this
	// epoch and cross reference the spent inputs. If there're any inputs
	// in common with the inputs the spendingTx spent, then we'll remove
	// those.
	//
	// TODO(roasbeef): need to start to remove all transaction hashes after
	// every N blocks (assumed point of no return)
	for _, sweepHash := range pastSweepHashes {
		sweepTx, err := s.cfg.Wallet.FetchTx(sweepHash)
		if err != nil {
			return err
		}

		// Transaction wasn't found in the wallet, may have already
		// been replaced/removed.
		if sweepTx == nil {
			// If it was removed, then we'll play it safe and mark
			// it as no longer need to be rebroadcasted.
			s.cfg.Wallet.CancelRebroadcast(sweepHash)
			continue
		}

		// Check to see if this past sweep transaction spent any of the
		// same inputs as spendingTx.
		var isConflicting bool
		for _, txIn := range sweepTx.TxIn {
			if _, ok := outpoints[txIn.PreviousOutPoint]; ok {
				isConflicting = true
				break
			}
		}

		if !isConflicting {
			continue
		}

		// If it is conflicting, then we'll signal the wallet to remove
		// all the transactions that are descendants of outputs created
		// by the sweepTx and the sweepTx itself.
		log.Debugf("Removing sweep txid=%v from wallet: %v",
			sweepTx.TxHash(), lnutils.SpewLogClosure(sweepTx))

		err = s.cfg.Wallet.RemoveDescendants(sweepTx)
		if err != nil {
			log.Warnf("Unable to remove descendants: %v", err)
		}

		// If this transaction was conflicting, then we'll stop
		// rebroadcasting it in the background.
		s.cfg.Wallet.CancelRebroadcast(sweepHash)
	}

	return nil
}

// collector is the sweeper main loop. It processes new inputs, spend
// notifications and counts down to publication of the sweep tx.
func (s *UtxoSweeper) collector() {
	defer s.wg.Done()

	for {
		// Clean inputs, which will remove inputs that are swept,
		// failed, or excluded from the sweeper and return inputs that
		// are either new or has been published but failed back, which
		// will be retried again here.
		s.updateSweeperInputs()

		select {
		// A new inputs is offered to the sweeper. We check to see if
		// we are already trying to sweep this input and if not, set up
		// a listener to spend and schedule a sweep.
		case input := <-s.newInputs:
			err := s.handleNewInput(input)
			if err != nil {
				log.Criticalf("Unable to handle new input: %v",
					err)

				return
			}

			// If this input is forced, we perform an sweep
			// immediately.
			//
			// TODO(ziggie): Make sure when `immediate` is selected
			// as a parameter that we only trigger the sweeping of
			// this specific input rather than triggering the sweeps
			// of all current pending inputs registered with the
			// sweeper.
			if input.params.Immediate {
				inputs := s.updateSweeperInputs()
				s.sweepPendingInputs(inputs, nil)
			}

		// A spend of one of our inputs is detected. Signal sweep
		// results to the caller(s).
		case spend := <-s.spendChan:
			s.handleInputSpent(spend)

		// A new external request has been received to retrieve all of
		// the inputs we're currently attempting to sweep.
		case req := <-s.pendingSweepsReqs:
			s.handlePendingSweepsReq(req)

		// A new external request has been received to bump the fee rate
		// of a given input.
		case req := <-s.updateReqs:
			resultChan, sweepNow, err := s.handleUpdateReq(req)
			req.responseChan <- &updateResp{
				resultChan: resultChan,
				err:        err,
			}

			// Perform a sweep immediately if asked and the update
			// scheduled a fresh attempt.
			if err == nil && sweepNow {
				inputs := s.updateSweeperInputs()
				if req.params.StrengthenOnly {
					ready, ok := inputs[req.input]
					if ok {
						single := InputsMap{}
						single[req.input] = ready
						s.sweepPendingInputs(
							single, nil,
						)
					}
				} else {
					s.sweepPendingInputs(inputs, nil)
				}
			}

		case resp := <-s.bumpRespChan:
			// Handle the bump event.
			err := s.handleBumpEvent(resp)
			if err != nil {
				log.Errorf("Failed to handle bump event: %v",
					err)
			}

		// A pre-signed transaction is handed to us to publish and
		// CPFP; take ownership of its lifecycle.
		case msg := <-s.preSignedReqs:
			s.handlePreSignedTxReq(msg)

		// The anchor sweep of a pre-signed transaction concluded.
		case r := <-s.preSignedAnchorResults:
			s.handlePreSignedAnchorResult(r)

		// An input of a pre-signed transaction was spent on chain,
		// either by the transaction itself or by a conflicting one.
		case ps := <-s.preSignedSpends:
			s.handlePreSignedSpend(ps)

		// A new block comes in, update the bestHeight, perform a check
		// over all pending inputs and publish sweeping txns if needed.
		case beat := <-s.BlockbeatChan:
			// Update the sweeper to the best height.
			s.currentHeight = beat.Height()

			// Update the inputs with the latest height.
			inputs := s.updateSweeperInputs()

			log.Debugf("Received new block: height=%v, attempt "+
				"sweeping %d inputs:%s", s.currentHeight,
				len(inputs),
				lnutils.NewLogClosure(func() string {
					return inputsMapToString(inputs)
				}))

			// Attempt to sweep any pending inputs.
			s.sweepPendingInputs(inputs, nil)

			// Drive the pre-signed transactions we own one step
			// further (publish once the locktime allows, register
			// their anchors).
			s.processPreSignedTxs()

			// Notify we've processed the block.
			s.NotifyBlockProcessed(beat, nil)

		case <-s.quit:
			// Release anyone waiting on a pre-signed tx outcome.
			s.failPreSignedTxs(ErrSweeperShuttingDown)

			return
		}
	}
}

// removeExclusiveGroup removes all inputs in the given exclusive group except
// the input specified by the outpoint. This function is called when one of the
// exclusive group inputs has been spent or updated. The other inputs won't ever
// be spendable and can be removed. This also prevents them from being part of
// future sweep transactions that would fail. In addition sweep transactions of
// those inputs will be removed from the wallet.
func (s *UtxoSweeper) removeExclusiveGroup(group uint64, op wire.OutPoint) {
	// Publisher requests can outlive their tracked inputs. Deliver the
	// exclusion even when no alternative remains in the live input map.
	s.cfg.Publisher.NotifyExclusiveGroup(group, op)

	for outpoint, input := range s.inputs {

		// Skip the input that caused the exclusive group to be removed.
		if outpoint == op {
			log.Debugf("Skipped removing exclusive input %v", input)

			continue
		}

		// Skip inputs that aren't exclusive.
		if input.params.ExclusiveGroup == nil {
			continue
		}

		// Skip inputs from other exclusive groups.
		if *input.params.ExclusiveGroup != group {
			continue
		}

		// Skip inputs that are already terminated.
		if input.terminated() {
			log.Tracef("Skipped sending error result for "+
				"input %v, state=%v", outpoint, input.state)

			continue
		}

		log.Debugf("Removing exclusive group for input %v", input)

		// Signal result channels.
		s.signalResult(input, Result{
			Err: ErrExclusiveGroupSpend,
		})

		// Update the input's state as it can no longer be swept.
		input.state = Excluded

		// Remove all unconfirmed transactions from the wallet which
		// spend the passed outpoint of the same exclusive group.
		outpoints := map[wire.OutPoint]struct{}{
			outpoint: {},
		}
		err := s.removeConflictSweepDescendants(outpoints)
		if err != nil {
			log.Warnf("Unable to remove conflicting sweep tx from "+
				"wallet for outpoint %v : %v", outpoint, err)
		}
	}
}

// signalResult notifies the listeners of the final result of the input sweep.
// It also cancels any pending spend notification.
func (s *UtxoSweeper) signalResult(pi *SweeperInput, result Result) {
	op := pi.OutPoint()
	listeners := pi.listeners

	if result.Err == nil {
		log.Tracef("Dispatching sweep success for %v to %v listeners",
			op, len(listeners),
		)
	} else {
		log.Tracef("Dispatching sweep error for %v to %v listeners: %v",
			op, len(listeners), result.Err,
		)
	}

	// Signal all listeners. Channel is buffered. Because we only send once
	// on every channel, it should never block.
	for _, resultChan := range listeners {
		resultChan <- result
	}

	// Cancel spend notification with chain notifier. This is not necessary
	// in case of a success, except for that a reorg could still happen.
	if pi.ntfnRegCancel != nil {
		log.Debugf("Canceling spend ntfn for %v", op)

		pi.ntfnRegCancel()
	}
}

// sweep takes a set of preselected inputs, creates a sweep tx and publishes
// the tx. The output address is only marked as used if the publish succeeds.
// walletConflicts follows this attempt until publication or normal block retry.
func (s *UtxoSweeper) sweep(set InputSet,
	walletConflicts fn.Set[wire.OutPoint]) error {

	return s.sweepRequest(
		set, walletConflicts, chainhash.Hash{}, false, nil,
	)
}

type acceptedSweep struct {
	tx        *wire.MsgTx
	record    *TxRecord
	atCeiling bool
}

// sweepRequest implements ordinary and provenance-recovery publication.
func (s *UtxoSweeper) sweepRequest(set InputSet,
	walletConflicts fn.Set[wire.OutPoint], replacesTxid chainhash.Hash,
	forceImmediate bool, resume *acceptedSweep) error {

	var sweepAddr lnwallet.AddrWithKey
	if resume != nil {
		if resume.tx == nil || len(resume.record.DeliveryAddress) == 0 {
			return fmt.Errorf(
				"accepted sweep has no delivery address",
			)
		}
		sweepAddr.DeliveryAddress = append(
			[]byte(nil), resume.record.DeliveryAddress...,
		)
	} else {
		// Generate an output script if there isn't an unused script
		// available.
		if s.currentOutputScript.IsNone() {
			addr, err := s.cfg.GenSweepScript().Unpack()
			if err != nil {
				return fmt.Errorf("gen sweep script: %w", err)
			}
			s.currentOutputScript = fn.Some(addr)

			log.Debugf("Created sweep DeliveryAddress %x",
				addr.DeliveryAddress)
		}

		var err error
		sweepAddr, err = s.currentOutputScript.UnwrapOrErr(
			fmt.Errorf("none sweep script"),
		)
		if err != nil {
			return err
		}
	}

	// Create a fee bump request and ask the publisher to broadcast it. The
	// publisher will then take over and start monitoring the tx for
	// potential fee bump.
	req := &BumpRequest{
		Inputs:          set.Inputs(),
		Budget:          feeBudget(set, sweepAddr.DeliveryAddress),
		DeadlineHeight:  set.DeadlineHeight(),
		DeliveryAddress: sweepAddr,
		MaxFeeRate:      s.cfg.MaxFeeRate.FeePerKWeight(),
		StartingFeeRate: set.StartingFeeRate(),
		Immediate:       forceImmediate || set.Immediate(),
		// TODO(yy): pass the strategy here.
	}
	if resume != nil {
		resumeFeeRate := chainfee.SatPerKWeight(resume.record.FeeRate)
		if resume.atCeiling {
			req.MaxFeeRate = resumeFeeRate
		}
		req.StartingFeeRate = fn.Some(resumeFeeRate)
		req.resumeTx = resume.tx
		req.resumeFeeRate = resumeFeeRate
		req.resumeFee = btcutil.Amount(resume.record.Fee)
		req.resumeAtCeiling = resume.atCeiling
	}
	if s.cfg.Store != nil {
		req.replacesTxid = replacesTxid
		req.persistTx = func(tx *wire.MsgTx,
			feeRate chainfee.SatPerKWeight, fee btcutil.Amount,
			replaces chainhash.Hash, deliveryAddress []byte,
			auxSweeper bool) error {

			return s.storeSweepTx(&TxRecord{
				Txid:     tx.TxHash(),
				FeeRate:  uint64(feeRate),
				Fee:      uint64(fee),
				Replaces: replaces,
				DeliveryAddress: append(
					[]byte(nil),
					deliveryAddress...),
				AuxSweeper: auxSweeper,
			}, set, false)
		}
	}

	// Retain group identity before publication; a later failed attempt
	// may remove the tracked input while this request remains accepted.
	for _, inp := range req.Inputs {
		pi, ok := s.inputs[inp.OutPoint()]
		if ok && pi.params.ExclusiveGroup != nil {
			req.ExclusiveGroup = pi.params.ExclusiveGroup
			break
		}
	}

	// Reschedule the inputs that we just tried to sweep. This is done in
	// case the following publish fails, we'd like to update the inputs'
	// publish attempts and rescue them in the next sweep.
	s.markInputsPendingPublish(set)

	// Broadcast will return a read-only chan that we will listen to for
	// this publish result and future RBF attempt.
	resp := s.cfg.Publisher.Broadcast(req)

	// Successfully sent the broadcast attempt, we now handle the result by
	// subscribing to the result chan and listen for future updates about
	// this tx.
	s.wg.Add(1)
	go s.monitorFeeBumpResult(
		set, resp, walletConflicts, replacesTxid, resume,
	)

	return nil
}

// markInputsPendingPublish updates the pending inputs with the given tx
// inputs. It also increments the `publishAttempts`.
func (s *UtxoSweeper) markInputsPendingPublish(set InputSet) {
	// Reschedule sweep.
	for _, input := range set.Inputs() {
		op := input.OutPoint()
		pi, ok := s.inputs[op]
		if !ok {
			// It could be that this input is an additional wallet
			// input that was attached. In that case there also
			// isn't a pending input to update.
			log.Tracef("Skipped marking input as pending "+
				"published: %v not found in pending inputs", op)

			continue
		}

		// If this input has already terminated, there's clearly
		// something wrong as it would have been removed. In this case
		// we log an error and skip marking this input as pending
		// publish.
		if pi.terminated() {
			log.Errorf("Expect input %v to not have terminated "+
				"state, instead it has %v", op, pi.state)

			continue
		}

		// Update the input's state.
		pi.state = PendingPublish
		pi.refreshAfterPublish = false
		pi.refreshImmediately = false
		pi.manualUpdatePending = false

		// Record another publish attempt.
		pi.publishAttempts++
	}
}

// storeSweepTx persists ownership and exact input provenance before a
// transaction is published.
func (s *UtxoSweeper) storeSweepTx(tr *TxRecord, set InputSet,
	published bool) error {

	walletInputs := fn.NewSet[wire.OutPoint]()
	if set != nil {
		if walletSet, ok := set.(interface {
			WalletInputOutpoints() []wire.OutPoint
		}); ok {
			tr.WalletInputs = walletSet.WalletInputOutpoints()
			walletInputs = fn.NewSet(tr.WalletInputs...)
		}

		tr.Inputs = tr.Inputs[:0]
		for _, inp := range set.Inputs() {
			if !walletInputs.Contains(inp.OutPoint()) {
				tr.Inputs = append(tr.Inputs, inp.OutPoint())
			}
		}
	}

	// StoreTx behaves as an overwrite, which is fine as the record is
	// small. A pre-publication intent remains distinguishable from an
	// accepted transaction across a crash.
	tr.Published = published
	err := s.cfg.Store.StoreTx(tr)
	if err != nil {
		return fmt.Errorf("store tx: %w", err)
	}

	return nil
}

// markInputsPublished confirms that the sweeping tx is durable, then marks
// the list of inputs as published.
func (s *UtxoSweeper) markInputsPublished(tr *TxRecord, set InputSet) error {
	if err := s.storeSweepTx(tr, set, true); err != nil {
		return err
	}
	s.markInputStatesPublished(tr, set)

	return nil
}

// markInputStatesPublished updates tracked input state after ownership is
// durable.
func (s *UtxoSweeper) markInputStatesPublished(tr *TxRecord, set InputSet) {
	if set == nil {
		return
	}

	// Reschedule sweep.
	for _, input := range set.Inputs() {
		op := input.OutPoint()
		pi, ok := s.inputs[op]
		if !ok {
			// It could be that this input is an additional wallet
			// input that was attached. In that case there also
			// isn't a pending input to update.
			log.Tracef("Skipped marking input as published: %v "+
				"not found in pending inputs", op)

			continue
		}

		// Valdiate that the input is in an expected state.
		if pi.state != PendingPublish {
			// We may get a Published if this is a replacement tx.
			log.Debugf("Expect input %v to have %v, instead it "+
				"has %v", op, PendingPublish, pi.state)

			continue
		}

		// Update the input's state.
		pi.state = Published

		// Update the input's latest fee rate.
		pi.lastFeeRate = chainfee.SatPerKWeight(tr.FeeRate)
		s.retryUpdatedInput(pi, true)
	}
}

// markInputsPublishFailed marks the list of inputs as failed to be published.
func (s *UtxoSweeper) markInputsPublishFailed(set InputSet,
	feeRate fn.Option[fn.Option[chainfee.SatPerKWeight]],
	allowImmediate bool) {

	// Reschedule sweep.
	for _, inp := range set.Inputs() {
		op := inp.OutPoint()

		pi, ok := s.inputs[op]
		if !ok {
			// It could be that this input is an additional wallet
			// input that was attached. In that case there also
			// isn't a pending input to update.
			log.Tracef("Skipped marking input as publish failed: "+
				"%v not found in pending inputs", op)

			continue
		}

		// Valdiate that the input is in an expected state.
		if pi.state != PendingPublish && pi.state != Published {
			log.Debugf("Expect input %v to have %v, instead it "+
				"has %v", op, PendingPublish, pi.state)

			continue
		}

		log.Warnf("Failed to publish input %v", op)

		// Update the input's state.
		pi.state = PublishFailed

		// An absent update preserves the rate. A present update may
		// clear it so that the next attempt uses the estimator.
		if feeRate.IsSome() && !pi.manualUpdatePending {
			rate := feeRate.UnsafeFromSome()
			log.Debugf("Input(%v): updating starting fee rate "+
				"[%v -> %v]", op,
				pi.params.StartingFeeRate, rate)
			pi.params.StartingFeeRate = rate
		}
		s.retryUpdatedInput(pi, allowImmediate)
	}
}

// monitorSpend registers a spend notification with the chain notifier. It
// returns a cancel function that can be used to cancel the registration.
func (s *UtxoSweeper) monitorSpend(outpoint wire.OutPoint,
	script []byte, heightHint uint32) (func(), error) {

	log.Tracef("Wait for spend of %v at heightHint=%v",
		outpoint, heightHint)

	spendEvent, err := s.cfg.Notifier.RegisterSpendNtfn(
		&outpoint, script, heightHint,
	)
	if err != nil {
		return nil, fmt.Errorf("register spend ntfn: %w", err)
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()

		select {
		case spend, ok := <-spendEvent.Spend:
			if !ok {
				log.Debugf("Spend ntfn for %v canceled",
					outpoint)
				return
			}

			log.Debugf("Delivering spend ntfn for %v", outpoint)

			select {
			case s.spendChan <- spend:
				log.Debugf("Delivered spend ntfn for %v",
					outpoint)

			case <-s.quit:
			}
		case <-s.quit:
		}
	}()

	return spendEvent.Cancel, nil
}

// PendingInputs returns the set of inputs that the UtxoSweeper is currently
// attempting to sweep.
func (s *UtxoSweeper) PendingInputs() (
	map[wire.OutPoint]*PendingInputResponse, error) {

	respChan := make(chan map[wire.OutPoint]*PendingInputResponse, 1)
	errChan := make(chan error, 1)
	select {
	case s.pendingSweepsReqs <- &pendingSweepsReq{
		respChan: respChan,
		errChan:  errChan,
	}:
	case <-s.quit:
		return nil, ErrSweeperShuttingDown
	}

	select {
	case pendingSweeps := <-respChan:
		return pendingSweeps, nil
	case err := <-errChan:
		return nil, err
	case <-s.quit:
		return nil, ErrSweeperShuttingDown
	}
}

// handlePendingSweepsReq handles a request to retrieve all pending inputs the
// UtxoSweeper is attempting to sweep.
func (s *UtxoSweeper) handlePendingSweepsReq(
	req *pendingSweepsReq) map[wire.OutPoint]*PendingInputResponse {

	resps := make(map[wire.OutPoint]*PendingInputResponse, len(s.inputs))
	for _, inp := range s.inputs {
		_, maturityHeight := inp.isMature(uint32(s.currentHeight))

		// Only the exported fields are set, as we expect the response
		// to only be consumed externally.
		op := inp.OutPoint()
		resps[op] = &PendingInputResponse{
			OutPoint:    op,
			WitnessType: inp.WitnessType(),
			Amount: btcutil.Amount(
				inp.SignDesc().Output.Value,
			),
			LastFeeRate:       inp.lastFeeRate,
			BroadcastAttempts: inp.publishAttempts,
			Params:            inp.params,
			DeadlineHeight:    uint32(inp.DeadlineHeight),
			MaturityHeight:    maturityHeight,
		}
	}

	select {
	case req.respChan <- resps:
	case <-s.quit:
		log.Debug("Skipped sending pending sweep response due to " +
			"UtxoSweeper shutting down")
	}

	return resps
}

// UpdateParams allows updating the sweep parameters of a pending input in the
// UtxoSweeper. This function can be used to provide an updated fee preference
// and force flag that will be used for a new sweep transaction of the input
// that will act as a replacement transaction (RBF) of the original sweeping
// transaction, if any. The input grouping policy (`ExclusiveGroup` and
// `NoInputBatch`) is left unchanged.
//
// A zero budget or an absent deadline or starting fee rate preserves the
// current value. Manual updates apply Immediate as supplied. Updates received
// in PendingPublish defer the retry and any immediate sweep until the in-flight
// publication finishes.
//
// A successful StrengthenOnly update returns a nil result channel, even if
// it strengthens the limits. Other successful updates return a buffered
// listener channel for the sweep result.
//
// NOTE: This currently doesn't do any fee rate validation to ensure that a bump
// is actually successful. The responsibility of doing so should be handled by
// the caller.
func (s *UtxoSweeper) UpdateParams(input wire.OutPoint,
	params Params) (chan Result, error) {

	responseChan := make(chan *updateResp, 1)
	select {
	case s.updateReqs <- &updateReq{
		input:        input,
		params:       params,
		responseChan: responseChan,
	}:
	case <-s.quit:
		return nil, ErrSweeperShuttingDown
	}

	select {
	case response := <-responseChan:
		return response.resultChan, response.err
	case <-s.quit:
		return nil, ErrSweeperShuttingDown
	}
}

// handleUpdateReq handles an update request by simply updating the sweep
// parameters of the pending input and reports whether to sweep immediately.
// Currently, no validation is done on the new fee preference to ensure it will
// properly create a replacement transaction.
//
// TODO(wilmer):
//   - Validate fee preference to ensure we'll create a valid replacement
//     transaction to allow the new fee rate to propagate throughout the
//     network.
//   - Ensure we don't combine this input with any other unconfirmed inputs that
//     did not exist in the original sweep transaction, resulting in an invalid
//     replacement transaction.
func (s *UtxoSweeper) handleUpdateReq(req *updateReq) (
	chan Result, bool, error) {

	// If the UtxoSweeper is already trying to sweep this input, then we can
	// simply just increase its fee rate. This will allow the input to be
	// batched with others which also have a similar fee rate, creating a
	// higher fee rate transaction that replaces the original input's
	// sweeping transaction.
	sweeperInput, ok := s.inputs[req.input]
	if !ok {
		return nil, false, lnwallet.ErrNotMine
	}

	if req.params.StrengthenOnly {
		budget := max(sweeperInput.params.Budget, req.params.Budget)
		currentDeadline := sweeperInput.DeadlineHeight
		deadline := min(
			currentDeadline,
			req.params.DeadlineHeight.UnwrapOr(currentDeadline),
		)
		if budget == sweeperInput.params.Budget &&
			deadline == sweeperInput.DeadlineHeight {

			return nil, false, nil
		}

		sweeperInput.params.Budget = budget
		if deadline < sweeperInput.DeadlineHeight {
			sweeperInput.params.DeadlineHeight = fn.Some(deadline)
			sweeperInput.DeadlineHeight = deadline
		}
		if req.params.Immediate {
			sweeperInput.params.Immediate = true
		}

		sweepNow := sweeperInput.scheduleUpdate(req.params.Immediate)

		return nil, sweepNow, nil
	}

	// Merge the supplied preferences with the current values in the
	// collector so concurrent updates cannot restore stale preferences.
	newParams := sweeperInput.params
	newParams.Immediate = req.params.Immediate
	if req.params.Budget != 0 {
		newParams.Budget = req.params.Budget
	}
	if req.params.DeadlineHeight.IsSome() {
		newParams.DeadlineHeight = req.params.DeadlineHeight
	}
	if req.params.StartingFeeRate.IsSome() {
		newParams.StartingFeeRate = req.params.StartingFeeRate
	}

	log.Debugf("Updating parameters for %v(state=%v) from (%v) to (%v)",
		req.input, sweeperInput.state, sweeperInput.params, newParams)

	sweeperInput.params = newParams
	sweeperInput.refreshImmediately = false
	sweeperInput.manualUpdatePending = sweeperInput.state == PendingPublish

	// If the new input specifies a deadline, update the deadline height.
	sweeperInput.DeadlineHeight = req.params.DeadlineHeight.UnwrapOr(
		sweeperInput.DeadlineHeight,
	)

	resultChan := make(chan Result, 1)
	sweeperInput.listeners = append(sweeperInput.listeners, resultChan)

	sweepNow := sweeperInput.scheduleUpdate(req.params.Immediate)

	return resultChan, sweepNow, nil
}

// scheduleUpdate makes the input eligible for a new sweep with its updated
// parameters. A pending publisher request already has a snapshot of the old
// parameters, so defer the new attempt until that request reports its result.
func (p *SweeperInput) scheduleUpdate(immediate bool) bool {
	if p.state == PendingPublish {
		p.refreshAfterPublish = true
		p.refreshImmediately = p.refreshImmediately || immediate
		return false
	}

	// An already published child may need a separate confirmed wallet
	// input for the replacement.
	p.state = Init

	return immediate
}

// ListSweeps returns a list of the sweeps recorded by the sweep store.
func (s *UtxoSweeper) ListSweeps() ([]chainhash.Hash, error) {
	return s.cfg.Store.ListSweeps()
}

// mempoolLookup takes an input's outpoint and queries the mempool to see
// whether it's already been spent in a transaction found in the mempool.
// Returns the transaction if found.
func (s *UtxoSweeper) mempoolLookup(op wire.OutPoint) fn.Option[wire.MsgTx] {
	// For neutrino backend, there's no mempool available, so we exit
	// early.
	if s.cfg.Mempool == nil {
		log.Debugf("Skipping mempool lookup for %v, no mempool ", op)

		return fn.None[wire.MsgTx]()
	}

	// Query this input in the mempool. If this outpoint is already spent
	// in mempool, we should get a spending event back immediately.
	return s.cfg.Mempool.LookupInputMempoolSpend(op)
}

// calculateDefaultDeadline calculates the default deadline height for a sweep
// request that has no deadline height specified.
func (s *UtxoSweeper) calculateDefaultDeadline(pi *SweeperInput) int32 {
	// Create a default deadline height, which will be used when there's no
	// DeadlineHeight specified for a given input.
	defaultDeadline := s.currentHeight + int32(s.cfg.NoDeadlineConfTarget)

	// If the input is immature and has a locktime, we'll use the locktime
	// height as the starting height.
	matured, locktime := pi.isMature(uint32(s.currentHeight))
	if !matured {
		defaultDeadline = int32(locktime + s.cfg.NoDeadlineConfTarget)
		log.Debugf("Input %v is immature, using locktime=%v instead "+
			"of current height=%d as starting height",
			pi.OutPoint(), locktime, s.currentHeight)
	}

	return defaultDeadline
}

// handleNewInput processes a new input by registering spend notification and
// scheduling sweeping for it.
func (s *UtxoSweeper) handleNewInput(input *sweepInputMessage) error {
	outpoint := input.input.OutPoint()
	pi, pending := s.inputs[outpoint]
	if pending {
		log.Infof("Already has pending input %v received, old params: "+
			"%v, new params %v", outpoint, pi.params, input.params)

		s.handleExistingInput(input, pi)

		return nil
	}

	// Diagnosis may have removed this anchor before its parent confirmed.
	// The resolver's explicit confirmation still excludes alternatives.
	if input.params.ParentConfirmed && input.params.ExclusiveGroup != nil {
		s.removeExclusiveGroup(*input.params.ExclusiveGroup, outpoint)
	}

	// This is a new input, and we want to query the mempool to see if this
	// input has already been spent. If so, we'll start the input with the
	// RBFInfo.
	rbfInfo := s.decideRBFInfo(input.input.OutPoint())

	// Create a new pendingInput and initialize the listeners slice with
	// the passed in result channel. If this input is offered for sweep
	// again, the result channel will be appended to this slice.
	pi = &SweeperInput{
		state:     Init,
		listeners: []chan Result{input.resultChan},
		Input:     input.input,
		params:    input.params,
		rbf:       rbfInfo,
	}

	// Set the starting fee rate if a previous sweeping tx is found.
	rbfInfo.WhenSome(func(info RBFInfo) {
		pi.params.StartingFeeRate = fn.Some(info.FeeRate)
	})

	// Set the acutal deadline height.
	pi.DeadlineHeight = input.params.DeadlineHeight.UnwrapOr(
		s.calculateDefaultDeadline(pi),
	)

	s.inputs[outpoint] = pi
	log.Tracef("input %v, state=%v, added to inputs", outpoint, pi.state)

	log.Infof("Registered sweep request at block %d: out_point=%v, "+
		"witness_type=%v, amount=%v, deadline=%d, state=%v, "+
		"params=(%v)", s.currentHeight, pi.OutPoint(), pi.WitnessType(),
		btcutil.Amount(pi.SignDesc().Output.Value), pi.DeadlineHeight,
		pi.state, pi.params)

	// Start watching for spend of this input, either by us or the remote
	// party.
	cancel, err := s.monitorSpend(
		outpoint, input.input.SignDesc().Output.PkScript,
		input.input.HeightHint(),
	)
	if err != nil {
		err := fmt.Errorf("wait for spend: %w", err)
		s.markInputFatal(pi, nil, err)

		return err
	}

	pi.ntfnRegCancel = cancel

	return nil
}

// decideRBFInfo queries the mempool to see whether the given input has already
// been spent. When spent, it will query the sweeper store to fetch the fee info
// of the spending transction, and construct an RBFInfo based on it. Suppose an
// error occurs, fn.None is returned.
func (s *UtxoSweeper) decideRBFInfo(
	op wire.OutPoint) fn.Option[RBFInfo] {

	// Check if we can find the spending tx of this input in mempool.
	txOption := s.mempoolLookup(op)

	// Extract the spending tx from the option.
	var tx *wire.MsgTx
	txOption.WhenSome(func(t wire.MsgTx) {
		tx = &t
	})

	// Exit early if it's not found.
	//
	// NOTE: this is not accurate for backends that don't support mempool
	// lookup:
	// - for neutrino we don't have a mempool.
	// - for btcd below v0.24.1 we don't have `gettxspendingprevout`.
	if tx == nil {
		return fn.None[RBFInfo]()
	}

	// Otherwise the input is already spent in the mempool, so eventually
	// we will return Published.
	//
	// We also need to update the RBF info for this input. If the sweeping
	// transaction is broadcast by us, we can find the fee info in the
	// sweeper store.
	txid := tx.TxHash()
	tr, err := s.cfg.Store.GetTx(txid)

	log.Debugf("Found spending tx %v in mempool for input %v", tx.TxHash(),
		op)

	// If the tx is not found in the store, it means it's not broadcast by
	// us, hence we can't find the fee info. This is fine as, later on when
	// this tx is confirmed, we will remove the input from our inputs.
	if errors.Is(err, ErrTxNotFound) {
		log.Warnf("Spending tx %v not found in sweeper store", txid)
		return fn.None[RBFInfo]()
	}

	// Exit if we get an db error.
	if err != nil {
		log.Errorf("Unable to get tx %v from sweeper store: %v",
			txid, err)

		return fn.None[RBFInfo]()
	}

	// Prepare the fee info and return it.
	rbf := fn.Some(RBFInfo{
		Txid:    txid,
		Fee:     btcutil.Amount(tr.Fee),
		FeeRate: chainfee.SatPerKWeight(tr.FeeRate),
	})

	return rbf
}

// handleExistingInput processes an input that is already known to the sweeper.
// It will overwrite the params of the old input with the new ones.
func (s *UtxoSweeper) handleExistingInput(input *sweepInputMessage,
	oldInput *SweeperInput) {

	// Before updating the input details, check if a previous exclusive
	// group was set. In case the same input is registered again, the
	// previous input and its sweep parameters are outdated hence need to be
	// replaced. This scenario currently only happens for anchor outputs.
	// When a channel is force closed, in the worst case 3 different sweeps
	// with the same exclusive group are registered with the sweeper to bump
	// the closing transaction (cpfp) when its time critical. Receiving an
	// input which was already registered with the sweeper means none of the
	// previous inputs were used as CPFP, so we need to make sure we update
	// the sweep parameters but also remove all inputs with the same
	// exclusive group because they are outdated too.
	var prevExclGroup *uint64
	if oldInput.params.ExclusiveGroup != nil {
		prevExclGroup = new(uint64)
		*prevExclGroup = *oldInput.params.ExclusiveGroup
	}

	// Update input details and sweep parameters. The re-offered input
	// details may contain a change to the unconfirmed parent tx info.
	oldInput.params = input.params
	oldInput.Input = input.input

	// Deferred updates belonged to the parameters we just replaced.
	oldInput.refreshAfterPublish = false
	oldInput.refreshImmediately = false
	oldInput.manualUpdatePending = false

	// If the new input specifies a deadline, update the deadline height.
	oldInput.DeadlineHeight = input.params.DeadlineHeight.UnwrapOr(
		oldInput.DeadlineHeight,
	)

	// Add additional result channel to signal spend of this input.
	oldInput.listeners = append(oldInput.listeners, input.resultChan)

	if prevExclGroup != nil {
		s.removeExclusiveGroup(*prevExclGroup, input.input.OutPoint())
	}
}

// handleInputSpent takes a spend event of our input and updates the sweeper's
// internal state to remove the input.
func (s *UtxoSweeper) handleInputSpent(spend *chainntnfs.SpendDetail) {
	// Query store to find out if we ever published this tx.
	spendHash := *spend.SpenderTxHash
	isOurTx := s.cfg.Store.IsOurTx(spendHash)

	// If this isn't our transaction, it means someone else swept outputs
	// that we were attempting to sweep. This can happen for anchor outputs
	// as well as justice transactions. In this case, we'll notify the
	// wallet to remove any spends that descent from this output.
	if !isOurTx {
		// Construct a map of the inputs this transaction spends.
		spendingTx := spend.SpendingTx
		inputsSpent := make(
			map[wire.OutPoint]struct{}, len(spendingTx.TxIn),
		)
		for _, txIn := range spendingTx.TxIn {
			inputsSpent[txIn.PreviousOutPoint] = struct{}{}
		}

		log.Debugf("Attempting to remove descendant txns invalidated "+
			"by (txid=%v): %v", spendingTx.TxHash(),
			lnutils.SpewLogClosure(spendingTx))

		err := s.removeConflictSweepDescendants(inputsSpent)
		if err != nil {
			log.Warnf("unable to remove descendant transactions "+
				"due to tx %v: ", spendHash)
		}

		log.Debugf("Detected third party spend related to in flight "+
			"inputs (is_ours=%v): %v", isOurTx,
			lnutils.SpewLogClosure(spend.SpendingTx))
	}

	// We now use the spending tx to update the state of the inputs.
	s.markInputsSwept(spend.SpendingTx, isOurTx)
}

// markInputsSwept marks all inputs swept by the spending transaction as swept.
// It will also notify all the subscribers of this input.
func (s *UtxoSweeper) markInputsSwept(tx *wire.MsgTx, isOurTx bool) {
	for _, txIn := range tx.TxIn {
		outpoint := txIn.PreviousOutPoint

		// Check if this input is known to us. It could probably be
		// unknown if we canceled the registration, deleted from inputs
		// map but the ntfn was in-flight already. Or this could be not
		// one of our inputs.
		input, ok := s.inputs[outpoint]
		if !ok {
			// It's very likely that a spending tx contains inputs
			// that we don't know.
			log.Tracef("Skipped marking input as swept: %v not "+
				"found in pending inputs", outpoint)

			continue
		}

		// This input may already been marked as swept by a previous
		// spend notification, which is likely to happen as one sweep
		// transaction usually sweeps multiple inputs.
		if input.terminated() {
			log.Debugf("Skipped marking input as swept: %v "+
				"state=%v", outpoint, input.state)

			continue
		}

		input.state = Swept

		// Return either a nil or a remote spend result.
		var err error
		if !isOurTx {
			log.Warnf("Input=%v was spent by remote or third "+
				"party in tx=%v", outpoint, tx.TxHash())
			err = ErrRemoteSpend
		}

		// Signal result channels.
		s.signalResult(input, Result{
			Tx:  tx,
			Err: err,
		})

		// Remove all other inputs in this exclusive group.
		if input.params.ExclusiveGroup != nil {
			s.removeExclusiveGroup(
				*input.params.ExclusiveGroup, outpoint,
			)
		}
	}
}

// markInputFatal marks the given input as fatal and won't be retried. It
// will also notify all the subscribers of this input.
func (s *UtxoSweeper) markInputFatal(pi *SweeperInput, tx *wire.MsgTx,
	err error) {

	log.Errorf("Failed to sweep input: %v, error: %v", pi, err)

	pi.state = Fatal

	s.signalResult(pi, Result{
		Tx:  tx,
		Err: err,
	})
}

// updateSweeperInputs updates the sweeper's internal state and returns a map
// of inputs to be swept. It will remove the inputs that are in final states,
// and returns a map of inputs that have either state Init or PublishFailed.
func (s *UtxoSweeper) updateSweeperInputs() InputsMap {
	// Create a map of inputs to be swept.
	inputs := make(InputsMap)

	// Iterate the pending inputs and update the sweeper's state.
	//
	// TODO(yy): sweeper is made to communicate via go channels, so no
	// locks are needed to access the map. However, it'd be safer if we
	// turn this inputs map into a SyncMap in case we wanna add concurrent
	// access to the map in the future.
	for op, input := range s.inputs {
		log.Tracef("Checking input: %s, state=%v", input, input.state)

		// If the input has reached a final state, that it's either
		// been swept, or failed, or excluded, we will remove it from
		// our sweeper.
		if input.terminated() {
			log.Debugf("Removing input(State=%v) %v from sweeper",
				input.state, op)

			delete(s.inputs, op)

			continue
		}

		// If this input has been included in a sweep tx that's not
		// published yet, we'd skip this input and wait for the sweep
		// tx to be published.
		if input.state == PendingPublish {
			continue
		}

		// If this input has already been published, we will need to
		// check the RBF condition before attempting another sweeping.
		if input.state == Published {
			continue
		}

		// If the input has a locktime that's not yet reached, we will
		// skip this input and wait for the locktime to be reached.
		mature, _ := input.isMature(uint32(s.currentHeight))
		if !mature {
			continue
		}

		// If this input is new or has been failed to be published,
		// we'd retry it. The assumption here is that when an error is
		// returned from `PublishTransaction`, it means the tx has
		// failed to meet the policy, hence it's not in the mempool.
		inputs[op] = input
	}

	return inputs
}

// roundWalletReservations tracks wallet inputs selected by earlier sets within
// a single sweep round. Mutually exclusive sets belonging to the same exclusive
// group (such as local and remote commitment anchors for the same channel)
// cannot co-confirm, so they may share wallet funders with each other while
// remaining isolated from non-exclusive sets and other exclusive groups.
type roundWalletReservations struct {
	nonExclusive fn.Set[wire.OutPoint]
	byGroup      map[uint64]fn.Set[wire.OutPoint]
}

// newRoundWalletReservations returns an empty per-round wallet reservation
// tracker.
func newRoundWalletReservations() *roundWalletReservations {
	return &roundWalletReservations{
		nonExclusive: fn.NewSet[wire.OutPoint](),
		byGroup:      make(map[uint64]fn.Set[wire.OutPoint]),
	}
}

// excluded returns base unioned with every wallet input reserved this round
// that cannot be shared with set.
func (r *roundWalletReservations) excluded(base fn.Set[wire.OutPoint],
	set InputSet) fn.Set[wire.OutPoint] {

	excluded := base.Union(r.nonExclusive)

	var ownGroup fn.Option[uint64]
	if budgetSet, ok := set.(*BudgetInputSet); ok {
		ownGroup = budgetSet.exclusiveGroup()
	}

	for group, outpoints := range r.byGroup {
		if ownGroup.IsSome() && ownGroup.UnwrapOr(0) == group {
			continue
		}
		excluded = excluded.Union(outpoints)
	}

	return excluded
}

// reserve records wallet outpoints selected for set so later incompatible sets
// in the same round will exclude them.
func (r *roundWalletReservations) reserve(set InputSet,
	outpoints []wire.OutPoint) {

	if len(outpoints) == 0 {
		return
	}

	if budgetSet, ok := set.(*BudgetInputSet); ok {
		ownGroup := budgetSet.exclusiveGroup()
		if ownGroup.IsSome() {
			group := ownGroup.UnwrapOr(0)
			if r.byGroup[group] == nil {
				r.byGroup[group] = fn.NewSet[wire.OutPoint]()
			}
			for _, op := range outpoints {
				r.byGroup[group].Add(op)
			}

			return
		}
	}

	for _, op := range outpoints {
		r.nonExclusive.Add(op)
	}
}

// sweepPendingInputs clusters inputs and attempts to publish their sweeps.
// walletConflicts excludes transient funders within an immediate retry chain;
// normal block retries supply nil so those funders can be considered again.
func (s *UtxoSweeper) sweepPendingInputs(inputs InputsMap,
	walletConflicts fn.Set[wire.OutPoint]) {

	log.Debugf("Sweeping %v inputs", len(inputs))

	// Cluster all of our inputs based on the specific Aggregator.
	sets := s.cfg.Aggregator.ClusterInputs(inputs)

	// Reserve wallet inputs selected by earlier sets for the rest of this
	// round. Publication is asynchronous, so the wallet may still report a
	// selected input as unspent while the next set is being funded.
	reservations := newRoundWalletReservations()

	// sweepWithLock is a helper closure that executes the sweep within a
	// coin select lock to prevent the coins being selected for other
	// transactions like funding of a channel.
	sweepWithLock := func(set InputSet) error {
		// Read the current relay fee rate. It is the threshold a wallet
		// UTXO's value must clear to pay for its own input weight, so
		// it must follow the backend's mempool policy rather than the
		// value seen at startup. This is read before taking the coin
		// select lock since the estimator may query the chain backend.
		relayFeeRate := s.cfg.FeeEstimator.RelayFeePerKW()

		return s.cfg.Wallet.WithCoinSelectLock(func() error {
			// Combine permanent quarantine with this retry chain's
			// temporary conflicts and this round's reservations
			// without changing any source set.
			baseExcluded := s.excludedWalletInputs.Union(
				walletConflicts,
			)
			err := set.AddWalletInputs(
				s.cfg.Wallet, relayFeeRate,
				reservations.excluded(baseExcluded, set),
			)
			if err != nil {
				return err
			}

			if walletSet, ok := set.(interface {
				WalletInputOutpoints() []wire.OutPoint
			}); ok {
				outpoints := walletSet.WalletInputOutpoints()
				reservations.reserve(set, outpoints)
			}

			// Create sweeping transaction for each set.
			err = s.sweep(set, walletConflicts)
			if err != nil {
				return err
			}

			return nil
		})
	}

	for _, set := range sets {
		if budgetSet, ok := set.(*BudgetInputSet); ok {
			budgetSet.maxFeeRate = s.cfg.MaxFeeRate.FeePerKWeight()
		}

		var err error
		if set.NeedWalletInput() {
			// Sweep the set of inputs that need the wallet inputs.
			err = sweepWithLock(set)
		} else {
			// Sweep the set of inputs that don't need the wallet
			// inputs.
			err = s.sweep(set, walletConflicts)
		}

		if err != nil {
			// A restart can leave every confirmed wallet funder
			// reserved by an accepted aggregate that also contains
			// a now-conflicted timeout. Recover only from complete
			// persisted provenance, and
			// only after the coin-selection lock has been released.
			if errors.Is(err, ErrNotEnoughInputs) {
				current := make(InputsMap)
				for _, inp := range set.Inputs() {
					outpoint := inp.OutPoint()
					if pending, ok := inputs[outpoint]; ok {
						current[outpoint] = pending
					}
				}

				if s.tryPublishedTimeoutRecovery(
					current, walletConflicts,
				) {

					continue
				}
			}

			log.Errorf("Failed to sweep %v: %v", set, err)
		}
	}
}

// bumpResp wraps the result of a bump attempt returned from the fee bumper and
// the inputs being used.
type bumpResp struct {
	// result is the result of the bump attempt returned from the fee
	// bumper.
	result *BumpResult

	// set is the input set that was used in the bump attempt.
	set InputSet

	// walletConflicts carries transient exclusions across asynchronous
	// retries of this set. Each continuation copies it before adding an
	// outpoint, so independent monitors never share mutable history.
	walletConflicts fn.Set[wire.OutPoint]

	// replacesTxid is the accepted aggregate replaced by this subset.
	replacesTxid chainhash.Hash

	// resumeRecord preserves original accepted provenance when this
	// response
	// restores a monitor instead of publishing a new transaction.
	resumeRecord *TxRecord
}

// monitorFeeBumpResult subscribes to the passed result chan to listen for
// future updates about the sweeping tx.
//
// NOTE: must run as a goroutine.
func (s *UtxoSweeper) monitorFeeBumpResult(set InputSet,
	resultChan <-chan *BumpResult,
	walletConflicts fn.Set[wire.OutPoint],
	replacesTxid chainhash.Hash, resume *acceptedSweep) {

	defer s.wg.Done()

	for {
		select {
		case r := <-resultChan:
			// Validate the result is valid.
			if err := r.Validate(); err != nil {
				log.Errorf("Received invalid result: %v", err)
				continue
			}

			// Accepted publication ends the immediate retry chain.
			// Other terminal results also release its temporary
			// exclusions.
			if r.Event != TxFailed {
				walletConflicts = nil
			}
			var resumeRecord *TxRecord
			if resume != nil {
				resumeRecord = resume.record
			}
			resp := &bumpResp{
				result:          r,
				set:             set,
				walletConflicts: walletConflicts,
				replacesTxid:    replacesTxid,
				resumeRecord:    resumeRecord,
			}

			// Send the result back to the main event loop.
			select {
			case s.bumpRespChan <- resp:
			case <-s.quit:
				log.Debug("Sweeper shutting down, skip " +
					"sending bump result")

				return
			}

			// Terminal results remove the publisher subscription.
			// Exit instead of waiting forever.
			//
			// TODO(yy): can instead remove the spend subscription
			// in sweeper and rely solely on this event to mark
			// inputs as Swept?
			switch r.Event {
			case TxConfirmed, TxFailed, TxFatal, TxUnknownSpend:
			default:
				continue
			}

			// Exit if the tx failed before it was created.
			if r.Tx == nil {
				log.Debugf("Received %v for nil tx, "+
					"exit monitor", r.Event)

				return
			}

			log.Debugf("Received %v for sweep tx %v, "+
				"exit fee bump monitor", r.Event, r.Tx.TxHash())

			// The publisher no longer monitors this transaction.
			s.cfg.Wallet.CancelRebroadcast(r.Tx.TxHash())

			return

		case <-s.quit:
			log.Debugf("Sweeper shutting down, exit fee " +
				"bump handler")

			return
		}
	}
}

// handleBumpEventTxFailed handles the case where the tx has been failed to
// publish.
func (s *UtxoSweeper) handleBumpEventTxFailed(resp *bumpResp) {
	r := resp.result
	tx, err := r.Tx, r.Err

	if tx != nil {
		log.Warnf("Fee bump attempt failed for tx=%v: %v", tx.TxHash(),
			err)
	}

	// A diagnosed bad input means the publisher isolated one input via
	// no-broadcast probes. Handle it separately so the bad input becomes
	// fatal while the rest of the set can be retried.
	if r.BadInput != nil {
		s.handleBumpEventBadInputs(resp)
		return
	}

	// NOTE: When marking the inputs as failed, we are using the input set
	// instead of the inputs found in the tx. This is fine for current
	// version of the sweeper because we always create a tx using ALL of
	// the inputs specified by the set.
	//
	// TODO(yy): should we also remove the failed tx from db?
	feeRate := fn.Some(fn.Some(r.FeeRate))
	switch {
	case errors.Is(r.Err, errSpendCheckFailed):
		feeRate = fn.None[fn.Option[chainfee.SatPerKWeight]]()
	case errors.Is(r.Err, errStartingFeeRateTooHigh):
		log.Warnf("Requested starting fee rate can't be paid from "+
			"the budget, using the fee estimator instead: %v",
			r.Err)

		feeRate = fn.Some(fn.None[chainfee.SatPerKWeight]())
	}
	s.markInputsPublishFailed(resp.set, feeRate, true)
}

// handleBumpEventBadInputs handles a failed tx after the fee bumper diagnosed a
// singleton bad input using no-broadcast mempool probes.
func (s *UtxoSweeper) handleBumpEventBadInputs(resp *bumpResp) {
	r := resp.result
	inputs := resp.set.Inputs()

	log.Warnf("Fee bump attempt failed for requestID=%v after "+
		"bad-input diagnosis: %v; inputs:\n%v", r.requestID, r.Err,
		inputTypeSummary(inputs))

	badInput := *r.BadInput
	// Keep each input's preference while discarding the failed aggregate
	// curve. The next set recalculates its own budget and fee trajectory.
	s.markInputsPublishFailed(
		resp.set, fn.None[fn.Option[chainfee.SatPerKWeight]](), false,
	)

	// An unconfirmed spend is reversible. Keep its subscription and state
	// retryable, but let valid siblings progress without sharing its batch.
	if errors.Is(r.Err, chain.ErrMempoolConflict) {
		// Reuse readiness checks, but retry only this batch's
		// survivors. Earlier isolated conflicts could otherwise
		// alternate batches forever and prevent a healthy sibling from
		// being published.
		pending := s.updateSweeperInputs()
		preferred := chainhash.Hash{}
		if r.Tx != nil {
			preferred = r.Tx.TxHash()
		}
		for _, recovery := range s.publishedTimeoutRecoveries(
			pending, preferred,
		) {
			walletConflicts := resp.walletConflicts.Copy()
			walletConflicts.Add(badInput)
			err := s.publishTimeoutRecovery(
				recovery, walletConflicts,
			)
			if err == nil {
				return
			}

			log.Warnf(
				"Unable to recover published timeout batch "+
					"for "+
					"input=%v: %v",
				badInput,
				err,
			)
		}

		retryInputs := make(InputsMap, len(inputs))
		for _, inp := range inputs {
			op := inp.OutPoint()
			if op == badInput {
				continue
			}
			if pi, ok := pending[op]; ok {
				retryInputs[op] = pi
			}
		}

		// Keep earlier conflicted funders excluded when the next
		// asynchronous result arrives. Copy before extending history
		// so a split retry cannot mutate another monitor's snapshot.
		if len(retryInputs) != 0 {
			walletConflicts := resp.walletConflicts.Copy()
			walletConflicts.Add(badInput)
			s.sweepPendingInputs(retryInputs, walletConflicts)
		}

		return
	}

	// Wallet inputs are added only to the transient input set. Quarantine a
	// diagnosed wallet UTXO so coin selection cannot recreate the same
	// rejected batch every block.
	pi, ok := s.inputs[badInput]
	if !ok {
		s.excludedWalletInputs.Add(badInput)
		log.Warnf("Quarantined diagnosed wallet input %v", badInput)

		return
	}

	if pi.terminated() {
		log.Errorf("Skipped marking bad input=%v as fatal due to "+
			"unexpected state=%v", badInput, pi.state)

		return
	}

	s.markInputFatal(pi, nil, r.Err)
}

// handleBumpEventTxReplaced handles the case where the sweeping tx has been
// replaced by a new one.
func (s *UtxoSweeper) handleBumpEventTxReplaced(resp *bumpResp) error {
	r := resp.result
	oldTx := r.ReplacedTx
	newTx := r.Tx

	// Prepare a new record to replace the old one.
	tr := &TxRecord{
		Txid:            newTx.TxHash(),
		FeeRate:         uint64(r.FeeRate),
		Fee:             uint64(r.Fee),
		Replaces:        oldTx.TxHash(),
		DeliveryAddress: append([]byte(nil), r.deliveryAddress...),
		AuxSweeper:      r.auxSweeper,
	}

	// Get the old record for logging purpose.
	oldTxid := oldTx.TxHash()
	record, err := s.cfg.Store.GetTx(oldTxid)
	if err != nil {
		log.Errorf("Fetch tx record for %v: %v", oldTxid, err)
		return err
	}

	// Cancel the rebroadcasting of the replaced tx.
	s.cfg.Wallet.CancelRebroadcast(oldTxid)

	log.Infof("RBFed tx=%v(fee=%v sats, feerate=%v sats/kw) with new "+
		"tx=%v(fee=%v sats, feerate=%v sats/kw)", record.Txid,
		record.Fee, record.FeeRate, tr.Txid, tr.Fee, tr.FeeRate)

	// Retain the old sweeping record so a late confirmation is still
	// recognized as ours and the replacement lineage remains available
	// after restart.
	//
	// TODO(yy): we may also need to update the inputs in this tx to a new
	// state. Suppose a replacing tx only spends a subset of the inputs
	// here, we'd end up with the rest being marked as `Published` and
	// won't be aggregated in the next sweep. Atm it's fine as we always
	// RBF the same input set.
	// Mark the inputs as published using the replacing tx.
	return s.markInputsPublished(tr, resp.set)
}

// handleBumpEventTxPublished handles the case where the sweeping tx has been
// successfully published.
func (s *UtxoSweeper) handleBumpEventTxPublished(resp *bumpResp) error {
	r := resp.result
	tx := r.Tx
	tr := &TxRecord{
		Txid:            tx.TxHash(),
		FeeRate:         uint64(r.FeeRate),
		Fee:             uint64(r.Fee),
		Replaces:        resp.replacesTxid,
		DeliveryAddress: append([]byte(nil), r.deliveryAddress...),
		AuxSweeper:      r.auxSweeper,
	}

	if resp.resumeRecord != nil {
		tr.Replaces = resp.resumeRecord.Replaces
		tr.Inputs = append(
			[]wire.OutPoint(nil), resp.resumeRecord.Inputs...,
		)
		tr.WalletInputs = append(
			[]wire.OutPoint(nil), resp.resumeRecord.WalletInputs...,
		)
		tr.DeliveryAddress = append(
			[]byte(nil), resp.resumeRecord.DeliveryAddress...,
		)
		tr.AuxSweeper = resp.resumeRecord.AuxSweeper
		tr.Published = true
		if err := s.cfg.Store.StoreTx(tr); err != nil {
			return fmt.Errorf("store resumed tx: %w", err)
		}
		s.markInputStatesPublished(tr, resp.set)
	} else {
		// Inputs have been successfully published so we update their
		// states.
		if err := s.markInputsPublished(tr, resp.set); err != nil {
			return err
		}
	}

	log.Debugf("Published sweep tx %v, num_inputs=%v, height=%v",
		tx.TxHash(), len(tx.TxIn), s.currentHeight)

	// If there's no error, remove the output script. Otherwise keep it so
	// that it can be reused for the next transaction and causes no address
	// inflation.
	if resp.resumeRecord == nil {
		s.currentOutputScript = fn.None[lnwallet.AddrWithKey]()
	}

	return nil
}

type walletOutputFetcher interface {
	FetchOutpointInfo(*wire.OutPoint) (*lnwallet.Utxo, error)
}

type walletTransactionLister interface {
	ListTransactionDetails(startHeight, endHeight int32,
		accountFilter string, indexOffset uint32,
		maxTransactions uint32) ([]*lnwallet.TransactionDetail, uint64,
		uint64, error)
}

type walletLockLister interface {
	LockedOutpoints() []*wire.OutPoint
}

type walletLeaseLister interface {
	ListLeasedOutputs() ([]*base.ListLeasedOutputResult, error)
}

type timeoutRecovery struct {
	tip           *TxRecord
	allowed       fn.Set[chainhash.Hash]
	walletLineage map[chainhash.Hash]*TxRecord
	current       InputsMap
	atCeiling     bool
}

// uniqueOutpoints reports whether an outpoint slice has no duplicate members.
func uniqueOutpoints(outpoints []wire.OutPoint) bool {
	return uint(len(outpoints)) == fn.NewSet(outpoints...).Size()
}

// outpointSubset reports whether child and parent are unique and every child
// member appears in parent.
func outpointSubset(child, parent []wire.OutPoint) bool {
	childSet := fn.NewSet(child...)
	parentSet := fn.NewSet(parent...)

	return uint(len(child)) == childSet.Size() &&
		uint(
			len(parent),
		) == parentSet.Size() && childSet.Subset(parentSet)
}

// recordMatchesTx reports whether a transaction spends exactly the tracked
// and wallet inputs recorded for it.
func recordMatchesTx(record *TxRecord, tx *wire.MsgTx) bool {
	if record == nil || tx == nil {
		return false
	}

	expected := fn.NewSet(record.Inputs...)
	for _, funder := range record.WalletInputs {
		expected.Add(funder)
	}
	if uint(
		len(record.Inputs)+len(record.WalletInputs),
	) != expected.Size() ||
		len(tx.TxIn) != int(expected.Size()) {

		return false
	}

	actual := fn.NewSet[wire.OutPoint]()
	for _, txIn := range tx.TxIn {
		actual.Add(txIn.PreviousOutPoint)
	}

	return uint(len(tx.TxIn)) == actual.Size() && actual.Equal(expected)
}

// walletFunderSpenders validates every unmined wallet transaction that spends
// a preserved funder and returns the spenders grouped by funder. Historical
// lineage members may be absent, but every live wallet spender must match an
// exact persisted lineage record.
func walletFunderSpenders(
	details []*lnwallet.TransactionDetail,
	recovery *timeoutRecovery,
) (map[wire.OutPoint]fn.Set[chainhash.Hash], error) {

	spenders := make(map[wire.OutPoint]fn.Set[chainhash.Hash])
	for _, funder := range recovery.tip.WalletInputs {
		spenders[funder] = fn.NewSet[chainhash.Hash]()
	}
	for _, detail := range details {
		var tx wire.MsgTx
		err := tx.Deserialize(bytes.NewReader(detail.RawTx))
		if err != nil {
			return nil, err
		}
		txid := tx.TxHash()
		if txid != detail.Hash {
			return nil, fmt.Errorf(
				"wallet transaction hash mismatch: "+
					"record=%v, transaction=%v",
				detail.Hash, txid,
			)
		}
		for _, txIn := range tx.TxIn {
			set, relevant := spenders[txIn.PreviousOutPoint]
			if !relevant {
				continue
			}
			record, known := recovery.walletLineage[txid]
			if !known || !recordMatchesTx(record, &tx) {
				return nil, fmt.Errorf("wallet funder %v has "+
					"unauthorized spender %v",
					txIn.PreviousOutPoint, txid)
			}
			set.Add(txid)
		}
	}

	return spenders, nil
}

// inputSetMatchesRecord reports whether a rebuilt set preserves every tracked
// and wallet input in an accepted transaction record.
func inputSetMatchesRecord(set *BudgetInputSet, record *TxRecord) bool {
	if set == nil || record == nil {
		return false
	}

	walletInputs := set.WalletInputOutpoints()
	walletSet := fn.NewSet(walletInputs...)
	trackedSet := fn.NewSet[wire.OutPoint]()
	trackedCount := 0
	for _, inp := range set.Inputs() {
		if !walletSet.Contains(inp.OutPoint()) {
			trackedSet.Add(inp.OutPoint())
			trackedCount++
		}
	}

	return len(walletInputs) == len(record.WalletInputs) &&
		uint(len(walletInputs)) == walletSet.Size() &&
		walletSet.Equal(fn.NewSet(record.WalletInputs...)) &&
		trackedCount == len(record.Inputs) &&
		uint(trackedCount) == trackedSet.Size() &&
		trackedSet.Equal(fn.NewSet(record.Inputs...))
}

// loadRecoveryRecords reads the published and pending sweep records.
// An incomplete snapshot cannot be used for recovery.
func (s *UtxoSweeper) loadRecoveryRecords() map[chainhash.Hash]*TxRecord {
	hashes, err := s.cfg.Store.ListSweeps()
	if err != nil {
		return nil
	}
	records := make(map[chainhash.Hash]*TxRecord, len(hashes))
	for _, hash := range hashes {
		record, err := s.cfg.Store.GetTx(hash)
		if err != nil {
			return nil
		}
		if record == nil || record.Txid != hash {
			return nil
		}
		records[hash] = record
	}

	return records
}

// classifyTimeoutRecoveryRecords identifies accepted transactions and their
// predecessors.
func classifyTimeoutRecoveryRecords(watcher chainntnfs.MempoolWatcherWithError,
	current InputsMap, records map[chainhash.Hash]*TxRecord,
) (fn.Set[chainhash.Hash], fn.Set[chainhash.Hash]) {

	// Limit unresolved intents to records that still own a current tracked
	// input. Historical rows cannot influence this recovery.
	unresolved := make(map[chainhash.Hash]*TxRecord)
	for hash, record := range records {
		if record.Published || len(record.WalletInputs) == 0 {
			continue
		}
		for _, outpoint := range record.Inputs {
			pending, ok := current[outpoint]
			if ok && !pending.terminated() {
				unresolved[hash] = record
				break
			}
		}
	}

	// A completed result marks an accepted record directly. For an
	// interrupted intent, strict backend evidence must show its exact
	// transaction spending every funder. Wallet history alone is
	// insufficient because btcwallet stores before backend publication.
	// Each lookup is isolated so one ambiguous lineage cannot suppress
	// another.
	accepted := fn.NewSet[chainhash.Hash]()
	for hash, record := range records {
		if record.Published {
			accepted.Add(hash)
			continue
		}
		if _, relevant := unresolved[hash]; !relevant {
			continue
		}

		funderSpends, err := watcher.LookupMempoolSpendsErr(
			record.WalletInputs,
		)
		if err != nil {
			continue
		}
		allSpent := true
		for _, funder := range record.WalletInputs {
			spender, spent := funderSpends[funder]
			if !spent || spender.TxHash() != hash {
				allSpent = false
				break
			}
		}
		if allSpent {
			accepted.Add(hash)
		}
	}
	referenced := fn.NewSet[chainhash.Hash]()
	for hash := range accepted {
		replaced := records[hash].Replaces
		if replaced != (chainhash.Hash{}) {
			referenced.Add(replaced)
		}
	}

	return accepted, referenced
}

// timeoutRecoveryConflicts separates incompatible spends from inputs whose
// current mempool state could not be confirmed.
func timeoutRecoveryConflicts(watcher chainntnfs.MempoolWatcherWithError,
	current InputsMap,
) (fn.Set[wire.OutPoint], fn.Set[wire.OutPoint]) {

	preliminary := fn.NewSet[wire.OutPoint]()
	uncertain := fn.NewSet[wire.OutPoint]()
	for outpoint, pending := range current {
		if pending.terminated() ||
			!isMempoolConflictCandidate(pending.Input) {

			continue
		}
		spends, err := watcher.LookupMempoolSpendsErr(
			[]wire.OutPoint{outpoint},
		)
		if err != nil {
			uncertain.Add(outpoint)
			continue
		}
		spender, spent := spends[outpoint]
		pending, ok := current[outpoint]
		if spent && ok &&
			incompatibleTimeoutSpend(pending.Input, &spender) {

			preliminary.Add(outpoint)
		}
	}

	return preliminary, uncertain
}

// publishedTimeoutRecoveries reconstructs provenance-bearing accepted HTLC
// tips. A live handoff supplies preferred to restrict recovery to its exact
// failed transaction. Restart recovery may return multiple disjoint lineages.
// Legacy, overlapping, cyclic, or incomplete lineages fail closed.
func (s *UtxoSweeper) publishedTimeoutRecoveries(current InputsMap,
	preferred chainhash.Hash) []*timeoutRecovery {

	watcher, ok := s.cfg.Mempool.(chainntnfs.MempoolWatcherWithError)
	if !ok {
		return nil
	}

	records := s.loadRecoveryRecords()
	if records == nil {
		return nil
	}

	preliminary, uncertain := timeoutRecoveryConflicts(
		watcher, current,
	)

	accepted, referenced := classifyTimeoutRecoveryRecords(
		watcher, current, records,
	)

	type candidate struct {
		tip     *TxRecord
		allowed fn.Set[chainhash.Hash]
		claimed fn.Set[wire.OutPoint]
	}
	var candidates []candidate
	for _, tip := range records {
		if !accepted.Contains(tip.Txid) ||
			referenced.Contains(tip.Txid) ||
			len(tip.WalletInputs) == 0 || tip.FeeRate == 0 ||
			tip.Fee == 0 ||
			len(tip.DeliveryAddress) == 0 ||
			tip.AuxSweeper ||
			preferred != (chainhash.Hash{}) &&
				tip.Txid != preferred {

			continue
		}
		var (
			hasConflict, hasSurvivor  bool
			hasCurrent, hasControlled bool
			hasUncertain              bool
		)
		allCurrent := true
		for _, outpoint := range tip.Inputs {
			pending, ready := current[outpoint]
			if !ready || pending.terminated() {
				allCurrent = false
				continue
			}
			hasCurrent = true
			if isMempoolConflictCandidate(pending.Input) {
				hasControlled = true
			}
			if uncertain.Contains(outpoint) {
				hasUncertain = true
			}
			if preliminary.Contains(outpoint) {
				hasConflict = true
			} else {
				hasSurvivor = true
			}
		}
		if hasUncertain || hasConflict && !hasSurvivor ||
			!hasConflict && (!hasCurrent || !allCurrent) {

			continue
		}

		allowed := fn.NewSet[chainhash.Hash]()
		child := tip
		valid := true
		shrunkLineage := false
		for {
			if !accepted.Contains(child.Txid) ||
				allowed.Contains(child.Txid) ||
				!uniqueOutpoints(child.Inputs) ||
				!uniqueOutpoints(child.WalletInputs) {

				valid = false
				break
			}
			tracked := fn.NewSet(child.Inputs...)
			for _, funder := range child.WalletInputs {
				if tracked.Contains(funder) {
					valid = false
					break
				}
			}
			if !valid {
				break
			}
			allowed.Add(child.Txid)
			if child.Replaces == (chainhash.Hash{}) {
				break
			}

			parent, ok := records[child.Replaces]
			if !ok ||
				!outpointSubset(child.Inputs, parent.Inputs) ||
				!outpointSubset(
					child.WalletInputs, parent.WalletInputs,
				) {

				valid = false
				break
			}
			if len(child.Inputs) < len(parent.Inputs) {
				shrunkLineage = true
			}
			child = parent
		}
		if valid && (hasControlled || shrunkLineage) {
			claimed := fn.NewSet(tip.Inputs...)
			for _, funder := range tip.WalletInputs {
				claimed.Add(funder)
			}
			candidates = append(candidates, candidate{
				tip: tip, allowed: allowed, claimed: claimed,
			})
		}
	}

	recoveries := make([]*timeoutRecovery, 0, len(candidates))
	for i, candidate := range candidates {
		ambiguous := false
		for j, other := range candidates {
			if i != j &&
				!candidate.claimed.Intersect(other.claimed).
					IsEmpty() {

				ambiguous = true
				break
			}
		}
		if ambiguous {
			continue
		}

		walletLineage := make(map[chainhash.Hash]*TxRecord)
		for hash := range candidate.allowed {
			walletLineage[hash] = records[hash]
		}
		for hash, record := range records {
			if record.Published ||
				record.Replaces != candidate.tip.Txid ||
				!uniqueOutpoints(record.Inputs) ||
				!uniqueOutpoints(record.WalletInputs) ||
				!outpointSubset(
					record.Inputs, candidate.tip.Inputs,
				) ||
				!outpointSubset(
					record.WalletInputs,
					candidate.tip.WalletInputs,
				) {

				continue
			}
			walletLineage[hash] = record
		}

		recoveries = append(recoveries, &timeoutRecovery{
			tip:           candidate.tip,
			allowed:       candidate.allowed,
			walletLineage: walletLineage,
			current:       current,
			atCeiling:     preferred != (chainhash.Hash{}),
		})
	}

	return recoveries
}

// timeoutRecoverySurvivors identifies the pending inputs still controlled by
// the sweeper after checking all relevant outpoints against the mempool.
func timeoutRecoverySurvivors(watcher chainntnfs.MempoolWatcherWithError,
	recovery *timeoutRecovery) (map[wire.OutPoint]wire.MsgTx,
	fn.Set[wire.OutPoint], InputsMap, error) {

	targets := append(
		[]wire.OutPoint(nil), recovery.tip.WalletInputs...,
	)
	for _, outpoint := range recovery.tip.Inputs {
		if pending, ok := recovery.current[outpoint]; ok &&
			!pending.terminated() &&
			isMempoolConflictCandidate(pending.Input) {

			targets = append(targets, outpoint)
		}
	}
	spends, err := watcher.LookupMempoolSpendsErr(targets)
	if err != nil {
		return nil, nil, nil, err
	}

	disputed := fn.NewSet[wire.OutPoint]()
	for _, outpoint := range recovery.tip.Inputs {
		pending, ok := recovery.current[outpoint]
		if !ok || pending.terminated() ||
			!isMempoolConflictCandidate(pending.Input) {

			continue
		}
		spender, ok := spends[outpoint]
		if ok && !recovery.allowed.Contains(spender.TxHash()) &&
			incompatibleTimeoutSpend(pending.Input, &spender) {

			disputed.Add(outpoint)
		}
	}
	survivors := make(InputsMap)
	for _, outpoint := range recovery.tip.Inputs {
		if disputed.Contains(outpoint) {
			continue
		}
		if pending, ok := recovery.current[outpoint]; ok &&
			!pending.terminated() {

			survivors[outpoint] = pending
		}
	}

	return spends, disputed, survivors, nil
}

// publishTimeoutRecovery revalidates every authority boundary under the coin
// selection lock and publishes the survivor set immediately.
func (s *UtxoSweeper) publishTimeoutRecovery(recovery *timeoutRecovery,
	walletConflicts fn.Set[wire.OutPoint]) error {

	watcher, ok := s.cfg.Mempool.(chainntnfs.MempoolWatcherWithError)
	if !ok {
		return fmt.Errorf("strict mempool lookup unavailable")
	}
	fetcher, ok := s.cfg.Wallet.(walletOutputFetcher)
	if !ok {
		return fmt.Errorf("wallet output lookup unavailable")
	}
	lister, ok := s.cfg.Wallet.(walletTransactionLister)
	if !ok {
		return fmt.Errorf("wallet transaction lookup unavailable")
	}
	lockLister, ok := s.cfg.Wallet.(walletLockLister)
	if !ok {
		return fmt.Errorf("wallet lock lookup unavailable")
	}
	leaseLister, ok := s.cfg.Wallet.(walletLeaseLister)
	if !ok {
		return fmt.Errorf("wallet lease lookup unavailable")
	}

	relayFeeRate := s.cfg.FeeEstimator.RelayFeePerKW()

	return s.cfg.Wallet.WithCoinSelectLock(func() error {
		spends, disputed, survivors, err := timeoutRecoverySurvivors(
			watcher, recovery,
		)
		if err != nil {
			return err
		}

		sets := s.cfg.Aggregator.ClusterInputs(survivors)
		if len(sets) != 1 {
			return fmt.Errorf("expected one survivor set, got %d",
				len(sets))
		}
		set, ok := sets[0].(*BudgetInputSet)
		if !ok {
			return fmt.Errorf(
				"unexpected survivor set type %T", sets[0],
			)
		}
		set.maxFeeRate = s.cfg.MaxFeeRate.FeePerKWeight()

		locked := fn.NewSet[wire.OutPoint]()
		for _, outpoint := range lockLister.LockedOutpoints() {
			if outpoint != nil {
				locked.Add(*outpoint)
			}
		}
		leases, err := leaseLister.ListLeasedOutputs()
		if err != nil {
			return err
		}
		for _, lease := range leases {
			if lease != nil && lease.LockedOutput != nil {
				locked.Add(lease.Outpoint)
			}
		}

		details, _, _, err := lister.ListTransactionDetails(
			-1, -1, "", 0, 0,
		)
		if err != nil {
			return err
		}
		walletSpenders, err := walletFunderSpenders(details, recovery)
		if err != nil {
			return err
		}

		preserved := make(
			[]input.Input, 0, len(recovery.tip.WalletInputs),
		)
		for _, funder := range recovery.tip.WalletInputs {
			spender, spent := spends[funder]
			if locked.Contains(funder) ||
				!walletSpenders[funder].Contains(
					recovery.tip.Txid,
				) {

				return fmt.Errorf(
					"wallet funder %v is unavailable",
					funder,
				)
			}
			if disputed.IsEmpty() {
				if !spent ||
					spender.TxHash() != recovery.tip.Txid {

					return fmt.Errorf(
						"wallet funder %v is not "+
							"spent "+
							"by accepted sweep",
						funder,
					)
				}
			} else if spent {
				return fmt.Errorf("wallet funder %v remained "+
					"spent "+
					"after aggregate eviction", funder)
			}
			utxo, err := fetcher.FetchOutpointInfo(&funder)
			if err != nil {
				return fmt.Errorf(
					"fetch wallet funder %v: %w", funder,
					err,
				)
			}
			if utxo == nil || utxo.Confirmations <= 0 {
				return fmt.Errorf(
					"wallet funder %v is not confirmed",
					funder,
				)
			}
			walletInput, err := createWalletTxInput(utxo)
			if err != nil {
				return err
			}
			preserved = append(preserved, walletInput)
		}

		tipTx, err := s.cfg.Wallet.FetchTx(recovery.tip.Txid)
		if err != nil {
			return fmt.Errorf("fetch accepted sweep %v: %w",
				recovery.tip.Txid, err)
		}
		if tipTx == nil {
			return fmt.Errorf("accepted sweep %v not found",
				recovery.tip.Txid)
		}
		if !recordMatchesTx(recovery.tip, tipTx) {
			return fmt.Errorf(
				"accepted sweep inputs do not match record",
			)
		}

		excluded := s.excludedWalletInputs.Union(walletConflicts)
		_, err = set.addPreservedWalletInputs(
			preserved, relayFeeRate, excluded, disputed.IsEmpty(),
		)
		if err != nil {
			return err
		}
		if disputed.IsEmpty() {
			if !inputSetMatchesRecord(set, recovery.tip) {
				return fmt.Errorf(
					"accepted sweep input set changed",
				)
			}
		} else if set.NeedWalletInput() {
			preservedOutpoints := fn.NewSet(
				recovery.tip.WalletInputs...,
			)
			if err := set.AddWalletInputs(
				s.cfg.Wallet, relayFeeRate,
				excluded.Union(preservedOutpoints),
			); err != nil {
				return err
			}
		}

		for outpoint := range disputed {
			if pending, ok := s.inputs[outpoint]; ok &&
				!pending.terminated() {

				pending.state = PublishFailed
			}
		}

		if disputed.IsEmpty() {
			return s.sweepRequest(
				set, walletConflicts, recovery.tip.Replaces,
				true,
				&acceptedSweep{
					tx:        tipTx,
					record:    recovery.tip,
					atCeiling: recovery.atCeiling,
				},
			)
		}

		return s.sweepRequest(
			set, walletConflicts, recovery.tip.Txid, true, nil,
		)
	})
}

// tryPublishedTimeoutRecovery starts one immediate provenance-verified retry.
func (s *UtxoSweeper) tryPublishedTimeoutRecovery(current InputsMap,
	walletConflicts fn.Set[wire.OutPoint]) bool {

	handled := false
	for _, recovery := range s.publishedTimeoutRecoveries(
		current, chainhash.Hash{},
	) {
		if err := s.publishTimeoutRecovery(
			recovery, walletConflicts,
		); err != nil {
			log.Warnf(
				"Unable to recover published timeout batch: %v",
				err,
			)

			continue
		}

		handled = true
	}

	return handled
}

// handleBumpEventTxFatal handles the case where there's an unexpected error
// when creating or publishing the sweeping tx. In this case, the tx will be
// removed from the sweeper store and the inputs will be marked as `Failed`,
// which means they will not be retried.
func (s *UtxoSweeper) handleBumpEventTxFatal(resp *bumpResp) error {
	r := resp.result

	// Remove the tx from the sweeper store if there is one. Since this is
	// a broadcast error, it's likely there isn't a tx here.
	if r.Tx != nil {
		txid := r.Tx.TxHash()
		log.Infof("Tx=%v failed with unexpected error: %v", txid, r.Err)

		// Remove the tx from the sweeper db if it exists.
		if err := s.cfg.Store.DeleteTx(txid); err != nil {
			return fmt.Errorf("delete tx record for %v: %w", txid,
				err)
		}
	}

	// Mark the inputs as fatal.
	s.markInputsFatal(resp.set, r.Err)

	return nil
}

// markInputsFatal  marks all inputs in the input set as failed. It will also
// notify all the subscribers of these inputs.
func (s *UtxoSweeper) markInputsFatal(set InputSet, err error) {
	for _, inp := range set.Inputs() {
		outpoint := inp.OutPoint()

		input, ok := s.inputs[outpoint]
		if !ok {
			// It's very likely that a spending tx contains inputs
			// that we don't know.
			log.Tracef("Skipped marking input as failed: %v not "+
				"found in pending inputs", outpoint)

			continue
		}

		// If the input is already in a terminal state, we don't want
		// to rewrite it, which also indicates an error as we only get
		// an error event during the initial broadcast.
		if input.terminated() {
			log.Errorf("Skipped marking input=%v as failed due to "+
				"unexpected state=%v", outpoint, input.state)

			continue
		}

		s.markInputFatal(input, nil, err)
	}
}

// handleBumpEvent handles the result sent from the bumper based on its event
// type.
//
// NOTE: TxConfirmed event is not handled, since we already subscribe to the
// input's spending event, we don't need to do anything here.
func (s *UtxoSweeper) handleBumpEvent(r *bumpResp) error {
	log.Debugf("Received bump result %v", r.result)

	switch r.result.Event {
	// The tx has been published, we update the inputs' state and create a
	// record to be stored in the sweeper db.
	case TxPublished:
		return s.handleBumpEventTxPublished(r)

	// The tx has failed, we update the inputs' state.
	case TxFailed:
		s.handleBumpEventTxFailed(r)
		return nil

	// The tx has been replaced, we will remove the old tx and replace it
	// with the new one.
	case TxReplaced:
		return s.handleBumpEventTxReplaced(r)

	// There are inputs being spent in a tx which the fee bumper doesn't
	// understand. We will remove the tx from the sweeper db and mark the
	// inputs as swept.
	case TxUnknownSpend:
		s.handleBumpEventTxUnknownSpend(r)

	// There's a fatal error in creating the tx, we will remove the tx from
	// the sweeper db and mark the inputs as failed.
	case TxFatal:
		return s.handleBumpEventTxFatal(r)

	}

	return nil
}

// retryUpdatedInput makes a published input eligible for one more
// attempt if its parameters changed while publication was pending. Failed
// inputs are already eligible. Failure handlers with their own retry set
// can suppress immediate scheduling here.
func (s *UtxoSweeper) retryUpdatedInput(pi *SweeperInput,
	allowImmediate bool) {

	if !pi.refreshAfterPublish {
		return
	}

	immediate := allowImmediate && pi.refreshImmediately
	pi.refreshAfterPublish = false
	pi.refreshImmediately = false
	pi.manualUpdatePending = false
	if pi.state == Published {
		pi.state = Init
	}

	if immediate {
		mature, _ := pi.isMature(uint32(s.currentHeight))
		if mature {
			s.sweepPendingInputs(InputsMap{pi.OutPoint(): pi}, nil)
		}
	}
}

// IsSweeperOutpoint determines whether the outpoint was created by the sweeper.
//
// NOTE: It is enough to check the txid because the sweeper will create
// outpoints which solely belong to the internal LND wallet.
func (s *UtxoSweeper) IsSweeperOutpoint(op wire.OutPoint) bool {
	return s.cfg.Store.IsOurTx(op.Hash)
}

// markInputSwept marks the given input as swept by the tx. It will also notify
// all the subscribers of this input.
func (s *UtxoSweeper) markInputSwept(inp *SweeperInput, tx *wire.MsgTx) {
	log.Debugf("Marking input as swept: %v from state=%v", inp.OutPoint(),
		inp.state)

	inp.state = Swept

	// Signal result channels.
	s.signalResult(inp, Result{
		Tx: tx,
	})

	// Remove all other inputs in this exclusive group.
	if inp.params.ExclusiveGroup != nil {
		s.removeExclusiveGroup(
			*inp.params.ExclusiveGroup, inp.OutPoint(),
		)
	}
}

// handleUnknownSpendTx takes an input and its spending tx. If the spending tx
// cannot be found in the sweeper store, the input will be marked as fatal,
// otherwise it will be marked as swept.
func (s *UtxoSweeper) handleUnknownSpendTx(inp *SweeperInput, tx *wire.MsgTx) {
	op := inp.OutPoint()
	txid := tx.TxHash()

	isOurTx := s.cfg.Store.IsOurTx(txid)

	// If this is our tx, it means it's a previous sweeping tx that got
	// confirmed, which could happen when a restart happens during the
	// sweeping process.
	if isOurTx {
		log.Debugf("Found our sweeping tx %v, marking input %v as "+
			"swept", txid, op)

		// We now use the spending tx to update the state of the inputs.
		s.markInputSwept(inp, tx)

		return
	}

	// Since the input is spent by others, we now mark it as fatal and won't
	// be retried.
	s.markInputFatal(inp, tx, ErrRemoteSpend)

	log.Debugf("Removing descendant txns invalidated by (txid=%v): %v",
		txid, lnutils.SpewLogClosure(tx))

	// Construct a map of the inputs this transaction spends.
	spentInputs := make(map[wire.OutPoint]struct{}, len(tx.TxIn))
	for _, txIn := range tx.TxIn {
		spentInputs[txIn.PreviousOutPoint] = struct{}{}
	}

	err := s.removeConflictSweepDescendants(spentInputs)
	if err != nil {
		log.Warnf("unable to remove descendant transactions "+
			"due to tx %v: ", txid)
	}
}

// handleBumpEventTxUnknownSpend handles the case where the confirmed tx is
// unknown to the fee bumper. In the case when the sweeping tx has been replaced
// by another party with their tx being confirmed. It will retry sweeping the
// "good" inputs once the "bad" ones are kicked out.
func (s *UtxoSweeper) handleBumpEventTxUnknownSpend(r *bumpResp) {
	// Mark the inputs as publish failed, which means they will be retried
	// later.
	s.markInputsPublishFailed(
		r.set, fn.Some(fn.Some(r.result.FeeRate)), false,
	)

	// Get all the inputs that are not spent in the current sweeping tx.
	spentInputs := r.result.SpentInputs

	// Create a slice to track inputs to be retried.
	inputsToRetry := make([]input.Input, 0, len(r.set.Inputs()))

	// Iterate all the inputs found in this bump and mark the ones spent by
	// the third party as failed. The rest of inputs will then be updated
	// with a new fee rate and be retried immediately.
	for _, inp := range r.set.Inputs() {
		op := inp.OutPoint()
		input, ok := s.inputs[op]

		// Wallet inputs are not tracked so we will not find them from
		// the inputs map.
		if !ok {
			log.Debugf("Skipped marking input: %v not found in "+
				"pending inputs", op)

			continue
		}

		// Check whether this input has been spent, if so we mark it as
		// fatal or swept based on whether this is one of our previous
		// sweeping txns, then move to the next.
		tx, spent := spentInputs[op]
		if spent {
			s.handleUnknownSpendTx(input, tx)

			continue
		}

		log.Debugf("Input(%v): updating params: immediate [%v -> true]",
			op, r.result.FeeRate, input.params.Immediate)

		input.params.Immediate = true
		inputsToRetry = append(inputsToRetry, input)
	}

	// Exit early if there are no inputs to be retried.
	if len(inputsToRetry) == 0 {
		return
	}

	log.Debugf("Retry sweeping inputs with updated params: %v",
		inputTypeSummary(inputsToRetry))

	// Get the latest inputs, which should put the PublishFailed inputs back
	// to the sweeping queue.
	inputs := s.updateSweeperInputs()

	// Immediately sweep the remaining inputs - the previous inputs should
	// now be swept with the updated StartingFeeRate immediately. We may
	// also include more inputs in the new sweeping tx if new ones with the
	// same deadline are offered.
	s.sweepPendingInputs(inputs, nil)
}
