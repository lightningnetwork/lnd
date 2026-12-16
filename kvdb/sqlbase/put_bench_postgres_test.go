//go:build kvdb_postgres

package sqlbase

import (
	"encoding/binary"
	"testing"

	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/stretchr/testify/require"
)

// BenchmarkPostgresPut measures inserts and overwrites in batches of 128
// puts. The per-put cost includes the amortized transaction and bucket lookup.
func BenchmarkPostgresPut(b *testing.B) {
	startPostgresTestServer(b)

	for _, mode := range []string{"serializable", "repeatable_read"} {
		backend := openPostgresTestBackend(b, mode == "repeatable_read")

		for _, op := range []string{"insert", "overwrite"} {
			b.Run(mode+"/"+op, func(b *testing.B) {
				benchmarkPut(b, backend, op == "overwrite")
			})
		}
	}
}

func benchmarkPut(b *testing.B, backend *db, overwrite bool) {
	const batchSize = 128

	resetPutBenchmark(b, backend)
	parent := []byte("bench")
	var key [8]byte
	var value [128]byte

	putBatch := func(bucket walletdb.ReadWriteBucket, base uint64) error {
		for i := range uint64(batchSize) {
			binary.BigEndian.PutUint64(key[:], base+i)
			if err := bucket.Put(key[:], value[:]); err != nil {
				return err
			}
		}

		return nil
	}

	err := backend.Update(func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(parent)
		if err != nil || !overwrite {
			return err
		}

		return putBatch(bucket, 0)
	}, func() {})
	require.NoError(b, err)

	var base uint64
	b.ReportAllocs()
	for b.Loop() {
		value[0]++
		err := backend.Update(func(tx walletdb.ReadWriteTx) error {
			return putBatch(tx.ReadWriteBucket(parent), base)
		}, func() {})
		if err != nil {
			b.Fatal(err)
		}

		if !overwrite {
			base += batchSize
		}
	}

	b.ReportMetric(float64(b.Elapsed().Nanoseconds())/
		float64(b.N*batchSize), "ns/put")
}

// resetPutBenchmark clears the embedded server's test table before each
// sample so earlier runs don't affect table size or scan plans.
func resetPutBenchmark(b *testing.B, backend *db) {
	b.Helper()

	_, err := backend.db.Exec("TRUNCATE " + backend.table +
		" RESTART IDENTITY")
	require.NoError(b, err)
}
