//go:build kvdb_postgres

package sqlbase

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/stretchr/testify/require"
)

// BenchmarkPostgresPutContention measures complete managed transactions,
// including the time spent rolling back and waiting before a retry. Use a
// fixed iteration count such as -benchtime=10000x for comparable samples.
func BenchmarkPostgresPutContention(b *testing.B) {
	startPostgresTestServer(b)

	for _, mode := range []string{"serializable", "repeatable_read"} {
		backend := openPostgresTestBackend(b, mode == "repeatable_read")

		for _, test := range []putWorkload{
			{name: "hot", keys: 1},
			{name: "shared", keys: 64},
			{name: "mixed", keys: 16, deletes: true},
			{name: "scan", keys: 64, scan: true},
		} {
			b.Run(mode+"/"+test.name, func(b *testing.B) {
				benchmarkContendedPut(b, backend, test)
			})
		}
	}
}

type putWorkload struct {
	name    string
	keys    int
	deletes bool
	scan    bool
}

// update increments the chosen counter. The scan workload reads the entire
// bucket before incrementing one key so the read sets overlap even when
// writers modify different counters.
func (w putWorkload) update(bucket walletdb.ReadWriteBucket, key []byte,
	index int64) error {

	if w.deletes && index%8 == 0 {
		return bucket.Delete(key)
	}

	var count uint64
	if w.scan {
		b, ok := bucket.(*readWriteBucket)
		if !ok {
			return fmt.Errorf("unexpected bucket %T", bucket)
		}

		err := b.ForAll(func(k, v []byte) error {
			if k[0] == key[0] {
				count = binary.BigEndian.Uint64(v)
			}

			return nil
		})
		if err != nil {
			return err
		}
	} else if v := bucket.Get(key); v != nil {
		count = binary.BigEndian.Uint64(v)
	}

	var value [8]byte
	binary.BigEndian.PutUint64(value[:], count+1)

	return bucket.Put(key, value[:])
}

func benchmarkContendedPut(b *testing.B, backend *db, test putWorkload) {
	const writers = 8

	resetPutBenchmark(b, backend)
	parent := []byte("bench")
	err := backend.Update(func(tx walletdb.ReadWriteTx) error {
		bucket, err := tx.CreateTopLevelBucket(parent)
		if err != nil {
			return err
		}

		for i := range test.keys {
			err := bucket.Put([]byte{byte(i)}, make([]byte, 8))
			if err != nil {
				return err
			}
		}

		return nil
	}, func() {})
	require.NoError(b, err)

	// Give each variant the same sequence of keys. Every eighth operation
	// in the mixed workload deletes its key. A subsequent Put starts the
	// counter at one again.
	rng := rand.New(rand.NewPCG(1, 2))
	work := make([]byte, b.N)
	for i := range work {
		work[i] = byte(rng.IntN(test.keys))
	}

	elapsed := make([]time.Duration, b.N)
	var next, retried, retries atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range writers {
		wg.Go(func() {
			<-start
			for {
				i := next.Add(1) - 1
				if i >= int64(b.N) {
					return
				}

				key := work[i : i+1]
				var attempts int64
				begin := time.Now()
				update := func(tx walletdb.ReadWriteTx) error {
					attempts++
					bkt := tx.ReadWriteBucket(parent)

					return test.update(bkt, key, i)
				}
				err := backend.Update(update, func() {})
				elapsed[i] = time.Since(begin)
				if err != nil {
					b.Error(err)
					return
				}

				if attempts > 1 {
					retried.Add(1)
					retries.Add(attempts - 1)
				}
			}
		})
	}

	b.ResetTimer()
	close(start)
	wg.Wait()
	b.StopTimer()
	if b.Failed() {
		return
	}

	slices.Sort(elapsed)
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "tx/s")
	b.ReportMetric(float64(elapsed[(99*b.N-1)/100])/1e6, "p99-ms")
	b.ReportMetric(float64(elapsed[(999*b.N-1)/1000])/1e6, "p999-ms")
	b.ReportMetric(float64(elapsed[b.N-1])/1e6, "max-ms")
	b.ReportMetric(100*float64(retried.Load())/float64(b.N), "retry-%")
	b.ReportMetric(float64(retries.Load())/float64(b.N), "retries/tx")

	// With no deletes, each committed update must increment one counter.
	if !test.deletes {
		var total uint64
		err := backend.View(func(tx walletdb.ReadTx) error {
			bucket := tx.ReadBucket(parent)
			for i := range test.keys {
				v := bucket.Get([]byte{byte(i)})
				total += binary.BigEndian.Uint64(v)
			}

			return nil
		}, func() { total = 0 })
		require.NoError(b, err)
		require.Equal(b, uint64(b.N), total)
	}
}
