package benchmark

import (
	"context"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/pkg/backend"
)

const (
	// keyCount is the size of the precomputed key set. It is a power of
	// two so the benchmarks can pick a key with a mask instead of
	// formatting one inside the timed loop.
	keyCount = 1 << 20
	// keyStride spreads consecutive picks of one goroutine over the key
	// set; it is a prime, so every key is visited.
	keyStride = 7919
	// goroutineStride separates the starting points of the goroutines of
	// a parallel benchmark, so they do not all walk the same keys in step.
	goroutineStride = 104729
)

// benchProfile is a small struct value of the kind applications cache.
type benchProfile struct {
	ID      int64
	Name    string
	Email   string
	Tags    []string
	Created time.Time
}

// benchKeys returns n distinct keys built ahead of the timed loop.
func benchKeys(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = "bench-key-" + strconv.Itoa(i)
	}

	return keys
}

// newBenchCache builds an in-memory cache and stops it when the
// benchmark ends.
func newBenchCache(b *testing.B, capacity int, opts ...hypercache.Option[backend.InMemory]) *hypercache.HyperCache[backend.InMemory] {
	b.Helper()

	config, err := hypercache.NewConfig[backend.InMemory](constants.InMemoryBackend)
	if err != nil {
		b.Fatal(err)
	}

	config.HyperCacheOptions = append(config.HyperCacheOptions, opts...)
	config.InMemoryOptions = []backend.Option[backend.InMemory]{
		backend.WithCapacity[backend.InMemory](capacity),
	}

	cache, err := hypercache.New(context.Background(), hypercache.GetDefaultManager(), config)
	if err != nil {
		b.Fatal(err)
	}

	b.Cleanup(func() { _ = cache.Stop(context.Background()) })

	return cache
}

// BenchmarkCore_Set_NewKeys measures inserting keys the cache has not
// seen, with no capacity limit, so nothing is evicted.
func BenchmarkCore_Set_NewKeys(b *testing.B) {
	cache := newBenchCache(b, 0)
	ctx := context.Background()
	keys := benchKeys(keyCount)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; b.Loop(); i++ {
		_ = cache.Set(ctx, keys[i&(keyCount-1)], "value", time.Hour)
	}
}

// benchmarkOverwrite measures replacing the value of keys that are
// already stored.
func benchmarkOverwrite(b *testing.B, value any) {
	b.Helper()

	const stored = 1 << 16

	cache := newBenchCache(b, 0)
	ctx := context.Background()
	keys := benchKeys(stored)

	for _, key := range keys {
		_ = cache.Set(ctx, key, value, time.Hour)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; b.Loop(); i++ {
		_ = cache.Set(ctx, keys[i&(stored-1)], value, time.Hour)
	}
}

func BenchmarkCore_Set_Overwrite_String(b *testing.B) { benchmarkOverwrite(b, "some-value") }

func BenchmarkCore_Set_Overwrite_Int(b *testing.B) { benchmarkOverwrite(b, 42) }

func BenchmarkCore_Set_Overwrite_Struct(b *testing.B) {
	benchmarkOverwrite(b, benchProfile{
		ID:      1,
		Name:    "ann",
		Email:   "ann@example.com",
		Tags:    []string{"a", "b"},
		Created: time.Now(),
	})
}

// benchmarkSetAtCapacity measures inserting new keys into a cache that
// is already full, so every insert has to make room.
func benchmarkSetAtCapacity(b *testing.B, interval time.Duration, algorithm string, shards int) {
	b.Helper()

	const capacity = 10_000

	cache := newBenchCache(b, capacity,
		hypercache.WithEvictionInterval[backend.InMemory](interval),
		hypercache.WithEvictionAlgorithm[backend.InMemory](algorithm),
		hypercache.WithEvictionShardCount[backend.InMemory](shards),
	)
	ctx := context.Background()
	keys := benchKeys(keyCount)

	for i := range capacity {
		_ = cache.Set(ctx, "warm-"+strconv.Itoa(i), "value", time.Hour)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; b.Loop(); i++ {
		_ = cache.Set(ctx, keys[i&(keyCount-1)], "value", time.Hour)
	}
}

func BenchmarkCore_Set_AtCapacity_Inline_LRU(b *testing.B) {
	benchmarkSetAtCapacity(b, 0, "lru", 32)
}

func BenchmarkCore_Set_AtCapacity_Inline_LRU_OneShard(b *testing.B) {
	benchmarkSetAtCapacity(b, 0, "lru", 1)
}

func BenchmarkCore_Set_AtCapacity_Inline_LFU(b *testing.B) {
	benchmarkSetAtCapacity(b, 0, "lfu", 32)
}

func BenchmarkCore_Set_AtCapacity_Inline_Clock(b *testing.B) {
	benchmarkSetAtCapacity(b, 0, "clock", 32)
}

func BenchmarkCore_Set_AtCapacity_Interval_LRU(b *testing.B) {
	benchmarkSetAtCapacity(b, time.Hour, "lru", 32)
}

// BenchmarkCore_Get_Hit measures reading keys that are stored.
func BenchmarkCore_Get_Hit(b *testing.B) {
	const stored = 1 << 16

	cache := newBenchCache(b, 0)
	ctx := context.Background()
	keys := benchKeys(stored)

	for _, key := range keys {
		_ = cache.Set(ctx, key, "value", time.Hour)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; b.Loop(); i++ {
		cache.Get(ctx, keys[i&(stored-1)])
	}
}

// BenchmarkCore_Get_Miss measures reading keys that are not stored.
func BenchmarkCore_Get_Miss(b *testing.B) {
	const probes = 1 << 16

	cache := newBenchCache(b, 0)
	ctx := context.Background()
	keys := benchKeys(probes)

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; b.Loop(); i++ {
		cache.Get(ctx, keys[i&(probes-1)])
	}
}

// BenchmarkCore_GetWithInfo_Hit measures reading a stored key together
// with its metadata.
func BenchmarkCore_GetWithInfo_Hit(b *testing.B) {
	const stored = 1 << 16

	cache := newBenchCache(b, 0)
	ctx := context.Background()
	keys := benchKeys(stored)

	for _, key := range keys {
		_ = cache.Set(ctx, key, "value", time.Hour)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; b.Loop(); i++ {
		cache.GetWithInfo(ctx, keys[i&(stored-1)])
	}
}

// BenchmarkCore_GetOrSet_Hit measures GetOrSet on keys that are stored.
func BenchmarkCore_GetOrSet_Hit(b *testing.B) {
	const stored = 1 << 16

	cache := newBenchCache(b, 0)
	ctx := context.Background()
	keys := benchKeys(stored)

	for _, key := range keys {
		_ = cache.Set(ctx, key, "value", time.Hour)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for i := 0; b.Loop(); i++ {
		_, _ = cache.GetOrSet(ctx, keys[i&(stored-1)], "value", time.Hour)
	}
}

// BenchmarkCore_SetRemove measures a write followed by a delete of the
// same key.
func BenchmarkCore_SetRemove(b *testing.B) {
	cache := newBenchCache(b, 0)
	ctx := context.Background()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = cache.Set(ctx, "key", "value", 0)
		_ = cache.Remove(ctx, "key")
	}
}

// BenchmarkCore_GetParallel_Hit measures concurrent reads spread over
// many keys.
func BenchmarkCore_GetParallel_Hit(b *testing.B) {
	const stored = 1 << 16

	cache := newBenchCache(b, 0)
	ctx := context.Background()
	keys := benchKeys(stored)

	for _, key := range keys {
		_ = cache.Set(ctx, key, "value", time.Hour)
	}

	var starts atomic.Int64

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := int(starts.Add(1)) * goroutineStride

		for pb.Next() {
			cache.Get(ctx, keys[(i*keyStride)&(stored-1)])

			i++
		}
	})
}

// BenchmarkCore_SetParallel_AtCapacity_Inline measures concurrent
// inserts into a full cache that evicts on every write.
func BenchmarkCore_SetParallel_AtCapacity_Inline(b *testing.B) {
	const capacity = 100_000

	cache := newBenchCache(b, capacity,
		hypercache.WithEvictionInterval[backend.InMemory](0),
		hypercache.WithEvictionAlgorithm[backend.InMemory]("lru"),
	)
	ctx := context.Background()
	keys := benchKeys(keyCount)

	for i := range capacity {
		_ = cache.Set(ctx, "warm-"+strconv.Itoa(i), "value", time.Hour)
	}

	var starts atomic.Int64

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := int(starts.Add(1)) * goroutineStride

		for pb.Next() {
			_ = cache.Set(ctx, keys[(i*keyStride)&(keyCount-1)], "value", time.Hour)

			i++
		}
	})
}

// BenchmarkCore_SetParallel_Overwrite measures concurrent writes to
// keys that are already stored.
func BenchmarkCore_SetParallel_Overwrite(b *testing.B) {
	const stored = 1 << 16

	cache := newBenchCache(b, 0)
	ctx := context.Background()
	keys := benchKeys(stored)

	for _, key := range keys {
		_ = cache.Set(ctx, key, "value", time.Hour)
	}

	var starts atomic.Int64

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		i := int(starts.Add(1)) * goroutineStride

		for pb.Next() {
			_ = cache.Set(ctx, keys[(i*keyStride)&(stored-1)], "value", time.Hour)

			i++
		}
	})
}

// BenchmarkCore_SetParallel_NewKeys_WithinCapacity measures concurrent
// inserts of keys the cache has not seen into a cache with room for all
// of them: every key is stored and every key is tracked for eviction.
func BenchmarkCore_SetParallel_NewKeys_WithinCapacity(b *testing.B) {
	const capacity = 16_000_000

	cache := newBenchCache(b, capacity, hypercache.WithEvictionAlgorithm[backend.InMemory]("lru"))
	ctx := context.Background()

	var counter atomic.Uint64

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			_ = cache.Set(ctx, "k"+strconv.FormatUint(counter.Add(1), 10), "v", time.Hour)
		}
	})
}
