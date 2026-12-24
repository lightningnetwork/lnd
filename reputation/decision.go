package reputation

import (
	"fmt"

	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/lnwire"
)

// ForwardRequest describes an HTLC the switch is about to forward.
type ForwardRequest struct {
	// Incoming is the HTLC's incoming circuit key, which identifies it
	// for the rest of its life.
	Incoming models.CircuitKey

	// IncomingChan and OutgoingChan are the channel_ids of the incoming
	// and outgoing channels.
	IncomingChan, OutgoingChan lnwire.ChannelID

	// IncomingAmt and OutgoingAmt are the amounts of the incoming and the
	// outgoing HTLC.
	IncomingAmt, OutgoingAmt lnwire.MilliSatoshi

	// Fee is the fee the node requires for this forward. It is the fee
	// the node advertised, not the fee the sender offered.
	Fee lnwire.MilliSatoshi

	// IncomingCltv is the expiry of the incoming HTLC and Height the
	// current block height.
	IncomingCltv, Height uint32

	// Accountable is the accountable signal as received on the incoming
	// HTLC.
	Accountable bool

	// UpgradeAccountability is set when the onion allows this node to set
	// accountable on the outgoing HTLC.
	UpgradeAccountability bool

	// IncomingLimits are the limits the node places on the incoming
	// channel, which size its resource buckets. They may be left zero
	// when unknown, in which case the channel's resources are not
	// bucketed.
	IncomingLimits ChannelLimits
}

// ForwardDecision is the manager's answer to a ForwardRequest.
type ForwardDecision struct {
	// Forward is false when the HTLC must be failed back with
	// temporary_channel_failure.
	Forward bool

	// Accountable is the accountable signal to set on the outgoing HTLC.
	Accountable bool
}

// decision is the result of evaluating an HTLC against the outgoing channel's
// reputation and the incoming channel's resources.
//
// The reputation inequality
//
//	sufficient = outgoingReputation - risk >= revenueThreshold
//
// is evaluated two ways. inIsolation scores the HTLC on its own risk, which
// answers "could this HTLC stand on the outgoing channel's reputation if it
// were the only one in flight?". withInFlight additionally subtracts the risk
// of the accountable HTLCs already in flight on that channel, which is the
// verdict BOLT #1280 defines and the one the forwarding decision uses.
type decision struct {
	// inIsolation reports whether the outgoing channel's reputation covers
	// this HTLC's risk alone.
	inIsolation bool

	// withInFlight reports whether it also covers the risk of the
	// accountable HTLCs already in flight on the outgoing channel.
	withInFlight bool

	// outgoingReputation is the outgoing channel's reputation at decision
	// time.
	outgoingReputation int64

	// htlcRisk is the in-flight risk of this HTLC alone.
	htlcRisk uint64

	// totalRisk is htlcRisk plus the risk of the accountable HTLCs already
	// in flight on the outgoing channel.
	totalRisk int64

	// threshold is the incoming channel's revenue threshold the reputation
	// was compared against.
	threshold int64

	// bucket is the resource bucket the HTLC was placed in.
	bucket bucket

	// forward and accountable are the verdict the spec arrives at, before
	// enforcement is taken into account.
	forward     bool
	accountable bool

	// reason says why the HTLC was refused, and is empty otherwise.
	reason string
}

// String returns a human readable description of the decision for logging.
func (d decision) String() string {
	s := fmt.Sprintf("in_isolation=%v with_in_flight=%v "+
		"(outgoing_reputation=%d - htlc_risk=%d / total_risk=%d vs "+
		"threshold=%d) bucket=%v forward=%v accountable=%v",
		d.inIsolation, d.withInFlight, d.outgoingReputation,
		d.htlcRisk, d.totalRisk, d.threshold, d.bucket, d.forward,
		d.accountable)

	if d.reason != "" {
		s += " reason=" + d.reason
	}

	return s
}
