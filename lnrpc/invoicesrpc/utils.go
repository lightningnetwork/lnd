package invoicesrpc

import (
	"cmp"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/zpay32"
	"google.golang.org/protobuf/proto"
)

// ParseAuxDataOrKeepRaw gives the aux data parser a chance to format the custom
// data in the invoice HTLCs. The formatting is informational only, so a parse
// failure (for example caused by a malformed custom record that a payer
// attached to an HTLC) is logged and the invoice is left with its raw custom
// data instead of failing the calling RPC.
//
// The parser's contract doesn't guarantee what state it leaves the message in
// when it returns an error. Parse a private clone so a partial mutation cannot
// change custom-record maps shared with the registry or another subscriber.
func ParseAuxDataOrKeepRaw(parse func(proto.Message) error,
	invoice *lnrpc.Invoice) *lnrpc.Invoice {

	formatted := proto.CloneOf(invoice)

	err := parse(formatted)
	if err == nil {
		return formatted
	}

	log.Warnf("Unable to parse custom data of invoice (add_index=%d, "+
		"payment_hash=%x), returning raw custom data: %v",
		invoice.AddIndex, invoice.RHash, err)

	return invoice
}

// decodePayReq decodes the invoice payment request if present. This is needed,
// because not all information is stored in dedicated invoice fields. If there
// is no payment request present, a dummy request will be returned. This can
// happen with just-in-time inserted keysend invoices. A BOLT 12 invoice also
// gets the dummy request, because zpay32 cannot decode its lni1 string.
//
// A payment request that no longer decodes also gets the dummy request, built
// from the stored payment hash. An invoice created by an earlier version can
// carry a description that the current decoder rejects. The invoice must stay
// readable so that it can be listed and looked up.
func decodePayReq(invoice *invoices.Invoice,
	activeNetParams *chaincfg.Params) (*zpay32.Invoice, error) {

	paymentRequest := string(invoice.PaymentRequest)
	if paymentRequest == "" || invoice.IsBolt12 {
		return dummyPayReq(invoice), nil
	}

	var err error
	decoded, err := zpay32.DecodeStoredInvoice(
		paymentRequest, activeNetParams,
	)
	if err != nil {
		log.Debugf("Stored payment request for invoice with add "+
			"index %d does not decode, returning stored "+
			"fields only: %v", invoice.AddIndex, err)

		return dummyPayReq(invoice), nil
	}

	return decoded, nil
}

// dummyPayReq returns a payment request that carries only the payment hash
// derivable from the invoice, for invoices that have no decodable request.
// The hash is available only when the preimage is known, as an invoice
// without one does not carry its payment hash on its own fields.
func dummyPayReq(invoice *invoices.Invoice) *zpay32.Invoice {
	preimage := invoice.Terms.PaymentPreimage
	if preimage == nil {
		return &zpay32.Invoice{}
	}
	hash := [32]byte(preimage.Hash())

	return &zpay32.Invoice{
		PaymentHash: &hash,
	}
}

// CreateRPCInvoice creates an *lnrpc.Invoice from the *invoices.Invoice.
func CreateRPCInvoice(invoice *invoices.Invoice,
	activeNetParams *chaincfg.Params) (*lnrpc.Invoice, error) {

	decoded, err := decodePayReq(invoice, activeNetParams)
	if err != nil {
		return nil, err
	}

	var rHash []byte
	if decoded.PaymentHash != nil {
		rHash = decoded.PaymentHash[:]
	}

	var descHash []byte
	if decoded.DescriptionHash != nil {
		descHash = decoded.DescriptionHash[:]
	}

	fallbackAddr := ""
	if decoded.FallbackAddr != nil {
		fallbackAddr = decoded.FallbackAddr.String()
	}

	settleDate := int64(0)
	if !invoice.SettleDate.IsZero() {
		settleDate = invoice.SettleDate.Unix()
	}

	// Convert between the `lnrpc` and `routing` types.
	routeHints := CreateRPCRouteHints(decoded.RouteHints)

	preimage := invoice.Terms.PaymentPreimage
	satAmt := invoice.Terms.Value.ToSatoshis()
	satAmtPaid := invoice.AmtPaid.ToSatoshis()

	isSettled := invoice.State == invoices.ContractSettled
	isAMP := invoice.IsAMP()

	// State records the release decision, unlike a known preimage, which
	// ordinary invoices can have before payment. Preserve legacy settled
	// headers even when their original HTLC records are unavailable.
	preimageReleased := !isAMP && invoice.State.PreimageReleased()

	var state lnrpc.Invoice_InvoiceState
	switch invoice.State {
	case invoices.ContractOpen:
		state = lnrpc.Invoice_OPEN

	case invoices.ContractSettled:
		state = lnrpc.Invoice_SETTLED

	case invoices.ContractCanceled:
		state = lnrpc.Invoice_CANCELED

	case invoices.ContractAccepted:
		state = lnrpc.Invoice_ACCEPTED

	case invoices.ContractPendingSettle:
		state = lnrpc.Invoice_PENDING_SETTLE

	default:
		return nil, fmt.Errorf("unknown invoice state %v",
			invoice.State)
	}

	rpcHtlcs := make([]*lnrpc.InvoiceHTLC, 0, len(invoice.Htlcs))
	for key, htlc := range invoice.Htlcs {
		var state lnrpc.InvoiceHTLCState
		switch htlc.State {
		case invoices.HtlcStateAccepted:
			state = lnrpc.InvoiceHTLCState_ACCEPTED
		case invoices.HtlcStateSettled:
			state = lnrpc.InvoiceHTLCState_SETTLED
		case invoices.HtlcStateCanceled:
			state = lnrpc.InvoiceHTLCState_CANCELED
		case invoices.HtlcStateFailed:
			state = lnrpc.InvoiceHTLCState_FAILED
		case invoices.HtlcStatePendingSettle:
			state = lnrpc.InvoiceHTLCState_PENDING_SETTLE
		default:
			return nil, fmt.Errorf("unknown state %v", htlc.State)
		}

		// A canceled parent can still carry release history after every
		// released child failed. Keep this separate from the predicate
		// used for active claims and paid-value accounting.
		if !isAMP && (htlc.State.PreimageReleased() ||
			htlc.State == invoices.HtlcStateFailed) {

			preimageReleased = true
		}

		rpcHtlc := lnrpc.InvoiceHTLC{
			ChanId:          key.ChanID.ToUint64(),
			HtlcIndex:       key.HtlcID,
			AcceptHeight:    int32(htlc.AcceptHeight),
			AcceptTime:      htlc.AcceptTime.Unix(),
			ExpiryHeight:    int32(htlc.Expiry),
			AmtMsat:         uint64(htlc.Amt),
			State:           state,
			CustomRecords:   htlc.CustomRecords,
			MppTotalAmtMsat: uint64(htlc.MppTotalAmt),
		}

		// The custom channel data is currently just the raw bytes of
		// the encoded custom records.
		customData, err := lnwire.CustomRecords(
			htlc.CustomRecords,
		).Serialize()
		if err != nil {
			return nil, err
		}
		rpcHtlc.CustomChannelData = customData

		// Populate any fields relevant to AMP payments.
		if htlc.AMP != nil {
			rootShare := htlc.AMP.Record.RootShare()
			setID := htlc.AMP.Record.SetID()

			var preimage []byte
			if htlc.AMP.Preimage != nil {
				preimage = htlc.AMP.Preimage[:]
			}

			rpcHtlc.Amp = &lnrpc.AMP{
				RootShare:  rootShare[:],
				SetId:      setID[:],
				ChildIndex: htlc.AMP.Record.ChildIndex(),
				Hash:       htlc.AMP.Hash[:],
				Preimage:   preimage,
			}
		}

		// Preimage release records a timestamp internally, but a
		// pending HTLC has no final resolution time to expose to RPC
		// callers.
		if htlc.State == invoices.HtlcStateSettled ||
			htlc.State == invoices.HtlcStateCanceled ||
			htlc.State == invoices.HtlcStateFailed {

			rpcHtlc.ResolveTime = htlc.ResolveTime.Unix()
		}

		rpcHtlcs = append(rpcHtlcs, &rpcHtlc)
	}

	// Perform an inplace sort of the HTLCs to ensure they are ordered.
	slices.SortFunc(rpcHtlcs, func(i, j *lnrpc.InvoiceHTLC) int {
		return cmp.Compare(i.HtlcIndex, j.HtlcIndex)
	})

	rpcInvoice := &lnrpc.Invoice{
		Memo:            string(invoice.Memo),
		RHash:           rHash,
		Value:           int64(satAmt),
		ValueMsat:       int64(invoice.Terms.Value),
		CreationDate:    invoice.CreationDate.Unix(),
		SettleDate:      settleDate,
		Settled:         isSettled,
		PaymentRequest:  string(invoice.PaymentRequest),
		DescriptionHash: descHash,
		Expiry:          int64(invoice.Terms.Expiry.Seconds()),
		CltvExpiry:      uint64(invoice.Terms.FinalCltvDelta),
		FallbackAddr:    fallbackAddr,
		RouteHints:      routeHints,
		AddIndex:        invoice.AddIndex,
		Private:         len(routeHints) > 0,
		SettleIndex:     invoice.SettleIndex,
		AmtPaidSat:      int64(satAmtPaid),
		AmtPaidMsat:     int64(invoice.AmtPaid),
		AmtPaid:         int64(invoice.AmtPaid),
		// This will be set to SETTLED if at least one of the AMP Sets
		// is settled (see below).
		State:       state,
		Htlcs:       rpcHtlcs,
		Features:    CreateRPCFeatures(invoice.Terms.Features),
		IsKeysend:   invoice.IsKeysend(),
		PaymentAddr: invoice.Terms.PaymentAddr[:],
		IsAmp:       isAMP,
		IsBlinded:   invoice.IsBlinded(),
	}

	if invoice.IsBolt12 {
		rpcInvoice.Bolt12Detail = marshalBolt12Detail(invoice)
	}

	rpcInvoice.PreimageReleased = preimageReleased

	rpcInvoice.AmpInvoiceState = make(map[string]*lnrpc.AMPInvoiceState)
	for setID, ampState := range invoice.AMPState {
		setIDStr := hex.EncodeToString(setID[:])

		var state lnrpc.InvoiceHTLCState
		switch ampState.State {
		case invoices.HtlcStateAccepted:
			state = lnrpc.InvoiceHTLCState_ACCEPTED
		case invoices.HtlcStateSettled:
			state = lnrpc.InvoiceHTLCState_SETTLED
		case invoices.HtlcStateCanceled:
			state = lnrpc.InvoiceHTLCState_CANCELED
		default:
			return nil, fmt.Errorf("unknown state %v", ampState.State)
		}

		rpcInvoice.AmpInvoiceState[setIDStr] = &lnrpc.AMPInvoiceState{
			State:       state,
			SettleIndex: ampState.SettleIndex,
			SettleTime:  ampState.SettleDate.Unix(),
			AmtPaidMsat: int64(ampState.AmtPaid),
		}

		// If at least one of the present HTLC sets show up as being
		// settled, then we'll mark the invoice itself as being
		// settled.
		if ampState.State == invoices.HtlcStateSettled {
			rpcInvoice.Settled = true // nolint:staticcheck
			rpcInvoice.State = lnrpc.Invoice_SETTLED
		}
	}

	if preimage != nil {
		rpcInvoice.RPreimage = preimage[:]
	}

	return rpcInvoice, nil
}

// CreateRPCInvoiceWithStatus converts an invoice for RPC clients. When
// usePendingSettle is false, it reports pending settlement as accepted and
// failed HTLCs as canceled for clients that only know the legacy enums.
func CreateRPCInvoiceWithStatus(invoice *invoices.Invoice,
	activeNetParams *chaincfg.Params,
	usePendingSettle bool) (*lnrpc.Invoice, error) {

	rpcInvoice, err := CreateRPCInvoice(invoice, activeNetParams)
	if err != nil {
		return nil, err
	}
	if usePendingSettle {
		return rpcInvoice, nil
	}

	// Adjust the response enums after conversion so accounting, finality
	// and release history still depend on the stored states.
	if rpcInvoice.State == lnrpc.Invoice_PENDING_SETTLE {
		rpcInvoice.State = lnrpc.Invoice_ACCEPTED
	}
	for _, htlc := range rpcInvoice.Htlcs {
		switch htlc.State {
		case lnrpc.InvoiceHTLCState_PENDING_SETTLE:
			htlc.State = lnrpc.InvoiceHTLCState_ACCEPTED
		case lnrpc.InvoiceHTLCState_FAILED:
			htlc.State = lnrpc.InvoiceHTLCState_CANCELED
		}
	}

	return rpcInvoice, nil
}

// marshalBolt12Detail maps the offer hash, payer id and quantity of a BOLT 12
// invoice to its RPC detail.
func marshalBolt12Detail(invoice *invoices.Invoice) *lnrpc.OfferInvoiceDetail {
	// A proto string must be valid UTF-8, and the codec does not check
	// the payer note.
	payerNote := strings.ToValidUTF8(
		string(invoice.InvreqPayerNote), "\uFFFD",
	)

	return &lnrpc.OfferInvoiceDetail{
		OfferHash:     invoice.OfferHash,
		InvreqPayerId: invoice.InvreqPayerID,
		Quantity:      invoice.InvreqQuantity,
		PayerNote:     payerNote,
	}
}

// CreateRPCFeatures maps a feature vector into a list of lnrpc.Features.
func CreateRPCFeatures(fv *lnwire.FeatureVector) map[uint32]*lnrpc.Feature {
	if fv == nil {
		return nil
	}

	features := fv.Features()
	rpcFeatures := make(map[uint32]*lnrpc.Feature, len(features))
	for bit := range features {
		rpcFeatures[uint32(bit)] = &lnrpc.Feature{
			Name:       fv.Name(bit),
			IsRequired: bit.IsRequired(),
			IsKnown:    fv.IsKnown(bit),
		}
	}

	return rpcFeatures
}

// CreateRPCRouteHints takes in the decoded form of an invoice's route hints
// and converts them into the lnrpc type.
func CreateRPCRouteHints(routeHints [][]zpay32.HopHint) []*lnrpc.RouteHint {
	var res []*lnrpc.RouteHint

	for _, route := range routeHints {
		hopHints := make([]*lnrpc.HopHint, 0, len(route))
		for _, hop := range route {
			pubKey := hex.EncodeToString(
				hop.NodeID.SerializeCompressed(),
			)

			hint := &lnrpc.HopHint{
				NodeId:                    pubKey,
				ChanId:                    hop.ChannelID,
				FeeBaseMsat:               hop.FeeBaseMSat,
				FeeProportionalMillionths: hop.FeeProportionalMillionths,
				CltvExpiryDelta:           uint32(hop.CLTVExpiryDelta),
			}

			hopHints = append(hopHints, hint)
		}

		routeHint := &lnrpc.RouteHint{HopHints: hopHints}
		res = append(res, routeHint)
	}

	return res
}

// CreateRPCBlindedPayments takes a set of zpay32.BlindedPaymentPath and
// converts them into a set of lnrpc.BlindedPaymentPaths.
func CreateRPCBlindedPayments(blindedPaths []*zpay32.BlindedPaymentPath) (
	[]*lnrpc.BlindedPaymentPath, error) {

	var res []*lnrpc.BlindedPaymentPath
	for _, path := range blindedPaths {
		features := path.Features.Features()
		var featuresSlice []lnrpc.FeatureBit
		for feature := range features {
			featuresSlice = append(
				featuresSlice, lnrpc.FeatureBit(feature),
			)
		}

		if len(path.Hops) == 0 {
			return nil, fmt.Errorf("each blinded path must " +
				"contain at least one hop")
		}

		var hops []*lnrpc.BlindedHop
		for _, hop := range path.Hops {
			blindedNodeID := hop.BlindedNodePub.
				SerializeCompressed()
			hops = append(hops, &lnrpc.BlindedHop{
				BlindedNode:   blindedNodeID,
				EncryptedData: hop.CipherText,
			})
		}

		introNode := path.Hops[0].BlindedNodePub
		firstBlindingPoint := path.FirstEphemeralBlindingPoint

		blindedPath := &lnrpc.BlindedPath{
			IntroductionNode: introNode.SerializeCompressed(),
			BlindingPoint: firstBlindingPoint.
				SerializeCompressed(),
			BlindedHops: hops,
		}

		res = append(res, &lnrpc.BlindedPaymentPath{
			BlindedPath:         blindedPath,
			BaseFeeMsat:         uint64(path.FeeBaseMsat),
			ProportionalFeeRate: path.FeeRate,
			TotalCltvDelta:      uint32(path.CltvExpiryDelta),
			HtlcMinMsat:         path.HTLCMinMsat,
			HtlcMaxMsat:         path.HTLCMaxMsat,
			Features:            featuresSlice,
		})
	}

	return res, nil
}

// CreateZpay32HopHints takes in the lnrpc form of route hints and converts them
// into an invoice decoded form.
func CreateZpay32HopHints(routeHints []*lnrpc.RouteHint) ([][]zpay32.HopHint, error) {
	var res [][]zpay32.HopHint
	for _, route := range routeHints {
		hopHints := make([]zpay32.HopHint, 0, len(route.HopHints))
		for _, hop := range route.HopHints {
			pubKeyBytes, err := hex.DecodeString(hop.NodeId)
			if err != nil {
				return nil, err
			}
			p, err := btcec.ParsePubKey(pubKeyBytes)
			if err != nil {
				return nil, err
			}
			hopHints = append(hopHints, zpay32.HopHint{
				NodeID:                    p,
				ChannelID:                 hop.ChanId,
				FeeBaseMSat:               hop.FeeBaseMsat,
				FeeProportionalMillionths: hop.FeeProportionalMillionths,
				CLTVExpiryDelta:           uint16(hop.CltvExpiryDelta),
			})
		}
		res = append(res, hopHints)
	}
	return res, nil
}
