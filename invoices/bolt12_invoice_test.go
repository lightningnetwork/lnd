//go:build test_db_postgres || test_db_sqlite || test_native_sql

package invoices_test

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/bolt12handler/envelope"
	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/fn/v2"
	"github.com/lightningnetwork/lnd/graph/db/models"
	invpkg "github.com/lightningnetwork/lnd/invoices"
	"github.com/lightningnetwork/lnd/lntypes"
	"github.com/lightningnetwork/lnd/lnwire"
	"github.com/lightningnetwork/lnd/sqldb"
	"github.com/lightningnetwork/lnd/sqldb/sqlc"
	"github.com/stretchr/testify/require"
)

// bolt12TestDB bundles an invoice store with the raw queries the tests use to
// set up offers and to look into the BOLT 12 side table.
type bolt12TestDB struct {
	store   invpkg.InvoiceDB
	queries *sqlc.Queries
	base    *sqldb.BaseDB
}

// bolt12DBMaker creates an invoice store with the given options on one SQL
// backend.
type bolt12DBMaker func(t *testing.T,
	opts ...invpkg.SQLStoreOption) *bolt12TestDB

// newBolt12TestDB creates an invoice store on the given database. The build
// constraint of this file matches the development migrations, so the BOLT 12
// side table exists whatever the options are.
func newBolt12TestDB(db *sqldb.BaseDB,
	opts ...invpkg.SQLStoreOption) *bolt12TestDB {

	executor := sqldb.NewTransactionExecutor(
		db,
		func(tx *sql.Tx) invpkg.SQLInvoiceQueries {
			return db.WithTx(tx)
		},
	)

	testClock := clock.NewTestClock(time.Unix(1, 0))

	return &bolt12TestDB{
		store:   invpkg.NewSQLStore(executor, testClock, opts...),
		queries: db.Queries,
		base:    db,
	}
}

// TestBolt12SQLStore runs the BOLT 12 store tests on SQLite and on Postgres.
func TestBolt12SQLStore(t *testing.T) {
	backends := []struct {
		name  string
		setup func(t *testing.T) bolt12DBMaker
	}{
		{
			name: "SQLite",
			setup: func(*testing.T) bolt12DBMaker {
				return sqliteBolt12DB
			},
		},
		{
			name:  "Postgres",
			setup: postgresBolt12DBMaker,
		},
	}

	tests := []struct {
		name string
		test func(t *testing.T, newDB bolt12DBMaker)
	}{
		{"RoundTrip", testBolt12InvoiceRoundTrip},
		{"Bolt11Invoice", testBolt11InvoiceWithBolt12Store},
		{"StoreDisabled", testBolt12InvoiceStoreDisabled},
		{"DeleteCascades", testBolt12InvoiceDeleteCascades},
		{"RejectsAMP", testBolt12InvoiceRejectsAMP},
		{"EnvelopeChecks", testBolt12InvoiceEnvelopeChecks},
		{"ListPaths", testBolt12InvoiceListPaths},
		{"AddWithHtlcs", testBolt12InvoiceAddWithHtlcs},
		{"AddHtlcRollback", testBolt12InvoiceAddHtlcRollback},
		{"DeleteCanceledKeepsBolt12", testDeleteCanceledKeepsBolt12},
	}

	for _, backend := range backends {
		t.Run(backend.name, func(t *testing.T) {
			newDB := backend.setup(t)
			for _, tc := range tests {
				t.Run(tc.name, func(t *testing.T) {
					tc.test(t, newDB)
				})
			}
		})
	}
}

// sqliteBolt12DB creates an invoice store on a new SQLite database.
func sqliteBolt12DB(t *testing.T,
	opts ...invpkg.SQLStoreOption) *bolt12TestDB {

	return newBolt12TestDB(sqldb.NewTestSqliteDB(t).BaseDB, opts...)
}

// postgresBolt12DBMaker starts one Postgres instance for all tests of the
// calling test, so no test spawns its own docker container. The instance stops
// when the calling test ends.
func postgresBolt12DBMaker(t *testing.T) bolt12DBMaker {
	fixture := sqldb.NewTestPgFixture(
		t, sqldb.DefaultPostgresFixtureLifetime,
	)
	t.Cleanup(func() {
		fixture.TearDown(t)
	})

	return func(t *testing.T,
		opts ...invpkg.SQLStoreOption) *bolt12TestDB {

		db := sqldb.NewTestPostgresDB(t, fixture)

		return newBolt12TestDB(db.BaseDB, opts...)
	}
}

// insertTestOffer stores an offer and returns its database ID and hash.
func insertTestOffer(t *testing.T, db *bolt12TestDB) (int64, [32]byte) {
	t.Helper()

	var hash [32]byte
	_, err := rand.Read(hash[:])
	require.NoError(t, err)

	id, err := db.queries.InsertOffer(t.Context(), sqlc.InsertOfferParams{
		Hash:      hash[:],
		Encoded:   "lno1test",
		CreatedAt: time.Unix(1, 0),
	})
	require.NoError(t, err)

	return id, hash
}

// testEnvelope returns the envelope data of a BOLT 12 invoice for the offer
// with the given hash, or for no offer when the hash is None.
func testEnvelope(offerHash fn.Option[[32]byte]) *envelope.Data {
	var payerID [33]byte
	payerID[0] = 0x03
	for i := 1; i < 33; i++ {
		payerID[i] = byte(i + 50)
	}

	return &envelope.Data{
		OfferHash: offerHash,
		PayerID:   payerID,
		CreatedAt: 1,
		Amount:    10000,
		Quantity:  3,
		PayerNote: []byte("tip"),
	}
}

// newBolt12Invoice returns a BOLT 12 invoice for the offer with the given ID
// that carries the given envelope, in the form that HTLC settlement rebuilds.
// It has no payment request.
func newBolt12Invoice(t *testing.T, offerID fn.Option[int64],
	data *envelope.Data) (*invpkg.Invoice, lntypes.Hash) {

	t.Helper()

	var (
		preimage lntypes.Preimage
		payAddr  [32]byte
	)
	_, err := rand.Read(preimage[:])
	require.NoError(t, err)
	_, err = rand.Read(payAddr[:])
	require.NoError(t, err)

	encoded, err := envelope.Encode(data)
	require.NoError(t, err)

	invoice := &invpkg.Invoice{
		CreationDate: time.Unix(1, 0),
		Terms: invpkg.ContractTerm{
			Expiry:          7200 * time.Second,
			PaymentPreimage: &preimage,
			PaymentAddr:     payAddr,
			Value:           lnwire.MilliSatoshi(10000),
			Features:        emptyFeatures,
		},
		IsBolt12:       true,
		OfferID:        offerID,
		Bolt12Envelope: encoded,
	}

	return invoice, preimage.Hash()
}

// requireEnvelopeFields asserts that the invoice carries the typed fields of
// the envelope data.
func requireEnvelopeFields(t *testing.T, invoice invpkg.Invoice,
	data *envelope.Data) {

	t.Helper()

	require.True(t, invoice.IsBolt12)
	require.NotEmpty(t, invoice.Bolt12Envelope)
	require.Equal(t, data.PayerID[:], invoice.InvreqPayerID)
	require.Equal(t, data.Quantity, invoice.InvreqQuantity)
	require.Equal(t, data.PayerNote, invoice.InvreqPayerNote)

	var offerHash []byte
	data.OfferHash.WhenSome(func(hash [32]byte) {
		offerHash = hash[:]
	})
	require.Equal(t, offerHash, invoice.OfferHash)
}

// testBolt12InvoiceRoundTrip verifies that the store writes the envelope and
// fills the typed BOLT 12 fields from it on read. An envelope without an offer
// hash gives an empty offer hash. A request without a quantity or a payer note
// gives a zero quantity and no note.
func testBolt12InvoiceRoundTrip(t *testing.T, newDB bolt12DBMaker) {
	t.Parallel()

	tests := []struct {
		name      string
		withOffer bool
		modify    func(data *envelope.Data)
	}{
		{
			name:      "with offer",
			withOffer: true,
			modify:    func(*envelope.Data) {},
		},
		{
			name:   "without offer",
			modify: func(*envelope.Data) {},
		},
		{
			name:      "without quantity and payer note",
			withOffer: true,
			modify: func(data *envelope.Data) {
				data.Quantity = 0
				data.PayerNote = nil
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db := newDB(t, invpkg.WithBolt12())
			ctx := t.Context()

			offerID := fn.None[int64]()
			offerHash := fn.None[[32]byte]()
			if tc.withOffer {
				id, hash := insertTestOffer(t, db)
				offerID, offerHash = fn.Some(id), fn.Some(hash)
			}
			data := testEnvelope(offerHash)
			tc.modify(data)
			invoice, payHash := newBolt12Invoice(t, offerID, data)

			_, err := db.store.AddInvoice(ctx, invoice, payHash)
			require.NoError(t, err)

			ref := invpkg.InvoiceRefByHash(payHash)
			got, err := db.store.LookupInvoice(ctx, ref)
			require.NoError(t, err)

			require.Equal(t, offerID, got.OfferID)
			require.Equal(
				t, invoice.Bolt12Envelope, got.Bolt12Envelope,
			)
			requireEnvelopeFields(t, got, data)
		})
	}
}

// testBolt11InvoiceWithBolt12Store verifies that a BOLT 11 invoice has no side
// table row and reads back without BOLT 12 data.
func testBolt11InvoiceWithBolt12Store(t *testing.T, newDB bolt12DBMaker) {
	t.Parallel()

	db := newDB(t, invpkg.WithBolt12())
	ctx := t.Context()

	invoice, err := randInvoice(lnwire.MilliSatoshi(5000))
	require.NoError(t, err)

	payHash := invoice.Terms.PaymentPreimage.Hash()

	addIndex, err := db.store.AddInvoice(ctx, invoice, payHash)
	require.NoError(t, err)

	ref := invpkg.InvoiceRefByHash(payHash)
	got, err := db.store.LookupInvoice(ctx, ref)
	require.NoError(t, err)

	require.False(t, got.IsBolt12)
	require.Zero(t, got.InvreqQuantity)
	require.True(t, got.OfferID.IsNone())
	require.Nil(t, got.OfferHash)
	require.Nil(t, got.InvreqPayerID)
	require.Nil(t, got.InvreqPayerNote)
	require.Nil(t, got.Bolt12Envelope)

	_, err = db.queries.FetchBolt12Invoice(ctx, int64(addIndex))
	require.ErrorIs(t, err, sql.ErrNoRows)
}

// testBolt12InvoiceStoreDisabled verifies that a store without BOLT 12 refuses
// a BOLT 12 invoice and stores nothing.
func testBolt12InvoiceStoreDisabled(t *testing.T, newDB bolt12DBMaker) {
	t.Parallel()

	ctx := t.Context()

	db := newDB(t)
	offerID, offerHash := insertTestOffer(t, db)
	invoice, payHash := newBolt12Invoice(
		t, fn.Some(offerID), testEnvelope(fn.Some(offerHash)),
	)

	_, err := db.store.AddInvoice(ctx, invoice, payHash)
	require.ErrorIs(t, err, invpkg.ErrBolt12Disabled)

	_, err = db.store.LookupInvoice(ctx, invpkg.InvoiceRefByHash(payHash))
	require.ErrorIs(t, err, invpkg.ErrInvoiceNotFound)
}

// testBolt12InvoiceDeleteCascades verifies that deleting a BOLT 12 invoice also
// deletes its side table row. The registry does this when it deletes a
// canceled invoice on the fly.
func testBolt12InvoiceDeleteCascades(t *testing.T, newDB bolt12DBMaker) {
	t.Parallel()

	db := newDB(t, invpkg.WithBolt12())
	ctx := t.Context()

	offerID, offerHash := insertTestOffer(t, db)
	invoice, payHash := newBolt12Invoice(
		t, fn.Some(offerID), testEnvelope(fn.Some(offerHash)),
	)

	addIndex, err := db.store.AddInvoice(ctx, invoice, payHash)
	require.NoError(t, err)

	_, err = db.queries.FetchBolt12Invoice(ctx, int64(addIndex))
	require.NoError(t, err)

	payAddr := invoice.Terms.PaymentAddr
	err = db.store.DeleteInvoice(ctx, []invpkg.InvoiceDeleteRef{{
		PayHash:  payHash,
		PayAddr:  &payAddr,
		AddIndex: addIndex,
	}})
	require.NoError(t, err)

	_, err = db.queries.FetchBolt12Invoice(ctx, int64(addIndex))
	require.ErrorIs(t, err, sql.ErrNoRows)
}

// testBolt12InvoiceRejectsAMP verifies that the store refuses an invoice that
// is both a BOLT 12 and an AMP invoice, because the read path does not load
// the BOLT 12 data of an AMP invoice.
func testBolt12InvoiceRejectsAMP(t *testing.T, newDB bolt12DBMaker) {
	t.Parallel()

	db := newDB(t, invpkg.WithBolt12())
	ctx := t.Context()

	invoice, payHash := newBolt12Invoice(
		t, fn.None[int64](), testEnvelope(fn.None[[32]byte]()),
	)
	invoice.Terms.Features = ampFeatures
	invoice.Terms.PaymentPreimage = nil

	_, err := db.store.AddInvoice(ctx, invoice, payHash)
	require.ErrorIs(t, err, invpkg.ErrBolt12AMP)
}

// testBolt12InvoiceEnvelopeChecks verifies that the store refuses a BOLT 12
// invoice without an envelope or with one that does not decode, so that every
// later read of the invoice can decode its envelope.
func testBolt12InvoiceEnvelopeChecks(t *testing.T, newDB bolt12DBMaker) {
	t.Parallel()

	tests := []struct {
		name     string
		envelope []byte
		wantErr  error
	}{
		{
			name:    "no envelope",
			wantErr: invpkg.ErrBolt12NoEnvelope,
		},
		{
			name:     "envelope that does not decode",
			envelope: []byte{0x02, 0x21, 0x01},
			wantErr:  invpkg.ErrBolt12BadEnvelope,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			db := newDB(t, invpkg.WithBolt12())
			invoice, payHash := newBolt12Invoice(
				t, fn.None[int64](),
				testEnvelope(fn.None[[32]byte]()),
			)
			invoice.Bolt12Envelope = tc.envelope

			_, err := db.store.AddInvoice(
				t.Context(), invoice, payHash,
			)
			require.ErrorIs(t, err, tc.wantErr)
		})
	}
}

// testBolt12InvoiceListPaths verifies that every list call returns the BOLT 12
// data of a BOLT 12 invoice.
func testBolt12InvoiceListPaths(t *testing.T, newDB bolt12DBMaker) {
	t.Parallel()

	db := newDB(t, invpkg.WithBolt12())
	ctx := t.Context()

	// The calls with an index return the invoices after it, so a BOLT 11
	// invoice takes the first add and settle index.
	bolt11, err := randInvoice(lnwire.MilliSatoshi(5000))
	require.NoError(t, err)
	bolt11Hash := bolt11.Terms.PaymentPreimage.Hash()
	_, err = db.store.AddInvoice(ctx, bolt11, bolt11Hash)
	require.NoError(t, err)
	_, err = settleInvoice(
		db.store, invpkg.InvoiceRefByHash(bolt11Hash), 0,
		bolt11.Terms.Value,
	)
	require.NoError(t, err)

	offerID, offerHash := insertTestOffer(t, db)
	data := testEnvelope(fn.Some(offerHash))
	invoice, payHash := newBolt12Invoice(t, fn.Some(offerID), data)

	_, err = db.store.AddInvoice(ctx, invoice, payHash)
	require.NoError(t, err)

	requireFields := func(invoice invpkg.Invoice) {
		t.Helper()

		require.Equal(t, fn.Some(offerID), invoice.OfferID)
		requireEnvelopeFields(t, invoice, data)
	}

	pending, err := db.store.FetchPendingInvoices(ctx)
	require.NoError(t, err)
	require.Contains(t, pending, payHash)
	requireFields(pending[payHash])

	added, err := db.store.InvoicesAddedSince(ctx, 1)
	require.NoError(t, err)
	require.Len(t, added, 1)
	requireFields(added[0])

	resp, err := db.store.QueryInvoices(ctx, invpkg.InvoiceQuery{
		NumMaxInvoices: 10,
	})
	require.NoError(t, err)
	require.Len(t, resp.Invoices, 2)
	requireFields(resp.Invoices[1])

	// The release of the preimage leaves the HTLC pending settlement
	// until its final outcome is recorded.
	ref := invpkg.InvoiceRefByHash(payHash)
	pendingSettle, err := db.store.UpdateInvoice(
		ctx, ref, nil, getUpdateInvoice(1, invoice.Terms.Value),
	)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractPendingSettle, pendingSettle.State)
	requireFields(*pendingSettle)

	pendingSettles, err := db.store.FetchPendingSettleInvoices(ctx)
	require.NoError(t, err)
	require.Contains(t, pendingSettles, payHash)
	requireFields(pendingSettles[payHash])

	settled, err := db.store.UpdateInvoice(
		ctx, ref, nil,
		getFinalizeHtlcs(true, models.CircuitKey{HtlcID: 1}),
	)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractSettled, settled.State)
	requireFields(*settled)

	settledSince, err := db.store.InvoicesSettledSince(ctx, 1)
	require.NoError(t, err)
	require.Len(t, settledSince, 1)
	requireFields(settledSince[0])
}

// testDeleteCanceledKeepsBolt12 verifies that the canceled-invoice GC of a
// BOLT 12 store deletes a canceled BOLT 11 invoice and keeps a canceled BOLT
// 12 invoice. Without its row, a later HTLC could rebuild the invoice.
func testDeleteCanceledKeepsBolt12(t *testing.T, newDB bolt12DBMaker) {
	t.Parallel()

	db := newDB(t, invpkg.WithBolt12())
	ctx := t.Context()

	offerID, offerHash := insertTestOffer(t, db)
	bolt12, bolt12Hash := newBolt12Invoice(
		t, fn.Some(offerID), testEnvelope(fn.Some(offerHash)),
	)
	bolt12Index, err := db.store.AddInvoice(ctx, bolt12, bolt12Hash)
	require.NoError(t, err)

	bolt11 := newInvoice(t, false, false)
	_, err = db.store.AddInvoice(ctx, bolt11, testInvoicePaymentHash)
	require.NoError(t, err)

	cancel := func(*invpkg.Invoice) (*invpkg.InvoiceUpdateDesc, error) {
		return &invpkg.InvoiceUpdateDesc{
			UpdateType: invpkg.CancelInvoiceUpdate,
			State: &invpkg.InvoiceStateUpdateDesc{
				NewState: invpkg.ContractCanceled,
			},
		}, nil
	}
	hashes := []lntypes.Hash{bolt12Hash, testInvoicePaymentHash}
	for _, hash := range hashes {
		_, err = db.store.UpdateInvoice(
			ctx, invpkg.InvoiceRefByHash(hash), nil, cancel,
		)
		require.NoError(t, err)
	}

	require.NoError(t, db.store.DeleteCanceledInvoices(ctx))

	_, err = db.store.LookupInvoice(
		ctx, invpkg.InvoiceRefByHash(testInvoicePaymentHash),
	)
	require.ErrorIs(t, err, invpkg.ErrInvoiceNotFound)

	stored, err := db.store.LookupInvoice(
		ctx, invpkg.InvoiceRefByHash(bolt12Hash),
	)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractCanceled, stored.State)

	_, err = db.queries.FetchBolt12Invoice(ctx, int64(bolt12Index))
	require.NoError(t, err)
}

// pendingSettleBolt12Invoice returns a BOLT 12 invoice whose HTLC set of two
// parts completed in memory, in the state that the registry writes.
func pendingSettleBolt12Invoice(t *testing.T) (*invpkg.Invoice, lntypes.Hash) {
	t.Helper()

	invoice, payHash := newBolt12Invoice(
		t, fn.None[int64](), testEnvelope(fn.None[[32]byte]()),
	)

	acceptTime := time.Unix(10, 0)
	resolveTime := time.Unix(20, 0)
	invoice.State = invpkg.ContractPendingSettle
	invoice.AmtPaid = invoice.Terms.Value
	invoice.Htlcs = make(map[models.CircuitKey]*invpkg.InvoiceHTLC)
	for i := uint64(1); i <= 2; i++ {
		key := models.CircuitKey{
			ChanID: lnwire.NewShortChanIDFromInt(i),
			HtlcID: i,
		}
		invoice.Htlcs[key] = &invpkg.InvoiceHTLC{
			Amt:           invoice.Terms.Value / 2,
			MppTotalAmt:   invoice.Terms.Value,
			AcceptHeight:  100,
			AcceptTime:    acceptTime,
			ResolveTime:   resolveTime,
			Expiry:        200,
			State:         invpkg.HtlcStatePendingSettle,
			CustomRecords: make(map[uint64][]byte),
		}
	}

	return invoice, payHash
}

// testBolt12InvoiceAddWithHtlcs verifies that the store writes the HTLCs, the
// amount paid and the state of a BOLT 12 invoice with its row, and that the
// startup scan of pending settles finds the invoice.
func testBolt12InvoiceAddWithHtlcs(t *testing.T, newDB bolt12DBMaker) {
	t.Parallel()

	ctx := t.Context()
	db := newDB(t, invpkg.WithBolt12())
	invoice, payHash := pendingSettleBolt12Invoice(t)

	addIndex, err := db.store.AddInvoice(ctx, invoice, payHash)
	require.NoError(t, err)
	require.Equal(t, addIndex, invoice.AddIndex)

	ref := invpkg.InvoiceRefByHash(payHash)
	got, err := db.store.LookupInvoice(ctx, ref)
	require.NoError(t, err)
	require.Equal(t, invpkg.ContractPendingSettle, got.State)
	require.Equal(t, invoice.AmtPaid, got.AmtPaid)
	require.Zero(t, got.SettleIndex)
	require.Len(t, got.Htlcs, len(invoice.Htlcs))
	for key, htlc := range invoice.Htlcs {
		gotHtlc, ok := got.Htlcs[key]
		require.True(t, ok)
		require.Equal(t, htlc.Amt, gotHtlc.Amt)
		require.Equal(t, htlc.MppTotalAmt, gotHtlc.MppTotalAmt)
		require.Equal(t, htlc.State, gotHtlc.State)
		require.Equal(t, htlc.AcceptHeight, gotHtlc.AcceptHeight)
		require.Equal(t, htlc.Expiry, gotHtlc.Expiry)
		require.True(t, htlc.AcceptTime.Equal(gotHtlc.AcceptTime))
		require.True(t, htlc.ResolveTime.Equal(gotHtlc.ResolveTime))
	}

	pending, err := db.store.FetchPendingSettleInvoices(ctx)
	require.NoError(t, err)
	require.Contains(t, pending, payHash)
}

// failingHtlcQueries fails the second HTLC insert that it gets.
type failingHtlcQueries struct {
	invpkg.SQLInvoiceQueries

	inserts *int
}

// InsertInvoiceHTLC fails the second call and passes all others on.
func (q *failingHtlcQueries) InsertInvoiceHTLC(ctx context.Context,
	arg sqlc.InsertInvoiceHTLCParams) (int64, error) {

	*q.inserts++
	if *q.inserts == 2 {
		return 0, errInsertHtlc
	}

	return q.SQLInvoiceQueries.InsertInvoiceHTLC(ctx, arg)
}

// errInsertHtlc is the error of the failing HTLC insert.
var errInsertHtlc = errors.New("insert htlc failed")

// testBolt12InvoiceAddHtlcRollback verifies that the row and the HTLCs of a
// BOLT 12 invoice are one transaction: a failed HTLC insert leaves no row, and
// a later add of the same invoice succeeds.
func testBolt12InvoiceAddHtlcRollback(t *testing.T, newDB bolt12DBMaker) {
	t.Parallel()

	ctx := t.Context()
	db := newDB(t)

	var inserts int
	executor := sqldb.NewTransactionExecutor(
		db.base,
		func(tx *sql.Tx) invpkg.SQLInvoiceQueries {
			return &failingHtlcQueries{
				SQLInvoiceQueries: db.base.WithTx(tx),
				inserts:           &inserts,
			}
		},
	)
	store := invpkg.NewSQLStore(
		executor, clock.NewTestClock(time.Unix(1, 0)),
		invpkg.WithBolt12(),
	)

	invoice, payHash := pendingSettleBolt12Invoice(t)

	_, err := store.AddInvoice(ctx, invoice, payHash)
	require.ErrorIs(t, err, errInsertHtlc)
	require.Zero(t, invoice.AddIndex)

	ref := invpkg.InvoiceRefByHash(payHash)
	_, err = store.LookupInvoice(ctx, ref)
	require.ErrorIs(t, err, invpkg.ErrInvoiceNotFound)

	addIndex, err := store.AddInvoice(ctx, invoice, payHash)
	require.NoError(t, err)
	require.NotZero(t, addIndex)

	got, err := store.LookupInvoice(ctx, ref)
	require.NoError(t, err)
	require.Len(t, got.Htlcs, len(invoice.Htlcs))
}
