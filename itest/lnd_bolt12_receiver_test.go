package itest

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/bolt12"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lnrpc/invoicesrpc"
	"github.com/lightningnetwork/lnd/lnrpc/routerrpc"
	"github.com/lightningnetwork/lnd/lntest"
	"github.com/lightningnetwork/lnd/lntest/node"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/onionmessage"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/require"
)

// testBolt12ReceiveMultiHop checks that a receiver serves a payer that is not
// its peer. The receiver routes its invoice reply through a relay, and its
// invoice offers a payment path that starts at the relay. A reply path that
// starts at the receiver also works, because the receiver peels its own hop.
func testBolt12ReceiveMultiHop(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))
	bob := ht.NewNode("Bob", bolt12NodeArgs(ht))
	carol := ht.NewNode("Carol", bolt12NodeArgs(ht))

	// Bob opens the channel to Alice, so he can forward to her, and Carol
	// opens the channel to Bob, so she can pay through him.
	ht.EnsureConnected(alice, bob)
	ht.EnsureConnected(bob, carol)
	ht.FundCoins(btcutil.SatoshiPerBitcoin, bob)
	ht.FundCoins(btcutil.SatoshiPerBitcoin, carol)

	bobAlice := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{Amt: 500_000},
	)
	defer ht.CloseChannel(bob, bobAlice)

	carolBob := ht.OpenChannel(
		carol, bob, lntest.OpenChannelParams{Amt: 500_000},
	)
	defer ht.CloseChannel(carol, carolBob)

	// The route searches see only the channels in the node's own graph.
	ht.AssertChannelInGraph(alice, bobAlice)
	ht.AssertChannelInGraph(alice, carolBob)
	ht.AssertChannelInGraph(carol, bobAlice)
	ht.AssertChannelInGraph(carol, carolBob)

	const amtMsat = 50_000

	offerResp := alice.RPC.CreateOffer(&invoicesrpc.CreateOfferRequest{
		Description:  "multi-hop test",
		AmountMsat:   amtMsat,
		PublicNodeId: true,
	})

	carolMessages := subscribeOnionMessages(ht, carol)
	ir, signedIRBytes, payerKey := buildInvoiceRequest(
		ht, offerResp.Offer, amtMsat,
	)

	// The request goes to Alice through Bob. The reply path starts at
	// Carol, who is not a peer of Alice.
	toAlice := buildMessagePath(ht, bob, alice)
	sendInvoiceRequestOnPath(
		ht, carol, bob, toAlice, signedIRBytes,
		[]*sphinx.HopInfo{finalMessageHop(ht, carol)},
	)

	alicePubKey, err := btcec.ParsePubKey(alice.PubKey[:])
	require.NoError(ht, err)

	invoice := expectInvoiceReply(ht, carolMessages, ir, alicePubKey)
	require.NotNil(ht, invoice)

	// Alice never connected to Carol: the reply went through Bob.
	ht.AssertNotConnected(alice, carol)

	// One payment path starts at Bob, so it does not name Alice. Its one
	// real hop is padded with a dummy hop to the default of two hops, so
	// it has the hops Bob, Alice and the dummy hop. Carol pays over it.
	viaBob := bolt12PathFrom(ht, invoice, bob)
	paths := invoice.InvoicePaths.ValOpt().UnwrapOr(
		lnwire.BlindedPaths{},
	).Paths
	require.Len(ht, paths[viaBob].Hops, 3)

	hash := payBolt12Invoice(ht, carol, invoice, viaBob, amtMsat)

	inv := alice.RPC.LookupInvoice(hash[:])
	ht.AssertInvoiceSettled(alice, inv.PaymentAddr)
	inv = alice.RPC.LookupInvoice(hash[:])

	// Alice also keeps the fee of the dummy hop, as for BOLT 11 paths.
	// Bob takes his part of the path fee, so the exact amount depends on
	// his policy. The path fee of the pay info bounds it from above.
	payInfo := invoice.InvoiceBlindedPay.ValOpt().UnwrapOr(
		bolt12.BlindedPayInfos{},
	).Infos[viaBob]
	// Round the proportional part of the fee up to whole msat.
	pathFee := uint64(payInfo.FeeBaseMsat) +
		(amtMsat*uint64(payInfo.FeeProportionalMillionths)+
			999_999)/1_000_000
	require.Greater(ht, inv.AmtPaidMsat, int64(amtMsat))
	require.LessOrEqual(ht, inv.AmtPaidMsat, int64(amtMsat+pathFee))

	require.NotNil(ht, inv.Bolt12Detail)
	require.Equal(ht, offerResp.OfferHash, inv.Bolt12Detail.OfferHash)
	require.Equal(
		ht, payerKey.PubKey().SerializeCompressed(),
		inv.Bolt12Detail.InvreqPayerId,
	)

	// A second payer uses a reply path that starts at Alice. Alice peels
	// her own hop from the reply path and sends the reply straight to Bob,
	// who forwards it to Carol.
	ir, signedIRBytes, _ = buildInvoiceRequest(
		ht, offerResp.Offer, amtMsat,
	)
	sendInvoiceRequestOnPath(
		ht, carol, bob, buildMessagePath(ht, bob, alice),
		signedIRBytes, []*sphinx.HopInfo{
			relayMessageHop(ht, alice, bob),
			relayMessageHop(ht, bob, carol),
			finalMessageHop(ht, carol),
		},
	)

	invoice = expectInvoiceReply(ht, carolMessages, ir, alicePubKey)
	require.NotNil(ht, invoice)
	ht.AssertNotConnected(alice, carol)
}

// testBolt12ReceiveBlindedOffer checks that a receiver hides behind a blinded
// offer. Alice's offer names no node. It reaches her over a blinded path that
// starts at her peer Bob. Carol sends the invoice request into that path, and
// Alice signs the invoice with the blinded node ID of the path, which Carol
// checks. Carol then pays over a payment path that starts at Bob.
func testBolt12ReceiveBlindedOffer(ht *lntest.HarnessTest) {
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

	carolBob := ht.OpenChannel(
		carol, bob, lntest.OpenChannelParams{Amt: 500_000},
	)
	defer ht.CloseChannel(carol, carolBob)

	ht.AssertChannelInGraph(alice, bobAlice)
	ht.AssertChannelInGraph(alice, carolBob)
	ht.AssertChannelInGraph(carol, bobAlice)
	ht.AssertChannelInGraph(carol, carolBob)

	const amtMsat = 50_000

	// An offer reaches its node over blinded paths by default.
	offerResp := alice.RPC.CreateOffer(&invoicesrpc.CreateOfferRequest{
		Description: "blinded offer test",
		AmountMsat:  amtMsat,
	})

	// The offer names no node, and no path starts at Alice. With the
	// default of two hops after the introduction node, the path from Bob
	// has a dummy hop between Bob and Alice.
	offer, err := bolt12.DecodeOfferString(
		offerResp.Offer, time.Now(), *harnessNetParams.GenesisHash,
	)
	require.NoError(ht, err)
	require.True(ht, offer.OfferIssuerID.IsNone())

	offerPaths := offer.OfferPaths.ValOpt().UnwrapOr(
		lnwire.BlindedPaths{},
	).Paths
	require.NotEmpty(ht, offerPaths, "offer paths")

	var offerPath *lnwire.BlindedPath
	for i, path := range offerPaths {
		intro := path.IntroductionNode.Bytes()
		require.NotEqual(ht, alice.PubKey[:], intro)
		require.Len(ht, path.Hops, 3)

		if bytes.Equal(intro, bob.PubKey[:]) {
			offerPath = &offerPaths[i]
		}
	}
	require.NotNil(ht, offerPath, "no offer path from Bob")

	carolMessages := subscribeOnionMessages(ht, carol)
	ir, signedIRBytes, payerKey := buildInvoiceRequest(
		ht, offerResp.Offer, amtMsat,
	)

	sendInvoiceRequestOnPath(
		ht, carol, bob, sphinxPathFromOffer(ht, *offerPath),
		signedIRBytes, []*sphinx.HopInfo{finalMessageHop(ht, carol)},
	)

	// Alice signs with the blinded node ID of the last hop of the path,
	// not with her node key.
	blindedID := offerPath.Hops[len(offerPath.Hops)-1].BlindedNodeID
	invoice := expectInvoiceReply(ht, carolMessages, ir, blindedID)
	require.NotNil(ht, invoice)

	nodeID := invoice.InvoiceNodeID.ValOpt().UnwrapOr(nil)
	require.NotNil(ht, nodeID)
	require.NotEqual(ht, alice.PubKey[:], nodeID.SerializeCompressed())

	// A blinded offer's invoice has no path that starts at Alice.
	viaBob := bolt12PathFrom(ht, invoice, bob)
	paths := invoice.InvoicePaths.ValOpt().UnwrapOr(
		lnwire.BlindedPaths{},
	).Paths
	for _, path := range paths {
		require.NotEqual(
			ht, alice.PubKey[:], path.IntroductionNode.Bytes(),
		)
	}

	hash := payBolt12Invoice(ht, carol, invoice, viaBob, amtMsat)

	inv := alice.RPC.LookupInvoice(hash[:])
	ht.AssertInvoiceSettled(alice, inv.PaymentAddr)
	inv = alice.RPC.LookupInvoice(hash[:])

	// As in testBolt12ReceiveMultiHop, Alice also keeps the fee of the
	// dummy hop, and the path fee of the pay info bounds the amount.
	payInfo := invoice.InvoiceBlindedPay.ValOpt().UnwrapOr(
		bolt12.BlindedPayInfos{},
	).Infos[viaBob]
	pathFee := uint64(payInfo.FeeBaseMsat) +
		(amtMsat*uint64(payInfo.FeeProportionalMillionths)+
			999_999)/1_000_000
	require.Greater(ht, inv.AmtPaidMsat, int64(amtMsat))
	require.LessOrEqual(ht, inv.AmtPaidMsat, int64(amtMsat+pathFee))
	require.NotNil(ht, inv.Bolt12Detail)
	require.Equal(ht, offerResp.OfferHash, inv.Bolt12Detail.OfferHash)
	require.Equal(
		ht, payerKey.PubKey().SerializeCompressed(),
		inv.Bolt12Detail.InvreqPayerId,
	)
}

// sphinxPathFromOffer converts an offer path whose introduction node is a
// public key into a sphinx blinded path.
func sphinxPathFromOffer(ht *lntest.HarnessTest,
	path lnwire.BlindedPath) *sphinx.BlindedPathInfo {

	intro, err := btcec.ParsePubKey(path.IntroductionNode.Bytes())
	require.NoError(ht, err)

	hops := make([]*sphinx.BlindedHopInfo, len(path.Hops))
	for i, hop := range path.Hops {
		hops[i] = &sphinx.BlindedHopInfo{
			BlindedNodePub: hop.BlindedNodeID,
			CipherText:     hop.EncryptedData,
		}
	}

	return &sphinx.BlindedPathInfo{
		Path: &sphinx.BlindedPath{
			IntroductionPoint: intro,
			BlindingPoint:     path.BlindingPoint,
			BlindedHops:       hops,
		},
	}
}

// buildMessagePath returns a blinded path with one relay hop, which forwards
// to the recipient, and a final hop at the recipient.
func buildMessagePath(ht *lntest.HarnessTest, relay,
	recipient *node.HarnessNode) *sphinx.BlindedPathInfo {

	return onionmessage.BuildBlindedPath(ht.T, []*sphinx.HopInfo{
		relayMessageHop(ht, relay, recipient),
		finalMessageHop(ht, recipient),
	})
}

// relayMessageHop returns the hop of a blinded onion message path at which the
// relay forwards to the next node by its node ID.
func relayMessageHop(ht *lntest.HarnessTest, relay,
	next *node.HarnessNode) *sphinx.HopInfo {

	relayPubKey, err := btcec.ParsePubKey(relay.PubKey[:])
	require.NoError(ht, err)

	nextPubKey, err := btcec.ParsePubKey(next.PubKey[:])
	require.NoError(ht, err)

	relayData := record.NewNonFinalBlindedRouteDataOnionMessage(
		fn.NewLeft[*btcec.PublicKey, lnwire.ShortChannelID](
			nextPubKey,
		),
		nil, nil,
	)

	return &sphinx.HopInfo{
		NodePub: relayPubKey,
		PlainText: onionmessage.EncodeBlindedRouteData(
			ht.T, relayData,
		),
	}
}

// finalMessageHop returns the hop that ends a blinded onion message path at
// the node.
func finalMessageHop(ht *lntest.HarnessTest,
	hn *node.HarnessNode) *sphinx.HopInfo {

	pubKey, err := btcec.ParsePubKey(hn.PubKey[:])
	require.NoError(ht, err)

	return &sphinx.HopInfo{
		NodePub: pubKey,
		PlainText: onionmessage.EncodeBlindedRouteData(
			ht.T, &record.BlindedRouteData{},
		),
	}
}

// sendInvoiceRequestOnPath sends the signed invoice request from the payer
// over a blinded path that starts at the payer's peer firstHop. The reply path
// goes through replyHops.
func sendInvoiceRequestOnPath(ht *lntest.HarnessTest, payer,
	firstHop *node.HarnessNode, path *sphinx.BlindedPathInfo,
	signedIRBytes []byte, replyHops []*sphinx.HopInfo) {

	replyPathInfo := onionmessage.BuildBlindedPath(ht.T, replyHops)
	replyPath, err := lnwire.NewBlindedPathFromSphinx(replyPathInfo.Path)
	require.NoError(ht, err)

	finalHopTLVs := []*lnwire.FinalHopTLV{
		{
			TLVType: lnwire.InvoiceRequestNamespaceType,
			Value:   signedIRBytes,
		},
	}
	sphinxPath, err := route.OnionMessageBlindedPathToSphinxPath(
		path.Path, replyPath, finalHopTLVs,
	)
	require.NoError(ht, err)

	onionSessionKey, err := btcec.NewPrivateKey()
	require.NoError(ht, err)

	onionPkt, err := sphinx.NewOnionPacket(
		sphinxPath, onionSessionKey, nil,
		sphinx.DeterministicPacketFiller,
		sphinx.WithMaxPayloadSize(sphinx.MaxRoutingPayloadSize),
	)
	require.NoError(ht, err)

	var buf bytes.Buffer
	require.NoError(ht, onionPkt.Encode(&buf))

	payer.RPC.SendOnionMessage(&lnrpc.SendOnionMessageRequest{
		Peer:    firstHop.PubKey[:],
		PathKey: path.Path.BlindingPoint.SerializeCompressed(),
		Onion:   buf.Bytes(),
	})
}

// bolt12PathFrom returns the index of the invoice's payment path whose
// introduction node is intro.
func bolt12PathFrom(ht *lntest.HarnessTest, invoice *bolt12.Invoice,
	intro *node.HarnessNode) int {

	paths := invoice.InvoicePaths.ValOpt().UnwrapOr(
		lnwire.BlindedPaths{},
	).Paths
	for i, path := range paths {
		if bytes.Equal(path.IntroductionNode.Bytes(), intro.PubKey[:]) {
			return i
		}
	}

	require.Failf(ht, "no payment path", "no path starts at %s",
		intro.Name())

	return 0
}

// payBolt12Invoice pays the invoice over the payment path with the index and
// returns the payment hash.
func payBolt12Invoice(ht *lntest.HarnessTest, payer *node.HarnessNode,
	invoice *bolt12.Invoice, index int, amtMsat uint64) [32]byte {

	path := invoice.InvoicePaths.ValOpt().UnwrapOr(
		lnwire.BlindedPaths{},
	).Paths[index]
	payInfo := invoice.InvoiceBlindedPay.ValOpt().UnwrapOr(
		bolt12.BlindedPayInfos{},
	).Infos[index]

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

	routes := payer.RPC.QueryRoutes(&lnrpc.QueryRoutesRequest{
		AmtMsat:             int64(amtMsat),
		BlindedPaymentPaths: []*lnrpc.BlindedPaymentPath{blindedPath},
	})
	require.NotEmpty(ht, routes.Routes, "no route to the blinded path")

	hash, err := invoice.InvoicePaymentHash.UnwrapOrErrV(
		errors.New("invoice has no payment hash"),
	)
	require.NoError(ht, err)

	attempt := payer.RPC.SendToRouteV2(&routerrpc.SendToRouteRequest{
		PaymentHash: hash[:],
		Route:       routes.Routes[0],
	})
	require.Nil(ht, attempt.Failure)
	require.Equal(ht, lnrpc.HTLCAttempt_SUCCEEDED, attempt.Status)
	require.Equal(ht, hash, sha256.Sum256(attempt.Preimage))

	return hash
}
