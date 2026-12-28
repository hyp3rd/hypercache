package hypercache

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/pkg/backend"
)

// newExpirationBenchCache builds an in-memory cache whose background
// loops stay idle for the length of a benchmark.
func newExpirationBenchCache(b *testing.B) *HyperCache[backend.InMemory] {
	b.Helper()

	config, err := NewConfig[backend.InMemory](constants.InMemoryBackend)
	if err != nil {
		b.Fatal(err)
	}

	config.HyperCacheOptions = []Option[backend.InMemory]{
		WithExpirationInterval[backend.InMemory](time.Hour),
		WithEvictionInterval[backend.InMemory](time.Hour),
	}

	cache, err := New(context.Background(), GetDefaultManager(), config)
	if err != nil {
		b.Fatal(err)
	}

	b.Cleanup(func() { _ = cache.Stop(context.Background()) })

	return cache
}

// BenchmarkExpirationPass_Idle measures one expiration pass over a cache
// in which nothing has expired: the cost every tick pays.
func BenchmarkExpirationPass_Idle(b *testing.B) {
	for _, items := range []int{100_000, 1_000_000} {
		b.Run("items="+strconv.Itoa(items), func(b *testing.B) {
			cache := newExpirationBenchCache(b)
			ctx := context.Background()

			for i := range items {
				_ = cache.Set(ctx, "bench-key-"+strconv.Itoa(i), "value", time.Hour)
			}

			b.ReportAllocs()
			b.ResetTimer()

			for b.Loop() {
				_, err := cache.removeExpired(ctx)
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkExpirationPass_TenPercentExpired measures one expiration pass
// that has to remove a tenth of the cache. The expired items are put
// back outside the timed region.
func BenchmarkExpirationPass_TenPercentExpired(b *testing.B) {
	const (
		items   = 100_000
		expired = items / 10
	)

	cache := newExpirationBenchCache(b)
	ctx := context.Background()

	for i := range items - expired {
		_ = cache.Set(ctx, "bench-key-"+strconv.Itoa(i), "value", time.Hour)
	}

	keys := make([]string, expired)
	for i := range keys {
		keys[i] = "expiring-key-" + strconv.Itoa(i)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		b.StopTimer()

		for _, key := range keys {
			_ = cache.Set(ctx, key, "value", time.Nanosecond)
		}

		letExpire()
		b.StartTimer()

		removed, err := cache.removeExpired(ctx)
		if err != nil {
			b.Fatal(err)
		}

		if removed != expired {
			b.Fatalf("removed %d items, want %d", removed, expired)
		}
	}
}
