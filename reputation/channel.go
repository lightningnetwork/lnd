package reputation

import (
	"time"

	"github.com/lightningnetwork/lnd/lnwire"
)

// channelReputation holds all per-channel reputation state. A single channel
// plays both roles: as an outgoing link it accrues reputation and holds the
// pending HTLCs it is responsible for; as an incoming link it accrues the
// revenue that sets its reputation threshold.
type channelReputation struct {
	// outgoingReputation is the reputation this channel has accrued as an
	// outgoing link.
	outgoingReputation *decayingAverage

	// incomingRevenue is the revenue this channel has earned us as an
	// incoming link. It is aggregated over several windows so that a peer
	// cannot cheaply move its own threshold by manipulating recent
	// forwarding.
	incomingRevenue *aggregatedWindowAverage

	// pendingHTLCs tracks the in-flight HTLCs for which this channel is the
	// outgoing link, keyed by their incoming circuit.
	pendingHTLCs map[htlcRef]*pendingHTLC

	// buckets are the channel's resource buckets as the incoming channel.
	// They are sized from the channel's limits on the first forward that
	// reports them, and stay nil while the limits are unknown.
	buckets *resourceBuckets

	// congestionInFlight counts the HTLCs this channel has in flight, as
	// the outgoing channel, in any incoming channel's congestion bucket.
	congestionInFlight uint16

	// congestionMisusedAt is when this channel, as the outgoing channel,
	// last took longer than the resolution period to resolve an HTLC
	// from a congestion bucket. It is zero if that never happened.
	congestionMisusedAt time.Time
}

// newChannelReputation builds empty reputation state for a channel as of the
// provided start time.
func newChannelReputation(cfg Config,
	start time.Time) *channelReputation {

	return &channelReputation{
		outgoingReputation: newDecayingAverage(
			start, cfg.reputationWindow(),
		),
		incomingRevenue: newAggregatedWindowAverage(
			cfg.RevenueWindow, cfg.RevenueWindowCount, start,
		),
		pendingHTLCs: make(map[htlcRef]*pendingHTLC),
	}
}

// restoreChannelReputation rebuilds channel state from its persisted form, with
// no pending HTLCs: those are replayed separately from the switch's in-flight
// circuits.
func restoreChannelReputation(cfg Config,
	state ChannelState) *channelReputation {

	return &channelReputation{
		outgoingReputation: restoreDecayingAverage(
			state.OutgoingReputation,
			state.OutgoingReputationUpdatedAt,
			cfg.reputationWindow(),
		),
		incomingRevenue: restoreAggregatedWindowAverage(
			cfg.RevenueWindow, cfg.RevenueWindowCount,
			state.IncomingRevenueStartedAt, state.IncomingRevenue,
			state.IncomingRevenueUpdatedAt,
		),
		pendingHTLCs: make(map[htlcRef]*pendingHTLC),
	}
}

// state returns the persistable form of this channel's averages.
func (c *channelReputation) state(chanID lnwire.ChannelID) ChannelState {
	rep, rev := c.outgoingReputation, c.incomingRevenue

	return ChannelState{
		ChanID:                      chanID,
		OutgoingReputation:          rep.value.Int64(),
		OutgoingReputationUpdatedAt: rep.lastUpdated,
		IncomingRevenue:             rev.inner.value.Int64(),
		IncomingRevenueUpdatedAt:    rev.inner.lastUpdated,
		IncomingRevenueStartedAt:    rev.start,
	}
}

// inFlightRisk returns the total worst-case opportunity cost of the HTLCs
// already in flight on this channel as an outgoing link. Per BOLT #1280 only
// accountable HTLCs contribute: an unaccountable HTLC was never told it would
// be held liable, so it cannot dock reputation.
func (c *channelReputation) inFlightRisk() saturatedI64 {
	var total saturatedI64

	for _, p := range c.pendingHTLCs {
		if !p.accountable {
			continue
		}

		total = total.Add(satFromUint(p.risk))
	}

	return total
}

// sufficientReputation evaluates the reputation inequality
//
//	outgoing_reputation - risk >= revenue_threshold
//
// against this (incoming) channel's revenue threshold, returning the verdict
// and the threshold value used. The caller chooses which risk to pass in.
func (c *channelReputation) sufficientReputation(risk saturatedI64,
	outgoingReputation int64, at time.Time) (bool, int64) {

	threshold := c.incomingRevenue.valueAt(at)
	net := satFromInt(outgoingReputation).Sub(risk)

	return net.Int64() >= threshold, threshold
}

// congestionEligible reports whether the channel, as the outgoing channel,
// may use a congestion bucket at time at: it has no HTLC in any congestion
// bucket and has not misused one within the revenue window.
func (c *channelReputation) congestionEligible(at time.Time,
	window time.Duration) bool {

	if c.congestionInFlight > 0 {
		return false
	}

	return c.congestionMisusedAt.IsZero() ||
		!at.Before(c.congestionMisusedAt.Add(window))
}
