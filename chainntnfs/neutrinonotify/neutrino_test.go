package neutrinonotify

import (
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcd/btcutil/v2"
	"github.com/btcsuite/btcd/btcutil/v2/gcs/builder"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightninglabs/neutrino"
	"github.com/lightninglabs/neutrino/cache/lru"
	"github.com/lightninglabs/neutrino/filterdb"
	"github.com/lightninglabs/neutrino/headerfs"
	"github.com/lightningnetwork/lnd/blockcache"
	"github.com/lightningnetwork/lnd/chainntnfs"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/stretchr/testify/require"
)

// TestExtendHistoricalDispatch asserts that an initial scan catches up to the
// backend tip while a supplemental prefix retains its fixed boundary.
func TestExtendHistoricalDispatch(t *testing.T) {
	endHeight := uint32(100)
	extendHistoricalDispatch(&endHeight, false, 120)
	require.Equal(t, uint32(120), endHeight)

	endHeight = 100
	extendHistoricalDispatch(&endHeight, true, 120)
	require.Equal(t, uint32(100), endHeight)
}

// TestHistoricalConfDetailsAfterRollback checks that a supplemental scan still
// reads the surviving block when the tip retreats during filter setup.
func TestHistoricalConfDetailsAfterRollback(t *testing.T) {
	// Arrange a two-header chain so rollback removes the original scan end
	// from the same store that historicalConfDetails will actually read.
	dir := t.TempDir()

	// Use Bolt for Neutrino's header store under every kvdb build tag.
	db, err := kvdb.Create(
		kvdb.BoltBackendName, filepath.Join(dir, "headers.db"), true,
		kvdb.DefaultDBTimeout, false,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})
	params := &chaincfg.RegressionNetParams
	headers, err := headerfs.NewBlockHeaderStore(dir, db, params)
	require.NoError(t, err)
	first := wire.BlockHeader{PrevBlock: *params.GenesisHash}
	second := wire.BlockHeader{PrevBlock: first.BlockHash()}
	err = headers.WriteHeaders(
		headerfs.BlockHeader{BlockHeader: &first, Height: 1},
		headerfs.BlockHeader{BlockHeader: &second, Height: 2},
	)
	require.NoError(t, err)
	tip, err := headers.RollbackLastBlock()
	require.NoError(t, err)

	// An empty basic filter lets the surviving height return a genuine
	// negative result without fetching a block or contacting a peer.
	filter, err := builder.BuildBasicFilter(&wire.MsgBlock{
		Header: first,
	}, nil)
	require.NoError(t, err)
	filters := lru.NewCache[
		neutrino.FilterCacheKey, *neutrino.CacheableFilter,
	](1024)
	_, err = filters.Put(neutrino.FilterCacheKey{
		BlockHash:  first.BlockHash(),
		FilterType: filterdb.RegularFilter,
	}, &neutrino.CacheableFilter{Filter: filter})
	require.NoError(t, err)
	n := &NeutrinoNotifier{p2pNode: &neutrino.ChainService{
		BlockHeaders: headers,
		FilterCache:  filters,
	}}
	request := chainntnfs.ConfRequest{
		PkScript: chainntnfs.ZeroTaprootPkScript,
	}

	// Act on the new tip exactly as registration does after filter setup,
	// then run the lookup against the rolled-back store.
	end := uint32(2)
	extendHistoricalDispatch(&end, true, uint32(tip.Height))
	details, err := n.historicalConfDetails(request, 1, end)

	// Assert that the range includes block 1 and yields an empty result.
	// A zero end would silently skip that block and also yield nil details.
	require.NoError(t, err)
	require.Equal(t, uint32(1), end)
	require.Nil(t, details)
}

// TestHistoricalConfDetailsScriptAscendingOrder checks that script-only lookups
// scan ascending to return the earliest match, while a concrete txid lookup
// still finds the single block that includes it.
func TestHistoricalConfDetailsScriptAscendingOrder(t *testing.T) {
	// Arrange: Build a two-block chain in headerfs and populate Neutrino's
	// filter and block caches so both blocks pay the same target script.
	dir := t.TempDir()
	db, err := kvdb.Create(
		kvdb.BoltBackendName, filepath.Join(dir, "headers.db"), true,
		kvdb.DefaultDBTimeout, false,
	)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	params := &chaincfg.RegressionNetParams
	headers, err := headerfs.NewBlockHeaderStore(dir, db, params)
	require.NoError(t, err)

	script := chainntnfs.ZeroTaprootPkScript.Script()
	tx1 := wire.NewMsgTx(2)
	tx1.AddTxOut(&wire.TxOut{
		Value:    1000,
		PkScript: script,
	})
	tx2 := wire.NewMsgTx(2)
	tx2.AddTxOut(&wire.TxOut{
		Value:    2000,
		PkScript: script,
	})

	header1 := wire.BlockHeader{
		PrevBlock:  *params.GenesisHash,
		MerkleRoot: tx1.TxHash(),
	}
	header2 := wire.BlockHeader{
		PrevBlock:  header1.BlockHash(),
		MerkleRoot: tx2.TxHash(),
	}
	err = headers.WriteHeaders(
		headerfs.BlockHeader{
			BlockHeader: &header1,
			Height:      1,
		},
		headerfs.BlockHeader{
			BlockHeader: &header2,
			Height:      2,
		},
	)
	require.NoError(t, err)

	msgBlock1 := &wire.MsgBlock{
		Header:       header1,
		Transactions: []*wire.MsgTx{tx1},
	}
	msgBlock2 := &wire.MsgBlock{
		Header:       header2,
		Transactions: []*wire.MsgTx{tx2},
	}

	filters := lru.NewCache[
		neutrino.FilterCacheKey, *neutrino.CacheableFilter,
	](1024)
	blocks := lru.NewCache[wire.InvVect, *neutrino.CacheableBlock](4096)
	for _, msgBlock := range []*wire.MsgBlock{msgBlock1, msgBlock2} {
		hash := msgBlock.BlockHash()
		filter, err := builder.BuildBasicFilter(msgBlock, nil)
		require.NoError(t, err)

		_, err = filters.Put(
			neutrino.FilterCacheKey{
				BlockHash:  hash,
				FilterType: filterdb.RegularFilter,
			},
			&neutrino.CacheableFilter{
				Filter: filter,
			},
		)
		require.NoError(t, err)

		_, err = blocks.Put(
			*wire.NewInvVect(wire.InvTypeWitnessBlock, &hash),
			&neutrino.CacheableBlock{
				Block: btcutil.NewBlock(msgBlock),
			},
		)
		require.NoError(t, err)
	}

	n := &NeutrinoNotifier{
		blockCache: blockcache.NewBlockCache(1024),
		p2pNode: &neutrino.ChainService{
			BlockHeaders: headers,
			FilterCache:  filters,
			BlockCache:   blocks,
		},
	}

	scriptReq, err := chainntnfs.NewConfRequest(nil, script)
	require.NoError(t, err)
	tx2Hash := tx2.TxHash()
	tx2Req, err := chainntnfs.NewConfRequest(&tx2Hash, script)
	require.NoError(t, err)

	// Act: Run historicalConfDetails over blocks 1..2 first by script, then
	// by tx2's concrete txid.
	scriptConf, err := n.historicalConfDetails(scriptReq, 1, 2)
	require.NoError(t, err)
	tx2Conf, err := n.historicalConfDetails(tx2Req, 1, 2)
	require.NoError(t, err)

	// Assert: The script-only scan returns the earliest payment at height 1
	// (tx1), whereas the concrete txid lookup finds tx2 at height 2.
	require.NotNil(t, scriptConf)
	require.Equal(t, uint32(1), scriptConf.BlockHeight)
	require.Equal(t, tx1.TxHash(), scriptConf.Tx.TxHash())

	require.NotNil(t, tx2Conf)
	require.Equal(t, uint32(2), tx2Conf.BlockHeight)
	require.Equal(t, tx2Hash, tx2Conf.Tx.TxHash())
}
