package htlcswitch

import (
	"context"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/chanstate"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/tlv"
)

// InvoiceDatabase is an interface which represents the persistent subsystem
// which may search, lookup and settle invoices.
type InvoiceDatabase interface {
	// LookupInvoice attempts to look up an invoice according to its 32
	// byte payment hash.
	LookupInvoice(context.Context, lntypes.Hash) (invoices.Invoice, error)

	// NotifyExitHopHtlc attempts to mark an invoice as settled. If the
	// invoice is a debug invoice, then this method is a noop as debug
	// invoices are never fully settled. The return value describes how the
	// htlc should be resolved. If the htlc cannot be resolved immediately,
	// the resolution is sent on the passed in hodlChan later. The eob
	// field passes the entire onion hop payload into the invoice registry
	// for decoding purposes.
	NotifyExitHopHtlc(payHash lntypes.Hash, paidAmount lnwire.MilliSatoshi,
		expiry uint32, currentHeight int32,
		circuitKey models.CircuitKey, hodlChan chan<- interface{},
		wireCustomRecords lnwire.CustomRecords,
		payload invoices.Payload) (invoices.HtlcResolution, error)

	// CancelInvoice attempts to cancel the invoice corresponding to the
	// passed payment hash.
	CancelInvoice(ctx context.Context, payHash lntypes.Hash) error

	// SettleHodlInvoice settles a hold invoice.
	SettleHodlInvoice(ctx context.Context, preimage lntypes.Preimage) error

	// HodlUnsubscribeAll unsubscribes from all htlc resolutions.
	HodlUnsubscribeAll(subscriber chan<- interface{})
}

// packetHandler is an interface used exclusively by the Switch to handle
// htlcPacket and pass them to the link implementation.
type packetHandler interface {
	// handleSwitchPacket handles the switch packets. These packets might
	// be forwarded to us from another channel link in case the htlc
	// update came from another peer or if the update was created by user
	// initially.
	//
	// NOTE: This function should block as little as possible.
	handleSwitchPacket(*htlcPacket) error
}

// dustHandler is an interface used exclusively by the Switch to evaluate
// whether a link has too much dust exposure.
type dustHandler interface {
	// getDustSum returns the dust sum on either the local or remote
	// commitment. An optional fee parameter can be passed in which is used
	// to calculate the dust sum.
	getDustSum(whoseCommit lntypes.ChannelParty,
		fee fn.Option[chainfee.SatPerKWeight]) lnwire.MilliSatoshi

	// getFeeRate returns the current channel feerate.
	getFeeRate() chainfee.SatPerKWeight

	// getDustClosure returns a closure that can evaluate whether a passed
	// HTLC is dust.
	getDustClosure() dustClosure

	// getCommitFee returns the commitment fee in satoshis from either the
	// local or remote commitment. This does not include dust.
	getCommitFee(remote bool) btcutil.Amount
}

// scidAliasHandler is an interface that the ChannelLink implements so it can
// properly handle option_scid_alias channels.
type scidAliasHandler interface {
	// attachFailAliasUpdate allows the link to properly fail incoming
	// HTLCs on option_scid_alias channels.
	attachFailAliasUpdate(failClosure func(
		sid lnwire.ShortChannelID,
		incoming bool) *lnwire.ChannelUpdate1)

	// getAliases fetches the link's underlying aliases. This is used by
	// the Switch to determine whether to forward an HTLC and where to
	// forward an HTLC.
	getAliases() []lnwire.ShortChannelID

	// isZeroConf returns whether or not the underlying channel is a
	// zero-conf channel.
	isZeroConf() bool

	// negotiatedAliasFeature returns whether the option-scid-alias feature
	// bit was negotiated.
	negotiatedAliasFeature() bool

	// confirmedScid returns the confirmed SCID for a zero-conf channel.
	confirmedScid() lnwire.ShortChannelID

	// zeroConfConfirmed returns whether or not the zero-conf channel has
	// confirmed.
	zeroConfConfirmed() bool
}

// ChannelInfoProvider provides a read-only view of a ChannelLink that exposes
// forwarding bandwidth and eligibility information to external subsystems.
type ChannelInfoProvider interface {
	// ChanID returns the channel ID for the channel link. The channel ID
	// is a more compact representation of a channel's full outpoint.
	ChanID() lnwire.ChannelID

	// ShortChanID returns the short channel ID for the channel link. The
	// short channel ID encodes the exact location in the main chain that
	// the original funding output can be found.
	ShortChanID() lnwire.ShortChannelID

	// Bandwidth returns the amount of milli-satoshis which current link
	// might pass through channel link. The value returned from this method
	// represents the up to date available flow through the channel. This
	// takes into account any forwarded but un-cleared HTLC's, and any
	// HTLC's which have been set to the over flow queue.
	Bandwidth() lnwire.MilliSatoshi

	// EligibleToForward returns a bool indicating if the channel is able
	// to actively accept requests to forward HTLC's. A channel may be
	// active, but not able to forward HTLC's if it hasn't yet finalized
	// the pre-channel operation protocol with the remote peer. The switch
	// will use this function in forwarding decisions accordingly.
	EligibleToForward() bool

	// MayAddOutgoingHtlc returns an error if we may not add an outgoing
	// htlc to the channel, taking the amount of the htlc to add as a
	// parameter.
	MayAddOutgoingHtlc(lnwire.MilliSatoshi) error
}

// ChannelUpdateHandler is an interface that provides methods that allow
// sending lnwire.Message to the underlying link as well as querying state.
type ChannelUpdateHandler interface {
	// HandleChannelUpdate handles the htlc requests as settle/add/fail
	// which sent to us from remote peer we have a channel with.
	//
	// NOTE: This function MUST be non-blocking (or block as little as
	// possible).
	HandleChannelUpdate(lnwire.Message)

	ChannelInfoProvider

	// EnableAdds sets the ChannelUpdateHandler state to allow
	// UpdateAddHtlc's in the specified direction. It returns true if the
	// state was changed and false if the desired state was already set
	// before the method was called.
	EnableAdds(direction LinkDirection) bool

	// DisableAdds sets the ChannelUpdateHandler state to allow
	// UpdateAddHtlc's in the specified direction. It returns true if the
	// state was changed and false if the desired state was already set
	// before the method was called.
	DisableAdds(direction LinkDirection) bool

	// IsFlushing returns true when UpdateAddHtlc's are disabled in the
	// direction of the argument.
	IsFlushing(direction LinkDirection) bool

	// OnFlushedOnce adds a hook that will be called the next time the
	// channel state reaches zero htlcs. This hook will only ever be
	// called once. If the channel state already has zero htlcs, then
	// this will be called immediately. The registration fails if the
	// link or caller stops before the link accepts it.
	OnFlushedOnce(context.Context, func()) error

	// OnCommitOnce adds a hook that will be called the next time a
	// CommitSig message is sent in the argument's LinkDirection. This hook
	// will only ever be called once. If no CommitSig is owed in the
	// argument's LinkDirection, then we will call this hook immediately.
	// The registration fails if the link or caller stops before the link
	// accepts it.
	OnCommitOnce(context.Context, LinkDirection, func()) error

	// InitStfu allows us to initiate quiescence on this link. It returns
	// a receive only channel that will block until quiescence has been
	// achieved, or definitively fails. The return value is the
	// ChannelParty who holds the role of initiator or Err if the operation
	// fails.
	//
	// This operation has been added to allow channels to be quiesced via
	// RPC. It may be removed or reworked in the future as RPC initiated
	// quiescence is a holdover until we have downstream protocols that use
	// it.
	InitStfu() <-chan fn.Result[lntypes.ChannelParty]
}

// CommitHookID is a value that is used to uniquely identify hooks in the
// ChannelUpdateHandler's commitment update lifecycle. You should never need to
// construct one of these by hand, nor should you try.
type CommitHookID uint64

// FlushHookID is a value that is used to uniquely identify hooks in the
// ChannelUpdateHandler's flush lifecycle. You should never need to construct
// one of these by hand, nor should you try.
type FlushHookID uint64

// LinkDirection is used to query and change any link state on a per-direction
// basis.
type LinkDirection = bool

const (
	// Incoming is the direction from the remote peer to our node.
	Incoming LinkDirection = false

	// Outgoing is the direction from our node to the remote peer.
	Outgoing LinkDirection = true
)

// OptionalBandwidth is a type alias for the result of a bandwidth query that
// may return a bandwidth value or fn.None if the bandwidth is not available or
// not applicable. IsHandled is set to false if the external traffic shaper does
// not handle the channel in question.
type OptionalBandwidth struct {
	// IsHandled is true if the external traffic shaper handles the channel.
	// If this is false, then the bandwidth value is not applicable.
	IsHandled bool

	// Bandwidth is the available bandwidth for the channel, as determined
	// by the external traffic shaper. If the external traffic shaper is not
	// handling the channel, this value will be fn.None.
	Bandwidth fn.Option[lnwire.MilliSatoshi]
}

// ChannelLink is an interface which represents the subsystem for managing the
// incoming htlc requests, applying the changes to the channel, and also
// propagating/forwarding it to htlc switch.
//
//	abstraction level
//	     ^
//	     |
//	     | - - - - - - - - - - - - Lightning - - - - - - - - - - - - -
//	     |
//	     | (Switch)		     (Switch)		       (Switch)
//	     |  Alice <-- channel link --> Bob <-- channel link --> Carol
//	     |
//	     | - - - - - - - - - - - - - TCP - - - - - - - - - - - - - - -
//	     |
//	     |  (Peer) 		     (Peer)	                (Peer)
//	     |  Alice <----- tcp conn --> Bob <---- tcp conn -----> Carol
//	     |
type ChannelLink interface {
	// TODO(roasbeef): modify interface to embed mail boxes?

	// Embed the packetHandler interface.
	packetHandler

	// Embed the ChannelUpdateHandler interface.
	ChannelUpdateHandler

	// Embed the dustHandler interface.
	dustHandler

	// Embed the scidAliasHandler interface.
	scidAliasHandler

	// IsUnadvertised returns true if the underlying channel is
	// unadvertised.
	IsUnadvertised() bool

	// ChannelPoint returns the channel outpoint for the channel link.
	ChannelPoint() wire.OutPoint

	// UpdateShortChanID sets the confirmed short channel ID of a
	// zero-conf channel on the link's channel state, once the funding
	// transaction has confirmed.
	UpdateShortChanID(realScid lnwire.ShortChannelID) (
		lnwire.ShortChannelID, error)

	// UpdateForwardingPolicy updates the forwarding policy for the target
	// ChannelLink. Once updated, the link will use the new forwarding
	// policy to govern if it an incoming HTLC should be forwarded or not.
	UpdateForwardingPolicy(models.ForwardingPolicy)

	// AdvertisedFee returns the fee this link's current forwarding policy
	// charges to forward the given outgoing amount (base fee plus the
	// proportional fee). It is the fee the node advertised for this link,
	// as distinct from the (possibly larger) fee actually offered by the
	// incoming HTLC.
	AdvertisedFee(amtToForward lnwire.MilliSatoshi) lnwire.MilliSatoshi

	// CheckHtlcForward should return a nil error if the passed HTLC details
	// satisfy the current forwarding policy fo the target link. Otherwise,
	// a LinkError with a valid protocol failure message should be returned
	// in order to signal to the source of the HTLC, the policy consistency
	// issue.
	CheckHtlcForward(payHash [32]byte, incomingAmt lnwire.MilliSatoshi,
		amtToForward lnwire.MilliSatoshi, incomingTimeout,
		outgoingTimeout uint32, inboundFee models.InboundFee,
		heightNow uint32, scid lnwire.ShortChannelID,
		customRecords lnwire.CustomRecords) *LinkError

	// CheckHtlcTransit should return a nil error if the passed HTLC details
	// satisfy the current channel policy.  Otherwise, a LinkError with a
	// valid protocol failure message should be returned in order to signal
	// the violation. This call is intended to be used for locally initiated
	// payments for which there is no corresponding incoming htlc.
	CheckHtlcTransit(payHash [32]byte, amt lnwire.MilliSatoshi,
		timeout uint32, heightNow uint32,
		customRecords lnwire.CustomRecords) *LinkError

	// Stats return the statistics of channel link. Number of updates,
	// total sent/received milli-satoshis.
	Stats() (uint64, lnwire.MilliSatoshi, lnwire.MilliSatoshi)

	// PeerPubKey returns the serialized public key of remote peer with
	// which we have the channel link opened.
	PeerPubKey() [33]byte

	// AttachMailBox delivers an active MailBox to the link. The MailBox may
	// have buffered messages.
	AttachMailBox(MailBox)

	// FundingCustomBlob returns the custom funding blob of the channel that
	// this link is associated with. The funding blob represents static
	// information about the channel that was created at channel funding
	// time.
	FundingCustomBlob() fn.Option[tlv.Blob]

	// CommitmentCustomBlob returns the custom blob of the current local
	// commitment of the channel that this link is associated with.
	CommitmentCustomBlob() fn.Option[tlv.Blob]

	// AuxBandwidth returns the bandwidth that can be used for a channel,
	// expressed in milli-satoshi. This might be different from the regular
	// BTC bandwidth for custom channels. This will always return fn.None()
	// for a regular (non-custom) channel.
	AuxBandwidth(amount lnwire.MilliSatoshi, cid lnwire.ShortChannelID,
		htlcBlob fn.Option[tlv.Blob],
		ts AuxTrafficShaper) fn.Result[OptionalBandwidth]

	// Start starts the channel link.
	Start() error

	// Stop requests the channel link to be shut down.
	Stop()
}

// ForwardingLog is an interface that represents a time series database which
// keep track of all successfully completed payment circuits. Every few
// seconds, the switch will collate and flush out all the successful payment
// circuits during the last interval.
type ForwardingLog interface {
	// AddForwardingEvents is a method that should write out the set of
	// forwarding events in a batch to persistent storage. Outside
	// sub-systems can then query the contents of the log for analysis,
	// visualizations, etc.
	AddForwardingEvents([]channeldb.ForwardingEvent) error
}

// TowerClient is the primary interface used by the daemon to backup pre-signed
// justice transactions to watchtowers.
type TowerClient interface {
	// RegisterChannel persistently initializes any channel-dependent
	// parameters within the client. This should be called during link
	// startup to ensure that the client is able to support the link during
	// operation.
	RegisterChannel(lnwire.ChannelID, chanstate.ChannelType) error

	// BackupState initiates a request to back up a particular revoked
	// state. If the method returns nil, the backup is guaranteed to be
	// successful unless the justice transaction would create dust outputs
	// when trying to abide by the negotiated policy.
	BackupState(chanID *lnwire.ChannelID, stateNum uint64) error
}

// InterceptableHtlcForwarder is the interface to set the interceptor
// implementation that intercepts htlc forwards.
type InterceptableHtlcForwarder interface {
	// SetInterceptor sets a ForwardInterceptor.
	SetInterceptor(interceptor ForwardInterceptor)

	// Resolve resolves an intercepted packet.
	Resolve(res *FwdResolution) error
}

// ForwardInterceptor is a function that is invoked from the switch for every
// incoming htlc that is intended to be forwarded. It is passed with the
// InterceptedForward that contains the information about the packet and a way
// to resolve it manually later in case it is held.
// The return value indicates if this handler will take control of this forward
// and resolve it later or let the switch execute its default behavior.
type ForwardInterceptor func(InterceptedPacket) error

// NodeIDForwardSCID is the sentinel outgoing SCID reported to HTLC interceptor
// clients (at the RPC boundary) for a next hop identified by node ID (BOLT 4
// next_node_id) rather than by channel. All bits are set, an out-of-range value
// that can never match a real or alias channel, so a client switching on a zero
// SCID to detect the exit hop does not read the forward as a final receive. The
// pubkey is in InterceptedPacket.OutgoingNodeID.
const NodeIDForwardSCID uint64 = ^uint64(0)

// InterceptedPacket contains the relevant information for the interceptor about
// an HTLC.
type InterceptedPacket struct {
	// IncomingCircuit contains the incoming channel and htlc id of the
	// packet.
	IncomingCircuit models.CircuitKey

	// OutgoingChanID is the destination channel for this packet. For a
	// node-ID next hop with no concrete channel known yet it is hop.Exit
	// and OutgoingNodeID holds the pubkey; the RPC layer maps that to the
	// NodeIDForwardSCID sentinel before reporting it to a client.
	OutgoingChanID lnwire.ShortChannelID

	// OutgoingNodeID is the next hop's compressed pubkey for a blinded
	// route that identifies it by node ID (next_node_id). None in the
	// common channel-ID case.
	OutgoingNodeID fn.Option[[33]byte]

	// Hash is the payment hash of the htlc.
	Hash lntypes.Hash

	// OutgoingExpiry is the absolute block height at which the outgoing
	// htlc expires.
	OutgoingExpiry uint32

	// OutgoingAmount is the amount to forward.
	OutgoingAmount lnwire.MilliSatoshi

	// IncomingExpiry is the absolute block height at which the incoming
	// htlc expires.
	IncomingExpiry uint32

	// IncomingAmount is the amount of the accepted htlc.
	IncomingAmount lnwire.MilliSatoshi

	// InOnionCustomRecords are user-defined records in the custom type
	// range that were included in the payload.
	InOnionCustomRecords record.CustomSet

	// OnionBlob is the onion packet for the next hop
	OnionBlob [lnwire.OnionPacketSize]byte

	// InWireCustomRecords are user-defined p2p wire message records that
	// were defined by the peer that forwarded this HTLC to us.
	InWireCustomRecords lnwire.CustomRecords

	// Deadline describes how long this intercepted HTLC remains actionable.
	// Off-chain forwards are auto-failed at this height, while on-chain
	// forwards can be settled until this height.
	Deadline fn.Either[OffChainAutoFailHeight, OnChainSettleDeadline]
}

// OffChainAutoFailHeight is the block height at which an off-chain intercepted
// HTLC will be failed back automatically to prevent the incoming channel from
// force-closing.
type OffChainAutoFailHeight int32

// OnChainSettleDeadline is the block height until which an on-chain
// intercepted HTLC can be settled before the timeout path becomes available.
type OnChainSettleDeadline int32

// AutoFailHeight returns the legacy RPC auto_fail_height projection for an
// intercepted packet. For on-chain packets, the value is the settlement
// deadline exposed through the existing RPC field for compatibility.
func (p InterceptedPacket) AutoFailHeight() int32 {
	return fn.ElimEither(
		p.Deadline,
		func(h OffChainAutoFailHeight) int32 {
			return int32(h)
		},
		func(d OnChainSettleDeadline) int32 {
			return int32(d)
		},
	)
}

// InterceptedForward is passed to the ForwardInterceptor for every forwarded
// htlc. It contains all the information about the packet which accordingly
// the interceptor decides if to hold or not.
// In addition this interface allows a later resolution by calling either
// Resume, Settle or Fail.
type InterceptedForward interface {
	// Packet returns the intercepted packet.
	Packet() InterceptedPacket

	// Resume notifies the intention to resume an existing hold forward. This
	// basically means the caller wants to resume with the default behavior for
	// this htlc which usually means forward it.
	Resume() error

	// ResumeModified notifies the intention to resume an existing hold
	// forward with modified fields.
	ResumeModified(inAmountMsat,
		outAmountMsat fn.Option[lnwire.MilliSatoshi],
		outWireCustomRecords fn.Option[lnwire.CustomRecords]) error

	// Settle notifies the intention to settle an existing hold
	// forward with a given preimage.
	Settle(lntypes.Preimage) error

	// Fail notifies the intention to fail an existing hold forward with an
	// encrypted failure reason.
	Fail(reason []byte) error

	// FailWithCode notifies the intention to fail an existing hold forward
	// with the specified failure code.
	FailWithCode(code lnwire.FailCode) error
}

// htlcNotifier is an interface which represents the input side of the
// HtlcNotifier which htlc events are piped through. This interface is intended
// to allow for mocking of the htlcNotifier in tests, so is unexported because
// it is not needed outside of the htlcSwitch package.
type htlcNotifier interface {
	// NotifyForwardingEvent notifies the HtlcNotifier than a htlc has been
	// forwarded.
	NotifyForwardingEvent(key HtlcKey, info HtlcInfo,
		eventType HtlcEventType)

	// NotifyLinkFailEvent notifies that a htlc has failed on our
	// incoming link. It takes an isReceive bool to differentiate between
	// our node's receives and forwards.
	NotifyLinkFailEvent(key HtlcKey, info HtlcInfo,
		eventType HtlcEventType, linkErr *LinkError, incoming bool)

	// NotifyForwardingFailEvent notifies the HtlcNotifier that a htlc we
	// forwarded has failed down the line.
	NotifyForwardingFailEvent(key HtlcKey, eventType HtlcEventType)

	// NotifySettleEvent notifies the HtlcNotifier that a htlc that we
	// committed to as part of a forward or a receive to our node has been
	// settled.
	NotifySettleEvent(key HtlcKey, preimage lntypes.Preimage,
		eventType HtlcEventType)

	// NotifyFinalHtlcEvent notifies the HtlcNotifier that the final outcome
	// for an htlc has been determined.
	NotifyFinalHtlcEvent(key models.CircuitKey,
		info channeldb.FinalHtlcInfo)
}

// ReputationManager is the read-only seam through which the switch feeds HTLC
// forwarding lifecycle events to the (optional) local reputation subsystem.
// It is a black box that only observes events to update internal reputation
// state; it never affects forwarding decisions or the wire (log-only). When no
// reputation manager is configured this is nil and the hooks are skipped.
type ReputationManager interface {
	// OnForward observes a forwarded HTLC at the point the switch
	// commits to forwarding it to the outgoing channel. incomingChan and
	// outgoingChan are the channel_ids of the incoming and outgoing
	// channels, which are stable for a channel's lifetime unlike its
	// short channel id. advertisedFee is the total fee the node
	// advertised for this forward (the outgoing link's outbound fee plus
	// the incoming link's inbound fee, clamped at zero; not the fee
	// offered by the incoming HTLC), height is the switch's current best
	// block height, and accountable is the accountable bit as received on
	// the incoming HTLC.
	//
	// Only the outgoing channel is identified, not the outgoing HTLC: at
	// this point the switch has not yet handed the packet to the outgoing
	// link, so no outgoing HTLC ID has been assigned. HTLCs are therefore
	// tracked by their incoming circuit key, which is stable for the whole
	// lifecycle.
	OnForward(incoming CircuitKey, incomingChan,
		outgoingChan lnwire.ChannelID, incomingAmt, outgoingAmt,
		advertisedFee lnwire.MilliSatoshi, incomingCltv, height uint32,
		accountable bool)

	// OnSettle observes the successful resolution of a forwarded HTLC.
	//
	// Resolutions identify the HTLC by its incoming circuit key alone:
	// not every resolution path knows the outgoing channel (an add failed
	// back through the outgoing link's mailbox, for example, never had a
	// keystone set), so the manager matches resolutions to the forwards
	// it recorded by circuit key.
	OnSettle(incoming CircuitKey)

	// OnFail observes the failed resolution of a forwarded HTLC. See
	// OnSettle for how the HTLC is identified.
	OnFail(incoming CircuitKey)
}

// AuxHtlcModifier is an interface that allows the sender to modify the outgoing
// HTLC of a payment by changing the amount or the wire message tlv records.
type AuxHtlcModifier interface {
	// ProduceHtlcExtraData is a function that, based on the previous extra
	// data blob of an HTLC, may produce a different blob or modify the
	// amount of bitcoin this htlc should carry.
	ProduceHtlcExtraData(totalAmount lnwire.MilliSatoshi,
		htlcCustomRecords lnwire.CustomRecords,
		peer route.Vertex) (lnwire.MilliSatoshi, lnwire.CustomRecords,
		error)
}

// AuxTrafficShaper is an interface that allows the sender to determine if a
// payment should be carried by a channel based on the TLV records that may be
// present in the `update_add_htlc` message or the channel commitment itself.
type AuxTrafficShaper interface {
	AuxHtlcModifier

	// ShouldHandleTraffic is called in order to check if the channel
	// identified by the provided channel ID may have external mechanisms
	// that would allow it to carry out the payment.
	ShouldHandleTraffic(cid lnwire.ShortChannelID,
		fundingBlob, htlcBlob fn.Option[tlv.Blob]) (bool, error)

	// PaymentBandwidth returns the available bandwidth for a custom channel
	// decided by the given channel funding/commitment aux blob and HTLC
	// blob. A return value of 0 means there is no bandwidth available. To
	// find out if a channel is a custom channel that should be handled by
	// the traffic shaper, the ShouldHandleTraffic method should be called
	// first.
	PaymentBandwidth(fundingBlob, htlcBlob,
		commitmentBlob fn.Option[tlv.Blob],
		linkBandwidth, htlcAmt lnwire.MilliSatoshi,
		htlcView lnwallet.AuxHtlcView,
		peer route.Vertex) (lnwire.MilliSatoshi, error)

	// IsCustomHTLC returns true if the HTLC carries the set of relevant
	// custom records to put it under the purview of the traffic shaper,
	// meaning that it's from a custom channel.
	IsCustomHTLC(htlcRecords lnwire.CustomRecords) bool
}

// AttemptStore defines the interface for initializing, managing, and tracking
// the lifecycle of HTLC payment attempts. It supports both local and remote
// payment lifecycle controllers.
//
// NOTE: This store is designed to be managed by a *single* logical dispatcher
// (e.g., a ChannelRouter instance, or a remote payment orchestrator) at a time
// to avoid collisions of attemptIDs and ensure an unambiguous source of truth
// for payment state. Concurrent usage by multiple dispatchers is NOT supported.
type AttemptStore interface {
	// InitAttempt persists the intent to dispatch a payment attempt,
	// creating a durable record that serves as an idempotency key. This
	// method should be called before the HTLC is dispatched to the network.
	//
	// NOTE: This method provides a guarantee that only one HTLC can be
	// initialized for a given attempt ID until the ID is explicitly cleaned
	// from the store.
	InitAttempt(attemptID uint64) error

	// StoreResult stores the result of a given payment attempt (identified
	// by attemptID). This will be called when a result is received from the
	// network.
	StoreResult(attemptID uint64, result *networkResult) error

	// FailPendingAttempt transitions an initialized attempt from an
	// initialized to a failed state and records the provided reason. This
	// is the synchronous rollback mechanism for attempts that fail before
	// being committed to the forwarding engine. It returns an error if the
	// underlying storage fails.
	FailPendingAttempt(attemptID uint64, reason *LinkError) error

	// FetchPendingAttempts returns a list of all attempt IDs that are
	// currently in the pending state.
	//
	// NOTE: This function is primarily used by the Switch's startup logic
	// to identify and clean up internally orphaned payment attempts. These
	// occur when an attempt is initialized via InitAttempt but a crash
	// prevents its full dispatch to the network (e.g., between InitAttempt
	// and CommitCircuits). By fetching these pending attempts, the Switch
	// can transition their state to FAILED, preventing external callers
	// from indefinitely hanging on GetAttemptResult for an un-dispatched
	// attempt.
	FetchPendingAttempts() ([]uint64, error)

	// GetResult returns the network result for the specified attempt ID if
	// it's available.
	//
	// NOTE: This method should return ErrAttemptResultPending for attempts
	// that have been initialized via InitAttempt but for which a final
	// result (settle/fail) has not yet been stored. ErrPaymentIDNotFound is
	// returned for attempts that are unknown.
	GetResult(attemptID uint64) (*networkResult, error)

	// SubscribeResult subscribes to be notified when a result for a
	// specific attempt ID becomes available. It returns a channel that will
	// receive the result along with an unsubscribe callback that callers
	// MUST invoke if they abandon waiting before a result is delivered.
	//
	// If no entry exists in the store yet, isActive (when non-nil) is
	// evaluated while holding the per-attempt lock; if it returns false or
	// is nil, ErrPaymentIDNotFound is returned instead of subscribing.
	//
	// NOTE: For backwards compatibility, the returned channel should only
	// receive a value for attempts that have a final result (settle/fail).
	// Subscribers should *not* be notified of the initial pending state
	// created by InitAttempt.
	SubscribeResult(attemptID uint64,
		isActive func() bool) (<-chan *networkResult, func(), error)

	// CleanStore removes all attempt results from the store except for
	// those listed in the keepPids map. This allows for a "delete all
	// except" approach to cleanup.
	CleanStore(keepPids map[uint64]struct{}) error

	// DeleteAttempts removes terminal (settled or failed) attempt results
	// from the store. The returned map reports the outcome for each
	// requested attempt ID.
	DeleteAttempts(attemptIDs []uint64) (map[uint64]DeletionStatus, error)

	// DisableRemoteRouter checks for attempt entries and, if none are
	// found, deletes the remote router marker from the database. The
	// external controller that dispatched the attempts is responsible
	// for cleaning results from the store (e.g. via DeleteAttempts)
	// before calling this method.
	DisableRemoteRouter() error
}
