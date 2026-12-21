package lnd

import (
	"errors"
	"fmt"

	"github.com/btcsuite/btclog/v2"
	"github.com/lightningnetwork/lnd/bolt12handler"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/keychain"
	"github.com/lightningnetwork/lnd/lnrpc/signrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// errBolt12ReceiveOff is the error of a node that runs with BOLT 12 offers but
// cannot derive its BOLT 12 receive keys.
var errBolt12ReceiveOff = errors.New("BOLT 12 receive is turned off")

// deriveBolt12PathIDKeys derives the path id keys of BOLT 12 receive. When the
// keys cannot be derived, for example because the remote signer refuses the
// receive key family, it logs a warning that says why and how to fix it, and
// returns an error that wraps errBolt12ReceiveOff.
func deriveBolt12PathIDKeys(keyRing keychain.ECDHRing,
	nodeECDH bolt12handler.ECDHer,
	logger btclog.Logger) (bolt12handler.PathIDKeyRing, error) {

	keys, err := bolt12handler.DerivePathIDKeyRing(keyRing, nodeECDH)
	if err == nil {
		return keys, nil
	}

	perm := fmt.Sprintf("%s:%s", signrpc.ReceiveKeyPermission.Entity,
		signrpc.ReceiveKeyPermission.Action)
	offErr := fmt.Errorf("%w: unable to derive the BOLT 12 receive "+
		"keys: %w; with a remote signer, bake the signer macaroon "+
		"with the %s permission (lncli bakemacaroon ... %s), set it "+
		"as remotesigner.macaroonpath and restart",
		errBolt12ReceiveOff, err, perm, perm)

	logger.Warnf("%v. Until then the node answers no BOLT 12 invoice "+
		"request, creates no offer and settles no BOLT 12 payment",
		offErr)

	return bolt12handler.PathIDKeyRing{}, offErr
}

// bolt12ReceiveConfig holds the dependencies of BOLT 12 receive.
type bolt12ReceiveConfig struct {
	// keyRing signs with the node key and derives the receive keys.
	keyRing bolt12handler.KeyRing

	// nodeKeyLoc is the locator of the node key.
	nodeKeyLoc keychain.KeyLocator

	// nodeKeyECDH is the ECDH of the node key.
	nodeKeyECDH keychain.SingleKeyECDH

	// bestHeight gives the best block height.
	bestHeight bolt12handler.BestHeightFunc

	// genesisHash is the genesis hash of the active chain.
	genesisHash [32]byte

	// finalCLTVDelta is the final CLTV delta of the invoices.
	finalCLTVDelta uint16

	// logger gets the warning when BOLT 12 receive is turned off.
	logger btclog.Logger
}

// setupBolt12Receive sets up the BOLT 12 invoice request handler and the
// invoice reconstructor of the registry config. It needs the offer store.
//
// When the receive keys cannot be derived, BOLT 12 receive is turned off and
// the node runs on: the handler is not made, so no invoice request is
// answered; the registry gets no reconstructor, so no BOLT 12 HTLC settles;
// and CreateOffer refuses new offers with the reason. The stored offers can
// still be listed, disabled and enabled. setupBolt12Receive returns an error
// only for a config that the handler refuses.
func (s *server) setupBolt12Receive(cfg *bolt12ReceiveConfig,
	registryConfig *invoices.RegistryConfig) error {

	keys, err := deriveBolt12PathIDKeys(
		cfg.keyRing, cfg.nodeKeyECDH, cfg.logger,
	)
	if err != nil {
		s.bolt12ReceiveErr = err

		return nil
	}
	s.bolt12PathIDKeys = keys

	signer := bolt12handler.NewKeyRingSigner(
		cfg.keyRing, cfg.nodeKeyLoc, cfg.nodeKeyECDH.PubKey(),
	)
	s.bolt12Replier = bolt12handler.NewServerOnionReplier(
		s, s.findReplyRoute,
	)

	s.bolt12Handler, err = bolt12handler.NewHandler(
		s.offerStore, s.bolt12Replier, signer, keys, s,
		clock.NewDefaultClock(), cfg.bestHeight, cfg.genesisHash,
		cfg.finalCLTVDelta,
	)
	if err != nil {
		return err
	}

	// The registry rebuilds a BOLT 12 invoice from the invoice envelope
	// of each HTLC.
	registryConfig.Bolt12Reconstructor = bolt12handler.NewReconstructor(
		keys, s.offerStore, cfg.genesisHash, cfg.finalCLTVDelta,
		registryConfig.Clock, cfg.bestHeight,
	)

	return nil
}

// bolt12ReceiveStatus returns the gRPC error of an RPC that needs BOLT 12
// receive, or nil when BOLT 12 receive runs.
func (s *server) bolt12ReceiveStatus() error {
	if s.bolt12ReceiveErr == nil {
		return nil
	}

	return status.Error(
		codes.FailedPrecondition, s.bolt12ReceiveErr.Error(),
	)
}
