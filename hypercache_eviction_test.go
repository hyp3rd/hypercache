package hypercache

import (
	"context"
	"math"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
	"github.com/hyp3rd/hypercache/pkg/eviction"
)

// defaultAlgorithms are the eviction algorithms a cache knows without a
// registry of its own.
func defaultAlgorithms() []string {
	return []string{
		eviction.AlgorithmLRU,
		eviction.AlgorithmLFU,
		eviction.AlgorithmClock,
		eviction.AlgorithmCAWOLFU,
		eviction.AlgorithmARC,
	}
}

// TestEviction_InlineNeverExceedsCapacity writes far more keys than fit
// into a cache that evicts on the write path. After every Set the cache
// holds at most its capacity, with every algorithm and with one or many
// eviction shards, and the tracker follows exactly the stored keys.
func TestEviction_InlineNeverExceedsCapacity(t *testing.T) {
	t.Parallel()

	const capacity = 100

	for _, name := range defaultAlgorithms() {
		for _, shards := range []int{1, 32} {
			t.Run(name+"/shards="+strconv.Itoa(shards), func(t *testing.T) {
				t.Parallel()

				hyperCache := newTestCache(t, capacity, inline(), algorithm(name), WithEvictionShardCount[backend.InMemory](shards))

				writeBeyondCapacity(t, hyperCache, capacity)

				require.Equal(t, capacity, hyperCache.Count(t.Context()), "a full cache holds exactly its capacity")
				requireTrackerMatchesStore(t, hyperCache)
			})
		}
	}
}

// writeBeyondCapacity writes fifty times the capacity in new keys and
// checks after every write that the cache is within its capacity and
// that the key just written can be read.
func writeBeyondCapacity(t *testing.T, hyperCache *HyperCache[backend.InMemory], capacity int) {
	t.Helper()

	for i := range 50 * capacity {
		require.NoError(t, hyperCache.Set(t.Context(), numbered(i), i, 0))

		if count := hyperCache.Count(t.Context()); count > capacity {
			t.Fatalf("after %d writes the cache holds %d items, capacity is %d", i+1, count, capacity)
		}

		if _, ok := hyperCache.Get(t.Context(), numbered(i)); !ok {
			t.Fatalf("key %d is missing right after it was written", i)
		}
	}
}

// TestEviction_FillingToCapacityEvictsNothing writes exactly as many
// keys as fit. All of them stay: the capacity belongs to the cache as a
// whole, however unevenly the keys spread over the eviction shards.
func TestEviction_FillingToCapacityEvictsNothing(t *testing.T) {
	t.Parallel()

	for _, capacity := range []int{10, 100, 1000} {
		hyperCache := newTestCache(t, capacity, inline())

		setNumbered(t, hyperCache, 0, capacity)

		require.Equal(t, capacity, hyperCache.Count(t.Context()))

		for i := range capacity {
			_, ok := hyperCache.Get(t.Context(), numbered(i))
			require.True(t, ok, "capacity %d: key %d was evicted although the cache was never over capacity", capacity, i)
		}
	}
}

// TestEviction_EvictsLeastRecentlyWritten pins the order of "lru" on a
// cache that orders all keys exactly. The key written longest ago goes
// first; writing a key again makes it the newest. Reading a key does not:
// the algorithm sees writes only.
func TestEviction_EvictsLeastRecentlyWritten(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 4, inline(), oneShard())
	ctx := t.Context()

	for _, key := range []string{"a", "b", "c", "d"} {
		require.NoError(t, hyperCache.Set(ctx, key, key, 0))
	}

	// "a" is written again and becomes the newest. "b" is read a hundred
	// times and stays the oldest.
	require.NoError(t, hyperCache.Set(ctx, "a", "a2", 0))

	for range 100 {
		_, ok := hyperCache.Get(ctx, "b")
		require.True(t, ok)
	}

	require.NoError(t, hyperCache.Set(ctx, "e", "e", 0))
	require.Equal(t, []string{"a", "c", "d", "e"}, storedKeys(t, hyperCache), "the least recently written key, b, must go")

	require.NoError(t, hyperCache.Set(ctx, "f", "f", 0))
	require.Equal(t, []string{"a", "d", "e", "f"}, storedKeys(t, hyperCache), "then c")
}

// TestEviction_KeepsNewestKeysAcrossShards checks the order on a cache
// with the default number of eviction shards: after many more writes
// than fit, what is left is the most recently written keys, not a mix
// of old and new ones that depends on how the keys hash.
func TestEviction_KeepsNewestKeysAcrossShards(t *testing.T) {
	t.Parallel()

	const (
		capacity = 1000
		writes   = 50 * capacity
	)

	hyperCache := newTestCache(t, capacity, inline())

	setNumbered(t, hyperCache, 0, writes)

	require.Equal(t, capacity, hyperCache.Count(t.Context()))

	if oldest := oldestStored(t, hyperCache); oldest < writes-capacity-orderSlack {
		t.Fatalf("key %d is still stored after %d writes into a cache of %d: only the newest keys may remain", oldest, writes, capacity)
	}
}

// TestEviction_OnePassRestoresCapacity covers eviction in the
// background. Between two passes the cache may hold more than its
// capacity; one pass brings it back, and it removes the oldest keys, not
// the newest.
func TestEviction_OnePassRestoresCapacity(t *testing.T) {
	t.Parallel()

	const (
		capacity = 1000
		writes   = 5 * capacity
	)

	for _, name := range defaultAlgorithms() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			hyperCache := newTestCache(t, capacity, algorithm(name))

			setNumbered(t, hyperCache, 0, writes)

			require.Equal(t, writes, hyperCache.Count(t.Context()), "nothing is evicted between two passes")
			requireTrackerMatchesStore(t, hyperCache)

			hyperCache.TriggerEviction(t.Context())
			waitForPasses(t, hyperCache, statEvictionLoopCount, 1)

			require.Equal(t, capacity, hyperCache.Count(t.Context()), "one pass must bring the cache back to its capacity")
			require.Equal(t, int64(writes-capacity), statSum(hyperCache, statItemEvictedCount))
			requireTrackerMatchesStore(t, hyperCache)

			requireNewestKept(t, hyperCache, name, writes-capacity-orderSlack)
		})
	}
}

// requireNewestKept fails the test unless the cache evicted its oldest
// keys: every key numbered below oldestAllowed must be gone.
//
// "cawolfu" is held to less. It starts a key at the number of writes
// its sketch has counted for it, and a sketch shares its counters
// between keys: it can take a key written once for one written twice,
// and keeps that key a little longer. Most of what it keeps is still the
// newest keys.
func requireNewestKept(t *testing.T, hyperCache *HyperCache[backend.InMemory], algorithm string, oldestAllowed int) {
	t.Helper()

	items, err := hyperCache.List(t.Context())
	require.NoError(t, err)
	require.NotEmpty(t, items)

	older := 0

	for _, item := range items {
		number, ok := item.Value.(int)
		require.True(t, ok, "unexpected value %v under %q", item.Value, item.Key)

		if number < oldestAllowed {
			older++
		}
	}

	allowed := 0
	if algorithm == eviction.AlgorithmCAWOLFU {
		allowed = len(items) / 10
	}

	if older > allowed {
		t.Fatalf("the cache kept %d of %d keys that are older than key %d and evicted newer ones; at most %d may stay",
			older, len(items), oldestAllowed, allowed)
	}
}

// TestEviction_PassHonorsMaxEvictionCount checks the bound on the work
// of one background pass: a pass removes at most that many items, and
// the cache gets back to its capacity over several passes.
func TestEviction_PassHonorsMaxEvictionCount(t *testing.T) {
	t.Parallel()

	const (
		capacity = 100
		writes   = 250
		perPass  = 60
	)

	hyperCache := newTestCache(t, capacity, WithMaxEvictionCount[backend.InMemory](perPass))

	setNumbered(t, hyperCache, 0, writes)

	for pass, want := range []int{writes - perPass, writes - 2*perPass, capacity} {
		hyperCache.TriggerEviction(t.Context())
		waitForPasses(t, hyperCache, statEvictionLoopCount, pass+1)

		require.Equal(t, want, hyperCache.Count(t.Context()), "item count after pass %d", pass+1)
	}

	requireTrackerMatchesStore(t, hyperCache)
}

// TestEviction_ZeroCapacityIsUnlimited checks that a cache without a
// capacity evicts nothing, whatever else is configured, and that it
// does not track its keys.
func TestEviction_ZeroCapacityIsUnlimited(t *testing.T) {
	t.Parallel()

	const writes = 2000

	for name, mode := range map[string]Option[backend.InMemory]{
		"interval": WithEvictionInterval[backend.InMemory](time.Hour),
		"inline":   inline(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			hyperCache := newTestCache(t, 0, mode, WithMaxEvictionCount[backend.InMemory](64))

			setNumbered(t, hyperCache, 0, writes)

			hyperCache.TriggerEviction(t.Context())
			waitForPasses(t, hyperCache, statEvictionLoopCount, 1)

			require.Equal(t, writes, hyperCache.Count(t.Context()), "an unlimited cache must not evict")
			require.Zero(t, statSum(hyperCache, statItemEvictedCount))
			requireTrackerMatchesStore(t, hyperCache)
		})
	}
}

// TestEviction_BuildingACacheReservesNoMemory builds caches whose
// settings mention very large numbers. Nothing is stored yet, so none of
// them may make the cache allocate memory in proportion: reserving room
// for ten million keys takes hundreds of megabytes.
func TestEviction_BuildingACacheReservesNoMemory(t *testing.T) {
	t.Parallel()

	const (
		huge   = 10_000_000
		budget = 32 << 20
	)

	settings := map[string]struct {
		capacity int
		option   Option[backend.InMemory]
	}{
		"small capacity, huge eviction count": {capacity: 10, option: WithMaxEvictionCount[backend.InMemory](huge)},
		"no capacity, huge eviction count":    {capacity: 0, option: WithMaxEvictionCount[backend.InMemory](huge)},
		"huge capacity":                       {capacity: huge, option: inline()},
	}

	for name, setting := range settings {
		allocated := allocatedBy(func() {
			runtime.KeepAlive(newTestCache(t, setting.capacity, setting.option))
		})

		if allocated > budget {
			t.Errorf("%s: building the cache allocated %d bytes, want at most %d", name, allocated, budget)
		}
	}
}

// measuredRuns is how often allocatedBy runs what it measures.
const measuredRuns = 5

// allocatedBy returns the bytes build allocates, as the least the process
// allocated during one of several runs of it.
//
// The counter is the process's: the tests that run alongside add to it,
// and one of them building something large within the few microseconds
// of a run makes that run read tens of megabytes too high. What they add
// differs from run to run and is never negative; what build allocates is
// there every time. So the lowest reading is the closest to build alone.
func allocatedBy(build func()) uint64 {
	least := uint64(math.MaxUint64)

	for range measuredRuns {
		var before, after runtime.MemStats

		runtime.ReadMemStats(&before)

		build()

		runtime.ReadMemStats(&after)

		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}

	return least
}

// TestEviction_TrackerFollowsEveryChange walks one cache through every
// way a key can enter or leave it and checks after each step that the
// tracker holds exactly the stored keys.
func TestEviction_TrackerFollowsEveryChange(t *testing.T) {
	t.Parallel()

	const capacity = 50

	for _, name := range defaultAlgorithms() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			hyperCache := newTestCache(t, capacity, inline(), algorithm(name), WithMaxCacheSize[backend.InMemory](1<<20))

			walkThroughWrites(t, hyperCache)
			walkThroughExpiry(t, hyperCache)
			walkThroughCapacityChanges(t, hyperCache, capacity)
		})
	}
}

// walkThroughWrites covers writes, overwrites, removals and writes that
// are rejected.
func walkThroughWrites(t *testing.T, hyperCache *HyperCache[backend.InMemory]) {
	t.Helper()

	setNumbered(t, hyperCache, 0, 30)
	requireConsistent(t, hyperCache, "writes below capacity")

	setNumbered(t, hyperCache, 10, 20)
	requireConsistent(t, hyperCache, "overwrites")

	require.NoError(t, hyperCache.Remove(t.Context(), numbered(3), numbered(4), "never-written"))
	requireConsistent(t, hyperCache, "removals, one of a key that was never written")

	require.ErrorIs(t, hyperCache.Set(t.Context(), " ", "value", 0), sentinel.ErrInvalidKey)
	require.ErrorIs(t, hyperCache.Set(t.Context(), "nil-value", nil, 0), sentinel.ErrNilValue)
	requireConsistent(t, hyperCache, "rejected writes")

	setNumbered(t, hyperCache, 100, 400)
	requireConsistent(t, hyperCache, "writes beyond capacity")

	_, err := hyperCache.GetOrSet(t.Context(), "get-or-set", "value", 0)
	require.NoError(t, err)
	requireConsistent(t, hyperCache, "GetOrSet of a new key")
}

// walkThroughExpiry covers an expired key that is read and expired keys
// removed by a pass.
func walkThroughExpiry(t *testing.T, hyperCache *HyperCache[backend.InMemory]) {
	t.Helper()

	require.NoError(t, hyperCache.Set(t.Context(), "short-lived", "value", time.Nanosecond))
	requireExpires(t, hyperCache, "short-lived")
	requireConsistent(t, hyperCache, "an expired key that was read")

	for i := range 10 {
		require.NoError(t, hyperCache.Set(t.Context(), "expiring-"+strconv.Itoa(i), i, time.Nanosecond))
	}

	letExpire()

	expired, err := hyperCache.removeExpired(t.Context())
	require.NoError(t, err)
	require.Positive(t, expired)
	requireConsistent(t, hyperCache, "an expiration pass")
}

// walkThroughCapacityChanges covers a larger and a smaller capacity and
// clearing the cache.
func walkThroughCapacityChanges(t *testing.T, hyperCache *HyperCache[backend.InMemory], capacity int) {
	t.Helper()

	hyperCache.SetCapacity(t.Context(), 2*capacity)
	setNumbered(t, hyperCache, 400, 600)
	requireConsistent(t, hyperCache, "a larger capacity")

	require.Equal(t, 2*capacity, hyperCache.Count(t.Context()), "the cache must fill its new capacity")

	hyperCache.SetCapacity(t.Context(), capacity/2)
	requireConsistent(t, hyperCache, "a smaller capacity")

	require.NoError(t, hyperCache.Clear(t.Context()))
	requireConsistent(t, hyperCache, "Clear")

	require.Zero(t, hyperCache.Count(t.Context()))

	setNumbered(t, hyperCache, 600, 700)
	requireConsistent(t, hyperCache, "writes after Clear")
}

// TestEviction_SetCapacity covers the changes of capacity on a cache in
// use: more room, less room, a first limit and no limit.
func TestEviction_SetCapacity(t *testing.T) {
	t.Parallel()

	t.Run("growing makes room for more keys", func(t *testing.T) {
		t.Parallel()

		hyperCache := newTestCache(t, 10, inline(), oneShard())

		hyperCache.SetCapacity(t.Context(), 1000)
		setNumbered(t, hyperCache, 0, 2000)

		require.Equal(t, 1000, hyperCache.Count(t.Context()))
		require.Equal(t, 1000, oldestStored(t, hyperCache), "the cache must hold the 1000 newest keys")
		requireTrackerMatchesStore(t, hyperCache)
	})

	t.Run("shrinking evicts before it returns", func(t *testing.T) {
		t.Parallel()

		// No pass runs in the background: the capacity change itself
		// has to bring the cache down.
		hyperCache := newTestCache(t, 1000, oneShard())

		setNumbered(t, hyperCache, 0, 1000)
		hyperCache.SetCapacity(t.Context(), 100)

		require.Equal(t, 100, hyperCache.Count(t.Context()))
		require.Equal(t, 900, oldestStored(t, hyperCache), "the oldest keys must go")
		requireTrackerMatchesStore(t, hyperCache)
	})

	t.Run("a first limit applies to the keys already stored", func(t *testing.T) {
		t.Parallel()

		hyperCache := newTestCache(t, 0, inline(), oneShard())

		setNumbered(t, hyperCache, 0, 500)
		hyperCache.SetCapacity(t.Context(), 100)

		require.Equal(t, 100, hyperCache.Count(t.Context()))
		requireTrackerMatchesStore(t, hyperCache)

		// The keys already stored are ranked by the time they were
		// written, which is only as fine as the clock.
		require.GreaterOrEqual(t, oldestStored(t, hyperCache), 400-orderSlack, "the keys written longest ago must go")

		setNumbered(t, hyperCache, 500, 1000)

		require.Equal(t, 100, hyperCache.Count(t.Context()))
		require.Equal(t, 900, oldestStored(t, hyperCache))
		requireTrackerMatchesStore(t, hyperCache)
	})

	t.Run("lifting the limit stops eviction", func(t *testing.T) {
		t.Parallel()

		hyperCache := newTestCache(t, 100, inline())

		setNumbered(t, hyperCache, 0, 100)
		hyperCache.SetCapacity(t.Context(), 0)
		setNumbered(t, hyperCache, 100, 1000)

		require.Equal(t, 1000, hyperCache.Count(t.Context()))
		requireTrackerMatchesStore(t, hyperCache)
	})

	t.Run("a negative capacity is ignored", func(t *testing.T) {
		t.Parallel()

		hyperCache := newTestCache(t, 100, inline())

		hyperCache.SetCapacity(t.Context(), -1)

		require.Equal(t, 100, hyperCache.Capacity())
	})
}

// TestEviction_FirstCapacityRanksStoredKeysByTheirWrites gives a cache
// its first capacity after some of its keys were read. The keys already
// stored are handed to the algorithm in the order they were written: the
// algorithms see writes, not reads, and a key that was read after every
// write is still among the ones written longest ago.
func TestEviction_FirstCapacityRanksStoredKeysByTheirWrites(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 0, inline(), oneShard())
	ctx := t.Context()

	setNumbered(t, hyperCache, 0, 200)

	for i := range 100 {
		_, ok := hyperCache.Get(ctx, numbered(i))
		require.True(t, ok)
	}

	hyperCache.SetCapacity(ctx, 100)

	require.Equal(t, 100, hyperCache.Count(ctx))
	require.GreaterOrEqual(t, oldestStored(t, hyperCache), 100-orderSlack, "the keys written longest ago must go, read or not")
	requireTrackerMatchesStore(t, hyperCache)
}

// TestEviction_CapacityGivenLaterReachesTheAlgorithm starts caches
// without a capacity and gives them one. "arc" and "cawolfu" size what
// they remember of evicted keys by the capacity; a cache that did not
// pass its first capacity on would leave them without that memory, and
// they would evict like an algorithm that has none.
func TestEviction_CapacityGivenLaterReachesTheAlgorithm(t *testing.T) {
	t.Parallel()

	t.Run(eviction.AlgorithmARC, func(t *testing.T) {
		t.Parallel()

		hyperCache := newTestCache(t, 0, inline(), oneShard(), algorithm(eviction.AlgorithmARC))
		ctx := t.Context()

		hyperCache.SetCapacity(ctx, 2)

		// "a" is written twice, "b" once: "c" takes the place of "b".
		// When "b" is written again, ARC remembers having evicted it
		// and keeps it in place of "a". Without that memory it would
		// drop "c", the key written once.
		for _, key := range []string{"a", "b", "a", "c", "b"} {
			require.NoError(t, hyperCache.Set(ctx, key, key, 0))
		}

		require.Equal(t, []string{"b", "c"}, storedKeys(t, hyperCache), "ARC must have recognized the key it evicted")
		requireTrackerMatchesStore(t, hyperCache)
	})

	t.Run(eviction.AlgorithmCAWOLFU, func(t *testing.T) {
		t.Parallel()

		const (
			capacity  = 64
			returning = "returning"
			comebacks = 3
		)

		hyperCache := newTestCache(t, 0, inline(), oneShard(), algorithm(eviction.AlgorithmCAWOLFU))
		ctx := t.Context()

		hyperCache.SetCapacity(ctx, capacity)

		written := 0

		// The key is written again after each eviction and never while
		// it is stored, so only a memory of evicted keys can tell it
		// from the keys written once.
		for range comebacks {
			require.NoError(t, hyperCache.Set(ctx, returning, written, 0))

			for stored := true; stored; _, stored = hyperCache.Get(ctx, returning) {
				require.Less(t, written, 100*capacity, "the key was never evicted")
				require.NoError(t, hyperCache.Set(ctx, numbered(written), written, 0))

				written++
			}
		}

		require.NoError(t, hyperCache.Set(ctx, returning, written, 0))
		setNumbered(t, hyperCache, written, written+2*capacity)

		_, stored := hyperCache.Get(ctx, returning)
		require.True(t, stored, "a key that came back %d times must outlast %d keys written once", comebacks, 2*capacity)
		requireTrackerMatchesStore(t, hyperCache)
	})
}

// churnKeys writes, overwrites, removes and reads keys of a small set,
// some of them with a time to live that has run out by the next step.
func churnKeys(ctx context.Context, hyperCache *HyperCache[backend.InMemory], worker, rounds, universe int) {
	for round := range rounds {
		key := numbered((worker*7919 + round*31) % universe)

		switch round % 8 {
		case 4:
			_ = hyperCache.Remove(ctx, key)
		case 5:
			_, _ = hyperCache.GetOrSet(ctx, key, round, time.Hour)
		case 6:
			hyperCache.Get(ctx, key)
		case 7:
			_ = hyperCache.Set(ctx, key, round, time.Nanosecond)
		default:
			_ = hyperCache.Set(ctx, key, round, 0)
		}
	}
}

// disturb changes the capacity, clears the cache and runs expiration
// passes while other goroutines use the cache.
func disturb(ctx context.Context, hyperCache *HyperCache[backend.InMemory], capacity int) {
	for round := range 40 {
		switch round % 4 {
		case 0:
			hyperCache.SetCapacity(ctx, capacity/2)
		case 1:
			_ = hyperCache.Clear(ctx)
		case 2:
			hyperCache.SetCapacity(ctx, capacity)
		default:
			_, _ = hyperCache.removeExpired(ctx)
		}

		time.Sleep(time.Millisecond)
	}
}

// TestEviction_ConcurrentWritersLeaveNoStrayKeys lets several goroutines
// write, overwrite, remove and read the same keys while the capacity
// changes and the cache is cleared now and then. Afterwards the tracker
// must follow exactly the stored keys, the allocation must equal their
// sizes, and the cache must be within its capacity.
func TestEviction_ConcurrentWritersLeaveNoStrayKeys(t *testing.T) {
	t.Parallel()

	const (
		capacity = 200
		workers  = 8
		rounds   = 4000
		universe = 600
	)

	for _, name := range defaultAlgorithms() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			hyperCache := newTestCache(t, capacity, inline(), algorithm(name), WithMaxCacheSize[backend.InMemory](1<<30))
			ctx := t.Context()

			var wg sync.WaitGroup

			for worker := range workers {
				wg.Go(func() { churnKeys(ctx, hyperCache, worker, rounds, universe) })
			}

			wg.Go(func() { disturb(ctx, hyperCache, capacity) })
			wg.Wait()

			hyperCache.SetCapacity(ctx, capacity)

			requireConsistent(t, hyperCache, "concurrent writers")
		})
	}
}

// TestEviction_RegisteredAlgorithmIsUsed registers an algorithm with a
// registry of the application's own and selects it by name. The cache
// uses it, stays within its capacity and keeps tracker and store in
// step, also when the capacity grows.
func TestEviction_RegisteredAlgorithmIsUsed(t *testing.T) {
	t.Parallel()

	const capacity = 20

	registry := eviction.NewAlgorithmRegistry()
	registry.Register("My-Clock", func(c int) (eviction.IAlgorithm, error) { return eviction.NewClockAlgorithm(c) })
	registry.Register("My-ARC", func(c int) (eviction.IAlgorithm, error) { return eviction.NewARCAlgorithm(c) })

	for name, mode := range map[string]Option[backend.InMemory]{
		"interval": WithEvictionInterval[backend.InMemory](time.Hour),
		"inline":   inline(),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			hyperCache := newTestCache(t, capacity, mode,
				WithEvictionAlgorithmRegistry[backend.InMemory](registry),
				algorithm("my-clock"),
			)

			setNumbered(t, hyperCache, 0, 500)

			require.Equal(t, capacity, hyperCache.Count(t.Context()))
			require.Equal(t, 500-capacity, oldestStored(t, hyperCache), "the registered algorithm evicts in arrival order")
			requireTrackerMatchesStore(t, hyperCache)

			hyperCache.SetCapacity(t.Context(), 3*capacity)
			setNumbered(t, hyperCache, 500, 1000)

			require.Equal(t, 3*capacity, hyperCache.Count(t.Context()))
			requireTrackerMatchesStore(t, hyperCache)

			// An algorithm that remembers keys it no longer holds, as
			// ARC does, is driven like any other registered algorithm:
			// whatever it decides, the cache stays within its capacity
			// and the tracker holds exactly the stored keys. Under its
			// own name, "arc", the cache runs ARC without this detour.
			adaptive := newTestCache(t, capacity, mode,
				WithEvictionAlgorithmRegistry[backend.InMemory](registry),
				algorithm("my-arc"),
			)

			for round := range 4 {
				setNumbered(t, adaptive, round*100, round*100+250)
			}

			require.Equal(t, capacity, adaptive.Count(t.Context()))
			requireTrackerMatchesStore(t, adaptive)
		})
	}
}

// TestEviction_BackendThatOwnsEvictionIsLeftAlone builds a cache on the
// distributed backend with a small capacity and eviction on the write
// path. The cache must not track that backend's keys and must not
// remove anything from it: a removal there is a replicated delete. The
// backend bounds itself, by dropping items locally without a tombstone.
func TestEviction_BackendThatOwnsEvictionIsLeftAlone(t *testing.T) {
	t.Parallel()

	const (
		capacity = 5
		writes   = 50
	)

	config, err := NewConfig[backend.DistMemory](constants.DistMemoryBackend)
	require.NoError(t, err)

	config.HyperCacheOptions = append(config.HyperCacheOptions,
		WithEvictionInterval[backend.DistMemory](0),
		WithMaxCacheSize[backend.DistMemory](1),
	)
	config.DistMemoryOptions = []backend.DistMemoryOption{
		backend.WithDistNode("eviction-owner", "local"),
		backend.WithDistReplication(1),
		backend.WithDistCapacity(capacity),
	}

	hyperCache, err := New(context.Background(), GetDefaultManager(), config)
	require.NoError(t, err)

	t.Cleanup(func() { _ = hyperCache.Stop(context.Background()) })

	require.Nil(t, hyperCache.tracker, "the cache must not track the keys of a backend that owns its eviction")
	require.Nil(t, hyperCache.store)

	for i := range writes {
		require.NoError(t, hyperCache.Set(t.Context(), numbered(i), "value", 0))
	}

	hyperCache.TriggerEviction(t.Context())
	hyperCache.SetCapacity(t.Context(), capacity-1)

	require.Equal(t, capacity-1, hyperCache.Capacity(), "the capacity is passed on to the backend")
	require.Equal(t, capacity-1, hyperCache.Count(t.Context()), "the backend holds what its capacity allows")
	require.Zero(t, hyperCache.Allocation(), "bytes are not accounted for a backend that manages its own memory")
	require.Zero(t, statCount(anyBackend(hyperCache), statEvictionLoopCount), "no eviction pass may run")

	// Everything that left was dropped by the backend. Had the cache
	// removed it, each removal would have left a tombstone.
	metrics, ok := hyperCache.DistMetrics().(backend.DistMetrics)
	require.True(t, ok, "the distributed backend reports its metrics")
	require.EqualValues(t, writes-(capacity-1), metrics.Evictions, "the backend made room by evicting")
	require.Zero(t, metrics.TombstonesActive, "the cache must not delete from a backend that owns its eviction")
}

// anyBackend lets the stat helpers, written for the in-memory cache,
// read the stats of a cache on another backend.
func anyBackend[T backend.IBackendConstrain](hyperCache *HyperCache[T]) *HyperCache[backend.InMemory] {
	return &HyperCache[backend.InMemory]{StatsCollector: hyperCache.StatsCollector}
}

// TestEviction_InlineEvictionsAreCounted checks that items evicted on
// the write path show up in the stats.
func TestEviction_InlineEvictionsAreCounted(t *testing.T) {
	t.Parallel()

	const (
		capacity = 10
		writes   = 110
	)

	hyperCache := newTestCache(t, capacity, inline())

	setNumbered(t, hyperCache, 0, writes)

	require.Equal(t, int64(writes-capacity), statSum(hyperCache, statItemEvictedCount))
}

// TestEviction_AlgorithmNames checks that names are matched without
// regard to case and that a name nobody registered is reported when the
// cache is built: New returns an error and no cache.
func TestEviction_AlgorithmNames(t *testing.T) {
	t.Parallel()

	for _, name := range []string{"lru", "LRU", "Lfu", "CLOCK", "CAWOLFU", "arc", "Arc", " lru "} {
		hyperCache := newTestCache(t, 4, inline(), algorithm(name))

		setNumbered(t, hyperCache, 0, 20)

		require.Equal(t, 4, hyperCache.Count(t.Context()), "algorithm %q", name)
	}

	for _, name := range []string{"FIFO", "RANDOM", "TTL", "LFUDA", "SLRU", "no-such-algorithm"} {
		config, err := NewConfig[backend.InMemory](constants.InMemoryBackend)
		require.NoError(t, err)

		config.HyperCacheOptions = append(config.HyperCacheOptions, algorithm(name))

		hyperCache, err := New(t.Context(), GetDefaultManager(), config)
		require.ErrorIs(t, err, sentinel.ErrAlgorithmNotFound, "algorithm %q", name)
		require.Nil(t, hyperCache, "algorithm %q: New must not return a cache it could not build", name)
	}
}

// TestEviction_ShardCounts checks which shard counts a cache accepts.
func TestEviction_ShardCounts(t *testing.T) {
	t.Parallel()

	for _, shards := range []int{-1, 0, 1, 2, 64} {
		hyperCache := newTestCache(t, 4, inline(), WithEvictionShardCount[backend.InMemory](shards))

		setNumbered(t, hyperCache, 0, 20)

		require.Equal(t, 4, hyperCache.Count(t.Context()), "shard count %d", shards)
	}

	for _, shards := range []int{3, 10, 100} {
		config, err := NewConfig[backend.InMemory](constants.InMemoryBackend)
		require.NoError(t, err)

		config.HyperCacheOptions = append(config.HyperCacheOptions, WithEvictionShardCount[backend.InMemory](shards))

		hyperCache, err := New(t.Context(), GetDefaultManager(), config)
		require.ErrorIs(t, err, sentinel.ErrInvalidCapacity, "shard count %d", shards)
		require.Nil(t, hyperCache, "shard count %d: New must not return a cache it could not build", shards)
	}
}

// TestEviction_StoredKeysSurviveUnrelatedEvictions guards against a
// cache that evicts more than it has to: with room for all but one of
// the keys written, exactly one key may be missing.
func TestEviction_StoredKeysSurviveUnrelatedEvictions(t *testing.T) {
	t.Parallel()

	const capacity = 64

	hyperCache := newTestCache(t, capacity, inline(), oneShard())

	setNumbered(t, hyperCache, 0, capacity+1)

	want := make([]string, 0, capacity)
	for i := 1; i <= capacity; i++ {
		want = append(want, numbered(i))
	}

	slices.Sort(want)

	require.Equal(t, want, storedKeys(t, hyperCache))
}

// addAtOnce lets several goroutines write one new key each at the same
// moment, and requests an eviction pass that runs alongside them.
func addAtOnce(ctx context.Context, hyperCache *HyperCache[backend.InMemory], round, writers int) {
	var (
		wg    sync.WaitGroup
		start = make(chan struct{})
	)

	for writer := range writers {
		wg.Go(func() {
			<-start

			_ = hyperCache.Set(ctx, numbered(round*1000+writer), round, 0)
		})
	}

	hyperCache.TriggerEviction(ctx)
	close(start)
	wg.Wait()
}

// TestEviction_ConcurrentWritersEvictOnlyTheExcess fills a cache and
// then, over and over, lets several goroutines add a new key each at the
// same moment while an eviction pass runs alongside. Every new key must
// push out exactly one old key. A writer and a pass that both act on the
// same surplus item evict two, and the cache ends up below a capacity it
// had the items to fill.
func TestEviction_ConcurrentWritersEvictOnlyTheExcess(t *testing.T) {
	t.Parallel()

	const (
		capacity = 64
		writers  = 8
		rounds   = 400
	)

	for _, name := range defaultAlgorithms() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			hyperCache := newTestCache(t, capacity, inline(), algorithm(name))
			ctx := t.Context()

			setNumbered(t, hyperCache, 0, capacity)

			for round := 1; round <= rounds; round++ {
				addAtOnce(ctx, hyperCache, round, writers)

				if hyperCache.Count(ctx) == capacity {
					continue
				}

				// The pass may still be removing the last surplus item. A
				// cache that lost more than the surplus never gets back.
				require.Eventually(t, func() bool { return hyperCache.Count(ctx) == capacity }, waitFor, pollEvery,
					"round %d: the cache holds %d items, capacity is %d", round, hyperCache.Count(ctx), capacity)
			}

			requireTrackerMatchesStore(t, hyperCache)
		})
	}
}
