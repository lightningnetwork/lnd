package onionmessage

import (
	"context"

	graphdb "github.com/lightningnetwork/lnd/graph/db"
	"github.com/lightningnetwork/lnd/routing/route"
)

// connectedFirstHopGraph is a graphdb.NodeTraverser that hides the channels of
// the source node to peers that are not connected.
type connectedFirstHopGraph struct {
	graphdb.NodeTraverser

	source    route.Vertex
	connected func(route.Vertex) bool
}

// NewConnectedFirstHopGraph wraps graph so that a search from source only uses
// first hops for which connected returns true. A route over a first hop that
// is not connected cannot carry an onion message.
func NewConnectedFirstHopGraph(graph graphdb.NodeTraverser, source route.Vertex,
	connected func(route.Vertex) bool) graphdb.NodeTraverser {

	return &connectedFirstHopGraph{
		NodeTraverser: graph,
		source:        source,
		connected:     connected,
	}
}

// ForEachNodeDirectedChannel calls cb for every channel of nodePub. For the
// source node, it skips the channels to peers that are not connected.
//
// NOTE: This is part of the graphdb.NodeTraverser interface.
func (g *connectedFirstHopGraph) ForEachNodeDirectedChannel(
	ctx context.Context, nodePub route.Vertex,
	cb func(channel *graphdb.DirectedChannel) error,
	reset func()) error {

	if nodePub != g.source {
		return g.NodeTraverser.ForEachNodeDirectedChannel(
			ctx, nodePub, cb, reset,
		)
	}

	return g.NodeTraverser.ForEachNodeDirectedChannel(
		ctx, nodePub, func(channel *graphdb.DirectedChannel) error {
			if !g.connected(channel.OtherNode) {
				return nil
			}

			return cb(channel)
		}, reset,
	)
}
