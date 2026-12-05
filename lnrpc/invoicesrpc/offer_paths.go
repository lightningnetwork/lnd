package invoicesrpc

import (
	"errors"
	"fmt"
	"math"

	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/onionmessage"
	"github.com/lightningnetwork/lnd/routing"
	"github.com/lightningnetwork/lnd/routing/route"
)

// OfferPathRestrictions returns the restrictions for the blinded message paths
// of an offer: the routing.blinding defaults with the overrides of pathCfg. It
// returns an error that wraps ErrInvalidPathConfig for restrictions that the
// offer paths cannot use.
func OfferPathRestrictions(defaults lncfg.BlindedPaths,
	pathCfg *lnrpc.BlindedPathConfig) (
	*routing.BlindedMessagePathRestrictions, error) {

	if pathCfg == nil {
		pathCfg = &lnrpc.BlindedPathConfig{}
	}

	// A path that starts at the node names the node in the offer, so every
	// offer path has a real hop, whatever the invoice self-only setting.
	// The checks use the uint32 values, which a uint8 can truncate.
	minNumHops := fn.OptionFromPtr(pathCfg.MinNumRealHops).UnwrapOr(
		uint32(max(1, defaults.MinNumRealHops)),
	)
	numHops := fn.OptionFromPtr(pathCfg.NumHops).UnwrapOr(
		uint32(defaults.NumHops),
	)
	maxNumPaths := fn.OptionFromPtr(pathCfg.MaxNumPaths).UnwrapOr(
		uint32(defaults.MaxNumPaths),
	)

	var err error
	switch {
	case len(pathCfg.IncomingChannelList) > 0:
		err = errors.New("offer paths do not support " +
			"incoming_channel_list")

	case minNumHops == 0:
		err = errors.New("the minimum number of real hops of an " +
			"offer path must be at least 1, because a path that " +
			"starts at the node names it")

	// The onion actor drops a message with more dummy hops.
	case numHops > onionmessage.MaxDummyHops:
		err = fmt.Errorf("the number of hops (%d) of an offer path "+
			"cannot be greater than %d", numHops,
			onionmessage.MaxDummyHops)

	case minNumHops > numHops:
		err = fmt.Errorf("the minimum number of real hops (%d) is "+
			"greater than the number of hops (%d) of an offer "+
			"path", minNumHops, numHops)

	case maxNumPaths == 0 || maxNumPaths > math.MaxUint8:
		err = fmt.Errorf("the maximum number of offer paths (%d) is "+
			"not in [1, %d]", maxNumPaths, math.MaxUint8)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidPathConfig,
			err)
	}

	restrictions := &routing.BlindedMessagePathRestrictions{
		MinNumHops:      uint8(minNumHops),
		NumHops:         uint8(numHops),
		MaxNumPaths:     uint8(maxNumPaths),
		NodeOmissionSet: fn.NewSet[route.Vertex](),
	}
	for _, nodeID := range pathCfg.NodeOmissionList {
		vertex, err := route.NewVertexFromBytes(nodeID)
		if err != nil {
			return nil, fmt.Errorf("%w: %w",
				ErrInvalidPathConfig, err)
		}

		restrictions.NodeOmissionSet.Add(vertex)
	}

	return restrictions, nil
}
