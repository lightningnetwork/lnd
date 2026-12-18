package itest

import (
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcutil/v2"
	sphinx "github.com/lightningnetwork/lightning-onion"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntest"
	"github.com/lightningnetwork/lnd/lntest/node"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/onionmessage"
	"github.com/lightningnetwork/lnd/record"
	"github.com/stretchr/testify/require"
)

// onionMsgAttemptTimeout is how long we wait for Carol to receive a single
// onion message before we send a new one.
const onionMsgAttemptTimeout = 3 * time.Second

// onionMessageTestCase defines a test case for onion message forwarding.
type onionMessageTestCase struct {
	name string

	// setup is called before building the blinded path to perform any
	// additional setup (e.g., opening channels for SCID tests).
	setup func(ht *lntest.HarnessTest, alice, bob, carol *node.HarnessNode)

	// buildPath builds the blinded path for the test. It returns the
	// blinded path info, the final hop payloads, the first hop node,
	// and the expected receiving peer pubkey for validation.
	buildPath func(ht *lntest.HarnessTest, alice, bob,
		carol *node.HarnessNode) (
		blindedPath *sphinx.BlindedPathInfo,
		finalHopTLVs []*lnwire.FinalHopTLV,
		firstHop *node.HarnessNode,
		expectedPeer []byte,
	)
}

// testOnionMessageForwarding tests forwarding of onion messages across
// multiple scenarios including forwarding by node ID, by SCID, and with
// concatenated blinded paths.
func testOnionMessageForwarding(ht *lntest.HarnessTest) {
	// Spin up a three-node chain Alice -> Bob -> Carol, with both
	// channels opened up front via CreateSimpleNetwork. Opening the
	// channels before any forwarding run matters because onion message
	// ingress is gated on having at least one fully open channel with
	// the sending peer, so without these channels every hop would
	// silently drop the message. The Bob -> Carol channel also doubles
	// as the SCID source for the "forward via scid" test case, which
	// keeps the per-test setup minimal.
	chanPoints, nodes := ht.CreateSimpleNetwork(
		[][]string{nil, nil, nil},
		lntest.OpenChannelParams{
			Amt: btcutil.Amount(100_000),
		},
	)
	alice, bob, carol := nodes[0], nodes[1], nodes[2]
	bobCarolChan := chanPoints[1]

	testCases := []onionMessageTestCase{
		{
			name: "forward via next node id",
			buildPath: func(ht *lntest.HarnessTest, alice, bob,
				carol *node.HarnessNode) (
				*sphinx.BlindedPathInfo,
				[]*lnwire.FinalHopTLV,
				*node.HarnessNode, []byte,
			) {

				return buildForwardNextNodePath(
					ht, bob, carol,
				)
			},
		},
		{
			name: "forward via scid",
			setup: func(ht *lntest.HarnessTest, alice, bob,
				carol *node.HarnessNode) {

				// The Bob -> Carol channel was opened up
				// front; just wait for it to be in the graph
				// so the SCID can be resolved.
				ht.AssertChannelInGraph(bob, bobCarolChan)
			},
			buildPath: func(ht *lntest.HarnessTest, alice, bob,
				carol *node.HarnessNode) (
				*sphinx.BlindedPathInfo,
				[]*lnwire.FinalHopTLV,
				*node.HarnessNode, []byte,
			) {

				return buildForwardSCIDPath(ht, bob, carol)
			},
		},
		{
			name:      "forward concatenated path",
			buildPath: buildConcatenatedPath,
		},
	}

	// Subscribe Carol to onion messages once, before any test case sends.
	// The subscription RPC returns on the client before the node has
	// registered the subscriber, so a stream that is opened right before
	// a send can miss the message. A single stream that outlives the test
	// cases also means that a stream being torn down at the end of one
	// case cannot take the message of the next.
	msgClient, cancel := carol.RPC.SubscribeOnionMessages()
	defer cancel()

	messages := make(chan *lnrpc.OnionMessageUpdate)
	go func() {
		for {
			msg, err := msgClient.Recv()
			if err != nil {
				return
			}
			select {
			case messages <- msg:
			case <-ht.Context().Done():
				return
			}
		}
	}()

	for _, tc := range testCases {
		success := ht.Run(tc.name, func(t *testing.T) {
			// Run optional setup.
			if tc.setup != nil {
				tc.setup(ht, alice, bob, carol)
			}

			// The subscription RPC returns on the client before the
			// node has registered the subscriber, and the node
			// drops a message that arrives before that. Nothing
			// reports that the subscriber is registered, so we send
			// a fresh message until one arrives. Each attempt
			// builds a new blinded path with its own session key,
			// so a retry cannot be mistaken for a replay.
			var (
				msg           *lnrpc.OnionMessageUpdate
				finalPayloads []*lnwire.FinalHopTLV
				expectedPeer  []byte
			)
			deadline := time.After(lntest.DefaultTimeout)
			for msg == nil {
				// Build the blinded path for this test case.
				blindedPath, payloads, firstHop, peerKey :=
					tc.buildPath(ht, alice, bob, carol)
				finalPayloads, expectedPeer = payloads, peerKey

				// Build the onion message.
				onionMsg, _ := onionmessage.BuildOnionMessage(
					ht.T, blindedPath, finalPayloads,
				)

				// Send the message from Alice to the first
				// hop.
				pathKey := blindedPath.SessionKey.PubKey().
					SerializeCompressed()
				alice.RPC.SendOnionMessage(
					&lnrpc.SendOnionMessageRequest{
						Peer:    firstHop.PubKey[:],
						PathKey: pathKey,
						Onion:   onionMsg.OnionBlob,
					},
				)

				// Wait for Carol to receive the message.
				select {
				case msg = <-messages:

				case <-time.After(onionMsgAttemptTimeout):

				case <-deadline:
					ht.Fatalf("carol did not receive " +
						"onion message")
				}
			}

			require.Equal(
				ht, expectedPeer, msg.Peer, "unexpected peer",
			)

			// Verify final payload if provided.
			for _, fp := range finalPayloads {
				got := msg.CustomRecords[uint64(fp.TLVType)]
				require.Equal(ht, fp.Value, got)
			}
		})
		if !success {
			break
		}
	}
}

// buildForwardNextNodePath builds a blinded path for forwarding via explicit
// next node ID. Path: Alice -> Bob -> Carol.
func buildForwardNextNodePath(ht *lntest.HarnessTest, bob,
	carol *node.HarnessNode) (
	*sphinx.BlindedPathInfo, []*lnwire.FinalHopTLV,
	*node.HarnessNode, []byte,
) {

	bobPubKey, err := btcec.ParsePubKey(bob.PubKey[:])
	require.NoError(ht.T, err)

	carolPubKey, err := btcec.ParsePubKey(carol.PubKey[:])
	require.NoError(ht.T, err)

	// Bob's payload: forward to Carol via node ID.
	nextNode := fn.NewLeft[*btcec.PublicKey, lnwire.ShortChannelID](
		carolPubKey,
	)
	bobData := record.NewNonFinalBlindedRouteDataOnionMessage(
		nextNode, nil, nil,
	)

	// Carol's payload: final hop (empty route data).
	carolData := &record.BlindedRouteData{}

	hops := []*sphinx.HopInfo{
		{
			NodePub: bobPubKey,
			PlainText: onionmessage.EncodeBlindedRouteData(
				ht.T, bobData,
			),
		},
		{
			NodePub: carolPubKey,
			PlainText: onionmessage.EncodeBlindedRouteData(
				ht.T, carolData,
			),
		},
	}

	blindedPath := onionmessage.BuildBlindedPath(ht.T, hops)

	finalHopTLVs := []*lnwire.FinalHopTLV{
		{
			TLVType: lnwire.InvoiceRequestNamespaceType,
			Value:   []byte{1, 2, 3},
		},
	}

	return blindedPath, finalHopTLVs, bob, bob.PubKey[:]
}

// buildForwardSCIDPath builds a blinded path for forwarding via SCID.
// Requires a channel between Bob and Carol to exist.
// Path: Alice -> Bob -> Carol (Bob uses SCID to identify Carol).
func buildForwardSCIDPath(ht *lntest.HarnessTest, bob,
	carol *node.HarnessNode) (
	*sphinx.BlindedPathInfo, []*lnwire.FinalHopTLV,
	*node.HarnessNode, []byte,
) {

	bobPubKey, err := btcec.ParsePubKey(bob.PubKey[:])
	require.NoError(ht.T, err)

	carolPubKey, err := btcec.ParsePubKey(carol.PubKey[:])
	require.NoError(ht.T, err)

	// Get the SCID of the Bob-Carol channel from Bob's perspective.
	channels := bob.RPC.ListChannels(&lnrpc.ListChannelsRequest{
		Peer: carol.PubKey[:],
	})
	require.Len(ht.T, channels.Channels, 1, "expected one channel")
	scid := lnwire.NewShortChanIDFromInt(channels.Channels[0].ChanId)

	// Bob's payload: forward to Carol via SCID.
	nextNode := fn.NewRight[*btcec.PublicKey](scid)
	bobData := record.NewNonFinalBlindedRouteDataOnionMessage(
		nextNode, nil, nil,
	)

	// Carol's payload: final hop (empty route data).
	carolData := &record.BlindedRouteData{}

	hops := []*sphinx.HopInfo{
		{
			NodePub: bobPubKey,
			PlainText: onionmessage.EncodeBlindedRouteData(
				ht.T, bobData,
			),
		},
		{
			NodePub: carolPubKey,
			PlainText: onionmessage.EncodeBlindedRouteData(
				ht.T, carolData,
			),
		},
	}

	blindedPath := onionmessage.BuildBlindedPath(ht.T, hops)

	finalHopTLVs := []*lnwire.FinalHopTLV{
		{
			TLVType: lnwire.InvoiceRequestNamespaceType,
			Value:   []byte{4, 5, 6},
		},
	}

	return blindedPath, finalHopTLVs, bob, bob.PubKey[:]
}

// buildConcatenatedPath builds a concatenated blinded path scenario.
// Alice builds a path to Bob, Carol provides a blinded path starting at Bob.
// Bob's payload includes NextBlindingOverride to switch to Carol's path.
// Path: Alice -> Bob (intro) -> Carol.
func buildConcatenatedPath(ht *lntest.HarnessTest, alice, bob,
	carol *node.HarnessNode) (
	*sphinx.BlindedPathInfo, []*lnwire.FinalHopTLV,
	*node.HarnessNode, []byte,
) {

	bobPubKey, err := btcec.ParsePubKey(bob.PubKey[:])
	require.NoError(ht.T, err)

	carolPubKey, err := btcec.ParsePubKey(carol.PubKey[:])
	require.NoError(ht.T, err)

	// Carol creates a blinded path starting at Bob (introduction node).
	// Carol's route data: final hop.
	carolData := &record.BlindedRouteData{}

	receiverHops := []*sphinx.HopInfo{
		{
			NodePub: carolPubKey,
			PlainText: onionmessage.EncodeBlindedRouteData(
				ht.T, carolData,
			),
		},
	}
	receiverPath := onionmessage.BuildBlindedPath(ht.T, receiverHops)

	// Alice creates a path to Bob with NextBlindingOverride pointing to
	// Carol's blinding point.
	nextNode := fn.NewLeft[*btcec.PublicKey, lnwire.ShortChannelID](
		carolPubKey,
	)
	bobData := record.NewNonFinalBlindedRouteDataOnionMessage(
		nextNode, receiverPath.Path.BlindingPoint, nil,
	)

	senderHops := []*sphinx.HopInfo{
		{
			NodePub: bobPubKey,
			PlainText: onionmessage.EncodeBlindedRouteData(
				ht.T, bobData,
			),
		},
	}
	senderPath := onionmessage.BuildBlindedPath(ht.T, senderHops)

	// Concatenate the paths.
	concatenatedPath := onionmessage.ConcatBlindedPaths(
		ht.T, senderPath, receiverPath,
	)

	finalHopTLVs := []*lnwire.FinalHopTLV{
		{
			TLVType: lnwire.InvoiceRequestNamespaceType,
			Value:   []byte{7, 8, 9},
		},
	}

	return concatenatedPath, finalHopTLVs, bob, bob.PubKey[:]
}
