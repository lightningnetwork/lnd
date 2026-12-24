package reputation

import (
	"fmt"
	"time"

	"github.com/lightningnetwork/lnd/lnwire"
)

const (
	// defaultResolutionPeriod is the amount of time an HTLC is allowed to
	// resolve in that classifies as "good" behaviour. The protocol allows
	// for a 60s MPP timeout, so BOLT #1280 recommends 90s.
	defaultResolutionPeriod = 90 * time.Second

	// defaultRevenueWindow is the largest cltv delta from the current block
	// height that a node will allow before failing with expiry_too_far,
	// expressed as a duration assuming 10 minute blocks (2016 blocks ~= 2
	// weeks).
	defaultRevenueWindow = 2016 * 10 * time.Minute

	// defaultReputationMultiplier is the multiplier applied to the revenue
	// window to determine the rolling window over which the outgoing
	// channel's forwarding history is considered (default 12 => ~24 weeks).
	// This sizes the outgoing-reputation window only.
	defaultReputationMultiplier = 12

	// defaultRevenueWindowCount is the number of rolling windows over which
	// the incoming-revenue aggregated average is measured; BOLT #1280
	// (window_total) recommends at least 6. It is distinct from
	// defaultReputationMultiplier, which sizes only the outgoing-reputation
	// window.
	defaultRevenueWindowCount = 6

	// defaultGeneralBucketPercent is the share of a channel's slots and
	// liquidity given to the general bucket.
	defaultGeneralBucketPercent = 40

	// defaultCongestionBucketPercent is the share of a channel's slots and
	// liquidity given to the congestion bucket. The protected bucket takes
	// the rest.
	defaultCongestionBucketPercent = 20

	// blockInterval is the assumed time per block, used to convert cltv
	// deltas to durations.
	blockInterval = 10 * time.Minute
)

// Config holds the tunable parameters of the reputation subsystem. The
// zero value is not valid; use DefaultConfig and override as needed.
type Config struct {
	// ResolutionPeriod is the duration within which an HTLC resolution is
	// considered "good" behaviour (no opportunity cost).
	ResolutionPeriod time.Duration

	// RevenueWindow is the rolling window over which incoming-channel
	// revenue is measured.
	RevenueWindow time.Duration

	// ReputationMultiplier scales RevenueWindow to give the (longer) window
	// over which outgoing-channel reputation is measured.
	ReputationMultiplier uint8

	// RevenueWindowCount is the number of rolling RevenueWindow-sized
	// windows over which the incoming-revenue aggregated average is
	// measured. It is distinct from ReputationMultiplier, which sizes only
	// the outgoing-reputation window.
	RevenueWindowCount uint8

	// OpenChannels returns the ids of the channels that are currently
	// open. When set, the state loaded from the store at start is checked
	// against it and the rows of channels that are no longer open are
	// dropped, so that a channel whose row could not be deleted when it
	// closed does not come back on restart. When nil, every row is kept.
	OpenChannels func() ([]lnwire.ChannelID, error)

	// Enforce makes the decisions take effect: HTLCs that are refused are
	// failed back and HTLCs that use protected or congestion resources
	// are offered as accountable. When false the decisions are only
	// logged and forwarding is unaffected.
	Enforce bool

	// GeneralBucketPercent is the share of each incoming channel's slots
	// and liquidity given to the general bucket.
	GeneralBucketPercent uint8

	// CongestionBucketPercent is the share given to the congestion
	// bucket. The protected bucket takes what is left.
	CongestionBucketPercent uint8

	// Salt keys the assignment of general bucket slots to channel pairs.
	// It should be random and stable across restarts, so that peers can
	// neither predict their slots nor get new ones by reconnecting. A
	// zero salt is replaced by a random one.
	Salt [32]byte
}

// DefaultConfig returns the recommended default configuration.
func DefaultConfig() Config {
	return Config{
		ResolutionPeriod:        defaultResolutionPeriod,
		RevenueWindow:           defaultRevenueWindow,
		ReputationMultiplier:    defaultReputationMultiplier,
		RevenueWindowCount:      defaultRevenueWindowCount,
		GeneralBucketPercent:    defaultGeneralBucketPercent,
		CongestionBucketPercent: defaultCongestionBucketPercent,
	}
}

// Validate ensures the configuration is internally consistent.
func (c Config) Validate() error {
	if c.ResolutionPeriod <= 0 {
		return fmt.Errorf("resolution period must be positive, got %v",
			c.ResolutionPeriod)
	}

	if c.RevenueWindow <= 0 {
		return fmt.Errorf("revenue window must be positive, got %v",
			c.RevenueWindow)
	}

	if c.ReputationMultiplier == 0 {
		return fmt.Errorf("reputation multiplier must be positive")
	}

	if c.RevenueWindowCount == 0 {
		return fmt.Errorf("revenue window count must be positive")
	}

	buckets := int(c.GeneralBucketPercent) + int(c.CongestionBucketPercent)
	if buckets > 100 {
		return fmt.Errorf("general and congestion buckets take %d%%, "+
			"more than the whole channel", buckets)
	}

	return nil
}

// reputationWindow returns the rolling window over which outgoing-channel
// reputation is tracked.
func (c Config) reputationWindow() time.Duration {
	return c.RevenueWindow * time.Duration(c.ReputationMultiplier)
}
