//go:build kvdb_postgres || (kvdb_sqlite && !(windows && (arm || 386)) && !(linux && (ppc64 || mips || mipsle || mips64)))

package sqlbase

import "sync"

// maxCachedBucketIDs is the maximum number of bucket ids cached within a
// single transaction. Transactions that resolve the same buckets over and
// over only touch a handful of distinct buckets, whereas a transaction that
// walks a large number of buckets, e.g. all payments, has nothing to gain
// from the cache, so we bound it rather than let it grow with the database.
const maxCachedBucketIDs = 10_000

// bucketIDKey identifies a nested bucket by its parent bucket id and key.
type bucketIDKey struct {
	// parentID is the id of the parent bucket. It is only meaningful if
	// hasParent is true, otherwise the bucket is a top level bucket.
	parentID  int64
	hasParent bool

	key string
}

// newBucketIDKey creates the cache key for the bucket with the given key in
// the bucket identified by parentID. A nil parentID refers to the root
// bucket.
func newBucketIDKey(parentID *int64, key []byte) bucketIDKey {
	if parentID == nil {
		return bucketIDKey{key: string(key)}
	}

	return bucketIDKey{
		parentID:  *parentID,
		hasParent: true,
		key:       string(key),
	}
}

// bucketIDCache caches the ids of nested buckets looked up within a single
// transaction.
//
// Resolving a nested bucket costs a round trip to the database, whereas with
// bbolt it is an in-memory lookup. Callers are written with the bbolt cost in
// mind and resolve the same bucket path over and over within a transaction,
// btcwallet for example does so for every address and account it reads.
//
// Within a transaction, the id of a bucket can only change through that
// transaction's own writes, as it reads from a single snapshot. Creating a
// bucket adds it to the cache. Deleting a bucket cascades to an unknown set of
// sub-buckets, and SQLite may hand out the ids of deleted buckets again, so a
// delete clears the whole cache. A successful Put establishes that the
// key holds a value, so we also invalidate any conflicting bucket id.
type bucketIDCache struct {
	// ids maps a bucket to its id. A nil id records that the bucket does
	// not exist.
	ids map[bucketIDKey]*int64

	// mu prevents simultaneous access to ids. It only protects the map
	// and doesn't synchronize the surrounding SQL operations, so a
	// transaction must still be used by one goroutine at a time. It is
	// there because concurrent map access would be a fatal error rather
	// than a failed query.
	mu sync.Mutex
}

// newBucketIDCache creates an empty bucket id cache.
func newBucketIDCache() *bucketIDCache {
	return &bucketIDCache{
		ids: make(map[bucketIDKey]*int64),
	}
}

// get returns the cached id of the bucket with the given key in the given
// parent bucket. The returned id is nil if the bucket is known not to exist,
// and ok is false if nothing is cached for the bucket.
func (c *bucketIDCache) get(parentID *int64, key []byte) (*int64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()

	id, ok := c.ids[newBucketIDKey(parentID, key)]

	return id, ok
}

// put records the id of the bucket with the given key in the given parent
// bucket. A nil id records that the bucket does not exist. Once the cache is
// full, only buckets that are already cached are updated.
func (c *bucketIDCache) put(parentID *int64, key []byte, id *int64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	cacheKey := newBucketIDKey(parentID, key)
	if len(c.ids) >= maxCachedBucketIDs {
		if _, ok := c.ids[cacheKey]; !ok {
			return
		}
	}

	c.ids[cacheKey] = id
}

// invalidateOnValuePut drops cached bucket ids if a Put succeeds on a key that
// was previously cached as a bucket. Clear the whole cache in that case
// because any cached descendants would also be stale.
//
// If another transaction deleted the bucket after our snapshot, Put already
// fails with a serialization error at both isolation levels: at REPEATABLE
// READ through the row lock in the upsert, and at SERIALIZABLE through
// Postgres' conflict detection. We keep the eviction as a defensive measure,
// so the cache never reports a bucket for a key that this transaction has
// overwritten with a value.
func (c *bucketIDCache) invalidateOnValuePut(parentID *int64, key []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()

	if len(c.ids) == 0 {
		return
	}

	cacheKey := newBucketIDKey(parentID, key)
	if id, ok := c.ids[cacheKey]; ok && id != nil {
		clear(c.ids)
		c.ids[cacheKey] = nil
	}
}

// clear drops all cached bucket ids.
func (c *bucketIDCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()

	clear(c.ids)
}
