package bolt12handler

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/bits"
	"time"
	"unicode/utf8"

	"github.com/btcsuite/btcd/btcec/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/bolt12handler/envelope"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/routing"
	"github.com/lightningnetwork/lnd/routing/blindedpath"
	"github.com/lightningnetwork/lnd/tlv"
)

var (
	// errAmountOverflow is returned when offer_amount times
	// invreq_quantity does not fit in a uint64.
	errAmountOverflow = errors.New("invoice amount overflows uint64")

	// errIssuerIDMismatch is returned when offer_issuer_id is not the
	// node identity key. The payer would reject an invoice signed with the
	// node key.
	errIssuerIDMismatch = errors.New("offer_issuer_id is not the node " +
		"key")

	// errNoArrivalPathKey is returned for an offer without
	// offer_issuer_id when the key that the request arrived under is
	// unknown. The invoice must then be signed with the blinded node key
	// of the arrival path.
	errNoArrivalPathKey = errors.New("offer without offer_issuer_id " +
		"and no arrival path key")

	// errNoBlindedOfferPath is returned when no multi-hop payment path
	// exists for an invoice signed under a blinded node id. The single-hop
	// fallback names our node, which such an invoice hides.
	errNoBlindedOfferPath = errors.New("no multi-hop payment path for " +
		"an invoice signed under a blinded node id")

	// errMissingPayerID is returned for an invoice request without
	// invreq_payer_id. The invoice envelope must carry the payer id.
	errMissingPayerID = errors.New("invoice request has no " +
		"invreq_payer_id")

	// errCurrencyConversion is returned when the invoice amount needs a
	// conversion from offer_currency to msat. The handler has no exchange
	// rate.
	errCurrencyConversion = errors.New("offer_currency amount needs " +
		"conversion to msat")
)

// InvoiceConfig holds the dependencies and node settings of GenerateInvoice.
type InvoiceConfig struct {
	// Signer signs the invoice with the node identity key.
	Signer Signer

	// PathBuilder constructs the blinded payment paths. If it is nil, the
	// invoice uses a single-hop blinded path to this node.
	PathBuilder PaymentPathBuilder

	// PathIDKey computes the payment path id and the preimage of the
	// invoice.
	PathIDKey PathIDKey

	// Clock provides the invoice creation time.
	Clock clock.Clock

	// FinalCLTVDelta is the final CLTV delta that this node requires for
	// a payment. The daemon passes the same value as for BOLT 11 invoices.
	// The payment paths add routing.BlockPadding to it.
	FinalCLTVDelta uint16
}

// Validate returns an error if a required dependency of the config is not
// set. PathBuilder is optional.
func (c *InvoiceConfig) Validate() error {
	switch {
	case c.Signer == nil:
		return errors.New("invoice config has no signer")

	case c.Clock == nil:
		return errors.New("invoice config has no clock")

	case c.PathIDKey == PathIDKey{}:
		return errors.New("invoice config has no path id key")
	}

	return nil
}

// PaymentPathResult contains the blinded payment paths and corresponding pay
// info for a BOLT 12 invoice.
type PaymentPathResult struct {
	// Paths contains the blinded payment paths for the invoice.
	Paths []lnwire.BlindedPath

	// PayInfos contains the fee and CLTV policy for each path.
	PayInfos []bolt12.BlindedPayInfo
}

// PaymentPathBuilder constructs blinded payment paths for a BOLT 12 invoice.
// The builder receives the invoice amount, a path_id, and an optional invoice
// envelope to embed in the final hop's encrypted data.
type PaymentPathBuilder interface {
	// BuildPaymentPaths returns blinded payment paths suitable for
	// embedding in a BOLT 12 invoice. The context is the one of the
	// invoice request, so Handler.Stop ends the work.
	BuildPaymentPaths(ctx context.Context, amountMsat uint64,
		pathID []byte, invoiceEnvelope []byte) (*PaymentPathResult,
		error)

	// TotalInbound returns the usable inbound of all our channels. The
	// single-hop path can use any of them.
	TotalInbound() (lnwire.MilliSatoshi, error)
}

// InvoiceResult contains the output of invoice generation.
type InvoiceResult struct {
	// Invoice is the generated BOLT 12 invoice.
	Invoice *bolt12.Invoice

	// Encoded is the bech32-encoded invoice string (lni1...).
	Encoded string

	// Preimage is the 32-byte payment preimage.
	Preimage lntypes.Preimage

	// PaymentHash is the SHA256 of the preimage.
	PaymentHash lntypes.Hash

	// PathID is the 32-byte path identifier embedded in the blinded path.
	// Used as payment_addr for invoice lookup.
	PathID [32]byte
}

// GenerateInvoice creates a BOLT 12 invoice in response to a validated invoice
// request. The invoice mirrors the request. The invoice envelope records
// offerHash, the hash of the offer that the request answers. If
// cfg.PathBuilder is nil or fails, the invoice uses a single-hop blinded path
// to this node, unless the offer hides the node. An invoice that hides the
// node never names it, so it fails with errNoBlindedOfferPath instead.
// arrivalKey is the key behind the blinded node id that the request arrived
// at, and an offer without offer_issuer_id needs it. If ctx ends during the
// path search, GenerateInvoice returns the error of ctx.
func GenerateInvoice(ctx context.Context, cfg *InvoiceConfig,
	ir *bolt12.InvoiceRequest, offerHash [32]byte,
	arrivalKey fn.Option[KeyRef]) (*InvoiceResult, error) {

	if err := cfg.Validate(); err != nil {
		return nil, err
	}

	// Choose the identity the invoice is signed under. An offer that
	// publishes offer_paths instead of offer_issuer_id binds
	// invoice_node_id to the blinded node the payer reached, so signing
	// under our identity key would produce an invoice the payer must
	// reject.
	invoiceNodeID, signingKey, err := invoiceSigningIdentity(
		ir, cfg.Signer, arrivalKey,
	)
	if err != nil {
		return nil, err
	}

	payerID, err := ir.InvreqPayerID.ValOpt().UnwrapOrErr(
		errMissingPayerID,
	)
	if err != nil {
		return nil, err
	}

	// The envelope carries our copy of the payer note on every blinded
	// hop, so it keeps only a capped prefix. The invoice that the payer
	// gets mirrors the full note, but the node rebuilds its invoice from
	// the envelope, so the rest of a longer note is lost at settlement.
	// BOLT 12 sets no cap on the note, so GenerateInvoice cuts it and does
	// not reject the request.
	payerNote := truncatePayerNote(
		ir.InvreqPayerNote.ValOpt().UnwrapOr(nil),
	)

	// The envelope carries the invoice state for stateless BOLT 12
	// settlement. The envelope and the invoice share the creation time.
	invoiceAmount, err := computeInvoiceAmount(ir)
	if err != nil {
		return nil, err
	}
	now := cfg.Clock.Now()
	invoiceEnvelope, err := envelope.Encode(&envelope.Data{
		OfferHash: fn.Some(offerHash),
		PayerID:   [33]byte(payerID.SerializeCompressed()),
		CreatedAt: uint64(now.Unix()),
		Amount:    invoiceAmount,
		Quantity:  uint64(ir.InvreqQuantity.ValOpt().UnwrapOr(0)),
		PayerNote: payerNote,
	})
	if err != nil {
		return nil, fmt.Errorf("encode envelope: %w", err)
	}

	// The path id authenticates the envelope and gives the preimage, so
	// the node stores nothing until the payment arrives.
	binding := EnvelopeBinding(invoiceEnvelope)
	pathID, err := cfg.PathIDKey.newPaymentPathID(binding)
	if err != nil {
		return nil, err
	}
	preimage, ok := cfg.PathIDKey.checkPaymentPathID(pathID[:], binding)
	if !ok {
		return nil, errors.New("new payment path id does not verify")
	}
	paymentHash := preimage.Hash()

	// An invoice signed under a blinded node id hides our node, so none of
	// its payment paths may start at our node.
	hidesNode := !invoiceNodeID.IsEqual(cfg.Signer.NodePubKey())

	var pathResult *PaymentPathResult
	if cfg.PathBuilder != nil {
		pathResult, err = cfg.PathBuilder.BuildPaymentPaths(
			ctx, invoiceAmount, pathID[:], invoiceEnvelope,
		)
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()

		case err != nil:
			log.Debugf("Multi-hop payment path construction "+
				"failed, falling back to single-hop: %v",
				err)

			pathResult = nil

		case pathResult != nil && len(pathResult.Paths) == 0:
			log.Debugf("Multi-hop payment path construction " +
				"returned no paths, falling back to single-hop")

			pathResult = nil
		}
	}

	// The builder can also return a path that starts at our node, padded
	// with dummy hops. Such a path names our node, so a hidden node drops
	// it.
	if pathResult != nil && hidesNode {
		pathResult = withoutPathsFrom(
			pathResult, cfg.Signer.NodePubKey(),
		)
	}

	// An invoice signed under a blinded node id hides our node, so it
	// never uses the single-hop path.
	if pathResult == nil && hidesNode {
		return nil, errNoBlindedOfferPath
	}

	// The single-hop path must not promise more than our channels can
	// receive. The error is not a reject sentinel, so the payer learns
	// nothing new.
	if pathResult == nil && cfg.PathBuilder != nil {
		inbound, err := cfg.PathBuilder.TotalInbound()
		if err != nil {
			return nil, fmt.Errorf("total inbound: %w", err)
		}

		// Only the log states the inbound.
		amt := lnwire.MilliSatoshi(invoiceAmount)
		if inbound < amt {
			log.Debugf("Refusing single-hop path for amount %v "+
				"above inbound %v", amt, inbound)

			return nil, fmt.Errorf("%w: amount %v",
				blindedpath.ErrNotEnoughInbound, amt)
		}
	}

	// The single-hop path keeps the offer payable when the builder finds
	// no path through a peer. It names our node as the introduction node.
	// This shows nothing new, because the offer names our node in
	// offer_issuer_id.
	if pathResult == nil {
		path, pathErr := buildSingleHopBlindedPath(
			cfg.Signer.NodePubKey(), pathID[:], invoiceEnvelope,
		)
		if pathErr != nil {
			return nil, fmt.Errorf("build single-hop path: %w",
				pathErr)
		}

		log.Debugf("Using single-hop blinded payment path")

		pathResult = &PaymentPathResult{
			Paths: []lnwire.BlindedPath{path},
			PayInfos: []bolt12.BlindedPayInfo{{
				FeeBaseMsat:               0,
				FeeProportionalMillionths: 0,
				// Add BlockPadding so that the receiver does
				// not reject the HTLC if blocks are mined while
				// the payment is in flight. With blinded paths,
				// the receiver adds this padding, not the
				// sender.
				CltvExpiryDelta: cfg.FinalCLTVDelta +
					routing.BlockPadding,
				HtlcMinimumMsat: 0,
				HtlcMaximumMsat: invoiceAmount,
			}},
		}
	} else {
		log.Debugf("Using multi-hop blinded payment path with "+
			"%d path(s)", len(pathResult.Paths))
	}

	inv := buildInvoiceFromRequest(
		ir, invoiceNodeID, paymentHash, pathResult, invoiceAmount, now,
	)

	signedInv, encoded, err := signAndEncode(inv, cfg.Signer, signingKey)
	if err != nil {
		return nil, fmt.Errorf("sign invoice: %w", err)
	}

	return &InvoiceResult{
		Invoice:     signedInv,
		Encoded:     encoded,
		Preimage:    preimage,
		PaymentHash: paymentHash,
		PathID:      pathID,
	}, nil
}

// invoiceSigningIdentity resolves the key an invoice must be signed under and
// the invoice_node_id that names it.
//
// The spec gives offer_issuer_id precedence: when the offer published one, the
// payer checks invoice_node_id against it, so it must be our identity key.
// With offer_paths and no offer_issuer_id there is no published identity to
// sign under, so the binding falls to the blinded_node_id of the path the
// request arrived on. If that path key is unknown, signing fails here, because
// a payer rejects an invoice signed under the wrong identity.
func invoiceSigningIdentity(ir *bolt12.InvoiceRequest, signer Signer,
	arrivalKey fn.Option[KeyRef]) (*btcec.PublicKey, KeyRef, error) {

	if ir.OfferIssuerID.IsSome() {
		issuerID := ir.OfferIssuerID.ValOpt().UnwrapOr(nil)
		if !issuerID.IsEqual(signer.NodePubKey()) {
			return nil, KeyRef{}, errIssuerIDMismatch
		}

		return signer.NodePubKey(), KeyRef{}, nil
	}

	key, err := arrivalKey.UnwrapOrErr(errNoArrivalPathKey)
	if err != nil {
		return nil, KeyRef{}, err
	}

	blindedNodeID, err := signer.PubKey(key)
	if err != nil {
		return nil, KeyRef{}, fmt.Errorf("derive blinded node id: %w",
			err)
	}

	return blindedNodeID, key, nil
}

// buildInvoiceFromRequest constructs a bolt12.Invoice by mirroring the request
// fields and adding invoice-specific fields.
func buildInvoiceFromRequest(ir *bolt12.InvoiceRequest,
	nodePubKey *btcec.PublicKey, paymentHash lntypes.Hash,
	pathResult *PaymentPathResult,
	invoiceAmount uint64, now time.Time) *bolt12.Invoice {

	// The codec mirrors the request, including unknown TLVs in the signed
	// range. The payer's byte-for-byte check requires them, and a
	// field-by-field copy could not reach them.
	inv := bolt12.NewInvoiceFromRequest(ir)

	inv.InvoiceCreatedAt = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType164, bolt12.TUint64]{
			Val: bolt12.TUint64(now.Unix()),
		},
	)

	// TODO: Support a custom invoice expiry from the config. Set
	// invoice_relative_expiry here, and store the invoice with the same
	// expiry.
	amt := bolt12.TUint64(invoiceAmount)
	inv.InvoiceAmount = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType170, bolt12.TUint64]{
			Val: amt,
		},
	)

	inv.InvoicePaymentHash = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[tlv.TlvType168, [32]byte](paymentHash),
	)

	inv.InvoiceNodeID = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[tlv.TlvType176](nodePubKey),
	)

	inv.InvoicePaths = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType160, lnwire.BlindedPaths]{
			Val: lnwire.BlindedPaths{
				Paths: pathResult.Paths,
			},
		},
	)

	// One blinded pay info entry per payment path.
	inv.InvoiceBlindedPay = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType162, bolt12.BlindedPayInfos]{
			Val: bolt12.BlindedPayInfos{
				Infos: pathResult.PayInfos,
			},
		},
	)

	// Advertise OPT_BASIC_MPP so payers can split a payment that exceeds
	// the capacity of one channel.
	inv.InvoiceFeatures = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType174, lnwire.RawFeatureVector]{
			Val: *lnwire.NewRawFeatureVector(lnwire.MPPOptional),
		},
	)

	return inv
}

// computeInvoiceAmount returns the amount the invoice must pay. The request's
// invreq_amount takes precedence. Without it, the amount comes from the offer,
// and a currency offer or an overflowing product returns an error.
func computeInvoiceAmount(ir *bolt12.InvoiceRequest) (uint64, error) {
	// An absent invreq_quantity means one item. Like CLN, reject an
	// explicit zero, even when invreq_amount sets the amount.
	quantity := uint64(ir.InvreqQuantity.ValOpt().UnwrapOr(1))
	if quantity == 0 {
		return 0, bolt12.ErrQuantityZero
	}

	if ir.InvreqAmount.IsSome() {
		return uint64(ir.InvreqAmount.ValOpt().UnwrapOr(0)), nil
	}

	// The offer_amount unit is offer_currency when that field is set, so
	// it is not a msat value.
	//
	// TODO: Support offers priced in a currency. This needs an exchange
	// rate to convert offer_amount to msat.
	if ir.OfferCurrency.IsSome() {
		return 0, errCurrencyConversion
	}

	// BOLT 12 requires invreq_amount for an offer without offer_amount.
	if !ir.OfferAmount.IsSome() {
		return 0, bolt12.ErrMissingAmount
	}

	// The reader's overflow check runs only when invreq_amount is set, so
	// a payer could otherwise pick a quantity that wraps the product.
	return expectedOfferAmount(
		uint64(ir.OfferAmount.ValOpt().UnwrapOr(0)), quantity,
	)
}

// expectedOfferAmount returns offer_amount times the quantity, the expected
// amount of an offer priced in the chain's currency.
func expectedOfferAmount(offerAmount, quantity uint64) (uint64, error) {
	hi, amount := bits.Mul64(offerAmount, quantity)
	if hi != 0 {
		return 0, errAmountOverflow
	}

	return amount, nil
}

// withoutPathsFrom returns the paths of the result whose introduction node is
// not the node, with their pay infos. It returns nil when no path is left.
func withoutPathsFrom(result *PaymentPathResult,
	node *btcec.PublicKey) *PaymentPathResult {

	nodeBytes := node.SerializeCompressed()

	kept := &PaymentPathResult{}
	for i, path := range result.Paths {
		if bytes.Equal(path.IntroductionNode.Bytes(), nodeBytes) {
			continue
		}

		kept.Paths = append(kept.Paths, path)
		kept.PayInfos = append(kept.PayInfos, result.PayInfos[i])
	}

	if len(kept.Paths) == 0 {
		log.Debugf("Every payment path starts at our node, which the " +
			"invoice hides")

		return nil
	}

	return kept
}

// buildSingleHopBlindedPath creates a single-hop blinded payment path for the
// direct-peer case. The introduction node is the receiver itself, and the
// single hop's encrypted data carries the path_id for invoice lookup and the
// invoice envelope for settlement.
func buildSingleHopBlindedPath(nodePubKey *btcec.PublicKey,
	pathID []byte,
	invoiceEnvelope []byte) (lnwire.BlindedPath, error) {

	sessionKey, err := btcec.NewPrivateKey()
	if err != nil {
		return lnwire.BlindedPath{}, fmt.Errorf("generate session "+
			"key: %w", err)
	}

	// The path_id lets the receiver match the incoming HTLC, and the
	// optional envelope lets it reconstruct the invoice.
	routeData := record.NewFinalHopBlindedRouteData(
		nil, pathID, invoiceEnvelope,
	)
	plainText, err := record.EncodeBlindedRouteData(routeData)
	if err != nil {
		return lnwire.BlindedPath{}, fmt.Errorf("encode route data: %w",
			err)
	}

	hops := []*sphinx.HopInfo{
		{
			NodePub:   nodePubKey,
			PlainText: plainText,
		},
	}

	blindedPath, err := sphinx.BuildBlindedPath(sessionKey, hops)
	if err != nil {
		return lnwire.BlindedPath{}, fmt.Errorf("build blinded "+
			"path: %w", err)
	}

	path := blindedPath.Path

	bolt12Hops := make([]lnwire.BlindedHop, len(path.BlindedHops))
	for i, hop := range path.BlindedHops {
		bolt12Hops[i] = lnwire.BlindedHop{
			BlindedNodeID: hop.BlindedNodePub,
			EncryptedData: hop.CipherText,
		}
	}

	introNode, err := lnwire.NewPubkeyIntro(nodePubKey)
	if err != nil {
		return lnwire.BlindedPath{}, err
	}

	return lnwire.BlindedPath{
		IntroductionNode: introNode,
		BlindingPoint:    path.BlindingPoint,
		Hops:             bolt12Hops,
	}, nil
}

// signAndEncode signs inv with key, attaches the signature in place and
// returns the bech32 string of the signed invoice.
func signAndEncode(inv *bolt12.Invoice, signer Signer,
	key KeyRef) (*bolt12.Invoice, string, error) {

	// The root function runs the writer validation, so a malformed invoice
	// fails before a key signs it.
	root, err := bolt12.InvoiceSigningRoot(inv)
	if err != nil {
		return nil, "", err
	}

	sig, err := signer.SignSchnorr(key, bolt12.InvoiceSignatureTag, root[:])
	if err != nil {
		return nil, "", fmt.Errorf("sign: %w", err)
	}

	inv.Signature = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[tlv.TlvType240, [64]byte](sig),
	)

	encoded, err := bolt12.EncodeInvoiceString(inv)
	if err != nil {
		return nil, "", err
	}

	return inv, encoded, nil
}

// truncatePayerNote cuts the payer note to envelope.MaxPayerNoteLen bytes.
func truncatePayerNote(note []byte) []byte {
	if len(note) <= envelope.MaxPayerNoteLen {
		return note
	}

	// The note is a UTF-8 string, so the cut moves back to the start of a
	// rune and never splits one.
	cut := envelope.MaxPayerNoteLen
	for cut > 0 && !utf8.RuneStart(note[cut]) {
		cut--
	}

	log.Debugf("Truncated payer note from %d to %d bytes", len(note), cut)

	return note[:cut]
}
