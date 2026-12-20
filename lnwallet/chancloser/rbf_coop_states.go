package chancloser

import (
	"bytes"
	"fmt"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwallet/types"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/protofsm"
	"github.com/lightningnetwork/lnd/tlv"
)

var (
	// ErrInvalidStateTransition is returned when we receive an unexpected
	// event for a given state.
	ErrInvalidStateTransition = fmt.Errorf("invalid state transition")

	// ErrTooManySigs is returned when we receive too many sigs from the
	// remote party in the ClosingSigs message.
	ErrTooManySigs = fmt.Errorf("too many sigs received")

	// ErrNoSig is returned when we receive no sig from the remote party.
	ErrNoSig = fmt.Errorf("no sig received")

	// ErrUnknownFinalBalance is returned if we're unable to determine the
	// final channel balance after a flush.
	ErrUnknownFinalBalance = fmt.Errorf("unknown final balance")

	// ErrRemoteCannotPay is returned if the remote party cannot pay the
	// pay for the fees when it sends a signature.
	ErrRemoteCannotPay = fmt.Errorf("remote cannot pay fees")

	// ErrNonFinalSequence is returned if we receive a non-final sequence
	// from the remote party for their signature.
	ErrNonFinalSequence = fmt.Errorf("received non-final sequence")

	// ErrCloserNoClosee is returned if our balance is dust, but the remote
	// party includes our output.
	ErrCloserNoClosee = fmt.Errorf("expected CloserNoClosee sig")

	// ErrCloserAndClosee is returned when we expect a sig covering both
	// outputs, it isn't present.
	ErrCloserAndClosee = fmt.Errorf("expected CloserAndClosee sig")

	// ErrWrongLocalScript is returned when the remote party sends a
	// ClosingComplete message that doesn't carry our last local script
	// sent.
	ErrWrongLocalScript = fmt.Errorf("wrong local script")

	// ErrAuxScriptChange is returned when the remote party changes its
	// delivery script within a close negotiation of an aux channel. The
	// aux shutdown records are bound to the script they were sent with,
	// so a new script requires a new shutdown message.
	ErrAuxScriptChange = fmt.Errorf("aux channel delivery script can " +
		"only change with a new shutdown message")

	// ErrAuxChanInfoMissing is returned when an aux closer is configured
	// without the channel info it needs.
	ErrAuxChanInfoMissing = fmt.Errorf("aux closer set without chan info")

	// ErrAuxCloseTemplate is returned when a close transaction of an aux
	// channel doesn't carry the outputs of the aux close template, which
	// is what the aux closer signed its asset state for.
	ErrAuxCloseTemplate = fmt.Errorf("close tx doesn't match the aux " +
		"close template")

	// ErrTaprootShutdownNonceMissing is returned when a taproot channel
	// receives a shutdown message without the required nonce.
	ErrTaprootShutdownNonceMissing = fmt.Errorf("shutdown nonce " +
		"required for taproot channel RBF flow")
)

// ProtocolEvent is a special interface used to create the equivalent of a
// sum-type, but using a "sealed" interface. Protocol events can be used as
// input to trigger a state transition, and also as output to trigger a new set
// of events into the very same state machine.
type ProtocolEvent interface {
	protocolSealed()
}

// ProtocolEvents is a special type constraint that enumerates all the possible
// protocol events. This is used mainly as type-level documentation, and may
// also be useful to constraint certain state transition functions.
type ProtocolEvents interface {
	SendShutdown | ShutdownReceived | ShutdownComplete | ChannelFlushed |
		SendOfferEvent | OfferReceivedEvent | LocalSigReceived |
		SpendEvent | LocalCloseReq | CancelPendingOffer
}

// SpendEvent indicates that a transaction spending the funding outpoint has
// been confirmed in the main chain.
type SpendEvent struct {
	// Tx is the spending transaction that has been confirmed.
	Tx *wire.MsgTx

	// BlockHeight is the height of the block that confirmed the
	// transaction.
	BlockHeight uint32
}

// protocolSealed indicates that this struct is a ProtocolEvent instance.
func (s *SpendEvent) protocolSealed() {}

// SendShutdown indicates that the user wishes to co-op close the channel, so we
// should send a new shutdown message to the remote party.
//
// transition:
//   - fromState: ChannelActive
//   - toState: ChannelFlushing
type SendShutdown struct {
	// DeliveryAddr is the address we'd like to receive the funds to. If
	// None, then a new addr will be generated.
	DeliveryAddr fn.Option[lnwire.DeliveryAddress]

	// IdealFeeRate is the ideal fee rate we'd like to use for the closing
	// attempt.
	IdealFeeRate chainfee.SatPerVByte

	// CloseeNonce is the nonce we'll send in the shutdown message. The
	// remote party will use this when they create their closing transaction
	// (when they act as closer). Only present for taproot channels.
	CloseeNonce fn.Option[lnwire.Musig2Nonce]
}

// protocolSealed indicates that this struct is a ProtocolEvent instance.
func (s *SendShutdown) protocolSealed() {}

// PendingLocalOffer holds a fee-bump request buffered while the state machine
// cannot yet send a new closing_complete offer.
type PendingLocalOffer struct {
	// TargetFeeRate is the requested fee rate for the next offer.
	TargetFeeRate chainfee.SatPerVByte

	// Seq identifies the caller request so a cancelled caller only retracts
	// its own unstarted bump.
	Seq uint64
}

// LocalCloseReq represents a local cooperative close or fee-bump request. It
// is valid in every state of the RBF closer, avoiding out-of-band state polling
// and blocking waits.
type LocalCloseReq struct {
	// DeliveryAddr is the address we'd like to receive the funds to on the
	// initial shutdown. Ignored once shutdown has already begun.
	DeliveryAddr fn.Option[lnwire.DeliveryAddress]

	// TargetFeeRate is the explicit fee rate requested by the caller, or
	// None when resuming a shutdown from persisted state.
	TargetFeeRate fn.Option[chainfee.SatPerVByte]

	// Seq uniquely identifies this request when buffered.
	Seq uint64
}

// protocolSealed indicates that this struct is a ProtocolEvent instance.
func (l *LocalCloseReq) protocolSealed() {}

// CancelPendingOffer retracts a buffered fee-bump request if it has not yet
// been sent and still matches Seq.
type CancelPendingOffer struct {
	Seq uint64
}

// protocolSealed indicates that this struct is a ProtocolEvent instance.
func (c *CancelPendingOffer) protocolSealed() {}

// ShutdownReceived indicates that we received a shutdown event so we need to
// enter the flushing state.
//
// transition:
//   - fromState: ChannelActive
//   - toState: ChannelFlushing
type ShutdownReceived struct {
	// ShutdownScript is the script the remote party wants to use to
	// shutdown.
	ShutdownScript lnwire.DeliveryAddress

	// CustomRecords is the set of custom records the remote party
	// included in its shutdown message.
	CustomRecords lnwire.CustomRecords

	// BlockHeight is the height at which the shutdown message was
	// received. This is used for channel leases to determine if a co-op
	// close can occur.
	BlockHeight uint32

	// RemoteShutdownNonce is the closee nonce from the remote party's
	// shutdown message. We'll use this when signing our closing transaction
	// (when we act as closer). Only present for taproot channels.
	RemoteShutdownNonce fn.Option[lnwire.Musig2Nonce]
}

// protocolSealed indicates that this struct is a ProtocolEvent instance.
func (s *ShutdownReceived) protocolSealed() {}

// ShutdownComplete is an event that indicates the channel has been fully
// shutdown. At this point, we'll go to the ChannelFlushing state so we can
// wait for all pending updates to be gone from the channel.
//
// transition:
//   - fromState: ShutdownPending
//   - toState: ChannelFlushing
type ShutdownComplete struct {
}

// protocolSealed indicates that this struct is a ProtocolEvent instance.
func (s *ShutdownComplete) protocolSealed() {}

// ShutdownBalances holds the local+remote balance once the channel has been
// fully flushed.
type ShutdownBalances struct {
	// LocalBalance is the local balance of the channel.
	LocalBalance lnwire.MilliSatoshi

	// RemoteBalance is the remote balance of the channel.
	RemoteBalance lnwire.MilliSatoshi
}

// unknownBalance is a special variable used to denote an unknown channel
// balance (channel not fully flushed yet).
var unknownBalance = ShutdownBalances{}

// ChannelFlushed is an event that indicates the channel has been fully flushed
// can we can now start closing negotiation.
//
// transition:
//   - fromState: ChannelFlushing
//   - toState: ClosingNegotiation
type ChannelFlushed struct {
	// ShutdownBalances is the balances of the channel once it has been
	// flushed. We tie this to the ChannelFlushed state as this may not be
	// the same as the starting value.
	ShutdownBalances
}

// protocolSealed indicates that this struct is a ProtocolEvent instance.
func (c *ChannelFlushed) protocolSealed() {}

// SendOfferEvent is a self-triggered event that transitions us from the
// LocalCloseStart state to the LocalOfferSent state. This kicks off the new
// signing process for the co-op close process.
//
// transition:
//   - fromState: LocalCloseStart
//   - toState: LocalOfferSent
type SendOfferEvent struct {
	// TargetFeeRate is the fee rate we'll use for the closing transaction.
	TargetFeeRate chainfee.SatPerVByte
}

// protocolSealed indicates that this struct is a ProtocolEvent instance.
func (s *SendOfferEvent) protocolSealed() {}

// LocalSigReceived is an event that indicates we've received a signature from
// the remote party, which signs our the co-op close transaction at our
// specified fee rate.
//
// transition:
//   - fromState: LocalOfferSent
//   - toState: ClosePending
type LocalSigReceived struct {
	// SigMsg is the sig message we received from the remote party.
	SigMsg lnwire.ClosingSig
}

// protocolSealed indicates that this struct is a ProtocolEvent instance.
func (s *LocalSigReceived) protocolSealed() {}

// OfferReceivedEvent is an event that indicates we've received an offer from
// the remote party. This applies to the RemoteCloseStart state.
//
// transition:
//   - fromState: RemoteCloseStart
//   - toState: ClosePending
type OfferReceivedEvent struct {
	// SigMsg is the signature message we received from the remote party.
	SigMsg lnwire.ClosingComplete
}

// protocolSealed indicates that this struct is a ProtocolEvent instance.
func (s *OfferReceivedEvent) protocolSealed() {}

// CloseSigner is an interface that abstracts away the details of the signing
// new coop close transactions.
type CloseSigner interface {
	// CreateCloseProposal creates a new co-op close proposal in the form
	// of a valid signature, the chainhash of the final txid, and our final
	// balance in the created state.
	CreateCloseProposal(proposedFee btcutil.Amount,
		localDeliveryScript []byte, remoteDeliveryScript []byte,
		closeOpt ...lnwallet.ChanCloseOpt) (input.Signature,
		*wire.MsgTx, btcutil.Amount, error)

	// CompleteCooperativeClose persistently "completes" the cooperative
	// close by producing a fully signed co-op close transaction.
	CompleteCooperativeClose(localSig, remoteSig input.Signature,
		localDeliveryScript, remoteDeliveryScript []byte,
		proposedFee btcutil.Amount,
		closeOpt ...lnwallet.ChanCloseOpt) (*wire.MsgTx, btcutil.Amount,
		error)
}

// ChanStateObserver is an interface used to observe state changes that occur
// in a channel. This can be used to figure out if we're able to send a
// shutdown message or not.
type ChanStateObserver interface {
	// NoDanglingUpdates returns true if there are no dangling updates in
	// the channel. In other words, there are no active update messages
	// that haven't already been covered by a commit sig.
	NoDanglingUpdates() bool

	// DisableIncomingAdds instructs the channel link to disable process new
	// incoming add messages.
	DisableIncomingAdds() error

	// DisableOutgoingAdds instructs the channel link to disable process
	// new outgoing add messages.
	DisableOutgoingAdds() error

	// DisableChannel attempts to disable a channel (marking it ineligible
	// to forward), and also sends out a network update to disable the
	// channel.
	DisableChannel() error

	// MarkCoopBroadcasted persistently marks that the channel
	// close transaction has been broadcast. The tx MUST be
	// non-nil; callers must not invoke this until a concrete
	// close tx has been constructed.
	MarkCoopBroadcasted(*wire.MsgTx, bool) error

	// MarkShutdownSent persists the given ShutdownInfo. The existence of
	// the ShutdownInfo represents the fact that the Shutdown message has
	// been sent by us and so should be re-sent on re-establish.
	MarkShutdownSent(deliveryAddr []byte, isInitiator bool) error

	// FinalBalances is the balances of the channel once it has been
	// flushed. If Some, then this indicates that the channel is now in a
	// state where it's always flushed, so we can accelerate the state
	// transitions.
	FinalBalances() fn.Option[ShutdownBalances]
}

// ChanInfo exposes the live channel state that's needed to drive the aux
// closer hooks. Unlike the rest of the Environment, the values returned by
// these methods may change while the channel is still active (commit fee
// updates, new commitment blobs), so they're only read once the channel has
// been flushed.
type ChanInfo interface {
	// IsInitiator returns true if we're the initiator of the channel.
	IsInitiator() bool

	// CommitFee returns the commitment fee for the current commitment
	// state.
	CommitFee() btcutil.Amount

	// LocalCommitmentBlob may return the auxiliary data storage blob for
	// the local commitment transaction.
	LocalCommitmentBlob() fn.Option[tlv.Blob]

	// FundingBlob may return the auxiliary data storage blob related to
	// funding details for the channel.
	FundingBlob() fn.Option[tlv.Blob]

	// LocalBalanceDust returns true if the local balance will be dust
	// on the co-op close transaction, along with the local dust limit.
	LocalBalanceDust() (bool, btcutil.Amount)

	// RemoteBalanceDust returns true if the remote balance will be dust
	// on the co-op close transaction, along with the remote dust limit.
	RemoteBalanceDust() (bool, btcutil.Amount)
}

// Environment is a set of dependencies that a state machine may need to carry
// out the logic for a given state transition. All fields are to be considered
// immutable, and will be fixed for the lifetime of the state machine.
type Environment struct {
	// ChainParams is the chain parameters for the channel.
	ChainParams chaincfg.Params

	// ChanPeer is the peer we're attempting to close the channel with.
	ChanPeer btcec.PublicKey

	// ChanPoint is the channel point of the active channel.
	ChanPoint wire.OutPoint

	// ChanID is the channel ID of the channel we're attempting to close.
	ChanID lnwire.ChannelID

	// ShortChanID is the short channel ID of the channel we're attempting
	// to close.
	Scid lnwire.ShortChannelID

	// ChanType is the type of channel we're attempting to close.
	ChanType channeldb.ChannelType

	// BlockHeight is the current block height.
	BlockHeight uint32

	// DefaultFeeRate is the fee we'll use for the closing transaction if
	// the user didn't specify an ideal fee rate. This may happen if the
	// remote party is the one that initiates the co-op close.
	DefaultFeeRate chainfee.SatPerVByte

	// ThawHeight is the height at which the channel will be thawed. If
	// this is None, then co-op close can occur at any moment.
	ThawHeight fn.Option[uint32]

	// RemoteUprontShutdown is the upfront shutdown addr of the remote
	// party. We'll use this to validate if the remote peer is authorized to
	// close the channel with the sent addr or not.
	RemoteUpfrontShutdown fn.Option[lnwire.DeliveryAddress]

	// LocalUprontShutdown is our upfront shutdown address. If Some, then
	// we'll default to using this.
	LocalUpfrontShutdown fn.Option[lnwire.DeliveryAddress]

	// NewDeliveryScript is a function that returns a new delivery script.
	// This is used if we don't have an upfront shutdown addr, and no addr
	// was specified at closing time.
	NewDeliveryScript func() (lnwire.DeliveryAddress, error)

	// FeeEstimator is the fee estimator we'll use to determine the fee in
	// satoshis we'll pay given a local and/or remote output.
	FeeEstimator CoopFeeEstimator

	// AuxCloser is an optional aux closer that's consulted for the custom
	// records to include in our shutdown message, and for the extra
	// outputs to add to the close transaction.
	AuxCloser fn.Option[AuxChanCloser]

	// ChanInfo exposes the channel state the aux closer hooks need. This
	// must be set if AuxCloser is set.
	ChanInfo ChanInfo

	// DeliveryAddrInternalKey returns the taproot internal key of a local
	// delivery address, if it's a taproot address that belongs to our
	// wallet. The aux closer needs the key to prove that our delivery
	// output doesn't commit to any assets. If nil, no key is looked up.
	DeliveryAddrInternalKey func(lnwire.DeliveryAddress) (
		fn.Option[btcec.PublicKey], error)

	// ChanObserver is an interface used to observe state changes to the
	// channel. We'll use this to figure out when/if we can send certain
	// messages.
	ChanObserver ChanStateObserver

	// CloseSigner is the signer we'll use to sign the close transaction.
	// This is a part of the ChannelFlushed state, as the channel state
	// we'll be signing can only be determined once the channel has been
	// flushed.
	CloseSigner CloseSigner

	// LocalMusigSession is the MuSig2 session used when we're creating our
	// own closing transaction (acting as the closer) in the RBF flow. This
	// is optional and only used for taproot channels.
	LocalMusigSession MusigSession

	// RemoteMusigSession is the MuSig2 session used when we're creating the
	// remote party's closing transaction (acting as the closee) in the RBF
	// flow. This is optional and only used for taproot channels.
	RemoteMusigSession MusigSession
}

// Name returns the name of the environment. This is used to uniquely identify
// the environment of related state machines. For this state machine, the name
// is based on the channel ID.
func (e *Environment) Name() string {
	return fmt.Sprintf("rbf_chan_closer(%v)", e.ChanPoint)
}

// IsTaproot returns true if this is a taproot channel. A channel is considered
// taproot if both the LocalMusigSession and RemoteMusigSession are set.
func (e *Environment) IsTaproot() bool {
	return e.LocalMusigSession != nil && e.RemoteMusigSession != nil
}

// hasAuxCloser returns true if an aux closer is configured and the channel
// is one the aux closer handles, which is a channel with a tapscript root.
// The ChanInfo is required alongside the aux closer, as the aux hooks can't
// be driven without it.
func (e *Environment) hasAuxCloser() (bool, error) {
	if e.AuxCloser.IsNone() || !e.ChanType.HasTapscriptRoot() {
		return false, nil
	}
	if e.ChanInfo == nil {
		return false, ErrAuxChanInfoMissing
	}

	return true, nil
}

// auxShutdownReq builds the aux shutdown request for our delivery address.
func (e *Environment) auxShutdownReq(
	localAddr lnwire.DeliveryAddress) (types.AuxShutdownReq, error) {

	var internalKey fn.Option[btcec.PublicKey]
	if e.DeliveryAddrInternalKey != nil {
		var err error
		internalKey, err = e.DeliveryAddrInternalKey(localAddr)
		if err != nil {
			return types.AuxShutdownReq{}, fmt.Errorf("unable to "+
				"fetch delivery addr internal key: %w", err)
		}
	}

	return types.AuxShutdownReq{
		ChanPoint:   e.ChanPoint,
		ShortChanID: e.Scid,
		Initiator:   e.ChanInfo.IsInitiator(),
		InternalKey: internalKey,
		CommitBlob:  e.ChanInfo.LocalCommitmentBlob(),
		FundingBlob: e.ChanInfo.FundingBlob(),
	}, nil
}

// shutdownCustomRecords returns the custom records the aux closer wants to
// include in a shutdown message that uses the given local delivery address.
func (e *Environment) shutdownCustomRecords(
	localAddr lnwire.DeliveryAddress) (lnwire.CustomRecords, error) {

	hasAux, err := e.hasAuxCloser()
	if err != nil || !hasAux {
		return nil, err
	}

	req, err := e.auxShutdownReq(localAddr)
	if err != nil {
		return nil, err
	}

	var records lnwire.CustomRecords
	err = fn.MapOptionZ(e.AuxCloser, func(aux AuxChanCloser) error {
		auxRecords, err := aux.ShutdownBlob(req)
		if err != nil {
			return err
		}

		auxRecords.WhenSome(func(r lnwire.CustomRecords) {
			records = r
		})

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("unable to fetch aux shutdown "+
			"records: %w", err)
	}

	return records, nil
}

// auxCloseShape returns the fee-independent shape of the aux close outputs,
// which is needed to estimate the weight of the close transaction.
func (e *Environment) auxCloseShape(
	terms *CloseChannelTerms) (fn.Option[AuxCloseShape], error) {

	hasAux, err := e.hasAuxCloser()
	if err != nil || !hasAux {
		return fn.None[AuxCloseShape](), err
	}

	req, err := e.auxShutdownReq(terms.LocalDeliveryScript)
	if err != nil {
		return fn.None[AuxCloseShape](), err
	}

	var shape fn.Option[AuxCloseShape]
	err = fn.MapOptionZ(e.AuxCloser, func(aux AuxChanCloser) error {
		auxShape, err := aux.AuxCloseShape(types.AuxCloseShapeDesc{
			AuxShutdownReq: req,
		})
		if err != nil {
			return err
		}

		shape = auxShape

		return nil
	})
	if err != nil {
		return fn.None[AuxCloseShape](), fmt.Errorf("unable to fetch "+
			"aux close shape: %w", err)
	}

	return shape, nil
}

// closeOutputs returns the local and remote close outputs as the aux closer
// sees them: the settled commitment balances (including any anchor value the
// initiator regains), paired with the delivery script and shutdown records of
// each party. The outputs are always populated, as even a dust BTC balance
// may carry value in custom channel terms.
func (e *Environment) closeOutputs(
	terms *CloseChannelTerms) (types.CloseOutput, types.CloseOutput) {

	localBalance := terms.LocalBalance.ToSatoshis()
	remoteBalance := terms.RemoteBalance.ToSatoshis()
	if e.ChanType.HasAnchors() {
		if e.ChanInfo.IsInitiator() {
			localBalance += 2 * lnwallet.AnchorSize
		} else {
			remoteBalance += 2 * lnwallet.AnchorSize
		}
	}

	_, localDust := e.ChanInfo.LocalBalanceDust()
	_, remoteDust := e.ChanInfo.RemoteBalanceDust()

	localOut := types.CloseOutput{
		Amt:             localBalance,
		DustLimit:       localDust,
		PkScript:        terms.LocalDeliveryScript,
		ShutdownRecords: terms.LocalCustomRecords,
	}
	remoteOut := types.CloseOutput{
		Amt:             remoteBalance,
		DustLimit:       remoteDust,
		PkScript:        terms.RemoteDeliveryScript,
		ShutdownRecords: terms.RemoteCustomRecords,
	}

	return localOut, remoteOut
}

// closeTemplate asks the aux closer for the outputs it adds to the close
// transactions of the negotiation, and records the output scripts of the
// close transaction those produce without a fee. Every close transaction of
// the negotiation needs to carry these scripts, in this order, as the aux
// closer signed its asset state for exactly these outputs at these indexes.
func (e *Environment) closeTemplate(
	terms *CloseChannelTerms) (fn.Option[CloseTemplate], error) {

	none := fn.None[CloseTemplate]()

	hasAux, err := e.hasAuxCloser()
	if err != nil || !hasAux {
		return none, err
	}

	req, err := e.auxShutdownReq(terms.LocalDeliveryScript)
	if err != nil {
		return none, err
	}

	templateDesc := types.AuxCloseTemplateDesc{
		AuxShutdownReq:        req,
		LocalDeliveryScript:   terms.LocalDeliveryScript,
		LocalShutdownRecords:  terms.LocalCustomRecords,
		RemoteDeliveryScript:  terms.RemoteDeliveryScript,
		RemoteShutdownRecords: terms.RemoteCustomRecords,
	}

	var outputs fn.Option[AuxCloseOutputs]
	err = fn.MapOptionZ(e.AuxCloser, func(aux AuxChanCloser) error {
		auxOutputs, err := aux.AuxCloseTemplate(templateDesc)
		if err != nil {
			return err
		}

		outputs = auxOutputs

		return nil
	})
	if err != nil {
		return none, fmt.Errorf("unable to fetch aux close template: "+
			"%w", err)
	}

	// The concrete outputs must match the shape that is used to estimate
	// the fees, otherwise the fees we sign for are off.
	shape, err := e.auxCloseShape(terms)
	if err != nil {
		return none, err
	}
	if err := validateAuxShape(shape, outputs); err != nil {
		return none, err
	}

	var template fn.Option[CloseTemplate]
	err = fn.MapOptionZ(outputs, func(outs AuxCloseOutputs) error {
		closeTx, err := e.closeTxForFee(
			terms, 0, fn.None[lntypes.ChannelParty](), outputs,
		)
		if err != nil {
			return err
		}

		// The wallet can omit an auxiliary output when its owner's
		// balance is dust. Reject that layout before using it as the
		// template for signing.
		if err := checkAuxCloseOutputs(closeTx, outs); err != nil {
			return err
		}

		template = fn.Some(CloseTemplate{
			Outputs: outs,
			PkScripts: fn.Map(
				closeTx.TxOut, func(o *wire.TxOut) []byte {
					return o.PkScript
				},
			),
		})

		return nil
	})
	if err != nil {
		return none, fmt.Errorf("unable to build aux close template: "+
			"%w", err)
	}

	return template, nil
}

// checkAuxCloseOutputs requires a transaction output for every auxiliary
// script. A combined Bitcoin and asset output can satisfy this requirement.
func checkAuxCloseOutputs(closeTx *wire.MsgTx, outputs AuxCloseOutputs) error {
	scriptCounts := make(map[string]int, len(closeTx.TxOut))
	for _, output := range closeTx.TxOut {
		scriptCounts[string(output.PkScript)]++
	}

	for _, output := range outputs.ExtraCloseOutputs {
		script := string(output.PkScript)
		if scriptCounts[script] == 0 {
			return fmt.Errorf("%w: missing auxiliary output %x",
				ErrAuxCloseTemplate, output.PkScript)
		}
		scriptCounts[script]--
	}

	return nil
}

// closeTxForFee builds the close transaction that pays the given fee, paid by
// the given party (the initiator if None), and carries the given aux outputs.
// This is the transaction the channel would sign for the same inputs, but
// without the signature.
func (e *Environment) closeTxForFee(terms *CloseChannelTerms,
	closeFee btcutil.Amount, payer fn.Option[lntypes.ChannelParty],
	auxOutputs fn.Option[AuxCloseOutputs]) (*wire.MsgTx, error) {

	localBalance, remoteBalance, err := lnwallet.CoopCloseBalance(
		e.ChanType, e.ChanInfo.IsInitiator(), closeFee,
		terms.LocalBalance.ToSatoshis(),
		terms.RemoteBalance.ToSatoshis(), e.ChanInfo.CommitFee(),
		payer,
	)
	if err != nil {
		return nil, err
	}

	_, localDust := e.ChanInfo.LocalBalanceDust()
	_, remoteDust := e.ChanInfo.RemoteBalanceDust()

	var txOpts []lnwallet.CloseTxOpt
	auxOutputs.WhenSome(func(outs AuxCloseOutputs) {
		txOpts = append(
			txOpts,
			lnwallet.WithExtraTxCloseOutputs(
				outs.ExtraCloseOutputs,
			),
			lnwallet.WithCustomTxSort(outs.CustomSort),
		)
	})

	return lnwallet.CreateCooperativeCloseTx(
		wire.TxIn{PreviousOutPoint: e.ChanPoint}, localDust,
		remoteDust, localBalance, remoteBalance,
		terms.LocalDeliveryScript, terms.RemoteDeliveryScript,
		txOpts...,
	)
}

// localCanPayFees returns true if we can propose a close transaction that
// pays the given absolute fee. For an aux channel the transaction also needs
// to keep the output structure of the aux close template: if the fee drops
// or merges away our own output, the asset state the aux closer signed for
// doesn't apply to the transaction, and the remote party needs to be the
// closer instead.
func (e *Environment) localCanPayFees(terms *CloseChannelTerms,
	absoluteFee btcutil.Amount) bool {

	if !terms.LocalCanPayFees(absoluteFee) {
		return false
	}

	if terms.AuxTemplate.IsNone() {
		return true
	}

	closeTx, err := e.closeTxForFee(
		terms, absoluteFee, fn.Some(lntypes.Local), terms.auxOutputs(),
	)
	if err != nil {
		chancloserLog.Warnf("ChannelPoint(%v): unable to build close "+
			"tx for fee=%v: %v", e.ChanPoint, absoluteFee, err)

		return false
	}

	if err := terms.checkAuxCloseTemplate(closeTx); err != nil {
		chancloserLog.Infof("ChannelPoint(%v): can't pay fee=%v as "+
			"the closer: %v", e.ChanPoint, absoluteFee, err)

		return false
	}

	return true
}

// auxCloseOpts maps the aux close outputs to the options that make the
// channel include them in the close transaction.
func auxCloseOpts(outputs fn.Option[AuxCloseOutputs]) []lnwallet.ChanCloseOpt {
	var opts []lnwallet.ChanCloseOpt
	outputs.WhenSome(func(outs AuxCloseOutputs) {
		opts = append(
			opts,
			lnwallet.WithExtraCloseOutputs(outs.ExtraCloseOutputs),
			lnwallet.WithCustomCoopSort(outs.CustomSort),
		)
	})

	return opts
}

// ProtocolOutbox is the outbox event type of the coop close state machine.
// Its effects go out as daemon events, so it emits no outbox events.
type ProtocolOutbox struct{}

// CloseStateTransition is the StateTransition type specific to the coop close
// state machine.
type CloseStateTransition = protofsm.StateTransition[
	ProtocolEvent, ProtocolOutbox, *Environment,
]

// ProtocolState is our sum-type ish interface that represents the current
// protocol state.
type ProtocolState interface {
	// protocolStateSealed is a special method that is used to seal the
	// interface (only types in this package can implement it).
	protocolStateSealed()

	// IsTerminal returns true if the target state is a terminal state.
	IsTerminal() bool

	// ProcessEvent takes a protocol event, and implements a state
	// transition for the state.
	ProcessEvent(ProtocolEvent, *Environment) (*CloseStateTransition, error)

	// String returns the name of the state.
	String() string
}

// AsymmetricPeerState is an extension of the normal ProtocolState interface
// that gives a caller a hit on if the target state should process an incoming
// event or not.
type AsymmetricPeerState interface {
	ProtocolState

	// ShouldRouteTo returns true if the target state should process the
	// target event.
	ShouldRouteTo(ProtocolEvent) bool
}

// ProtocolStates is a special type constraint that enumerates all the possible
// protocol states.
type ProtocolStates interface {
	ChannelActive | ShutdownPending | ChannelFlushing | ClosingNegotiation |
		LocalCloseStart | LocalOfferSent | RemoteCloseStart |
		ClosePending | CloseFin | CloseErr
}

// ChannelActive is the base state for the channel closer state machine. In
// this state, we haven't begun the shutdown process yet, so the channel is
// still active. Receiving the ShutdownSent or ShutdownReceived events will
// transition us to the ChannelFushing state.
//
// When we transition to this state, we emit a DaemonEvent to send the shutdown
// message if we received one ourselves. Alternatively, we may send out a new
// shutdown if we're initiating it for the very first time.
//
// transition:
//   - fromState: None
//   - toState: ChannelFlushing
//
// input events:
//   - SendShutdown
//   - ShutdownReceived
type ChannelActive struct {
}

// String returns the name of the state for ChannelActive.
func (c *ChannelActive) String() string {
	return "ChannelActive"
}

// IsTerminal returns true if the target state is a terminal state.
func (c *ChannelActive) IsTerminal() bool {
	return false
}

// protocolSealed indicates that this struct is a ProtocolEvent instance.
func (c *ChannelActive) protocolStateSealed() {}

// ShutdownScripts is a set of scripts that we'll use to co-op close the
// channel.
type ShutdownScripts struct {
	// LocalDeliveryScript is the script that we'll send our settled
	// channel funds to.
	LocalDeliveryScript lnwire.DeliveryAddress

	// RemoteDeliveryScript is the script that we'll send the remote
	// party's settled channel funds to.
	RemoteDeliveryScript lnwire.DeliveryAddress
}

// ShutdownCustomRecords is the set of custom records that both parties
// included in their shutdown messages. An aux closer uses these to derive the
// extra outputs of the close transaction.
type ShutdownCustomRecords struct {
	// LocalCustomRecords are the custom records we sent in our shutdown
	// message.
	LocalCustomRecords lnwire.CustomRecords

	// RemoteCustomRecords are the custom records the remote party sent
	// in its shutdown message.
	RemoteCustomRecords lnwire.CustomRecords
}

// ShutdownPending is the state we enter into after we've sent or received the
// shutdown message. If we sent the shutdown, then we'll wait for the remote
// party to send a shutdown. Otherwise, if we received it, then we'll send our
// shutdown then go to the next state.
//
// transition:
//   - fromState: ChannelActive
//   - toState: ChannelFlushing
//
// input events:
//   - SendShutdown
//   - ShutdownReceived
type ShutdownPending struct {
	// ShutdownScripts store the set of scripts we'll use to initiate a coop
	// close.
	ShutdownScripts

	// ShutdownCustomRecords are the custom records exchanged in the
	// shutdown messages so far.
	ShutdownCustomRecords

	// IdealFeeRate is the ideal fee rate we'd like to use for the closing
	// attempt.
	IdealFeeRate fn.Option[chainfee.SatPerVByte]

	// EarlyRemoteOffer is the offer we received from the remote party
	// before we received their shutdown message. We'll stash it to process
	// later.
	EarlyRemoteOffer fn.Option[OfferReceivedEvent]

	// NonceState tracks the nonces exchanged during shutdown for taproot
	// channels.
	NonceState NonceState

	// LocalCloseRequested is true once a local close or restart shutdown
	// has been initiated.
	LocalCloseRequested bool

	// PendingBump holds a fee-bump request that arrived while shutdown was
	// already pending.
	PendingBump fn.Option[PendingLocalOffer]
}

// String returns the name of the state for ShutdownPending.
func (s *ShutdownPending) String() string {
	return "ShutdownPending"
}

// IsTerminal returns true if the target state is a terminal state.
func (s *ShutdownPending) IsTerminal() bool {
	return false
}

// protocolStateSealed indicates that this struct is a ProtocolEvent instance.
func (s *ShutdownPending) protocolStateSealed() {}

// ChannelFlushing is the state we enter into after we've received or sent a
// shutdown message. In this state, we wait the ChannelFlushed event, after
// which we'll transition to the CloseReady state.
//
// transition:
//   - fromState: ShutdownPending
//   - toState: ClosingNegotiation
//
// input events:
//   - ShutdownComplete
//   - ShutdownReceived
type ChannelFlushing struct {
	// EarlyRemoteOffer is the offer we received from the remote party
	// before we obtained the local channel flushed event. We'll stash this
	// to process later.
	EarlyRemoteOffer fn.Option[OfferReceivedEvent]

	// ShutdownScripts store the set of scripts we'll use to initiate a coop
	// close.
	ShutdownScripts

	// ShutdownCustomRecords are the custom records exchanged in the
	// shutdown messages.
	ShutdownCustomRecords

	// IdealFeeRate is the ideal fee rate we'd like to use for the closing
	// transaction. Once the channel has been flushed, we'll use this as
	// our target fee rate.
	IdealFeeRate fn.Option[chainfee.SatPerVByte]

	// NonceState tracks the nonces exchanged during shutdown for taproot
	// channels.
	NonceState NonceState

	// LocalCloseRequested is true once a local close or restart shutdown
	// has been initiated.
	LocalCloseRequested bool

	// PendingBump holds a fee-bump request that arrived while the channel
	// was flushing.
	PendingBump fn.Option[PendingLocalOffer]
}

// String returns the name of the state for ChannelFlushing.
func (c *ChannelFlushing) String() string {
	return "ChannelFlushing"
}

// protocolStateSealed indicates that this struct is a ProtocolEvent instance.
func (c *ChannelFlushing) protocolStateSealed() {}

// IsTerminal returns true if the target state is a terminal state.
func (c *ChannelFlushing) IsTerminal() bool {
	return false
}

// ClosingNegotiation is the state we transition to once the channel has been
// flushed. This is actually a composite state that contains one for each side
// of the channel, as the closing process is asymmetric. Once either of the
// peer states reaches the CloseFin state, then the channel is fully closed,
// and we'll transition to that terminal state.
//
// transition:
//   - fromState: ChannelFlushing
//   - toState: CloseFin
//
// input events:
//   - ChannelFlushed
type ClosingNegotiation struct {
	// PeerStates is a composite state that contains the state for both the
	// local and remote parties. Our usage of Dual makes this a special
	// state that allows us to treat two states as a single state. We'll use
	// the ShouldRouteTo method to determine which state route incoming
	// events to.
	PeerState lntypes.Dual[AsymmetricPeerState]

	// CloseChannelTerms is the terms we'll use to close the channel. We
	// hold a value here which is pointed to by the various
	// AsymmetricPeerState instances. This allows us to update this value if
	// the remote peer sends a new address, with each of the state noting
	// the new value via a pointer.
	*CloseChannelTerms

	// candidates records the output metadata for each signed candidate.
	// Replacing it in PeerState does not prevent it from confirming.
	candidates *closeCandidate
}

// closeCandidate is a snapshot of a fully signed close and its output
// metadata. Each negotiation state shares the immutable history.
type closeCandidate struct {
	txid   chainhash.Hash
	result CloseFin
	prior  *closeCandidate
}

// String returns the name of the state for ClosingNegotiation.
func (c *ClosingNegotiation) String() string {
	localState := c.PeerState.GetForParty(lntypes.Local)
	remoteState := c.PeerState.GetForParty(lntypes.Remote)

	return fmt.Sprintf("ClosingNegotiation(local=%v, remote=%v)",
		localState, remoteState)
}

// IsTerminal returns true if the target state is a terminal state.
func (c *ClosingNegotiation) IsTerminal() bool {
	return false
}

// protocolSealed indicates that this struct is a ProtocolEvent instance.
func (c *ClosingNegotiation) protocolStateSealed() {}

// ErrState can be used to introspect into a benign error related to a state
// transition.
type ErrState interface {
	sealed()

	error

	// Err returns an error for the ErrState.
	Err() error
}

// ErrStateCantPayForFee is sent when the local party attempts a fee update
// that they can't actually party for.
type ErrStateCantPayForFee struct {
	localBalance btcutil.Amount

	attemptedFee btcutil.Amount
}

// NewErrStateCantPayForFee returns a new NewErrStateCantPayForFee error.
func NewErrStateCantPayForFee(localBalance,
	attemptedFee btcutil.Amount) *ErrStateCantPayForFee {

	return &ErrStateCantPayForFee{
		localBalance: localBalance,
		attemptedFee: attemptedFee,
	}
}

// sealed makes this a sealed interface.
func (e *ErrStateCantPayForFee) sealed() {
}

// Err returns an error for the ErrState.
func (e *ErrStateCantPayForFee) Err() error {
	return fmt.Errorf("cannot pay for fee of %v, only have %v local "+
		"balance", e.attemptedFee, e.localBalance)
}

// Error returns the error string for the ErrState.
func (e *ErrStateCantPayForFee) Error() string {
	return e.Err().Error()
}

// String returns the string for the ErrStateCantPayForFee.
func (e *ErrStateCantPayForFee) String() string {
	return fmt.Sprintf("ErrStateCantPayForFee(local_balance=%v, "+
		"attempted_fee=%v)", e.localBalance, e.attemptedFee)
}

// NonceState stores the nonces for taproot channel closing using the simplified
// JIT (just-in-time) nonce pattern. With this pattern, shutdown messages only
// contain the sender's closee nonce, and subsequent nonces are sent alongside
// signatures in PartialSigWithNonce fields.
type NonceState struct {
	// LocalCloseeNonce is the nonce we sent in our shutdown message.
	// The remote party will use this when they act as closer.
	LocalCloseeNonce fn.Option[lnwire.Musig2Nonce]

	// RemoteCloseeNonce is the nonce from the remote party's shutdown
	// message. We'll use this when we act as closer.
	RemoteCloseeNonce fn.Option[lnwire.Musig2Nonce]
}

// CloseChannelTerms is a set of terms that we'll use to close the channel. This
// includes the balances of the channel, and the scripts we'll use to send each
// party's funds to.
type CloseChannelTerms struct {
	ShutdownScripts

	ShutdownCustomRecords

	ShutdownBalances

	// NonceState tracks nonces for taproot channels across RBF iterations.
	NonceState NonceState

	// AuxTemplate is the fee-independent part of the close transactions
	// of an aux channel. It's set once the channel is flushed.
	AuxTemplate fn.Option[CloseTemplate]
}

// CloseTemplate is the fee-independent part of the close transactions of
// an aux channel. The aux outputs are requested once per negotiation, and
// every close transaction of the negotiation carries the output scripts of
// the template, in the order of the template. Only the output values change
// with the fee.
type CloseTemplate struct {
	// Outputs are the extra outputs of the aux closer, along with the
	// sort it wants for the close transaction.
	Outputs AuxCloseOutputs

	// PkScripts are the output scripts of the close transaction that
	// pays no fee, in order.
	PkScripts [][]byte
}

// auxOutputs returns the aux outputs every close transaction of the
// negotiation carries.
func (c *CloseChannelTerms) auxOutputs() fn.Option[AuxCloseOutputs] {
	return fn.MapOption(func(t CloseTemplate) AuxCloseOutputs {
		return t.Outputs
	})(c.AuxTemplate)
}

// checkAuxCloseTemplate makes sure the close transaction carries the output
// scripts of the aux close template, in the order of the template. The aux
// closer signed its asset state for exactly these outputs at these indexes,
// so a transaction with any other output structure, such as one where the
// fee dropped or merged away an output, can't be signed.
func (c *CloseChannelTerms) checkAuxCloseTemplate(closeTx *wire.MsgTx) error {
	return fn.MapOptionZ(c.AuxTemplate, func(t CloseTemplate) error {
		if len(closeTx.TxOut) != len(t.PkScripts) {
			return fmt.Errorf("%w: %d outputs, template has %d",
				ErrAuxCloseTemplate, len(closeTx.TxOut),
				len(t.PkScripts))
		}

		for i, txOut := range closeTx.TxOut {
			if bytes.Equal(txOut.PkScript, t.PkScripts[i]) {
				continue
			}

			return fmt.Errorf("%w: output %d pays to %x, "+
				"template has %x", ErrAuxCloseTemplate, i,
				txOut.PkScript, t.PkScripts[i])
		}

		return nil
	})
}

// DeriveCloseTxOuts takes the close terms, and returns the local and remote tx
// out for the close transaction. If an output is dust, then it'll be nil.
func (c *CloseChannelTerms) DeriveCloseTxOuts() (*wire.TxOut, *wire.TxOut) {
	deriveTxOut := func(balance btcutil.Amount,
		pkScript []byte) *wire.TxOut {

		// We'll base the existence of the output on our normal dust
		// check.
		dustLimit := lnwallet.DustLimitForSize(len(pkScript))
		if balance >= dustLimit {
			return &wire.TxOut{
				PkScript: pkScript,
				Value:    int64(balance),
			}
		}

		return nil
	}

	localTxOut := deriveTxOut(
		c.LocalBalance.ToSatoshis(),
		c.LocalDeliveryScript,
	)
	remoteTxOut := deriveTxOut(
		c.RemoteBalance.ToSatoshis(),
		c.RemoteDeliveryScript,
	)

	return localTxOut, remoteTxOut
}

// RemoteAmtIsDust returns true if the remote output is dust.
func (c *CloseChannelTerms) RemoteAmtIsDust() bool {
	return c.RemoteBalance.ToSatoshis() < lnwallet.DustLimitForSize(
		len(c.RemoteDeliveryScript),
	)
}

// LocalAmtIsDust returns true if the local output is dust.
func (c *CloseChannelTerms) LocalAmtIsDust() bool {
	return c.LocalBalance.ToSatoshis() < lnwallet.DustLimitForSize(
		len(c.LocalDeliveryScript),
	)
}

// LocalCanPayFees returns true if the local party can pay the absolute fee
// from their local settled balance.
func (c *CloseChannelTerms) LocalCanPayFees(absoluteFee btcutil.Amount) bool {
	return c.LocalBalance.ToSatoshis() >= absoluteFee
}

// RemoteCanPayFees returns true if the remote party can pay the absolute fee
// from their remote settled balance.
func (c *CloseChannelTerms) RemoteCanPayFees(absoluteFee btcutil.Amount) bool {
	return c.RemoteBalance.ToSatoshis() >= absoluteFee
}

// LocalCloseStart is the state we enter into after we've received or sent
// shutdown, and the channel has been flushed. In this state, we'll emit a new
// event to send our offer to drive the rest of the process.
//
// transition:
//   - fromState: ChannelFlushing
//   - toState: LocalOfferSent
//
// input events:
//   - SendOfferEvent
type LocalCloseStart struct {
	*CloseChannelTerms
}

// String returns the name of the state for LocalCloseStart, including proposed
// fee details.
func (l *LocalCloseStart) String() string {
	return "LocalCloseStart"
}

// ShouldRouteTo returns true if the target state should process the target
// event.
func (l *LocalCloseStart) ShouldRouteTo(event ProtocolEvent) bool {
	switch event.(type) {
	case *SendOfferEvent, *LocalCloseReq:
		return true
	default:
		return false
	}
}

// IsTerminal returns true if the target state is a terminal state.
func (l *LocalCloseStart) IsTerminal() bool {
	return false
}

// protocolStateSealed indicates that this struct is a ProtocolEvent instance.
func (l *LocalCloseStart) protocolStateSealed() {}

// LocalOfferSent is the state we transition to after we receiver the
// SendOfferEvent in the LocalCloseStart state. With this state we send our
// offer to the remote party, then await a sig from them which concludes the
// local cooperative close process.
//
// transition:
//   - fromState: LocalCloseStart
//   - toState: ClosePending
//
// input events:
//   - LocalSigReceived
type LocalOfferSent struct {
	*CloseChannelTerms

	// ProposedFee is the fee we proposed to the remote party.
	ProposedFee btcutil.Amount

	// ProposedFeeRate is the fee rate we proposed to the remote party.
	ProposedFeeRate chainfee.SatPerVByte

	// LocalSig is the signature we sent to the remote party.
	LocalSig lnwire.Sig

	// LocalMusigSig is the full musig partial signature from when we
	// signed as closer. Stored here so LocalOfferSent can combine
	// signatures without re-signing, which prevents nonce reuse across
	// RBF iterations. Only set for taproot channels.
	LocalMusigSig fn.Option[lnwallet.MusigPartialSig]

	// PendingOffer holds a fee-bump request that arrived while waiting for
	// the remote party's signature on the current offer.
	PendingOffer fn.Option[PendingLocalOffer]
}

// String returns the name of the state for LocalOfferSent, including proposed.
func (l *LocalOfferSent) String() string {
	return fmt.Sprintf("LocalOfferSent(proposed_fee=%v)", l.ProposedFee)
}

// ShouldRouteTo returns true if the target state should process the target
// event.
func (l *LocalOfferSent) ShouldRouteTo(event ProtocolEvent) bool {
	switch event.(type) {
	case *LocalSigReceived, *LocalCloseReq, *CancelPendingOffer:
		return true
	default:
		return false
	}
}

// protocolStateaSealed indicates that this struct is a ProtocolEvent instance.
func (l *LocalOfferSent) protocolStateSealed() {}

// IsTerminal returns true if the target state is a terminal state.
func (l *LocalOfferSent) IsTerminal() bool {
	return false
}

// ClosePending is the state we enter after concluding the negotiation for the
// remote or local state. At this point, given a confirmation notification we
// can terminate the process. Otherwise, we can receive a fresh CoopCloseReq to
// go back to the very start.
//
// transition:
//   - fromState: LocalOfferSent || RemoteCloseStart
//   - toState: CloseFin
//
// input events:
//   - LocalSigReceived
//   - OfferReceivedEvent
type ClosePending struct {
	// CloseTx is the pending close transaction.
	CloseTx *wire.MsgTx

	*CloseChannelTerms

	// FeeRate is the fee rate of the closing transaction.
	FeeRate chainfee.SatPerVByte

	// Party indicates which party is at this state. This is used to
	// implement the state transition properly, based on ShouldRouteTo.
	Party lntypes.ChannelParty
}

// String returns the name of the state for ClosePending.
func (c *ClosePending) String() string {
	return fmt.Sprintf("ClosePending(txid=%v, party=%v, fee_rate=%v)",
		c.CloseTx.TxHash(), c.Party, c.FeeRate)
}

// isType returns true if the value is of type T.
func isType[T any](value any) bool {
	_, ok := value.(T)
	return ok
}

// ShouldRouteTo returns true if the target state should process the target
// event.
func (c *ClosePending) ShouldRouteTo(event ProtocolEvent) bool {
	switch event.(type) {
	case *SpendEvent:
		return true
	default:
		switch {
		case c.Party == lntypes.Local &&
			(isType[*SendOfferEvent](event) ||
				isType[*LocalCloseReq](event)):
			return true

		case c.Party == lntypes.Remote && isType[*OfferReceivedEvent](
			event,
		):
			return true
		}

		return false
	}
}

// protocolStateSealed indicates that this struct is a ProtocolEvent instance.
func (c *ClosePending) protocolStateSealed() {}

// IsTerminal returns true if the target state is a terminal state.
func (c *ClosePending) IsTerminal() bool {
	return true
}

// CloseFin is the terminal state for the channel closer state machine. At this
// point, the close tx has been confirmed on chain.
type CloseFin struct {
	// ConfirmedTx is the transaction that confirmed the channel close.
	ConfirmedTx *wire.MsgTx

	// LocalCloseOutput is the output that pays our settled balance. This
	// is only set if the confirmed transaction is one that this state
	// machine negotiated.
	LocalCloseOutput fn.Option[types.CloseOutput]

	// RemoteCloseOutput is the output that pays the remote party's
	// settled balance. This is only set if the confirmed transaction is
	// one that this state machine negotiated.
	RemoteCloseOutput fn.Option[types.CloseOutput]

	// AuxOutputs are the extra outputs the aux closer added to the
	// confirmed transaction, if any.
	AuxOutputs fn.Option[AuxCloseOutputs]
}

// String returns the name of the state for CloseFin.
func (c *CloseFin) String() string {
	return "CloseFin"
}

// protocolStateSealed indicates that this struct is a ProtocolEvent instance.
func (c *CloseFin) protocolStateSealed() {}

// IsTerminal returns true if the target state is a terminal state.
func (c *CloseFin) IsTerminal() bool {
	return true
}

// RemoteCloseStart is similar to the LocalCloseStart, but is used to drive the
// process of signing an offer for the remote party
//
// transition:
//   - fromState: ChannelFlushing
//   - toState: ClosePending
type RemoteCloseStart struct {
	*CloseChannelTerms
}

// String returns the name of the state for RemoteCloseStart.
func (r *RemoteCloseStart) String() string {
	return "RemoteCloseStart"
}

// ShouldRouteTo returns true if the target state should process the target
// event.
func (l *RemoteCloseStart) ShouldRouteTo(event ProtocolEvent) bool {
	switch event.(type) {
	case *OfferReceivedEvent:
		return true
	default:
		return false
	}
}

// protocolStateSealed indicates that this struct is a ProtocolEvent instance.
func (l *RemoteCloseStart) protocolStateSealed() {}

// IsTerminal returns true if the target state is a terminal state.
func (l *RemoteCloseStart) IsTerminal() bool {
	return false
}

// CloseErr is an error state in the protocol. We enter this state when a
// protocol constraint is violated, or an upfront sanity check fails.
type CloseErr struct {
	ErrState

	*CloseChannelTerms

	// Party indicates which party is at this state. This is used to
	// implement the state transition properly, based on ShouldRouteTo.
	Party lntypes.ChannelParty
}

// String returns the name of the state for CloseErr, including error and party
// details.
func (c *CloseErr) String() string {
	return fmt.Sprintf("CloseErr(party=%v, err=%v)", c.Party, c.ErrState)
}

// ShouldRouteTo returns true if the target state should process the target
// event.
func (c *CloseErr) ShouldRouteTo(event ProtocolEvent) bool {
	switch event.(type) {
	case *SpendEvent:
		return true
	default:
		switch {
		case c.Party == lntypes.Local &&
			(isType[*SendOfferEvent](event) ||
				isType[*LocalCloseReq](event)):
			return true

		case c.Party == lntypes.Remote && isType[*OfferReceivedEvent](
			event,
		):
			return true
		}

		return false
	}
}

// protocolStateSealed indicates that this struct is a ProtocolEvent instance.
func (c *CloseErr) protocolStateSealed() {}

// IsTerminal returns true if the target state is a terminal state.
func (c *CloseErr) IsTerminal() bool {
	return true
}

// RbfChanCloser is a state machine that handles the RBF-enabled cooperative
// channel close protocol.
type RbfChanCloser = protofsm.StateMachine[
	ProtocolEvent, ProtocolOutbox, *Environment,
]

// RbfChanCloserCfg is a configuration struct that is used to initialize a new
// RBF chan closer state machine.
type RbfChanCloserCfg = protofsm.StateMachineCfg[
	ProtocolEvent, ProtocolOutbox, *Environment,
]

// RbfSpendMapper is a type used to map the generic spend event to one specific
// to this package.
type RbfSpendMapper = protofsm.SpendMapper[ProtocolEvent]

func SpendMapper(spendEvent *chainntnfs.SpendDetail) ProtocolEvent {
	return &SpendEvent{
		Tx:          spendEvent.SpendingTx,
		BlockHeight: uint32(spendEvent.SpendingHeight),
	}
}

// RbfMsgMapperT is a type used to map incoming wire messages to protocol
// events.
type RbfMsgMapperT = protofsm.MsgMapper[ProtocolEvent]

// RbfState is a type alias for the state of the RBF channel closer.
type RbfState = protofsm.State[ProtocolEvent, ProtocolOutbox, *Environment]

// RbfEvent is a type alias for the event type of the RBF channel closer.
type RbfEvent = protofsm.EmittedEvent[ProtocolEvent, ProtocolOutbox]

// RbfStateSub is a type alias for the state subscription type of the RBF chan
// closer.
type RbfStateSub = protofsm.StateSubscriber[
	ProtocolEvent, ProtocolOutbox, *Environment,
]

// ChanCloserActorMsg is an adapter to enable the state machine executor that
// runs this state machine to be passed around as an actor.
type ChanCloserActorMsg = protofsm.ActorMessage[ProtocolEvent]
