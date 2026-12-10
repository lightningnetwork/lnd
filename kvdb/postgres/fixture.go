//go:build kvdb_postgres

package postgres

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/btcsuite/btcwallet/walletdb"
	embeddedpostgres "github.com/fergusstrange/embedded-postgres"
	"github.com/lightningnetwork/lnd/kvdb/sqlbase"
)

const (
	testDsnTemplate = "postgres://postgres:postgres@localhost:%d/%v" +
		"?sslmode=disable"
	prefix = "test"

	// maxStartAttempts bounds retries when another process claims the
	// probed ephemeral port before embedded-postgres binds it.
	maxStartAttempts = 5
)

func getTestDsn(dbName string) string {
	return fmt.Sprintf(testDsnTemplate, testPostgresPort.Load(), dbName)
}

// testPostgresPort stores the active embedded Postgres TCP port for the
// current test process.
var testPostgresPort atomic.Uint32

const (
	// testServerMaxConnections is the connection limit of the embedded
	// postgres server.
	testServerMaxConnections = 200

	// testMaxConnections is the limit on open connections that is shared by
	// all pools of the test backends. It is lower than the server limit to
	// leave room for the short-lived admin connections that fixtures use to
	// create databases.
	testMaxConnections = testServerMaxConnections - 50
)

// allocateFreePort probes an unused loopback TCP port via the OS ephemeral
// allocator so concurrent test packages do not collide on a hardcoded port.
func allocateFreePort() (uint32, error) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer listener.Close()

	port := netip.MustParseAddrPort(listener.Addr().String()).Port()

	return uint32(port), nil
}

// isPortConflictErr reports whether a non-nil embedded-postgres startup error
// was caused by another listener holding the chosen port.
func isPortConflictErr(err error) bool {
	msg := strings.ToLower(err.Error())

	return strings.Contains(msg, "process already listening on port") ||
		strings.Contains(msg, "address already in use") ||
		strings.Contains(msg, "could not bind")
}

// StartEmbeddedPostgres starts an embedded postgres instance. This only needs
// to be done once, because NewFixture will create random new databases on every
// call. It returns a stop closure that stops the database if called.
func StartEmbeddedPostgres() (func() error, error) {
	return startEmbeddedPostgres(allocateFreePort)
}

// startEmbeddedPostgres starts an isolated embedded postgres instance using a
// caller-provided port allocator, retrying transient port-bind collisions with
// fresh per-attempt runtime directories.
func startEmbeddedPostgres(
	allocPort func() (uint32, error)) (func() error, error) {

	sqlbase.Init(testMaxConnections)

	var lastErr error
	for range maxStartAttempts {
		port, err := allocPort()
		if err != nil {
			return nil, err
		}

		// Create an isolated runtime directory per instance so parallel
		// test packages do not overwrite each other's extracted
		// binaries or data directory while still sharing CachePath.
		runtimeDir, err := os.MkdirTemp("", "lnd-embedded-postgres-*")
		if err != nil {
			return nil, err
		}

		maxConns := fmt.Sprintf("%d", testServerMaxConnections)
		postgres := embeddedpostgres.NewDatabase(
			embeddedpostgres.DefaultConfig().
				Port(port).
				RuntimePath(runtimeDir).
				StartParameters(map[string]string{
					"max_connections": maxConns,
				}),
		)

		err = postgres.Start()
		if err != nil {
			_ = os.RemoveAll(runtimeDir)
			if !isPortConflictErr(err) {
				return nil, err
			}

			lastErr = err

			continue
		}

		testPostgresPort.Store(port)

		stop := func() error {
			stopErr := postgres.Stop()
			removeErr := os.RemoveAll(runtimeDir)
			if stopErr != nil {
				return stopErr
			}

			return removeErr
		}

		return stop, nil
	}

	return nil, lastErr
}

// NewFixture returns a new postgres test database. The database name is
// randomly generated.
func NewFixture(dbName string) (*fixture[walletdb.DB], error) {
	return newFixture(dbName, prefix, false, newPostgresBackend)
}

// NewMigrationFixture returns a new postgres test database that explicitly
// exposes the migration-only bulk KV interface.
func NewMigrationFixture(dbName string) (
	*fixture[sqlbase.MigrationBackend], error) {

	return newFixture(dbName, prefix, false, NewMigrationBackend)
}

// NewMigrationFixtureWithLock is like NewMigrationFixture but enables the
// global tx-level lock so the lock-guarded migration paths are exercised.
func NewMigrationFixtureWithLock(dbName string) (
	*fixture[sqlbase.MigrationBackend], error) {

	return newFixture(dbName, prefix, true, NewMigrationBackend)
}

// newFixture creates a new postgres test database using the passed backend
// constructor, allowing callers to select the regular or migration backend and
// whether the global tx-level lock is enabled.
func newFixture[T walletdb.DB](dbName, tablePrefix string,
	withGlobalLock bool, openBackend func(context.Context, *Config,
		string) (T, error)) (*fixture[T], error) {

	if dbName == "" {
		// Create random database name.
		randBytes := make([]byte, 8)
		_, err := rand.Read(randBytes)
		if err != nil {
			return nil, err
		}

		dbName = "test_" + hex.EncodeToString(randBytes)
	}

	// Create database if it doesn't exist yet.
	dbConn, err := sql.Open("pgx", getTestDsn("postgres"))
	if err != nil {
		return nil, err
	}
	defer dbConn.Close()

	_, err = dbConn.ExecContext(
		context.Background(), "CREATE DATABASE "+dbName,
	)
	if err != nil && !strings.Contains(err.Error(), "already exists") {
		return nil, err
	}

	// Open database
	dsn := getTestDsn(dbName)
	db, err := openBackend(
		context.Background(),
		&Config{
			Dsn:            dsn,
			Timeout:        time.Minute,
			WithGlobalLock: withGlobalLock,
		},
		tablePrefix,
	)
	if err != nil {
		return nil, err
	}

	return &fixture[T]{
		Dsn: dsn,
		Db:  db,
	}, nil
}

type fixture[T walletdb.DB] struct {
	Dsn string
	Db  T
}

func (b *fixture[T]) DB() walletdb.DB {
	return b.Db
}

// Dump returns the raw contents of the database.
func (b *fixture[T]) Dump() (map[string]interface{}, error) {
	dbConn, err := sql.Open("pgx", b.Dsn)
	if err != nil {
		return nil, err
	}
	defer dbConn.Close()

	rows, err := dbConn.Query(
		"SELECT tablename FROM pg_catalog.pg_tables WHERE schemaname='public'",
	)
	if err != nil {
		return nil, err
	}

	var tables []string
	for rows.Next() {
		var table string
		err := rows.Scan(&table)
		if err != nil {
			return nil, err
		}

		tables = append(tables, table)
	}

	result := make(map[string]interface{})

	for _, table := range tables {
		rows, err := dbConn.Query("SELECT * FROM " + table)
		if err != nil {
			return nil, err
		}

		cols, err := rows.Columns()
		if err != nil {
			return nil, err
		}
		colCount := len(cols)

		var tableRows []map[string]interface{}
		for rows.Next() {
			values := make([]interface{}, colCount)
			valuePtrs := make([]interface{}, colCount)
			for i := range values {
				valuePtrs[i] = &values[i]
			}

			err := rows.Scan(valuePtrs...)
			if err != nil {
				return nil, err
			}

			tableData := make(map[string]interface{})
			for i, v := range values {
				// Cast byte slices to string to keep the
				// expected database contents in test code more
				// readable.
				if ar, ok := v.([]uint8); ok {
					v = string(ar)
				}
				tableData[cols[i]] = v
			}

			tableRows = append(tableRows, tableData)
		}

		result[table] = tableRows
	}

	return result, nil
}
