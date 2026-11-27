//go:build dev
// +build dev

package devrpc

import (
	"github.com/btcsuite/btcd/chaincfg/v2"
	graphdb "github.com/lightningnetwork/lnd/graph/db"
	"github.com/lightningnetwork/lnd/htlcswitch"
)

// Config is the primary configuration struct for the DEV RPC server. It
// contains all the items required for the rpc server to carry out its
// duties. Any fields with struct tags are meant to be parsed as normal
// configuration options, while if able to be populated, the latter fields MUST
// also be specified.
type Config struct {
	ActiveNetParams *chaincfg.Params
	GraphDB         *graphdb.ChannelGraph
	Switch          *htlcswitch.Switch

	// OfferCreator is nil when the node runs without BOLT 12 offers.
	OfferCreator OfferCreator

	// Bolt12Backend is always set because DecodeOffer needs no offer
	// store.
	Bolt12Backend Bolt12Backend
}
