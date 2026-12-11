//go:build kvdb_sqlite && !(windows && (arm || 386)) && !(linux && (ppc64 || mips || mipsle || mips64))

package kvdb

import (
	"context"
	"os"
	"time"

	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/lightningnetwork/lnd/kvdb/sqlbase"
	"github.com/lightningnetwork/lnd/kvdb/sqlite"
)

const (
	// SqliteBackend is conditionally set to true when the kvdb_sqlite build
	// tag is defined. This will allow testing of other database backends.
	SqliteBackend = true

	testMaxConnections = 50
)

// StartSqliteTestBackend starts a sqlite backed wallet.DB instance
func StartSqliteTestBackend(path, name, table string) (walletdb.DB, error) {
	if !fileExists(path) {
		err := os.Mkdir(path, 0700)
		if err != nil {
			return nil, err
		}
	}

	sqlbase.Init(testMaxConnections)
	return sqlite.NewSqliteBackend(
		context.Background(), &sqlite.Config{
			Timeout:       time.Second * 30,
			BusyTimeout:   time.Second * 5,
			PragmaOptions: []string{"synchronous=off"},
		}, path, name, table,
	)
}

// HasSqliteRootBucket reports whether the SQLite KV table for prefix contains
// the given top-level bucket without creating files or tables.
func HasSqliteRootBucket(ctx context.Context, cfg *sqlite.Config, dbPath,
	fileName, prefix string, bucketKey []byte) (bool, error) {

	return sqlite.HasRootBucket(
		ctx, cfg, dbPath, fileName, prefix, bucketKey,
	)
}
