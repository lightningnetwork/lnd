package contractcourt

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/txscript/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/labels"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnutils"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/sweep"
	"github.com/lightningnetwork/lnd/tlv"
)

// errInvalidSpendDetails identifies malformed notifier spend data.
var errInvalidSpendDetails = errors.New("invalid spend details")

// errInvalidSuccessResolver identifies malformed success resolver state.
var errInvalidSuccessResolver = errors.New("invalid success resolver")

// htlcSuccessResolver is a resolver that's capable of sweeping an incoming
// HTLC output on-chain. If this is the remote party's commitment, we'll sweep
// it directly from the commitment output *immediately*. If this is our
// commitment, we'll first broadcast the success transaction, then send it to
// the incubator for sweeping. That's it, no need to send any clean up
// messages.
//
// TODO(roasbeef): don't need to broadcast?
type htlcSuccessResolver struct {
	// htlcResolution is the incoming HTLC resolution for this HTLC. It
	// contains everything we need to properly resolve this HTLC.
	htlcResolution lnwallet.IncomingHtlcResolution

	// outputIncubating returns true if we've sent the output to the output
	// incubator (utxo nursery). In case the htlcResolution has non-nil
	// SignDetails, it means we will let the Sweeper handle broadcasting
	// the secondd-level transaction, and sweeping its output. In this case
	// we let this field indicate whether we need to broadcast the
	// second-level tx (false) or if it has confirmed and we must sweep the
	// second-level output (true).
	outputIncubating bool

	// broadcastHeight is the height that the original contract was
	// broadcast to the main-chain at. We'll use this value to bound any
	// historical queries to the chain for spends/confirmations.
	broadcastHeight uint32

	// htlc contains information on the htlc that we are resolving on-chain.
	htlc channeldb.HTLC

	// chanType denotes the type of channel the HTLC belongs to.
	chanType channeldb.ChannelType

	// currentReport stores the current state of the resolver for reporting
	// over the rpc interface. This should only be reported in case we have
	// a non-nil SignDetails on the htlcResolution, otherwise the nursery
	// will produce reports.
	currentReport ContractReport

	// reportLock prevents concurrent access to the resolver report.
	reportLock sync.Mutex

	contractResolverKit

	htlcLeaseResolver
}

// newSuccessResolver instanties a new htlc success resolver.
func newSuccessResolver(res lnwallet.IncomingHtlcResolution,
	broadcastHeight uint32, htlc channeldb.HTLC,
	chanType channeldb.ChannelType,
	resCfg ResolverConfig) *htlcSuccessResolver {

	h := &htlcSuccessResolver{
		contractResolverKit: *newContractResolverKit(resCfg),
		htlcResolution:      res,
		broadcastHeight:     broadcastHeight,
		htlc:                htlc,
		chanType:            chanType,
	}

	h.initReport()
	h.initLogger(fmt.Sprintf("%T(%v)", h, h.outpoint()))

	return h
}

// outpoint returns the outpoint of the HTLC output we're attempting to sweep.
func (h *htlcSuccessResolver) outpoint() wire.OutPoint {
	// The primary key for this resolver will be the outpoint of the HTLC
	// on the commitment transaction itself. If this is our commitment,
	// then the output can be found within the signed success tx,
	// otherwise, it's just the ClaimOutpoint.
	if h.htlcResolution.SignedSuccessTx != nil {
		return h.htlcResolution.SignedSuccessTx.TxIn[0].PreviousOutPoint
	}

	return h.htlcResolution.ClaimOutpoint
}

// ResolverKey returns an identifier which should be globally unique for this
// particular resolver within the chain the original contract resides within.
//
// NOTE: Part of the ContractResolver interface.
func (h *htlcSuccessResolver) ResolverKey() []byte {
	key := newResolverID(h.outpoint())
	return key[:]
}

// Resolve attempts to resolve an unresolved incoming HTLC that we know the
// preimage to. If the HTLC is on the commitment of the remote party, then we'll
// simply sweep it directly. Otherwise, we'll hand this off to the utxo nursery
// to do its duty. There is no need to make a call to the invoice registry
// anymore. Every HTLC has already passed through the incoming contest resolver
// and in there the invoice was already marked as settled.
//
// NOTE: Part of the ContractResolver interface.
//
// TODO(yy): refactor the interface method to return an error only.
func (h *htlcSuccessResolver) Resolve() (ContractResolver, error) {
	var err error

	switch {
	// If we're already resolved, then we can exit early.
	case h.IsResolved():
		h.log.Errorf("already resolved")

	// If this is an output on the remote party's commitment transaction,
	// use the direct-spend path to sweep the htlc.
	case h.isRemoteCommitOutput():
		err = h.resolveRemoteCommitOutput()

	// If this is an output on our commitment transaction using post-anchor
	// channel type, it will be handled by the sweeper.
	case h.isZeroFeeOutput():
		err = h.resolveSuccessTx()

	// If this is an output on our own commitment using pre-anchor channel
	// type, we will publish the success tx and offer the output to the
	// nursery.
	default:
		err = h.resolveLegacySuccessTx()
	}

	return nil, err
}

// resolveRemoteCommitOutput handles sweeping an HTLC output on the remote
// commitment with the preimage. In this case we can sweep the output directly,
// and don't have to broadcast a second-level transaction.
func (h *htlcSuccessResolver) resolveRemoteCommitOutput() error {
	h.log.Info("waiting for direct-preimage spend of the htlc to confirm")

	// Wait for the direct-preimage HTLC sweep tx to confirm.
	//
	// TODO(yy): use the result chan returned from `SweepInput`.
	sweepTxDetails, err := waitForSpend(
		&h.htlcResolution.ClaimOutpoint,
		h.htlcResolution.SweepSignDesc.Output.PkScript,
		h.broadcastHeight, h.Notifier, h.quit,
	)
	if err != nil {
		return err
	}
	spendingInput, err := h.validatedSpendInput(sweepTxDetails)
	if err != nil {
		return err
	}

	signDesc := &h.htlcResolution.SweepSignDesc
	if len(signDesc.WitnessScript) == 0 {
		return fmt.Errorf("%w: missing success witness script",
			errInvalidSuccessResolver)
	}
	if h.isTaproot() {
		_, err := txscript.ParseControlBlock(signDesc.ControlBlock)
		if err != nil {
			return fmt.Errorf(
				"%w: invalid success control block: %w",
				errInvalidSuccessResolver, err,
			)
		}
	}

	spendTxID := sweepTxDetails.SpendingTx.TxHash()
	witness := spendingInput.Witness
	if !h.isPreimageSpend(witness) {
		return h.checkpointForeignSpend(spendTxID)
	}

	var preimage lntypes.Preimage
	copy(preimage[:], witness[localPreimageIndex])
	if !preimage.Matches(h.htlc.RHash) {
		return fmt.Errorf("%w: spend preimage does not match HTLC hash",
			errInvalidSuccessResolver)
	}

	// TODO(yy): should also update the `RecoveredBalance` and
	// `LimboBalance` like other paths?

	// Checkpoint the resolver, and write the outcome to disk.
	return h.checkpointClaim(
		h.htlcResolution.ClaimOutpoint,
		&spendTxID,
	)
}

// isPreimageSpend returns true when the witness reveals the expected HTLC
// success leaf and includes a correctly sized preimage.
func (h *htlcSuccessResolver) isPreimageSpend(witness wire.TxWitness) bool {
	if h.isTaproot() {
		return h.isTaprootPreimageSpend(witness)
	}

	if !checkSizeAndIndex(
		witness, expectedLocalWitnessSuccessSize, localPreimageIndex,
	) {

		return false
	}

	return bytes.Equal(
		witness[len(witness)-1],
		h.htlcResolution.SweepSignDesc.WitnessScript,
	)
}

// isTaprootPreimageSpend returns true when the witness reveals the expected
// Taproot HTLC success leaf and includes a correctly sized preimage.
func (h *htlcSuccessResolver) isTaprootPreimageSpend(
	witness wire.TxWitness) bool {

	// A BIP341 annex is an optional trailing witness element and is not
	// part of the tapscript execution stack.
	witness = input.StripTaprootAnnex(witness)
	if !checkSizeAndIndex(
		witness, localTaprootWitnessSuccessSize, localPreimageIndex,
	) {

		return false
	}

	tapScript := witness[len(witness)-2]
	controlBlockBytes := witness[len(witness)-1]
	controlBlock, err := txscript.ParseControlBlock(
		controlBlockBytes,
	)
	expected, expectedErr := txscript.ParseControlBlock(
		h.htlcResolution.SweepSignDesc.ControlBlock,
	)
	if err != nil || expectedErr != nil ||
		controlBlock.LeafVersion != expected.LeafVersion {

		return false
	}

	return bytes.Equal(
		tapScript,
		h.htlcResolution.SweepSignDesc.WitnessScript,
	)
}

// checkpointClaim checkpoints a successful HTLC claim. claimOutpoint is the
// output recovered in the final stage, and spendTxID identifies the transaction
// that spent it. A two-stage claim writes reports for both stages.
func (h *htlcSuccessResolver) checkpointClaim(claimOutpoint wire.OutPoint,
	spendTxID *chainhash.Hash) error {

	// Mark the htlc as final settled.
	err := h.ChainArbitratorConfig.PutFinalHtlcOutcome(
		h.ChannelArbitratorConfig.ShortChanID, h.htlc.HtlcIndex, true,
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
			Settled:  true,
			Offchain: false,
		},
	)

	// Create a resolver report for claiming of the htlc itself.
	amt := btcutil.Amount(h.htlcResolution.SweepSignDesc.Output.Value)
	reports := []*channeldb.ResolverReport{
		{
			OutPoint:        claimOutpoint,
			Amount:          amt,
			ResolverType:    channeldb.ResolverTypeIncomingHtlc,
			ResolverOutcome: channeldb.ResolverOutcomeClaimed,
			SpendTxID:       spendTxID,
		},
	}

	// If we have a success tx, we append a report to represent our first
	// stage claim.
	if h.htlcResolution.SignedSuccessTx != nil {
		// If the SignedSuccessTx is not nil, we are claiming the htlc
		// in two stages, so we need to create a report for the first
		// stage transaction as well.
		spendTxID := claimOutpoint.Hash

		report := &channeldb.ResolverReport{
			OutPoint:        h.outpoint(),
			Amount:          h.htlc.Amt.ToSatoshis(),
			ResolverType:    channeldb.ResolverTypeIncomingHtlc,
			ResolverOutcome: channeldb.ResolverOutcomeFirstStage,
			SpendTxID:       &spendTxID,
		}
		reports = append(reports, report)
	}

	// Finally, we checkpoint the resolver with our report(s).
	h.markResolved()
	return h.Checkpoint(h, reports...)
}

// checkpointForeignSpend checkpoints an HTLC spend as failed when it occurred
// outside the expected success path. Persisting the cleared
// outputIncubating state prevents a restored resolver from offering a phantom
// second-level output to the sweeper.
func (h *htlcSuccessResolver) checkpointForeignSpend(
	spendTxID chainhash.Hash) error {

	h.log.Warnf("HTLC outpoint %v was spent by tx %v outside the "+
		"expected success path", h.outpoint(), spendTxID)

	err := h.ChainArbitratorConfig.PutFinalHtlcOutcome(
		h.ChannelArbitratorConfig.ShortChanID, h.htlc.HtlcIndex, false,
	)
	if err != nil {
		return err
	}

	// The final outcome is a separate durable write. If the resolver
	// checkpoint below fails, only the live resolver state can be restored;
	// retrying records the same failed outcome again.
	report := &channeldb.ResolverReport{
		OutPoint:        h.outpoint(),
		Amount:          h.htlc.Amt.ToSatoshis(),
		ResolverType:    channeldb.ResolverTypeIncomingHtlc,
		ResolverOutcome: channeldb.ResolverOutcomeTimeout,
		SpendTxID:       &spendTxID,
	}

	h.reportLock.Lock()
	previousReport := h.currentReport
	h.currentReport.RecoveredBalance = 0
	h.currentReport.LimboBalance = 0
	h.reportLock.Unlock()

	// A foreign spend leaves no second-level success output to sweep.
	previousIncubating := h.outputIncubating
	h.outputIncubating = false

	// Persist the terminal outcome while unresolved. If resolver removal
	// does not complete during this run, a restart reloads the resolver and
	// retries the terminal transition instead of skipping it as already
	// resolved.
	if err := h.Checkpoint(h, report); err != nil {
		h.outputIncubating = previousIncubating

		h.reportLock.Lock()
		h.currentReport = previousReport
		h.reportLock.Unlock()

		return err
	}

	h.markResolved()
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

// Stop signals the resolver to cancel any current resolution processes, and
// suspend.
//
// NOTE: Part of the ContractResolver interface.
func (h *htlcSuccessResolver) Stop() {
	h.log.Debugf("stopping...")
	defer h.log.Debugf("stopped")

	close(h.quit)
	h.wg.Wait()
}

// report returns a report on the resolution state of the contract.
func (h *htlcSuccessResolver) report() *ContractReport {
	// If the sign details are nil, the report will be created by handled
	// by the nursery.
	if h.htlcResolution.SignDetails == nil {
		return nil
	}

	h.reportLock.Lock()
	defer h.reportLock.Unlock()
	cpy := h.currentReport
	return &cpy
}

func (h *htlcSuccessResolver) initReport() {
	// We create the initial report. This will only be reported for
	// resolvers not handled by the nursery.
	finalAmt := h.htlc.Amt.ToSatoshis()
	if h.htlcResolution.SignedSuccessTx != nil {
		finalAmt = btcutil.Amount(
			h.htlcResolution.SignedSuccessTx.TxOut[0].Value,
		)
	}

	h.currentReport = ContractReport{
		Outpoint:       h.htlcResolution.ClaimOutpoint,
		Type:           ReportOutputIncomingHtlc,
		Amount:         finalAmt,
		MaturityHeight: h.htlcResolution.CsvDelay,
		LimboBalance:   finalAmt,
		Stage:          1,
	}
}

// Encode writes an encoded version of the ContractResolver into the passed
// Writer.
//
// NOTE: Part of the ContractResolver interface.
func (h *htlcSuccessResolver) Encode(w io.Writer) error {
	// First we'll encode our inner HTLC resolution.
	if err := encodeIncomingResolution(w, &h.htlcResolution); err != nil {
		return err
	}

	// Next, we'll write out the fields that are specified to the contract
	// resolver.
	if err := binary.Write(w, endian, h.outputIncubating); err != nil {
		return err
	}
	if err := binary.Write(w, endian, h.IsResolved()); err != nil {
		return err
	}
	if err := binary.Write(w, endian, h.broadcastHeight); err != nil {
		return err
	}
	if _, err := w.Write(h.htlc.RHash[:]); err != nil {
		return err
	}

	// We encode the sign details last for backwards compatibility.
	err := encodeSignDetails(w, h.htlcResolution.SignDetails)
	if err != nil {
		return err
	}

	return nil
}

// newSuccessResolverFromReader attempts to decode an encoded ContractResolver
// from the passed Reader instance, returning an active ContractResolver
// instance.
func newSuccessResolverFromReader(r io.Reader, resCfg ResolverConfig) (
	*htlcSuccessResolver, error) {

	h := &htlcSuccessResolver{
		contractResolverKit: *newContractResolverKit(resCfg),
	}

	// First we'll decode our inner HTLC resolution.
	if err := decodeIncomingResolution(r, &h.htlcResolution); err != nil {
		return nil, err
	}

	// Next, we'll read all the fields that are specified to the contract
	// resolver.
	if err := binary.Read(r, endian, &h.outputIncubating); err != nil {
		return nil, err
	}

	var resolved bool
	if err := binary.Read(r, endian, &resolved); err != nil {
		return nil, err
	}
	if resolved {
		h.markResolved()
	}

	if err := binary.Read(r, endian, &h.broadcastHeight); err != nil {
		return nil, err
	}
	if _, err := io.ReadFull(r, h.htlc.RHash[:]); err != nil {
		return nil, err
	}

	// Sign details is a new field that was added to the htlc resolution,
	// so it is serialized last for backwards compatibility. We try to read
	// it, but don't error out if there are not bytes left.
	signDetails, err := decodeSignDetails(r)
	if err == nil {
		h.htlcResolution.SignDetails = signDetails
	} else if err != io.EOF && err != io.ErrUnexpectedEOF {
		return nil, err
	}

	h.initReport()
	h.initLogger(fmt.Sprintf("%T(%v)", h, h.outpoint()))

	return h, nil
}

// Supplement adds additional information to the resolver that is required
// before Resolve() is called.
//
// NOTE: Part of the htlcContractResolver interface.
func (h *htlcSuccessResolver) Supplement(htlc channeldb.HTLC) {
	h.htlc = htlc

	// Direct remote-commit resolvers are decoded before the full HTLC is
	// supplemented, so refresh the amount that was unavailable on disk.
	if h.htlcResolution.SignedSuccessTx == nil {
		amount := htlc.Amt.ToSatoshis()

		h.reportLock.Lock()
		h.currentReport.Amount = amount
		h.currentReport.LimboBalance = amount
		h.reportLock.Unlock()
	}
}

// HtlcPoint returns the htlc's outpoint on the commitment tx.
//
// NOTE: Part of the htlcContractResolver interface.
func (h *htlcSuccessResolver) HtlcPoint() wire.OutPoint {
	return h.htlcResolution.HtlcPoint()
}

// SupplementState allows the user of a ContractResolver to supplement it with
// state required for the proper resolution of a contract. This restores the
// channel type which is needed to select the correct witness type for
// production taproot channels after restart.
//
// NOTE: Part of the ContractResolver interface.
func (h *htlcSuccessResolver) SupplementState(state *chanstate.OpenChannel) {
	h.htlcLeaseResolver.SupplementState(state)
	h.chanType = state.ChanType
}

// SupplementDeadline does nothing for an incoming htlc resolver.
//
// NOTE: Part of the htlcContractResolver interface.
func (h *htlcSuccessResolver) SupplementDeadline(_ fn.Option[int32]) {
}

// A compile time assertion to ensure htlcSuccessResolver meets the
// ContractResolver interface.
var _ htlcContractResolver = (*htlcSuccessResolver)(nil)

// isRemoteCommitOutput returns a bool to indicate whether the htlc output is
// on the remote commitment.
func (h *htlcSuccessResolver) isRemoteCommitOutput() bool {
	// If we don't have a success transaction, then this means that this is
	// an output on the remote party's commitment transaction.
	return h.htlcResolution.SignedSuccessTx == nil
}

// isZeroFeeOutput returns a boolean indicating whether the htlc output is from
// a anchor-enabled channel, which uses the sighash SINGLE|ANYONECANPAY.
func (h *htlcSuccessResolver) isZeroFeeOutput() bool {
	// If we have non-nil SignDetails, this means it has a 2nd level HTLC
	// transaction that is signed using sighash SINGLE|ANYONECANPAY (the
	// case for anchor type channels). In this case we can re-sign it and
	// attach fees at will.
	return h.htlcResolution.SignedSuccessTx != nil &&
		h.htlcResolution.SignDetails != nil
}

// isSigHashDefault returns true when the second-level HTLC transaction
// was signed with SigHashDefault. See isSecondLevelSigHashDefault.
func (h *htlcSuccessResolver) isSigHashDefault() bool {
	return isSecondLevelSigHashDefault(
		h.htlcResolution.SignDetails, h.chanType,
	)
}

// secondLevelResolutionBlob returns the aux resolution blob to sweep the
// output of the confirmed second-level HTLC success tx with.
//
// For a pre-signed SigHashDefault second-level tx the blob is resolved anew
// against that transaction: it is the exact transaction that confirmed, and
// the aux resolver needs it to re-anchor its proofs. The AuxResolver is a
// daemon-global option (present on every resolver whenever tapd is attached,
// regardless of channel type), and SigHashDefault second-level txs only
// exist on aux/custom (taproot asset) channels, so the gate guarantees this
// never runs for a non-custom channel.
//
// In every other case the blob resolved at force close time is returned
// unchanged. That includes aux channels whose second-level txs are signed
// with SINGLE|ANYONECANPAY: the sweeper rebuilds those with extra inputs, so
// the transaction that confirms is not the one we hold, and a blob resolved
// against ours would point at a transaction that never made it on chain.
func (h *htlcSuccessResolver) secondLevelResolutionBlob(
	witType input.WitnessType, spendingHeight uint32) fn.Option[tlv.Blob] {

	resolutionBlob := h.htlcResolution.ResolutionBlob
	if !h.isSigHashDefault() {
		return resolutionBlob
	}

	h.AuxResolver.WhenSome(func(a lnwallet.AuxContractResolver) {
		secondLevelTx := h.htlcResolution.SignedSuccessTx
		secondLevelReq, err := h.buildSecondLevelResolveReq(
			witType, secondLevelTx, spendingHeight,
		)
		if err != nil {
			h.log.Errorf("Unable to build second-level success "+
				"ResolveReq (htlcID=%v): %v, falling back "+
				"to original blob", h.htlc.HtlcIndex, err)

			return
		}

		resolveBlob := a.ResolveContract(*secondLevelReq)
		if err := resolveBlob.Err(); err != nil {
			h.log.Errorf("Unable to re-resolve aux blob for "+
				"second-level success output sweep "+
				"(htlcID=%v): %v, falling back to original "+
				"blob, output sweep may fail aux proof "+
				"verification", h.htlc.HtlcIndex, err)

			return
		}

		h.log.Infof("re-resolved aux blob for second-level success "+
			"output sweep (htlcID=%v, secondLevelTxid=%v)",
			h.htlc.HtlcIndex, secondLevelTx.TxHash())

		resolutionBlob = resolveBlob.OkToSome()
	})

	return resolutionBlob
}

// buildSecondLevelResolveReq returns a ResolutionReq targeting the
// just-confirmed second-level HTLC tx. The fast path clones the
// ResolveReq preserved on htlcResolution at force-close time and updates
// only the fields that differ for a second-level sweep. The slow path
// (used when the resolver was recovered from the briefcase and the
// in-memory ResolveReq is gone) reconstructs the request from historical
// channel state.
func (h *htlcSuccessResolver) buildSecondLevelResolveReq(
	witType input.WitnessType, secondLevelTx *wire.MsgTx,
	spendingHeight uint32) (*lnwallet.ResolutionReq, error) {

	if h.htlcResolution.ResolveReq != nil {
		req := *h.htlcResolution.ResolveReq
		req.Type = witType
		req.SecondLevel = fn.Some(lnwallet.SecondLevelInfo{
			Tx:          secondLevelTx,
			BlockHeight: spendingHeight,
		})

		return &req, nil
	}

	chanState, err := h.FetchHistoricalChannel()
	if err != nil {
		return nil, fmt.Errorf("fetch historical channel: %w", err)
	}

	return lnwallet.NewSecondLevelResolveReq(
		chanState, &h.htlc, h.htlcResolution.SignDetails,
		h.htlcResolution.SweepSignDesc, h.htlcResolution.CsvDelay,
		h.broadcastHeight, secondLevelTx, spendingHeight, witType,
	)
}

// publishSuccessTx directly broadcasts the pre-signed second-level HTLC
// success transaction. This is used when the transaction was signed with
// SigHashDefault (baked-in fees), where the sweeper's normal tx-rebuilding
// flow would invalidate the peer's signature. The anchor output appended
// to the second-level tx is handed over alongside it so the sweeper can
// CPFP the parent once it is in the mempool.
func (h *htlcSuccessResolver) publishSuccessTx() error {
	parentTx := h.htlcResolution.SignedSuccessTx
	h.log.Infof("publishing pre-signed 2nd-level HTLC success tx=%v "+
		"(SigHashDefault, baked-in fees)", parentTx.TxHash())

	// The CPFP anchor at index 1 is the parent's only fee-bumping path.
	// The deadline is the HTLC's refund timeout so the sweeper prioritises
	// confirmation before the HTLC expires.
	anchor, budget, err := secondLevelAnchorInput(
		parentTx, h.htlcResolution.SweepSignDesc,
		preSignedTxFee(parentTx, h.htlcResolution.SignDetails),
		h.broadcastHeight, h.Budget, h.log,
	)
	if err != nil {
		return err
	}

	// The sweeper watches the commitment HTLC output the tx spends: a
	// confirmed spend of it is what tells it the tx confirmed, or that
	// it never will.
	return h.publishPreSignedHtlcTx(sweep.PreSignedTxRequest{
		Tx: parentTx,
		SpentOutputs: []*wire.TxOut{
			h.htlcResolution.SignDetails.SignDesc.Output,
		},
		HeightHint: h.broadcastHeight,
		Label: labels.MakeLabel(
			labels.LabelTypeChannelClose, &h.ShortChanID,
		),
		Anchor:         anchor,
		Budget:         budget,
		DeadlineHeight: fn.Some(int32(h.htlc.RefundTimeout)),
	})
}

// isTaproot returns true if the resolver is for a taproot output.
func (h *htlcSuccessResolver) isTaproot() bool {
	return txscript.IsPayToTaproot(
		h.htlcResolution.SweepSignDesc.Output.PkScript,
	)
}

// isTaprootFinal returns true if the htlc output is from a final taproot
// channel.
func (h *htlcSuccessResolver) isTaprootFinal() bool {
	return h.chanType.IsTaprootFinal()
}

// validatedSpendInput returns the transaction input reported to spend this
// resolver's HTLC outpoint after validating the notifier data.
func (h *htlcSuccessResolver) validatedSpendInput(
	spend *chainntnfs.SpendDetail) (*wire.TxIn, error) {

	switch {
	case spend == nil:
		return nil, fmt.Errorf("%w: missing spend detail for %v",
			errInvalidSpendDetails, h.outpoint())

	case spend.SpendingTx == nil:
		return nil, fmt.Errorf("%w: missing spending tx for %v",
			errInvalidSpendDetails, h.outpoint())

	case spend.SpenderInputIndex >= uint32(len(spend.SpendingTx.TxIn)):
		return nil, fmt.Errorf("%w: spender input index %d out of "+
			"range", errInvalidSpendDetails,
			spend.SpenderInputIndex)
	}

	spendingInput := spend.SpendingTx.TxIn[spend.SpenderInputIndex]
	if spendingInput == nil {
		return nil, fmt.Errorf("%w: spender input %d is nil",
			errInvalidSpendDetails, spend.SpenderInputIndex)
	}
	if spendingInput.PreviousOutPoint != h.outpoint() {
		return nil, fmt.Errorf("%w: input %v, expected %v",
			errInvalidSpendDetails, spendingInput.PreviousOutPoint,
			h.outpoint())
	}

	return spendingInput, nil
}

// matchSecondLevelOutput checks whether the transaction spending the
// commitment HTLC created the output expected by our sweep descriptor.
//
// The HTLC input uses SINGLE|ANYONECANPAY, so it commits to the transaction
// output at the same index. A match returns that output's actual outpoint.
func (h *htlcSuccessResolver) matchSecondLevelOutput(
	spendingTx *wire.MsgTx,
	outputIndex uint32) (wire.OutPoint, bool, error) {

	var zeroOutpoint wire.OutPoint
	if spendingTx == nil {
		return zeroOutpoint, false, fmt.Errorf(
			"%w: missing spending tx", errInvalidSpendDetails,
		)
	}

	expected := h.htlcResolution.SweepSignDesc.Output
	if expected == nil {
		return zeroOutpoint, false, fmt.Errorf(
			"%w: missing expected output for %v",
			errInvalidSuccessResolver, h.outpoint(),
		)
	}

	// The success output should be at the same index as the HTLC input
	// being spent. If that output is missing, this cannot be our success
	// tx.
	if outputIndex >= uint32(len(spendingTx.TxOut)) {
		return zeroOutpoint, false, nil
	}

	actual := spendingTx.TxOut[outputIndex]
	if actual == nil {
		return zeroOutpoint, false, fmt.Errorf(
			"%w: output %d is nil", errInvalidSpendDetails,
			outputIndex,
		)
	}

	// The spender consumed the HTLC, but only an exact value/script match
	// gives us a second-level success output that our sweep descriptor can
	// spend.
	if actual.Value != expected.Value ||
		!bytes.Equal(actual.PkScript, expected.PkScript) {

		return zeroOutpoint, false, nil
	}

	return wire.OutPoint{
		Hash:  spendingTx.TxHash(),
		Index: outputIndex,
	}, true, nil
}

// sweepRemoteCommitOutput creates a sweep request to sweep the HTLC output on
// the remote commitment via the direct preimage-spend.
func (h *htlcSuccessResolver) sweepRemoteCommitOutput() error {
	// Before we can craft out sweeping transaction, we need to create an
	// input which contains all the items required to add this input to a
	// sweeping transaction, and generate a witness.
	var inp input.Input

	switch {
	case h.isTaprootFinal():
		inp = lnutils.Ptr(input.MakeTaprootHtlcSucceedInputFinal(
			&h.htlcResolution.ClaimOutpoint,
			&h.htlcResolution.SweepSignDesc,
			h.htlcResolution.Preimage[:],
			h.broadcastHeight,
			h.htlcResolution.CsvDelay,
			input.WithResolutionBlob(
				h.htlcResolution.ResolutionBlob,
			),
		))
	case h.isTaproot():
		inp = lnutils.Ptr(input.MakeTaprootHtlcSucceedInput(
			&h.htlcResolution.ClaimOutpoint,
			&h.htlcResolution.SweepSignDesc,
			h.htlcResolution.Preimage[:],
			h.broadcastHeight,
			h.htlcResolution.CsvDelay,
			input.WithResolutionBlob(
				h.htlcResolution.ResolutionBlob,
			),
		))
	default:
		inp = lnutils.Ptr(input.MakeHtlcSucceedInput(
			&h.htlcResolution.ClaimOutpoint,
			&h.htlcResolution.SweepSignDesc,
			h.htlcResolution.Preimage[:],
			h.broadcastHeight,
			h.htlcResolution.CsvDelay,
		))
	}

	// Calculate the budget for this sweep.
	budget := calculateBudget(
		btcutil.Amount(inp.SignDesc().Output.Value),
		h.Budget.DeadlineHTLCRatio,
		h.Budget.DeadlineHTLC,
	)

	deadline := fn.Some(int32(h.htlc.RefundTimeout))

	log.Infof("%T(%x): offering direct-preimage HTLC output to sweeper "+
		"with deadline=%v, budget=%v", h, h.htlc.RHash[:],
		h.htlc.RefundTimeout, budget)

	// We'll now offer the direct preimage HTLC to the sweeper.
	_, err := h.Sweeper.SweepInput(
		inp,
		sweep.Params{
			Budget:         budget,
			DeadlineHeight: deadline,
		},
	)

	return err
}

// sweepSuccessTx attempts to sweep the second level success tx.
func (h *htlcSuccessResolver) sweepSuccessTx() error {
	var secondLevelInput input.HtlcSecondLevelAnchorInput
	if h.isTaproot() {
		secondLevelInput = input.MakeHtlcSecondLevelSuccessTaprootInput(
			h.htlcResolution.SignedSuccessTx,
			h.htlcResolution.SignDetails, h.htlcResolution.Preimage,
			h.broadcastHeight, input.WithResolutionBlob(
				h.htlcResolution.ResolutionBlob,
			),
		)
	} else {
		secondLevelInput = input.MakeHtlcSecondLevelSuccessAnchorInput(
			h.htlcResolution.SignedSuccessTx,
			h.htlcResolution.SignDetails, h.htlcResolution.Preimage,
			h.broadcastHeight,
		)
	}

	// Calculate the budget for this sweep.
	value := btcutil.Amount(secondLevelInput.SignDesc().Output.Value)
	budget := calculateBudget(
		value, h.Budget.DeadlineHTLCRatio, h.Budget.DeadlineHTLC,
	)

	// The deadline would be the CLTV in this HTLC output. If we are the
	// initiator of this force close, with the default
	// `IncomingBroadcastDelta`, it means we have 10 blocks left when going
	// onchain.
	deadline := fn.Some(int32(h.htlc.RefundTimeout))

	h.log.Infof("offering second-level HTLC success tx to sweeper with "+
		"deadline=%v, budget=%v", h.htlc.RefundTimeout, budget)

	// We'll now offer the second-level transaction to the sweeper.
	_, err := h.Sweeper.SweepInput(
		&secondLevelInput,
		sweep.Params{
			Budget:         budget,
			DeadlineHeight: deadline,
		},
	)

	return err
}

// sweepSuccessTxOutput attempts to sweep the output of the second level
// success tx. If the second-level success output cannot be found, Resolve will
// checkpoint the foreign spend through the normal resolver-removal path.
func (h *htlcSuccessResolver) sweepSuccessTxOutput() error {
	h.log.Debugf("sweeping output %v from 2nd-level HTLC success tx",
		h.htlcResolution.ClaimOutpoint)

	// This should be non-blocking as we will only attempt to sweep the
	// output when the second level tx has already been confirmed. In other
	// words, waitForSpend will return immediately.
	commitSpend, err := waitForSpend(
		&h.htlcResolution.SignedSuccessTx.TxIn[0].PreviousOutPoint,
		h.htlcResolution.SignDetails.SignDesc.Output.PkScript,
		h.broadcastHeight, h.Notifier, h.quit,
	)
	if err != nil {
		return err
	}
	_, err = h.validatedSpendInput(commitSpend)
	if err != nil {
		return err
	}
	secondLevelOutpoint, matches, err := h.matchSecondLevelOutput(
		commitSpend.SpendingTx, commitSpend.SpenderInputIndex,
	)
	if err != nil {
		return err
	}
	if !matches {
		// A resolver restored from a checkpoint written before
		// commitment spend validation may have outputIncubating set
		// without an expected second-level output.
		//
		// launchResolvers completes before the resolveContract
		// goroutines start. If Launch marks the resolver resolved,
		// resolveContract skips it and cannot remove it from the log.
		// Return without a phantom sweep so Resolve can receive the
		// historical spend and own checkpointing and cleanup.
		return nil
	}

	// The HTLC success tx has a CSV lock that we must wait for, and if
	// this is a lease enforced channel and we're the imitator, we may need
	// to wait for longer.
	waitHeight := h.deriveWaitHeight(h.htlcResolution.CsvDelay, commitSpend)

	// Now that the sweeper has broadcasted the second-level transaction,
	// it has confirmed, and we have checkpointed our state, we'll sweep
	// the second level output. We report the resolver has moved the next
	// stage.
	h.reportLock.Lock()
	h.currentReport.Stage = 2
	h.currentReport.MaturityHeight = waitHeight
	h.reportLock.Unlock()

	if h.hasCLTV() {
		log.Infof("%T(%x): waiting for CSV and CLTV lock to expire at "+
			"height %v", h, h.htlc.RHash[:], waitHeight)
	} else {
		log.Infof("%T(%x): waiting for CSV lock to expire at height %v",
			h, h.htlc.RHash[:], waitHeight)
	}

	// Let the sweeper sweep the second-level output now that the
	// CSV/CLTV locks have expired.
	var witType input.StandardWitnessType
	switch {
	case h.isTaprootFinal():
		witType = input.TaprootHtlcAcceptedSuccessSecondLevelFinal
	case h.isTaproot():
		witType = input.TaprootHtlcAcceptedSuccessSecondLevel
	default:
		witType = input.HtlcAcceptedSuccessSecondLevel
	}

	resolutionBlob := h.secondLevelResolutionBlob(
		witType, uint32(commitSpend.SpendingHeight),
	)

	inp := h.makeSweepInput(
		&secondLevelOutpoint, witType,
		input.LeaseHtlcAcceptedSuccessSecondLevel,
		&h.htlcResolution.SweepSignDesc,
		h.htlcResolution.CsvDelay, uint32(commitSpend.SpendingHeight),
		h.htlc.RHash, resolutionBlob,
	)

	// Calculate the budget for this sweep.
	budget := calculateBudget(
		btcutil.Amount(inp.SignDesc().Output.Value),
		h.Budget.NoDeadlineHTLCRatio,
		h.Budget.NoDeadlineHTLC,
	)

	log.Infof("%T(%x): offering second-level success tx output to sweeper "+
		"with no deadline and budget=%v at height=%v", h,
		h.htlc.RHash[:], budget, waitHeight)

	// TODO(yy): use the result chan returned from SweepInput.
	_, err = h.Sweeper.SweepInput(
		inp,
		sweep.Params{
			Budget: budget,

			// For second level success tx, there's no rush to get
			// it confirmed, so we use a nil deadline.
			DeadlineHeight: fn.None[int32](),
		},
	)

	return err
}

// resolveLegacySuccessTx handles an HTLC output from a pre-anchor type channel
// by broadcasting the second-level success transaction.
func (h *htlcSuccessResolver) resolveLegacySuccessTx() error {
	// Otherwise we'll publish the second-level transaction directly and
	// offer the resolution to the nursery to handle.
	h.log.Infof("broadcasting legacy second-level success tx: %v",
		h.htlcResolution.SignedSuccessTx.TxHash())

	// We'll now broadcast the second layer transaction so we can kick off
	// the claiming process.
	//
	// TODO(yy): offer it to the sweeper instead.
	label := labels.MakeLabel(
		labels.LabelTypeChannelClose, &h.ShortChanID,
	)
	err := h.PublishTx(h.htlcResolution.SignedSuccessTx, label)
	if err != nil {
		return err
	}

	// Fast-forward to resolve the output from the success tx if the it has
	// already been sent to the UtxoNursery.
	if h.outputIncubating {
		return h.resolveSuccessTxOutput(h.htlcResolution.ClaimOutpoint)
	}

	h.log.Infof("incubating incoming htlc output")

	// Send the output to the incubator.
	err = h.IncubateOutputs(
		h.ChanPoint, fn.None[lnwallet.OutgoingHtlcResolution](),
		fn.Some(h.htlcResolution),
		h.broadcastHeight, fn.Some(int32(h.htlc.RefundTimeout)),
		WithChanType(h.chanType),
	)
	if err != nil {
		return err
	}

	// Mark the output as incubating and checkpoint it.
	h.outputIncubating = true
	if err := h.Checkpoint(h); err != nil {
		return err
	}

	// Move to resolve the output.
	return h.resolveSuccessTxOutput(h.htlcResolution.ClaimOutpoint)
}

// resolveSuccessTx waits for the commitment HTLC spend. If it creates the
// expected second-level success output, the resolver sweeps that output;
// otherwise it checkpoints a foreign spend.
func (h *htlcSuccessResolver) resolveSuccessTx() error {
	h.log.Infof("waiting for 2nd-level HTLC success transaction to confirm")

	// Create aliases to make the code more readable.
	outpoint := h.htlcResolution.SignedSuccessTx.TxIn[0].PreviousOutPoint
	pkScript := h.htlcResolution.SignDetails.SignDesc.Output.PkScript

	// Wait for the second level transaction to confirm.
	commitSpend, err := waitForSpend(
		&outpoint, pkScript, h.broadcastHeight, h.Notifier, h.quit,
	)
	if err != nil {
		return err
	}
	_, err = h.validatedSpendInput(commitSpend)
	if err != nil {
		return err
	}
	secondLevelOutpoint, matches, err := h.matchSecondLevelOutput(
		commitSpend.SpendingTx, commitSpend.SpenderInputIndex,
	)
	if err != nil {
		return err
	}

	spendTxID := commitSpend.SpendingTx.TxHash()
	if !matches {
		return h.checkpointForeignSpend(spendTxID)
	}

	// If the 2nd-stage sweeping has already been started, we can
	// fast-forward to start the resolving process for the stage two
	// output.
	if h.outputIncubating {
		return h.resolveSuccessTxOutput(secondLevelOutpoint)
	}

	// Now that the second-level transaction has confirmed, we checkpoint
	// the state so we'll go to the next stage in case of restarts.
	h.outputIncubating = true
	if err := h.Checkpoint(h); err != nil {
		log.Errorf("unable to Checkpoint: %v", err)
		return err
	}

	h.log.Infof("2nd-level HTLC success tx=%v confirmed", spendTxID)

	// Send the sweep request for the output from the success tx.
	if err := h.sweepSuccessTxOutput(); err != nil {
		return err
	}

	return h.resolveSuccessTxOutput(secondLevelOutpoint)
}

// resolveSuccessTxOutput waits for the spend of the output from the 2nd-level
// success tx.
func (h *htlcSuccessResolver) resolveSuccessTxOutput(op wire.OutPoint) error {
	// To wrap this up, we'll wait until the second-level transaction has
	// been spent, then fully resolve the contract.
	log.Infof("%T(%x): waiting for second-level HTLC output to be spent "+
		"after csv_delay=%v", h, h.htlc.RHash[:],
		h.htlcResolution.CsvDelay)

	spend, err := waitForSpend(
		&op, h.htlcResolution.SweepSignDesc.Output.PkScript,
		h.broadcastHeight, h.Notifier, h.quit,
	)
	if err != nil {
		return err
	}

	h.reportLock.Lock()
	h.currentReport.RecoveredBalance = h.currentReport.LimboBalance
	h.currentReport.LimboBalance = 0
	h.reportLock.Unlock()

	return h.checkpointClaim(op, spend.SpenderTxHash)
}

// Launch creates an input based on the details of the incoming htlc resolution
// and offers it to the sweeper.
func (h *htlcSuccessResolver) Launch() (err error) {
	if !h.tryMarkLaunched() {
		h.log.Tracef("already launched")
		return nil
	}
	defer func() {
		if err != nil {
			h.resetLaunched()
		}
	}()

	h.log.Debugf("launching resolver...")

	switch {
	// If we're already resolved, then we can exit early.
	case h.IsResolved():
		h.log.Errorf("already resolved")
		return nil

	// If this is an output on the remote party's commitment transaction,
	// use the direct-spend path.
	case h.isRemoteCommitOutput():
		return h.sweepRemoteCommitOutput()

	// If this is an anchor type channel, we now sweep either the
	// second-level success tx or the output from the second-level success
	// tx.
	case h.isZeroFeeOutput():
		// If the second-level success tx has confirmed, offer the
		// output to the sweeper.
		if h.outputIncubating {
			return h.sweepSuccessTxOutput()
		}

		// When the peer signed with SigHashDefault the pre-signed
		// second-level tx has baked-in fees and cannot be modified
		// (adding wallet inputs would invalidate the signature).
		// Publish it directly instead of going through the sweeper.
		if h.isSigHashDefault() {
			// A synchronous failure here means the sweeper did
			// not accept the request, so nothing is tracking the
			// tx and no other component retries. Clear the
			// launched flag so the next Launch attempt can retry
			// instead of no-op'ing until restart.
			err := h.publishSuccessTx()
			if err != nil {
				h.clearLaunched()
			}

			return err
		}

		// Otherwise, sweep the second level tx.
		return h.sweepSuccessTx()

	// If this is a legacy channel type, the output is handled by the
	// nursery via the Resolve so we do nothing here.
	//
	// TODO(yy): handle the legacy output by offering it to the sweeper.
	default:
		return nil
	}
}
