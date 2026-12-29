package reputation

import (
	"time"
)

// placement is the resource bucket an HTLC lands in, or the reason it was
// refused.
type placement struct {
	// bucket is where the HTLC was placed. It is bucketNone when the HTLC
	// was refused, or when the incoming channel's resources are not
	// bucketed.
	bucket bucket

	// slots are the general bucket slots the HTLC took, if any.
	slots []uint16

	// reason says why the HTLC was refused, and is empty otherwise.
	reason string
}

// placeHTLC assigns the HTLC described by req to one of the incoming
// channel's resource buckets following the forwarding rules of BOLT #1280, or
// refuses it. sufficient is whether the outgoing channel's reputation covers
// the HTLC. Caller must hold mu.
func (m *Manager) placeHTLC(inChan, outChan *channelReputation,
	req ForwardRequest, sufficient bool, at time.Time) placement {

	// Without buckets only the reputation rule applies: an accountable
	// HTLC needs sufficient reputation, everything else goes ahead.
	b := inChan.buckets
	if b == nil {
		if req.Accountable && !sufficient {
			return placement{reason: "insufficient reputation"}
		}

		return placement{bucket: bucketNone}
	}

	amt := req.IncomingAmt

	// An accountable HTLC may only be forwarded on reputation, and is
	// then placed in the protected bucket. When that is full it may use
	// the general bucket under its usual restrictions.
	if req.Accountable {
		if !sufficient {
			return placement{reason: "insufficient reputation"}
		}

		if b.protected.fits(amt) {
			b.protected.add(amt)

			return placement{bucket: bucketProtected}
		}

		if slots, ok := b.general.reserve(req.OutgoingChan, amt); ok {
			return placement{bucket: bucketGeneral, slots: slots}
		}

		return placement{reason: "no protected or general resources"}
	}

	// Other HTLCs use the general bucket first.
	if slots, ok := b.general.reserve(req.OutgoingChan, amt); ok {
		return placement{bucket: bucketGeneral, slots: slots}
	}

	// Then the protected bucket, on reputation.
	if sufficient && b.protected.fits(amt) {
		b.protected.add(amt)

		return placement{bucket: bucketProtected}
	}

	// Then the congestion bucket, once the whole general bucket is full,
	// for an outgoing channel that has not misused it, if the sender lets
	// the HTLC be upgraded to accountable and it is small enough.
	switch {
	case !b.general.saturated():
		return placement{reason: "no general resources for the pair"}

	case !outChan.congestionEligible(at, m.cfg.RevenueWindow):
		return placement{reason: "not eligible for congestion " +
			"resources"}

	case !req.UpgradeAccountability:
		return placement{reason: "congestion resources need the " +
			"accountability upgrade"}

	case amt > b.congestion.slotLiquidity():
		return placement{reason: "too large for a congestion slot"}

	case !b.congestion.fits(amt):
		return placement{reason: "no congestion resources"}
	}

	b.congestion.add(amt)

	return placement{bucket: bucketCongestion}
}

// releaseResources returns the resources a pending HTLC took from its
// incoming channel. The incoming channel may already be gone, in which case
// its buckets went with it. Caller must hold mu.
func (m *Manager) releaseResources(outChan *channelReputation,
	p *pendingHTLC) {

	if p.bucket == bucketCongestion {
		outChan.congestionInFlight--
	}

	inChan, ok := m.channels[p.incomingChan]
	if !ok || inChan.buckets == nil {
		return
	}

	switch p.bucket {
	case bucketGeneral:
		inChan.buckets.general.release(p.slots)

	case bucketCongestion:
		inChan.buckets.congestion.remove(p.incomingAmt)

	case bucketProtected:
		inChan.buckets.protected.remove(p.incomingAmt)
	}
}
