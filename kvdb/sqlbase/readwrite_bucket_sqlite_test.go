//go:build kvdb_sqlite && !(windows && (arm || 386)) && !(linux && (ppc64 || mips || mipsle || mips64))

package sqlbase

import (
	"path/filepath"
	"testing"

	"github.com/btcsuite/btcwallet/walletdb"
	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite" // Register the sqlite driver.
)

// TestGetOnNestedBucketReturnsNil verifies that calling Get with the key of a
// nested bucket returns nil without panicking, while empty and non-empty leaf
// values are still returned properly.
func TestGetOnNestedBucketReturnsNil(t *testing.T) {
	t.Parallel()

	Init(0)

	db, err := NewSqlBackend(t.Context(), &Config{
		DriverName:      "sqlite",
		Dsn:             filepath.Join(t.TempDir(), "get_nested.db"),
		TableNamePrefix: "test",
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	err = walletdb.Update(db, func(tx walletdb.ReadWriteTx) error {
		root, err := tx.CreateTopLevelBucket([]byte("root"))
		if err != nil {
			return err
		}

		if _, err := root.CreateBucket([]byte("nested")); err != nil {
			return err
		}
		if err := root.Put([]byte("empty"), []byte{}); err != nil {
			return err
		}
		if err := root.Put([]byte("nilval"), nil); err != nil {
			return err
		}

		return root.Put([]byte("val"), []byte("hello"))
	})
	require.NoError(t, err)

	err = walletdb.View(db, func(tx walletdb.ReadTx) error {
		root := tx.ReadBucket([]byte("root"))
		require.NotNil(t, root)

		// Reading a nested bucket key via Get must return nil rather
		// than scanning SQL NULL and panicking.
		require.Nil(t, root.Get([]byte("nested")))
		require.Nil(t, root.Get([]byte("missing")))

		// Empty byte slices (stored from []byte{} or nil) must remain
		// non-nil empty slices.
		emptyVal := root.Get([]byte("empty"))
		require.NotNil(t, emptyVal)
		require.Empty(t, emptyVal)

		nilVal := root.Get([]byte("nilval"))
		require.NotNil(t, nilVal)
		require.Empty(t, nilVal)

		require.Equal(t, []byte("hello"), root.Get([]byte("val")))

		return nil
	})
	require.NoError(t, err)
}

// TestPutEvictsStaleCachedBucketID verifies that if a bucket key was cached
// and later replaced by a value via Put (as can happen under snapshot
// isolation after a concurrent DeleteNestedBucket), subsequent
// NestedReadBucket calls in the same transaction return nil instead of the
// stale bucket id.
func TestPutEvictsStaleCachedBucketID(t *testing.T) {
	t.Parallel()

	Init(0)

	db, err := NewSqlBackend(t.Context(), &Config{
		DriverName:      "sqlite",
		Dsn:             filepath.Join(t.TempDir(), "put_evict.db"),
		TableNamePrefix: "test",
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, db.Close())
	})

	err = walletdb.Update(db, func(tx walletdb.ReadWriteTx) error {
		root, err := tx.CreateTopLevelBucket([]byte("root"))
		if err != nil {
			return err
		}

		nested, err := root.CreateBucket([]byte("nested"))
		if err != nil {
			return err
		}

		_, err = nested.CreateBucket([]byte("sub"))

		return err
	})
	require.NoError(t, err)

	tx, err := db.BeginReadWriteTx()
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, tx.Rollback())
	})
	rwTx, ok := tx.(*readWriteTx)
	require.True(t, ok)

	root := tx.ReadWriteBucket([]byte("root"))
	require.NotNil(t, root)
	nested := root.NestedReadWriteBucket([]byte("nested"))
	require.NotNil(t, nested)
	require.NotNil(t, nested.NestedReadWriteBucket([]byte("sub")))

	// Simulate a concurrent DeleteNestedBucket removing "nested" behind the
	// cache's back, then Put a value under "nested".
	_, err = rwTx.Exec(
		"DELETE FROM "+db.table+" WHERE key=$1 AND value IS NULL",
		[]byte("nested"),
	)
	require.NoError(t, err)

	require.NoError(t, root.Put([]byte("nested"), []byte("value")))

	require.Nil(t, root.NestedReadBucket([]byte("nested")))
	require.Equal(t, []byte("value"), root.Get([]byte("nested")))
}
