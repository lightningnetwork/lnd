//go:build !kvdb_postgres
// +build !kvdb_postgres

package kvdb

import (
	"context"
	"errors"

	"github.com/lightningnetwork/lnd/kvdb/postgres"
)

const PostgresBackend = false

func NewPostgresFixture(dbName string) (postgres.Fixture, error) {
	return nil, errors.New("postgres backend not available")
}

func StartEmbeddedPostgres() (func() error, error) {
	return nil, errors.New("postgres backend not available")
}

// HasPostgresRootBucket is a stub returning an error when the PostgreSQL KV
// backend is unavailable in the current build.
func HasPostgresRootBucket(_ context.Context, _ *postgres.Config,
	_ string, _ []byte) (bool, error) {

	return false, errors.New("postgres backend not available")
}
