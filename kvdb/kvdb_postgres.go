//go:build kvdb_postgres
// +build kvdb_postgres

package kvdb

import (
	"context"

	"github.com/lightningnetwork/lnd/kvdb/postgres"
)

const PostgresBackend = true

func NewPostgresFixture(dbName string) (postgres.Fixture, error) {
	return postgres.NewFixture(dbName)
}

func StartEmbeddedPostgres() (func() error, error) {
	return postgres.StartEmbeddedPostgres()
}

// HasPostgresRootBucket reports whether the PostgreSQL KV table for prefix
// contains the given top-level bucket without creating schemas or tables.
func HasPostgresRootBucket(ctx context.Context, cfg *postgres.Config,
	prefix string, bucketKey []byte) (bool, error) {

	return postgres.HasRootBucket(ctx, cfg, prefix, bucketKey)
}
