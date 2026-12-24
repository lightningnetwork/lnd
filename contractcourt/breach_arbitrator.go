package contractcourt

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"sync"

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
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/sweep"
	"github.com/lightningnetwork/lnd/tlv"
)

const (
	// justiceDeadlineMargin makes the fee curve reach its ceiling one block
	// before the revoked party's CSV path becomes valid.
	justiceDeadlineMargin = 1

	// legacyRemoteDelay is the fallback remote CSV delay used for persisted
	// retribution records created before remoteDelay was stored on disk.
	legacyRemoteDelay = 5

	// maxBreachRetryBackoff caps the exponential block backoff between
	// retries of non-hard-deadline breach sweep offers.
	maxBreachRetryBackoff = 16
)

var (
	// justiceDustLimit reserves enough value on a revoked sweep so the
	// wallet's P2TR change output stays above the dust limit rather than
	// allowing fee bidding to burn the entire output.
	justiceDustLimit = lnwallet.DustLimitForSize(input.P2TRSize)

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

	// errSecondLevelOutputNotFound is returned when the second-level
	// output of a breached aux channel HTLC cannot be located in the
	// transaction that took the HTLC to the second level.
	errSecondLevelOutputNotFound = errors.New("no unclaimed output " +
		"matching the expected second-level taproot pkScript")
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
	// which it detects a breach, ensuring no further activity will continue
	// across the link. The method accepts the link's channel point and a
	// close type to be included in the channel close summary.
	CloseLink func(*wire.OutPoint, ChannelCloseType)

	// DB provides access to the user's closed channels, allowing the breach
	// arbiter to determine how it should respond to channel closure.
	DB chanstate.ClosedChannelStore

	// Notifier provides a publish/subscribe interface for event driven
	// notifications regarding the confirmation of txids and output spends.
	Notifier chainntnfs.ChainNotifier

	// ContractBreaches is a channel where the BreachArbitrator will receive
	// notifications in the event of a contract breach being observed. A
	// ContractBreachEvent must be ACKed by the BreachArbitrator, such that
	// the sending subsystem knows that the event is properly handed off.
	ContractBreaches <-chan *ContractBreachEvent

	// Store is a persistent resource that maintains information regarding
	// breached channels. This is used in conjunction with DB to recover
	// from crashes, restarts, or other failures.
	Store RetributionStorer

	// Sweeper sweeps breached outputs back to the wallet with deadline fee
	// bumping, per-output budgets, and input isolation.
	Sweeper UtxoSweeper

	// Budget holds the existing sweeper fee budgets. Revoked outputs reuse
	// DeadlineHTLC capped by the dust floor, while to_remote reuses
	// ToLocal.
	Budget BudgetConfig

	// AuxResolver is an optional interface for resolving auxiliary
	// contract data. It is used to resolve the blob of a revoked HTLC of
	// an aux channel again once the HTLC was taken to the second level.
	AuxResolver fn.Option[lnwallet.AuxContractResolver]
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

	// Spawn the sweepRetribution tasks to monitor and resolve any breaches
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

		// Launch a new goroutine to finalize the channel retribution
		// after the breach transaction confirms.
		b.wg.Add(1)
		go b.sweepRetribution(confChan, &retInfo)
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

// waitForSpendEvent waits for any of the breached outputs to get spent and
// returns the spend details for those outputs, or nil if canceled or shutting
// down. The spendNtfns map caches registered spend subscriptions across calls,
// retry triggers re-registration of any outputs whose earlier RegisterSpendNtfn
// call failed without stalling already-registered waiters, and cancel lets the
// caller stop and join all waiter goroutines before mutating breachInfo or
// exiting.
func (b *BreachArbitrator) waitForSpendEvent(breachInfo *retributionInfo,
	spendNtfns map[wire.OutPoint]*chainntnfs.SpendEvent,
	retry, cancel <-chan struct{}) []spend {

	inputs := breachInfo.breachedOutputs

	// We create a channel the first goroutine that gets a spend event can
	// signal. We make it buffered in case multiple spend events come in at
	// the same time.
	anySpend := make(chan struct{}, len(inputs))

	// The allSpends channel will be used to pass spend events from all the
	// goroutines that detect a spend before they are signalled to exit.
	allSpends := make(chan spend, len(inputs))

	// exit will be used to signal the goroutines that they can exit.
	exit := make(chan struct{})
	var wg sync.WaitGroup

	// launched tracks which indices already have a live waiter goroutine so
	// retry passes only re-attempt missing registrations.
	launched := make([]bool, len(inputs))

	registerMissing := func() bool {
		for i := range inputs {
			if launched[i] {
				continue
			}

			breachedOutput := &inputs[i]

			brarLog.Infof("Checking spend from %v(%v) for "+
				"ChannelPoint(%v)", breachedOutput.witnessType,
				breachedOutput.outpoint, breachInfo.chanPoint)

			spendNtfn, ok := spendNtfns[breachedOutput.outpoint]
			if !ok {
				var err error
				spendNtfn, err = b.cfg.Notifier.
					RegisterSpendNtfn(
						&breachedOutput.outpoint,
						breachedOutput.signDesc.Output.
							PkScript,
						breachedOutput.HeightHint(),
					)
				if err != nil {
					brarLog.Errorf("Unable to check for "+
						"spentness of outpoint=%v: %v",
						breachedOutput.outpoint, err)

					select {
					case <-b.quit:
						return false
					case <-cancel:
						return false
					default:
						continue
					}
				}

				spendNtfns[breachedOutput.outpoint] = spendNtfn
			}

			launched[i] = true
			wg.Add(1)
			go func(index int, spendEv *chainntnfs.SpendEvent) {
				defer wg.Done()

				select {
				case sp, ok := <-spendEv.Spend:
					if !ok {
						return
					}

					brarLog.Infof("Detected spend on "+
						"%s(%v) by txid(%v) for "+
						"ChannelPoint(%v)",
						inputs[index].witnessType,
						inputs[index].outpoint,
						sp.SpenderTxHash,
						breachInfo.chanPoint)

					// Send the spend event before
					// signalling anySpend so the caller can
					// drain allSpends after wg.Wait()
					// completes.
					allSpends <- spend{index, sp}
					anySpend <- struct{}{}

				case <-exit:
					return
				case <-cancel:
					return
				case <-b.quit:
					return
				}
			}(i, spendNtfn)
		}

		return true
	}

	if !registerMissing() {
		close(exit)
		wg.Wait()

		return nil
	}

	// Wait for any output to be spent, retry of missing registrations on a
	// new block, cancellation, or arbiter shutdown.
	for {
		select {
		case <-anySpend:
			close(exit)
			wg.Wait()
			close(allSpends)

			var spends []spend
			for s := range allSpends {
				breachedOutput := &inputs[s.index]
				delete(spendNtfns, breachedOutput.outpoint)

				spends = append(spends, s)
			}

			return spends

		case <-retry:
			if !registerMissing() {
				close(exit)
				wg.Wait()

				return nil
			}

		case <-cancel:
			close(exit)
			wg.Wait()

			return nil

		case <-b.quit:
			close(exit)
			wg.Wait()

			return nil
		}
	}
}

// findSecondLevelOutputIndex searches the outputs of the transaction that took
// an HTLC of an aux channel to the second level for the one that carries the
// expected second-level script. The index of the spending input does not have
// to be the index of that output, as the transaction may carry further inputs
// that shift the two apart.
//
// Several HTLCs of one commitment can share a second-level script, as it only
// depends on keys, the CSV delay and the aux leaf. The script alone then does
// not tell their outputs apart, so outputs that already belong to another
// breached output (as reported by claimed) are skipped, and among the rest
// the output at the index of the spending input is preferred, which is where
// a second-level tx that pairs inputs with outputs puts it.
func findSecondLevelOutputIndex(bo *breachedOutput, spendingTx *wire.MsgTx,
	spenderInputIndex uint32,
	claimed func(wire.OutPoint) bool) (uint32, error) {

	isTaproot := txscript.IsPayToTaproot(bo.signDesc.Output.PkScript)
	if !isTaproot || bo.signDesc.DoubleTweak == nil {
		return 0, fmt.Errorf("cannot derive expected pkScript: " +
			"non-taproot or missing DoubleTweak")
	}

	// The second-level output is keyed by the revocation key, which we
	// derive from the revocation base point and the commitment secret,
	// tweaked with the second-level tap tweak.
	commitPoint := bo.signDesc.DoubleTweak.PubKey()
	revokeKey := input.DeriveRevocationPubkey(
		bo.signDesc.KeyDesc.PubKey, commitPoint,
	)
	expectedOutputKey := txscript.ComputeTaprootOutputKey(
		revokeKey, bo.secondLevelTapTweak[:],
	)
	expectedPkScript, err := input.PayToTaprootScript(expectedOutputKey)
	if err != nil {
		return 0, fmt.Errorf("unable to compute expected pkScript: %w",
			err)
	}

	// An output is a candidate if it carries the expected script and no
	// other breached output has been assigned to it yet.
	txHash := spendingTx.TxHash()
	isCandidate := func(idx uint32) bool {
		if int(idx) >= len(spendingTx.TxOut) {
			return false
		}

		txOut := spendingTx.TxOut[idx]
		if !bytes.Equal(txOut.PkScript, expectedPkScript) {
			return false
		}

		return !claimed(wire.OutPoint{Hash: txHash, Index: idx})
	}

	if isCandidate(spenderInputIndex) {
		return spenderInputIndex, nil
	}
	for i := range spendingTx.TxOut {
		if isCandidate(uint32(i)) {
			return uint32(i), nil
		}
	}

	brarLog.Warnf("Expected second-level pkScript %x (revokeKey=%x, "+
		"tapTweak=%x) not found among the unclaimed outputs of the "+
		"%d outputs of tx %s", expectedPkScript,
		revokeKey.SerializeCompressed(), bo.secondLevelTapTweak[:],
		len(spendingTx.TxOut), txHash)

	return 0, fmt.Errorf("%w in tx %s", errSecondLevelOutputNotFound,
		txHash)
}

// convertToSecondLevelRevoke takes a breached output, and a transaction that
// spends it to the second level, and mutates the breach output into one that
// is able to properly sweep that second level output. We'll use this function
// when we go to sweep a breached commitment transaction, but the cheating
// party has already attempted to take it to the second level.
//
// Everything is worked out first and only then committed to the breached
// output, so an error leaves the output exactly as it was. The only error is
// errSecondLevelOutputNotFound, returned when the second-level output of an
// aux channel HTLC cannot be located in the spending transaction.
func convertToSecondLevelRevoke(bo *breachedOutput, breachInfo *retributionInfo,
	spendDetails *chainntnfs.SpendDetail,
	auxResolver fn.Option[lnwallet.AuxContractResolver]) error {

	// In this case, we'll modify the witness type of this output to
	// actually prepare for a second level revoke.
	witnessType := input.HtlcSecondLevelRevoke
	if txscript.IsPayToTaproot(bo.signDesc.Output.PkScript) {
		witnessType = input.TaprootHtlcSecondLevelRevoke
	}

	// Next, we locate the second-level output in the spending
	// transaction. For a regular channel it sits at the index of the
	// spending input. The second-level transaction of an aux channel may
	// carry further inputs, so there the output is located by its script.
	//
	// The resolution request template is only populated for channels with
	// a tapscript root, and restored from the retribution store after a
	// restart, so a missing template tells us that this is not an aux
	// channel.
	spendingTx := spendDetails.SpendingTx
	isAuxChannel := bo.resolveReq != nil

	outputIndex := spendDetails.SpenderInputIndex
	if isAuxChannel {
		idx, err := findSecondLevelOutputIndex(
			bo, spendingTx, spendDetails.SpenderInputIndex,
			breachInfo.claimsOutpoint,
		)
		if err != nil {
			return err
		}
		outputIndex = idx
	}

	// The blob we hold was resolved for the output on the commitment,
	// which is spent now, so it must not be carried over to the
	// second-level output. We resolve the contract again, this time
	// against the second-level transaction. If the resolver fails, the
	// output is still converted and swept for its BTC value, just without
	// a blob: one HTLC the resolver cannot handle must not hold up the
	// claims of all the other outputs.
	resolutionBlob := bo.resolutionBlob
	if isAuxChannel {
		blob, err := reresolveAuxBlobForSecondLevel(
			bo, spendDetails, auxResolver,
		)
		if err != nil {
			brarLog.Errorf("Unable to re-resolve second-level "+
				"HTLC blob for %v of ChannelPoint(%v), "+
				"sweeping it without aux resolution: %v",
				bo.outpoint, breachInfo.chanPoint, err)
		}
		resolutionBlob = blob
	}

	// With everything worked out, we commit the conversion. We'll
	// redirect the outpoint to the second level output, so the spending
	// transaction updates it inputs accordingly.
	oldOp := bo.outpoint
	bo.witnessType = witnessType
	bo.outpoint = wire.OutPoint{
		Hash:  spendingTx.TxHash(),
		Index: outputIndex,
	}

	// Anchor the second-level output's confirmation height directly to the
	// spending transaction's block height so its CSV deadline is computed
	// from that confirmation rather than the current tip height.
	bo.confHeight = uint32(spendDetails.SpendingHeight)

	// Next, we need to update the amount so we can do fee estimation
	// properly, and also so we can generate a valid signature as we need
	// to know the new input value (the second level transactions shaves
	// off some funds to fees). We allocate a new output instead of
	// updating the existing one in place, as other copies of the sign
	// descriptor may still point to it.
	newOutput := spendingTx.TxOut[outputIndex]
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

	bo.resolutionBlob = resolutionBlob

	brarLog.Warnf("HTLC(%v) for ChannelPoint(%v) has been spent to the "+
		"second-level, adjusting -> %v", oldOp, breachInfo.chanPoint,
		bo.outpoint)

	return nil
}

// reresolveAuxBlobForSecondLevel resolves the aux contract of a breached HTLC
// against the transaction that took it to the second level and returns the
// resolution blob for the second-level output. The breached output is not
// modified. On error no blob is returned: the one resolved for the commitment
// output does not apply to the second-level output.
func reresolveAuxBlobForSecondLevel(bo *breachedOutput,
	spendDetails *chainntnfs.SpendDetail,
	auxResolver fn.Option[lnwallet.AuxContractResolver]) (
	fn.Option[tlv.Blob], error) {

	none := fn.None[tlv.Blob]()

	if bo.resolveReq == nil || bo.resolveReq.KeyRing == nil {
		return none, errors.New("no resolve request template")
	}

	secondLevelReq := *bo.resolveReq
	if bo.resolveReq.CommitTx != nil {
		secondLevelReq.CommitTx = bo.resolveReq.CommitTx.Copy()
	}
	secondLevelReq.Type = input.TaprootHtlcSecondLevelRevoke
	secondLevelReq.SecondLevel = fn.Some(lnwallet.SecondLevelInfo{
		Tx:          spendDetails.SpendingTx,
		BlockHeight: uint32(spendDetails.SpendingHeight),
	})

	brarLog.Infof("Re-resolving HTLC blob for second-level revoke, "+
		"htlcID=%v, incoming=%v, htlcAmt=%v", secondLevelReq.HtlcID,
		secondLevelReq.HtlcIncoming, secondLevelReq.HtlcAmt)

	resolveBlob := fn.MapOptionZ(
		auxResolver,
		func(a lnwallet.AuxContractResolver) fn.Result[tlv.Blob] {
			return a.ResolveContract(secondLevelReq)
		},
	)
	if err := resolveBlob.Err(); err != nil {
		return none, err
	}

	return resolveBlob.OkToSome(), nil
}

// updateBreachInfo mutates the passed breachInfo by removing or converting any
// outputs among the spends. It also counts the total and revoked funds swept
// by our justice spends.
func updateBreachInfo(breachInfo *retributionInfo, spends []spend,
	auxResolver fn.Option[lnwallet.AuxContractResolver]) (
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
			err = convertToSecondLevelRevoke(
				breachedOutput, breachInfo, s.detail,
				auxResolver,
			)
			if err == nil {
				continue
			}

			// The second-level output could not be located, so
			// there is nothing we could sweep for this HTLC
			// anymore. The output is dropped so the remaining
			// ones can proceed, but its value is not reported as
			// claimed: it was not.
			brarLog.Errorf("BUG: abandoning %s(%v) of "+
				"ChannelPoint(%v), spent to the second level "+
				"by %v: %v", breachedOutput.witnessType,
				breachedOutput.outpoint, breachInfo.chanPoint,
				s.detail.SpenderTxHash, err)

			doneOutputs[s.index] = struct{}{}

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

// breachOutputKind classifies a breached output according to its urgency and
// sweep batching policy.
type breachOutputKind uint8

const (
	// breachToRemote identifies our own non-revoked commitment output on
	// the remote peer's revoked commitment transaction.
	breachToRemote breachOutputKind = iota

	// breachRevokedCommit identifies the counterparty's revoked to_local
	// output, which races against the peer's CSV delay from breach
	// confirmation.
	breachRevokedCommit

	// breachFirstLevelHTLC identifies a revoked commitment-level HTLC
	// output that may be taken to the second level by the peer.
	breachFirstLevelHTLC

	// breachSecondLevelHTLC identifies a revoked second-level HTLC output
	// whose CSV delay starts at the second-level transaction's confirmation
	// height.
	breachSecondLevelHTLC
)

// breachOutputKindOf classifies a breached output witness type into its sweep
// policy kind.
func breachOutputKindOf(wt input.WitnessType) breachOutputKind {
	switch wt {
	case input.CommitmentNoDelay, input.CommitSpendNoDelayTweakless,
		input.CommitmentToRemoteConfirmed,
		input.LeaseCommitmentToRemoteConfirmed,
		input.TaprootRemoteCommitSpend,
		input.TaprootRemoteCommitSpendFinal:

		return breachToRemote

	case input.CommitmentRevoke, input.TaprootCommitmentRevoke,
		input.TaprootCommitmentRevokeFinal:

		return breachRevokedCommit

	case input.HtlcAcceptedRevoke, input.HtlcOfferedRevoke,
		input.TaprootHtlcAcceptedRevoke,
		input.TaprootHtlcOfferedRevoke:

		return breachFirstLevelHTLC

	case input.HtlcSecondLevelRevoke,
		input.TaprootHtlcSecondLevelRevoke:

		return breachSecondLevelHTLC

	default:
		// Treat unrecognized breached outputs conservatively as
		// isolated revoked claims with a hard deadline.
		return breachRevokedCommit
	}
}

// breachSweepBudget calculates the fee budget for a breached output. Our own
// to_remote output reuses the standard ToLocal budget, while revoked claims
// reuse DeadlineHTLC and reserve justiceDustLimit so fee bidding cannot burn a
// revoked output down to dust.
func breachSweepBudget(cfg BudgetConfig, kind breachOutputKind,
	value btcutil.Amount) btcutil.Amount {

	if kind == breachToRemote {
		return calculateBudget(value, cfg.ToLocalRatio, cfg.ToLocal)
	}

	maxBudget := value - justiceDustLimit
	if maxBudget <= 0 {
		return 0
	}

	budget := calculateBudget(
		value, cfg.DeadlineHTLCRatio, cfg.DeadlineHTLC,
	)
	if budget > maxBudget {
		return maxBudget
	}

	return budget
}

// breachSweepDeadline computes the target confirmation height for a revoked
// output anchored at confHeight with the peer's CSV delay. A zero remoteDelay
// falls back to legacyRemoteDelay for records persisted before remoteDelay was
// stored. Results are clamped to math.MaxInt32 to fit sweep.Params.
func breachSweepDeadline(confHeight, remoteDelay uint32) int32 {
	if remoteDelay == 0 {
		remoteDelay = legacyRemoteDelay
	}

	var deadline uint64
	if remoteDelay <= justiceDeadlineMargin {
		deadline = uint64(confHeight)
	} else {
		deadline = uint64(confHeight) +
			uint64(remoteDelay-justiceDeadlineMargin)
	}

	if deadline > math.MaxInt32 {
		return math.MaxInt32
	}

	return int32(deadline)
}

// breachRetryDelay returns how many blocks to wait before re-offering a failed
// breach sweep. Hard-deadline claims retry on every block, while soft or
// no-deadline claims back off exponentially up to maxBreachRetryBackoff blocks.
func breachRetryDelay(hardDeadline bool, attempt uint32) uint32 {
	if hardDeadline || attempt <= 1 {
		return 1
	}

	delay := uint32(1)
	for range attempt - 1 {
		if delay >= maxBreachRetryBackoff-delay {
			return maxBreachRetryBackoff
		}
		delay <<= 1
	}

	return delay
}

// breachClaimState tracks the sweep lifecycle of a single breached outpoint.
type breachClaimState uint8

const (
	// breachClaimPending indicates the output is waiting to be offered or
	// re-offered to UtxoSweeper once nextRetryHeight is reached.
	breachClaimPending breachClaimState = iota

	// breachClaimOffered indicates an active UtxoSweeper.SweepInput offer
	// is in flight and waiting for a terminal sweep.Result.
	breachClaimOffered

	// breachClaimSwept indicates UtxoSweeper reported success or a remote
	// spend; no further offers are made while waiting for the on-chain
	// spend watch to remove or convert the output.
	breachClaimSwept
)

// breachClaim holds per-outpoint sweep tracking state for a breached output.
type breachClaim struct {
	state           breachClaimState
	attempts        uint32
	nextRetryHeight int32
}

// breachSweepResult associates a terminal sweep.Result with the outpoint that
// was offered to UtxoSweeper.
type breachSweepResult struct {
	outpoint wire.OutPoint
	result   sweep.Result
}

// breachSpendWatch manages a single cancellable waitForSpendEvent goroutine so
// the caller can join it before mutating breachedOutputs or exiting. A non-nil
// cancel channel indicates an active watch.
type breachSpendWatch struct {
	arbiter    *BreachArbitrator
	breachInfo *retributionInfo
	spendNtfns map[wire.OutPoint]*chainntnfs.SpendEvent

	spends chan []spend

	retry  chan struct{}
	cancel chan struct{}
	wg     sync.WaitGroup
}

// newBreachSpendWatch constructs a spend watcher bound to breachInfo.
func newBreachSpendWatch(arbiter *BreachArbitrator,
	breachInfo *retributionInfo) *breachSpendWatch {

	return &breachSpendWatch{
		arbiter:    arbiter,
		breachInfo: breachInfo,
		spendNtfns: make(map[wire.OutPoint]*chainntnfs.SpendEvent),
		spends:     make(chan []spend, 1),
	}
}

// start launches waitForSpendEvent on an inactive spend watch.
func (w *breachSpendWatch) start() {
	retry := make(chan struct{}, 1)
	cancel := make(chan struct{})
	w.retry = retry
	w.cancel = cancel
	w.wg.Add(1)

	go func() {
		defer w.wg.Done()

		spends := w.arbiter.waitForSpendEvent(
			w.breachInfo, w.spendNtfns, retry, cancel,
		)
		if len(spends) == 0 {
			return
		}

		select {
		case w.spends <- spends:
		case <-cancel:
		case <-w.arbiter.quit:
		}
	}()
}

// retryMissing nudges an active spend watch to retry any previously failed
// spend registrations without disturbing already-registered waiters. When the
// watch is inactive, w.retry is nil and the select takes the default branch.
func (w *breachSpendWatch) retryMissing() {
	select {
	case w.retry <- struct{}{}:
	default:
	}
}

// wait joins an active spend watch that has already produced a spend batch.
func (w *breachSpendWatch) wait() {
	w.wg.Wait()
	w.retry = nil
	w.cancel = nil
}

// stop cancels an active spend watch and waits for all goroutines to exit.
func (w *breachSpendWatch) stop() {
	if w.cancel == nil {
		return
	}

	close(w.cancel)
	w.wg.Wait()
	w.retry = nil
	w.cancel = nil
}

// breachSweepSession coordinates UtxoSweeper offers, retries, second-level
// HTLC conversions, and final breach cleanup for a single confirmed breach.
type breachSweepSession struct {
	arbiter *BreachArbitrator

	breachInfo *retributionInfo

	currentHeight int32

	claims map[wire.OutPoint]*breachClaim

	sweepResults chan breachSweepResult

	resultWG sync.WaitGroup

	sweeperDown bool

	totalFunds btcutil.Amount

	revokedFunds btcutil.Amount
}

// newBreachSweepSession initializes a sweep session for a confirmed breach at
// currentHeight.
func newBreachSweepSession(arbiter *BreachArbitrator,
	breachInfo *retributionInfo,
	currentHeight uint32) *breachSweepSession {

	if breachInfo.remoteDelay == 0 {
		brarLog.Warnf("Retribution for ChannelPoint(%v) predates the "+
			"persisted remote delay; using legacy delay %d",
			breachInfo.chanPoint, legacyRemoteDelay)
	}

	return &breachSweepSession{
		arbiter:       arbiter,
		breachInfo:    breachInfo,
		currentHeight: int32(currentHeight),
		claims: make(
			map[wire.OutPoint]*breachClaim,
			len(breachInfo.breachedOutputs),
		),
		sweepResults: make(chan breachSweepResult, 1),
	}
}

// buildSweepParams constructs the UtxoSweeper parameters for bo based on its
// breach output classification.
func (s *breachSweepSession) buildSweepParams(
	bo *breachedOutput) sweep.Params {

	kind := breachOutputKindOf(bo.WitnessType())
	budget := breachSweepBudget(s.arbiter.cfg.Budget, kind, bo.Amount())

	switch kind {
	case breachToRemote:
		return sweep.Params{
			Budget:         budget,
			DeadlineHeight: fn.None[int32](),
			NoInputBatch:   false,
			Immediate:      false,
		}

	case breachFirstLevelHTLC:
		anchorHeight := uint32(max(s.currentHeight, 0))
		deadline := breachSweepDeadline(
			anchorHeight, s.breachInfo.remoteDelay,
		)

		return sweep.Params{
			Budget:         budget,
			DeadlineHeight: fn.Some(deadline),
			NoInputBatch:   true,
			Immediate:      false,
		}

	default:
		// Revoked to_local and second-level HTLCs race against the
		// peer's CSV expiry anchored at bo.confHeight.
		deadline := breachSweepDeadline(
			bo.confHeight, s.breachInfo.remoteDelay,
		)

		return sweep.Params{
			Budget:         budget,
			DeadlineHeight: fn.Some(deadline),
			NoInputBatch:   true,
			Immediate:      true,
		}
	}
}

// offerPending offers every pending output whose retry height has been
// reached, halting immediately if UtxoSweeper reports shutdown.
func (s *breachSweepSession) offerPending(sessionDone <-chan struct{}) {
	for i := range s.breachInfo.breachedOutputs {
		if s.sweeperDown {
			return
		}

		bo := &s.breachInfo.breachedOutputs[i]
		claim, ok := s.claims[bo.outpoint]
		if !ok {
			claim = &breachClaim{
				state: breachClaimPending,
			}
			s.claims[bo.outpoint] = claim
		}

		if claim.state != breachClaimPending {
			continue
		}
		if claim.nextRetryHeight > s.currentHeight {
			continue
		}

		s.offerOutput(bo, claim, sessionDone)
	}
}

// offerOutput hands a detached copy of bo to UtxoSweeper and starts draining
// its result channel.
func (s *breachSweepSession) offerOutput(bo *breachedOutput,
	claim *breachClaim, sessionDone <-chan struct{}) {

	params := s.buildSweepParams(bo)
	offered := bo.detachedCopy()

	brarLog.Debugf("Offering breached %v(%v) for ChannelPoint(%v): "+
		"budget=%v, deadline=%v, no_batch=%v, immediate=%v, "+
		"conf_height=%v", bo.WitnessType(), bo.outpoint,
		s.breachInfo.chanPoint, params.Budget, params.DeadlineHeight,
		params.NoInputBatch, params.Immediate, bo.confHeight)

	resultChan, err := s.arbiter.cfg.Sweeper.SweepInput(offered, params)
	if err != nil {
		if errors.Is(err, sweep.ErrSweeperShuttingDown) {
			s.sweeperDown = true
			brarLog.Infof("Sweeper shutting down while offering "+
				"%v(%v) for ChannelPoint(%v); halting offers",
				bo.WitnessType(), bo.outpoint,
				s.breachInfo.chanPoint)

			return
		}

		s.scheduleRetry(bo, claim, err)

		return
	}

	claim.state = breachClaimOffered
	op := bo.outpoint

	s.resultWG.Add(1)
	go func() {
		defer s.resultWG.Done()

		select {
		case res := <-resultChan:
			select {
			case s.sweepResults <- breachSweepResult{
				outpoint: op,
				result:   res,
			}:
			case <-sessionDone:
			case <-s.arbiter.quit:
			}

		case <-sessionDone:
		case <-s.arbiter.quit:
		}
	}()
}

// findOutput returns the active breachedOutput matching op, or nil if it has
// already been removed or converted.
func (s *breachSweepSession) findOutput(op wire.OutPoint) *breachedOutput {
	for i := range s.breachInfo.breachedOutputs {
		if s.breachInfo.breachedOutputs[i].outpoint == op {
			return &s.breachInfo.breachedOutputs[i]
		}
	}

	return nil
}

// scheduleRetry transitions a failed claim back to pending at the next
// eligible retry height.
func (s *breachSweepSession) scheduleRetry(bo *breachedOutput,
	claim *breachClaim, err error) {

	claim.state = breachClaimPending
	claim.attempts++

	kind := breachOutputKindOf(bo.WitnessType())
	hardDeadline := kind == breachRevokedCommit ||
		kind == breachSecondLevelHTLC
	delay := breachRetryDelay(hardDeadline, claim.attempts)

	nextHeight := int64(s.currentHeight) + int64(delay)
	if nextHeight > math.MaxInt32 {
		claim.nextRetryHeight = math.MaxInt32
	} else {
		claim.nextRetryHeight = int32(nextHeight)
	}

	brarLog.Warnf("Sweep attempt %d failed for %v(%v) on "+
		"ChannelPoint(%v): %v; retrying at height %d", claim.attempts,
		bo.WitnessType(), bo.outpoint, s.breachInfo.chanPoint, err,
		claim.nextRetryHeight)
}

// handleSweepResult updates claim tracking for a terminal UtxoSweeper result.
// Results for outpoints already removed or converted are discarded.
func (s *breachSweepSession) handleSweepResult(res breachSweepResult) {
	claim, ok := s.claims[res.outpoint]
	if !ok {
		brarLog.Tracef("Ignoring sweep result for removed "+
			"outpoint=%v on ChannelPoint(%v)", res.outpoint,
			s.breachInfo.chanPoint)

		return
	}

	if res.result.Err == nil ||
		errors.Is(res.result.Err, sweep.ErrRemoteSpend) {

		claim.state = breachClaimSwept
		brarLog.Debugf("Sweep completed for outpoint=%v on "+
			"ChannelPoint(%v): err=%v", res.outpoint,
			s.breachInfo.chanPoint, res.result.Err)

		return
	}

	bo := s.findOutput(res.outpoint)
	s.scheduleRetry(bo, claim, res.result.Err)
}

// tryCleanup marks the breached channel closed and removes its persisted
// retribution record. If cleanup fails, the caller keeps breachedOutputs empty
// so handleBlock retries cleanup on the next block before the session exits.
func (s *breachSweepSession) tryCleanup() bool {
	err := s.arbiter.cleanupBreach(&s.breachInfo.chanPoint)
	if err != nil {
		brarLog.Errorf("Failed to cleanup breached ChannelPoint(%v): "+
			"%v; will retry on next block", s.breachInfo.chanPoint,
			err)

		return false
	}

	return true
}

// handleSpends removes claims for spent parent outpoints, applies observed
// on-chain spends to breachInfo, offers newly converted second-level outputs,
// and attempts cleanup once no outputs remain. It returns true once cleanup
// succeeds.
func (s *breachSweepSession) handleSpends(spends []spend,
	sessionDone <-chan struct{}) bool {

	for _, sp := range spends {
		op := s.breachInfo.breachedOutputs[sp.index].outpoint
		delete(s.claims, op)
	}

	total, revoked := updateBreachInfo(
		s.breachInfo, spends, s.arbiter.cfg.AuxResolver,
	)
	s.totalFunds += total
	s.revokedFunds += revoked

	brarLog.Infof("%v spends from breach tx for ChannelPoint(%v) "+
		"detected, %v revoked funds (%v total) claimed", len(spends),
		s.breachInfo.chanPoint, s.revokedFunds, s.totalFunds)

	if len(s.breachInfo.breachedOutputs) == 0 {
		brarLog.Infof("Justice for ChannelPoint(%v) has been served, "+
			"%v revoked funds (%v total) have been claimed. No "+
			"more outputs to sweep, marking fully resolved",
			s.breachInfo.chanPoint, s.revokedFunds, s.totalFunds)

		return s.tryCleanup()
	}

	s.offerPending(sessionDone)

	return false
}

// handleBlock advances the session height, retries pending cleanup if all
// outputs are already spent, and offers any pending claims whose retry height
// has been reached. It returns true once cleanup succeeds.
func (s *breachSweepSession) handleBlock(height int32,
	sessionDone <-chan struct{}) bool {

	if height > s.currentHeight {
		s.currentHeight = height
	}

	if len(s.breachInfo.breachedOutputs) == 0 {
		return s.tryCleanup()
	}

	s.offerPending(sessionDone)

	return false
}

// sweepRetribution is a goroutine executed once a contract breach is observed.
// After the breach transaction confirms, it hands each breached output to
// UtxoSweeper, watches for on-chain spends and second-level HTLC conversions,
// retries failed offers and cleanup across blocks, and marks the channel
// resolved once every output is spent.
//
// NOTE: This MUST be run as a goroutine.
func (b *BreachArbitrator) sweepRetribution(
	confChan *chainntnfs.ConfirmationEvent, breachInfo *retributionInfo) {

	defer b.wg.Done()

	var breachConfHeight uint32
	select {
	case conf, ok := <-confChan.Confirmed:
		if !ok {
			return
		}

		if conf != nil && conf.BlockHeight > 0 {
			breachConfHeight = conf.BlockHeight
		} else {
			breachConfHeight = breachInfo.breachHeight
		}

	case <-b.quit:
		return
	}

	brarLog.Debugf("Breach transaction %v confirmed at height %d, "+
		"offering revoked funds to sweeper", breachInfo.commitHash,
		breachConfHeight)

	// Anchor every root output to the breach confirmation height before
	// starting spend watches or offering inputs to UtxoSweeper.
	for i := range breachInfo.breachedOutputs {
		breachInfo.breachedOutputs[i].confHeight = breachConfHeight
	}

	newBlockChan, err := b.cfg.Notifier.RegisterBlockEpochNtfn(nil)
	if err != nil {
		brarLog.Errorf("Unable to register for block notifications: %v",
			err)

		return
	}
	defer newBlockChan.Cancel()

	// Wait for the initial current-tip block epoch dispatched upon
	// registration so soft first-level HTLC deadlines are anchored to the
	// current chain tip rather than a historical breach confirmation height
	// after a restart.
	currentHeight := breachConfHeight
	select {
	case epoch, ok := <-newBlockChan.Epochs:
		if !ok {
			return
		}

		if epoch.Height > 0 &&
			uint32(epoch.Height) > currentHeight {

			currentHeight = uint32(epoch.Height)
		}

	case <-b.quit:
		return
	}

	session := newBreachSweepSession(b, breachInfo, currentHeight)
	sessionDone := make(chan struct{})
	defer func() {
		close(sessionDone)
		session.resultWG.Wait()
	}()

	spendWatch := newBreachSpendWatch(b, breachInfo)
	defer spendWatch.stop()

	spendWatch.start()
	session.offerPending(sessionDone)

	b.runSweepLoop(session, spendWatch, newBlockChan.Epochs, sessionDone)
}

// runSweepLoop drives a confirmed breachSweepSession until cleanup completes
// or the arbiter shuts down.
func (b *BreachArbitrator) runSweepLoop(session *breachSweepSession,
	spendWatch *breachSpendWatch,
	blockEpochs <-chan *chainntnfs.BlockEpoch,
	sessionDone <-chan struct{}) {

	for {
		select {
		case spends := <-spendWatch.spends:
			// Join the spend watch before handleSpends mutates
			// breachInfo.breachedOutputs.
			spendWatch.wait()

			if session.handleSpends(spends, sessionDone) {
				return
			}
			if len(session.breachInfo.breachedOutputs) > 0 {
				spendWatch.start()
			}

		case res := <-session.sweepResults:
			session.handleSweepResult(res)

		case epoch, ok := <-blockEpochs:
			if !ok {
				return
			}

			if session.handleBlock(epoch.Height, sessionDone) {
				return
			}
			spendWatch.retryMissing()

		case <-b.quit:
			return
		}
	}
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
	go b.sweepRetribution(cfChan, retInfo)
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

	// resolveReq is the resolution request the aux blob of a breached
	// HTLC was resolved with at breach detection. It is only set for the
	// HTLCs of aux channels, and serves as the template to resolve the
	// contract again once the HTLC was taken to the second level.
	resolveReq *lnwallet.ResolutionReq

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

// detachedCopy returns an independent copy of bo safe to pass to UtxoSweeper
// without aliasing slice storage or SignDescriptor state that may be mutated
// during second-level conversion or slice compaction.
func (bo *breachedOutput) detachedCopy() *breachedOutput {
	cp := *bo
	cp.signDesc = cloneSignDescriptor(bo.signDesc)
	cp.secondLevelWitnessScript = bytes.Clone(bo.secondLevelWitnessScript)
	cp.witnessFunc = nil
	cp.resolutionBlob = fn.MapOption(bytes.Clone)(bo.resolutionBlob)

	// The sweeper has no use for the resolution request template.
	cp.resolveReq = nil

	return &cp
}

// cloneSignDescriptor returns a copy of sd with cloned byte slices and output
// state so concurrent signing in UtxoSweeper cannot alias mutable breach state.
func cloneSignDescriptor(sd input.SignDescriptor) input.SignDescriptor {
	sd.SingleTweak = bytes.Clone(sd.SingleTweak)
	sd.TapTweak = bytes.Clone(sd.TapTweak)
	sd.WitnessScript = bytes.Clone(sd.WitnessScript)
	sd.ControlBlock = bytes.Clone(sd.ControlBlock)
	sd.Output = &wire.TxOut{
		Value:    sd.Output.Value,
		PkScript: bytes.Clone(sd.Output.PkScript),
	}
	sd.SigHashes = nil
	sd.PrevOutputFetcher = nil

	return sd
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

// claimsOutpoint returns true if one of the breached outputs currently sits
// at the given outpoint.
func (ret *retributionInfo) claimsOutpoint(op wire.OutPoint) bool {
	for i := range ret.breachedOutputs {
		if ret.breachedOutputs[i].outpoint == op {
			return true
		}
	}

	return false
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
		// level tap tweak and the resolution request template.
		//nolint:ll
		htlcOutput.secondLevelTapTweak = breachedHtlc.SecondLevelTapTweak
		htlcOutput.resolveReq = breachedHtlc.ResolveReq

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

			// The aux resolution blob of the HTLC is only known
			// at breach detection time, so it has to be stored
			// to still be able to sweep the HTLC's aux value
			// after a restart.
			bo.resolutionBlob.WhenSome(func(blob tlv.Blob) {
				blobsOpt := tapCase.HtlcBlobs.ValOpt()
				htlcBlobs := blobsOpt.UnwrapOr(
					newAuxHtlcBlobs(),
				)
				htlcBlobs[resID] = blob
				tapCase.HtlcBlobs = tlv.SomeRecordT(
					tlv.NewRecordT[tlv.TlvType4](htlcBlobs),
				)
			})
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

			tapCase.HtlcBlobs.WhenSomeV(func(blobs htlcAuxBlobs) {
				if blob, ok := blobs[resID]; ok {
					bo.resolutionBlob = fn.Some(blob)
				}
			})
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

		// For aux channels, store what we need to resolve the HTLCs
		// again after a restart. This is a no-op for every other
		// channel.
		err = putAuxBreachContext(tx, outBuf.Bytes(), ret)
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

		err = deleteAuxBreachContext(tx, chanBytes)
		if err != nil {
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

			// Restore the aux resolution context, if any was
			// stored. This needs the fully restored sign
			// descriptors, so it comes last.
			err = fetchAuxBreachContext(tx, k, ret)
			if err != nil {
				return err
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
