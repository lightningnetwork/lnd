//go:build test_db_postgres && !js && !(windows && (arm || 386)) && !(linux && (ppc64 || mips || mipsle || mips64)) && !(netbsd || openbsd)

package sqldb

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5"
	"github.com/ory/dockertest/v3"
	"github.com/ory/dockertest/v3/docker"
	"github.com/stretchr/testify/require"
)

const (
	testPgUser   = "test"
	testPgPass   = "test"
	testPgDBName = "test"
	PostgresTag  = "11"
)

// testPostgresDSNEnv configures a shared external Postgres server for tests.
const testPostgresDSNEnv = "LND_TEST_POSTGRES_DSN"

var (
	// sharedExternalPgMu guards lazy setup of the shared external fixture.
	sharedExternalPgMu  sync.Mutex
	sharedExternalPg    *TestPgFixture
	sharedExternalPgDSN string

	// schemaHashOnce memoizes the hash of embedded schemas and migrations.
	schemaHashOnce      sync.Once
	cachedSchemaHash    string
	cachedSchemaHashErr error
)

// TestPgFixture is a test fixture that starts a Postgres 11 instance in a
// docker container or reuses an external Postgres server configured via
// LND_TEST_POSTGRES_DSN.
type TestPgFixture struct {
	db       *sql.DB
	pool     *dockertest.Pool
	resource *dockertest.Resource

	// baseURL is the parsed admin URL used to derive per-test DSNs.
	baseURL *url.URL

	// adminDB is the maintenance database used for advisory locks.
	adminDB string

	// adminUser is the effective role owning databases created here.
	adminUser string

	// external is true when reusing an external Postgres server.
	external bool
}

// newExternalPgFixture returns a cached TestPgFixture connected to an external
// Postgres server so tests share one admin pool without spawning containers.
func newExternalPgFixture(dsn string) (*TestPgFixture, error) {
	sharedExternalPgMu.Lock()
	defer sharedExternalPgMu.Unlock()

	if sharedExternalPg != nil && sharedExternalPgDSN == dsn {
		return sharedExternalPg, nil
	}

	parsedURL, err := url.Parse(dsn)
	if err != nil || parsedURL.Host == "" {
		return nil, errors.New("invalid external postgres DSN")
	}

	testDB, err := sql.Open("pgx", dsn)
	if err != nil {
		return nil, err
	}
	var adminDB, adminUser string
	if err := testDB.QueryRow(
		"SELECT current_database(), current_user",
	).Scan(&adminDB, &adminUser); err != nil {
		_ = testDB.Close()
		return nil, err
	}

	sharedExternalPg = &TestPgFixture{
		db:        testDB,
		baseURL:   parsedURL,
		adminDB:   adminDB,
		adminUser: adminUser,
		external:  true,
	}
	sharedExternalPgDSN = dsn

	return sharedExternalPg, nil
}

// NewTestPgFixture starts a Docker Postgres 11 container that expires after
// expiry, or reuses a caller-owned server when LND_TEST_POSTGRES_DSN is set
// (ignoring expiry; the configured role must be allowed to create/drop DBs).
func NewTestPgFixture(t testing.TB, expiry time.Duration) *TestPgFixture {
	if dsn := os.Getenv(testPostgresDSNEnv); dsn != "" {
		fixture, err := newExternalPgFixture(dsn)
		require.NoError(t, err, "Could not connect to postgres")

		return fixture
	}

	// Use a sensible default on Windows (tcp/http) and linux/osx (socket)
	// by specifying an empty endpoint.
	pool, err := dockertest.NewPool("")
	require.NoError(t, err, "Could not connect to docker")

	// Pulls an image, creates a container based on it and runs it.
	resource, err := pool.RunWithOptions(&dockertest.RunOptions{
		Repository: "postgres",
		Tag:        PostgresTag,
		Env: []string{
			fmt.Sprintf("POSTGRES_USER=%v", testPgUser),
			fmt.Sprintf("POSTGRES_PASSWORD=%v", testPgPass),
			fmt.Sprintf("POSTGRES_DB=%v", testPgDBName),
			"listen_addresses='*'",
		},
		Cmd: []string{
			"postgres",
			"-c", "log_destination=stderr",
			"-c", "max_connections=5000",
			"-c", "fsync=off",
			"-c", "synchronous_commit=off",
			"-c", "full_page_writes=off",
			"-c", "wal_level=minimal",
			"-c", "max_wal_senders=0",
		},
	}, func(config *docker.HostConfig) {
		// Set AutoRemove to true so that stopped container goes away
		// by itself.
		config.AutoRemove = true
		config.RestartPolicy = docker.RestartPolicy{Name: "no"}

		// Mount Postgres data on tmpfs so ephemeral test databases
		// stay in memory instead of paying overlay disk overhead.
		config.Tmpfs = map[string]string{
			"/var/lib/postgresql/data": "rw,noexec,nosuid",
		}
	})
	require.NoError(t, err, "Could not start resource")

	hostAndPort := resource.GetHostPort("5432/tcp")
	fixture := &TestPgFixture{
		baseURL: &url.URL{
			Scheme:   "postgres",
			User:     url.UserPassword(testPgUser, testPgPass),
			Host:     hostAndPort,
			Path:     "/" + testPgDBName,
			RawQuery: "sslmode=disable",
		},
		adminDB:   testPgDBName,
		adminUser: testPgUser,
	}
	databaseURL := fixture.GetConfig(testPgDBName).Dsn
	log.Infof("Connecting to Postgres fixture: %v\n", databaseURL)

	// Tell docker to hard kill the container in "expiry" seconds.
	require.NoError(t, resource.Expire(uint(expiry.Seconds())))

	// Exponential backoff-retry, because the application in the container
	// might not be ready to accept connections yet.
	pool.MaxWait = 120 * time.Second

	var testDB *sql.DB
	err = pool.Retry(func() error {
		testDB, err = sql.Open("pgx", databaseURL)
		if err != nil {
			return err
		}

		return testDB.Ping()
	})
	require.NoError(t, err, "Could not connect to docker")

	// Now fill in the rest of the fixture.
	fixture.db = testDB
	fixture.pool = pool
	fixture.resource = resource

	return fixture
}

// stripDBQueryParams filters pgx database-selector query pairs directly on the
// raw query string so unrelated RFC 3986 percent-escapes (such as %20) are not
// re-encoded as '+' by url.Values.Encode.
func stripDBQueryParams(rawQuery string) string {
	parts := strings.Split(rawQuery, "&")
	kept := parts[:0]
	for _, part := range parts {
		key, _, _ := strings.Cut(part, "=")
		k, err := url.PathUnescape(key)
		if err == nil && (k == "dbname" || k == "database") {
			continue
		}
		kept = append(kept, part)
	}

	return strings.Join(kept, "&")
}

// GetConfig returns the full config of the Postgres node.
func (f *TestPgFixture) GetConfig(dbName string) *PostgresConfig {
	u := *f.baseURL
	u.Path = "/" + dbName
	if u.RawQuery != "" {
		u.RawQuery = stripDBQueryParams(u.RawQuery)
	}

	return &PostgresConfig{Dsn: u.String()}
}

// TearDown stops the Docker container, or does nothing for external servers
// whose lifecycle is managed by the caller.
func (f *TestPgFixture) TearDown(t testing.TB) {
	if f.external {
		return
	}

	err := f.pool.Purge(f.resource)
	require.NoError(t, err, "Could not purge resource")
}

// randomDBName generates a random database name.
func randomDBName() string {
	randBytes := make([]byte, 8)
	_, _ = rand.Read(randBytes)

	return "test_" + hex.EncodeToString(randBytes)
}

// terminateDBBackends disconnects other sessions on dbName and waits until
// pg_stat_activity reports zero active backends (Postgres 11 lacks FORCE).
func (f *TestPgFixture) terminateDBBackends(ctx context.Context,
	dbName string) error {

	const query = "SELECT count(*) FROM (" +
		"SELECT pg_terminate_backend(pid) FROM pg_stat_activity " +
		"WHERE datname = $1 AND pid <> pg_backend_pid()" +
		") AS terminated"

	deadline := time.Now().Add(5 * time.Second)
	for {
		var active int
		if err := f.db.QueryRowContext(
			ctx, query, dbName,
		).Scan(&active); err != nil {
			return err
		}
		if active == 0 {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("database %s still has %d backends",
				dbName, active)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// dropTestDB disconnects active sessions and removes a temporary database so
// shared external Postgres servers do not accumulate databases on tmpfs.
func (f *TestPgFixture) dropTestDB(dbName string) error {
	ctx := context.Background()
	if err := f.terminateDBBackends(ctx, dbName); err != nil {
		return err
	}

	dropSQL := fmt.Sprintf("DROP DATABASE IF EXISTS %s", dbName)
	_, err := f.db.ExecContext(ctx, dropSQL)

	return err
}

// createEmptyDB creates an unmigrated random database and registers cleanup
// to drop it when running against an external Postgres server.
func (f *TestPgFixture) createEmptyDB(t testing.TB) string {
	t.Helper()

	dbName := randomDBName()
	createSQL := fmt.Sprintf("CREATE DATABASE %s", dbName)
	_, err := f.db.ExecContext(t.Context(), createSQL)
	require.NoError(t, err)

	if f.external {
		t.Cleanup(func() {
			require.NoError(t, f.dropTestDB(dbName))
		})
	}

	return dbName
}

// schemaMigrationsHash returns a deterministic hash of all embedded SQL schema
// files and registered migrations for the active build tags.
func schemaMigrationsHash() (string, error) {
	schemaHashOnce.Do(func() {
		h := sha256.New()
		cachedSchemaHashErr = fs.WalkDir(
			sqlSchemas, ".",
			func(p string, d fs.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				data, err := fs.ReadFile(sqlSchemas, p)
				if err != nil {
					return err
				}
				_, _ = fmt.Fprintf(h, "%s\x00%s\x00", p, data)

				return nil
			},
		)
		if cachedSchemaHashErr != nil {
			return
		}

		for _, m := range GetMigrations() {
			_, _ = fmt.Fprintf(
				h, "%d:%d:%s\x00",
				m.Version, m.SchemaVersion, m.Name,
			)
		}

		cachedSchemaHash = hex.EncodeToString(h.Sum(nil))
	})

	return cachedSchemaHash, cachedSchemaHashErr
}

// templateIdentity derives a deterministic template name and matching advisory
// lock key scoped to adminDB, adminUser, and the active migration set.
func templateIdentity(adminDB, adminUser string) (string, int64, error) {
	schemaHash, err := schemaMigrationsHash()
	if err != nil {
		return "", 0, err
	}

	sum := sha256.Sum256([]byte(
		adminDB + "\x00" + adminUser + "\x00" + schemaHash,
	))
	name := "lnd_tpl_" + hex.EncodeToString(sum[:8])
	lockID := int64(binary.BigEndian.Uint64(sum[:8]))

	return name, lockID, nil
}

// ensureTemplateDB creates and atomically publishes the migrated template DB
// when absent. Caller must hold the matching pg_advisory_lock on conn.
func (f *TestPgFixture) ensureTemplateDB(ctx context.Context, conn *sql.Conn,
	templateName string) error {

	var exists bool
	const existsQuery = "SELECT EXISTS(" +
		"SELECT 1 FROM pg_database WHERE datname = $1)"
	err := conn.QueryRowContext(ctx, existsQuery, templateName).Scan(
		&exists,
	)
	if err != nil || exists {
		return err
	}

	// Migrate a staging database and rename it into place only after all
	// migrations succeed so partial templates are never published.
	stagingName := randomDBName()
	if _, err := conn.ExecContext(
		ctx, fmt.Sprintf("CREATE DATABASE %s", stagingName),
	); err != nil {
		return err
	}

	published := false
	defer func() {
		if !published {
			_ = f.dropTestDB(stagingName)
		}
	}()

	store, err := NewPostgresStore(f.GetConfig(stagingName))
	if err != nil {
		return err
	}
	if err := store.ApplyAllMigrations(ctx, GetMigrations()); err != nil {
		_ = store.DB.Close()
		return err
	}
	if err := store.DB.Close(); err != nil {
		return err
	}
	if err := f.terminateDBBackends(ctx, stagingName); err != nil {
		return err
	}

	renameQuery := fmt.Sprintf(
		"ALTER DATABASE %s RENAME TO %s", stagingName, templateName,
	)
	if _, err := conn.ExecContext(ctx, renameQuery); err != nil {
		return err
	}
	published = true

	return nil
}

// createClonedDB clones a fresh database from the migrated template under a
// Postgres session advisory lock so concurrent processes never hit SQLSTATE
// 55006.
func (f *TestPgFixture) createClonedDB() (string, error) {
	templateName, lockID, err := templateIdentity(f.adminDB, f.adminUser)
	if err != nil {
		return "", err
	}

	// Use an independent background context so cancellation of one test
	// cannot interrupt template setup or leave an advisory lock held.
	ctx := context.Background()
	conn, err := f.db.Conn(ctx)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = conn.Close()
	}()

	if _, err := conn.ExecContext(
		ctx, "SELECT pg_advisory_lock($1)", lockID,
	); err != nil {
		return "", err
	}
	defer func() {
		_, _ = conn.ExecContext(
			ctx, "SELECT pg_advisory_unlock($1)", lockID,
		)
	}()

	if err := f.ensureTemplateDB(ctx, conn, templateName); err != nil {
		return "", err
	}

	dbName := randomDBName()
	cloneQuery := fmt.Sprintf(
		"CREATE DATABASE %s TEMPLATE %s", dbName, templateName,
	)
	if _, err := conn.ExecContext(ctx, cloneQuery); err != nil {
		return "", err
	}

	return dbName, nil
}

// NewTestPostgresDB is a helper function that creates a Postgres database for
// testing using the given fixture.
func NewTestPostgresDB(t testing.TB, fixture *TestPgFixture) *PostgresStore {
	t.Helper()

	dbName, err := fixture.createClonedDB()
	require.NoError(t, err)

	// Register database drop before closing the store so LIFO cleanup
	// closes connections first and still cleans up if NewPostgresStore
	// fails.
	if fixture.external {
		t.Cleanup(func() {
			require.NoError(t, fixture.dropTestDB(dbName))
		})
	}

	t.Logf("Creating new Postgres DB '%s' for testing", dbName)

	// Keep SkipMigrations false so explicit caller ApplyAllMigrations
	// calls still run, while omitting the redundant fixture migration pass.
	store, err := NewPostgresStore(fixture.GetConfig(dbName))
	require.NoError(t, err)

	t.Cleanup(func() {
		require.NoError(t, store.DB.Close())
	})

	return store
}

// NewTestPostgresDBWithVersion is a helper function that creates a Postgres
// database for testing and migrates it to the given version.
func NewTestPostgresDBWithVersion(t *testing.T, fixture *TestPgFixture,
	version uint) *PostgresStore {

	t.Helper()

	t.Logf("Creating new Postgres DB for testing, migrating to version %d",
		version)

	dbName := fixture.createEmptyDB(t)

	storeCfg := fixture.GetConfig(dbName)
	storeCfg.SkipMigrations = true
	store, err := NewPostgresStore(storeCfg)
	require.NoError(t, err)

	err = store.ExecuteMigrations(TargetVersion(version))
	require.NoError(t, err)

	t.Cleanup(func() {
		require.NoError(t, store.DB.Close())
	})

	return store
}
