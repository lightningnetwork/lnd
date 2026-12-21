package invoices_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/lightningnetwork/lnd/clock"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/record"
	"github.com/lightningnetwork/lnd/sqldb"
	"github.com/lightningnetwork/lnd/sqldb/sqlc"
	"github.com/stretchr/testify/require"
)

// ampRowKeyMigrationName is the name of the code migration that stores
// spontaneous AMP invoices under their row key.
const ampRowKeyMigrationName = "amp_invoice_row_key"

// ampRowKeyMigrationSeed holds the invoices that the AMP row key migration
// tests write to a store before the migration.
type ampRowKeyMigrationSeed struct {
	// oldAddr is a spontaneous AMP invoice under the hash of its first
	// HTLC, oldHash, with that HTLC held.
	oldAddr [32]byte
	oldHash lntypes.Hash

	// newAddr is a spontaneous AMP invoice already under its row key.
	newAddr [32]byte

	// rpcAddr is an AMP invoice with a payment request under rpcHash.
	rpcAddr [32]byte
	rpcHash lntypes.Hash

	// plainHash is an ordinary invoice.
	plainHash lntypes.Hash

	// blockedAddr is a spontaneous AMP invoice under blockedHash whose
	// row key another invoice already holds.
	blockedAddr [32]byte
	blockedHash lntypes.Hash
}

// seedAMPRowKeyMigration writes the invoices of the AMP row key migration
// tests to store.
func seedAMPRowKeyMigration(t *testing.T,
	store invpkg.InvoiceDB) ampRowKeyMigrationSeed {

	t.Helper()

	ctxb := t.Context()
	seed := ampRowKeyMigrationSeed{
		oldAddr:     [32]byte{0x11},
		oldHash:     lntypes.Hash{0x12},
		newAddr:     [32]byte{0x21},
		rpcAddr:     [32]byte{0x31},
		rpcHash:     lntypes.Hash{0x32},
		blockedAddr: [32]byte{0x51},
		blockedHash: lntypes.Hash{0x52},
	}

	add := func(inv *invpkg.Invoice, hash lntypes.Hash) {
		t.Helper()

		_, err := store.AddInvoice(ctxb, inv, hash)
		require.NoError(t, err)
	}

	add(spontaneousAMPInvoice(seed.oldAddr), seed.oldHash)

	setID := [32]byte{0x13}
	addHeldHtlc := func(*invpkg.Invoice) (*invpkg.InvoiceUpdateDesc,
		error) {

		return &invpkg.InvoiceUpdateDesc{
			UpdateType: invpkg.AddHTLCsUpdate,
			AddHtlcs: map[invpkg.CircuitKey]*invpkg.HtlcAcceptDesc{
				getCircuitKey(1): {
					AcceptHeight:  100,
					Amt:           testInvoiceAmount / 2,
					MppTotalAmt:   testInvoiceAmount,
					Expiry:        200,
					CustomRecords: map[uint64][]byte{},
					AMP: &invpkg.InvoiceHtlcAMPData{
						Record: *record.NewAMP(
							[32]byte{0x14},
							setID, 0,
						),
						Hash: seed.oldHash,
					},
				},
			},
		}, nil
	}
	_, err := store.UpdateInvoice(
		ctxb, invpkg.InvoiceRefByAddr(seed.oldAddr),
		(*invpkg.SetID)(&setID), addHeldHtlc,
	)
	require.NoError(t, err)

	add(
		spontaneousAMPInvoice(seed.newAddr),
		invpkg.AMPRowKey(seed.newAddr),
	)

	rpcAMP := spontaneousAMPInvoice(seed.rpcAddr)
	rpcAMP.PaymentRequest = []byte("lnbcrt1rpcamp")
	add(rpcAMP, seed.rpcHash)

	plain := newInvoice(t, false, false)
	plain.Terms.PaymentAddr = [32]byte{0x41}
	seed.plainHash = plain.Terms.PaymentPreimage.Hash()
	add(plain, seed.plainHash)

	// A hold invoice under the row key of blockedAddr. This needs a
	// SHA256 preimage in practice; the test writes it directly.
	holder := newInvoice(t, true, false)
	holder.Terms.PaymentAddr = [32]byte{0x53}
	add(holder, invpkg.AMPRowKey(seed.blockedAddr))
	add(spontaneousAMPInvoice(seed.blockedAddr), seed.blockedHash)

	return seed
}

// requireAMPRowKeyMigrated checks the hashes of the seeded invoices after the
// AMP row key migration, and that every invoice is unchanged otherwise.
func requireAMPRowKeyMigrated(t *testing.T, store invpkg.InvoiceDB,
	seed ampRowKeyMigrationSeed, before []invpkg.Invoice) {

	t.Helper()

	ctxb := t.Context()
	lookup := func(ref invpkg.InvoiceRef) (invpkg.Invoice, error) {
		return store.LookupInvoice(ctxb, ref)
	}
	byHash := invpkg.InvoiceRefByHash
	rowKey := invpkg.AMPRowKey

	// The old spontaneous AMP invoice moved to its row key and freed the
	// hash of its first HTLC.
	inv, err := lookup(byHash(rowKey(seed.oldAddr)))
	require.NoError(t, err)
	require.Equal(t, seed.oldAddr, inv.Terms.PaymentAddr)
	require.Len(t, inv.Htlcs, 1)
	_, err = lookup(byHash(seed.oldHash))
	require.ErrorIs(t, err, invpkg.ErrInvoiceNotFound)

	// The new one stays under its row key.
	inv, err = lookup(byHash(rowKey(seed.newAddr)))
	require.NoError(t, err)
	require.Equal(t, seed.newAddr, inv.Terms.PaymentAddr)

	// The RPC AMP invoice and the ordinary invoice keep their hashes.
	inv, err = lookup(byHash(seed.rpcHash))
	require.NoError(t, err)
	require.Equal(t, seed.rpcAddr, inv.Terms.PaymentAddr)
	_, err = lookup(byHash(rowKey(seed.rpcAddr)))
	require.ErrorIs(t, err, invpkg.ErrInvoiceNotFound)

	inv, err = lookup(byHash(seed.plainHash))
	require.NoError(t, err)
	require.False(t, inv.IsAMP())

	// The invoice whose row key is taken keeps its hash, and the holder
	// of the key keeps the key.
	inv, err = lookup(byHash(seed.blockedHash))
	require.NoError(t, err)
	require.Equal(t, seed.blockedAddr, inv.Terms.PaymentAddr)
	inv, err = lookup(byHash(rowKey(seed.blockedAddr)))
	require.NoError(t, err)
	require.False(t, inv.IsAMP())

	// Apart from the hash, no invoice changed.
	require.Equal(t, before, queryAllInvoices(t, store))
}

// queryAllInvoices returns every invoice of store in add index order.
func queryAllInvoices(t *testing.T,
	store invpkg.InvoiceDB) []invpkg.Invoice {

	t.Helper()

	res, err := store.QueryInvoices(t.Context(), invpkg.InvoiceQuery{
		NumMaxInvoices: 100,
	})
	require.NoError(t, err)

	for i := range res.Invoices {
		invpkg.OverrideInvoiceTimeZone(&res.Invoices[i])
	}

	return res.Invoices
}

// newSQLInvoiceStore returns an invoice store and a generic transaction
// executor over db.
func newSQLInvoiceStore(db *sqldb.BaseDB) (*invpkg.SQLStore,
	*sqldb.TransactionExecutor[*sqlc.Queries]) {

	store := invpkg.NewSQLStore(
		sqldb.NewTransactionExecutor(
			db, func(tx *sql.Tx) invpkg.SQLInvoiceQueries {
				return db.WithTx(tx)
			},
		), clock.NewTestClock(testTime),
	)
	executor := sqldb.NewTransactionExecutor(
		db, func(tx *sql.Tx) *sqlc.Queries {
			return db.WithTx(tx)
		},
	)

	return store, executor
}

// TestMigrateAMPRowKeys runs the AMP row key migration on a SQLite store with
// seeded invoices, in batches smaller than the number of spontaneous AMP
// invoices, and then once more to show that it can run again.
func TestMigrateAMPRowKeys(t *testing.T) {
	t.Parallel()

	db := sqldb.NewTestSqliteDB(t).BaseDB
	store, executor := newSQLInvoiceStore(db)
	seed := seedAMPRowKeyMigration(t, store)
	before := queryAllInvoices(t, store)

	migrate := func() {
		t.Helper()

		err := executor.ExecTx(
			t.Context(), sqldb.WriteTxOpt(),
			func(tx *sqlc.Queries) error {
				return invpkg.MigrateAMPRowKeys(
					t.Context(), tx, 2,
				)
			}, sqldb.NoOpReset,
		)
		require.NoError(t, err)
	}

	migrate()
	requireAMPRowKeyMigrated(t, store, seed, before)

	migrate()
	requireAMPRowKeyMigrated(t, store, seed, before)

	// A batch size that is not positive is refused.
	err := executor.ExecTx(
		t.Context(), sqldb.WriteTxOpt(), func(tx *sqlc.Queries) error {
			return invpkg.MigrateAMPRowKeys(t.Context(), tx, 0)
		}, sqldb.NoOpReset,
	)
	require.Error(t, err)
}

// TestAMPRowKeyMigrationApply applies the database migrations to a SQLite
// database up to the one before the AMP row key migration, seeds invoices,
// and then applies the rest with the migration function attached, as lnd does
// on startup.
func TestAMPRowKeyMigrationApply(t *testing.T) {
	t.Parallel()

	ctxb := t.Context()

	migrations := sqldb.GetMigrations()
	idx := -1
	for i, m := range migrations {
		if m.Name == ampRowKeyMigrationName {
			idx = i
		}
	}
	require.NotEqual(t, -1, idx, "AMP row key migration not registered")
	require.Nil(t, migrations[idx].MigrationFn)
	require.Equal(
		t, migrations[idx-1].SchemaVersion,
		migrations[idx].SchemaVersion, "migration changes the schema",
	)

	sqlite, err := sqldb.NewSqliteStore(&sqldb.SqliteConfig{
		PragmaOptions: []string{"synchronous=off"},
	}, filepath.Join(t.TempDir(), "tmp.db"))
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, sqlite.DB.Close())
	})

	err = sqldb.ApplyMigrations(
		ctxb, sqlite.BaseDB, sqlite, migrations[:idx],
	)
	require.NoError(t, err)

	store, _ := newSQLInvoiceStore(sqlite.BaseDB)
	seed := seedAMPRowKeyMigration(t, store)
	before := queryAllInvoices(t, store)

	var runs int
	migrations[idx].MigrationFn = func(tx *sqlc.Queries) error {
		runs++
		return invpkg.MigrateAMPRowKeys(t.Context(), tx, 1000)
	}

	err = sqldb.ApplyMigrations(ctxb, sqlite.BaseDB, sqlite, migrations)
	require.NoError(t, err)
	require.Equal(t, 1, runs)
	requireAMPRowKeyMigrated(t, store, seed, before)

	// The migration is recorded, so a restart does not run it again.
	err = sqldb.ApplyMigrations(ctxb, sqlite.BaseDB, sqlite, migrations)
	require.NoError(t, err)
	require.Equal(t, 1, runs)
}
