package backend

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/hyp3rd/sectools/pkg/converters"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// InMemory is a cache backend that stores the items in memory, leveraging a
// custom sharded ConcurrentMap. Thread-safety is provided by the underlying
// ConcurrentMap; no backend-level mutex is needed.
//
// Beyond IBackend, InMemory offers the operations a cache needs to keep
// its own bookkeeping exact: writes and removals that return the item
// they displaced (Swap, Take, TakeExpired), reads that record the access
// without copying the item (Read, ReadAt, ReadItem), and a scan for
// expired keys that copies nothing (Expired).
type InMemory struct {
	items cache.ConcurrentMap // map to store the items in the cache
	// capacity limits the number of items that can be stored in the
	// cache. It is read on every write and can be changed while the
	// cache is in use.
	capacity atomic.Int64
}

// NewInMemory creates a new in-memory cache with the given options.
func NewInMemory(opts ...Option[InMemory]) (IBackend[InMemory], error) {
	backendInstance := &InMemory{
		items: cache.New(),
	}
	// Apply the backend options
	ApplyOptions(backendInstance, opts...)

	// Check if the `capacity` is valid
	if backendInstance.capacity.Load() < 0 {
		return nil, sentinel.ErrInvalidCapacity
	}

	return backendInstance, nil
}

// SetCapacity sets the capacity of the cache.
func (cacheBackend *InMemory) SetCapacity(capacity int) {
	if capacity < 0 {
		return
	}

	cacheBackend.capacity.Store(int64(capacity))
}

// Capacity returns the capacity of the cacheBackend.
func (cacheBackend *InMemory) Capacity() int {
	capacity, err := converters.ToInt(cacheBackend.capacity.Load())
	if err != nil {
		return 0
	}

	return capacity
}

// Count returns the number of items in the cache.
func (cacheBackend *InMemory) Count(_ context.Context) int {
	return cacheBackend.items.Count()
}

// Get retrieves the item with the given key from the cacheBackend. If the item is not found, it returns nil.
func (cacheBackend *InMemory) Get(_ context.Context, key string) (*cache.Item, bool) {
	item, ok := cacheBackend.items.GetCopy(key)
	if !ok {
		return nil, false
	}

	// return the item
	return item, true
}

// Touch updates the last access time and access count for a key.
func (cacheBackend *InMemory) Touch(_ context.Context, key string) bool {
	return cacheBackend.items.Touch(key)
}

// Read returns the value stored under key and records the access,
// without copying the item. An item whose time to live has run out is
// reported as cache.ReadExpired and left in place.
func (cacheBackend *InMemory) Read(key string) (any, cache.ReadStatus) {
	return cacheBackend.items.Read(key)
}

// ReadAt is Read for a caller that has read the clock already.
func (cacheBackend *InMemory) ReadAt(key string, now time.Time) (any, cache.ReadStatus) {
	return cacheBackend.items.ReadAt(key, now)
}

// ReadItem is Read for callers that need the item's metadata as well. It
// returns a copy taken after the access was recorded.
func (cacheBackend *InMemory) ReadItem(key string) (cache.Item, cache.ReadStatus) {
	return cacheBackend.items.ReadItem(key)
}

// SizeOf returns the size recorded for the item stored under key.
func (cacheBackend *InMemory) SizeOf(key string) (int64, bool) {
	return cacheBackend.items.SizeOf(key)
}

// Set adds a Item to the cache.
func (cacheBackend *InMemory) Set(_ context.Context, item *cache.Item) error {
	_, err := cacheBackend.Swap(item)

	return err
}

// Swap adds item to the cache and returns the item it replaced, if any.
// The backend keeps the pointer it is given; the returned item is no
// longer referenced by the backend and belongs to the caller.
func (cacheBackend *InMemory) Swap(item *cache.Item) (*cache.Item, error) {
	// Check for invalid key, value, or duration
	err := item.Valid()
	if err != nil {
		return nil, err
	}

	previous, _ := cacheBackend.items.Swap(item.Key, item)

	return previous, nil
}

// Take removes the item stored under key and returns it.
func (cacheBackend *InMemory) Take(key string) (*cache.Item, bool) {
	return cacheBackend.items.Pop(key)
}

// TakeExpired removes the item stored under key if its time to live has
// run out at now, and returns it. An item that was written or read again
// since the caller found it expired is left alone.
func (cacheBackend *InMemory) TakeExpired(key string, now time.Time) (*cache.Item, bool) {
	return cacheBackend.items.RemoveExpired(key, now)
}

// Expired passes the keys of the items whose time to live has run out
// at now to visit, in batches. No item is copied, and visit may remove
// items; see cache.ConcurrentMap.Expired.
func (cacheBackend *InMemory) Expired(now time.Time, visit func(keys []string) bool) {
	cacheBackend.items.Expired(now, visit)
}

// List returns a list of all items in the cache filtered and ordered by the given options.
//
// Filters are applied in a fixed order whatever order they are passed
// in: selections first, then the sort field, then the sort direction.
func (cacheBackend *InMemory) List(_ context.Context, filters ...IFilter) ([]*cache.Item, error) {
	items := make([]*cache.Item, 0, cacheBackend.items.Count())

	for _, item := range cacheBackend.items.All() {
		// Copy under the iterator's RLock so the slice owns its data once
		// the lock is released — All() yields pointers into the live map.
		cloned := *item

		items = append(items, &cloned)
	}

	return applyFilters(constants.InMemoryBackend, items, filters)
}

// Remove removes items with the given key from the cacheBackend. If an item is not found, it does nothing.
// A context that is already done removes nothing.
func (cacheBackend *InMemory) Remove(ctx context.Context, keys ...string) error {
	if ctx.Err() != nil {
		return sentinel.ErrTimeoutOrCanceled
	}

	for _, key := range keys {
		cacheBackend.items.Remove(key)
	}

	return nil
}

// Clear removes all items from the cacheBackend. A context that is
// already done clears nothing.
func (cacheBackend *InMemory) Clear(ctx context.Context) error {
	if ctx.Err() != nil {
		return sentinel.ErrTimeoutOrCanceled
	}

	cacheBackend.items.Clear()

	return nil
}
