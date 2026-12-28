package hypercache

import (
	"context"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/pkg/backend"
	"github.com/hyp3rd/hypercache/pkg/stats"
)

const (
	// waitFor bounds how long a test waits for a background loop.
	waitFor = 10 * time.Second
	// pollEvery is how often a waiting test looks again.
	pollEvery = time.Millisecond
	// orderSlack is how many positions the eviction order of a cache with
	// several eviction shards may deviate from the order of writes. Keys
	// of different shards written within one clock tick may leave in
	// either order, and a test writes much faster than an application.
	orderSlack = 32
)

// newTestCache builds an in-memory cache with the given capacity and
// stops it when the test ends. The background loops are parked on an
// hour-long interval unless an option says otherwise, so that a test
// decides when a pass runs.
func newTestCache(t *testing.T, capacity int, opts ...Option[backend.InMemory]) *HyperCache[backend.InMemory] {
	t.Helper()

	config, err := NewConfig[backend.InMemory](constants.InMemoryBackend)
	require.NoError(t, err)

	config.HyperCacheOptions = append([]Option[backend.InMemory]{
		WithExpirationInterval[backend.InMemory](time.Hour),
		WithEvictionInterval[backend.InMemory](time.Hour),
		WithEvictionAlgorithm[backend.InMemory](constants.DefaultEvictionAlgorithm),
	}, opts...)
	config.InMemoryOptions = []backend.Option[backend.InMemory]{
		backend.WithCapacity[backend.InMemory](capacity),
	}

	hyperCache, err := New(context.Background(), GetDefaultManager(), config)
	require.NoError(t, err)

	t.Cleanup(func() { _ = hyperCache.Stop(context.Background()) })

	return hyperCache
}

// inline makes a cache evict on the write path.
func inline() Option[backend.InMemory] {
	return WithEvictionInterval[backend.InMemory](0)
}

// algorithm selects the eviction algorithm of a test cache.
func algorithm(name string) Option[backend.InMemory] {
	return WithEvictionAlgorithm[backend.InMemory](name)
}

// oneShard makes a cache order all its keys exactly, so that a test can
// name the key that is evicted next.
func oneShard() Option[backend.InMemory] {
	return WithEvictionShardCount[backend.InMemory](1)
}

// numbered returns the key with the given number.
func numbered(i int) string {
	return "key-" + strconv.Itoa(i)
}

// setNumbered writes the keys numbered from first up to, but not
// including, end.
func setNumbered(t *testing.T, hyperCache *HyperCache[backend.InMemory], first, end int) {
	t.Helper()

	for i := first; i < end; i++ {
		require.NoError(t, hyperCache.Set(t.Context(), numbered(i), i, 0))
	}
}

// storedKeys returns the keys the backend holds, sorted.
func storedKeys(t *testing.T, hyperCache *HyperCache[backend.InMemory]) []string {
	t.Helper()

	items, err := hyperCache.List(t.Context())
	require.NoError(t, err)

	keys := make([]string, 0, len(items))
	for _, item := range items {
		keys = append(keys, item.Key)
	}

	slices.Sort(keys)

	return keys
}

// requireTrackerMatchesStore fails the test unless the key tracker
// follows exactly the keys the backend stores: no key that could never
// be evicted, no key that is tracked without being stored. A cache
// without a capacity tracks nothing.
func requireTrackerMatchesStore(t *testing.T, hyperCache *HyperCache[backend.InMemory]) {
	t.Helper()

	tracked := hyperCache.tracker.Keys()
	slices.Sort(tracked)

	if hyperCache.Capacity() == 0 {
		require.Empty(t, tracked, "a cache without a capacity must not track keys")
		require.Zero(t, hyperCache.tracker.Len())

		return
	}

	stored := storedKeys(t, hyperCache)

	require.Equal(t, stored, tracked, "the tracker and the backend must hold the same keys")
	require.Equal(t, len(stored), hyperCache.tracker.Len())
}

// requireAllocationMatchesStore fails the test unless the bytes the
// cache accounts for equal the sizes of the items it stores.
func requireAllocationMatchesStore(t *testing.T, hyperCache *HyperCache[backend.InMemory]) {
	t.Helper()

	items, err := hyperCache.List(t.Context())
	require.NoError(t, err)

	var total int64

	for _, item := range items {
		total += item.Size
	}

	require.Equal(t, total, hyperCache.Allocation(), "Allocation must equal the sizes of the stored items")
}

// oldestStored returns the lowest number among the stored numbered keys.
func oldestStored(t *testing.T, hyperCache *HyperCache[backend.InMemory]) int {
	t.Helper()

	items, err := hyperCache.List(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, items)

	oldest := -1

	for _, item := range items {
		number, ok := item.Value.(int)
		require.True(t, ok, "unexpected value %v under %q", item.Value, item.Key)

		if oldest < 0 || number < oldest {
			oldest = number
		}
	}

	return oldest
}

// statCount returns how many times a statistic was recorded.
func statCount(hyperCache *HyperCache[backend.InMemory], name constants.Stat) int {
	return statOf(hyperCache, name).Count
}

// statSum returns the sum of the values recorded for a statistic.
func statSum(hyperCache *HyperCache[backend.InMemory], name constants.Stat) int64 {
	return statOf(hyperCache, name).Sum
}

// statOf returns a statistic, or an empty one when nothing was recorded.
func statOf(hyperCache *HyperCache[backend.InMemory], name constants.Stat) stats.Stat {
	recorded, ok := hyperCache.GetStats()[name.String()]
	if !ok || recorded == nil {
		return stats.Stat{}
	}

	return *recorded
}

// waitForPasses blocks until the named loop has run the given number of
// passes.
func waitForPasses(t *testing.T, hyperCache *HyperCache[backend.InMemory], loop constants.Stat, passes int) {
	t.Helper()

	// A pass records its count when it starts and its duration when it
	// ends, so the duration tells that the pass is over.
	duration := statEvictionLoopDuration
	if loop == statExpirationLoopCount {
		duration = statExpirationLoopDuration
	}

	require.Eventually(t, func() bool {
		return statCount(hyperCache, duration) >= passes
	}, waitFor, pollEvery, "the loop did not finish %d passes", passes)
}

// requireConsistent fails the test unless the cache is within its
// capacity, tracks exactly the keys it stores and accounts for exactly
// their bytes. step says what the cache has just been through.
func requireConsistent(t *testing.T, hyperCache *HyperCache[backend.InMemory], step string) {
	t.Helper()

	requireTrackerMatchesStore(t, hyperCache)
	requireAllocationMatchesStore(t, hyperCache)

	capacity := hyperCache.Capacity()
	if count := hyperCache.Count(t.Context()); capacity > 0 && count > capacity {
		t.Fatalf("%s: the cache holds %d items, capacity is %d", step, count, capacity)
	}
}

// letExpire returns once every item written before the call with a time
// to live of a nanosecond has expired. Expiry is a matter of time alone,
// so the wait is exact: nothing else has to happen meanwhile.
func letExpire() {
	time.Sleep(time.Millisecond)
}

// requireExpires waits until the cache reports key as missing.
func requireExpires(t *testing.T, hyperCache *HyperCache[backend.InMemory], key string) {
	t.Helper()

	require.Eventually(t, func() bool {
		_, ok := hyperCache.Get(t.Context(), key)

		return !ok
	}, waitFor, pollEvery, "key %q never expired", key)
}
