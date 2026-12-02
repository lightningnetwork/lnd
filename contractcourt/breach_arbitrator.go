package contractcourt

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/btcsuite/btcd/blockchain"
	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/fn/v2"
	graphdb "github.com/lightningnetwork/lnd/graph/db"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/labels"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnutils"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/sweep"
	"github.com/lightningnetwork/lnd/tlv"
)

const (
	// justiceTxConfTarget is the number of blocks we'll use as a
	// confirmation target when creating the justice transaction. We'll
	// choose an aggressive target, since we want to be sure it confirms
	// quickly.
	justiceTxConfTarget = 2

	// blocksPassedSplitPublish is the number of blocks without
	// confirmation of the justice tx we'll wait before starting to publish
	// smaller variants of the justice tx. We do this to mitigate an attack
	// the channel peer can do by pinning the HTLC outputs of the
	// commitment with low-fee HTLC transactions.
	blocksPassedSplitPublish = 4

	// justiceDeadlineMargin makes the fee curve reach its ceiling one block
	// before the revoked party's CSV path becomes valid.
	justiceDeadlineMargin = 1

	// leaseMaturityBlockCount is the number of consecutive block timestamps
	// above a timestamp locktime that proves the 11-block median time past
	// is
	// also above it.
	leaseMaturityBlockCount = 6
)

var (
	// retributionBucket stores retribution state on disk between detecting
	// a contract breach, broadcasting a justice transaction that sweeps the
	// channel, and finally witnessing the justice transaction confirm on
	// the blockchain. It is critical that such state is persisted on disk,
	// so that if our node restarts at any point during the retribution
	// procedure, we can recover and continue from the persisted state.
	retributionBucket = []byte("retribution")

	// taprootRetributionBucket stores the tarpoot specific retribution
	// information. This includes things like the control blocks for both
	// commitment outputs, and the taptweak needed to sweep each HTLC (one
	// for the first and one for the second level).
	taprootRetributionBucket = []byte("tap-retribution")

	// errBrarShuttingDown is an error returned if the BreachArbitrator has
	// been signalled to exit.
	errBrarShuttingDown = errors.New("BreachArbitrator shutting down")
)

// ContractBreachEvent is an event the BreachArbitrator will receive in case a
// contract breach is observed on-chain. It contains the necessary information
// to handle the breach, and a ProcessACK closure we will use to ACK the event
// when we have safely stored all the necessary information.
type ContractBreachEvent struct {
	// ChanPoint is the channel point of the breached channel.
	ChanPoint wire.OutPoint

	// ProcessACK is an closure that should be called with a nil error iff
	// the breach retribution info is safely stored in the retribution
	// store. In case storing the information to the store fails, a non-nil
	// error should be used. When this closure returns, it means that the
	// contract court has marked the channel pending close in the DB, and
	// it is safe for the BreachArbitrator to carry on its duty.
	ProcessACK func(error)

	// BreachRetribution is the information needed to act on this contract
	// breach.
	BreachRetribution *lnwallet.BreachRetribution
}

// ChannelCloseType is an enum which signals the type of channel closure the
// peer should execute.
type ChannelCloseType uint8

const (
	// CloseRegular indicates a regular cooperative channel closure
	// should be attempted.
	CloseRegular ChannelCloseType = iota

	// CloseBreach indicates that a channel breach has been detected, and
	// the link should immediately be marked as unavailable.
	CloseBreach
)

// RetributionStorer provides an interface for managing a persistent map from
// wire.OutPoint -> retributionInfo. Upon learning of a breach, a
// BreachArbitrator should record the retributionInfo for the breached channel,
// which serves a checkpoint in the event that retribution needs to be resumed
// after failure. A RetributionStore provides an interface for managing the
// persisted set, as well as mapping user defined functions over the entire
// on-disk contents.
//
// Calls to RetributionStore may occur concurrently. A concrete instance of
// RetributionStore should use appropriate synchronization primitives, or
// be otherwise safe for concurrent access.
type RetributionStorer interface {
	// Add persists the retributionInfo to disk, using the information's
	// chanPoint as the key. This method should overwrite any existing
	// entries found under the same key, and an error should be raised if
	// the addition fails.
	Add(retInfo *retributionInfo) error

	// IsBreached queries the retribution store to see if the breach arbiter
	// is aware of any breaches for the provided channel point.
	IsBreached(chanPoint *wire.OutPoint) (bool, error)

	// Remove deletes the retributionInfo from disk, if any exists, under
	// the given key. An error should be re raised if the removal fails.
	Remove(key *wire.OutPoint) error

	// ForAll iterates over the existing on-disk contents and applies a
	// chosen, read-only callback to each. This method should ensure that it
	// immediately propagate any errors generated by the callback.
	ForAll(cb func(*retributionInfo) error, reset func()) error
}

// BreachConfig bundles the required subsystems used by the breach arbiter. An
// instance of BreachConfig is passed to NewBreachArbitrator during
// instantiation.
type BreachConfig struct {
	// CloseLink allows the breach arbiter to shutdown any channel links for
	// which it detects a breach, ensuring now further activity will
	// continue across the link. The method accepts link's channel point and
	// a close type to be included in the channel close summary.
	CloseLink func(*wire.OutPoint, ChannelCloseType)

	// DB provides access to the user's closed channels, allowing the breach
	// arbiter to determine how it should respond to channel closure.
	DB chanstate.ClosedChannelStore

	// Estimator is used by the breach arbiter to determine an appropriate
	// fee level when generating, signing, and broadcasting sweep
	// transactions.
	Estimator chainfee.Estimator

	// GenSweepScript generates the receiving scripts for swept outputs.
	GenSweepScript func() fn.Result[lnwallet.AddrWithKey]

	// Notifier provides a publish/subscribe interface for event driven
	// notifications regarding the confirmation of txids.
	Notifier chainntnfs.ChainNotifier

	// PublishTransaction facilitates the process of broadcasting a
	// transaction to the network.
	PublishTransaction func(*wire.MsgTx, string) error

	// ContractBreaches is a channel where the BreachArbitrator will receive
	// notifications in the event of a contract breach being observed. A
	// ContractBreachEvent must be ACKed by the BreachArbitrator, such that
	// the sending subsystem knows that the event is properly handed off.
	ContractBreaches <-chan *ContractBreachEvent

	// Signer is used by the breach arbiter to generate sweep transactions,
	// which move coins from previously open channels back to the user's
	// wallet.
	Signer input.Signer

	// Store is a persistent resource that maintains information regarding
	// breached channels. This is used in conjunction with DB to recover
	// from crashes, restarts, or other failures.
	Store RetributionStorer

	// AuxSweeper is an optional interface that can be used to modify the
	// way sweep transaction are generated.
	AuxSweeper fn.Option[sweep.AuxSweeper]

	// MaxFeeRate is the operator-configured maximum fee rate used for
	// time-sensitive justice replacements.
	MaxFeeRate chainfee.SatPerKWeight

	// Budget holds the existing sweeper fee budgets. Justice replacements
	// reuse the deadline HTLC budget rather than defining another policy.
	Budget BudgetConfig
}

// BreachArbitrator is a special subsystem which is responsible for watching and
// acting on the detection of any attempted uncooperative channel breaches by
// channel counterparties. This file essentially acts as deterrence code for
// those attempting to launch attacks against the daemon. In practice it's
// expected that the logic in this file never gets executed, but it is
// important to have it in place just in case we encounter cheating channel
// counterparties.
// TODO(roasbeef): closures in config for subsystem pointers to decouple?
type BreachArbitrator struct {
	started sync.Once
	stopped sync.Once

	cfg *BreachConfig

	subscriptions map[wire.OutPoint]chan struct{}

	quit chan struct{}
	wg   sync.WaitGroup
	sync.Mutex
}

// NewBreachArbitrator creates a new instance of a BreachArbitrator initialized
// with its dependent objects.
func NewBreachArbitrator(cfg *BreachConfig) *BreachArbitrator {
	return &BreachArbitrator{
		cfg:           cfg,
		subscriptions: make(map[wire.OutPoint]chan struct{}),
		quit:          make(chan struct{}),
	}
}

// Start is an idempotent method that officially starts the BreachArbitrator
// along with all other goroutines it needs to perform its functions.
func (b *BreachArbitrator) Start() error {
	var err error
	b.started.Do(func() {
		brarLog.Info("Breach arbiter starting")
		err = b.start()
	})
	return err
}

func (b *BreachArbitrator) start() error {
	// Load all retributions currently persisted in the retribution store.
	var breachRetInfos map[wire.OutPoint]retributionInfo
	if err := b.cfg.Store.ForAll(func(ret *retributionInfo) error {
		breachRetInfos[ret.chanPoint] = *ret
		return nil
	}, func() {
		breachRetInfos = make(map[wire.OutPoint]retributionInfo)
	}); err != nil {
		brarLog.Errorf("Unable to create retribution info: %v", err)
		return err
	}

	// Load all currently closed channels from disk, we will use the
	// channels that have been marked fully closed to filter the retribution
	// information loaded from disk. This is necessary in the event that the
	// channel was marked fully closed, but was not removed from the
	// retribution store.
	closedChans, err := b.cfg.DB.FetchClosedChannels(false)
	if err != nil {
		brarLog.Errorf("Unable to fetch closing channels: %v", err)
		return err
	}

	brarLog.Debugf("Found %v closing channels, %v retribution records",
		len(closedChans), len(breachRetInfos))

	// Using the set of non-pending, closed channels, reconcile any
	// discrepancies between the channeldb and the retribution store by
	// removing any retribution information for which we have already
	// finished our responsibilities. If the removal is successful, we also
	// remove the entry from our in-memory map, to avoid any further action
	// for this channel.
	// TODO(halseth): no need continue on IsPending once closed channels
	// actually means close transaction is confirmed.
	for _, chanSummary := range closedChans {
		brarLog.Debugf("Working on close channel: %v, is_pending: %v",
			chanSummary.ChanPoint, chanSummary.IsPending)

		if chanSummary.IsPending {
			continue
		}

		chanPoint := &chanSummary.ChanPoint
		if _, ok := breachRetInfos[*chanPoint]; ok {
			if err := b.cfg.Store.Remove(chanPoint); err != nil {
				brarLog.Errorf("Unable to remove closed "+
					"chanid=%v from breach arbiter: %v",
					chanPoint, err)
				return err
			}
			delete(breachRetInfos, *chanPoint)

			brarLog.Debugf("Skipped closed channel: %v",
				chanSummary.ChanPoint)
		}
	}

	// Spawn the exactRetribution tasks to monitor and resolve any breaches
	// that were loaded from the retribution store.
	for chanPoint := range breachRetInfos {
		retInfo := breachRetInfos[chanPoint]

		brarLog.Debugf("Handling breach handoff on startup "+
			"for ChannelPoint(%v)", chanPoint)

		// Register for a notification when the breach transaction is
		// confirmed on chain.
		breachTXID := retInfo.commitHash
		breachScript := retInfo.breachedOutputs[0].signDesc.Output.PkScript
		confChan, err := b.cfg.Notifier.RegisterConfirmationsNtfn(
			&breachTXID, breachScript, 1, retInfo.breachHeight,
		)
		if err != nil {
			brarLog.Errorf("Unable to register for conf updates "+
				"for txid: %v, err: %v", breachTXID, err)
			return err
		}

		// Launch a new goroutine which to finalize the channel
		// retribution after the breach transaction confirms.
		b.wg.Add(1)
		go b.exactRetribution(confChan, &retInfo)
	}

	// Start watching the remaining active channels!
	b.wg.Add(1)
	go b.contractObserver()

	return nil
}

// Stop is an idempotent method that signals the BreachArbitrator to execute a
// graceful shutdown. This function will block until all goroutines spawned by
// the BreachArbitrator have gracefully exited.
func (b *BreachArbitrator) Stop() error {
	b.stopped.Do(func() {
		brarLog.Infof("Breach arbiter shutting down...")
		defer brarLog.Debug("Breach arbiter shutdown complete")

		close(b.quit)
		b.wg.Wait()
	})
	return nil
}

// IsBreached queries the breach arbiter's retribution store to see if it is
// aware of any channel breaches for a particular channel point.
func (b *BreachArbitrator) IsBreached(chanPoint *wire.OutPoint) (bool, error) {
	return b.cfg.Store.IsBreached(chanPoint)
}

// SubscribeBreachComplete is used by outside subsystems to be notified of a
// successful breach resolution.
func (b *BreachArbitrator) SubscribeBreachComplete(chanPoint *wire.OutPoint,
	c chan struct{}) (bool, error) {

	breached, err := b.cfg.Store.IsBreached(chanPoint)
	if err != nil {
		// If an error occurs, no subscription will be registered.
		return false, err
	}

	if !breached {
		// If chanPoint no longer exists in the Store, then the breach
		// was cleaned up successfully. Any subscription that occurs
		// happens after the breach information was persisted to the
		// underlying store.
		return true, nil
	}

	// Otherwise since the channel point is not resolved, add a
	// subscription. There can only be one subscription per channel point.
	b.Lock()
	defer b.Unlock()
	b.subscriptions[*chanPoint] = c

	return false, nil
}

// notifyBreachComplete is used by the BreachArbitrator to notify outside
// subsystems that the breach resolution process is complete.
func (b *BreachArbitrator) notifyBreachComplete(chanPoint *wire.OutPoint) {
	b.Lock()
	defer b.Unlock()
	if c, ok := b.subscriptions[*chanPoint]; ok {
		close(c)
	}

	// Remove the subscription.
	delete(b.subscriptions, *chanPoint)
}

// contractObserver is the primary goroutine for the BreachArbitrator. This
// goroutine is responsible for handling breach events coming from the
// contractcourt on the ContractBreaches channel. If a channel breach is
// detected, then the contractObserver will execute the retribution logic
// required to sweep ALL outputs from a contested channel into the daemon's
// wallet.
//
// NOTE: This MUST be run as a goroutine.
func (b *BreachArbitrator) contractObserver() {
	defer b.wg.Done()

	brarLog.Infof("Starting contract observer, watching for breaches.")

	for {
		select {
		case breachEvent := <-b.cfg.ContractBreaches:
			// We have been notified about a contract breach!
			// Handle the handoff, making sure we ACK the event
			// after we have safely added it to the retribution
			// store.
			b.wg.Add(1)
			go b.handleBreachHandoff(breachEvent)

		case <-b.quit:
			return
		}
	}
}

// spend is used to wrap the index of the retributionInfo output that gets
// spent together with the spend details.
type spend struct {
	index  int
	detail *chainntnfs.SpendDetail
}

// waitForSpendEvent waits for any of the breached outputs to get spent, and
// returns the spend details for those outputs. The spendNtfns map is a cache
// used to store registered spend subscriptions, in case we must call this
// method multiple times.
func (b *BreachArbitrator) waitForSpendEvent(breachInfo *retributionInfo,
	spendNtfns map[wire.OutPoint]*chainntnfs.SpendEvent) ([]spend, error) {

	inputs := breachInfo.breachedOutputs

	// We create a channel the first goroutine that gets a spend event can
	// signal. We make it buffered in case multiple spend events come in at
	// the same time.
	anySpend := make(chan struct{}, len(inputs))

	// The allSpends channel will be used to pass spend events from all the
	// goroutines that detects a spend before they are signalled to exit.
	allSpends := make(chan spend, len(inputs))

	// exit will be used to signal the goroutines that they can exit.
	exit := make(chan struct{})
	var wg sync.WaitGroup

	// We'll now launch a goroutine for each of the HTLC outputs, that will
	// signal the moment they detect a spend event.
	for i := range inputs {
		breachedOutput := &inputs[i]

		brarLog.Infof("Checking spend from %v(%v) for ChannelPoint(%v)",
			breachedOutput.witnessType, breachedOutput.outpoint,
			breachInfo.chanPoint)

		// If we have already registered for a notification for this
		// output, we'll reuse it.
		spendNtfn, ok := spendNtfns[breachedOutput.outpoint]
		if !ok {
			var err error
			spendNtfn, err = b.cfg.Notifier.RegisterSpendNtfn(
				&breachedOutput.outpoint,
				breachedOutput.signDesc.Output.PkScript,
				breachInfo.breachHeight,
			)
			if err != nil {
				brarLog.Errorf("Unable to check for spentness "+
					"of outpoint=%v: %v",
					breachedOutput.outpoint, err)

				// Registration may have failed if we've been
				// instructed to shutdown. If so, return here
				// to avoid entering an infinite loop.
				select {
				case <-b.quit:
					return nil, errBrarShuttingDown
				default:
					continue
				}
			}
			spendNtfns[breachedOutput.outpoint] = spendNtfn
		}

		// Launch a goroutine waiting for a spend event.
		b.wg.Add(1)
		wg.Add(1)
		go func(index int, spendEv *chainntnfs.SpendEvent) {
			defer b.wg.Done()
			defer wg.Done()

			select {
			// The output has been taken to the second level!
			case sp, ok := <-spendEv.Spend:
				if !ok {
					return
				}

				brarLog.Infof("Detected spend on %s(%v) by "+
					"txid(%v) for ChannelPoint(%v)",
					inputs[index].witnessType,
					inputs[index].outpoint,
					sp.SpenderTxHash,
					breachInfo.chanPoint)

				// First we send the spend event on the
				// allSpends channel, such that it can be
				// handled after all go routines have exited.
				allSpends <- spend{index, sp}

				// Finally we'll signal the anySpend channel
				// that a spend was detected, such that the
				// other goroutines can be shut down.
				anySpend <- struct{}{}
			case <-exit:
				return
			case <-b.quit:
				return
			}
		}(i, spendNtfn)
	}

	// We'll wait for any of the outputs to be spent, or that we are
	// signalled to exit.
	select {
	// A goroutine have signalled that a spend occurred.
	case <-anySpend:
		// Signal for the remaining goroutines to exit.
		close(exit)
		wg.Wait()

		// At this point all goroutines that can send on the allSpends
		// channel have exited. We can therefore safely close the
		// channel before ranging over its content.
		close(allSpends)

		// Gather all detected spends and return them.
		var spends []spend
		for s := range allSpends {
			breachedOutput := &inputs[s.index]
			delete(spendNtfns, breachedOutput.outpoint)

			spends = append(spends, s)
		}

		return spends, nil

	case <-b.quit:
		return nil, errBrarShuttingDown
	}
}

// convertToSecondLevelRevoke takes a breached output, and a transaction that
// spends it to the second level, and mutates the breach output into one that
// is able to properly sweep that second level output. We'll use this function
// when we go to sweep a breached commitment transaction, but the cheating
// party has already attempted to take it to the second level.
func convertToSecondLevelRevoke(bo *breachedOutput, breachInfo *retributionInfo,
	spendDetails *chainntnfs.SpendDetail) {

	// In this case, we'll modify the witness type of this output to
	// actually prepare for a second level revoke.
	isTaproot := txscript.IsPayToTaproot(bo.signDesc.Output.PkScript)
	if isTaproot {
		bo.witnessType = input.TaprootHtlcSecondLevelRevoke
	} else {
		bo.witnessType = input.HtlcSecondLevelRevoke
	}

	// We'll also redirect the outpoint to this second level output, so the
	// spending transaction updates it inputs accordingly.
	spendingTx := spendDetails.SpendingTx
	spendInputIndex := spendDetails.SpenderInputIndex
	oldOp := bo.outpoint
	bo.outpoint = wire.OutPoint{
		Hash:  spendingTx.TxHash(),
		Index: spendInputIndex,
	}
	if spendDetails.SpendingHeight > 0 {
		bo.confHeight = uint32(spendDetails.SpendingHeight)
	}

	// Next, we need to update the amount so we can do fee estimation
	// properly, and also so we can generate a valid signature as we need
	// to know the new input value (the second level transactions shaves
	// off some funds to fees). We allocate a new output instead of
	// updating the existing one in place, as other copies of the sign
	// descriptor may still point to it.
	newOutput := spendingTx.TxOut[spendInputIndex]
	bo.amt = btcutil.Amount(newOutput.Value)
	bo.signDesc.Output = &wire.TxOut{
		Value:    newOutput.Value,
		PkScript: bytes.Clone(newOutput.PkScript),
	}

	// For taproot outputs, the taptweak also needs to be swapped out. We
	// do this unconditionally as this field isn't used at all for segwit
	// v0 outputs. The tweak is copied, since slicing the array would alias
	// this element of the outputs slice, which is overwritten when the
	// slice is compacted after an earlier output has been resolved.
	bo.signDesc.TapTweak = bytes.Clone(bo.secondLevelTapTweak[:])

	// Finally, we'll need to adjust the witness program in the
	// SignDescriptor.
	bo.signDesc.WitnessScript = bo.secondLevelWitnessScript

	brarLog.Warnf("HTLC(%v) for ChannelPoint(%v) has been spent to the "+
		"second-level, adjusting -> %v", oldOp, breachInfo.chanPoint,
		bo.outpoint)
}

// updateBreachInfo mutates the passed breachInfo by removing or converting any
// outputs among the spends. It also counts the total and revoked funds swept
// by our justice spends.
func updateBreachInfo(breachInfo *retributionInfo, spends []spend) (
	btcutil.Amount, btcutil.Amount) {

	inputs := breachInfo.breachedOutputs
	doneOutputs := make(map[int]struct{})

	var totalFunds, revokedFunds btcutil.Amount
	for _, s := range spends {
		breachedOutput := &inputs[s.index]
		txIn := s.detail.SpendingTx.TxIn[s.detail.SpenderInputIndex]

		switch breachedOutput.witnessType {
		case input.TaprootHtlcAcceptedRevoke:
			fallthrough
		case input.TaprootHtlcOfferedRevoke:
			fallthrough
		case input.HtlcAcceptedRevoke:
			fallthrough
		case input.HtlcOfferedRevoke:
			// If the HTLC output was spent using the revocation
			// key, it is our own spend, and we can forget the
			// output. Otherwise it has been taken to the second
			// level.
			signDesc := &breachedOutput.signDesc
			ok, err := input.IsHtlcSpendRevoke(txIn, signDesc)
			if err != nil {
				brarLog.Errorf("Unable to determine if "+
					"revoke spend: %v", err)
				break
			}

			if ok {
				brarLog.Debugf("HTLC spend was our own " +
					"revocation spend")
				break
			}

			brarLog.Infof("Spend on second-level "+
				"%s(%v) for ChannelPoint(%v) "+
				"transitions to second-level output",
				breachedOutput.witnessType,
				breachedOutput.outpoint, breachInfo.chanPoint)

			// In this case we'll morph our initial revoke
			// spend to instead point to the second level
			// output, and update the sign descriptor in the
			// process.
			convertToSecondLevelRevoke(
				breachedOutput, breachInfo, s.detail,
			)

			continue
		}

		// Now that we have determined the spend is done by us, we
		// count the total and revoked funds swept depending on the
		// input type.
		switch breachedOutput.witnessType {
		// If the output being revoked is the remote commitment output
		// or an offered HTLC output, its amount contributes to the
		// value of funds being revoked from the counter party.
		case input.CommitmentRevoke, input.TaprootCommitmentRevoke,
			input.TaprootCommitmentRevokeFinal,
			input.HtlcSecondLevelRevoke,
			input.TaprootHtlcSecondLevelRevoke,
			input.TaprootHtlcOfferedRevoke, input.HtlcOfferedRevoke:

			revokedFunds += breachedOutput.Amount()
		}

		totalFunds += breachedOutput.Amount()
		brarLog.Infof("Spend on %s(%v) for ChannelPoint(%v) "+
			"transitions output to terminal state, "+
			"removing input from justice transaction",
			breachedOutput.witnessType,
			breachedOutput.outpoint, breachInfo.chanPoint)

		doneOutputs[s.index] = struct{}{}
	}

	// Filter the inputs for which we can no longer proceed.
	var nextIndex int
	for i := range inputs {
		if _, ok := doneOutputs[i]; ok {
			continue
		}

		inputs[nextIndex] = inputs[i]
		nextIndex++
	}

	// Update our remaining set of outputs before continuing with
	// another attempt at publication.
	breachInfo.breachedOutputs = inputs[:nextIndex]
	return totalFunds, revokedFunds
}

// exactRetribution is a goroutine which is executed once a contract breach has
// been detected by a breachObserver. This function is responsible for
// punishing a counterparty for violating the channel contract by sweeping ALL
// the lingering funds within the channel into the daemon's wallet.
//
// NOTE: This MUST be run as a goroutine.
//
//nolint:funlen
func (b *BreachArbitrator) exactRetribution(
	confChan *chainntnfs.ConfirmationEvent, breachInfo *retributionInfo) {

	defer b.wg.Done()

	currentHeight := breachInfo.breachHeight
	leaseMaturity := &leaseMaturityTracker{
		lastHeight: int32(currentHeight),
	}

	// TODO(roasbeef): state needs to be checkpointed here
	select {
	case conf, ok := <-confChan.Confirmed:
		// If the second value is !ok, then the channel has been closed
		// signifying a daemon shutdown, so we exit.
		if !ok {
			return
		}

		if conf != nil && conf.BlockHeight > currentHeight {
			currentHeight = conf.BlockHeight
		}

		// Otherwise, if this is a real confirmation notification, then
		// we fall through to complete our duty.
	case <-b.quit:
		return
	}

	brarLog.Debugf("Breach transaction %v has been confirmed, sweeping "+
		"revoked funds", breachInfo.commitHash)

	// We may have to wait for some of the HTLC outputs to be spent to the
	// second level before broadcasting the justice tx. We'll store the
	// SpendEvents between each attempt to not re-register unnecessarily.
	spendNtfns := make(map[wire.OutPoint]*chainntnfs.SpendEvent)

	// Compute both the total value of funds being swept and the
	// amount of funds that were revoked from the counter party.
	var (
		totalFunds, revokedFunds btcutil.Amount
		sweepAddr                = fn.None[lnwallet.AddrWithKey]()
		feeRecords               = make(
			map[wire.OutPoint]justiceFeeRecord,
		)
	)
	legacyDelay := uint32(blocksPassedSplitPublish + justiceDeadlineMargin)
	remoteDelay := breachInfo.remoteDelay
	if remoteDelay == 0 {
		remoteDelay = legacyDelay
		brarLog.Warnf("Retribution for ChannelPoint(%v) predates the "+
			"persisted remote delay; retaining the four-block "+
			"split "+
			"deadline", breachInfo.chanPoint)
	}

justiceTxBroadcast:
	// With the breach transaction confirmed, we now create the
	// justice tx which will claim ALL the funds within the
	// channel.
	justiceTxs, err := b.createJusticeTxWithSweepAddr(
		breachInfo.breachedOutputs, &sweepAddr,
	)
	if err != nil {
		brarLog.Errorf("Unable to create justice tx: %v", err)
		return
	}
	finalTx := justiceTxs.spendAll
	lockedTx := justiceTxs.spendLocked
	seedJusticeFeeRecords(finalTx, feeRecords)
	label := labels.MakeLabel(labels.LabelTypeJusticeTransaction, nil)

	if finalTx == nil && lockedTx == nil {
		brarLog.Infof(
			"No economical justice inputs for ChannelPoint(%v); "+
				"keeping spend and block watches active",
			breachInfo.chanPoint,
		)
	}
	if finalTx != nil {
		brarLog.Debugf("Broadcasting justice tx: %v",
			lnutils.SpewLogClosure(finalTx))

		if err := b.publishJusticeTx(finalTx, label); err != nil {
			brarLog.Errorf(
				"Unable to broadcast justice tx: %v",
				err,
			)
		}
	}
	if lockedTx != nil && leaseMaturity.ready(
		lockedTx.justiceTx.LockTime,
		currentHeight,
	) {

		brarLog.Debugf("Broadcasting mature lease justice tx: %v",
			lnutils.SpewLogClosure(lockedTx))

		err := b.publishJusticeTx(lockedTx, label)
		if err != nil {
			brarLog.Errorf(
				"Unable to broadcast mature lease justice tx: "+
					"%v",
				err,
			)
		}
	}

	// Regardless of publication succeeded or not, we now wait for any of
	// the inputs to be spent. If any input got spent by the remote, we
	// must recreate our justice transaction.
	var (
		spendChan = make(chan []spend, 1)
		errChan   = make(chan error, 1)
		wg        sync.WaitGroup
	)

	wg.Add(1)
	go func() {
		defer wg.Done()

		spends, err := b.waitForSpendEvent(breachInfo, spendNtfns)
		if err != nil {
			errChan <- err
			return
		}
		spendChan <- spends
	}()

	// We'll also register for block notifications, such that in case our
	// justice tx doesn't confirm within a reasonable timeframe, we can
	// start to more aggressively sweep the time sensitive outputs.
	newBlockChan, err := b.cfg.Notifier.RegisterBlockEpochNtfn(nil)
	if err != nil {
		brarLog.Errorf("Unable to register for block notifications: %v",
			err)
		return
	}
	defer newBlockChan.Cancel()

Loop:
	for {
		select {
		case spends := <-spendChan:
			// Update the breach info with the new spends.
			t, r := updateBreachInfo(breachInfo, spends)
			totalFunds += t
			revokedFunds += r

			brarLog.Infof("%v spends from breach tx for "+
				"ChannelPoint(%v) has been detected, %v "+
				"revoked funds (%v total) have been claimed",
				len(spends), breachInfo.chanPoint,
				revokedFunds, totalFunds)

			if len(breachInfo.breachedOutputs) == 0 {
				brarLog.Infof("Justice for ChannelPoint(%v) "+
					"has been served, %v revoked funds "+
					"(%v total) have been claimed. No "+
					"more outputs to sweep, marking fully "+
					"resolved", breachInfo.chanPoint,
					revokedFunds, totalFunds)

				err = b.cleanupBreach(&breachInfo.chanPoint)
				if err != nil {
					brarLog.Errorf("Failed to cleanup "+
						"breached ChannelPoint(%v): %v",
						breachInfo.chanPoint, err)
				}

				// TODO(roasbeef): add peer to blacklist?

				// TODO(roasbeef): close other active channels
				// with offending peer
				break Loop
			}

			brarLog.Infof("Attempting another justice tx "+
				"with %d inputs",
				len(breachInfo.breachedOutputs))

			wg.Wait()
			goto justiceTxBroadcast

		// On every new block, we check whether we should republish the
		// transactions.
		case epoch, ok := <-newBlockChan.Epochs:
			if !ok {
				return
			}
			currentHeight = uint32(epoch.Height)

			// Retry deferred groups when an updated fee estimate
			// can make their inputs economical.
			outputs := breachInfo.breachedOutputs
			needImmediate := finalTx == nil &&
				hasImmediateBreachOutput(outputs)
			needLocked := lockedTx == nil &&
				hasLockedBreachOutput(outputs)
			if needImmediate || needLocked {
				retry, err := b.createJusticeTxWithSweepAddr(
					outputs, &sweepAddr,
				)
				if err != nil {
					brarLog.Errorf("Unable to reconsider "+
						"deferred justice inputs: %v",
						err)
				} else if needImmediate &&
					retry.spendAll != nil {

					finalTx = retry.spendAll
					seedJusticeFeeRecords(
						finalTx, feeRecords,
					)
					justiceTxs.spendAll = retry.spendAll
					justiceTxs.spendCommitOuts =
						retry.spendCommitOuts
					justiceTxs.spendHTLCs =
						retry.spendHTLCs
					justiceTxs.spendSecondLevelHTLCs =
						retry.spendSecondLevelHTLCs

					brarLog.Infof("Deferred justice "+
						"inputs for %v became "+
						"economical at %v",
						breachInfo.chanPoint,
						epoch.Height)

					publishErr := b.publishJusticeTx(
						finalTx, label,
					)
					if publishErr != nil {
						brarLog.Errorf("Unable to "+
							"publish justice tx: "+
							"%v", publishErr)
					}
				}
				if err == nil && needLocked &&
					retry.spendLocked != nil {

					lockedTx = retry.spendLocked
					justiceTxs.spendLocked = lockedTx
				}
			}

			lockTime, hasLocked := breachLockTime(
				breachInfo.breachedOutputs,
			)
			if hasLocked {
				leaseMaturity.observe(
					lockTime, epoch.Height, epoch.Hash,
					epoch.BlockHeader,
				)
			}

			// A lease justice transaction is non-final before its
			// absolute locktime. Submit it only once the chain
			// reaches maturity.
			if lockedTx != nil &&
				leaseMaturity.ready(
					lockedTx.justiceTx.LockTime,
					currentHeight,
				) {

				brarLog.Debugf("Broadcasting mature lease "+
					"justice tx: %v",
					lnutils.SpewLogClosure(lockedTx))

				err := b.publishJusticeTx(lockedTx, label)
				if err != nil {
					brarLog.Warnf("Unable to broadcast "+
						"mature lease "+
						"justice tx: %v", err)
				}
			}

			// If less than four blocks have passed since the
			// breach confirmed, we'll continue waiting. It was
			// published with a 2-block fee estimate, so it's not
			// unexpected that four blocks without confirmation can
			// pass. A shorter remote CSV delay takes precedence so
			// the revoked commitment output reaches its fee ceiling
			// before
			// the peer can spend it.
			splitHeight := breachInfo.breachHeight +
				blocksPassedSplitPublish
			deadlineHeight := justiceClaimDeadline(
				breachInfo.breachHeight, remoteDelay,
			)
			if deadlineHeight < splitHeight {
				splitHeight = deadlineHeight
			}
			if uint32(epoch.Height) < splitHeight {
				continue Loop
			}

			brarLog.Warnf("Block height %v arrived without "+
				"justice tx confirming (breached at "+
				"height %v), splitting justice tx.",
				epoch.Height, breachInfo.breachHeight)

			deadlineTxs := b.createDeadlineJusticeTxs(
				breachInfo, &sweepAddr, currentHeight,
				remoteDelay, feeRecords,
			)
			if deadlineTxs.spendCommitOuts != nil {
				if justiceTxs.spendCommitOuts == nil ||
					deadlineTxs.spendCommitOuts.fee >
						justiceTxs.spendCommitOuts.fee {

					justiceTxs.spendCommitOuts =
						deadlineTxs.spendCommitOuts
				}
			}
			if len(deadlineTxs.spendSecondLevelHTLCs) > 0 {
				prior := justiceTxs.spendSecondLevelHTLCs
				next := deadlineTxs.spendSecondLevelHTLCs
				justiceTxs.spendSecondLevelHTLCs =
					mergeSecondLevelJusticeTxs(prior, next)
			}

			// Otherwise we'll attempt to publish the two separate
			// justice transactions that sweeps the commitment
			// outputs and the HTLC outputs separately. This is to
			// mitigate the case where our "spend all" justice TX
			// doesn't propagate because the HTLC outputs have been
			// pinned by low fee HTLC txs.
			if justiceTxs.spendCommitOuts != nil {
				tx := justiceTxs.spendCommitOuts

				brarLog.Debugf("Broadcasting justice tx "+
					"spending commitment outs: %v",
					lnutils.SpewLogClosure(tx))

				err = b.publishJusticeTx(tx, label)
				if err != nil {
					brarLog.Warnf("Unable to broadcast "+
						"commit out spending justice "+
						"tx: %v", err)
				}
			}

			if justiceTxs.spendHTLCs != nil {
				tx := justiceTxs.spendHTLCs

				brarLog.Debugf("Broadcasting justice tx "+
					"spending HTLC outs: %v",
					lnutils.SpewLogClosure(tx))

				err = b.publishJusticeTx(tx, label)
				if err != nil {
					brarLog.Warnf("Unable to broadcast "+
						"HTLC out spending justice "+
						"tx: %v", err)
				}
			}

			for _, tx := range justiceTxs.spendSecondLevelHTLCs {

				brarLog.Debugf("Broadcasting justice tx "+
					"spending second-level HTLC output: %v",
					lnutils.SpewLogClosure(tx))

				err = b.publishJusticeTx(tx, label)
				if err != nil {
					brarLog.Warnf("Unable to broadcast "+
						"second-level HTLC out "+
						"spending justice tx: %v", err)
				}
			}

		case err := <-errChan:
			if err != errBrarShuttingDown {
				brarLog.Errorf("error waiting for "+
					"spend event: %v", err)
			}
			break Loop

		case <-b.quit:
			break Loop
		}
	}

	// Wait for our go routine to exit.
	wg.Wait()
}

// cleanupBreach marks the given channel point as fully resolved and removes the
// retribution for that the channel from the retribution store.
func (b *BreachArbitrator) cleanupBreach(chanPoint *wire.OutPoint) error {
	// With the channel closed, mark it in the database as such.
	err := b.cfg.DB.MarkChanFullyClosed(chanPoint)
	if err != nil {
		return fmt.Errorf("unable to mark chan as closed: %w", err)
	}

	// Justice has been carried out; we can safely delete the retribution
	// info from the database.
	err = b.cfg.Store.Remove(chanPoint)
	if err != nil {
		return fmt.Errorf("unable to remove retribution from db: %w",
			err)
	}

	// This is after the Remove call so that the chan passed in via
	// SubscribeBreachComplete is always notified, no matter when it is
	// called. Otherwise, if notifyBreachComplete was before Remove, a
	// very rare edge case could occur in which SubscribeBreachComplete
	// is called after notifyBreachComplete and before Remove, meaning the
	// caller would never be notified.
	b.notifyBreachComplete(chanPoint)

	return nil
}

// handleBreachHandoff handles a new breach event, by writing it to disk, then
// notifies the BreachArbitrator contract observer goroutine that a channel's
// contract has been breached by the prior counterparty. Once notified the
// BreachArbitrator will attempt to sweep ALL funds within the channel using the
// information provided within the BreachRetribution generated due to the
// breach of channel contract. The funds will be swept only after the breaching
// transaction receives a necessary number of confirmations.
//
// NOTE: This MUST be run as a goroutine.
func (b *BreachArbitrator) handleBreachHandoff(
	breachEvent *ContractBreachEvent) {

	defer b.wg.Done()

	chanPoint := breachEvent.ChanPoint
	brarLog.Debugf("Handling breach handoff for ChannelPoint(%v)",
		chanPoint)

	// A read from this channel indicates that a channel breach has been
	// detected! So we notify the main coordination goroutine with the
	// information needed to bring the counterparty to justice.
	breachInfo := breachEvent.BreachRetribution
	brarLog.Warnf("REVOKED STATE #%v FOR ChannelPoint(%v) "+
		"broadcast, REMOTE PEER IS DOING SOMETHING "+
		"SKETCHY!!!", breachInfo.RevokedStateNum,
		chanPoint)

	// Immediately notify the HTLC switch that this link has been
	// breached in order to ensure any incoming or outgoing
	// multi-hop HTLCs aren't sent over this link, nor any other
	// links associated with this peer.
	b.cfg.CloseLink(&chanPoint, CloseBreach)

	// TODO(roasbeef): need to handle case of remote broadcast
	// mid-local initiated state-transition, possible
	// false-positive?

	// Acquire the mutex to ensure consistency between the call to
	// IsBreached and Add below.
	b.Lock()

	// We first check if this breach info is already added to the
	// retribution store.
	breached, err := b.cfg.Store.IsBreached(&chanPoint)
	if err != nil {
		b.Unlock()
		brarLog.Errorf("Unable to check breach info in DB: %v", err)

		// Notify about the failed lookup and return.
		breachEvent.ProcessACK(err)
		return
	}

	// If this channel is already marked as breached in the retribution
	// store, we already have handled the handoff for this breach. In this
	// case we can safely ACK the handoff, and return.
	if breached {
		b.Unlock()
		breachEvent.ProcessACK(nil)
		return
	}

	// Using the breach information provided by the wallet and the
	// channel snapshot, construct the retribution information that
	// will be persisted to disk.
	retInfo := newRetributionInfo(&chanPoint, breachInfo)

	// Persist the pending retribution state to disk.
	err = b.cfg.Store.Add(retInfo)
	b.Unlock()
	if err != nil {
		brarLog.Errorf("Unable to persist retribution "+
			"info to db: %v", err)
	}

	// Now that the breach has been persisted, try to send an
	// acknowledgment back to the close observer with the error. If
	// the ack is successful, the close observer will mark the
	// channel as pending-closed in the channeldb.
	breachEvent.ProcessACK(err)

	// Bail if we failed to persist retribution info.
	if err != nil {
		return
	}

	// Now that a new channel contract has been added to the retribution
	// store, we first register for a notification to be dispatched once
	// the breach transaction (the revoked commitment transaction) has been
	// confirmed in the chain to ensure we're not dealing with a moving
	// target.
	breachTXID := &retInfo.commitHash
	breachScript := retInfo.breachedOutputs[0].signDesc.Output.PkScript
	cfChan, err := b.cfg.Notifier.RegisterConfirmationsNtfn(
		breachTXID, breachScript, 1, retInfo.breachHeight,
	)
	if err != nil {
		brarLog.Errorf("Unable to register for conf updates for "+
			"txid: %v, err: %v", breachTXID, err)
		return
	}

	brarLog.Warnf("A channel has been breached with txid: %v. Waiting "+
		"for confirmation, then justice will be served!", breachTXID)

	// With the retribution state persisted, channel close persisted, and
	// notification registered, we launch a new goroutine which will
	// finalize the channel retribution after the breach transaction has
	// been confirmed.
	b.wg.Add(1)
	go b.exactRetribution(cfChan, retInfo)
}

// breachedOutput contains all the information needed to sweep a breached
// output. A breached output is an output that we are now entitled to due to a
// revoked commitment transaction being broadcast.
type breachedOutput struct {
	amt         btcutil.Amount
	outpoint    wire.OutPoint
	witnessType input.StandardWitnessType
	signDesc    input.SignDescriptor
	confHeight  uint32

	secondLevelWitnessScript []byte
	secondLevelTapTweak      [32]byte

	witnessFunc input.WitnessGenerator

	resolutionBlob fn.Option[tlv.Blob]

	// TODO(roasbeef): function opt and hook into brar
}

// makeBreachedOutput assembles a new breachedOutput that can be used by the
// breach arbiter to construct a justice or sweep transaction.
func makeBreachedOutput(outpoint *wire.OutPoint,
	witnessType input.StandardWitnessType, secondLevelScript []byte,
	signDescriptor *input.SignDescriptor, confHeight uint32,
	resolutionBlob fn.Option[tlv.Blob]) breachedOutput {

	amount := signDescriptor.Output.Value

	bo := breachedOutput{
		amt:                      btcutil.Amount(amount),
		outpoint:                 *outpoint,
		secondLevelWitnessScript: secondLevelScript,
		witnessType:              witnessType,
		signDesc:                 *signDescriptor,
		confHeight:               confHeight,
		resolutionBlob:           resolutionBlob,
	}
	bo.recognizeLeaseOutput()

	return bo
}

// Amount returns the number of satoshis contained in the breached output.
func (bo *breachedOutput) Amount() btcutil.Amount {
	return bo.amt
}

// OutPoint returns the breached output's identifier that is to be included as a
// transaction input.
func (bo *breachedOutput) OutPoint() wire.OutPoint {
	return bo.outpoint
}

// RequiredTxOut returns a non-nil TxOut if input commits to a certain
// transaction output. This is used in the SINGLE|ANYONECANPAY case to make
// sure any presigned input is still valid by including the output.
func (bo *breachedOutput) RequiredTxOut() *wire.TxOut {
	return nil
}

// RequiredLockTime returns whether this input commits to a tx locktime that
// must be used in the transaction including it.
func (bo *breachedOutput) RequiredLockTime() (uint32, bool) {
	if bo.witnessType == input.LeaseCommitmentToRemoteConfirmed {
		return leaseOutputExpiry(bo.signDesc.WitnessScript)
	}

	return 0, false
}

// leaseOutputExpiry recognizes the canonical lease to_remote script.
func leaseOutputExpiry(script []byte) (uint32, bool) {
	tok := txscript.MakeScriptTokenizer(0, script)
	if !tok.Next() {
		return 0, false
	}

	key, err := btcec.ParsePubKey(tok.Data())
	if err != nil || !tok.Next() ||
		tok.Opcode() != txscript.OP_CHECKSIGVERIFY || !tok.Next() {

		return 0, false
	}

	var expiry int64
	if txscript.IsSmallInt(tok.Opcode()) {
		expiry = int64(txscript.AsSmallInt(tok.Opcode()))
	} else {
		n, err := txscript.MakeScriptNum(tok.Data(), true, 5)
		if err != nil {
			return 0, false
		}

		expiry = int64(n)
	}
	if expiry <= 0 || expiry > int64(^uint32(0)) {
		return 0, false
	}

	canonical, err := input.LeaseCommitScriptToRemoteConfirmed(
		key, uint32(expiry),
	)

	return uint32(expiry), err == nil && bytes.Equal(script, canonical)
}

// recognizeLeaseOutput upgrades retributions written by older versions.
func (bo *breachedOutput) recognizeLeaseOutput() {
	if bo.witnessType != input.CommitmentToRemoteConfirmed {
		return
	}

	if _, ok := leaseOutputExpiry(bo.signDesc.WitnessScript); ok {
		bo.witnessType = input.LeaseCommitmentToRemoteConfirmed
	}
}

// leaseMaturityTracker conservatively proves timestamp locktime maturity from
// the block epoch stream. Six consecutive timestamps above the locktime imply
// that the median of the latest 11 timestamps is also above it.
type leaseMaturityTracker struct {
	lockTime        uint32
	lastHeight      int32
	lastHash        chainhash.Hash
	hasLastHash     bool
	timestampBlocks uint8
}

// observe adds a connected block to the timestamp maturity proof.
func (m *leaseMaturityTracker) observe(lockTime uint32, height int32,
	hash *chainhash.Hash, header *wire.BlockHeader) {

	if lockTime < txscript.LockTimeThreshold {
		return
	}

	validHeader := hash != nil && header != nil &&
		header.BlockHash() == *hash
	continuous := m.lockTime == lockTime &&
		m.hasLastHash && validHeader &&
		height == m.lastHeight+1 && header.PrevBlock == m.lastHash
	if !continuous {
		m.timestampBlocks = 0
	}
	m.lockTime = lockTime
	m.lastHeight = height

	if !validHeader {
		m.hasLastHash = false
		return
	}
	m.lastHash = *hash
	m.hasLastHash = true

	if header.Timestamp.Unix() <= int64(lockTime) {
		m.timestampBlocks = 0
		return
	}

	if m.timestampBlocks < leaseMaturityBlockCount {
		m.timestampBlocks++
	}
}

// ready reports whether a height or timestamp locktime is mature.
func (m *leaseMaturityTracker) ready(lockTime, height uint32) bool {
	if lockTime < txscript.LockTimeThreshold {
		return height >= lockTime
	}

	return m.lockTime == lockTime &&
		m.timestampBlocks >= leaseMaturityBlockCount
}

// breachLockTime returns the greatest absolute locktime in a breach output
// set.
func breachLockTime(outputs []breachedOutput) (uint32, bool) {
	var (
		lockTime uint32
		found    bool
	)
	for i := range outputs {
		candidate, ok := outputs[i].RequiredLockTime()
		if ok && (!found || candidate > lockTime) {
			lockTime = candidate
			found = true
		}
	}

	return lockTime, found
}

// hasLockedBreachOutput reports whether any breach output commits to an
// absolute transaction locktime.
func hasLockedBreachOutput(outputs []breachedOutput) bool {
	_, ok := breachLockTime(outputs)
	return ok
}

// hasImmediateBreachOutput reports whether any breach output can be swept
// without an absolute transaction locktime.
func hasImmediateBreachOutput(outputs []breachedOutput) bool {
	for i := range outputs {
		if _, ok := outputs[i].RequiredLockTime(); !ok {
			return true
		}
	}

	return false
}

// WitnessType returns the type of witness that must be generated to spend the
// breached output.
func (bo *breachedOutput) WitnessType() input.WitnessType {
	return bo.witnessType
}

// SignDesc returns the breached output's SignDescriptor, which is used during
// signing to compute the witness.
func (bo *breachedOutput) SignDesc() *input.SignDescriptor {
	return &bo.signDesc
}

// Preimage returns the preimage that was used to create the breached output.
func (bo *breachedOutput) Preimage() fn.Option[lntypes.Preimage] {
	return fn.None[lntypes.Preimage]()
}

// CraftInputScript computes a valid witness that allows us to spend from the
// breached output. It does so by first generating and memoizing the witness
// generation function, which parameterized primarily by the witness type and
// sign descriptor. The method then returns the witness computed by invoking
// this function on the first and subsequent calls.
func (bo *breachedOutput) CraftInputScript(signer input.Signer, txn *wire.MsgTx,
	hashCache *txscript.TxSigHashes,
	prevOutputFetcher txscript.PrevOutputFetcher,
	txinIdx int) (*input.Script, error) {

	// First, we ensure that the witness generation function has been
	// initialized for this breached output.
	signDesc := bo.SignDesc()
	signDesc.PrevOutputFetcher = prevOutputFetcher
	bo.witnessFunc = bo.witnessType.WitnessGenerator(signer, signDesc)

	// Now that we have ensured that the witness generation function has
	// been initialized, we can proceed to execute it and generate the
	// witness for this particular breached output.
	return bo.witnessFunc(txn, hashCache, txinIdx)
}

// BlocksToMaturity returns the relative timelock, as a number of blocks, that
// must be built on top of the confirmation height before the output can be
// spent.
func (bo *breachedOutput) BlocksToMaturity() uint32 {
	// If the output is a to_remote output we can claim, and it's of the
	// confirmed type (or is a taproot channel that always has the CSV 1),
	// we must wait one block before claiming it.
	switch bo.witnessType {
	case input.CommitmentToRemoteConfirmed,
		input.LeaseCommitmentToRemoteConfirmed,
		input.TaprootRemoteCommitSpend,
		input.TaprootRemoteCommitSpendFinal:

		return 1
	}

	// All other breached outputs have no CSV delay.
	return 0
}

// HeightHint returns the minimum height at which a confirmed spending tx can
// occur.
func (bo *breachedOutput) HeightHint() uint32 {
	return bo.confHeight
}

// UnconfParent returns information about a possibly unconfirmed parent tx.
func (bo *breachedOutput) UnconfParent() *input.TxInfo {
	return nil
}

// ResolutionBlob returns a special opaque blob to be used to sweep/resolve this
// input.
func (bo *breachedOutput) ResolutionBlob() fn.Option[tlv.Blob] {
	return bo.resolutionBlob
}

// Add compile-time constraint ensuring breachedOutput implements the Input
// interface.
var _ input.Input = (*breachedOutput)(nil)

// retributionInfo encapsulates all the data needed to sweep all the contested
// funds within a channel whose contract has been breached by the prior
// counterparty. This struct is used to create the justice transaction which
// spends all outputs of the commitment transaction into an output controlled
// by the wallet.
type retributionInfo struct {
	commitHash   chainhash.Hash
	chanPoint    wire.OutPoint
	chainHash    chainhash.Hash
	breachHeight uint32
	remoteDelay  uint32

	breachedOutputs []breachedOutput
}

// newRetributionInfo constructs a retributionInfo containing all the
// information required by the breach arbiter to recover funds from breached
// channels.  The information is primarily populated using the BreachRetribution
// delivered by the wallet when it detects a channel breach.
func newRetributionInfo(chanPoint *wire.OutPoint,
	breachInfo *lnwallet.BreachRetribution) *retributionInfo {

	// Determine the number of second layer HTLCs we will attempt to sweep.
	nHtlcs := len(breachInfo.HtlcRetributions)

	// Initialize a slice to hold the outputs we will attempt to sweep. The
	// maximum capacity of the slice is set to 2+nHtlcs to handle the case
	// where the local, remote, and all HTLCs are not dust outputs. HTLC
	// outputs provided by the wallet are expected to be non-dust, though
	// the commitment outputs are conditionally added depending on the
	// nil-ness of their sign descriptors.
	breachedOutputs := make([]breachedOutput, 0, nHtlcs+2)

	isTaproot := func() bool {
		if breachInfo.LocalOutputSignDesc != nil {
			return txscript.IsPayToTaproot(
				breachInfo.LocalOutputSignDesc.Output.PkScript,
			)
		}

		return txscript.IsPayToTaproot(
			breachInfo.RemoteOutputSignDesc.Output.PkScript,
		)
	}()

	// First, record the breach information for the local channel point if
	// it is not considered dust, which is signaled by a non-nil sign
	// descriptor. Here we use CommitmentNoDelay (or
	// CommitmentNoDelayTweakless for newer commitments) since this output
	// belongs to us and has no time-based constraints on spending. For
	// taproot channels, this is a normal spend from our output on the
	// commitment of the remote party.
	if breachInfo.LocalOutputSignDesc != nil {
		var witnessType input.StandardWitnessType
		switch {
		// Check the final channel type before the generic taproot case,
		// since the pkScript check below is true for both variants.
		case breachInfo.ChanType.IsTaprootFinal():
			witnessType = input.TaprootRemoteCommitSpendFinal

		case isTaproot:
			witnessType = input.TaprootRemoteCommitSpend

		case !isTaproot &&
			breachInfo.LocalOutputSignDesc.SingleTweak == nil:

			witnessType = input.CommitSpendNoDelayTweakless

		case !isTaproot:
			witnessType = input.CommitmentNoDelay
		}

		// If the local delay is non-zero, it means this output is of
		// the confirmed to_remote type.
		if !isTaproot && breachInfo.LocalDelay != 0 {
			witnessType = input.CommitmentToRemoteConfirmed
		}

		localOutput := makeBreachedOutput(
			&breachInfo.LocalOutpoint,
			witnessType,
			// No second level script as this is a commitment
			// output.
			nil,
			breachInfo.LocalOutputSignDesc,
			breachInfo.BreachHeight,
			breachInfo.LocalResolutionBlob,
		)

		breachedOutputs = append(breachedOutputs, localOutput)
	}

	// Second, record the same information regarding the remote outpoint,
	// again if it is not dust, which belongs to the party who tried to
	// steal our money! Here we set witnessType of the breachedOutput to
	// CommitmentRevoke, since we will be using a revoke key, withdrawing
	// the funds from the commitment transaction immediately.
	if breachInfo.RemoteOutputSignDesc != nil {
		var witType input.StandardWitnessType
		switch {
		case breachInfo.ChanType.IsTaprootFinal():
			witType = input.TaprootCommitmentRevokeFinal

		case isTaproot:
			witType = input.TaprootCommitmentRevoke

		default:
			witType = input.CommitmentRevoke
		}

		remoteOutput := makeBreachedOutput(
			&breachInfo.RemoteOutpoint,
			witType,
			// No second level script as this is a commitment
			// output.
			nil,
			breachInfo.RemoteOutputSignDesc,
			breachInfo.BreachHeight,
			breachInfo.RemoteResolutionBlob,
		)

		breachedOutputs = append(breachedOutputs, remoteOutput)
	}

	// Lastly, for each of the breached HTLC outputs, record each as a
	// breached output with the appropriate witness type based on its
	// directionality.
	for i, breachedHtlc := range breachInfo.HtlcRetributions {
		// Defensively skip blank entries. A nil sign descriptor
		// output is an invariant violation, so we log it loudly
		// instead of silently continuing.
		if breachedHtlc.SignDesc.Output == nil {
			brarLog.Warnf("Skipping blank HTLC retribution for "+
				"ChannelPoint(%v), index=%d", chanPoint, i)

			continue
		}

		// Using the breachedHtlc's incoming flag, determine the
		// appropriate witness type that needs to be generated in order
		// to sweep the HTLC output.
		var htlcWitnessType input.StandardWitnessType
		switch {
		case isTaproot && breachedHtlc.IsIncoming:
			htlcWitnessType = input.TaprootHtlcAcceptedRevoke

		case isTaproot && !breachedHtlc.IsIncoming:
			htlcWitnessType = input.TaprootHtlcOfferedRevoke

		case !isTaproot && breachedHtlc.IsIncoming:
			htlcWitnessType = input.HtlcAcceptedRevoke

		case !isTaproot && !breachedHtlc.IsIncoming:
			htlcWitnessType = input.HtlcOfferedRevoke
		}

		htlcOutput := makeBreachedOutput(
			&breachInfo.HtlcRetributions[i].OutPoint,
			htlcWitnessType,
			breachInfo.HtlcRetributions[i].SecondLevelWitnessScript,
			&breachInfo.HtlcRetributions[i].SignDesc,
			breachInfo.BreachHeight,
			breachInfo.HtlcRetributions[i].ResolutionBlob,
		)

		// For taproot outputs, we also need to hold onto the second
		// level tap tweak as well.
		//nolint:ll
		htlcOutput.secondLevelTapTweak = breachedHtlc.SecondLevelTapTweak

		breachedOutputs = append(breachedOutputs, htlcOutput)
	}

	return &retributionInfo{
		commitHash:      breachInfo.BreachTxHash,
		chainHash:       breachInfo.ChainHash,
		chanPoint:       *chanPoint,
		breachedOutputs: breachedOutputs,
		breachHeight:    breachInfo.BreachHeight,
		remoteDelay:     breachInfo.RemoteDelay,
	}
}

// justiceTxVariants is a struct that holds transactions which exacts "justice"
// by sweeping ALL the funds within the channel which we are now entitled to
// due to a breach of the channel's contract by the counterparty. There are
// five variants of justice transactions:
//
// 1. A tx that spends the absolute-time-locked lease output.
// 2. The "normal" justice tx that spends all immediately spendable outputs.
// 3. A tx that spends only the breached to_local output and to_remote output
// (can be nil if none of these exist).
// 4. A tx that spends all the breached commitment level HTLC outputs (can be
// nil if none of these exist or if all have been taken to the second level).
// 5. A set of txs that spend all the second-level HTLC outputs (can be empty if
// no HTLC second-level txs have been confirmed).
//
// The immediate variants let us split pinned HTLC outputs from the commitment
// outputs before their CSV locks expire. The locked variant prevents an
// absolute lease locktime from delaying those otherwise immediate claims.
type justiceTxVariants struct {
	spendLocked           *justiceTxCtx
	spendAll              *justiceTxCtx
	spendCommitOuts       *justiceTxCtx
	spendHTLCs            *justiceTxCtx
	spendSecondLevelHTLCs []*justiceTxCtx
}

// createJusticeTx creates transactions which exacts "justice" by sweeping ALL
// the funds within the channel which we are now entitled to due to a breach of
// the channel's contract by the counterparty. This function returns a *fully*
// signed transaction with the witness for each input fully in place.
func (b *BreachArbitrator) createJusticeTx(
	breachedOutputs []breachedOutput) (*justiceTxVariants, error) {

	sweepAddr := fn.None[lnwallet.AddrWithKey]()

	return b.createJusticeTxWithSweepAddr(breachedOutputs, &sweepAddr)
}

// createJusticeTxWithSweepAddr creates the justice variants while reusing one
// lazily derived wallet address. The breach worker keeps this cache across
// deferred retries so a persistent dust set cannot consume a new address on
// every block.
func (b *BreachArbitrator) createJusticeTxWithSweepAddr(
	breachedOutputs []breachedOutput,
	sweepAddr *fn.Option[lnwallet.AddrWithKey],
) (*justiceTxVariants, error) {

	// Use one fee rate for input selection and every justice variant. A
	// second estimate during construction could make an input uneconomical
	// after it had already been selected.
	feePerKw, err := b.cfg.Estimator.EstimateFeePerKW(
		justiceTxConfTarget,
	)
	if err != nil {
		return nil, err
	}

	groups := groupJusticeInputs(breachedOutputs)

	txs := &justiceTxVariants{}

	// Construct the locked sweep independently so an uneconomical immediate
	// sweep cannot prevent recovery of the lease output.
	var lockedErr error
	txs.spendLocked, lockedErr = b.createSweepTxWithSweepAddr(
		feePerKw, sweepAddr, groups.locked...,
	)
	if lockedErr != nil {
		brarLog.Errorf("could not create locked sweep: %v", lockedErr)
	}

	// For each group of inputs, create a tx that spends them.
	txs.spendAll, err = b.createSweepTxWithSweepAddr(
		feePerKw, sweepAddr, groups.all...,
	)
	if err != nil {
		if txs.spendLocked == nil {
			return nil, err
		}

		brarLog.Errorf("could not create immediate sweep: %v", err)
	}
	if txs.spendAll == nil && txs.spendLocked == nil && lockedErr != nil {
		return nil, lockedErr
	}

	txs.spendCommitOuts, err = b.createSweepTxWithSweepAddr(
		feePerKw, sweepAddr, groups.commit...,
	)
	if err != nil {
		brarLog.Errorf("could not create sweep tx for commitment "+
			"outputs: %v", err)
	}

	txs.spendHTLCs, err = b.createSweepTxWithSweepAddr(
		feePerKw, sweepAddr, groups.htlcs...,
	)
	if err != nil {
		brarLog.Errorf("could not create sweep tx for HTLC outputs: %v",
			err)
	}

	// TODO(roasbeef): only register one of them?

	secondLevelSweeps := make([]*justiceTxCtx, 0, len(groups.secondLevel))
	for _, input := range groups.secondLevel {
		sweepTx, err := b.createSweepTxWithSweepAddr(
			feePerKw, sweepAddr, input,
		)
		if err != nil {
			brarLog.Errorf("could not create sweep tx for "+
				"second-level HTLC output: %v", err)

			continue
		}

		if sweepTx != nil {
			secondLevelSweeps = append(secondLevelSweeps, sweepTx)
		}
	}
	txs.spendSecondLevelHTLCs = secondLevelSweeps

	return txs, nil
}

type justiceInputGroups struct {
	all         []input.Input
	commit      []input.Input
	htlcs       []input.Input
	secondLevel []input.Input
	locked      []input.Input
}

func groupJusticeInputs(breachedOutputs []breachedOutput) justiceInputGroups {
	var groups justiceInputGroups

	for i := range breachedOutputs {
		inp := &breachedOutputs[i]
		if _, ok := inp.RequiredLockTime(); ok {
			groups.locked = append(groups.locked, inp)
			continue
		}

		groups.all = append(groups.all, inp)

		switch inp.WitnessType() {
		case input.HtlcAcceptedRevoke, input.HtlcOfferedRevoke,
			input.TaprootHtlcAcceptedRevoke,
			input.TaprootHtlcOfferedRevoke:

			groups.htlcs = append(groups.htlcs, inp)

		case input.HtlcSecondLevelRevoke,
			input.TaprootHtlcSecondLevelRevoke:

			groups.secondLevel = append(groups.secondLevel, inp)

		default:
			groups.commit = append(groups.commit, inp)
		}
	}

	return groups
}

func isRevokedCommitOutput(inp input.Input) bool {
	switch inp.WitnessType() {
	case input.CommitmentRevoke, input.TaprootCommitmentRevoke,
		input.TaprootCommitmentRevokeFinal:

		return true

	default:
		return false
	}
}

func justiceClaimDeadline(confHeight, remoteDelay uint32) uint32 {
	if remoteDelay <= justiceDeadlineMargin {
		return confHeight
	}

	delta := remoteDelay - justiceDeadlineMargin
	if delta > ^uint32(0)-confHeight {
		return ^uint32(0)
	}

	return confHeight + delta
}

func justiceBudget(cfg BudgetConfig, inp input.Input) btcutil.Amount {
	value := btcutil.Amount(inp.SignDesc().Output.Value)

	return calculateBudget(
		value, cfg.DeadlineHTLCRatio, cfg.DeadlineHTLC,
	)
}

func maxJusticeFeeRate(budget btcutil.Amount, weight lntypes.WeightUnit,
	configuredMax chainfee.SatPerKWeight) chainfee.SatPerKWeight {

	if budget <= 0 || weight <= 0 {
		return 0
	}

	maxRate := chainfee.SatPerKWeight(
		int64(budget) * 1000 / int64(weight),
	)
	if configuredMax == 0 {
		configuredMax = sweep.DefaultMaxFeeRate.FeePerKWeight()
	}
	if maxRate > configuredMax {
		return configuredMax
	}

	return maxRate
}

func feeRateForFee(fee btcutil.Amount,
	weight lntypes.WeightUnit) chainfee.SatPerKWeight {

	if fee <= 0 || weight <= 0 {
		return 0
	}

	return chainfee.SatPerKWeight(
		(int64(fee)*1000 + int64(weight) - 1) / int64(weight),
	)
}

func (b *BreachArbitrator) replacementFeeFloor(conflictFee btcutil.Amount,
	weight lntypes.WeightUnit) btcutil.Amount {

	if conflictFee == 0 {
		return 0
	}

	relayRate := b.cfg.Estimator.RelayFeePerKW()
	if relayRate < chainfee.FeePerKwFloor {
		relayRate = chainfee.FeePerKwFloor
	}

	return conflictFee + relayRate.FeeForWeightRoundUp(weight)
}

func (b *BreachArbitrator) justiceFeeRate(confHeight, currentHeight,
	remoteDelay uint32, budget btcutil.Amount, weight lntypes.WeightUnit,
	conflictFee btcutil.Amount) (chainfee.SatPerKWeight, error) {

	maxRate := maxJusticeFeeRate(budget, weight, b.cfg.MaxFeeRate)
	if maxRate == 0 {
		return 0, nil
	}

	startRate, err := b.cfg.Estimator.EstimateFeePerKW(
		justiceTxConfTarget,
	)
	if err != nil {
		return 0, err
	}

	if startRate >= maxRate {
		return maxRate, nil
	}

	deadline := justiceClaimDeadline(confHeight, remoteDelay)
	fullTarget := deadline - confHeight
	if deadline <= confHeight {
		fullTarget = 1
	}
	remaining := deadline - currentHeight
	if deadline <= currentHeight {
		remaining = 1
	}

	feeFunction, err := sweep.NewLinearFeeFunction(
		maxRate, fullTarget, b.cfg.Estimator, fn.Some(startRate),
	)
	if errors.Is(err, sweep.ErrZeroFeeRateDelta) {
		return maxRate, nil
	}
	if err != nil {
		return 0, err
	}

	_, err = feeFunction.IncreaseFeeRate(remaining)
	if err != nil {
		return 0, err
	}

	feeRate := feeFunction.FeeRate()
	replacementRate := feeRateForFee(
		b.replacementFeeFloor(conflictFee, weight), weight,
	)
	if replacementRate > feeRate {
		feeRate = replacementRate
	}
	if feeRate > maxRate {
		feeRate = maxRate
	}

	return feeRate, nil
}

func (b *BreachArbitrator) createBudgetedJusticeTx(
	feeRate chainfee.SatPerKWeight, budget, conflictFee btcutil.Amount,
	sweepAddr *fn.Option[lnwallet.AddrWithKey],
	inputs ...input.Input) (*justiceTxCtx, bool, error) {

	if feeRate == 0 {
		return nil, false, nil
	}
	bounds := func(tx *justiceTxCtx) (btcutil.Amount, btcutil.Amount) {
		actualWeight := lntypes.WeightUnit(
			blockchain.GetTransactionWeight(
				btcutil.NewTx(tx.justiceTx),
			),
		)
		maxRate := b.cfg.MaxFeeRate
		if maxRate == 0 {
			maxRate = sweep.DefaultMaxFeeRate.FeePerKWeight()
		}
		feeCap := maxRate.FeeForWeight(actualWeight)
		if budget < feeCap {
			feeCap = budget
		}
		feeFloor := b.replacementFeeFloor(conflictFee, actualWeight)

		return feeFloor, feeCap
	}

	var bounded *justiceTxCtx
	lowRate := chainfee.FeePerKwFloor
	highRate := feeRate
	for lowRate <= highRate {
		tx, err := b.createSweepTxWithSweepAddr(
			feeRate, sweepAddr, inputs...,
		)
		if err != nil {
			return bounded, false, err
		}
		if tx == nil {
			highRate = feeRate - 1
		} else {
			feeFloor, feeCap := bounds(tx)
			if tx.fee > feeCap {
				highRate = feeRate - 1
			} else {
				if bounded == nil || tx.fee > bounded.fee {
					bounded = tx
				}
				if tx.fee >= feeFloor {
					return tx, true, nil
				}
				lowRate = feeRate + 1
			}
		}

		if lowRate > highRate {
			break
		}
		feeRate = lowRate + (highRate-lowRate)/2
	}

	return bounded, false, nil
}

type justiceFeeRecord struct {
	baseline btcutil.Amount
	conflict btcutil.Amount
}

func seedJusticeFeeRecords(tx *justiceTxCtx,
	feeRecords map[wire.OutPoint]justiceFeeRecord) {

	if tx == nil {
		return
	}

	for _, inp := range tx.inputs {
		switch inp.WitnessType() {
		case input.CommitmentRevoke, input.TaprootCommitmentRevoke,
			input.TaprootCommitmentRevokeFinal,
			input.HtlcSecondLevelRevoke,
			input.TaprootHtlcSecondLevelRevoke:

			record := feeRecords[inp.OutPoint()]
			if record.baseline == 0 {
				record.baseline = tx.fee
			}
			if tx.fee > record.conflict {
				record.conflict = tx.fee
			}
			feeRecords[inp.OutPoint()] = record
		}
	}
}

func mergeSecondLevelJusticeTxs(cached,
	replacements []*justiceTxCtx) []*justiceTxCtx {

	merged := append([]*justiceTxCtx(nil), cached...)
	indices := make(map[wire.OutPoint]int, len(cached))
	for i, tx := range cached {
		indices[tx.inputs[0].OutPoint()] = i
	}

	for _, tx := range replacements {
		index, ok := indices[tx.inputs[0].OutPoint()]
		if !ok {
			indices[tx.inputs[0].OutPoint()] = len(merged)
			merged = append(merged, tx)
			continue
		}

		if tx.fee > merged[index].fee {
			merged[index] = tx
		}
	}

	return merged
}

func (b *BreachArbitrator) createDeadlineJusticeTxs(
	breachInfo *retributionInfo,
	sweepAddr *fn.Option[lnwallet.AddrWithKey], currentHeight,
	remoteDelay uint32,
	feeRecords map[wire.OutPoint]justiceFeeRecord) *justiceTxVariants {

	groups := groupJusticeInputs(breachInfo.breachedOutputs)
	txs := &justiceTxVariants{}

	var revokedInput input.Input
	for _, inp := range groups.commit {
		if isRevokedCommitOutput(inp) {
			revokedInput = inp
			break
		}
	}

	if revokedInput != nil {
		key := revokedInput.OutPoint()
		record := feeRecords[key]
		_, weight := selectJusticeInputs(0, groups.commit...)
		budget := justiceBudget(b.cfg.Budget, revokedInput) +
			record.baseline
		feeRate, err := b.justiceFeeRate(
			breachInfo.breachHeight, currentHeight,
			remoteDelay, budget, weight, record.conflict,
		)
		if err != nil {
			brarLog.Warnf("Unable to price commitment justice "+
				"replacement: %v", err)
		} else {
			tx, replaces, err := b.createBudgetedJusticeTx(
				feeRate, budget, record.conflict, sweepAddr,
				groups.commit...,
			)
			txs.spendCommitOuts = tx
			if err != nil {
				brarLog.Warnf("Unable to create commitment "+
					"justice "+
					"replacement: %v", err)
			} else if replaces {
				record.conflict = txs.spendCommitOuts.fee
				feeRecords[key] = record
			}
		}
	}

	for _, inp := range groups.secondLevel {
		key := inp.OutPoint()
		record := feeRecords[key]
		_, weight := selectJusticeInputs(0, inp)
		budget := justiceBudget(b.cfg.Budget, inp) + record.baseline
		feeRate, err := b.justiceFeeRate(
			inp.HeightHint(), currentHeight, remoteDelay, budget,
			weight, record.conflict,
		)
		if err != nil {
			brarLog.Warnf("Unable to price second-level justice "+
				"replacement for %v: %v", key, err)
			continue
		}

		tx, replaces, err := b.createBudgetedJusticeTx(
			feeRate, budget, record.conflict, sweepAddr, inp,
		)
		if err != nil {
			brarLog.Warnf("Unable to create second-level justice "+
				"replacement for %v: %v", key, err)
		}
		if tx == nil {
			continue
		}

		if err == nil && replaces {
			record.conflict = tx.fee
			feeRecords[key] = record
		}
		txs.spendSecondLevelHTLCs = append(
			txs.spendSecondLevelHTLCs, tx,
		)
	}

	return txs
}

// justiceTxCtx contains the justice transaction along with other related meta
// data.
type justiceTxCtx struct {
	justiceTx *wire.MsgTx

	sweepAddr lnwallet.AddrWithKey

	extraTxOut fn.Option[sweep.SweepOutput]

	fee btcutil.Amount

	inputs []input.Input
}

// publishJusticeTx notifies the auxiliary sweeper about the exact candidate
// before publishing it. This applies to aggregate, split, and reconsidered
// justice transactions.
func (b *BreachArbitrator) publishJusticeTx(tx *justiceTxCtx,
	label string) error {

	if tx == nil {
		return nil
	}

	err := fn.MapOptionZ(
		b.cfg.AuxSweeper, func(aux sweep.AuxSweeper) error {
			bumpReq := sweep.BumpRequest{
				Inputs:          tx.inputs,
				DeliveryAddress: tx.sweepAddr,
				ExtraTxOut:      tx.extraTxOut,
			}

			return aux.NotifyBroadcast(
				&bumpReq, tx.justiceTx, tx.fee, nil,
			)
		},
	)
	if err != nil {
		return fmt.Errorf("notify auxiliary sweeper: %w", err)
	}

	return b.cfg.PublishTransaction(tx.justiceTx, label)
}

// createSweepTx creates a tx that sweeps the passed inputs back to our wallet.
func (b *BreachArbitrator) createSweepTx(feePerKw chainfee.SatPerKWeight,
	inputs ...input.Input) (*justiceTxCtx, error) {

	sweepAddr := fn.None[lnwallet.AddrWithKey]()

	return b.createSweepTxWithSweepAddr(
		feePerKw, &sweepAddr, inputs...,
	)
}

func (b *BreachArbitrator) createSweepTxWithSweepAddr(
	feePerKw chainfee.SatPerKWeight,
	sweepAddr *fn.Option[lnwallet.AddrWithKey],
	inputs ...input.Input) (*justiceTxCtx, error) {

	if len(inputs) == 0 {
		return nil, nil
	}

	spendableOutputs, txWeight := selectJusticeInputs(feePerKw, inputs...)
	if len(spendableOutputs) == 0 {
		return nil, nil
	}

	return b.sweepSpendableOutputsTxn(
		txWeight, feePerKw, sweepAddr, spendableOutputs...,
	)
}

// selectJusticeInputs selects the inputs whose value exceeds their full
// marginal fee and returns the resulting transaction weight. Commitment and
// custom outputs are retained because their urgency or asset value is not
// expressed by the same Bitcoin-only economic test.
func selectJusticeInputs(feePerKw chainfee.SatPerKWeight,
	inputs ...input.Input) ([]input.Input, lntypes.WeightUnit) {

	spendableOutputs := make([]input.Input, 0, len(inputs))
	var (
		weightEstimate     input.TxWeightEstimator
		selectedInputCount int
	)

	// The justice transaction we construct will be a segwit transaction
	// that pays to a p2tr output. Components such as the version,
	// nLockTime, and output are already included in the TxWeightEstimator.
	weightEstimate.AddP2TROutput()

	// Next, we iterate over the breached outputs contained in the
	// retribution info.  For each, we switch over the witness type such
	// that we contribute the appropriate weight for each input and
	// witness, finally adding to our list of spendable outputs.
	for i := range inputs {
		// Grab locally scoped reference to breached output.
		inp := inputs[i]

		// Build a trial estimator so the marginal weight includes the
		// input's non-witness bytes and any CompactSize transition.
		trialEstimate := weightEstimate
		err := addJusticeInputWeight(&trialEstimate, inp)
		if err != nil {
			brarLog.Warnf("could not determine input weight for "+
				"breached output in retribution info: %v", err)

			continue
		}

		// Only sweep an ordinary revoked HTLC if it recovers more than
		// the fee for its full marginal weight. This applies to direct
		// and converted second-level claims. Custom outputs are
		// retained because their Bitcoin amount does not express the
		// value carried
		// by their resolution blob.
		switch inp.WitnessType() {
		case input.HtlcAcceptedRevoke, input.HtlcOfferedRevoke,
			input.TaprootHtlcAcceptedRevoke,
			input.TaprootHtlcOfferedRevoke,
			input.HtlcSecondLevelRevoke,
			input.TaprootHtlcSecondLevelRevoke:

			marginalWeight := trialEstimate.Weight() -
				weightEstimate.Weight()

			// The SegWit marker and flag are a fixed transaction
			// cost. Do not charge them to every candidate tried
			// from an empty set; the final affordability check
			// includes them
			// once if any input is selected.
			if selectedInputCount == 0 {
				marginalWeight -= input.WitnessHeaderSize
			}

			marginalFee := feePerKw.FeeForWeight(marginalWeight)
			value := btcutil.Amount(inp.SignDesc().Output.Value)
			if inp.ResolutionBlob().IsNone() &&
				value <= marginalFee {

				brarLog.Infof(
					"Deferring uneconomical breached "+
						"HTLC output %v: value=%v, "+
						"marginal_fee=%v, "+
						"marginal_weight=%v",
					inp.OutPoint(),
					value,
					marginalFee,
					marginalWeight,
				)

				continue
			}
		}

		weightEstimate = trialEstimate
		selectedInputCount++

		// Finally, append this input to our list of spendable outputs.
		spendableOutputs = append(spendableOutputs, inp)
	}

	return spendableOutputs, weightEstimate.Weight()
}

// addJusticeInputWeight adds an upper-bound weight for a justice input. Legacy
// penalty witness scripts vary across anchor and lease channel types, so their
// actual script length must replace the fixed non-anchor witness constants.
func addJusticeInputWeight(weightEstimate *input.TxWeightEstimator,
	inp input.Input) error {

	const (
		maxSignatureWithHashType = 73
		compressedPubKeySize     = 33
	)

	witnessScriptSize := len(inp.SignDesc().WitnessScript)
	var witnessSize int
	switch inp.WitnessType() {
	case input.HtlcAcceptedRevoke, input.HtlcOfferedRevoke:
		witnessSize = wire.VarIntSerializeSize(3) +
			wire.VarIntSerializeSize(maxSignatureWithHashType) +
			maxSignatureWithHashType +
			wire.VarIntSerializeSize(compressedPubKeySize) +
			compressedPubKeySize +
			wire.VarIntSerializeSize(uint64(witnessScriptSize)) +
			witnessScriptSize

	case input.CommitmentRevoke, input.HtlcSecondLevelRevoke:
		witnessSize = wire.VarIntSerializeSize(3) +
			wire.VarIntSerializeSize(maxSignatureWithHashType) +
			maxSignatureWithHashType +
			wire.VarIntSerializeSize(1) + 1 +
			wire.VarIntSerializeSize(uint64(witnessScriptSize)) +
			witnessScriptSize

	default:
		return inp.WitnessType().AddWeightEstimation(weightEstimate)
	}

	weightEstimate.AddWitnessInput(lntypes.WeightUnit(witnessSize))

	return nil
}

// sweepSpendableOutputsTxn creates a signed transaction from a sequence of
// spendable outputs by sweeping the funds into a single p2wkh output.
func (b *BreachArbitrator) sweepSpendableOutputsTxn(
	txWeight lntypes.WeightUnit, feePerKw chainfee.SatPerKWeight,
	sweepAddr *fn.Option[lnwallet.AddrWithKey],
	inputs ...input.Input) (*justiceTxCtx, error) {

	// Compute the total amount contained in the inputs.
	var totalAmt btcutil.Amount
	for _, inp := range inputs {
		totalAmt += btcutil.Amount(inp.SignDesc().Output.Value)
	}

	txFee := feePerKw.FeeForWeight(txWeight)

	// The production sweep generator always derives a P2TR address. Avoid
	// deriving and discarding a new wallet address on every block when a
	// regular sweep cannot produce a non-dust output at this fee rate.
	if b.cfg.AuxSweeper.IsNone() {
		dustLimit := lnwallet.DustLimitForSize(input.P2TRSize)
		if totalAmt-txFee < dustLimit {
			brarLog.Infof(
				"Deferring justice inputs with dust sweep "+
					"output: amount=%v, dust_limit=%v",
				totalAmt-txFee,
				dustLimit,
			)

			return nil, nil
		}
	}

	// Obtain a new public key script from the wallet once the transaction
	// can create an output. Custom-channel inputs need the address even
	// when their regular Bitcoin remainder is dust, because the auxiliary
	// sweeper
	// derives its required output from it.
	// TODO(roasbeef): possibly create many outputs to minimize change in
	// the future?
	pkScript, err := sweepAddr.UnwrapOrFuncErr(func() (
		lnwallet.AddrWithKey, error) {

		return b.cfg.GenSweepScript().Unpack()
	})
	if err != nil {
		return nil, err
	}
	if sweepAddr.IsNone() {
		*sweepAddr = fn.Some(pkScript)
	}

	// At this point, we'll check to see if we have any extra outputs to
	// add from the aux sweeper.
	extraChangeOut := fn.MapOptionZ(
		b.cfg.AuxSweeper,
		func(aux sweep.AuxSweeper) fn.Result[sweep.SweepOutput] {
			return aux.DeriveSweepAddr(inputs, pkScript)
		},
	)
	if err := extraChangeOut.Err(); err != nil {
		return nil, err
	}

	// Calculate the regular sweep amount after reserving the auxiliary
	// output, if one was derived. The auxiliary output is required to
	// preserve any custom-channel principal carried by these inputs.
	extraTxOut := fn.None[sweep.SweepOutput]()
	if b.cfg.AuxSweeper.IsSome() {
		extraTxOut = extraChangeOut.OkToSome()
	}

	// The selector accounts only for the regular P2TR sweep output. Once
	// the provider returns an exact auxiliary output, add its serialized
	// weight and calculate the fee for the transaction that can actually be
	// constructed.
	extraTxOut.WhenSome(func(o sweep.SweepOutput) {
		txWeight += lntypes.WeightUnit(
			o.TxOut.SerializeSize() * blockchain.WitnessScaleFactor,
		)
	})
	txFee = feePerKw.FeeForWeight(txWeight)

	sweepAmt := int64(totalAmt - txFee)
	var extraValue btcutil.Amount
	extraTxOut.WhenSome(func(o sweep.SweepOutput) {
		extraValue = btcutil.Amount(o.Value)
		sweepAmt -= o.Value
	})

	// A fee spike can leave an otherwise selected HTLC set unable to fund
	// its fixed transaction cost. An auxiliary-only transaction can still
	// be affordable because it omits the regular P2TR output. Evaluate that
	// exact shape before deferring the inputs.
	if sweepAmt < 0 {
		if extraTxOut.IsSome() {
			regularOutputWeight := lntypes.WeightUnit(
				input.P2TROutputSize *
					blockchain.WitnessScaleFactor,
			)
			auxOnlyFee := feePerKw.FeeForWeight(
				txWeight - regularOutputWeight,
			)
			availableFee := totalAmt - extraValue
			if availableFee >= auxOnlyFee {
				txFee = availableFee
				sweepAmt = 0
			}
		}

		if sweepAmt < 0 {
			brarLog.Infof(
				"Deferring justice inputs with insufficient "+
					"value: input_sum=%v, fee=%v, "+
					"auxiliary_value=%v",
				totalAmt,
				txFee,
				extraValue,
			)

			return nil, nil
		}
	}

	// With the fee calculated, we can now create the transaction using the
	// information gathered above and the provided retribution information.
	txn := wire.NewMsgTx(2)

	// First, we'll add the extra sweep output if it exists, subtracting the
	// amount from the sweep amt.
	extraTxOut.WhenSome(func(o sweep.SweepOutput) {
		txn.AddTxOut(&o.TxOut)
	})

	// Next, add the output to which our funds will be deposited when it is
	// economical. Without an auxiliary output, a dust remainder would
	// produce a transaction with no standard output, so defer the inputs.
	// With an auxiliary output, preserve it and add the dust remainder to
	// the transaction fee.
	sweepOut := &wire.TxOut{
		PkScript: pkScript.DeliveryAddress,
		Value:    sweepAmt,
	}
	dustLimit := lnwallet.DustLimitForSize(len(sweepOut.PkScript))
	switch {
	case btcutil.Amount(sweepAmt) < dustLimit && extraTxOut.IsNone():
		brarLog.Infof(
			"Deferring justice inputs with dust sweep output: "+
				"amount=%v, dust_limit=%v",
			sweepAmt,
			dustLimit,
		)

		return nil, nil

	case btcutil.Amount(sweepAmt) < dustLimit:
		txFee += btcutil.Amount(sweepAmt)

	default:
		txn.AddTxOut(sweepOut)
	}

	// TODO(roasbeef): add other output change modify sweep amt

	// Next, we add all of the spendable outputs as inputs to the
	// transaction.
	for _, inp := range inputs {
		txn.AddTxIn(&wire.TxIn{
			PreviousOutPoint: inp.OutPoint(),
			Sequence:         inp.BlocksToMaturity(),
		})
		if lockTime, ok := inp.RequiredLockTime(); ok &&
			lockTime > txn.LockTime {

			txn.LockTime = lockTime
		}
	}

	// Before signing the transaction, check to ensure that it meets some
	// basic validity requirements.
	btx := btcutil.NewTx(txn)
	if err := blockchain.CheckTransactionSanity(btx); err != nil {
		return nil, err
	}

	// Create a sighash cache to improve the performance of hashing and
	// signing SigHashAll inputs.
	prevOutputFetcher, err := input.MultiPrevOutFetcher(inputs)
	if err != nil {
		return nil, err
	}
	hashCache := txscript.NewTxSigHashes(txn, prevOutputFetcher)

	// Create a closure that encapsulates the process of initializing a
	// particular output's witness generation function, computing the
	// witness, and attaching it to the transaction. This function accepts
	// an integer index representing the intended txin index, and the
	// breached output from which it will spend.
	addWitness := func(idx int, so input.Input) error {
		// First, we construct a valid witness for this outpoint and
		// transaction using the SpendableOutput's witness generation
		// function.
		inputScript, err := so.CraftInputScript(
			b.cfg.Signer, txn, hashCache, prevOutputFetcher, idx,
		)
		if err != nil {
			return err
		}

		// Then, we add the witness to the transaction at the
		// appropriate txin index.
		txn.TxIn[idx].Witness = inputScript.Witness

		return nil
	}

	// Finally, generate a witness for each output and attach it to the
	// transaction.
	for i, inp := range inputs {
		if err := addWitness(i, inp); err != nil {
			return nil, err
		}
	}

	return &justiceTxCtx{
		justiceTx:  txn,
		sweepAddr:  pkScript,
		extraTxOut: extraTxOut,
		fee:        txFee,
		inputs:     inputs,
	}, nil
}

// RetributionStore handles persistence of retribution states to disk and is
// backed by a boltdb bucket. The primary responsibility of the retribution
// store is to ensure that we can recover from a restart in the middle of a
// breached contract retribution.
type RetributionStore struct {
	db kvdb.Backend
}

// NewRetributionStore creates a new instance of a RetributionStore.
func NewRetributionStore(db kvdb.Backend) *RetributionStore {
	return &RetributionStore{
		db: db,
	}
}

// taprootBriefcaseFromRetInfo creates a taprootBriefcase from a retribution
// info struct. This stores all the tap tweak information we need to inrder to
// be able to hadnel breaches after a restart.
func taprootBriefcaseFromRetInfo(retInfo *retributionInfo) *taprootBriefcase {
	tapCase := newTaprootBriefcase()

	for _, bo := range retInfo.breachedOutputs {
		switch bo.WitnessType() {
		// For spending from our commitment output on the remote
		// commitment, we'll need to stash the control block.
		case input.TaprootRemoteCommitSpend,
			input.TaprootRemoteCommitSpendFinal:

			//nolint:ll
			tapCase.CtrlBlocks.Val.CommitSweepCtrlBlock = bo.signDesc.ControlBlock

			bo.resolutionBlob.WhenSome(func(blob tlv.Blob) {
				tapCase.SettledCommitBlob = tlv.SomeRecordT(
					tlv.NewPrimitiveRecord[tlv.TlvType2](
						blob,
					),
				)
			})

		// To spend the revoked output again, we'll store the same
		// control block value as above, but in a different place.
		case input.TaprootCommitmentRevoke,
			input.TaprootCommitmentRevokeFinal:

			//nolint:ll
			tapCase.CtrlBlocks.Val.RevokeSweepCtrlBlock = bo.signDesc.ControlBlock

			bo.resolutionBlob.WhenSome(func(blob tlv.Blob) {
				tapCase.BreachedCommitBlob = tlv.SomeRecordT(
					tlv.NewPrimitiveRecord[tlv.TlvType3](
						blob,
					),
				)
			})

		// For spending the HTLC outputs, we'll store the first and
		// second level tweak values.
		case input.TaprootHtlcAcceptedRevoke:
			fallthrough
		case input.TaprootHtlcOfferedRevoke:
			resID := newResolverID(bo.OutPoint())

			var firstLevelTweak [32]byte
			copy(firstLevelTweak[:], bo.signDesc.TapTweak)
			secondLevelTweak := bo.secondLevelTapTweak

			//nolint:ll
			tapCase.TapTweaks.Val.BreachedHtlcTweaks[resID] = firstLevelTweak

			//nolint:ll
			tapCase.TapTweaks.Val.BreachedSecondLevelHltcTweaks[resID] = secondLevelTweak
		}
	}

	return tapCase
}

// applyTaprootRetInfo attaches the taproot specific information in the tapCase
// to the passed retInfo struct.
func applyTaprootRetInfo(tapCase *taprootBriefcase,
	retInfo *retributionInfo) error {

	for i := range retInfo.breachedOutputs {
		bo := retInfo.breachedOutputs[i]

		switch bo.WitnessType() {
		// For spending from our commitment output on the remote
		// commitment, we'll apply the control block.
		case input.TaprootRemoteCommitSpend,
			input.TaprootRemoteCommitSpendFinal:

			//nolint:ll
			bo.signDesc.ControlBlock = tapCase.CtrlBlocks.Val.CommitSweepCtrlBlock

			tapCase.SettledCommitBlob.WhenSomeV(
				func(blob tlv.Blob) {
					bo.resolutionBlob = fn.Some(blob)
				},
			)

		// To spend the revoked output again, we'll apply the same
		// control block value as above, but to a different place.
		case input.TaprootCommitmentRevoke,
			input.TaprootCommitmentRevokeFinal:

			//nolint:ll
			bo.signDesc.ControlBlock = tapCase.CtrlBlocks.Val.RevokeSweepCtrlBlock

			tapCase.BreachedCommitBlob.WhenSomeV(
				func(blob tlv.Blob) {
					bo.resolutionBlob = fn.Some(blob)
				},
			)

		// For spending the HTLC outputs, we'll apply the first and
		// second level tweak values.
		case input.TaprootHtlcAcceptedRevoke:
			fallthrough
		case input.TaprootHtlcOfferedRevoke:
			resID := newResolverID(bo.OutPoint())

			//nolint:ll
			tap1, ok := tapCase.TapTweaks.Val.BreachedHtlcTweaks[resID]
			if !ok {
				return fmt.Errorf("unable to find taproot "+
					"tweak for: %v", bo.OutPoint())
			}
			bo.signDesc.TapTweak = tap1[:]

			//nolint:ll
			tap2, ok := tapCase.TapTweaks.Val.BreachedSecondLevelHltcTweaks[resID]
			if !ok {
				return fmt.Errorf("unable to find taproot "+
					"tweak for: %v", bo.OutPoint())
			}
			bo.secondLevelTapTweak = tap2
		}

		retInfo.breachedOutputs[i] = bo
	}

	return nil
}

// Add adds a retribution state to the RetributionStore, which is then persisted
// to disk.
func (rs *RetributionStore) Add(ret *retributionInfo) error {
	return kvdb.Update(rs.db, func(tx kvdb.RwTx) error {
		// If this is our first contract breach, the retributionBucket
		// won't exist, in which case, we just create a new bucket.
		retBucket, err := tx.CreateTopLevelBucket(retributionBucket)
		if err != nil {
			return err
		}
		tapRetBucket, err := tx.CreateTopLevelBucket(
			taprootRetributionBucket,
		)
		if err != nil {
			return err
		}

		var outBuf bytes.Buffer
		err = graphdb.WriteOutpoint(&outBuf, &ret.chanPoint)
		if err != nil {
			return err
		}

		var retBuf bytes.Buffer
		if err := ret.Encode(&retBuf); err != nil {
			return err
		}

		err = retBucket.Put(outBuf.Bytes(), retBuf.Bytes())
		if err != nil {
			return err
		}

		// If this isn't a taproot channel, then we can exit early here
		// as there's no extra data to write.
		switch {
		case len(ret.breachedOutputs) == 0:
			return nil

		case !txscript.IsPayToTaproot(
			ret.breachedOutputs[0].signDesc.Output.PkScript,
		):
			return nil
		}

		// We'll also map the ret info into the taproot storage
		// structure we need for taproot channels.
		var b bytes.Buffer
		tapRetcase := taprootBriefcaseFromRetInfo(ret)
		if err := tapRetcase.Encode(&b); err != nil {
			return err
		}

		return tapRetBucket.Put(outBuf.Bytes(), b.Bytes())
	}, func() {})
}

// IsBreached queries the retribution store to discern if this channel was
// previously breached. This is used when connecting to a peer to determine if
// it is safe to add a link to the htlcswitch, as we should never add a channel
// that has already been breached.
func (rs *RetributionStore) IsBreached(chanPoint *wire.OutPoint) (bool, error) {
	var found bool
	err := kvdb.View(rs.db, func(tx kvdb.RTx) error {
		retBucket := tx.ReadBucket(retributionBucket)
		if retBucket == nil {
			return nil
		}

		var chanBuf bytes.Buffer
		err := graphdb.WriteOutpoint(&chanBuf, chanPoint)
		if err != nil {
			return err
		}

		retInfo := retBucket.Get(chanBuf.Bytes())
		if retInfo != nil {
			found = true
		}

		return nil
	}, func() {
		found = false
	})

	return found, err
}

// Remove removes a retribution state and finalized justice transaction by
// channel point  from the retribution store.
func (rs *RetributionStore) Remove(chanPoint *wire.OutPoint) error {
	return kvdb.Update(rs.db, func(tx kvdb.RwTx) error {
		retBucket := tx.ReadWriteBucket(retributionBucket)
		tapRetBucket, err := tx.CreateTopLevelBucket(
			taprootRetributionBucket,
		)
		if err != nil {
			return err
		}

		// We return an error if the bucket is not already created,
		// since normal operation of the breach arbiter should never
		// try to remove a finalized retribution state that is not
		// already stored in the db.
		if retBucket == nil {
			return errors.New("unable to remove retribution " +
				"because the retribution bucket doesn't exist")
		}

		// Serialize the channel point we are intending to remove.
		var chanBuf bytes.Buffer
		err = graphdb.WriteOutpoint(&chanBuf, chanPoint)
		if err != nil {
			return err
		}
		chanBytes := chanBuf.Bytes()

		// Remove the persisted retribution info and finalized justice
		// transaction.
		if err := retBucket.Delete(chanBytes); err != nil {
			return err
		}

		return tapRetBucket.Delete(chanBytes)
	}, func() {})
}

// ForAll iterates through all stored retributions and executes the passed
// callback function on each retribution.
func (rs *RetributionStore) ForAll(cb func(*retributionInfo) error,
	reset func()) error {

	return kvdb.View(rs.db, func(tx kvdb.RTx) error {
		// If the bucket does not exist, then there are no pending
		// retributions.
		retBucket := tx.ReadBucket(retributionBucket)
		if retBucket == nil {
			return nil
		}
		tapRetBucket := tx.ReadBucket(
			taprootRetributionBucket,
		)

		// Otherwise, we fetch each serialized retribution info,
		// deserialize it, and execute the passed in callback function
		// on it.
		return retBucket.ForEach(func(k, retBytes []byte) error {
			ret := &retributionInfo{}
			err := ret.Decode(bytes.NewBuffer(retBytes))
			if err != nil {
				return err
			}

			tapInfoBytes := tapRetBucket.Get(k)
			if tapInfoBytes != nil {
				var tapCase taprootBriefcase
				err := tapCase.Decode(
					bytes.NewReader(tapInfoBytes),
				)
				if err != nil {
					return err
				}

				err = applyTaprootRetInfo(&tapCase, ret)
				if err != nil {
					return err
				}
			}

			return cb(ret)
		})
	}, reset)
}

// Encode serializes the retribution into the passed byte stream.
func (ret *retributionInfo) Encode(w io.Writer) error {
	var scratch [4]byte

	if _, err := w.Write(ret.commitHash[:]); err != nil {
		return err
	}

	if err := graphdb.WriteOutpoint(w, &ret.chanPoint); err != nil {
		return err
	}

	if _, err := w.Write(ret.chainHash[:]); err != nil {
		return err
	}

	binary.BigEndian.PutUint32(scratch[:], ret.breachHeight)
	if _, err := w.Write(scratch[:]); err != nil {
		return err
	}

	nOutputs := len(ret.breachedOutputs)
	if err := wire.WriteVarInt(w, 0, uint64(nOutputs)); err != nil {
		return err
	}

	for _, output := range ret.breachedOutputs {
		if err := output.Encode(w); err != nil {
			return err
		}
	}

	// The delay is a suffix so records written by older versions remain
	// readable. Older versions also ignore this suffix when reading a
	// record
	// written by this version. Zero identifies a legacy record because a
	// negotiated CSV delay cannot be zero.
	binary.BigEndian.PutUint32(scratch[:], ret.remoteDelay)
	_, err := w.Write(scratch[:])

	return err
}

// Decode deserializes a retribution from the passed byte stream.
func (ret *retributionInfo) Decode(r io.Reader) error {
	var scratch [32]byte

	if _, err := io.ReadFull(r, scratch[:]); err != nil {
		return err
	}
	hash, err := chainhash.NewHash(scratch[:])
	if err != nil {
		return err
	}
	ret.commitHash = *hash

	if err := graphdb.ReadOutpoint(r, &ret.chanPoint); err != nil {
		return err
	}

	if _, err := io.ReadFull(r, scratch[:]); err != nil {
		return err
	}
	chainHash, err := chainhash.NewHash(scratch[:])
	if err != nil {
		return err
	}
	ret.chainHash = *chainHash

	if _, err := io.ReadFull(r, scratch[:4]); err != nil {
		return err
	}
	ret.breachHeight = binary.BigEndian.Uint32(scratch[:4])

	nOutputsU64, err := wire.ReadVarInt(r, 0)
	if err != nil {
		return err
	}
	nOutputs := int(nOutputsU64)

	ret.breachedOutputs = make([]breachedOutput, nOutputs)
	for i := range ret.breachedOutputs {
		if err := ret.breachedOutputs[i].Decode(r); err != nil {
			return err
		}
	}

	_, err = io.ReadFull(r, scratch[:4])
	if errors.Is(err, io.EOF) {
		ret.remoteDelay = 0
		return nil
	}
	if err != nil {
		return err
	}
	ret.remoteDelay = binary.BigEndian.Uint32(scratch[:4])

	return nil
}

// Encode serializes a breachedOutput into the passed byte stream.
func (bo *breachedOutput) Encode(w io.Writer) error {
	var scratch [8]byte

	binary.BigEndian.PutUint64(scratch[:8], uint64(bo.amt))
	if _, err := w.Write(scratch[:8]); err != nil {
		return err
	}

	if err := graphdb.WriteOutpoint(w, &bo.outpoint); err != nil {
		return err
	}

	err := input.WriteSignDescriptor(w, &bo.signDesc)
	if err != nil {
		return err
	}

	err = wire.WriteVarBytes(w, 0, bo.secondLevelWitnessScript)
	if err != nil {
		return err
	}

	binary.BigEndian.PutUint16(scratch[:2], uint16(bo.witnessType))
	if _, err := w.Write(scratch[:2]); err != nil {
		return err
	}

	return nil
}

// Decode deserializes a breachedOutput from the passed byte stream.
func (bo *breachedOutput) Decode(r io.Reader) error {
	var scratch [8]byte

	if _, err := io.ReadFull(r, scratch[:8]); err != nil {
		return err
	}
	bo.amt = btcutil.Amount(binary.BigEndian.Uint64(scratch[:8]))

	if err := graphdb.ReadOutpoint(r, &bo.outpoint); err != nil {
		return err
	}

	if err := input.ReadSignDescriptor(r, &bo.signDesc); err != nil {
		return err
	}

	wScript, err := wire.ReadVarBytes(r, 0, 1000, "witness script")
	if err != nil {
		return err
	}
	bo.secondLevelWitnessScript = wScript

	if _, err := io.ReadFull(r, scratch[:2]); err != nil {
		return err
	}
	bo.witnessType = input.StandardWitnessType(
		binary.BigEndian.Uint16(scratch[:2]),
	)
	bo.recognizeLeaseOutput()

	return nil
}
