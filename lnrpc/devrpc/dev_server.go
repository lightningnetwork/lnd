//go:build dev
// +build dev

package devrpc

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/lncfg"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/offers"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"gopkg.in/macaroon-bakery.v2/bakery"
)

const (
	// subServerName is the name of the sub rpc server. We'll use this name
	// to register ourselves, and we also require that the main
	// SubServerConfigDispatcher instance recognize tt as the name of our
	// RPC service.
	subServerName = "DevRPC"
)

var (
	// macPermissions maps RPC calls to the permissions they require.
	macPermissions = map[string][]bakery.Op{
		"/devrpc.Dev/ImportGraph": {{
			Entity: "offchain",
			Action: "write",
		}},
		"/devrpc.Dev/Quiesce": {{
			Entity: "offchain",
			Action: "write",
		}},
		"/devrpc.Dev/CreateOffer": {{
			Entity: "offchain",
			Action: "write",
		}},
		"/devrpc.Dev/DecodeOffer": {{
			Entity: "offchain",
			Action: "read",
		}},
		"/devrpc.Dev/ListOffers": {{
			Entity: "offchain",
			Action: "read",
		}},
		"/devrpc.Dev/DisableOffer": {{
			Entity: "offchain",
			Action: "write",
		}},
		"/devrpc.Dev/EnableOffer": {{
			Entity: "offchain",
			Action: "write",
		}},
	}
)

// ServerShell is a shell struct holding a reference to the actual sub-server.
// It is used to register the gRPC sub-server with the root server before we
// have the necessary dependencies to populate the actual sub-server.
type ServerShell struct {
	DevServer
}

// Server is a sub-server of the main RPC server: the dev RPC. This sub
// RPC server allows developers to set and query LND state that is not possible
// during normal operation.
type Server struct {
	started  int32 // To be used atomically.
	shutdown int32 // To be used atomically.
	quit     chan struct{}

	// Required by the grpc-gateway/v2 library for forward compatibility.
	// Must be after the atomically used variables to not break struct
	// alignment.
	UnimplementedDevServer

	cfg *Config
}

// A compile time check to ensure that Server fully implements the
// DevServer gRPC service.
var _ DevServer = (*Server)(nil)

// New returns a new instance of the devrpc Dev sub-server. We also return the
// set of permissions for the macaroons that we may create within this method.
// If the macaroons we need aren't found in the filepath, then we'll create them
// on start up. If we're unable to locate, or create the macaroons we need, then
// we'll return with an error.
func New(cfg *Config) (*Server, lnrpc.MacaroonPerms, error) {
	// We don't create any new macaroons for this subserver, instead reuse
	// existing onchain/offchain permissions.
	server := &Server{
		quit: make(chan struct{}),
		cfg:  cfg,
	}

	return server, macPermissions, nil
}

// Start launches any helper goroutines required for the Server to function.
//
// NOTE: This is part of the lnrpc.SubServer interface.
func (s *Server) Start() error {
	if atomic.AddInt32(&s.started, 1) != 1 {
		return nil
	}

	return nil
}

// Stop signals any active goroutines for a graceful closure.
//
// NOTE: This is part of the lnrpc.SubServer interface.
func (s *Server) Stop() error {
	if atomic.AddInt32(&s.shutdown, 1) != 1 {
		return nil
	}

	close(s.quit)

	return nil
}

// Name returns a unique string representation of the sub-server. This can be
// used to identify the sub-server and also de-duplicate them.
//
// NOTE: This is part of the lnrpc.SubServer interface.
func (s *Server) Name() string {
	return subServerName
}

// RegisterWithRootServer will be called by the root gRPC server to direct a
// sub RPC server to register itself with the main gRPC root server. Until this
// is called, each sub-server won't be able to have
// requests routed towards it.
//
// NOTE: This is part of the lnrpc.GrpcHandler interface.
func (r *ServerShell) RegisterWithRootServer(grpcServer *grpc.Server) error {
	// We make sure that we register it with the main gRPC server to ensure
	// all our methods are routed properly.
	RegisterDevServer(grpcServer, r)

	log.Debugf("DEV RPC server successfully registered with root the " +
		"gRPC server")

	return nil
}

// RegisterWithRestServer will be called by the root REST mux to direct a sub
// RPC server to register itself with the main REST mux server. Until this is
// called, each sub-server won't be able to have requests routed towards it.
//
// NOTE: This is part of the lnrpc.GrpcHandler interface.
func (r *ServerShell) RegisterWithRestServer(ctx context.Context,
	mux *runtime.ServeMux, dest string, opts []grpc.DialOption) error {

	// We make sure that we register it with the main REST server to ensure
	// all our methods are routed properly.
	err := RegisterDevHandlerFromEndpoint(ctx, mux, dest, opts)
	if err != nil {
		log.Errorf("Could not register DEV REST server with the root "+
			"REST server: %v", err)
		return err
	}

	log.Debugf("DEV REST server successfully registered with the root " +
		"REST server")
	return nil
}

// CreateSubServer populates the subserver's dependencies using the passed
// SubServerConfigDispatcher. This method should fully initialize the
// sub-server instance, making it ready for action. It returns the macaroon
// permissions that the sub-server wishes to pass on to the root server for all
// methods routed towards it.
//
// NOTE: This is part of the lnrpc.GrpcHandler interface.
func (r *ServerShell) CreateSubServer(configRegistry lnrpc.SubServerConfigDispatcher) (
	lnrpc.SubServer, lnrpc.MacaroonPerms, error) {

	subServer, macPermissions, err := createNewSubServer(configRegistry)
	if err != nil {
		return nil, nil, err
	}

	r.DevServer = subServer
	return subServer, macPermissions, nil
}

func parseOutPoint(s string) (*wire.OutPoint, error) {
	split := strings.Split(s, ":")
	if len(split) != 2 {
		return nil, fmt.Errorf("expecting outpoint to be in format of: " +
			"txid:index")
	}

	index, err := strconv.ParseInt(split[1], 10, 32)
	if err != nil {
		return nil, fmt.Errorf("unable to decode output index: %w", err)
	}

	txid, err := chainhash.NewHashFromStr(split[0])
	if err != nil {
		return nil, fmt.Errorf("unable to parse hex string: %w", err)
	}

	return &wire.OutPoint{
		Hash:  *txid,
		Index: uint32(index),
	}, nil
}

func parsePubKey(pubKeyStr string) ([33]byte, error) {
	var pubKey [33]byte
	pubKeyBytes, err := hex.DecodeString(pubKeyStr)
	if err != nil || len(pubKeyBytes) != 33 {
		return pubKey, fmt.Errorf("invalid pubkey: %v", pubKeyStr)
	}

	copy(pubKey[:], pubKeyBytes)
	return pubKey, nil
}

// ImportGraph imports a graph dump (without auth proofs).
//
// NOTE: Part of the DevServer interface.
func (s *Server) ImportGraph(ctx context.Context,
	graph *lnrpc.ChannelGraph) (*ImportGraphResponse, error) {

	// Obtain the pointer to the global singleton channel graph.
	graphDB := s.cfg.GraphDB

	for _, rpcNode := range graph.Nodes {
		pubKeyBytes, err := parsePubKey(rpcNode.PubKey)
		if err != nil {
			return nil, err
		}

		featureBits := make([]lnwire.FeatureBit, 0, len(rpcNode.Features))
		featureNames := make(map[lnwire.FeatureBit]string)

		for featureBit, feature := range rpcNode.Features {
			featureBits = append(
				featureBits, lnwire.FeatureBit(featureBit),
			)

			featureNames[lnwire.FeatureBit(featureBit)] = feature.Name
		}

		featureVector := lnwire.NewRawFeatureVector(featureBits...)

		nodeColor, err := lncfg.ParseHexColor(rpcNode.Color)
		if err != nil {
			return nil, err
		}

		node := models.NewV1Node(pubKeyBytes, &models.NodeV1Fields{
			LastUpdate: time.Unix(
				int64(rpcNode.LastUpdate), 0,
			),
			Alias:    rpcNode.Alias,
			Features: featureVector,
			Color:    nodeColor,
			// NOTE: this is a workaround to ensure that
			// HaveAnnouncement() returns true so that the other
			// fields are properly persisted.
			AuthSigBytes: []byte{0},
		})

		if err := graphDB.AddNode(ctx, node); err != nil {
			return nil, fmt.Errorf("unable to add node %v: %w",
				rpcNode.PubKey, err)
		}

		log.Debugf("Imported node: %v", rpcNode.PubKey)
	}

	for _, rpcEdge := range graph.Edges {

		node1, err := parsePubKey(rpcEdge.Node1Pub)
		if err != nil {
			return nil, err
		}

		node2, err := parsePubKey(rpcEdge.Node2Pub)
		if err != nil {
			return nil, err
		}

		channelPoint, err := parseOutPoint(rpcEdge.ChanPoint)
		if err != nil {
			return nil, err
		}

		edge, err := models.NewV1Channel(
			rpcEdge.ChannelId, *s.cfg.ActiveNetParams.GenesisHash,
			node1, node2, &models.ChannelV1Fields{},
			models.WithCapacity(btcutil.Amount(rpcEdge.Capacity)),
			models.WithChannelPoint(*channelPoint),
		)
		if err != nil {
			return nil, err
		}

		if err := graphDB.AddChannelEdge(ctx, edge); err != nil {
			return nil, fmt.Errorf("unable to add edge %v: %w",
				rpcEdge.ChanPoint, err)
		}

		makePolicy := func(rpcPolicy *lnrpc.RoutingPolicy) *models.ChannelEdgePolicy { //nolint:ll
			policy := &models.ChannelEdgePolicy{
				Version:   lnwire.GossipVersion1,
				ChannelID: rpcEdge.ChannelId,
				LastUpdate: time.Unix(
					int64(rpcPolicy.LastUpdate), 0,
				),
				TimeLockDelta: uint16(
					rpcPolicy.TimeLockDelta,
				),
				MinHTLC: lnwire.MilliSatoshi(
					rpcPolicy.MinHtlc,
				),
				FeeBaseMSat: lnwire.MilliSatoshi(
					rpcPolicy.FeeBaseMsat,
				),
				FeeProportionalMillionths: lnwire.MilliSatoshi(
					rpcPolicy.FeeRateMilliMsat,
				),
			}
			if rpcPolicy.MaxHtlcMsat > 0 {
				policy.MaxHTLC = lnwire.MilliSatoshi(
					rpcPolicy.MaxHtlcMsat,
				)
				policy.MessageFlags |=
					lnwire.ChanUpdateRequiredMaxHtlc
			}

			return policy
		}

		if rpcEdge.Node1Policy != nil {
			policy := makePolicy(rpcEdge.Node1Policy)
			policy.ChannelFlags = 0
			err := graphDB.UpdateEdgePolicy(ctx, policy)
			if err != nil {
				return nil, fmt.Errorf(
					"unable to update policy: %v", err)
			}
		}

		if rpcEdge.Node2Policy != nil {
			policy := makePolicy(rpcEdge.Node2Policy)
			policy.ChannelFlags = 1
			err := graphDB.UpdateEdgePolicy(ctx, policy)
			if err != nil {
				return nil, fmt.Errorf(
					"unable to update policy: %v", err)
			}
		}

		log.Debugf("Added edge: %v", rpcEdge.ChannelId)
	}

	return &ImportGraphResponse{}, nil
}

// Quiesce initiates the quiescence process for the channel with the given
// channel ID. This method will block until the channel is fully quiesced.
func (s *Server) Quiesce(_ context.Context, in *QuiescenceRequest) (
	*QuiescenceResponse, error) {

	txid, err := lnrpc.GetChanPointFundingTxid(in.ChanId)
	if err != nil {
		return nil, err
	}

	op := wire.NewOutPoint(txid, in.ChanId.OutputIndex)
	cid := lnwire.NewChanIDFromOutPoint(*op)
	ln, err := s.cfg.Switch.GetLink(cid)
	if err != nil {
		return nil, err
	}

	select {
	case result := <-ln.InitStfu():
		mkResp := func(b lntypes.ChannelParty) *QuiescenceResponse {
			return &QuiescenceResponse{Initiator: b.IsLocal()}
		}

		return fn.MapOk(mkResp)(result).Unpack()

	case <-s.quit:
		return nil, fmt.Errorf("server shutting down")
	}
}

// CreateOffer creates a persisted BOLT 12 offer and returns its encoded
// string and offer hash.
func (s *Server) CreateOffer(ctx context.Context,
	req *CreateOfferRequest) (*CreateOfferResponse, error) {

	if s.cfg.OfferCreator == nil {
		return nil, ErrBolt12Disabled
	}

	// BOLT 12 requires a description for an offer with an amount. The
	// encoder enforces it too, but its error has no gRPC code.
	if req.AmountMsat > 0 && req.Description == "" {
		return nil, status.Error(codes.InvalidArgument, "an offer "+
			"with an amount requires a description")
	}

	if req.PublicNodeId && req.BlindedPathConfig != nil {
		return nil, status.Error(codes.InvalidArgument, "an offer "+
			"with public_node_id has no blinded paths to configure")
	}

	result, err := s.cfg.OfferCreator.CreateOffer(
		ctx, req.Description, req.AmountMsat, req.AbsoluteExpiry,
		fn.OptionFromPtr(req.QuantityMax), req.PublicNodeId,
		req.BlindedPathConfig,
	)
	switch {
	case errors.Is(err, offers.ErrExpiryNotInFuture),
		errors.Is(err, ErrInvalidPathConfig):

		return nil, status.Error(codes.InvalidArgument, err.Error())

	case errors.Is(err, offers.ErrOfferExists):
		return nil, status.Error(codes.AlreadyExists, err.Error())

	case err != nil:
		return nil, err
	}

	return &CreateOfferResponse{
		Offer:     result.Encoded,
		OfferHash: result.Hash[:],
	}, nil
}

// DecodeOffer returns the fields of a bech32-encoded BOLT 12 offer string.
// It returns an error if the offer string is malformed.
func (s *Server) DecodeOffer(ctx context.Context,
	req *DecodeOfferRequest) (*DecodeOfferResponse, error) {

	return s.cfg.Bolt12Backend.DecodeOffer(ctx, req)
}

// defaultNumMaxOffers is the number of offers ListOffers returns when the
// request sets no maximum.
const defaultNumMaxOffers = 100

// ListOffers returns the offers of this node in creation order.
func (s *Server) ListOffers(ctx context.Context,
	req *ListOffersRequest) (*ListOffersResponse, error) {

	if s.cfg.Bolt12Backend == nil {
		return nil, ErrBolt12Disabled
	}

	limit := req.NumMaxOffers
	if limit == 0 {
		limit = defaultNumMaxOffers
	}

	list, err := s.cfg.Bolt12Backend.ListOffers(
		ctx, req.IndexOffset, limit,
	)
	if err != nil {
		return nil, err
	}

	resp := &ListOffersResponse{
		Offers: list,
	}
	if len(list) > 0 {
		resp.LastIndexOffset = list[len(list)-1].Index
	}

	return resp, nil
}

// DisableOffer disables an offer of this node. A disabled offer takes no new
// invoice requests and no new payments. It also takes no payments for the
// invoices it already issued. Disabling a disabled offer succeeds.
func (s *Server) DisableOffer(ctx context.Context,
	req *DisableOfferRequest) (*DisableOfferResponse, error) {

	err := s.setOfferDisabled(ctx, req.OfferHash, true)
	if err != nil {
		return nil, err
	}

	return &DisableOfferResponse{}, nil
}

// EnableOffer enables an offer of this node again. An enabled offer takes
// new invoice requests and new payments. Enabling an enabled offer succeeds.
func (s *Server) EnableOffer(ctx context.Context,
	req *EnableOfferRequest) (*EnableOfferResponse, error) {

	err := s.setOfferDisabled(ctx, req.OfferHash, false)
	if err != nil {
		return nil, err
	}

	return &EnableOfferResponse{}, nil
}

// setOfferDisabled sets whether the offer with the given hash is disabled,
// through the BOLT 12 backend. It returns ErrBolt12Disabled when the node has
// no backend, and InvalidArgument when the hash is not 32 bytes.
func (s *Server) setOfferDisabled(ctx context.Context, offerHash []byte,
	disabled bool) error {

	if s.cfg.Bolt12Backend == nil {
		return ErrBolt12Disabled
	}

	hash, err := lntypes.MakeHash(offerHash)
	if err != nil {
		return status.Error(codes.InvalidArgument, "offer_hash "+
			"must be 32 bytes")
	}

	if disabled {
		err = s.cfg.Bolt12Backend.DisableOffer(ctx, hash)
	} else {
		err = s.cfg.Bolt12Backend.EnableOffer(ctx, hash)
	}
	switch {
	case errors.Is(err, offers.ErrOfferNotFound):
		return status.Error(codes.NotFound, err.Error())

	case err != nil:
		return err
	}

	return nil
}
