package hypercache

import (
	"context"
	"time"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
	"github.com/hyp3rd/hypercache/pkg/eviction"
)

// Set adds an item to the cache with the given key and value. If an item with the same key already
// exists, it updates the value. If the expiration duration is greater than zero, the item will
// expire after the specified duration, counted from this write: reading the item does not
// extend its life, on any backend.
//
// If the write takes the cache over its capacity:
//   - when evictionInterval == 0 room is made as part of the write: as
//     many items are evicted as were added, so the cache is within its
//     capacity once the writes in flight have returned
//   - otherwise the background eviction loop will reclaim space
//
// A Set that returns an error has changed nothing.
func (hyperCache *HyperCache[T]) Set(ctx context.Context, key string, value any, expiration time.Duration) error {
	if hyperCache.store == nil {
		return hyperCache.backend.Set(ctx, newItem(key, value, expiration, time.Now()))
	}

	now := time.Now()

	item, err := hyperCache.pooledItem(key, value, expiration, now)
	if err != nil {
		return err
	}

	shard := hyperCache.tracker.Shard(key)
	shard.Lock()

	added, err := hyperCache.storeLocked(shard, item, now)

	shard.Unlock()

	if err != nil {
		return err
	}

	hyperCache.evictAfterWrite(added, now)

	return nil
}

// Get retrieves the item with the given key from the cache returning the value and a boolean indicating if the item was found.
func (hyperCache *HyperCache[T]) Get(ctx context.Context, key string) (any, bool) {
	if hyperCache.store == nil {
		item, ok := hyperCache.fetch(ctx, key)
		if !ok {
			return nil, false
		}

		return item.Value, true
	}

	value, status := hyperCache.store.Read(key)
	if status == cache.ReadHit {
		return value, true
	}

	if status == cache.ReadExpired {
		hyperCache.expireOnRead(key)
	}

	return nil, false
}

// GetWithInfo retrieves the item with the given key from the cache returning the `Item` object and a boolean indicating if the item was
// found.
func (hyperCache *HyperCache[T]) GetWithInfo(ctx context.Context, key string) (*cache.Item, bool) {
	if hyperCache.store == nil {
		return hyperCache.fetch(ctx, key)
	}

	item, status := hyperCache.store.ReadItem(key)
	if status == cache.ReadHit {
		return &item, true
	}

	if status == cache.ReadExpired {
		hyperCache.expireOnRead(key)
	}

	return nil, false
}

// GetOrSet retrieves the item with the given key. If the item is not found, it adds the item to the cache with the given value and
// expiration duration, and returns that value. An item that has expired counts as not found and is replaced.
// If the capacity of the cache is reached, leverage the eviction algorithm.
//
// With the in-memory and the Redis backends the check and the write are
// one step: of several callers that find the key missing at the same time,
// one stores its value and all of them get that value back. On Redis that
// step is a single command, which carries the value whether the key is
// there or not. With the distributed backend the check and the write are
// two calls, and callers racing for a missing key may each store and
// return their own value.
func (hyperCache *HyperCache[T]) GetOrSet(ctx context.Context, key string, value any, expiration time.Duration) (any, error) {
	if hyperCache.store == nil {
		return hyperCache.getOrSetRemote(ctx, key, value, expiration)
	}

	// The common case, a key that is there, takes the same path as Get.
	existing, status := hyperCache.store.Read(key)
	if status == cache.ReadHit {
		return existing, nil
	}

	now := time.Now()

	item, err := hyperCache.pooledItem(key, value, expiration, now)
	if err != nil {
		return nil, err
	}

	shard := hyperCache.tracker.Shard(key)
	shard.Lock()

	// Another caller may have stored the key since the first look.
	// Looking again under the shard lock settles who writes.
	existing, status = hyperCache.store.ReadAt(key, now)
	if status == cache.ReadHit {
		shard.Unlock()
		hyperCache.itemPoolManager.Put(item)

		return existing, nil
	}

	added, err := hyperCache.storeLocked(shard, item, now)

	shard.Unlock()

	if err != nil {
		return nil, err
	}

	hyperCache.evictAfterWrite(added, now)

	return value, nil
}

// GetMultiple retrieves the items with the given keys from the cache.
func (hyperCache *HyperCache[T]) GetMultiple(ctx context.Context, keys ...string) (map[string]any, map[string]error) {
	result := make(map[string]any, len(keys))   // Preallocate the result map
	failed := make(map[string]error, len(keys)) // Preallocate the errors map

	for _, key := range keys {
		// Expired items are treated as not found per API semantics.
		value, ok := hyperCache.Get(ctx, key)
		if !ok {
			failed[key] = sentinel.ErrKeyNotFound

			continue
		}

		result[key] = value
	}

	return result, failed
}

// List lists the items in the cache that meet the specified criteria.
// It takes in a variadic number of any type as filters, it then checks the backend type, and calls the corresponding
// implementation of the List function for that backend, with the filters passed in as arguments.
func (hyperCache *HyperCache[T]) List(ctx context.Context, filters ...backend.IFilter) ([]*cache.Item, error) {
	return hyperCache.backend.List(ctx, filters...)
}

// Remove removes items with the given key from the cache. If an item is not found, it does nothing.
// A context that is already done removes nothing.
func (hyperCache *HyperCache[T]) Remove(ctx context.Context, keys ...string) error {
	if hyperCache.store == nil {
		return hyperCache.backend.Remove(ctx, keys...)
	}

	if ctx.Err() != nil {
		return sentinel.ErrTimeoutOrCanceled
	}

	for _, key := range keys {
		shard := hyperCache.tracker.Shard(key)
		shard.Lock()

		// The key leaves the tracker whether or not the store still had
		// it: the tracker must never follow a key that is not stored.
		if hyperCache.tracking {
			shard.Untrack(key)
		}

		hyperCache.release(hyperCache.store.Take(key))
		shard.Unlock()
	}

	return nil
}

// Clear removes all items from the cache.
func (hyperCache *HyperCache[T]) Clear(ctx context.Context) error {
	if hyperCache.store == nil {
		return hyperCache.backend.Clear(ctx)
	}

	// Every shard is held, so no write can slip in between emptying the
	// store and resetting what is known about its content.
	hyperCache.tracker.LockAll()
	defer hyperCache.tracker.UnlockAll()

	err := hyperCache.backend.Clear(ctx)
	if err != nil {
		return err
	}

	hyperCache.tracker.Reset()
	hyperCache.memoryAllocation.Store(0)

	return nil
}

// newItem builds an item for a backend that takes its own copy of what
// it is given.
func newItem(key string, value any, expiration time.Duration, now time.Time) *cache.Item {
	return &cache.Item{
		Key:         key,
		Value:       value,
		Expiration:  expiration,
		LastAccess:  now,
		LastUpdated: now,
	}
}

// pooledItem builds an item for the store, reusing the item of a key
// that was replaced or removed when one is at hand.
//
// The size of the value is computed only when a maximum cache size is
// configured: it is what the size is for, and computing it can cost
// more than the write itself. An item that is sized is validated first,
// so that an invalid one is turned down before the work is done; any
// other item is validated by the store when it is written.
func (hyperCache *HyperCache[T]) pooledItem(key string, value any, expiration time.Duration, now time.Time) (*cache.Item, error) {
	item := hyperCache.itemPoolManager.Get()

	item.Key = key
	item.Value = value
	item.Expiration = expiration
	item.LastAccess = now
	item.LastUpdated = now

	if hyperCache.maxCacheSize.Load() <= 0 {
		return item, nil
	}

	err := item.Valid()
	if err == nil {
		err = item.SetSize()
	}

	if err != nil {
		hyperCache.itemPoolManager.Put(item)

		return nil, err
	}

	return item, nil
}

// storeLocked stores item and updates everything that depends on what
// the store holds: the bytes allocated, the key tracker, and the pool of
// reusable items. It reports whether the key is new to the store. The
// caller holds the key's shard, which is what makes these changes one
// step as far as any other writer of the same key is concerned.
//
// storeLocked takes ownership of item. After it returns the item belongs
// to the store or, when the write was refused, to the pool.
func (hyperCache *HyperCache[T]) storeLocked(shard *eviction.Shard, item *cache.Item, now time.Time) (bool, error) {
	key, size := item.Key, item.Size

	reserved, ok := hyperCache.reserve(key, size)
	if !ok {
		hyperCache.itemPoolManager.Put(item)

		return false, sentinel.ErrCacheFull
	}

	previous, err := hyperCache.store.Swap(item)
	if err != nil {
		hyperCache.memoryAllocation.Add(-reserved)
		hyperCache.itemPoolManager.Put(item)

		return false, err
	}

	// The allocation moves by the size of the new item less the size of
	// the one it replaced; the part that was reserved is in already.
	change := size - reserved
	if previous != nil {
		change -= previous.Size
	}

	if change != 0 {
		hyperCache.memoryAllocation.Add(change)
	}

	if hyperCache.tracking {
		// Only an algorithm built for a fixed number of keys drops one
		// here; the store must let go of it too.
		victim, dropped := shard.Track(key, now)
		if dropped {
			hyperCache.release(hyperCache.store.Take(victim))
			hyperCache.inlineEvictions.Add(1)
		}
	}

	hyperCache.itemPoolManager.Put(previous)

	return previous == nil, nil
}

// reserve checks a write of size bytes under key against the maximum
// cache size. A write that makes the cache grow has its growth added to
// the allocation right away, so that writers of other keys see it; the
// number of bytes added is returned. It reports false, with nothing
// added, when the growth does not fit.
//
// Replacing a value counts only the difference in size, so a write that
// does not grow the cache always fits, even into a cache that is full.
// Without a maximum nothing is reserved.
func (hyperCache *HyperCache[T]) reserve(key string, size int64) (int64, bool) {
	limit := hyperCache.maxCacheSize.Load()
	if limit <= 0 {
		return 0, true
	}

	replaced, _ := hyperCache.store.SizeOf(key)

	growth := size - replaced
	if growth <= 0 {
		return 0, true
	}

	if hyperCache.memoryAllocation.Add(growth) > limit {
		hyperCache.memoryAllocation.Add(-growth)

		return 0, false
	}

	return growth, true
}

// evictAfterWrite brings the cache back within its capacity after a
// write, when eviction is done on the write path. A write that replaced
// an item did not add to the count and has nothing to make room for.
func (hyperCache *HyperCache[T]) evictAfterWrite(added bool, now time.Time) {
	if !added || !hyperCache.inlineEviction.Load() {
		return
	}

	evicted := hyperCache.evictExcess(now, 0)
	if evicted > 0 {
		hyperCache.inlineEvictions.Add(countForStats(evicted))
	}
}

// expireOnRead removes an item a read found expired. Only that item is
// looked at: a read never sets off a scan of the whole cache.
func (hyperCache *HyperCache[T]) expireOnRead(key string) {
	if hyperCache.expireLocal(key, time.Now()) {
		hyperCache.StatsCollector.Incr(statItemExpiredCount, 1)
	}
}

// fetch reads an item through the backend interface, for backends that
// are not a store held in this process. An expired item is reported as
// missing and an expiration pass is requested; requests are coalesced,
// so many such reads lead to one pass.
func (hyperCache *HyperCache[T]) fetch(ctx context.Context, key string) (*cache.Item, bool) {
	item, ok := hyperCache.backend.Get(ctx, key)
	if !ok {
		return nil, false
	}

	if item.Expired() {
		hyperCache.execTriggerExpiration()

		return nil, false
	}

	// Update the last access time and access count
	hyperCache.touchItem(ctx, key, item)

	return item, true
}

// getOrSetRemote is GetOrSet for backends that are not a store held in
// this process. A backend that can check and write as one step does so;
// with any other the check and the write are two calls.
func (hyperCache *HyperCache[T]) getOrSetRemote(ctx context.Context, key string, value any, expiration time.Duration) (any, error) {
	conditional, ok := hyperCache.backend.(conditionalBackend)
	if !ok {
		item, found := hyperCache.fetch(ctx, key)
		if found {
			return item.Value, nil
		}

		err := hyperCache.backend.Set(ctx, newItem(key, value, expiration, time.Now()))
		if err != nil {
			return nil, err
		}

		return value, nil
	}

	item := newItem(key, value, expiration, time.Now())

	held, found, err := conditional.GetOrSet(ctx, item)
	if err != nil {
		return nil, err
	}

	if !found {
		return value, nil
	}

	// The backend can hold an item a moment past its time: Redis keeps
	// expirations in whole milliseconds, rounded up. Such an item counts
	// as missing here as it does for a read, and is replaced.
	if held.Expired() {
		hyperCache.execTriggerExpiration()

		err = hyperCache.backend.Set(ctx, item)
		if err != nil {
			return nil, err
		}

		return value, nil
	}

	hyperCache.touchItem(ctx, key, held)

	return held.Value, nil
}

// touchItem records an access on the backend (when supported) and on the item itself.
func (hyperCache *HyperCache[T]) touchItem(ctx context.Context, key string, item *cache.Item) {
	if item == nil {
		return
	}

	if toucher, ok := hyperCache.backend.(touchBackend); ok {
		toucher.Touch(ctx, key)
	}

	item.Touch()
}
