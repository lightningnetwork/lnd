package bolt12

import (
	"encoding/json"
	"regexp"
	"testing"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/lightningnetwork/lnd/formal/leanvec"
	"github.com/lightningnetwork/lnd/tlv"
)

// leanVectorKinds are the vector kinds of formal/lean/bolt12 that this
// package replays.
var leanVectorKinds = []string{
	"invreq_quantity",
	"invreq_amount_meets_offer",
	"invoice_amount_meets_offer",
	"reader_price",
}

var (
	matchQuantity = []leanvec.Matcher{
		{Ctor: "quantityWithoutMax", Sentinel: ErrQuantityWithoutMax},
		{Ctor: "quantityMissing", Sentinel: ErrQuantityMissing},
		{Ctor: "quantityZero", Sentinel: ErrQuantityZero},
		{Ctor: "quantityExceedsMax", Sentinel: ErrQuantityExceedsMax},
	}

	matchInvreqAmount = []leanvec.Matcher{
		{
			Ctor:     "invreqAmountOverflow",
			Sentinel: ErrAmountBelowExpected,
			Pattern: regexp.MustCompile(`: offer_amount \d+ \* ` +
				`quantity \d+ overflows uint64$`),
		},
		{
			Ctor:     "invreqAmountBelow",
			Sentinel: ErrAmountBelowExpected,
			Pattern: regexp.MustCompile(`: invreq_amount \d+ ` +
				`below expected \d+$`),
		},
	}

	matchInvoiceAmount = []leanvec.Matcher{
		{
			Ctor:     "invoiceAmountOverflow",
			Sentinel: ErrAmountBelowExpected,
			Pattern: regexp.MustCompile(`: offer_amount \d+ \* ` +
				`quantity \d+ overflows uint64$`),
		},
		{
			Ctor:     "invoiceAmountBelow",
			Sentinel: ErrAmountBelowExpected,
			Pattern: regexp.MustCompile(`: invoice_amount \d+ ` +
				`below expected \d+$`),
		},
	}
)

// leanErrMatchers maps each Err constructor that a kind can return to its
// Go error.
var leanErrMatchers = map[string][]leanvec.Matcher{
	"invreq_quantity":            matchQuantity,
	"invreq_amount_meets_offer":  matchInvreqAmount,
	"invoice_amount_meets_offer": matchInvoiceAmount,
	"reader_price": append(append(append([]leanvec.Matcher{},
		matchQuantity...), matchInvreqAmount...), leanvec.Matcher{
		Ctor: "readerMissingAmount", Sentinel: ErrMissingAmount,
	}),
}

// leanReqIn is the input of the request kinds. A nil field is absent.
type leanReqIn struct {
	OfferAmount  *uint64 `json:"offer_amount"`
	Currency     bool    `json:"currency"`
	QtyMax       *uint64 `json:"qty_max"`
	Qty          *uint64 `json:"qty"`
	InvreqAmount *uint64 `json:"invreq_amount"`
}

// leanInvIn is the input of invoice_amount_meets_offer.
type leanInvIn struct {
	OfferAmount   *uint64 `json:"offer_amount"`
	Currency      bool    `json:"currency"`
	Qty           *uint64 `json:"qty"`
	InvoiceAmount *uint64 `json:"invoice_amount"`
}

// leanOutcome renders the result of a Go guard as the model renders it.
func leanOutcome(err error, kind string) string {
	if err != nil {
		return leanvec.Classify(err, leanErrMatchers[kind])
	}

	return "ok:true"
}

// leanRequest returns an invoice request that carries the price fields of
// in. The other fields make it a valid response to an offer.
func leanRequest(t *testing.T, in *leanReqIn) *InvoiceRequest {
	t.Helper()

	_, payerPub := bobKey()
	_, issuerPub := aliceKey()

	ir := &InvoiceRequest{
		InvreqMetadata: tlv.SomeRecordT(
			tlv.NewPrimitiveRecord[tlv.TlvType0](tlv.Blob{1, 2, 3}),
		),
		InvreqPayerID: tlv.SomeRecordT(
			tlv.NewPrimitiveRecord[tlv.TlvType88](payerPub),
		),
		OfferIssuerID: tlv.SomeRecordT(
			tlv.NewPrimitiveRecord[tlv.TlvType22](issuerPub),
		),
	}
	if in.OfferAmount != nil {
		ir.OfferAmount = tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType8](TUint64(*in.OfferAmount)),
		)
	}
	if in.Currency {
		ir.OfferCurrency = tlv.SomeRecordT(
			tlv.NewPrimitiveRecord[tlv.TlvType6](tlv.Blob("USD")),
		)
	}
	if in.QtyMax != nil {
		ir.OfferQuantityMax = tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType20](TUint64(*in.QtyMax)),
		)
	}
	if in.Qty != nil {
		ir.InvreqQuantity = tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType86](TUint64(*in.Qty)),
		)
	}
	if in.InvreqAmount != nil {
		ir.InvreqAmount = tlv.SomeRecordT(
			tlv.NewRecordT[tlv.TlvType82](
				TUint64(*in.InvreqAmount),
			),
		)
	}

	return ir
}

// leanSign signs ir with the payer key. It bypasses the writer checks of
// SignInvoiceRequest, because the reader must also see requests that a
// correct writer refuses.
func leanSign(t *testing.T, ir *InvoiceRequest, key *btcec.PrivateKey) {
	t.Helper()

	root, err := merkleRoot(signableTLVs(ir.AllRecords()))
	if err != nil {
		t.Fatalf("merkle root: %v", err)
	}
	sig, err := signMessage(
		tagMsgInvoiceRequest, tagFieldSignature, root, key,
	)
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	ir.Signature = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[tlv.TlvType240](sig),
	)
}

// TestBolt12LeanVectors replays the vectors of the Lean BOLT 12 model
// (formal/lean/bolt12) against the quantity and amount guards of the codec
// and against the price guards of ValidateInvoiceRequestRead.
func TestBolt12LeanVectors(t *testing.T) {
	t.Parallel()

	payerKey, _ := bobKey()
	observed := make(map[string]string)
	for _, v := range leanvec.Load(t, leanVectorKinds...) {
		var goOutcome string
		switch v.Kind {
		case "invreq_quantity":
			var in leanReqIn
			mustUnmarshal(t, v, &in)
			ir := leanRequest(t, &in)
			goOutcome = leanOutcome(checkInvreqQuantity(ir), v.Kind)

		case "invreq_amount_meets_offer":
			var in leanReqIn
			mustUnmarshal(t, v, &in)
			ir := leanRequest(t, &in)
			goOutcome = leanOutcome(
				checkInvreqAmountMeetsOffer(ir), v.Kind,
			)

		case "invoice_amount_meets_offer":
			var in leanInvIn
			mustUnmarshal(t, v, &in)
			inv := &Invoice{}
			if in.OfferAmount != nil {
				inv.OfferAmount = tlv.SomeRecordT(
					tlv.NewRecordT[tlv.TlvType8](
						TUint64(*in.OfferAmount),
					),
				)
			}
			if in.Currency {
				inv.OfferCurrency = tlv.SomeRecordT(
					tlv.NewPrimitiveRecord[tlv.TlvType6](
						tlv.Blob("USD"),
					),
				)
			}
			if in.Qty != nil {
				inv.InvreqQuantity = tlv.SomeRecordT(
					tlv.NewRecordT[tlv.TlvType86](
						TUint64(*in.Qty),
					),
				)
			}
			if in.InvoiceAmount != nil {
				inv.InvoiceAmount = tlv.SomeRecordT(
					tlv.NewRecordT[tlv.TlvType170](
						TUint64(*in.InvoiceAmount),
					),
				)
			}
			goOutcome = leanOutcome(
				checkInvoiceAmountMeetsOffer(inv), v.Kind,
			)

		case "reader_price":
			var in leanReqIn
			mustUnmarshal(t, v, &in)
			ir := leanRequest(t, &in)
			leanSign(t, ir, payerKey)
			goOutcome = leanOutcome(
				ValidateInvoiceRequestRead(
					ir, bitcoinMainnetGenesisHash,
					Bolt12Features,
				), v.Kind,
			)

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
