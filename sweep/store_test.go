package sweep

import (
	"bytes"
	"testing"

	"github.com/btcsuite/btcd/chainhash/v2"
	"github.com/btcsuite/btcd/wire/v2"
	"github.com/lightningnetwork/lnd/channeldb"
	"github.com/lightningnetwork/lnd/kvdb"
	"github.com/lightningnetwork/lnd/tlv"
	"github.com/stretchr/testify/require"
)

// TestStore asserts that the store persists the presented data to disk and is
// able to retrieve it again.
func TestStore(t *testing.T) {
	// Create new store.
	cdb, err := channeldb.MakeTestDB(t)
	require.NoError(t, err)

	var chain chainhash.Hash
	store, err := NewSweeperStore(cdb, &chain)
	require.NoError(t, err)

	// Notify publication of tx1
	tx1 := wire.MsgTx{}
	tx1.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Index: 1,
		},
	})

	tr1 := &TxRecord{
		Txid: tx1.TxHash(),
	}

	err = store.StoreTx(tr1)
	require.NoError(t, err)

	// Notify publication of tx2
	tx2 := wire.MsgTx{}
	tx2.AddTxIn(&wire.TxIn{
		PreviousOutPoint: wire.OutPoint{
			Index: 2,
		},
	})

	tr2 := &TxRecord{
		Txid: tx2.TxHash(),
	}

	err = store.StoreTx(tr2)
	require.NoError(t, err)

	// Recreate the sweeper store
	store, err = NewSweeperStore(cdb, &chain)
	require.NoError(t, err)

	// Assert that both txes are recognized as our own.
	ours := store.IsOurTx(tx1.TxHash())
	require.True(t, ours, "expected tx to be ours")

	ours = store.IsOurTx(tx2.TxHash())
	require.True(t, ours, "expected tx to be ours")

	// An different hash should be reported as not being ours.
	var unknownHash chainhash.Hash
	ours = store.IsOurTx(unknownHash)
	require.False(t, ours, "expected tx to not be ours")

	txns, err := store.ListSweeps()
	require.NoError(t, err, "unexpected error")

	// Create a map containing the sweeps we expect to be returned by list
	// sweeps.
	expected := map[chainhash.Hash]bool{
		tx1.TxHash(): true,
		tx2.TxHash(): true,
	}
	require.Len(t, txns, len(expected))

	for _, tx := range txns {
		_, ok := expected[tx]
		require.Truef(t, ok, "unexpected txid returned: %v", tx)
	}
}

// TestTxRecord asserts that the serializeTxRecord and deserializeTxRecord
// behave as expected.
func TestTxRecord(t *testing.T) {
	t.Parallel()

	// Create a testing record.
	//
	// NOTE: Txid is omitted because it is not serialized.
	tr := &TxRecord{
		FeeRate:   1000,
		Fee:       10000,
		Published: true,
	}

	var b bytes.Buffer

	// Assert we can serialize the record.
	err := serializeTxRecord(&b, tr)
	require.NoError(t, err)

	// Assert we can deserialize the record.
	result, err := deserializeTxRecord(&b)
	require.NoError(t, err)

	// Assert the deserialized record is equal to the original.
	require.Equal(t, tr, result)
}

// TestTxRecordLegacyTLV asserts that historical TLV records decode cleanly.
func TestTxRecordLegacyTLV(t *testing.T) {
	t.Parallel()

	var (
		feeRate   uint64 = 1000
		fee       uint64 = 2000
		published        = true
	)
	stream, err := tlv.NewStream(
		tlv.MakeBigSizeRecord(0, &feeRate),
		tlv.MakeBigSizeRecord(1, &fee),
		tlv.MakePrimitiveRecord(2, &published),
	)
	require.NoError(t, err)

	var encoded bytes.Buffer
	require.NoError(t, stream.Encode(&encoded))

	record, err := deserializeTxRecord(&encoded)
	require.NoError(t, err)
	require.Equal(t, feeRate, record.FeeRate)
	require.Equal(t, fee, record.Fee)
	require.True(t, record.Published)
}

// TestGetTx asserts that the GetTx method behaves as expected and repeat
// pre-publication StoreTx writes preserve Published without mutating callers.
func TestGetTx(t *testing.T) {
	t.Parallel()

	cdb, err := channeldb.MakeTestDB(t)
	require.NoError(t, err)

	// Create a testing store.
	chain := chainhash.Hash{}
	store, err := NewSweeperStore(cdb, &chain)
	require.NoError(t, err)

	// Create a testing record.
	txid := chainhash.Hash{1, 2, 3}
	tr := &TxRecord{
		Txid:      txid,
		FeeRate:   1000,
		Fee:       10000,
		Published: true,
	}

	// Assert we can store this tx record.
	err = store.StoreTx(tr)
	require.NoError(t, err)

	// Assert we can query the tx record.
	result, err := store.GetTx(txid)
	require.NoError(t, err)
	require.Equal(t, tr, result)

	// Arrange a pre-publication record on the already-stored Published
	// TLV txid.
	prePub := &TxRecord{
		Txid:      txid,
		FeeRate:   1000,
		Fee:       10000,
		Published: false,
	}

	// Act by writing prePub through StoreTx.
	err = store.StoreTx(prePub)

	// Assert StoreTx succeeds without mutating the caller's Published=false
	// struct while database readback preserves Published=true.
	require.NoError(t, err)
	require.False(t, prePub.Published)

	result, err = store.GetTx(txid)
	require.NoError(t, err)
	require.True(t, result.Published)

	// Arrange a corrupt TLV byte slice directly inside txHashesBucket under
	// corruptID before attempting any pre-publication StoreTx write.
	corruptID := chainhash.Hash{7, 8, 9}
	corruptBytes := []byte{0xff, 0x01}
	err = kvdb.Update(cdb, func(tx kvdb.RwTx) error {
		b := tx.ReadWriteBucket(txHashesBucketKey)
		return b.Put(corruptID[:], corruptBytes)
	}, func() {})
	require.NoError(t, err)

	// Act by calling StoreTx with Published false over the corrupt entry.
	err = store.StoreTx(&TxRecord{
		Txid:      corruptID,
		FeeRate:   1000,
		Fee:       10000,
		Published: false,
	})

	// Assert StoreTx returns the decode error and leaves the original raw
	// bytes in txHashesBucket intact.
	require.Error(t, err)

	err = kvdb.View(cdb, func(tx kvdb.RTx) error {
		b := tx.ReadBucket(txHashesBucketKey)
		require.Equal(t, corruptBytes, b.Get(corruptID[:]))
		return nil
	}, func() {})
	require.NoError(t, err)

	// Assert we get an error when querying a non-existing tx.
	_, err = store.GetTx(chainhash.Hash{4, 5, 6})
	require.ErrorIs(t, ErrTxNotFound, err)
}

// TestGetTxCompatible asserts that when there's old tx record data in the
// database it can be successfully queried and retains Published on StoreTx.
func TestGetTxCompatible(t *testing.T) {
	t.Parallel()

	cdb, err := channeldb.MakeTestDB(t)
	require.NoError(t, err)

	// Create a testing store.
	chain := chainhash.Hash{}
	store, err := NewSweeperStore(cdb, &chain)
	require.NoError(t, err)

	// Create a testing txid.
	txid := chainhash.Hash{0, 1, 2, 3}

	// Create a record using the old format "hash -> empty byte slice".
	err = kvdb.Update(cdb, func(tx kvdb.RwTx) error {
		txHashesBucket := tx.ReadWriteBucket(txHashesBucketKey)
		return txHashesBucket.Put(txid[:], []byte{})
	}, func() {})
	require.NoError(t, err)

	// Assert we can query the tx record.
	result, err := store.GetTx(txid)
	require.NoError(t, err)
	require.Equal(t, txid, result.Txid)

	// Assert the Published field is true.
	require.True(t, result.Published)

	// Arrange a pre-publication record targeting the legacy empty-slice
	// entry whose existing row represents Published=true.
	prePub := &TxRecord{
		Txid:      txid,
		FeeRate:   1000,
		Fee:       10000,
		Published: false,
	}

	// Act by overwriting the legacy entry with prePub via StoreTx.
	err = store.StoreTx(prePub)

	// Assert StoreTx preserves Published=true in storage and leaves the
	// caller's Published=false struct untouched.
	require.NoError(t, err)
	require.False(t, prePub.Published)

	result, err = store.GetTx(txid)
	require.NoError(t, err)
	require.True(t, result.Published)
}

// TestDeleteTx asserts that the DeleteTx method behaves as expected.
func TestDeleteTx(t *testing.T) {
	t.Parallel()

	cdb, err := channeldb.MakeTestDB(t)
	require.NoError(t, err)

	// Create a testing store.
	chain := chainhash.Hash{}
	store, err := NewSweeperStore(cdb, &chain)
	require.NoError(t, err)

	// Create a testing record.
	txid := chainhash.Hash{1, 2, 3}
	tr := &TxRecord{
		Txid:      txid,
		FeeRate:   1000,
		Fee:       10000,
		Published: true,
	}

	// Assert we can store this tx record.
	err = store.StoreTx(tr)
	require.NoError(t, err)

	// Assert we can delete the tx record.
	err = store.DeleteTx(txid)
	require.NoError(t, err)

	// Query it again should give us an error.
	_, err = store.GetTx(txid)
	require.ErrorIs(t, ErrTxNotFound, err)

	// Assert deleting a non-existing tx doesn't return an error.
	err = store.DeleteTx(chainhash.Hash{4, 5, 6})
	require.NoError(t, err)
}
