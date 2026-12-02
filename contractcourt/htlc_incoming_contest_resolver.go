package contractcourt

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/htlcswitch/hop"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/queue"
)

// htlcIncomingContestResolver is a ContractResolver that's able to resolve an
// incoming HTLC that is still contested. An HTLC is still contested, if at the
// time of commitment broadcast, we don't know of the preimage for it yet, and
// it hasn't expired. In this case, we can resolve the HTLC if we learn of the
// preimage, otherwise the remote party will sweep it after it expires.
//
// TODO(roasbeef): just embed the other resolver?
type htlcIncomingContestResolver struct {
	// htlcExpiry is the absolute expiry of this incoming HTLC. We use this
	// value to determine if we can exit early as if the HTLC times out,
	// before we learn of the preimage then we can't claim it on chain
	// successfully.
	htlcExpiry uint32

	// transitionMu serializes the terminal ownership transitions of the
	// contest resolver. Once successOwned is set, the shared resolver kit
	// must not be marked resolved by an abandonment path.
	transitionMu sync.Mutex

	// successOwned records that applying a preimage transferred ownership
	// of
	// the HTLC to the embedded success resolver.
	successOwned bool

	// htlcSuccessResolver is the inner resolver that may be utilized if we
	// learn of the preimage.
	*htlcSuccessResolver
}

// newIncomingContestResolver instantiates a new incoming htlc contest resolver.
func newIncomingContestResolver(
	res lnwallet.IncomingHtlcResolution, broadcastHeight uint32,
	htlc channeldb.HTLC, chanType channeldb.ChannelType,
	resCfg ResolverConfig) *htlcIncomingContestResolver {

	success := newSuccessResolver(
		res, broadcastHeight, htlc, chanType, resCfg,
	)

	return &htlcIncomingContestResolver{
		htlcExpiry:          htlc.RefundTimeout,
		successOwned:        resolutionHasPreimage(res, htlc.RHash),
		htlcSuccessResolver: success,
	}
}

// successTxPreimageIndex returns the witness index that carries the preimage
// in a second-level HTLC success transaction.
func successTxPreimageIndex(tx *wire.MsgTx) (int, bool) {
	if tx == nil || len(tx.TxIn) == 0 || len(tx.TxOut) == 0 {
		return 0, false
	}

	idx := 3
	if txscript.IsPayToTaproot(tx.TxOut[0].PkScript) {
		idx = 2
	}
	if len(tx.TxIn[0].Witness) <= idx {
		return 0, false
	}

	return idx, true
}

// resolutionHasPreimage returns whether the resolution contains an applied
// preimage that satisfies the HTLC hash. An all-zero preimage is treated as
// applied only when a second-level success transaction witness actually carries
// all 32 zero bytes, so an unset zero-initialized resolution never falsely
// claims ownership for hash(0^32).
func resolutionHasPreimage(res lnwallet.IncomingHtlcResolution,
	hash lntypes.Hash) bool {

	preimage := lntypes.Preimage(res.Preimage)
	if !preimage.Matches(hash) {
		return false
	}
	if res.Preimage != lntypes.ZeroHash {
		return true
	}

	idx, ok := successTxPreimageIndex(res.SignedSuccessTx)
	if !ok {
		return false
	}

	return bytes.Equal(
		res.SignedSuccessTx.TxIn[0].Witness[idx], preimage[:],
	)
}

// successHasOwnership returns whether the embedded success resolver owns the
// HTLC.
func (h *htlcIncomingContestResolver) successHasOwnership() bool {
	h.transitionMu.Lock()
	defer h.transitionMu.Unlock()

	return h.successOwned
}

// abandon atomically makes the contest resolver terminal unless a preimage has
// already transferred ownership to the embedded success resolver.
func (h *htlcIncomingContestResolver) abandon() ContractResolver {
	h.transitionMu.Lock()
	defer h.transitionMu.Unlock()

	if h.successOwned {
		return h.htlcSuccessResolver
	}

	h.markResolved()

	return nil
}

func (h *htlcIncomingContestResolver) processFinalHtlcFail() error {
	// Mark the htlc as final failed.
	err := h.ChainArbitratorConfig.PutFinalHtlcOutcome(
		h.ChannelArbitratorConfig.ShortChanID, h.htlc.HtlcIndex, false,
	)
	if err != nil {
		return err
	}

	// Send notification.
	h.ChainArbitratorConfig.HtlcNotifier.NotifyFinalHtlcEvent(
		models.CircuitKey{
			ChanID: h.ShortChanID,
			HtlcID: h.htlc.HtlcIndex,
		},
		channeldb.FinalHtlcInfo{
			Settled:  false,
			Offchain: false,
		},
	)

	return nil
}

// invalidFinalHtlc returns true if the HTLC is an exit-hop HTLC that fails
// final-hop validation.
func (h *htlcIncomingContestResolver) invalidFinalHtlc(
	payload *hop.Payload, height uint32) bool {

	if !payload.FwdInfo.IsExit() {
		return false
	}

	// Custom HTLCs still enforce final CLTV correctness, but leave amount
	// validation to auxiliary channel logic.
	validateAmount := !fn.MapOptionZ(
		h.CustomHtlcChecker,
		func(checker CustomHtlcChecker) bool {
			return checker.IsCustomHTLC(h.htlc.CustomRecords)
		},
	)

	return hop.ValidateFinalHtlc(
		h.htlc.Amt, h.htlcExpiry, height,
		invoices.MaxFinalCltvDelta, payload.FwdInfo,
		validateAmount,
	) != hop.FinalHtlcValid
}

// Launch will call the inner resolver's launch method if the preimage can be
// found, otherwise it's a no-op.
func (h *htlcIncomingContestResolver) Launch() error {
	// NOTE: we don't mark this resolver as launched as the inner resolver
	// will set it when it's launched.
	if h.isLaunched() {
		h.log.Tracef("already launched")
		return nil
	}

	h.log.Debugf("launching contest resolver...")

	// Query the preimage and apply it if we already know it.
	applied, err := h.findAndapplyPreimage()
	if err != nil {
		return err
	}

	// No preimage found, leave it to be handled by the resolver.
	if !applied {
		return nil
	}

	h.log.Debugf("found preimage for htlc=%x, transforming into success "+
		"resolver and launching it", h.htlc.RHash)

	// Once we've applied the preimage, we'll launch the inner resolver to
	// attempt to claim the HTLC.
	return h.htlcSuccessResolver.Launch()
}

// Resolve attempts to resolve this contract. As we don't yet know of the
// preimage for the contract, we'll wait for one of two things to happen:
//
//  1. We learn of the preimage! In this case, we can sweep the HTLC incoming
//     and ensure that if this was a multi-hop HTLC we are made whole. In this
//     case, an additional ContractResolver will be returned to finish the
//     job.
//
//  2. The HTLC expires. If this happens, then the contract is fully resolved
//     as we have no remaining actions left at our disposal.
//
// NOTE: Part of the ContractResolver interface.
func (h *htlcIncomingContestResolver) Resolve() (ContractResolver, error) {
	// If we're already full resolved, then we don't have anything further
	// to do.
	if h.IsResolved() {
		h.log.Errorf("already resolved")
		return nil, nil
	}

	// Launch may already have transferred the HTLC to the inner success
	// resolver. Once that transition happens, the HTLC must stay on the
	// success path even if it has expired or final-hop validation would
	// otherwise abandon the contest resolver.
	if h.successHasOwnership() {
		return h.htlcSuccessResolver, nil
	}

	// First try to parse the payload. If that fails, we can stop resolution
	// now.
	payload, nextHopOnionBlob, err := h.decodePayload()
	if err != nil {
		h.log.Debugf("cannot decode payload of htlc %v", h.HtlcPoint())

		// If we've locked in an htlc with an invalid payload on our
		// commitment tx, we don't need to resolve it. The other party
		// will time it out and get their funds back. This situation
		// can present itself when we crash before processRemoteAdds in
		// the link has ran.
		nextResolver := h.abandon()
		if nextResolver != nil {
			return nextResolver, nil
		}

		if err := h.processFinalHtlcFail(); err != nil {
			return nil, err
		}

		// We write a report to disk that indicates we could not decode
		// the htlc.
		resReport := h.report().resolverReport(
			nil, channeldb.ResolverTypeIncomingHtlc,
			channeldb.ResolverOutcomeAbandoned,
		)
		return nil, h.PutResolverReport(nil, resReport)
	}

	// Register for block epochs. After registration, the current height
	// will be sent on the channel immediately.
	blockEpochs, err := h.Notifier.RegisterBlockEpochNtfn(nil)
	if err != nil {
		return nil, err
	}
	defer blockEpochs.Cancel()

	var currentHeight int32
	select {
	case newBlock, ok := <-blockEpochs.Epochs:
		if !ok {
			return nil, errResolverShuttingDown
		}
		currentHeight = newBlock.Height
	case <-h.quit:
		return nil, errResolverShuttingDown
	}

	log.Debugf("%T(%v): Resolving incoming HTLC(expiry=%v, height=%v)", h,
		h.htlcResolution.ClaimOutpoint, h.htlcExpiry, currentHeight)

	// Recover a settlement made before timestamp expiries were rejected.
	if isTimestampExpiry(h.htlcExpiry) {
		applied, err := h.findAndapplyPreimage()
		if err != nil {
			return nil, err
		}
		if applied {
			return h.htlcSuccessResolver, nil
		}
	}

	circuitKey := models.CircuitKey{
		ChanID: h.ShortChanID,
		HtlcID: h.htlc.HtlcIndex,
	}
	expired := uint32(currentHeight) >= h.htlcExpiry
	invalidFinal := h.invalidFinalHtlc(payload, uint32(currentHeight))

	// At expiry or before final-hop abandonment, the released-preimage
	// check and terminal invoice decision must be atomic. Otherwise an
	// invoice can settle after a read reports no preimage but before this
	// resolver abandons the on-chain HTLC. This runs before final-hop
	// abandonment because an accepted HTLC must be made terminal on every
	// path that abandons its resolver. It does not apply new-payment
	// validation or otherwise admit a new HTLC.
	if payload.FwdInfo.IsExit() && (expired || invalidFinal) {
		applied, err := h.applyExpiryResolution(payload, circuitKey)
		if err != nil {
			return nil, err
		}
		if applied {
			return h.htlcSuccessResolver, nil
		}
	}

	// If this final-hop HTLC does not match the expected final-hop details,
	// keep the on-chain path aligned with link-level handling by recording
	// a failed final outcome and leaving timeout resolution to the remote
	// party.
	if invalidFinal {
		log.Infof("%T(%v): final-hop HTLC did not match expected "+
			"details (amt=%v, expected_amt=%v, expiry=%v, "+
			"expected_expiry=%v, height=%v, max=%v), resolving as "+
			"failed", h, h.htlcResolution.ClaimOutpoint,
			h.htlc.Amt, payload.FwdInfo.AmountToForward,
			h.htlcExpiry, payload.FwdInfo.OutgoingCLTV,
			currentHeight, invoices.MaxFinalCltvDelta)
		nextResolver := h.abandon()
		if nextResolver != nil {
			return nextResolver, nil
		}

		if err := h.processFinalHtlcFail(); err != nil {
			return nil, err
		}

		report := h.report().resolverReport(
			nil, channeldb.ResolverTypeIncomingHtlc,
			channeldb.ResolverOutcomeAbandoned,
		)

		return nil, h.Checkpoint(h, report)
	}

	// Define a closure to process htlc resolutions either directly or
	// triggered by future notifications.
	processHtlcResolution := func(e invoices.HtlcResolution) (
		ContractResolver, error) {

		// Take action based on the type of resolution we have
		// received.
		switch resolution := e.(type) {
		// If the htlc resolution was a settle, apply the
		// preimage and return a success resolver.
		case *invoices.HtlcSettleResolution:
			applied, err := h.applyPreimage(resolution.Preimage)
			if err != nil {
				return nil, err
			}
			if !applied {
				return nil, nil
			}

			return h.htlcSuccessResolver, nil

		// If the htlc was failed, mark the htlc as
		// resolved.
		case *invoices.HtlcFailResolution:
			log.Infof("%T(%v): Exit hop HTLC canceled "+
				"(expiry=%v, height=%v), abandoning", h,
				h.htlcResolution.ClaimOutpoint,
				h.htlcExpiry, currentHeight)

			nextResolver := h.abandon()
			if nextResolver != nil {
				return nextResolver, nil
			}

			if err := h.processFinalHtlcFail(); err != nil {
				return nil, err
			}

			// Checkpoint our resolver with an abandoned outcome
			// because we take no further action on this htlc.
			report := h.report().resolverReport(
				nil, channeldb.ResolverTypeIncomingHtlc,
				channeldb.ResolverOutcomeAbandoned,
			)
			return nil, h.Checkpoint(h, report)

		// Error if the resolution type is unknown, we are only
		// expecting settles and fails.
		default:
			return nil, fmt.Errorf("unknown resolution"+
				" type: %v", e)
		}
	}

	var (
		hodlChan       <-chan interface{}
		witnessUpdates <-chan lntypes.Preimage
	)
	if payload.FwdInfo.IsExit() && !expired {
		// Resolve a recorded AMP HTLC from its settled invoice state
		// before applying validation for new HTLCs.
		applied, err := h.applyAMPPreimage(payload)
		if err != nil {
			return nil, err
		}
		if applied {
			return h.htlcSuccessResolver, nil
		}

		// Create a buffered hodl chan to prevent deadlock.
		hodlQueue := queue.NewConcurrentQueue(10)
		hodlQueue.Start()
		defer func() {
			h.Registry.HodlUnsubscribeAll(hodlQueue.ChanIn())

			hodlQueue.Stop()
		}()

		hodlChan = hodlQueue.ChanOut()

		// Notify registry that we are potentially resolving as an exit
		// hop on-chain. If this HTLC indeed pays to an existing
		// invoice, the invoice registry will tell us what to do with
		// the HTLC. This is identical to HTLC resolution in the link.
		resolution, err := h.Registry.NotifyExitHopHtlc(
			h.htlc.RHash, h.htlc.Amt, h.htlcExpiry, currentHeight,
			circuitKey, hodlQueue.ChanIn(), h.htlc.CustomRecords,
			payload,
		)
		if err != nil {
			return nil, err
		}

		h.log.Debugf("received resolution from registry: %v",
			resolution)

		// Take action based on the resolution we received. If the htlc
		// was settled, or a htlc for a known invoice failed we can
		// resolve it directly. If the resolution is nil, the htlc was
		// neither accepted nor failed, so we cannot take action yet.
		switch res := resolution.(type) {
		case *invoices.HtlcFailResolution:
			switch res.Outcome {
			// Processing failures are not terminal invoice
			// decisions. Return an error to leave the resolver
			// unresolved.
			case invoices.ResultInvoiceInterceptorError:

				return nil, fmt.Errorf("invoice processing "+
					"failed: %v", res.Outcome)

			case invoices.ResultInvoiceNotFound:
				// Keep unknown invoices unresolved.

			default:
				// Resolve known failed invoices directly.
				return processHtlcResolution(resolution)
			}

		// If we settled the htlc, we can resolve it.
		case *invoices.HtlcSettleResolution:
			return processHtlcResolution(resolution)

		// If the resolution is nil, the htlc was neither settled nor
		// failed so we cannot take action at present.
		case nil:

		default:
			return nil, fmt.Errorf("unknown htlc resolution type: %T",
				resolution)
		}
	}

	// An exit-hop HTLC that started expired was atomically resolved above;
	// an unexpired one was replayed through the invoice registry with the
	// actual current height. A recorded settlement takes precedence over
	// expiry in either case.
	if expired {
		// For a forwarded HTLC, do a final non-blocking lookup in the
		// preimage cache in case the preimage arrived after Launch.
		if !payload.FwdInfo.IsExit() {
			if preimage, ok := h.PreimageDB.LookupPreimage(
				h.htlc.RHash,
			); ok {
				applied, err := h.applyPreimage(preimage)
				if err != nil {
					return nil, err
				}
				if applied {
					return h.htlcSuccessResolver, nil
				}
			}
		}

		// TODO(roasbeef): should also somehow check if outgoing is
		// resolved or not
		//  * may need to hook into the circuit map
		//  * can't timeout before the outgoing has been

		log.Infof("%T(%v): HTLC has timed out (expiry=%v, height=%v), "+
			"abandoning", h, h.htlcResolution.ClaimOutpoint,
			h.htlcExpiry, currentHeight)
		nextResolver := h.abandon()
		if nextResolver != nil {
			return nextResolver, nil
		}

		if err := h.processFinalHtlcFail(); err != nil {
			return nil, err
		}

		// Finally, get our report and checkpoint our resolver with a
		// timeout outcome report.
		report := h.report().resolverReport(
			nil, channeldb.ResolverTypeIncomingHtlc,
			channeldb.ResolverOutcomeTimeout,
		)

		return nil, h.Checkpoint(h, report)
	}

	if !payload.FwdInfo.IsExit() {
		// If the HTLC hasn't expired yet, then we may still be able to
		// claim it if we learn of the pre-image, so we'll subscribe to
		// the preimage database to see if it turns up, or the HTLC
		// times out.
		//
		// NOTE: This is done BEFORE opportunistically querying the db,
		// to ensure the preimage can't be delivered between querying
		// and registering for the preimage subscription.
		preimageSubscription, err := h.PreimageDB.SubscribeUpdates(
			h.htlcSuccessResolver.ShortChanID, &h.htlc,
			payload, nextHopOnionBlob,
		)
		if err != nil {
			return nil, err
		}
		defer preimageSubscription.CancelSubscription()

		// With the epochs and preimage subscriptions initialized, we'll
		// query to see if we already know the preimage.
		preimage, ok := h.PreimageDB.LookupPreimage(h.htlc.RHash)
		if ok {
			// If we do, then this means we can claim the HTLC!
			// However, we don't know how to ourselves, so we'll
			// return our inner resolver which has the knowledge to
			// do so.
			h.log.Debugf("Found preimage for htlc=%x", h.htlc.RHash)

			applied, err := h.applyPreimage(preimage)
			if err != nil {
				return nil, err
			}
			if !applied {
				return nil, nil
			}

			return h.htlcSuccessResolver, nil
		}

		witnessUpdates = preimageSubscription.WitnessUpdates
	}

	for {
		select {
		case preimage := <-witnessUpdates:
			// We received a new preimage, but we need to ignore
			// all except the preimage we are waiting for.
			if !preimage.Matches(h.htlc.RHash) {
				continue
			}

			h.log.Debugf("Received preimage for htlc=%x",
				h.htlc.RHash)

			applied, err := h.applyPreimage(preimage)
			if err != nil {
				return nil, err
			}
			if !applied {
				return nil, nil
			}

			// We've learned of the preimage and this information
			// has been added to our inner resolver. We return it so
			// it can continue contract resolution.
			return h.htlcSuccessResolver, nil

		case hodlItem := <-hodlChan:
			htlcResolution := hodlItem.(invoices.HtlcResolution)
			return processHtlcResolution(htlcResolution)

		case newBlock, ok := <-blockEpochs.Epochs:
			if !ok {
				return nil, errResolverShuttingDown
			}

			// If this new height expires the HTLC, then this means
			// we never found out the preimage, so we can mark
			// resolved and exit.
			newHeight := uint32(newBlock.Height)
			if newHeight >= h.htlcExpiry {
				// The registry may have released the preimage
				// while this resolver was waiting. Atomically
				// claim with that preimage or exclude the HTLC
				// from later settlement before abandoning it.
				// For forwarded HTLCs, check the cache once in
				// case the preimage arrived with this epoch.
				var applied bool
				switch {
				case payload.FwdInfo.IsExit():
					applied, err = h.applyExpiryResolution(
						payload, circuitKey,
					)
					if err != nil {
						return nil, err
					}

				default:
					p, ok := h.PreimageDB.LookupPreimage(
						h.htlc.RHash,
					)
					if ok {
						applied, err = h.applyPreimage(
							p,
						)
						if err != nil {
							return nil, err
						}
					}
				}
				if applied {
					return h.htlcSuccessResolver, nil
				}

				log.Infof("%T(%v): HTLC has timed out "+
					"(expiry=%v, height=%v), abandoning", h,
					h.htlcResolution.ClaimOutpoint,
					h.htlcExpiry, newHeight)

				nextResolver := h.abandon()
				if nextResolver != nil {
					return nextResolver, nil
				}

				if err := h.processFinalHtlcFail(); err != nil {
					return nil, err
				}

				report := h.report().resolverReport(
					nil,
					channeldb.ResolverTypeIncomingHtlc,
					channeldb.ResolverOutcomeTimeout,
				)
				return nil, h.Checkpoint(h, report)
			}

		case <-h.quit:
			return nil, errResolverShuttingDown
		}
	}
}

// applyPreimage is a helper function that will populate our internal resolver
// with the preimage we learn of. This should be called once the preimage is
// revealed so the inner resolver can properly complete its duties. The boolean
// return value reports whether the success resolver owns the HTLC.
func (h *htlcIncomingContestResolver) applyPreimage(
	preimage lntypes.Preimage) (bool, error) {

	// Sanity check to see if this preimage matches our htlc. At this point
	// it should never happen that it does not match.
	if !preimage.Matches(h.htlc.RHash) {
		return false, errors.New("preimage does not match hash")
	}

	h.transitionMu.Lock()
	defer h.transitionMu.Unlock()

	// An abandonment that wins the transition prevents a later blockbeat
	// from resurrecting the resolver on the success path.
	if h.IsResolved() {
		return false, nil
	}

	alreadyApplied := h.successOwned ||
		h.htlcResolution.Preimage != lntypes.ZeroHash

	// Update htlcResolution with the matching preimage if not already set.
	if h.htlcResolution.Preimage != preimage {
		h.htlcResolution.Preimage = preimage
	}

	// If this is our commitment transaction, ensure the canned witness for
	// the second-level HTLC success transaction carries the preimage even
	// if successOwned or Preimage was already populated.
	if idx, ok := successTxPreimageIndex(
		h.htlcResolution.SignedSuccessTx,
	); ok && !bytes.Equal(
		h.htlcResolution.SignedSuccessTx.TxIn[0].Witness[idx],
		preimage[:],
	) {
		h.htlcResolution.SignedSuccessTx.TxIn[0].Witness[idx] =
			preimage[:]
	}

	if alreadyApplied {
		h.log.Debugf("already applied preimage for htlc=%x",
			h.htlc.RHash)
	} else {
		log.Infof("%T(%v): applied preimage=%v", h,
			h.htlcResolution.ClaimOutpoint, preimage)
	}

	h.successOwned = true

	return true, nil
}

// report returns a report on the resolution state of the contract.
func (h *htlcIncomingContestResolver) report() *ContractReport {
	// No locking needed as these values are read-only.

	finalAmt := h.htlc.Amt.ToSatoshis()
	if h.htlcResolution.SignedSuccessTx != nil {
		finalAmt = btcutil.Amount(
			h.htlcResolution.SignedSuccessTx.TxOut[0].Value,
		)
	}

	return &ContractReport{
		Outpoint:       h.htlcResolution.ClaimOutpoint,
		Type:           ReportOutputIncomingHtlc,
		Amount:         finalAmt,
		MaturityHeight: h.htlcExpiry,
		LimboBalance:   finalAmt,
		Stage:          1,
	}
}

// Stop signals the resolver to cancel any current resolution processes, and
// suspend.
//
// NOTE: Part of the ContractResolver interface.
func (h *htlcIncomingContestResolver) Stop() {
	h.log.Debugf("stopping...")
	defer h.log.Debugf("stopped")
	close(h.quit)
}

// Encode writes an encoded version of the ContractResolver into the passed
// Writer.
//
// NOTE: Part of the ContractResolver interface.
func (h *htlcIncomingContestResolver) Encode(w io.Writer) error {
	// We'll first write out the one field unique to this resolver.
	if err := binary.Write(w, endian, h.htlcExpiry); err != nil {
		return err
	}

	// Then we'll write out our internal resolver.
	return h.htlcSuccessResolver.Encode(w)
}

// newIncomingContestResolverFromReader attempts to decode an encoded ContractResolver
// from the passed Reader instance, returning an active ContractResolver
// instance.
func newIncomingContestResolverFromReader(r io.Reader, resCfg ResolverConfig) (
	*htlcIncomingContestResolver, error) {

	h := &htlcIncomingContestResolver{}

	// We'll first read the one field unique to this resolver.
	if err := binary.Read(r, endian, &h.htlcExpiry); err != nil {
		return nil, err
	}

	// Then we'll decode our internal resolver.
	successResolver, err := newSuccessResolverFromReader(r, resCfg)
	if err != nil {
		return nil, err
	}
	h.htlcSuccessResolver = successResolver
	h.successOwned = !h.IsResolved() &&
		resolutionHasPreimage(h.htlcResolution, h.htlc.RHash)

	return h, nil
}

// Supplement adds additional information to the resolver that is required
// before Resolve() is called.
//
// NOTE: Part of the htlcContractResolver interface.
func (h *htlcIncomingContestResolver) Supplement(htlc channeldb.HTLC) {
	h.htlc = htlc
}

// SupplementDeadline does nothing for an incoming htlc resolver.
//
// NOTE: Part of the htlcContractResolver interface.
func (h *htlcIncomingContestResolver) SupplementDeadline(_ fn.Option[int32]) {
}

// applyAMPPreimage looks up the child preimage of a settled AMP HTLC and
// applies it to the resolver if found. It returns true if a preimage was
// applied.
func (h *htlcIncomingContestResolver) applyAMPPreimage(
	payload *hop.Payload) (bool, error) {

	preimage, ok, err := lookupAMPPreimage(
		h.Registry, payload, h.htlc.RHash,
	)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	h.log.Debugf("found settled AMP preimage for htlc=%x", h.htlc.RHash)

	return h.applyPreimage(preimage)
}

// applyExpiryResolution atomically obtains a preimage already released for an
// expired exit-hop HTLC, or makes an accepted HTLC terminal before this
// resolver abandons it.
func (h *htlcIncomingContestResolver) applyExpiryResolution(
	payload *hop.Payload, key models.CircuitKey) (bool, error) {

	preimage, ok, err := resolveExitHopHtlcAtExpiry(
		h.Registry, payload, h.htlc.RHash, key,
	)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	h.log.Debugf("found released preimage at expiry for htlc=%x",
		h.htlc.RHash)

	return h.applyPreimage(preimage)
}

// decodePayload (re)decodes the hop payload of a received htlc.
func (h *htlcIncomingContestResolver) decodePayload() (*hop.Payload,
	[]byte, error) {

	return decodeIncomingPayload(h.OnionProcessor, &h.htlc)
}

// decodeIncomingPayload decodes the hop payload of an incoming HTLC from its
// onion blob, and returns it together with the onion blob for the next hop.
func decodeIncomingPayload(processor OnionProcessor,
	htlc *channeldb.HTLC) (*hop.Payload, []byte, error) {

	blindingInfo := hop.ReconstructBlindingInfo{
		IncomingAmt:    htlc.Amt,
		IncomingExpiry: htlc.RefundTimeout,
		BlindingKey:    htlc.BlindingPoint,
	}

	onionReader := bytes.NewReader(htlc.OnionBlob[:])
	iterator, err := processor.ReconstructHopIterator(
		onionReader, htlc.RHash[:], blindingInfo,
	)
	if err != nil {
		return nil, nil, err
	}

	payload, _, err := iterator.HopPayload()
	if err != nil {
		return nil, nil, err
	}

	// Transform onion blob for the next hop.
	var onionBlob [lnwire.OnionPacketSize]byte
	buf := bytes.NewBuffer(onionBlob[0:0])
	err = iterator.EncodeNextHop(buf)
	if err != nil {
		return nil, nil, err
	}

	return payload, onionBlob[:], nil
}

// lookupAMPPreimage returns the child preimage of an incoming AMP HTLC that
// pays to us as the exit hop, if the invoice registry has already settled it.
// AMP invoices have no invoice-level preimage, so the child preimage can only
// be found on the settled invoice HTLC, identified by the set ID carried in
// the onion payload.
func lookupAMPPreimage(registry Registry, payload *hop.Payload,
	hash lntypes.Hash) (lntypes.Preimage, bool, error) {

	if !payload.FwdInfo.IsExit() || payload.AMP == nil {
		return lntypes.Preimage{}, false, nil
	}

	return registry.LookupAMPHtlcPreimage(
		context.Background(), payload.AMP.SetID(), hash,
	)
}

// lookupInvoicePreimage returns the preimage only when this exact ordinary
// invoice HTLC has already released it.
func lookupInvoicePreimage(registry Registry, hash lntypes.Hash,
	circuitKey models.CircuitKey) (lntypes.Preimage, bool, error) {

	invoice, err := registry.LookupInvoice(context.Background(), hash)
	switch {
	case errors.Is(err, invoices.ErrInvoiceNotFound),
		errors.Is(err, invoices.ErrNoInvoicesCreated):

		return lntypes.Preimage{}, false, nil

	case err != nil:
		return lntypes.Preimage{}, false, err

	case invoice.IsAMP():
		return lntypes.Preimage{}, false, nil
	}

	htlc, ok := invoice.Htlcs[circuitKey]
	if !ok || !htlc.State.PreimageReleased() {
		return lntypes.Preimage{}, false, nil
	}

	preimage := invoice.Terms.PaymentPreimage
	if preimage == nil {
		return lntypes.Preimage{}, false, errors.New(
			"settled invoice missing payment preimage",
		)
	}
	if !preimage.Matches(hash) {
		return lntypes.Preimage{}, false,
			invoices.ErrInvoicePreimageMismatch
	}

	return *preimage, true, nil
}

// resolveExitHopHtlcAtExpiry atomically returns a released preimage or makes
// an accepted exit-hop HTLC terminal in the invoice registry.
func resolveExitHopHtlcAtExpiry(registry Registry, payload *hop.Payload,
	hash lntypes.Hash, key models.CircuitKey) (lntypes.Preimage, bool,
	error) {

	if !payload.FwdInfo.IsExit() {
		return lntypes.Preimage{}, false, nil
	}

	var setID *[32]byte
	if payload.AMP != nil {
		id := payload.AMP.SetID()
		setID = &id
	}

	return registry.ResolveExitHopHtlcAtExpiry(
		context.Background(), hash, setID, key,
	)
}

// A compile time assertion to ensure htlcIncomingContestResolver meets the
// ContractResolver interface.
var _ htlcContractResolver = (*htlcIncomingContestResolver)(nil)

// findAndapplyPreimage performs a non-blocking read to find the preimage for
// the incoming HTLC. If found, it will be applied to the resolver. This method
// is used for the resolver to decide whether it wants to transform into a
// success resolver during launching.
//
// NOTE: Since we have two places to query the preimage, we need to check both
// the preimage db and the invoice db to look up the preimage.
func (h *htlcIncomingContestResolver) findAndapplyPreimage() (bool, error) {
	// Decode the hop payload up front; both the known-preimage path and the
	// registry lookup below rely on the decoded final-hop details.
	payload, _, err := h.decodePayload()

	// Query to see if we already know the preimage.
	cachedPreimage, cached := h.PreimageDB.LookupPreimage(h.htlc.RHash)

	// Without a valid payload, only the preimage cache can recover the
	// HTLC.
	if err != nil {
		if cached {
			return h.applyPreimage(cachedPreimage)
		}

		h.log.Errorf("Cannot decode payload of htlc %v", h.HtlcPoint())

		// If we cannot decode the payload, we will return a nil error
		// and let it to be handled in `Resolve`.
		return false, nil
	}

	// Exit early if this is not the exit hop, which means we are not the
	// payment receiver and don't have the preimage.
	if !payload.FwdInfo.IsExit() {
		if cached {
			return h.applyPreimage(cachedPreimage)
		}

		return false, nil
	}

	// A recorded settlement for this exact circuit takes precedence over
	// current admission policy. This also recovers a preimage after a crash
	// between invoice settlement and swapping in the success resolver.
	preimage, ok, err := lookupInvoicePreimage(
		h.Registry, h.htlc.RHash, models.CircuitKey{
			ChanID: h.ShortChanID,
			HtlcID: h.htlc.HtlcIndex,
		},
	)
	if err != nil {
		return false, err
	}
	if ok {
		return h.applyPreimage(preimage)
	}

	// AMP child preimages aren't stored in the preimage beacon, so use the
	// registry's side-effect-free lookup to check whether it already
	// settled this HTLC as part of its set.
	applied, err := h.applyAMPPreimage(payload)
	if err != nil || applied {
		return applied, err
	}

	// Current policy still rejects new invalid final-hop HTLCs. The
	// timestamp exception recovers settlements made by an older version
	// before
	// this admission rule existed.
	if h.invalidFinalHtlc(payload, h.broadcastHeight) &&
		!isTimestampExpiry(h.htlcExpiry) {

		return false, nil
	}

	if cached {
		return h.applyPreimage(cachedPreimage)
	}

	// Launch is called repeatedly and doesn't know the current chain
	// height. Leave all mutating invoice processing to Resolve, which
	// registers for block epochs before notifying the registry.
	return false, nil
}
