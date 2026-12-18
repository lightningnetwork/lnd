package itest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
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
	"github.com/lightningnetwork/lnd/lntest/wait"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/onionmessage"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// testCreateOffer checks that CreateOffer returns a decodable offer issued
// by the node, with an offer hash that matches the offer.
func testCreateOffer(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))

	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	resp, err := alice.RPC.Invoice.CreateOffer(
		ctxt, &invoicesrpc.CreateOfferRequest{
			Description:  "integration test coffee",
			AmountMsat:   10000,
			PublicNodeId: true,
		},
	)
	require.NoError(ht, err, "CreateOffer")

	require.NotEmpty(ht, resp.Offer)

	decoded, err := bolt12.DecodeOfferString(
		resp.Offer, time.Now(), *harnessNetParams.GenesisHash,
	)
	require.NoError(ht, err, "decode offer string")

	issuerPub := decoded.OfferIssuerID.UnwrapOrFailV(ht.T)
	require.Equal(
		ht, alice.PubKey[:],
		issuerPub.SerializeCompressed(),
	)

	require.Len(ht, resp.OfferHash, 32)

	expectedID, err := bolt12.OfferHash(decoded)
	require.NoError(ht, err)
	require.Equal(ht, expectedID[:], resp.OfferHash)

	ht.Logf(
		"Created offer: %s (id=%s)", resp.Offer,
		hex.EncodeToString(resp.OfferHash),
	)

	// Second offer without amount.
	resp2 := alice.RPC.CreateOffer(
		&invoicesrpc.CreateOfferRequest{
			Description:  "tips welcome",
			PublicNodeId: true,
		},
	)
	require.NotEqual(ht, resp.OfferHash, resp2.OfferHash)

	decoded2, err := bolt12.DecodeOfferString(
		resp2.Offer, time.Now(), *harnessNetParams.GenesisHash,
	)
	require.NoError(ht, err)

	hasAmount := false
	decoded2.OfferAmount.WhenSome(
		func(_ tlv.RecordT[tlv.TlvType8, bolt12.TUint64]) {
			hasAmount = true
		},
	)
	require.False(ht, hasAmount)

	// By default an offer reaches the node over blinded paths. Alice has
	// no channel peer to start such a path at, so she cannot create one.
	_, err = alice.RPC.Invoice.CreateOffer(
		ctxt, &invoicesrpc.CreateOfferRequest{
			Description: "no paths",
		},
	)
	require.Error(ht, err)
}

// testBolt12InvoiceRequest tests that a node answers an invoice request for
// its offer with a signed BOLT 12 invoice.
func testBolt12InvoiceRequest(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))
	bob := ht.NewNode("Bob", bolt12NodeArgs(ht))

	ht.EnsureConnected(alice, bob)

	// Onion message ingress needs a fully open channel between the sender
	// and the receiver. This gate is the Sybil-resistance layer on top of
	// the byte-granular rate limiter. Open a channel before exchanging
	// invoice requests and invoice messages.
	ht.FundCoins(btcutil.SatoshiPerBitcoin, bob)
	chanPoint := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{Amt: 500_000},
	)
	defer ht.CloseChannel(bob, chanPoint)

	// Step 1: Alice creates an offer.
	ctxt, cancel := context.WithTimeout(
		ht.Context(), lntest.DefaultTimeout,
	)
	defer cancel()

	offerResp, err := alice.RPC.Invoice.CreateOffer(
		ctxt, &invoicesrpc.CreateOfferRequest{
			Description:  "e2e test coffee",
			AmountMsat:   50000,
			PublicNodeId: true,
		},
	)
	require.NoError(ht, err, "CreateOffer")
	ht.Logf("Alice offer: %s", offerResp.Offer)

	// The opt-in of zero real hops applies only to invoices. Bob is not
	// an introduction node, and a path that starts at Alice names her, so
	// she cannot create a blinded offer.
	_, err = alice.RPC.Invoice.CreateOffer(
		ctxt, &invoicesrpc.CreateOfferRequest{Description: "no paths"},
	)
	require.Error(ht, err)

	// Step 2: Bob subscribes to onion messages for the reply.
	bobMessages := subscribeOnionMessages(ht, bob)

	// Step 3: Build a signed invoice request.
	ir, signedIRBytes, _ := buildInvoiceRequest(
		ht, offerResp.Offer, 50000,
	)

	// Step 4: Send the invoice request to Alice twice, and expect each
	// invoice on Bob's subscription. The first reply path starts at Bob.
	// The second one starts at Alice, as the reply path of a payer whose
	// only peer is Alice does, so Alice processes her own reply first.
	alicePubKey, err := btcec.ParsePubKey(alice.PubKey[:])
	require.NoError(ht, err)

	bobPubKey, err := btcec.ParsePubKey(bob.PubKey[:])
	require.NoError(ht, err)

	bobHop := &sphinx.HopInfo{
		NodePub: bobPubKey,
		PlainText: onionmessage.EncodeBlindedRouteData(
			ht.T, &record.BlindedRouteData{},
		),
	}
	aliceToBobHop := &sphinx.HopInfo{
		NodePub: alicePubKey,
		PlainText: onionmessage.EncodeBlindedRouteData(
			ht.T, record.NewNonFinalBlindedRouteDataOnionMessage(
				fn.NewLeft[*btcec.PublicKey,
					lnwire.ShortChannelID](bobPubKey),
				nil, nil,
			),
		),
	}

	sendInvoiceRequest(
		ht, alice, bob, signedIRBytes, []*sphinx.HopInfo{bobHop},
	)
	expectInvoiceReply(ht, bobMessages, ir, alicePubKey)

	sendInvoiceRequest(
		ht, alice, bob, signedIRBytes,
		[]*sphinx.HopInfo{aliceToBobHop, bobHop},
	)
	expectInvoiceReply(ht, bobMessages, ir, alicePubKey)
}

// testBolt12ReceiveSettle checks the receiver side of a BOLT 12 payment. The
// invoice uses a single-hop blinded payment path, and the payee keeps no
// invoice until the payment arrives. The invoice RPCs then report the
// settled BOLT 12 invoice.
func testBolt12ReceiveSettle(ht *lntest.HarnessTest) {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))
	bob := ht.NewNode("Bob", bolt12NodeArgs(ht))

	ht.EnsureConnected(alice, bob)

	// Bob pays Alice, so he opens the channel and holds its balance.
	ht.FundCoins(btcutil.SatoshiPerBitcoin, bob)
	chanPoint := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{Amt: 500_000},
	)
	defer ht.CloseChannel(bob, chanPoint)

	const amtMsat = 50_000

	offerResp := alice.RPC.CreateOffer(&invoicesrpc.CreateOfferRequest{
		Description:  "settle test",
		AmountMsat:   amtMsat,
		PublicNodeId: true,
	})

	// Subscribe early, because the stream sends no backlog without an
	// add index.
	aliceInvoices := alice.RPC.SubscribeInvoices(
		&lnrpc.InvoiceSubscription{},
	)

	invoice, payerKey := requestBolt12Invoice(
		ht, alice, bob, offerResp.Offer, amtMsat,
	)

	// Alice keeps no invoice until the payment arrives.
	invoices := alice.RPC.ListInvoices(&lnrpc.ListInvoiceRequest{})
	require.Empty(ht, invoices.Invoices)

	blindedPath := bolt12PaymentPath(ht, alice, invoice)

	routes := bob.RPC.QueryRoutes(&lnrpc.QueryRoutesRequest{
		AmtMsat:             amtMsat,
		BlindedPaymentPaths: []*lnrpc.BlindedPaymentPath{blindedPath},
	})
	require.NotEmpty(ht, routes.Routes, "no route to the blinded path")

	hash, err := invoice.InvoicePaymentHash.UnwrapOrErrV(
		errors.New("invoice has no payment hash"),
	)
	require.NoError(ht, err)

	attempt := bob.RPC.SendToRouteV2(&routerrpc.SendToRouteRequest{
		PaymentHash: hash[:],
		Route:       routes.Routes[0],
	})
	require.Nil(ht, attempt.Failure)
	require.Equal(ht, lnrpc.HTLCAttempt_SUCCEEDED, attempt.Status)
	require.Equal(ht, hash, sha256.Sum256(attempt.Preimage))

	// Alice stored the invoice with its BOLT 12 detail when the HTLC set
	// completed. The invoice goes through PENDING_SETTLE, and the payer can
	// finish before Alice locks in the settle, so wait for the settled
	// state first.
	inv := alice.RPC.LookupInvoice(hash[:])
	ht.AssertInvoiceSettled(alice, inv.PaymentAddr)
	inv = alice.RPC.LookupInvoice(hash[:])
	require.Equal(ht, lnrpc.Invoice_SETTLED, inv.State)
	require.EqualValues(ht, amtMsat, inv.AmtPaidMsat)
	require.Empty(ht, inv.PaymentRequest)
	require.NotNil(ht, inv.Bolt12Detail)
	require.Equal(ht, offerResp.OfferHash, inv.Bolt12Detail.OfferHash)
	require.Equal(
		ht, payerKey.PubKey().SerializeCompressed(),
		inv.Bolt12Detail.InvreqPayerId,
	)

	invoices = alice.RPC.ListInvoices(&lnrpc.ListInvoiceRequest{})
	require.Len(ht, invoices.Invoices, 1)
	require.Equal(ht, hash[:], invoices.Invoices[0].RHash)
	require.NotNil(ht, invoices.Invoices[0].Bolt12Detail)

	// The subscriber gets the Open event when the HTLC set completes, and
	// then the Settled event.
	opened := ht.ReceiveInvoiceUpdate(aliceInvoices)
	require.Equal(ht, hash[:], opened.RHash)
	require.Equal(ht, lnrpc.Invoice_OPEN, opened.State)
	require.NotNil(ht, opened.Bolt12Detail)

	settled := ht.ReceiveInvoiceUpdate(aliceInvoices)
	require.Equal(ht, hash[:], settled.RHash)
	require.Equal(ht, lnrpc.Invoice_SETTLED, settled.State)

	// A second payment over the same path carries the same envelope and
	// payment hash. Bob's own payment store refuses to pay the hash again,
	// so Carol replays it. Alice must refuse it, because the invoice is
	// settled.
	carol := ht.NewNode("Carol", bolt12NodeArgs(ht))
	ht.EnsureConnected(carol, alice)
	ht.FundCoins(btcutil.SatoshiPerBitcoin, carol)
	carolChan := ht.OpenChannel(
		carol, alice, lntest.OpenChannelParams{Amt: 500_000},
	)
	defer ht.CloseChannel(carol, carolChan)

	routes = carol.RPC.QueryRoutes(&lnrpc.QueryRoutesRequest{
		AmtMsat:             amtMsat,
		BlindedPaymentPaths: []*lnrpc.BlindedPaymentPath{blindedPath},
	})
	require.NotEmpty(ht, routes.Routes, "no route to the blinded path")

	attempt = carol.RPC.SendToRouteV2(&routerrpc.SendToRouteRequest{
		PaymentHash: hash[:],
		Route:       routes.Routes[0],
	})
	require.Equal(ht, lnrpc.HTLCAttempt_FAILED, attempt.Status)

	inv = alice.RPC.LookupInvoice(hash[:])
	require.EqualValues(ht, amtMsat, inv.AmtPaidMsat)
}

// bolt12MultiPart is a BOLT 12 invoice of Alice that Bob and Carol pay in two
// parts. The parts come from two payers, because SendToRoute accepts a second
// part for a payment hash only with an MPP record, and a blinded route must
// not have one.
//
// TODO(bitromortac): use one payer when SendToRoute accepts a second
// part of a payment to a blinded path.
type bolt12MultiPart struct {
	alice, bob, carol  *node.HarnessNode
	bobChan, carolChan *lnrpc.ChannelPoint
	blindedPath        *lnrpc.BlindedPaymentPath
	hash               [32]byte
}

// bolt12MultiPartAmtMsat is the invoice amount of a bolt12MultiPart.
const bolt12MultiPartAmtMsat = 100_000

// newBolt12MultiPart opens the channels from Bob and Carol to Alice, and
// requests an invoice for a new offer of Alice. The caller closes the
// channels.
func newBolt12MultiPart(ht *lntest.HarnessTest) *bolt12MultiPart {
	alice := ht.NewNode("Alice", bolt12NodeArgs(ht))
	bob := ht.NewNode("Bob", bolt12NodeArgs(ht))
	carol := ht.NewNode("Carol", bolt12NodeArgs(ht))

	ht.EnsureConnected(alice, bob)
	ht.EnsureConnected(alice, carol)

	ht.FundCoins(btcutil.SatoshiPerBitcoin, bob)
	ht.FundCoins(btcutil.SatoshiPerBitcoin, carol)
	bobChan := ht.OpenChannel(
		bob, alice, lntest.OpenChannelParams{Amt: 500_000},
	)
	carolChan := ht.OpenChannel(
		carol, alice, lntest.OpenChannelParams{Amt: 500_000},
	)

	offerResp := alice.RPC.CreateOffer(&invoicesrpc.CreateOfferRequest{
		Description:  "multi-part test",
		AmountMsat:   bolt12MultiPartAmtMsat,
		PublicNodeId: true,
	})

	invoice, _ := requestBolt12Invoice(
		ht, alice, bob, offerResp.Offer, bolt12MultiPartAmtMsat,
	)
	hash, err := invoice.InvoicePaymentHash.UnwrapOrErrV(
		errors.New("invoice has no payment hash"),
	)
	require.NoError(ht, err)

	return &bolt12MultiPart{
		alice:       alice,
		bob:         bob,
		carol:       carol,
		bobChan:     bobChan,
		carolChan:   carolChan,
		blindedPath: bolt12PaymentPath(ht, alice, invoice),
		hash:        hash,
	}
}

// sendPart sends half the amount over the blinded path, with the full amount
// as the total of the final hop. It waits for the result.
func (m *bolt12MultiPart) sendPart(ht *lntest.HarnessTest,
	payer *node.HarnessNode) *lnrpc.HTLCAttempt {

	routes := payer.RPC.QueryRoutes(&lnrpc.QueryRoutesRequest{
		AmtMsat: bolt12MultiPartAmtMsat / 2,
		BlindedPaymentPaths: []*lnrpc.BlindedPaymentPath{
			m.blindedPath,
		},
	})
	require.NotEmpty(ht, routes.Routes, "no route to the path")

	rt := routes.Routes[0]
	rt.Hops[len(rt.Hops)-1].TotalAmtMsat = bolt12MultiPartAmtMsat

	return payer.RPC.SendToRouteV2(&routerrpc.SendToRouteRequest{
		PaymentHash: m.hash[:],
		Route:       rt,
	})
}

// testBolt12MultiPartSettle checks that a BOLT 12 payment in two parts settles
// after the receiver restarts while it holds the first part. The held part is
// rebuilt from the channel state.
func testBolt12MultiPartSettle(ht *lntest.HarnessTest) {
	m := newBolt12MultiPart(ht)
	alice, bob, carol := m.alice, m.bob, m.carol
	bobChan, carolChan, hash := m.bobChan, m.carolChan, m.hash
	defer ht.CloseChannel(bob, bobChan)
	defer ht.CloseChannel(carol, carolChan)

	// Alice holds Bob's part until the set completes.
	bobResult := make(chan *lnrpc.HTLCAttempt, 1)
	go func() {
		bobResult <- m.sendPart(ht, bob)
	}()
	ht.AssertNumActiveHtlcs(alice, 1)

	invoices := alice.RPC.ListInvoices(&lnrpc.ListInvoiceRequest{})
	require.Empty(ht, invoices.Invoices)

	// The restart loses the memory set. The link replays the held part
	// from the channel state when the channel with Bob is active again.
	ht.RestartNode(alice)
	ht.AssertChannelActive(alice, bobChan)
	ht.AssertChannelActive(alice, carolChan)

	invoices = alice.RPC.ListInvoices(&lnrpc.ListInvoiceRequest{})
	require.Empty(ht, invoices.Invoices)

	// The stream sends no backlog without an add index, so the first
	// event is the Open event of the write.
	aliceInvoices := alice.RPC.SubscribeInvoices(
		&lnrpc.InvoiceSubscription{},
	)

	attempt := m.sendPart(ht, carol)
	require.Nil(ht, attempt.Failure)
	require.Equal(ht, lnrpc.HTLCAttempt_SUCCEEDED, attempt.Status)
	require.Equal(ht, hash, sha256.Sum256(attempt.Preimage))

	select {
	case attempt := <-bobResult:
		require.Nil(ht, attempt.Failure)
		require.Equal(ht, lnrpc.HTLCAttempt_SUCCEEDED, attempt.Status)

	case <-time.After(lntest.DefaultTimeout):
		ht.Fatal("Bob's part did not settle")
	}

	opened := ht.ReceiveInvoiceUpdate(aliceInvoices)
	require.Equal(ht, hash[:], opened.RHash)
	require.Equal(ht, lnrpc.Invoice_OPEN, opened.State)
	require.NotZero(ht, opened.AddIndex)

	settled := ht.ReceiveInvoiceUpdate(aliceInvoices)
	require.Equal(ht, hash[:], settled.RHash)
	require.Equal(ht, lnrpc.Invoice_SETTLED, settled.State)
	require.NotZero(ht, settled.SettleIndex)

	invoices = alice.RPC.ListInvoices(&lnrpc.ListInvoiceRequest{})
	require.Len(ht, invoices.Invoices, 1)
	inv := invoices.Invoices[0]
	require.Equal(ht, lnrpc.Invoice_SETTLED, inv.State)
	require.EqualValues(ht, bolt12MultiPartAmtMsat, inv.AmtPaidMsat)
	require.Len(ht, inv.Htlcs, 2)
	for _, htlc := range inv.Htlcs {
		require.Equal(ht, lnrpc.InvoiceHTLCState_SETTLED, htlc.State)
	}
}

// testBolt12CancelHeldSet checks that CancelInvoice cancels a BOLT 12 set that
// the receiver holds in memory. The receiver keeps a canceled BOLT 12 invoice,
// so a retry of the same invoice cannot pay it.
func testBolt12CancelHeldSet(ht *lntest.HarnessTest) {
	m := newBolt12MultiPart(ht)
	alice, bob, carol := m.alice, m.bob, m.carol
	defer ht.CloseChannel(bob, m.bobChan)
	defer ht.CloseChannel(carol, m.carolChan)

	// Alice holds Bob's part and keeps no invoice.
	bobResult := make(chan *lnrpc.HTLCAttempt, 1)
	go func() {
		bobResult <- m.sendPart(ht, bob)
	}()
	ht.AssertNumActiveHtlcs(alice, 1)

	invoices := alice.RPC.ListInvoices(&lnrpc.ListInvoiceRequest{})
	require.Empty(ht, invoices.Invoices)

	// The HTLC shows as locked in on Alice's commitment before the invoice
	// registry has accepted the part, and the registry holds the set only
	// from then on. No RPC reports that state, so we retry the cancel until
	// the set exists. Before that, CancelInvoice finds nothing and changes
	// nothing.
	err := wait.NoError(func() error {
		ctxt, cancel := context.WithTimeout(
			context.Background(), lntest.DefaultTimeout,
		)
		defer cancel()

		_, err := alice.RPC.Invoice.CancelInvoice(
			ctxt, &invoicesrpc.CancelInvoiceMsg{
				PaymentHash: m.hash[:],
			},
		)

		return err
	}, lntest.DefaultTimeout)
	require.NoError(ht, err, "cancel of the held set")

	select {
	case attempt := <-bobResult:
		require.Equal(ht, lnrpc.HTLCAttempt_FAILED, attempt.Status)

	case <-time.After(lntest.DefaultTimeout):
		ht.Fatal("Bob's part did not fail")
	}

	inv := alice.RPC.LookupInvoice(m.hash[:])
	require.Equal(ht, lnrpc.Invoice_CANCELED, inv.State)
	require.NotNil(ht, inv.Bolt12Detail)

	// The canceled invoice refuses both parts of a retry.
	for _, payer := range []*node.HarnessNode{bob, carol} {
		attempt := m.sendPart(ht, payer)
		require.Equal(ht, lnrpc.HTLCAttempt_FAILED, attempt.Status)
	}
	ht.AssertNumActiveHtlcs(alice, 0)

	inv = alice.RPC.LookupInvoice(m.hash[:])
	require.Equal(ht, lnrpc.Invoice_CANCELED, inv.State)
	require.Zero(ht, inv.AmtPaidMsat)
	for _, htlc := range inv.Htlcs {
		require.Equal(ht, lnrpc.InvoiceHTLCState_CANCELED, htlc.State)
	}
}

// subscribeOnionMessages subscribes hn to onion messages for the test. The
// subscription is cancelled when the test ends.
func subscribeOnionMessages(ht *lntest.HarnessTest,
	hn *node.HarnessNode) <-chan *lnrpc.OnionMessageUpdate {

	msgClient, msgCancel := hn.RPC.SubscribeOnionMessages()
	ht.Cleanup(msgCancel)

	messages := make(chan *lnrpc.OnionMessageUpdate, 1)
	go func() {
		for {
			msg, recvErr := msgClient.Recv()
			if recvErr != nil {
				return
			}

			select {
			case messages <- msg:
			case <-ht.Context().Done():
				return
			}
		}
	}()

	return messages
}

// buildInvoiceRequest builds and signs an invoice request for the offer with
// a fresh payer key.
func buildInvoiceRequest(ht *lntest.HarnessTest, offerStr string,
	amtMsat uint64) (*bolt12.InvoiceRequest, []byte, *btcec.PrivateKey) {

	offer, err := bolt12.DecodeOfferString(
		offerStr, time.Now(), *harnessNetParams.GenesisHash,
	)
	require.NoError(ht, err)

	payerKey, err := btcec.NewPrivateKey()
	require.NoError(ht, err)

	// The request copies the offer fields and sets invreq_chain, because
	// an absent invreq_chain means mainnet and the node runs on regtest.
	ir, err := bolt12.NewInvoiceRequestFromOffer(
		offer, payerKey.PubKey(), []byte("itest-payer-metadata"),
		*harnessNetParams.GenesisHash,
	)
	require.NoError(ht, err)

	ir.InvreqAmount = tlv.SomeRecordT(
		tlv.RecordT[tlv.TlvType82, bolt12.TUint64]{
			Val: bolt12.TUint64(amtMsat),
		},
	)

	// SignInvoiceRequest validates the writer rules before it signs.
	sig, err := bolt12.SignInvoiceRequest(ir, payerKey)
	require.NoError(ht, err)

	ir.Signature = tlv.SomeRecordT(
		tlv.NewPrimitiveRecord[tlv.TlvType240, [64]byte](sig),
	)

	signedIRBytes, err := ir.EncodeSigned()
	require.NoError(ht, err)
	ht.Logf("Signed invreq: %d bytes", len(signedIRBytes))

	return ir, signedIRBytes, payerKey
}

// sendInvoiceRequest sends the signed invoice request from the payer to the
// receiver in an onion message. The reply path goes through replyHops.
func sendInvoiceRequest(ht *lntest.HarnessTest, receiver,
	payer *node.HarnessNode, signedIRBytes []byte,
	replyHops []*sphinx.HopInfo) {

	receiverPubKey, err := btcec.ParsePubKey(receiver.PubKey[:])
	require.NoError(ht, err)

	// The blinded path to the receiver has one hop, the receiver itself.
	receiverPath := onionmessage.BuildBlindedPath(ht.T, []*sphinx.HopInfo{
		{
			NodePub: receiverPubKey,
			PlainText: onionmessage.EncodeBlindedRouteData(
				ht.T, &record.BlindedRouteData{},
			),
		},
	})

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
		receiverPath.Path, replyPath, finalHopTLVs,
	)
	require.NoError(ht, err)

	onionSessionKey, err := btcec.NewPrivateKey()
	require.NoError(ht, err)

	onionPkt, err := sphinx.NewOnionPacket(
		sphinxPath, onionSessionKey, nil,
		sphinx.DeterministicPacketFiller, sphinx.WithMaxPayloadSize(
			sphinx.MaxRoutingPayloadSize,
		),
	)
	require.NoError(ht, err)

	var buf bytes.Buffer
	require.NoError(ht, onionPkt.Encode(&buf))

	pathKey := receiverPath.SessionKey.PubKey().SerializeCompressed()
	payer.RPC.SendOnionMessage(
		&lnrpc.SendOnionMessageRequest{
			Peer:    receiver.PubKey[:],
			PathKey: pathKey,
			Onion:   buf.Bytes(),
		},
	)
	ht.Logf("Payer sent invoice request with a %d-hop reply path",
		len(replyHops))
}

// expectInvoiceReply waits for an invoice on the payer's onion message
// subscription and checks it as a payer does: against the request and
// against the receiver, whose offer carries its node ID as offer_issuer_id.
func expectInvoiceReply(ht *lntest.HarnessTest,
	messages <-chan *lnrpc.OnionMessageUpdate,
	ir *bolt12.InvoiceRequest,
	receiverPubKey *btcec.PublicKey) *bolt12.Invoice {

	select {
	case msg := <-messages:
		invoiceBytes, hasInvoice := msg.CustomRecords[uint64(
			lnwire.InvoiceNamespaceType,
		)]
		require.True(
			ht, hasInvoice,
			"reply should contain invoice (type 66)",
		)

		invoice, err := bolt12.DecodeInvoice(invoiceBytes)
		require.NoError(ht, err, "decode invoice")

		err = bolt12.ValidateInvoiceForPayment(
			invoice, ir, time.Now(), *harnessNetParams.GenesisHash,
			bolt12.InvoiceKnownFeatures{
				Invoice: bolt12.Bolt12Features,
				Blinded: bolt12.Bolt12Features,
			},
			receiverPubKey,
		)
		require.NoError(ht, err, "validate invoice")

		return invoice

	case <-time.After(lntest.DefaultTimeout):
		ht.Fatal("payer did not receive the invoice reply")
	}

	return nil
}

// expectInvoiceError waits for an invoice_error on the payer's onion message
// subscription and returns its error text.
func expectInvoiceError(ht *lntest.HarnessTest,
	messages <-chan *lnrpc.OnionMessageUpdate) string {

	select {
	case msg := <-messages:
		errBytes, ok := msg.CustomRecords[uint64(
			lnwire.InvoiceErrorNamespaceType,
		)]
		require.True(
			ht, ok, "reply should contain invoice_error (type 68)",
		)

		invoiceErr, err := bolt12.DecodeInvoiceError(errBytes)
		require.NoError(ht, err, "decode invoice_error")
		require.NoError(ht, bolt12.ValidateInvoiceErrorRead(invoiceErr))

		return invoiceErr.ErrorMessage()

	case <-time.After(lntest.DefaultTimeout):
		ht.Fatal("payer did not receive the invoice_error reply")
	}

	return ""
}

// requestBolt12Invoice has the payer request an invoice for the offer of the
// receiver, over a reply path that ends at the payer. It returns the checked
// invoice and the payer key of the request.
func requestBolt12Invoice(ht *lntest.HarnessTest, receiver,
	payer *node.HarnessNode, offer string,
	amtMsat uint64) (*bolt12.Invoice, *btcec.PrivateKey) {

	payerMessages := subscribeOnionMessages(ht, payer)
	ir, signedIRBytes, payerKey := buildInvoiceRequest(ht, offer, amtMsat)

	payerPubKey, err := btcec.ParsePubKey(payer.PubKey[:])
	require.NoError(ht, err)
	receiverPubKey, err := btcec.ParsePubKey(receiver.PubKey[:])
	require.NoError(ht, err)

	payerHop := &sphinx.HopInfo{
		NodePub: payerPubKey,
		PlainText: onionmessage.EncodeBlindedRouteData(
			ht.T, &record.BlindedRouteData{},
		),
	}

	sendInvoiceRequest(
		ht, receiver, payer, signedIRBytes,
		[]*sphinx.HopInfo{payerHop},
	)
	invoice := expectInvoiceReply(ht, payerMessages, ir, receiverPubKey)
	require.NotNil(ht, invoice)

	return invoice, payerKey
}

// bolt12PaymentPath returns the blinded payment path of the invoice in RPC
// form. The path must have a single hop, so the receiver is its introduction
// node.
func bolt12PaymentPath(ht *lntest.HarnessTest, receiver *node.HarnessNode,
	invoice *bolt12.Invoice) *lnrpc.BlindedPaymentPath {

	paths := invoice.InvoicePaths.ValOpt().UnwrapOr(
		lnwire.BlindedPaths{},
	).Paths
	payInfos := invoice.InvoiceBlindedPay.ValOpt().UnwrapOr(
		bolt12.BlindedPayInfos{},
	).Infos
	require.Len(ht, paths, 1, "invoice paths")
	require.Len(ht, payInfos, 1, "invoice blinded pay infos")

	path, payInfo := paths[0], payInfos[0]
	require.Equal(ht, receiver.PubKey[:], path.IntroductionNode.Bytes())

	hops := make([]*lnrpc.BlindedHop, len(path.Hops))
	for i, hop := range path.Hops {
		hops[i] = &lnrpc.BlindedHop{
			BlindedNode:   hop.BlindedNodeID.SerializeCompressed(),
			EncryptedData: hop.EncryptedData,
		}
	}

	blindingPoint := path.BlindingPoint.SerializeCompressed()
	blindedPath := &lnrpc.BlindedPaymentPath{
		BlindedPath: &lnrpc.BlindedPath{
			IntroductionNode: path.IntroductionNode.Bytes(),
			BlindingPoint:    blindingPoint,
			BlindedHops:      hops,
		},
		BaseFeeMsat:         uint64(payInfo.FeeBaseMsat),
		ProportionalFeeRate: payInfo.FeeProportionalMillionths,
		TotalCltvDelta:      uint32(payInfo.CltvExpiryDelta),
		HtlcMinMsat:         payInfo.HtlcMinimumMsat,
		HtlcMaxMsat:         payInfo.HtlcMaximumMsat,
	}

	return blindedPath
}

// bolt12NodeArgs returns the node arguments that enable BOLT 12 offers. It
// skips the test when the database backend cannot run them, because BOLT 12
// needs native SQL.
func bolt12NodeArgs(ht *lntest.HarnessTest) []string {
	if !ht.NativeSQLEnabled() {
		ht.Skipf("BOLT 12 needs --dbbackend=sqlite or postgres " +
			"with --nativesql")
	}

	return []string{"--protocol.bolt12-offers"}
}
