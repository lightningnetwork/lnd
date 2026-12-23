package invoices

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/lightningnetwork/lnd/amp"
	"github.com/lightningnetwork/lnd/invoices/invfsm"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

// payCase is an invoice and a fresh HTLC that pays it.
type payCase struct {
	inv       *Invoice
	ctx       *invoiceUpdateCtx
	cancelSet bool
}

// drawPayCase draws an invoice of any kind in any state that the store can
// hold, and an HTLC. Most HTLCs fit the invoice, since a random one would never
// get past the first checks.
func drawPayCase(t *rapid.T) payCase {
	likely := func(name string) bool {
		return rapid.IntRange(0, 9).Draw(t, name) > 0
	}
	small := func(name string) uint64 {
		return rapid.Uint64Range(0, 4).Draw(t, name)
	}

	const height = 100
	var (
		preimage = lntypes.Preimage{7}
		addr     = [32]byte{9}
		setID    = [32]byte{5}
		kind     = rapid.SampledFrom([]string{
			"mpp", "amp", "legacy", "path",
		}).Draw(t, "kind")
		isAMP = kind == "amp"
	)

	// The features decide what kind of HTLC the invoice takes.
	features := lnwire.NewRawFeatureVector()
	if isAMP {
		features.Set(lnwire.AMPRequired)
	}
	if rapid.Bool().Draw(t, "addr required") {
		features.Set(lnwire.PaymentAddrRequired)
	}
	if kind == "path" || !likely("not blinded") {
		features.Set(lnwire.Bolt11BlindedPathsRequired)
	}

	inv := &Invoice{
		HodlInvoice: !isAMP && rapid.Bool().Draw(t, "hold"),
		Terms: ContractTerm{
			FinalCltvDelta: int32(small("inv delta")),
			Value:          lnwire.MilliSatoshi(small("value")),
			PaymentAddr:    addr,
			Features: lnwire.NewFeatureVector(
				features, lnwire.Features,
			),
		},
		Htlcs:    make(map[CircuitKey]*InvoiceHTLC),
		AMPState: make(map[SetID]InvoiceStateAMP),
	}
	if !isAMP && !inv.HodlInvoice {
		inv.Terms.PaymentPreimage = &preimage
	}

	states := []ContractState{ContractOpen, ContractCanceled}
	if !isAMP {
		states = append(
			states, ContractOpen, ContractPendingSettle,
			ContractSettled,
		)
	}
	if inv.HodlInvoice {
		states = append(states, ContractAccepted)
	}
	inv.State = rapid.SampledFrom(states).Draw(t, "state")
	if inv.State.PreimageReleased() {
		inv.Terms.PaymentPreimage = &preimage
	}

	// The set shares one total most of the time.
	total := lnwire.MilliSatoshi(small("total"))
	drawTotal := func() lnwire.MilliSatoshi {
		if likely("same total") {
			return total
		}

		return lnwire.MilliSatoshi(small("other total"))
	}

	// The shares of an AMP set derive from one root seed.
	const numShares = 4
	var sharer amp.Sharer = amp.SeedSharerFromRoot(&amp.Share{3})
	children := make([]*amp.Child, 0, numShares)
	for i := range uint32(numShares) {
		left := sharer
		if i < numShares-1 {
			l, r, err := sharer.Split()
			require.NoError(t, err)
			left, sharer = l, r
		}
		children = append(children, left.Child(i))
	}
	ampData := func(i int) *InvoiceHtlcAMPData {
		child := children[i]
		id := setID
		if !likely("same set") {
			id = [32]byte{6}
		}

		return &InvoiceHtlcAMPData{
			Record: *record.NewAMP(child.Share, id, child.Index),
			Hash:   child.Hash,
		}
	}

	num := rapid.IntRange(0, numShares-1).Draw(t, "num htlcs")
	for i := range num {
		htlc := &InvoiceHTLC{
			Amt:          lnwire.MilliSatoshi(small("amt")),
			MppTotalAmt:  drawTotal(),
			AcceptHeight: height - 1,
			Expiry:       height + uint32(small("expiry")),
			AcceptTime:   time.Unix(1, 0),
		}
		if isAMP {
			htlc.AMP = ampData(i)
		}

		// The records follow from the state of the invoice.
		live := HtlcStateAccepted
		switch {
		case inv.State == ContractCanceled:
			live = HtlcStateCanceled

		case inv.State == ContractPendingSettle:
			live = HtlcStatePendingSettle

		case inv.State == ContractSettled:
			live = HtlcStateSettled

		case isAMP && !likely("not settled"):
			live = HtlcStateSettled
			child := children[i].Preimage
			htlc.AMP.Preimage = &child
		}
		htlc.State = live
		if !likely("live") {
			htlc.State = HtlcStateCanceled
		}

		inv.Htlcs[CircuitKey{HtlcID: uint64(i)}] = htlc
	}

	ctx := &invoiceUpdateCtx{
		hash:                 preimage.Hash(),
		circuitKey:           CircuitKey{HtlcID: 100},
		amtPaid:              lnwire.MilliSatoshi(small("pay")),
		expiry:               height + uint32(small("pay expiry")),
		currentHeight:        height,
		finalCltvRejectDelta: int32(small("reject delta")),
		customRecords:        make(record.CustomSet),
	}

	payAddr := addr
	if !likely("right addr") {
		payAddr = [32]byte{1}
	}

	// Now and then the HTLC is of another kind than the invoice.
	payKind := kind
	if !likely("same kind") {
		payKind = rapid.SampledFrom([]string{
			"mpp", "amp", "amp only", "legacy", "path",
		}).Draw(t, "pay kind")
	}
	switch payKind {
	case "mpp":
		ctx.mpp = record.NewMPP(drawTotal(), payAddr)

	case "amp", "amp only":
		data := ampData(numShares - 1)
		ctx.amp = &data.Record
		if !likely("set id") {
			ctx.amp = record.NewAMP(
				[32]byte{1}, [32]byte{}, 0,
			)
		}
		ctx.hash = data.Hash
		if payKind == "amp" {
			ctx.mpp = record.NewMPP(drawTotal(), payAddr)
		}

	case "path":
		pathID := chainhash.Hash(payAddr)
		ctx.pathID = &pathID
		ctx.totalAmtMsat = drawTotal()

	case "legacy":
		if rapid.Bool().Draw(t, "keysend") {
			ctx.customRecords[record.KeySendType] = preimage[:]
		}
	}

	return payCase{
		inv: inv, ctx: ctx, cancelSet: !likely("no cancel"),
	}
}

// TestV2PayRules checks that the rules of the core decide on a fresh HTLC as
// the rules of the current registry do, and that both lead to the same row.
func TestV2PayRules(t *testing.T) {
	t.Parallel()

	seen := make(map[invfsm.Decision]int)
	check := func(t *rapid.T) {
		c := drawPayCase(t)
		setID := (*SetID)(c.ctx.setID())

		oldDesc, oldRes, _, err := evaluateHtlcUpdate(
			c.ctx, c.inv, setID, c.cancelSet,
		)
		require.NoError(t, err)

		decision := invfsm.DecidePay(
			viewRow(c.inv, c.ctx.setID(), 0),
			viewPayment(c.ctx, c.inv, c.cancelSet),
		)
		newDesc, decision, err := describePay(c.ctx, c.inv, decision)
		require.NoError(t, err)
		seen[decision]++

		// Both write the same.
		require.Equal(t, oldDesc, newDesc)

		// Both give the HTLC the same answer. The new registry reads
		// it from the row, unless the HTLC was refused.
		switch res := oldRes.(type) {
		case *HtlcFailResolution:
			require.Equal(t, res.Outcome, failResult(decision.Why))

		case *HtlcSettleResolution:
			released := decision.Act == invfsm.ActRelease ||
				decision.Act == invfsm.ActJoin &&
					c.inv.State.PreimageReleased()
			require.True(t, released)

		case *htlcAcceptResolution:
			held := decision.Act == invfsm.ActAccept ||
				decision.Act == invfsm.ActJoin &&
					!c.inv.State.PreimageReleased()
			require.True(t, held)
		}
	}

	// One check runs 100 cases, which is too few for the rare decisions.
	for range 100 {
		rapid.Check(t, check)
	}

	// The draw has to reach each kind of decision, or the comparison says
	// nothing about it.
	for _, d := range []invfsm.Decision{
		{Act: invfsm.ActJoin},
		{Act: invfsm.ActAccept},
		{Act: invfsm.ActRelease},
		{Act: invfsm.ActCancelSet, Why: invfsm.ReasonExternal},
		{Act: invfsm.ActCancelSet, Why: invfsm.ReasonSetExpiry},
		{Act: invfsm.ActCancelSet, Why: invfsm.ReasonAmpShares},
		{Why: invfsm.ReasonNotOpen}, {Why: invfsm.ReasonAmpError},
		{Why: invfsm.ReasonType}, {Why: invfsm.ReasonAddress},
		{Why: invfsm.ReasonAmount}, {Why: invfsm.ReasonTotalLow},
		{Why: invfsm.ReasonTotalMismatch}, {Why: invfsm.ReasonExpiry},
		{Why: invfsm.ReasonMppInProgress},
		{Why: invfsm.ReasonWasCanceled},
	} {
		require.NotZerof(t, seen[d], "no case for %+v", d)
	}
}
