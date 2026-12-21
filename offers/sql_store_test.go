//go:build test_db_sqlite || test_db_postgres

package offers

import (
	"crypto/sha256"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/lightningnetwork/lnd/clock"
	"github.com/lightningnetwork/lnd/sqldb"
	"github.com/stretchr/testify/require"
)

// testTime is the time the test clock reports. It has no sub-second part, so
// it survives the database round trip unchanged.
var testTime = time.Unix(1735689600, 0).UTC()

// testClock is the clock the tests give CreateOffer. It stands at testTime,
// like the clock of the test store.
var testClock = clock.NewTestClock(testTime)

// newTestSQLStore creates an offer store on an isolated database of the kind
// that the build tags select. For Postgres, the database is in the container
// of fixture.
func newTestSQLStore(t *testing.T, fixture *sqldb.TestPgFixture) *SQLStore {
	t.Helper()

	return newTestSQLStoreAt(t, fixture, testTime)
}

// newTestSQLStoreAt creates a test offer store whose clock stands at now.
func newTestSQLStoreAt(t *testing.T, fixture *sqldb.TestPgFixture,
	now time.Time) *SQLStore {

	t.Helper()

	db := newTestBaseDB(t, fixture)

	executor := sqldb.NewTransactionExecutor(
		db,
		func(tx *sql.Tx) SQLOfferQueries {
			return db.WithTx(tx)
		},
	)

	return NewSQLStore(executor, clock.NewTestClock(now))
}

// testOffer returns an offer with a synthetic encoding and offer hash.
func testOffer() *Offer {
	encoded := "lno1qgsqvgnwgcg35z6ee2h3yczraddm72xrfua" +
		"9uve2rlrm9deu7xyfzrcgqyqs"

	return &Offer{
		Hash:    sha256.Sum256([]byte(encoded)),
		Encoded: encoded,
	}
}

// TestInsertAndGetOffer verifies that an offer round-trips through insert and
// lookup by offer hash, that the store sets the creation time, and that the
// inserted offer equals the stored row.
func TestInsertAndGetOffer(t *testing.T) {
	t.Parallel()

	store := newTestSQLStore(t, newTestFixture(t))
	ctx := t.Context()
	offer := testOffer()

	id, err := store.InsertOffer(ctx, offer)
	require.NoError(t, err)
	require.Equal(t, id, offer.ID)
	require.Equal(t, testTime, offer.CreatedAt)

	got, err := store.GetOfferByHash(ctx, offer.Hash)
	require.NoError(t, err)
	require.Equal(t, offer, got)
}

// TestInsertOfferKeyEpoch verifies that the store keeps the key epoch of each
// offer, so the epoch of an offer path id can be looked up with the offer.
func TestInsertOfferKeyEpoch(t *testing.T) {
	t.Parallel()

	store := newTestSQLStore(t, newTestFixture(t))
	ctx := t.Context()

	for _, epoch := range []uint32{0, 1, 7} {
		offer := testOffer()
		offer.Encoded = fmt.Sprintf("%s%d", offer.Encoded, epoch)
		offer.Hash = sha256.Sum256([]byte(offer.Encoded))
		offer.KeyEpoch = epoch

		_, err := store.InsertOffer(ctx, offer)
		require.NoError(t, err)

		got, err := store.GetOfferByHash(ctx, offer.Hash)
		require.NoError(t, err)
		require.Equal(t, epoch, got.KeyEpoch)
		require.Equal(t, offer, got)
	}

	all, err := store.ListOffers(ctx, 0, 10)
	require.NoError(t, err)
	require.Len(t, all, 3)
	require.Equal(t, uint32(7), all[2].KeyEpoch)
}

// TestInsertOfferSubMicrosecond verifies that a clock with nanoseconds still
// gives an inserted offer that equals the stored row, because the store drops
// everything below one microsecond.
func TestInsertOfferSubMicrosecond(t *testing.T) {
	t.Parallel()

	now := testTime.Add(123456789 * time.Nanosecond)
	store := newTestSQLStoreAt(t, newTestFixture(t), now)
	ctx := t.Context()
	offer := testOffer()

	_, err := store.InsertOffer(ctx, offer)
	require.NoError(t, err)
	require.Equal(t, now.Truncate(time.Microsecond), offer.CreatedAt)

	got, err := store.GetOfferByHash(ctx, offer.Hash)
	require.NoError(t, err)
	require.Equal(t, offer, got)
}

// TestInsertDuplicateOffer verifies that a second offer with the same offer
// hash is rejected with ErrOfferExists.
func TestInsertDuplicateOffer(t *testing.T) {
	t.Parallel()

	store := newTestSQLStore(t, newTestFixture(t))
	ctx := t.Context()
	offer := testOffer()

	_, err := store.InsertOffer(ctx, offer)
	require.NoError(t, err)

	_, err = store.InsertOffer(ctx, offer)
	require.ErrorIs(t, err, ErrOfferExists)
}

// TestGetUnknownOffer verifies that a lookup of an unknown offer hash returns
// ErrOfferNotFound.
func TestGetUnknownOffer(t *testing.T) {
	t.Parallel()

	store := newTestSQLStore(t, newTestFixture(t))

	_, err := store.GetOfferByHash(t.Context(), [32]byte{1})
	require.ErrorIs(t, err, ErrOfferNotFound)
}

// insertTestOffers inserts n offers with distinct offer hashes and returns
// them in insertion order.
func insertTestOffers(t *testing.T, store *SQLStore, n int) []*Offer {
	t.Helper()

	inserted := make([]*Offer, 0, n)
	for i := range n {
		result, err := CreateOffer(
			t.Context(), store, testClock, CreateOfferParams{
				Identity: issuerIdentity(
					testIssuerKey(t).PubKey(),
				),
				Description: fmt.Sprintf("test offer %d", i),
				AmountMsat:  uint64(i + 1),
			},
		)
		require.NoError(t, err)

		offer, err := store.GetOfferByHash(
			t.Context(), result.Hash,
		)
		require.NoError(t, err)

		inserted = append(inserted, offer)
	}

	return inserted
}

// TestListOffers verifies that the store lists offers in insertion order and
// that a caller pages through them with the ID of the last offer it got.
func TestListOffers(t *testing.T) {
	t.Parallel()

	store := newTestSQLStore(t, newTestFixture(t))
	ctx := t.Context()

	got, err := store.ListOffers(ctx, 0, 10)
	require.NoError(t, err)
	require.Empty(t, got)

	inserted := insertTestOffers(t, store, 3)

	got, err = store.ListOffers(ctx, 0, 10)
	require.NoError(t, err)
	require.Equal(t, inserted, got)

	// A page of two, then the rest after the ID of the last offer.
	got, err = store.ListOffers(ctx, 0, 2)
	require.NoError(t, err)
	require.Equal(t, inserted[:2], got)

	got, err = store.ListOffers(ctx, got[1].ID, 2)
	require.NoError(t, err)
	require.Equal(t, inserted[2:], got)

	got, err = store.ListOffers(ctx, inserted[2].ID, 2)
	require.NoError(t, err)
	require.Empty(t, got)
}

// testOfferState verifies that the store stores the requested enabled state
// and that a repeated call succeeds. Other offers stay enabled, and the store
// rejects an unknown offer hash.
func testOfferState(t *testing.T, enable bool) {
	t.Helper()

	store := newTestSQLStore(t, newTestFixture(t))
	ctx := t.Context()
	inserted := insertTestOffers(t, store, 2)

	set := store.DisableOffer
	if enable {
		set = store.EnableOffer
	}

	// Put the offer in the opposite state first, so the call under test
	// changes it.
	if enable {
		require.NoError(
			t, store.DisableOffer(ctx, inserted[0].Hash),
		)
	} else {
		require.NoError(
			t, store.EnableOffer(ctx, inserted[0].Hash),
		)
	}

	require.NoError(t, set(ctx, inserted[0].Hash))
	require.NoError(t, set(ctx, inserted[0].Hash))

	got, err := store.GetOfferByHash(ctx, inserted[0].Hash)
	require.NoError(t, err)
	require.Equal(t, !enable, got.IsDisabled)

	got, err = store.GetOfferByHash(ctx, inserted[1].Hash)
	require.NoError(t, err)
	require.False(t, got.IsDisabled)

	err = set(ctx, [32]byte{1})
	require.ErrorIs(t, err, ErrOfferNotFound)
}

// TestDisableOffer verifies that a disabled offer is stored as disabled and
// that a second disable succeeds. Other offers stay enabled, and the store
// rejects an unknown offer hash.
func TestDisableOffer(t *testing.T) {
	t.Parallel()

	testOfferState(t, false)
}

// TestEnableOffer verifies that an enabled offer is stored as enabled and
// that a second enable succeeds. The store rejects an unknown offer hash.
func TestEnableOffer(t *testing.T) {
	t.Parallel()

	testOfferState(t, true)
}
