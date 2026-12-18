//go:build !test_db_postgres

// The test below seeds the graph with a node alias that is not valid UTF-8,
// as a node running a version before v0.22.0 could have stored it. A Postgres
// TEXT column rejects such an alias on write, so the test cannot set up its
// precondition there. It still runs against the bbolt and SQLite stores.

package discovery

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/ecdsa"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	graphdb "github.com/lightningnetwork/lnd/graph/db"
	"github.com/lightningnetwork/lnd/graph/db/models"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/routing/route"
	"github.com/stretchr/testify/require"
)

func TestReplyShortChanIDsWithLegacyAlias(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	graph := graphdb.NewVersionedGraph(
		graphdb.MakeTestGraph(t), lnwire.GossipVersion1,
	)
	chain := *chaincfg.MainNetParams.GenesisHash

	addNode := func(alias string) (route.Vertex, []byte) {
		t.Helper()

		key, err := btcec.NewPrivateKey()
		require.NoError(t, err)
		pub := route.NewVertex(key.PubKey())
		sig := ecdsa.Sign(key, make([]byte, 32)).Serialize()

		node := models.NewV1Node(pub, &models.NodeV1Fields{
			Alias:        alias,
			AuthSigBytes: sig,
			Features:     lnwire.NewRawFeatureVector(),
			LastUpdate:   time.Unix(100, 0),
		})
		require.NoError(t, graph.AddNode(ctx, node))

		return pub, sig
	}

	// Seed the graph with an alias from before the upgrade.
	legacy, sig := addNode("legacy\xff")
	first, _ := addNode("first")
	second, _ := addNode("second")
	healthy := []route.Vertex{first, second}

	addChannel := func(id lnwire.ShortChannelID, a, b route.Vertex) {
		t.Helper()

		if bytes.Compare(a[:], b[:]) > 0 {
			a, b = b, a
		}
		proof := models.NewV1ChannelAuthProof(sig, sig, sig, sig)
		point := wire.OutPoint{Index: id.BlockHeight}
		edge, err := models.NewV1Channel(
			id.ToUint64(), chain, a, b, &models.ChannelV1Fields{
				BitcoinKey1Bytes: a,
				BitcoinKey2Bytes: b,
			},
			models.WithChanProof(proof),
			models.WithCapacity(10_000),
			models.WithChannelPoint(point),
		)
		require.NoError(t, err)
		require.NoError(t, graph.AddChannelEdge(ctx, edge))

		for i, toNode := range []route.Vertex{b, a} {
			policy := &models.ChannelEdgePolicy{
				Version:      lnwire.GossipVersion1,
				ChannelID:    id.ToUint64(),
				SecondPeer:   i == 1,
				ChannelFlags: lnwire.ChanUpdateChanFlags(i),
				MessageFlags: lnwire.ChanUpdateRequiredMaxHtlc,
				MaxHTLC:      1_000,
				LastUpdate:   time.Unix(101, 0),
				SigBytes:     sig,
				ToNode:       toNode,
			}
			require.NoError(t, graph.UpdateEdgePolicy(ctx, policy))
		}
	}

	affectedID := lnwire.ShortChannelID{BlockHeight: 100}
	healthyID := lnwire.ShortChannelID{BlockHeight: 101}
	addChannel(affectedID, legacy, first)
	addChannel(healthyID, first, second)

	var messages []lnwire.Message
	send := func(_ context.Context, _ bool, msgs ...lnwire.Message) error {
		messages = append(messages, msgs...)

		return nil
	}
	syncer := newGossipSyncer(gossipSyncerCfg{
		chainHash:     chain,
		channelSeries: NewChanSeries(graph),
		sendMsg:       send,
	}, nil)
	require.NoError(t, syncer.replyShortChanIDs(
		ctx, &lnwire.QueryShortChanIDs{
			ChainHash: chain,
			ShortChanIDs: []lnwire.ShortChannelID{
				affectedID, healthyID,
			},
		},
	))

	require.Len(t, messages, 9)
	end := messages[len(messages)-1]
	require.Equal(t, &lnwire.ReplyShortChanIDsEnd{
		ChainHash: chain,
		Complete:  1,
	}, end)

	var channelIDs, updateIDs []lnwire.ShortChannelID
	var nodeIDs []route.Vertex
	for _, msg := range messages[:len(messages)-1] {
		switch ann := msg.(type) {
		case *lnwire.ChannelAnnouncement1:
			channelIDs = append(channelIDs, ann.ShortChannelID)
		case *lnwire.ChannelUpdate1:
			updateIDs = append(updateIDs, ann.ShortChannelID)
		case *lnwire.NodeAnnouncement1:
			nodeIDs = append(nodeIDs, ann.NodeID)
		default:
			require.FailNowf(t, "unexpected message", "%T", msg)
		}
	}
	require.ElementsMatch(t, []lnwire.ShortChannelID{
		affectedID, healthyID,
	}, channelIDs)
	require.ElementsMatch(t, []lnwire.ShortChannelID{
		affectedID, affectedID, healthyID, healthyID,
	}, updateIDs)
	require.ElementsMatch(t, healthy, nodeIDs)
}
