package lncfg

import (
	"fmt"
	"time"
)

const (
	// DefaultReputationGeneralBucketPercent is the share of each channel's
	// incoming resources open to all peers.
	DefaultReputationGeneralBucketPercent = 40

	// DefaultReputationCongestionBucketPercent is the share of each
	// channel's incoming resources kept for peers without reputation once
	// the general share is full.
	DefaultReputationCongestionBucketPercent = 20

	// DefaultReputationResolutionPeriod is the time an HTLC may take to
	// resolve without counting as slow.
	DefaultReputationResolutionPeriod = 90 * time.Second
)

// Routing holds the configuration options for routing.
//
//nolint:ll
type Routing struct {
	AssumeChannelValid bool `long:"assumechanvalid" description:"DEPRECATED: Skip checking channel spentness during graph validation. This speedup comes at the risk of using an unvalidated view of the network for routing. (default: false)" hidden:"true"`

	StrictZombiePruning bool `long:"strictgraphpruning" description:"If true, then the graph will be pruned more aggressively for zombies. In practice this means that edges with a single stale edge will be considered a zombie."`

	NoReputation bool `long:"no-reputation" description:"EXPERIMENTAL: disable the local reputation subsystem (channel jamming mitigation), which is enabled by default. The subsystem observes HTLC forwarding to compute reputation and decides for each forward whether it goes ahead. Unless routing.reputation.enforce is set the decisions are only logged and routing is not affected."`

	Reputation Reputation `group:"reputation" namespace:"reputation"`

	BlindedPaths BlindedPaths `group:"blinding" namespace:"blinding"`
}

// Reputation holds the configuration options for the local reputation
// subsystem.
//
//nolint:ll
type Reputation struct {
	Enforce                 bool          `long:"enforce" description:"EXPERIMENTAL: act on the reputation decisions. HTLCs that are refused are failed back with temporary_channel_failure and HTLCs that use protected or congestion resources are offered as accountable. Off by default, in which case the decisions are only logged."`
	GeneralBucketPercent    uint8         `long:"general-bucket-percent" description:"The share of each channel's incoming HTLC slots and in-flight value that any peer may use, in percent."`
	CongestionBucketPercent uint8         `long:"congestion-bucket-percent" description:"The share of each channel's incoming HTLC slots and in-flight value kept for peers without reputation once the general share is full, in percent. What the general and congestion shares leave is reserved for peers with reputation."`
	ResolutionPeriod        time.Duration `long:"resolution-period" description:"The time an HTLC may take to resolve without counting as slow for reputation."`
}

// BlindedPaths holds the configuration options for blinded path construction.
//
//nolint:ll
type BlindedPaths struct {
	MinNumRealHops           uint8   `long:"min-num-real-hops" description:"The minimum number of real hops to include in a blinded path. This doesn't include our node, so if the minimum is 1, then the path will contain at minimum our node along with an introduction node hop. If it is zero then the shortest path will use our node as an introduction node."`
	NumHops                  uint8   `long:"num-hops" description:"The number of hops to include in a blinded path. This doesn't include our node, so if it is 1, then the path will contain our node along with an introduction node or dummy node hop. If paths shorter than NumHops is found, then they will be padded using dummy hops."`
	MaxNumPaths              uint8   `long:"max-num-paths" description:"The maximum number of blinded paths to select and add to an invoice."`
	PolicyIncreaseMultiplier float64 `long:"policy-increase-multiplier" description:"The amount by which to increase certain policy values of hops on a blinded path in order to add a probing buffer."`
	PolicyDecreaseMultiplier float64 `long:"policy-decrease-multiplier" description:"The amount by which to decrease certain policy values of hops on a blinded path in order to add a probing buffer."`
}

// Validate checks that the various routing config options are sane.
//
// NOTE: this is part of the Validator interface.
func (r *Routing) Validate() error {
	buckets := int(r.Reputation.GeneralBucketPercent) +
		int(r.Reputation.CongestionBucketPercent)
	if buckets > 100 {
		return fmt.Errorf("the reputation general and congestion "+
			"buckets take %d%% of the channel, at most 100%% is "+
			"allowed", buckets)
	}

	if r.Reputation.ResolutionPeriod <= 0 {
		return fmt.Errorf("the reputation resolution period must be " +
			"positive")
	}

	if r.BlindedPaths.MinNumRealHops > r.BlindedPaths.NumHops {
		return fmt.Errorf("the minimum number of real hops in a " +
			"blinded path must be smaller than or equal to the " +
			"number of hops expected to be included in each path")
	}

	if r.BlindedPaths.MaxNumPaths == 0 {
		return fmt.Errorf("blinded max num paths cannot be 0")
	}

	if r.BlindedPaths.PolicyIncreaseMultiplier < 1 {
		return fmt.Errorf("the blinded route policy increase " +
			"multiplier must be greater than or equal to 1")
	}

	if r.BlindedPaths.PolicyDecreaseMultiplier > 1 ||
		r.BlindedPaths.PolicyDecreaseMultiplier < 0 {

		return fmt.Errorf("the blinded route policy decrease " +
			"multiplier must be in the range (0,1]")
	}

	return nil
}
