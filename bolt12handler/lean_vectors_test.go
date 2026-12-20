package bolt12handler

import (
	"encoding/json"
	"testing"

	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/bolt12handler/envelope"
	"github.com/lightningnetwork/lnd/formal/leanvec"
	"github.com/lightningnetwork/lnd/tlv"
)

// leanVectorKinds are the vector kinds of formal/lean/bolt12 that this
// package replays.
var leanVectorKinds = []string{
	"expected_offer_amount",
	"compute_invoice_amount",
	"check_offer_price",
}

// leanErrMatchers maps each Err constructor that a kind can return to its
// Go error.
var leanErrMatchers = map[string][]leanvec.Matcher{
	"expected_offer_amount": {
		{Ctor: "amountOverflow", Sentinel: errAmountOverflow},
	},
	"compute_invoice_amount": {
		{Ctor: "genQuantityZero", Sentinel: bolt12.ErrQuantityZero},
		{Ctor: "genCurrency", Sentinel: errCurrencyConversion},
		{Ctor: "genMissingAmount", Sentinel: bolt12.ErrMissingAmount},
		{Ctor: "amountOverflow", Sentinel: errAmountOverflow},
	},
	"check_offer_price": {
		{Ctor: "priceCurrency", Sentinel: errCurrencyConversion},
		{Ctor: "amountOverflow", Sentinel: errAmountOverflow},
		{Ctor: "priceBelowOffer", Sentinel: errAmountBelowOffer},
	},
}

// leanReqIn is the input of compute_invoice_amount. A nil field is absent.
type leanReqIn struct {
	OfferAmount  *uint64 `json:"offer_amount"`
	Currency     bool    `json:"currency"`
	QtyMax       *uint64 `json:"qty_max"`
	Qty          *uint64 `json:"qty"`
	InvreqAmount *uint64 `json:"invreq_amount"`
}

// leanPriceIn is the input of check_offer_price.
type leanPriceIn struct {
	Currency    bool    `json:"currency"`
	OfferAmount *uint64 `json:"offer_amount"`
	Quantity    uint64  `json:"quantity"`
	Amount      uint64  `json:"amount"`
}

// leanOfferIn is the input of expected_offer_amount.
type leanOfferIn struct {
	OfferAmount uint64 `json:"offer_amount"`
	Quantity    uint64 `json:"quantity"`
}

// leanResult renders the result of a Go function as the model renders it.
func leanResult(t *testing.T, kind string, v any, err error) string {
	if err != nil {
		return leanvec.Classify(err, leanErrMatchers[kind])
	}

	return leanvec.OkOutcome(t, v)
}

// leanRequest returns an invoice request with the price fields of in.
func leanRequest(in *leanReqIn) *bolt12.InvoiceRequest {
	ir := &bolt12.InvoiceRequest{}
	if in.OfferAmount != nil {
		ir.OfferAmount = tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType8](
				bolt12.TUint64(*in.OfferAmount),
			),
		)
	}
	if in.Currency {
		ir.OfferCurrency = tlv.SomeRecordT(
			tlv.NewPrimitiveRecord[tlv.TlvType6](tlv.Blob("USD")),
		)
	}
	if in.QtyMax != nil {
		ir.OfferQuantityMax = tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType20](
				bolt12.TUint64(*in.QtyMax),
			),
		)
	}
	if in.Qty != nil {
		ir.InvreqQuantity = tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType86](bolt12.TUint64(*in.Qty)),
		)
	}
	if in.InvreqAmount != nil {
		ir.InvreqAmount = tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType82](
				bolt12.TUint64(*in.InvreqAmount),
			),
		)
	}

	return ir
}

// TestBolt12HandlerLeanVectors replays the vectors of the Lean BOLT 12 model
// (formal/lean/bolt12) against the amount and price guards of the handler:
// expectedOfferAmount, computeInvoiceAmount and checkOfferPrice.
func TestBolt12HandlerLeanVectors(t *testing.T) {
	t.Parallel()

	observed := make(map[string]string)
	for _, v := range leanvec.Load(t, leanVectorKinds...) {
		var goOutcome string
		switch v.Kind {
		case "expected_offer_amount":
			var in leanOfferIn
			mustUnmarshal(t, v, &in)
			amt, err := expectedOfferAmount(
				in.OfferAmount, in.Quantity,
			)
			goOutcome = leanResult(t, v.Kind, amt, err)

		case "compute_invoice_amount":
			var in leanReqIn
			mustUnmarshal(t, v, &in)
			amt, err := computeInvoiceAmount(leanRequest(&in))
			goOutcome = leanResult(t, v.Kind, amt, err)

		case "check_offer_price":
			var in leanPriceIn
			mustUnmarshal(t, v, &in)
			offer := &bolt12.Offer{}
			if in.Currency {
				offer.OfferCurrency = tlv.SomeRecordT(
					tlv.NewPrimitiveRecord[tlv.TlvType6](
						tlv.Blob("USD"),
					),
				)
			}
			if in.OfferAmount != nil {
				offer.OfferAmount = tlv.SomeRecordT(
					tlv.NewRecordT[tlv.TlvType8](
						bolt12.TUint64(*in.OfferAmount),
					),
				)
			}
			err := checkOfferPrice(offer, &envelope.Data{
				Amount:   in.Amount,
				Quantity: in.Quantity,
			})
			goOutcome = leanResult(t, v.Kind, true, err)

		default:
			t.Fatalf("unknown kind %q", v.Kind)
		}

		if d := leanvec.Diff(goOutcome, v.ModelOutcome()); d != "" {
			observed[v.ID] = d
		}
	}

	leanvec.Check(t, leanVectorKinds, observed)
}

// mustUnmarshal decodes the input of v into dst.
func mustUnmarshal(t *testing.T, v leanvec.Vector, dst any) {
	t.Helper()

	if err := json.Unmarshal(v.In, dst); err != nil {
		t.Fatalf("decode input of %s: %v", v.ID, err)
	}
}
