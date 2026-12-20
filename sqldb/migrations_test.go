package sqldb

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	pgx_migrate "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	sqlite_migrate "github.com/golang-migrate/migrate/v4/database/sqlite"
	"github.com/lightningnetwork/lnd/sqldb/sqlc"
	"github.com/stretchr/testify/require"
)

// makeMigrationTestDB is a type alias for a function that creates a new test
// database and returns the base database and a function that executes selected
// migrations.
type makeMigrationTestDB = func(*testing.T, uint) (*BaseDB,
	func(MigrationTarget) error)

// TestMigrations is a meta test runner that runs all migration tests.
func TestMigrations(t *testing.T) {
	sqliteTestDB := func(t *testing.T, version uint) (*BaseDB,
		func(MigrationTarget) error) {

		db := NewTestSqliteDBWithVersion(t, version)

		return db.BaseDB, db.ExecuteMigrations
	}

	postgresTestDB := func(t *testing.T, version uint) (*BaseDB,
		func(MigrationTarget) error) {

		pgFixture := NewTestPgFixture(t, DefaultPostgresFixtureLifetime)
		t.Cleanup(func() {
			pgFixture.TearDown(t)
		})

		db := NewTestPostgresDBWithVersion(
			t, pgFixture, version,
		)

		return db.BaseDB, db.ExecuteMigrations
	}

	tests := []struct {
		name string
		test func(*testing.T, makeMigrationTestDB)
	}{
		{
			name: "TestInvoiceExpiryMigration",
			test: testInvoiceExpiryMigration,
		},
		{
			name: "TestOfferKeyEpochMigration",
			test: testOfferKeyEpochMigration,
		},
	}

	for _, test := range tests {
		test := test

		t.Run(test.name+"_SQLite", func(t *testing.T) {
			test.test(t, sqliteTestDB)
		})

		t.Run(test.name+"_Postgres", func(t *testing.T) {
			test.test(t, postgresTestDB)
		})

	}
}

// TestInvoiceExpiryMigration tests that the migration from version 3 to 4
// correctly sets the expiry value of normal invoices to 86400 seconds and
// 2592000 seconds for AMP invoices.
func testInvoiceExpiryMigration(t *testing.T, makeDB makeMigrationTestDB) {
	t.Parallel()
	ctxb := t.Context()

	// Create a new database that already has the first version of the
	// native invoice schema.
	db, migrate := makeDB(t, 3)

	// Add a few invoices. For simplicity we reuse the payment hash as the
	// payment address and payment request hash instead of setting them to
	// NULL (to not run into uniqueness constraints). Note that SQLC
	// currently doesn't support nullable blob fields porperly. A workaround
	// is in progress: https://github.com/sqlc-dev/sqlc/issues/3149

	// Add an invoice where is_amp will be set to false.
	hash1 := []byte{1, 2, 3}
	_, err := db.InsertInvoice(ctxb, sqlc.InsertInvoiceParams{
		Hash:               hash1,
		PaymentAddr:        hash1,
		PaymentRequestHash: hash1,
		Expiry:             -123,
		IsAmp:              false,
	})
	require.NoError(t, err)

	// Add an invoice where is_amp will be set to false.
	hash2 := []byte{4, 5, 6}
	_, err = db.InsertInvoice(ctxb, sqlc.InsertInvoiceParams{
		Hash:               hash2,
		PaymentAddr:        hash2,
		PaymentRequestHash: hash2,
		Expiry:             -456,
		IsAmp:              true,
	})
	require.NoError(t, err)

	// Now, we'll attempt to execute the migration that will fix the expiry
	// values by inserting 86400 seconds for non AMP and 2592000 seconds for
	// AMP invoices.
	err = migrate(TargetVersion(4))

	invoices, err := db.FilterInvoicesByAddIndex(
		ctxb, sqlc.FilterInvoicesByAddIndexParams{
			AddIndexGet: 1,
			NumLimit:    100,
		},
	)

	const (
		// 1 day in seconds.
		expiry = int32(86400)
		// 30 days in seconds.
		expiryAMP = int32(2592000)
	)

	expected := []sqlc.Invoice{
		{
			ID:                 1,
			Hash:               hash1,
			PaymentAddr:        hash1,
			PaymentRequestHash: hash1,
			Expiry:             expiry,
		},
		{
			ID:                 2,
			Hash:               hash2,
			PaymentAddr:        hash2,
			PaymentRequestHash: hash2,
			Expiry:             expiryAMP,
			IsAmp:              true,
		},
	}

	for i := range invoices {
		// Override the timestamp location as the sql driver will scan
		// the timestamp with no location and we can't create such
		// timestamps in Golang using the standard time package.
		invoices[i].CreatedAt = invoices[i].CreatedAt.UTC()

		// Override the preimage as depending on the driver it is either
		// scanned as nil or an empty byte slice.
		require.Len(t, invoices[i].Preimage, 0)
		invoices[i].Preimage = nil
	}

	require.NoError(t, err)
	require.Equal(t, expected, invoices)
}

// testOfferKeyEpochMigration tests that the migration from version 18 to 19
// gives every existing offer key epoch 0, that a new offer stores its key
// epoch, and that running the migrations again changes nothing.
func testOfferKeyEpochMigration(t *testing.T, makeDB makeMigrationTestDB) {
	t.Parallel()
	ctx := t.Context()

	// Create a database with the offers table before the key epoch.
	db, migrate := makeDB(t, 18)

	// Store two offers with the schema of version 18. The generated
	// query already names key_epoch, so write the rows directly.
	createdAt := time.Unix(1_700_000_000, 0).UTC()
	oldHashes := [][]byte{
		bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32),
	}
	for i, hash := range oldHashes {
		_, err := db.ExecContext(
			ctx, `INSERT INTO offers (hash, encoded, is_disabled,
			created_at) VALUES ($1, $2, $3, $4)`,
			hash, fmt.Sprintf("lno1old%d", i), i == 1, createdAt,
		)
		require.NoError(t, err)
	}

	require.NoError(t, migrate(TargetVersion(19)))

	// The existing offers keep every field and get key epoch 0.
	for i, hash := range oldHashes {
		offer, err := db.GetOfferByHash(ctx, hash)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("lno1old%d", i), offer.Encoded)
		require.Equal(t, i == 1, offer.IsDisabled)
		require.Equal(t, createdAt, offer.CreatedAt.UTC())
		require.Zero(t, offer.KeyEpoch)
	}

	// A new offer stores its key epoch.
	newHash := bytes.Repeat([]byte{3}, 32)
	_, err := db.InsertOffer(ctx, sqlc.InsertOfferParams{
		Hash:      newHash,
		Encoded:   "lno1new",
		CreatedAt: createdAt,
		KeyEpoch:  1,
	})
	require.NoError(t, err)

	// Running the migrations again is a no-op.
	require.NoError(t, migrate(TargetVersion(19)))
	require.NoError(t, migrate(TargetLatest))

	rows, err := db.ListOffers(ctx, sqlc.ListOffersParams{
		IDCursor: 0,
		NumLimit: 10,
	})
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.Equal(t, []int64{0, 0, 1}, []int64{
		rows[0].KeyEpoch, rows[1].KeyEpoch, rows[2].KeyEpoch,
	})
}

// TestCustomMigration tests that a custom in-code migrations are correctly
// executed during the migration process.
func TestCustomMigration(t *testing.T) {
	var customMigrationLog []string

	logMigration := func(name string) {
		customMigrationLog = append(customMigrationLog, name)
	}

	// Some migrations to use for both the failure and success tests. Note
	// that the migrations are not in order to test that they are executed
	// in the correct order.
	migrations := []MigrationConfig{
		{
			Name:          "1",
			Version:       1,
			SchemaVersion: 1,
			MigrationFn: func(*sqlc.Queries) error {
				logMigration("1")

				return nil
			},
		},
		{
			Name:          "2",
			Version:       2,
			SchemaVersion: 1,
			MigrationFn: func(*sqlc.Queries) error {
				logMigration("2")

				return nil
			},
		},
		{
			Name:          "3",
			Version:       3,
			SchemaVersion: 2,
			MigrationFn: func(*sqlc.Queries) error {
				logMigration("3")

				return nil
			},
		},
	}

	tests := []struct {
		name                  string
		migrations            []MigrationConfig
		expectedSuccess       bool
		expectedMigrationLog  []string
		expectedSchemaVersion int
		expectedVersion       int
	}{
		{
			name:                  "success",
			migrations:            migrations,
			expectedSuccess:       true,
			expectedMigrationLog:  []string{"1", "2", "3"},
			expectedSchemaVersion: 2,
			expectedVersion:       3,
		},
		{
			name: "unordered migrations",
			migrations: append([]MigrationConfig{
				{
					Name:          "4",
					Version:       4,
					SchemaVersion: 3,
					MigrationFn: func(*sqlc.Queries) error {
						logMigration("4")

						return nil
					},
				},
			}, migrations...),
			expectedSuccess:       false,
			expectedMigrationLog:  nil,
			expectedSchemaVersion: 0,
		},
		{
			name: "failure of migration 4",
			migrations: append(migrations, MigrationConfig{
				Name:          "4",
				Version:       4,
				SchemaVersion: 3,
				MigrationFn: func(*sqlc.Queries) error {
					return fmt.Errorf("migration 4 failed")
				},
			}),
			expectedSuccess:      false,
			expectedMigrationLog: []string{"1", "2", "3"},
			// Since schema migration is a separate step we expect
			// that migrating up to 3 succeeded.
			expectedSchemaVersion: 3,
			// We still remain on version 3 though.
			expectedVersion: 3,
		},
		{
			name: "success of migration 4",
			migrations: append(migrations, MigrationConfig{
				Name:          "4",
				Version:       4,
				SchemaVersion: 3,
				MigrationFn: func(*sqlc.Queries) error {
					logMigration("4")

					return nil
				},
			}),
			expectedSuccess:       true,
			expectedMigrationLog:  []string{"1", "2", "3", "4"},
			expectedSchemaVersion: 3,
			expectedVersion:       4,
		},
	}

	ctxb := t.Context()
	for _, test := range tests {
		// checkSchemaVersion checks the database schema version against
		// the expected version.
		getSchemaVersion := func(t *testing.T,
			driver database.Driver, dbName string) int {

			sqlMigrate, err := migrate.NewWithInstance(
				"migrations", nil, dbName, driver,
			)
			require.NoError(t, err)

			version, _, err := sqlMigrate.Version()
			if !errors.Is(err, migrate.ErrNilVersion) {
				require.NoError(t, err)
			}

			return int(version)
		}

		t.Run("SQLite "+test.name, func(t *testing.T) {
			customMigrationLog = nil

			// First instantiate the database and run the migrations
			// including the custom migrations.
			t.Logf("Creating new SQLite DB for testing migrations")

			dbFileName := filepath.Join(t.TempDir(), "tmp.db")
			var (
				db  *SqliteStore
				err error
			)

			// Run the migration 3 times to test that the migrations
			// are idempotent.
			for range 3 {
				db, err = NewSqliteStore(&SqliteConfig{
					SkipMigrations: false,
				}, dbFileName)
				require.NoError(t, err)

				dbToCleanup := db.DB
				t.Cleanup(func() {
					require.NoError(
						t, dbToCleanup.Close(),
					)
				})

				err = db.ApplyAllMigrations(
					ctxb, test.migrations,
				)
				if test.expectedSuccess {
					require.NoError(t, err)
				} else {
					require.Error(t, err)

					// Also repoen the DB without migrations
					// so we can read versions.
					db, err = NewSqliteStore(&SqliteConfig{
						SkipMigrations: true,
					}, dbFileName)
					require.NoError(t, err)
				}

				require.Equal(t,
					test.expectedMigrationLog,
					customMigrationLog,
				)

				// Create the migration executor to be able to
				// query the current schema version.
				driver, err := sqlite_migrate.WithInstance(
					db.DB, &sqlite_migrate.Config{},
				)
				require.NoError(t, err)

				require.Equal(
					t, test.expectedSchemaVersion,
					getSchemaVersion(t, driver, ""),
				)

				// Check the migraton version in the database.
				version, err := db.GetDatabaseVersion(ctxb)
				if test.expectedSchemaVersion != 0 {
					require.NoError(t, err)
				} else {
					require.Equal(t, sql.ErrNoRows, err)
				}

				require.Equal(
					t, test.expectedVersion, int(version),
				)
			}
		})

		t.Run("Postgres "+test.name, func(t *testing.T) {
			customMigrationLog = nil

			// First create a temporary Postgres database to run
			// the migrations on.
			fixture := NewTestPgFixture(
				t, DefaultPostgresFixtureLifetime,
			)
			t.Cleanup(func() {
				fixture.TearDown(t)
			})

			// Create a fresh Postgres database with cleanup wired
			// for external clusters before running migrations.
			dbName := fixture.createEmptyDB(t)
			t.Logf("Creating new Postgres DB '%s' for testing "+
				"migrations", dbName)

			cfg := fixture.GetConfig(dbName)
			var (
				db  *PostgresStore
				err error
			)

			// Run the migration 3 times to test that the migrations
			// are idempotent.
			for range 3 {
				cfg.SkipMigrations = false
				db, err = NewPostgresStore(cfg)
				require.NoError(t, err)

				err = db.ApplyAllMigrations(
					ctxb, test.migrations,
				)
				if test.expectedSuccess {
					require.NoError(t, err)
				} else {
					require.Error(t, err)

					// Also repoen the DB without migrations
					// so we can read versions.
					cfg.SkipMigrations = true
					db, err = NewPostgresStore(cfg)
					require.NoError(t, err)
				}

				require.Equal(t,
					test.expectedMigrationLog,
					customMigrationLog,
				)

				// Create the migration executor to be able to
				// query the current version.
				driver, err := pgx_migrate.WithInstance(
					db.DB, &pgx_migrate.Config{},
				)
				require.NoError(t, err)

				require.Equal(
					t, test.expectedSchemaVersion,
					getSchemaVersion(t, driver, ""),
				)

				// Check the migraton version in the database.
				version, err := db.GetDatabaseVersion(ctxb)
				if test.expectedSchemaVersion != 0 {
					require.NoError(t, err)
				} else {
					require.Equal(t, sql.ErrNoRows, err)
				}

				require.Equal(
					t, test.expectedVersion, int(version),
				)
			}
		})
	}
}

// TestMigrationBug19RC1 tests a bug that was present in the migration code
// at the v0.19.0-rc1 release.
// The bug was fixed in: https://github.com/lightningnetwork/lnd/pull/9647
// NOTE: This test may be removed once the final version of 0.19.0 is released.
func TestMigrationSucceedsAfterDirtyStateMigrationFailure19RC1(t *testing.T) {
	// setMigrationTrackerVersion is a helper function that
	// updates the migration tracker table to a specific version that
	// simulates the conditions of the bug.
	setMigrationTrackerVersion := func(t *testing.T, db *BaseDB) {
		_, err := db.Exec(`
	        DELETE FROM migration_tracker;
		INSERT INTO migration_tracker (version, migration_time)
			VALUES (2, CURRENT_TIMESTAMP);
	        `)
		require.NoError(t, err)
	}

	const (
		maxSchemaVersionBefore19RC1 = 4
		failingSchemaVersion        = 3
	)

	ctxb := t.Context()
	migrations := GetMigrations()
	migrations = migrations[:maxSchemaVersionBefore19RC1]
	lastMigration := migrations[len(migrations)-1]

	// Make sure that the last migration is the one we expect.
	require.Equal(
		t, maxSchemaVersionBefore19RC1, lastMigration.SchemaVersion,
	)

	t.Run("SQLite", func(t *testing.T) {
		// First instantiate the database and run the migrations
		// including the custom migrations.
		t.Logf("Creating new SQLite DB for testing migrations")

		dbFileName := filepath.Join(t.TempDir(), "tmp.db")
		var (
			db  *SqliteStore
			err error
		)

		db, err = NewSqliteStore(&SqliteConfig{
			SkipMigrations: false,
		}, dbFileName)
		require.NoError(t, err)

		dbToCleanup := db.DB
		t.Cleanup(func() {
			require.NoError(t, dbToCleanup.Close())
		})

		require.NoError(t, db.ApplyAllMigrations(ctxb, migrations))

		version, dirty, err := db.GetSchemaVersion()
		require.NoError(t, err)

		// Now reset the schema version to 0 and make sure that
		// we can apply the migrations again.
		require.Equal(t, lastMigration.SchemaVersion, version)
		require.False(t, dirty)

		// Set the schema version to the failing version and
		// make the version dirty which essentially tells
		// golang-migrate that the migration failed.
		require.NoError(
			t, db.SetSchemaVersion(failingSchemaVersion, true),
		)

		// Set the migration tracker to the failing version.
		setMigrationTrackerVersion(t, db.BaseDB)

		// Close the DB so we can reopen it and apply the
		// migrations again.
		db.DB.Close()

		db, err = NewSqliteStore(&SqliteConfig{
			SkipMigrations: false,
		}, dbFileName)
		require.NoError(t, err)

		dbToCleanup2 := db.DB
		t.Cleanup(func() {
			require.NoError(t, dbToCleanup2.Close())
		})

		require.NoError(t, db.ApplyAllMigrations(ctxb, migrations))

		version, dirty, err = db.GetSchemaVersion()
		require.NoError(t, err)
		require.Equal(t, lastMigration.SchemaVersion, version)
		require.False(t, dirty)
	})

	t.Run("Postgres", func(t *testing.T) {
		// First create a temporary Postgres database to run
		// the migrations on.
		fixture := NewTestPgFixture(
			t, DefaultPostgresFixtureLifetime,
		)
		t.Cleanup(func() {
			fixture.TearDown(t)
		})

		// Create a fresh Postgres database with cleanup wired for
		// external clusters before running migrations.
		dbName := fixture.createEmptyDB(t)
		t.Logf("Creating new Postgres DB '%s' for testing "+
			"migrations", dbName)

		cfg := fixture.GetConfig(dbName)
		var (
			db  *PostgresStore
			err error
		)

		cfg.SkipMigrations = false
		db, err = NewPostgresStore(cfg)
		require.NoError(t, err)

		require.NoError(t, db.ApplyAllMigrations(ctxb, migrations))

		version, dirty, err := db.GetSchemaVersion()
		require.NoError(t, err)

		// Now reset the schema version to 0 and make sure that
		// we can apply the migrations again.
		require.Equal(t, lastMigration.SchemaVersion, version)
		require.False(t, dirty)

		// Set the schema version to the failing version and
		// make the version dirty which essentially tells
		// golang-migrate that the migration failed.
		require.NoError(
			t, db.SetSchemaVersion(failingSchemaVersion, true),
		)

		// Set the migration tracker to the failing version.
		setMigrationTrackerVersion(t, db.BaseDB)

		// Close the DB so we can reopen it and apply the
		// migrations again.
		db.DB.Close()

		db, err = NewPostgresStore(cfg)
		require.NoError(t, err)

		dbToCleanup2 := db.DB
		t.Cleanup(func() {
			require.NoError(t, dbToCleanup2.Close())
		})

		require.NoError(t, db.ApplyAllMigrations(ctxb, migrations))

		version, dirty, err = db.GetSchemaVersion()
		require.NoError(t, err)
		require.Equal(t, lastMigration.SchemaVersion, version)
		require.False(t, dirty)
	})
}

// TestMigrationConfigConsistency verifies that the migration configuration in
// migrationConfig is consistent with the actual SQL schema files embedded in
// the binary. This catches version collisions (e.g. two migrations claiming
// the same schema version) and missing schema files.
func TestMigrationConfigConsistency(t *testing.T) {
	t.Parallel()

	migrations := GetMigrations()
	require.NotEmpty(t, migrations)

	// Build a set of schema versions that have actual .up.sql files in
	// the embedded filesystem.
	embeddedFiles, err := sqlSchemas.ReadDir("sqlc/migrations")
	require.NoError(t, err)

	fileSchemaVersions := make(map[int]string)
	for _, f := range embeddedFiles {
		if f.IsDir() {
			continue
		}

		var version int
		_, err := fmt.Sscanf(f.Name(), "%06d_", &version)
		require.NoError(t, err, "schema migration file %q is "+
			"missing a valid numeric prefix (expected "+
			"format: 000XXX_name.up.sql)", f.Name())

		// Enforce the 6-digit zero-padded naming convention
		// for consistent directory listing order.
		expectedPrefix := fmt.Sprintf("%06d_", version)
		require.True(t,
			len(f.Name()) > len(expectedPrefix) &&
				strings.HasPrefix(f.Name(), expectedPrefix),
			"schema migration file %q should use 6-digit "+
				"zero-padded prefix %q", f.Name(),
			expectedPrefix)

		// Verify no two files share the same numeric prefix.
		if existing, ok := fileSchemaVersions[version]; ok {
			t.Fatalf("duplicate schema file version %06d: "+
				"%q and %q", version, existing, f.Name())
		}

		fileSchemaVersions[version] = f.Name()
	}

	// Track seen versions to detect duplicates.
	seenVersions := make(map[int]string)
	seenSchemaVersions := make(map[int]string)

	for i, m := range migrations {
		// 1. Verify no duplicate global versions.
		if existing, ok := seenVersions[m.Version]; ok {
			t.Fatalf("duplicate global version %d: %q and %q",
				m.Version, existing, m.Name)
		}
		seenVersions[m.Version] = m.Name

		// 2. For schema migrations (those that advance the schema
		//    version), verify a corresponding .up.sql file exists
		//    and no two config entries claim the same schema version
		//    with different file prefixes.
		prevSchema := 0
		if i > 0 {
			prevSchema = migrations[i-1].SchemaVersion
		}

		require.GreaterOrEqual(t, m.SchemaVersion, prevSchema,
			"migration %q regresses schema version from %d to %d",
			m.Name, prevSchema, m.SchemaVersion)

		// A migration advances the schema if its SchemaVersion is
		// higher than the previous migration's SchemaVersion.
		if m.SchemaVersion > prevSchema {
			fileName, hasFile := fileSchemaVersions[m.SchemaVersion]
			require.True(t, hasFile,
				"migration %q (version %d) declares "+
					"SchemaVersion=%d but no %06d_*.up.sql"+
					" file exists in the embedded FS",
				m.Name, m.Version, m.SchemaVersion,
				m.SchemaVersion)
			require.Equal(t,
				strings.TrimSuffix(fileName, ".up.sql"),
				m.Name, "migration %q (version %d) has "+
					"SchemaVersion=%d but its name does "+
					"not match embedded file %q",
				m.Name, m.Version, m.SchemaVersion, fileName)

			existing, ok := seenSchemaVersions[m.SchemaVersion]
			if ok {
				t.Fatalf("duplicate schema version %d: "+
					"%q and %q", m.SchemaVersion,
					existing, m.Name)
			}
			seenSchemaVersions[m.SchemaVersion] = m.Name
		}
	}

	// 3. Verify versions are sequential starting from 1.
	for i, m := range migrations {
		require.Equal(t, i+1, m.Version,
			"migration %q has version %d but expected %d "+
				"(migrations must be sequential)",
			m.Name, m.Version, i+1)
	}
}

// TestReleaseMigrationsHaveBolt12Tables verifies that the BOLT 12 migrations
// keep the versions that existing databases record. Every build then applies
// them under the same versions, and a database stays valid.
func TestReleaseMigrationsHaveBolt12Tables(t *testing.T) {
	t.Parallel()

	got := make(map[string]MigrationConfig)
	for _, m := range GetMigrations() {
		got[m.Name] = m
	}

	// The BOLT 12 migrations follow the last earlier release migration,
	// which has version 19 and schema version 16.
	for _, want := range []MigrationConfig{
		{
			Name:          "000017_offers",
			Version:       20,
			SchemaVersion: 17,
		},
		{
			Name:          "000018_bolt12_invoices",
			Version:       21,
			SchemaVersion: 18,
		},
		{
			Name:          "000019_offer_key_epoch",
			Version:       22,
			SchemaVersion: 19,
		},
	} {
		m := got[want.Name]
		require.Equal(t, want.Version, m.Version, want.Name)
		require.Equal(t, want.SchemaVersion, m.SchemaVersion, want.Name)
	}
}

// TestAMPRowKeyMigrationVersion verifies that the AMP row key code migration
// keeps its version, which lnd uses to attach its migration function, and that
// it does not change the schema.
func TestAMPRowKeyMigrationVersion(t *testing.T) {
	t.Parallel()

	var found bool
	for _, m := range GetMigrations() {
		if m.Name != "amp_invoice_row_key" {
			continue
		}

		found = true
		require.Equal(t, 23, m.Version)
		require.Equal(t, 19, m.SchemaVersion)
		require.Nil(t, m.MigrationFn)
	}
	require.True(t, found)
}

// TestApplyMigrationsDowngradeTrackerVersionError verifies that
// ApplyAllMigrations fails fast with ErrMigrationDowngrade when the
// migration_tracker version exceeds the latest known migration version.
func TestApplyMigrationsDowngradeTrackerVersionError(t *testing.T) {
	t.Parallel()

	ctxb := t.Context()
	migrations := GetMigrations()
	latestVersion := migrations[len(migrations)-1].Version

	runSubtest := func(t *testing.T, store DB, insertTrackerSQL string) {
		// Arrange: migrate the database to the latest known version,
		// then insert a higher version into migration_tracker to
		// simulate a database written by a newer binary.
		require.NoError(t, store.ApplyAllMigrations(ctxb, migrations))

		_, err := store.GetBaseDB().ExecContext(
			ctxb, insertTrackerSQL, latestVersion+1,
		)
		require.NoError(t, err)

		// Act: run ApplyAllMigrations with the current binary's
		// migration list.
		err = store.ApplyAllMigrations(ctxb, migrations)

		// Assert: downgrade guard rejects the newer tracker version.
		require.ErrorIs(t, err, ErrMigrationDowngrade)
	}

	t.Run("SQLite", func(t *testing.T) {
		dbFile := filepath.Join(t.TempDir(), "downgrade_tracker.sqlite")
		store, err := NewSqliteStore(&SqliteConfig{
			SkipMigrations: false,
		}, dbFile)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, store.DB.Close())
		})

		runSubtest(
			t, store,
			"INSERT INTO migration_tracker "+
				"(version, migration_time) "+
				"VALUES (?, CURRENT_TIMESTAMP)",
		)
	})

	t.Run("Postgres", func(t *testing.T) {
		fixture := NewTestPgFixture(
			t, DefaultPostgresFixtureLifetime,
		)
		t.Cleanup(func() {
			fixture.TearDown(t)
		})

		dbName := fixture.createEmptyDB(t)
		cfg := fixture.GetConfig(dbName)
		cfg.SkipMigrations = false
		store, err := NewPostgresStore(cfg)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, store.DB.Close())
		})

		runSubtest(
			t, store,
			"INSERT INTO migration_tracker "+
				"(version, migration_time) "+
				"VALUES ($1, NOW())",
		)
	})
}

// TestApplyMigrationsDowngradeSchemaVersionError verifies that
// ApplyAllMigrations fails fast with ErrMigrationDowngrade when the
// golang-migrate schema version exceeds the latest known schema version even if
// migration_tracker is not ahead. The tracker starts one migration behind the
// latest version so that the migration loop would run, which proves that the
// guard rejects the database before any migration is applied.
func TestApplyMigrationsDowngradeSchemaVersionError(t *testing.T) {
	t.Parallel()

	ctxb := t.Context()
	migrations := GetMigrations()
	var latestSchemaVersion int
	for _, m := range migrations {
		if m.SchemaVersion > latestSchemaVersion {
			latestSchemaVersion = m.SchemaVersion
		}
	}

	runSubtest := func(t *testing.T, store DB,
		setSchemaVersion func(int, bool) error) {

		// Arrange: migrate to all but the latest migration, then bump
		// the golang-migrate schema version above latestSchemaVersion
		// while leaving migration_tracker one version behind.
		prevMigrations := migrations[:len(migrations)-1]
		prevVersion := prevMigrations[len(prevMigrations)-1].Version
		require.NoError(
			t, store.ApplyAllMigrations(ctxb, prevMigrations),
		)
		require.NoError(
			t, setSchemaVersion(latestSchemaVersion+1, false),
		)

		// Act: run ApplyAllMigrations with the current binary's
		// migration list.
		err := store.ApplyAllMigrations(ctxb, migrations)

		// Assert: downgrade guard rejects the newer schema version
		// before the pending latest migration is applied.
		require.ErrorIs(t, err, ErrMigrationDowngrade)

		version, err := store.GetBaseDB().GetDatabaseVersion(ctxb)
		require.NoError(t, err)
		require.EqualValues(t, prevVersion, version)
	}

	t.Run("SQLite", func(t *testing.T) {
		dbFile := filepath.Join(t.TempDir(), "downgrade_schema.sqlite")
		store, err := NewSqliteStore(&SqliteConfig{
			SkipMigrations: false,
		}, dbFile)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, store.DB.Close())
		})

		runSubtest(t, store, store.SetSchemaVersion)
	})

	t.Run("Postgres", func(t *testing.T) {
		fixture := NewTestPgFixture(
			t, DefaultPostgresFixtureLifetime,
		)
		t.Cleanup(func() {
			fixture.TearDown(t)
		})

		dbName := fixture.createEmptyDB(t)
		cfg := fixture.GetConfig(dbName)
		cfg.SkipMigrations = false
		store, err := NewPostgresStore(cfg)
		require.NoError(t, err)
		t.Cleanup(func() {
			require.NoError(t, store.DB.Close())
		})

		runSubtest(t, store, store.SetSchemaVersion)
	})
}
