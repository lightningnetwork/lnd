package itest

import (
	"bytes"
	"context"
	"errors"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/invoicesrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"github.com/lightningnetwork/lnd/lntest"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/onionmessage"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// testBolt12OfferManagement checks that disabling an offer over RPC stops the
// receiver from issuing invoices for it. It also rejects payment for an
// invoice the receiver issued before the disable. After the enable, that
// invoice settles and new invoice requests succeed.
func testBolt12OfferManagement(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))
	bob := ht.NewNode("Bob", bolt12NodeArgs(ht))
	carol := ht.NewNode("Carol", bolt12NodeArgs(ht))

	ht.EnsureConnected(alice, bob)
	ht.EnsureConnected(bob, carol)
	ht.FundCoins(btcutil.SatoshiPerBitcoin, bob)
	ht.FundCoins(btcutil.SatoshiPerBitcoin, carol)

	bobAlice := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{Amt: 500_000},
	)
	defer ht.CloseChannel(bob, bobAlice)

	// A blinded offer path starts at a peer that has a channel other than
	// the one to Alice, so Bob also has a channel with Carol.
	carolBob := ht.OpenChannel(
		carol, bob, lntest.OpenChannelParams{Amt: 500_000},
	)
	defer ht.CloseChannel(carol, carolBob)

	ht.AssertChannelInGraph(alice, bobAlice)
	ht.AssertChannelInGraph(alice, carolBob)

	const amtMsat = 50_000

	fixed := alice.RPC.CreateOffer(&invoicesrpc.CreateOfferRequest{
		Description:  "fixed amount",
		AmountMsat:   amtMsat,
		PublicNodeId: true,
	})
	open := alice.RPC.CreateOffer(&invoicesrpc.CreateOfferRequest{
		Description:  "payer chooses",
		PublicNodeId: true,
	})
	blinded := alice.RPC.CreateOffer(&invoicesrpc.CreateOfferRequest{
		Description: "blinded",
	})
	created := []*invoicesrpc.CreateOfferResponse{
		fixed,
		open,
		blinded,
	}

	// The list has the offers in creation order, and all are enabled.
	list := alice.RPC.ListOffers(&invoicesrpc.ListOffersRequest{})
	require.Len(ht, list.Offers, len(created))
	for i, offer := range list.Offers {
		require.Equal(ht, created[i].Offer, offer.Offer)
		require.Equal(ht, created[i].OfferHash, offer.OfferHash)
		require.False(ht, offer.Disabled)
		require.NotZero(ht, offer.CreationDate)
	}
	require.Equal(
		ht, list.Offers[len(created)-1].Index, list.LastIndexOffset,
	)

	// A caller pages through the list with the last index it got.
	var paged []*invoicesrpc.Offer
	var offset uint64
	for {
		page := alice.RPC.ListOffers(&invoicesrpc.ListOffersRequest{
			IndexOffset:  offset,
			NumMaxOffers: 2,
		})
		if len(page.Offers) == 0 {
			break
		}

		paged = append(paged, page.Offers...)
		offset = page.LastIndexOffset
	}
	require.Len(ht, paged, len(created))
	for i, offer := range paged {
		require.Equal(ht, created[i].OfferHash, offer.OfferHash)
	}

	// The public offer names Alice. The blinded offer names no node, and
	// its paths start at Bob.
	decoded := alice.RPC.DecodeOffer(&invoicesrpc.DecodeOfferRequest{
		Offer: fixed.Offer,
	})
	require.Equal(ht, fixed.OfferHash, decoded.OfferHash)
	require.Equal(ht, "fixed amount", decoded.Description)
	require.NotNil(ht, decoded.AmountMsat)
	require.EqualValues(ht, amtMsat, *decoded.AmountMsat)
	require.Equal(ht, alice.PubKey[:], decoded.OfferIssuerId)
	require.Empty(ht, decoded.OfferPaths)

	decoded = alice.RPC.DecodeOffer(&invoicesrpc.DecodeOfferRequest{
		Offer: blinded.Offer,
	})
	require.Equal(ht, blinded.OfferHash, decoded.OfferHash)
	require.Nil(ht, decoded.AmountMsat)
	require.Empty(ht, decoded.OfferIssuerId)
	require.NotEmpty(ht, decoded.OfferPaths)
	for _, path := range decoded.OfferPaths {
		require.Equal(ht, bob.PubKey[:], path.IntroductionNode)
	}

	alicePubKey, err := btcec.ParsePubKey(alice.PubKey[:])
	require.NoError(ht, err)

	bobPubKey, err := btcec.ParsePubKey(bob.PubKey[:])
	require.NoError(ht, err)

	replyHops := []*sphinx.HopInfo{{
		NodePub: bobPubKey,
		PlainText: onionmessage.EncodeBlindedRouteData(
			ht.T, &record.BlindedRouteData{},
		),
	}}

	bobMessages := subscribeOnionMessages(ht, bob)

	// Bob requests an invoice before the disable. Carol pays it later.
	preIR, preIRBytes, _ := buildInvoiceRequest(ht, fixed.Offer, amtMsat)
	sendInvoiceRequest(ht, alice, bob, preIRBytes, replyHops)
	preInvoice := expectInvoiceReply(ht, bobMessages, preIR, alicePubKey)

	// Alice disables the fixed offer. A second disable also succeeds,
	// and only the fixed offer is disabled.
	alice.RPC.DisableOffer(&invoicesrpc.DisableOfferRequest{
		OfferHash: fixed.OfferHash,
	})
	alice.RPC.DisableOffer(&invoicesrpc.DisableOfferRequest{
		OfferHash: fixed.OfferHash,
	})

	list = alice.RPC.ListOffers(&invoicesrpc.ListOffersRequest{})
	require.Len(ht, list.Offers, len(created))
	for _, offer := range list.Offers {
		disabled := bytes.Equal(offer.OfferHash, fixed.OfferHash)
		require.Equal(ht, disabled, offer.Disabled)
	}

	// An unknown offer hash is not found.
	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	_, err = alice.RPC.Invoice.DisableOffer(
		ctxt, &invoicesrpc.DisableOfferRequest{
			OfferHash: make([]byte, 32),
		},
	)
	require.Equal(ht, codes.NotFound, status.Code(err))

	// Bob requests an invoice for the disabled offer, and then one for
	// the open offer. Alice answers only the second request, so the first
	// reply Bob gets is the invoice for the open offer.
	_, disabledIR, _ := buildInvoiceRequest(ht, fixed.Offer, amtMsat)
	sendInvoiceRequest(ht, alice, bob, disabledIR, replyHops)

	openIR, openIRBytes, _ := buildInvoiceRequest(ht, open.Offer, amtMsat)
	sendInvoiceRequest(ht, alice, bob, openIRBytes, replyHops)

	expectInvoiceReply(ht, bobMessages, openIR, alicePubKey)

	// No invoice for the disabled offer follows.
	select {
	case <-bobMessages:
		ht.Fatal("Alice answered a request for a disabled offer")

	case <-time.After(5 * time.Second):
	}

	// Carol pays the invoice that Alice issued before the disable. Alice
	// rejects it while the offer is disabled.
	pathIndex := bolt12PathFrom(ht, preInvoice, bob)
	path := preInvoice.InvoicePaths.ValOpt().UnwrapOr(
		lnwire.BlindedPaths{},
	).Paths[pathIndex]
	payInfo := preInvoice.InvoiceBlindedPay.ValOpt().UnwrapOr(
		bolt12.BlindedPayInfos{},
	).Infos[pathIndex]

	hops := make([]*lnrpc.BlindedHop, len(path.Hops))
	for i, hop := range path.Hops {
		hops[i] = &lnrpc.BlindedHop{
			BlindedNode:   hop.BlindedNodeID.SerializeCompressed(),
			EncryptedData: hop.EncryptedData,
		}
	}

	blindedPath := &lnrpc.BlindedPaymentPath{
		BlindedPath: &lnrpc.BlindedPath{
			IntroductionNode: path.IntroductionNode.Bytes(),
			BlindingPoint: path.BlindingPoint.
				SerializeCompressed(),
			BlindedHops: hops,
		},
		BaseFeeMsat:         uint64(payInfo.FeeBaseMsat),
		ProportionalFeeRate: payInfo.FeeProportionalMillionths,
		TotalCltvDelta:      uint32(payInfo.CltvExpiryDelta),
		HtlcMinMsat:         payInfo.HtlcMinimumMsat,
		HtlcMaxMsat:         payInfo.HtlcMaximumMsat,
	}

	routes := carol.RPC.QueryRoutes(&lnrpc.QueryRoutesRequest{
		AmtMsat:             int64(amtMsat),
		BlindedPaymentPaths: []*lnrpc.BlindedPaymentPath{blindedPath},
	})
	require.NotEmpty(ht, routes.Routes, "no route to the blinded path")

	paymentHash, err := preInvoice.InvoicePaymentHash.UnwrapOrErrV(
		errors.New("invoice has no payment hash"),
	)
	require.NoError(ht, err)

	attempt := carol.RPC.SendToRouteV2(&routerrpc.SendToRouteRequest{
		PaymentHash: paymentHash[:],
		Route:       routes.Routes[0],
	})
	require.Equal(ht, lnrpc.HTLCAttempt_FAILED, attempt.Status)

	// Alice enables the fixed offer. A second enable also succeeds, and
	// the offer is enabled again.
	alice.RPC.EnableOffer(&invoicesrpc.EnableOfferRequest{
		OfferHash: fixed.OfferHash,
	})
	alice.RPC.EnableOffer(&invoicesrpc.EnableOfferRequest{
		OfferHash: fixed.OfferHash,
	})

	list = alice.RPC.ListOffers(&invoicesrpc.ListOffersRequest{})
	for _, offer := range list.Offers {
		require.False(ht, offer.Disabled)
	}

	// Carol pays the pre-disable invoice again. The offer is enabled, so
	// the same invoice settles now.
	settledHash := payBolt12Invoice(
		ht, carol, preInvoice, pathIndex, amtMsat,
	)
	require.Equal(ht, paymentHash, settledHash)

	inv := alice.RPC.LookupInvoice(paymentHash[:])
	ht.AssertInvoiceSettled(alice, inv.PaymentAddr)
	inv = alice.RPC.LookupInvoice(paymentHash[:])
	require.Equal(ht, lnrpc.Invoice_SETTLED, inv.State)

	// A new invoice request for the fixed offer is answered again.
	enabledIR, enabledIRBytes, _ := buildInvoiceRequest(
		ht, fixed.Offer, amtMsat,
	)
	sendInvoiceRequest(ht, alice, bob, enabledIRBytes, replyHops)
	expectInvoiceReply(ht, bobMessages, enabledIR, alicePubKey)
}
