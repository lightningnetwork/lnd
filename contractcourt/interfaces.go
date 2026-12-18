package contractcourt

import (
	"context"
	"io"

	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/htlcswitch/hop"
	"github.com/lightningnetwork/lnd/input"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwallet/chainfee"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/sweep"
)

// Registry is an interface which represents the invoice registry.
type Registry interface {
	// LookupInvoice attempts to look up an invoice according to its 32
	// byte payment hash.
	LookupInvoice(context.Context, lntypes.Hash) (invoices.Invoice, error)

	// NotifyExitHopHtlc attempts to mark an invoice as settled. If the
	// invoice is a debug invoice, then this method is a noop as debug
	// invoices are never fully settled. The return value describes how the
	// htlc should be resolved. If the htlc cannot be resolved immediately,
	// the resolution is sent on the passed in hodlChan later.
	NotifyExitHopHtlc(payHash lntypes.Hash, paidAmount lnwire.MilliSatoshi,
		expiry uint32, currentHeight int32,
		circuitKey models.CircuitKey, hodlChan chan<- interface{},
		wireCustomRecords lnwire.CustomRecords,
		payload invoices.Payload) (invoices.HtlcResolution, error)

	// HodlUnsubscribeAll unsubscribes from all htlc resolutions.
	HodlUnsubscribeAll(subscriber chan<- interface{})

	// LookupAMPHtlcPreimage returns the child preimage of a settled AMP
	// HTLC that pays to the given hash within the given set. False is
	// returned if no such settled HTLC is known.
	LookupAMPHtlcPreimage(ctx context.Context, setID [32]byte,
		hash lntypes.Hash) (lntypes.Preimage, bool, error)

	// ResolveExitHopHtlcAtExpiry atomically returns a preimage already
	// released for an exit-hop HTLC, or makes an accepted HTLC terminal so
	// that a later invoice settlement cannot include it. False is returned
	// if no preimage was released.
	ResolveExitHopHtlcAtExpiry(ctx context.Context, hash lntypes.Hash,
		setID *[32]byte, key models.CircuitKey) (lntypes.Preimage,
		bool, error)
}

// CustomHtlcChecker identifies HTLCs whose final-hop amount validation is
// handled by auxiliary channel logic instead of the standard onion amount
// field.
type CustomHtlcChecker interface {
	// IsCustomHTLC returns true if the HTLC carries custom records that
	// make it subject to auxiliary HTLC handling.
	IsCustomHTLC(htlcRecords lnwire.CustomRecords) bool
}

// OnionProcessor is an interface used to decode onion blobs.
type OnionProcessor interface {
	// ReconstructHopIterator attempts to decode a valid sphinx packet from
	// the passed io.Reader instance.
	ReconstructHopIterator(r io.Reader, rHash []byte,
		blindingInfo hop.ReconstructBlindingInfo) (hop.Iterator, error)
}

// UtxoSweeper defines the sweep functions that contract court requires.
type UtxoSweeper interface {
	// SweepInput sweeps inputs back into the wallet.
	SweepInput(input input.Input, params sweep.Params) (chan sweep.Result,
		error)

	// PublishPreSignedTx hands a fully signed, immutable transaction to
	// the sweeper, which owns its publication (gated on its locktime and
	// retried per block) and the CPFP of its anchor output. The returned
	// channel receives the single final outcome, which only arrives once
	// an input of the transaction is spent on chain, by the transaction
	// itself or by a conflicting one, or when the sweeper shuts down.
	PublishPreSignedTx(req sweep.PreSignedTxRequest) (<-chan sweep.Result,
		error)

	// RelayFeePerKW returns the minimum fee rate required for transactions
	// to be relayed.
	RelayFeePerKW() chainfee.SatPerKWeight

	// UpdateParams allows updating the sweep parameters of a pending input
	// in the UtxoSweeper. This function can be used to provide an updated
	// fee preference that will be used for a new sweep transaction of the
	// input that will act as a replacement transaction (RBF) of the
	// original sweeping transaction, if any.
	UpdateParams(input wire.OutPoint, params sweep.Params) (
		chan sweep.Result, error)
}

// HtlcNotifier defines the notification functions that contract court requires.
type HtlcNotifier interface {
	// NotifyFinalHtlcEvent notifies the HtlcNotifier that the final outcome
	// for an htlc has been determined.
	NotifyFinalHtlcEvent(key models.CircuitKey,
		info channeldb.FinalHtlcInfo)
}
