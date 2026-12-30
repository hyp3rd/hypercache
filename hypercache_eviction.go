package hypercache

import (
	"context"
	"log/slog"
	"math"
	"slices"
	"time"

	"github.com/hyp3rd/sectools/pkg/converters"

	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// evictionBatch is the number of items a background eviction pass
// removes before it checks whether the cache is being stopped.
const evictionBatch = 1024

// runEvictionLoop brings the cache back within its capacity at every
// tick of the eviction interval and whenever a pass is requested. The
// loop runs one pass at a time; it exists also when the interval is
// zero, to serve requests.
func (hyperCache *HyperCache[T]) runEvictionLoop(ctx context.Context) {
	timer := newIntervalTimer(hyperCache.EvictionInterval())
	defer timer.stop()

	for {
		select {
		case <-timer.ticks():
			hyperCache.evictionPass(ctx)
		case <-hyperCache.evictCh:
			hyperCache.evictionPass(ctx)
		case <-hyperCache.evictionSettingsCh:
			timer.reset(hyperCache.EvictionInterval())
			// The cache may have gone over its capacity under the
			// settings it had until now.
			hyperCache.evictionPass(ctx)

		case <-ctx.Done():
			hyperCache.log().Info("eviction loop stopped", slog.String("reason", "context_canceled"))

			return
		}
	}
}

// evictionPass evicts until the cache holds no more items than its
// capacity, or until the configured maximum per pass is reached. Which
// items go is decided by the configured algorithm.
func (hyperCache *HyperCache[T]) evictionPass(ctx context.Context) {
	hyperCache.StatsCollector.Incr(statEvictionLoopCount, 1)

	start := time.Now()

	defer hyperCache.observeLoopDuration(statEvictionLoopDuration, start)

	evicted := hyperCache.evictInBatches(ctx, hyperCache.MaxEvictionCount())

	hyperCache.flushInlineEvictions()

	evictedCount := countForStats(evicted)
	itemCount := int64(hyperCache.backend.Count(ctx))

	if evictedCount > 0 {
		hyperCache.StatsCollector.Incr(statItemEvictedCount, evictedCount)
	}

	hyperCache.StatsCollector.Gauge(statItemCount, itemCount)
	hyperCache.StatsCollector.Gauge(statEvictedItemCount, evictedCount)

	hyperCache.logEvictionTick(evicted, itemCount, time.Since(start))
}

// evictInBatches evicts the items held beyond the capacity, at most
// limit of them when limit is not zero. It works in batches so that a
// long pass notices promptly when the cache is stopped.
func (hyperCache *HyperCache[T]) evictInBatches(ctx context.Context, limit uint64) uint64 {
	var evicted uint64

	for ctx.Err() == nil {
		batch := uint64(evictionBatch)
		if limit > 0 {
			batch = min(batch, limit-evicted)
		}

		removed := hyperCache.evictExcess(time.Now(), batch)

		evicted += removed

		if removed < batch || (limit > 0 && evicted >= limit) {
			break
		}
	}

	return evicted
}

// logEvictionTick emits a single-line tick log so operators can grep
// for `eviction tick`. Info when items were evicted, Debug for idle
// ticks — the metric counters cover the idle case so we don't drown
// logs in noise.
func (hyperCache *HyperCache[T]) logEvictionTick(evicted uint64, remaining int64, elapsed time.Duration) {
	if evicted > 0 {
		hyperCache.log().Info(
			"eviction tick",
			slog.Uint64("evicted", evicted),
			slog.Int64("items_remaining", remaining),
			slog.Duration("elapsed", elapsed),
		)

		return
	}

	hyperCache.log().Debug(
		"eviction tick (idle)",
		slog.Int64("items", remaining),
		slog.Duration("elapsed", elapsed),
	)
}

// evictExcess evicts the items the cache holds beyond its capacity and
// returns how many it removed. limit bounds the number of items removed;
// zero means no bound. A cache without a capacity evicts nothing.
//
// Several goroutines may find the cache over its capacity at once: the
// writers that took it there and a background pass. The tracker lets
// them evict no more than the excess between them, so a caller may
// return while another one is still removing the last of it.
func (hyperCache *HyperCache[T]) evictExcess(now time.Time, limit uint64) uint64 {
	var evicted uint64

	for limit == 0 || evicted < limit {
		capacity, err := converters.ToInt(hyperCache.capacity.Load())
		if err != nil || capacity <= 0 {
			break
		}

		_, ok := hyperCache.tracker.EvictAbove(capacity, now, hyperCache.dropEvicted)
		if !ok {
			break
		}

		evicted++
	}

	return evicted
}

// dropEvicted removes an evicted key from the store. The tracker calls
// it with the key's shard locked, so a write to the same key cannot
// land between the algorithm's decision and the removal.
func (hyperCache *HyperCache[T]) dropEvicted(key string) {
	hyperCache.release(hyperCache.store.Take(key))
}

// release settles the accounts for an item that left the store: its
// bytes are no longer allocated, and the item can serve another write.
// It is called with the item's shard locked.
func (hyperCache *HyperCache[T]) release(item *cache.Item, removed bool) {
	if !removed {
		return
	}

	if item.Size != 0 {
		hyperCache.memoryAllocation.Add(-item.Size)
	}

	hyperCache.itemPoolManager.Put(item)
}

// flushInlineEvictions hands the number of items evicted on the write
// path to the stats collector. Counting them one by one would put a
// stats call on every write of a full cache.
func (hyperCache *HyperCache[T]) flushInlineEvictions() {
	evicted := hyperCache.inlineEvictions.Swap(0)
	if evicted > 0 {
		hyperCache.StatsCollector.Incr(statItemEvictedCount, evicted)
	}
}

// SetCapacity sets the capacity of the cache. If the new capacity is smaller than the current number of items in the cache,
// it evicts the excess items from the cache before it returns. A capacity of zero lifts the limit; a negative one is ignored.
//
// For a backend that enforces its own capacity the value is passed on
// and nothing else happens.
func (hyperCache *HyperCache[T]) SetCapacity(ctx context.Context, capacity int) {
	if capacity < 0 {
		return
	}

	hyperCache.capacityMu.Lock()
	defer hyperCache.capacityMu.Unlock()

	previous := hyperCache.capacity.Load()

	if hyperCache.tracker != nil {
		hyperCache.prepareTracking(ctx, previous, capacity)
	}

	hyperCache.backend.SetCapacity(capacity)
	hyperCache.capacity.Store(int64(capacity))

	if hyperCache.tracker == nil {
		return
	}

	if capacity == 0 && previous > 0 {
		hyperCache.stopTracking()

		return
	}

	hyperCache.evictExcess(time.Now(), 0)
}

// prepareTracking readies the key tracker for a new capacity before the
// capacity takes effect: a cache that gets its first limit starts
// tracking the keys it holds, and an algorithm built for a fixed number
// of keys is given room for more.
func (hyperCache *HyperCache[T]) prepareTracking(ctx context.Context, previous int64, capacity int) {
	if capacity == 0 {
		return
	}

	err := hyperCache.tracker.Resize(capacity)
	if err != nil {
		hyperCache.log().Error("eviction algorithm could not be resized", slog.Int("capacity", capacity), slog.Any("error", err))
	}

	if previous > 0 {
		return
	}

	err = hyperCache.startTracking(ctx)
	if err != nil {
		hyperCache.log().Error("stored keys could not be listed; they are not subject to eviction", slog.Any("error", err))
	}
}

// startTracking makes the tracker follow every key the store holds. A
// cache without a capacity tracks nothing, so when it is given one the
// keys already stored are added, least recently written first: the
// algorithms see writes, and a read made in the meantime is none. All
// writes are held off meanwhile: a key stored during the listing would
// otherwise be missed and never be evicted.
func (hyperCache *HyperCache[T]) startTracking(ctx context.Context) error {
	hyperCache.tracker.LockAll()
	defer hyperCache.tracker.UnlockAll()

	// Tracking starts whether or not the listing succeeds: writes from
	// here on must be followed either way.
	hyperCache.tracking = true

	items, err := hyperCache.backend.List(ctx)
	if err != nil {
		return err
	}

	slices.SortFunc(items, func(a, b *cache.Item) int { return a.WrittenAt().Compare(b.WrittenAt()) })

	for _, item := range items {
		hyperCache.tracker.Shard(item.Key).Track(item.Key, item.WrittenAt())
	}

	return nil
}

// stopTracking makes the tracker forget every key: a cache without a
// capacity never evicts, so following its keys would only cost memory.
func (hyperCache *HyperCache[T]) stopTracking() {
	hyperCache.tracker.LockAll()
	defer hyperCache.tracker.UnlockAll()

	hyperCache.tracking = false
	hyperCache.tracker.Reset()
}

// TriggerEviction asks the eviction loop for a pass. It does not wait
// for the pass. A request made while one is pending is dropped: the
// pending pass does what the dropped one would have done.
//
// For a backend that enforces its own capacity there is no loop and the
// call does nothing.
func (hyperCache *HyperCache[T]) TriggerEviction(_ context.Context) {
	if hyperCache.tracker == nil {
		hyperCache.log().Debug("eviction trigger ignored: the backend enforces its own capacity")

		return
	}

	if notify(hyperCache.evictCh) {
		hyperCache.log().Info("eviction triggered", slog.String("source", "manual"))

		return
	}

	// Log at debug — the coalesced trigger is intentional, not an error
	// worth waking the operator over.
	hyperCache.StatsCollector.Incr(statEvictionTriggerDropped, 1)
	hyperCache.log().Debug("eviction trigger coalesced (already pending)")
}

// countForStats converts a count to the type the stats collector takes.
// A count beyond the range of int64 is reported as the largest value.
func countForStats(count uint64) int64 {
	converted, err := converters.ToInt64(count)
	if err != nil {
		return math.MaxInt64
	}

	return converted
}
