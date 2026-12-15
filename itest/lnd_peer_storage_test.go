package itest

import (
	"encoding/binary"
	"fmt"
	"time"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/lightningnetwork/lnd/lnrpc"
	"github.com/lightningnetwork/lnd/lntest"
	"github.com/lightningnetwork/lnd/lntest/node"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/stretchr/testify/require"
)

// peerStorageClientArgs let a node send peer_storage and receive
// peer_storage_retrieval through the custom message API. lnd doesn't ask its
// peers to store anything yet, so this is how the test plays the role of a
// peer that does.
var peerStorageClientArgs = []string{
	fmt.Sprintf("--protocol.custom-message=%d", lnwire.MsgPeerStorage),
	fmt.Sprintf("--protocol.custom-message=%d",
		lnwire.MsgPeerStorageRetrieval),
}

// peerStorageBody returns the wire body of a peer storage message that
// carries the blob.
func peerStorageBody(blob []byte) []byte {
	body := make([]byte, 2, 2+len(blob))
	binary.BigEndian.PutUint16(body, uint16(len(blob)))

	return append(body, blob...)
}

// customMsgStream collects the custom messages a node receives.
func customMsgStream(ht *lntest.HarnessTest,
	hn *node.HarnessNode) <-chan *lnrpc.CustomMessage {

	client, cancel := hn.RPC.SubscribeCustomMessages()
	ht.Cleanup(cancel)

	msgs := make(chan *lnrpc.CustomMessage, 10)
	go func() {
		for {
			msg, err := client.Recv()
			if err != nil {
				return
			}

			select {
			case msgs <- msg:
			case <-ht.Context().Done():
				return
			}
		}
	}()

	return msgs
}

// sendPeerStorage sends a peer_storage message with the blob from one node
// to another.
func sendPeerStorage(from, to *node.HarnessNode, blob []byte) {
	from.RPC.SendCustomMessage(&lnrpc.SendCustomMessageRequest{
		Peer: to.PubKey[:],
		Type: uint32(lnwire.MsgPeerStorage),
		Data: peerStorageBody(blob),
	})
}

// syncMessages makes sure every message sent from one node to another so far
// has been handled. Peers handle messages in order, so once a marker sent
// after them arrives, the earlier ones are done.
func syncMessages(ht *lntest.HarnessTest, from, to *node.HarnessNode,
	toMsgs <-chan *lnrpc.CustomMessage) {

	marker := uint32(lnwire.CustomTypeStart)
	from.RPC.SendCustomMessage(&lnrpc.SendCustomMessageRequest{
		Peer: to.PubKey[:],
		Type: marker,
		Data: []byte{1},
	})

	select {
	case msg := <-toMsgs:
		require.Equal(ht, marker, msg.Type, "unexpected message")
		require.Equal(ht, from.PubKey[:], msg.Peer)

	case <-time.After(lntest.DefaultTimeout):
		ht.Fatalf("no marker message from %v", from.Name())
	}
}

// assertRetrieval waits for the first custom message after a reconnect and
// checks that it is a peer_storage_retrieval with the blob.
func assertRetrieval(ht *lntest.HarnessTest, msgs <-chan *lnrpc.CustomMessage,
	from *node.HarnessNode, blob []byte) {

	select {
	case msg := <-msgs:
		require.Equal(ht, uint32(lnwire.MsgPeerStorageRetrieval),
			msg.Type)
		require.Equal(ht, from.PubKey[:], msg.Peer)
		require.Equal(ht, peerStorageBody(blob), msg.Data)

	case <-time.After(lntest.DefaultTimeout):
		ht.Fatalf("no peer_storage_retrieval from %v", from.Name())
	}
}

// assertNoRetrieval checks that the peer sent no peer_storage_retrieval after
// a reconnect. The peer would send it right after init, before anything
// else, so the first message we get must be the marker of syncMessages.
func assertNoRetrieval(ht *lntest.HarnessTest,
	msgs <-chan *lnrpc.CustomMessage, from, to *node.HarnessNode) {

	syncMessages(ht, from, to, msgs)
}

// reconnect drops the connection between two nodes and connects them again.
func reconnect(ht *lntest.HarnessTest, a, b *node.HarnessNode) {
	ht.DisconnectNodes(a, b)
	ht.EnsureConnected(a, b)
}

// testPeerStorage checks that a node with protocol.peer-storage keeps the blob
// a channel peer sends it, sends the latest one back after every reconnect
// and restart, also once the channel is closed, and refuses peers without a
// channel. Deleting the blob 2016 blocks after the close needs more blocks
// than an itest may mine, so it is covered by TestStalePeerStorageOwners.
func testPeerStorage(ht *lntest.HarnessTest) {
	bob := ht.NewNode("Bob", []string{"--protocol.peer-storage"})
	alice := ht.NewNode("Alice", peerStorageClientArgs)
	carol := ht.NewNode("Carol", peerStorageClientArgs)

	aliceMsgs := customMsgStream(ht, alice)
	bobMsgs := customMsgStream(ht, bob)
	carolMsgs := customMsgStream(ht, carol)

	// Bob advertises option_provide_storage as an optional feature.
	ht.EnsureConnected(alice, bob)
	peers := alice.RPC.ListPeers().Peers
	require.Len(ht, peers, 1)

	feature, ok := peers[0].Features[uint32(lnwire.ProvideStorageOptional)]
	require.True(ht, ok, "bob doesn't advertise peer storage")
	require.True(ht, feature.IsKnown)
	require.False(ht, feature.IsRequired)
	require.Equal(ht, "provide-storage", feature.Name)

	// Carol has no channel with Bob, so her blob is not kept.
	ht.EnsureConnected(carol, bob)
	sendPeerStorage(carol, bob, []byte("carol"))
	syncMessages(ht, carol, bob, bobMsgs)
	reconnect(ht, carol, bob)
	assertNoRetrieval(ht, carolMsgs, bob, carol)

	// Alice opens a channel to Bob and sends two blobs right after each
	// other. The second one waits for Bob's write limit, and is written
	// when the connection drops.
	ht.FundCoins(btcutil.SatoshiPerBitcoin, alice)
	chanPoint := ht.OpenChannel(
		alice, bob, lntest.OpenChannelParams{Amt: 500_000},
	)

	sendPeerStorage(alice, bob, []byte("first"))
	sendPeerStorage(alice, bob, []byte("second"))
	syncMessages(ht, alice, bob, bobMsgs)

	reconnect(ht, alice, bob)
	assertRetrieval(ht, aliceMsgs, bob, []byte("second"))

	// The blob survives a restart of Bob.
	ht.RestartNode(bob)
	ht.EnsureConnected(alice, bob)
	assertRetrieval(ht, aliceMsgs, bob, []byte("second"))

	// After the channel closes, Bob still keeps the blob, as Alice may
	// have lost her data and need it.
	ht.CloseChannel(alice, chanPoint)

	ht.RestartNode(bob)
	ht.EnsureConnected(alice, bob)
	assertRetrieval(ht, aliceMsgs, bob, []byte("second"))
}
