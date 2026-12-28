// Command eviction shows how a cache makes room once it holds more items
// than its capacity: in the background at an interval, or as part of the
// write that exceeds the capacity.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/pkg/backend"
)

const (
	cacheCapacity    = 10
	itemsToAdd       = 15
	evictionInterval = 200 * time.Millisecond
	// waitForEviction is how long the example waits for a background
	// eviction pass before it gives up.
	waitForEviction = 5 * time.Second
	// pollInterval is how often the example looks at the item count
	// while it waits.
	pollInterval = 50 * time.Millisecond
)

// This example demonstrates how to setup eviction of items from the cache.
func main() {
	ctx := context.Background()

	fmt.Fprintln(os.Stdout, "eviction in the background, every", evictionInterval)
	executeExample(ctx, evictionInterval)

	fmt.Fprintln(os.Stdout)
	fmt.Fprintln(os.Stdout, "eviction as part of the write that exceeds the capacity")
	executeExample(ctx, 0)
}

// executeExample fills a cache beyond its capacity and shows what is
// left once the cache has made room. With an interval, the cache may
// hold more than its capacity until the next pass; with an interval of
// zero it never does.
func executeExample(ctx context.Context, interval time.Duration) {
	config, err := hypercache.NewConfig[backend.InMemory](hypercache.InMemoryBackend)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	config.HyperCacheOptions = []hypercache.Option[backend.InMemory]{
		hypercache.WithEvictionInterval[backend.InMemory](interval),
		// "lru" evicts the item that was written longest ago. Reading an
		// item does not protect it: the algorithm sees writes only.
		hypercache.WithEvictionAlgorithm[backend.InMemory]("lru"),
	}

	config.InMemoryOptions = []backend.Option[backend.InMemory]{
		backend.WithCapacity[backend.InMemory](cacheCapacity),
	}

	cache, err := hypercache.New(ctx, hypercache.GetDefaultManager(), config)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	// Stop the background loops when the example is done.
	defer func() { _ = cache.Stop(ctx) }()

	fmt.Fprintln(os.Stdout, "capacity:", cache.Capacity())

	for i := range itemsToAdd {
		err = cache.Set(ctx, fmt.Sprintf("key%02d", i), fmt.Sprintf("val%02d", i), time.Minute)
		if err != nil {
			fmt.Fprintln(os.Stderr, "unexpected error:", err)

			return
		}
	}

	fmt.Fprintln(os.Stdout, "items right after adding", itemsToAdd, "of them:", cache.Count(ctx))

	if interval > 0 && !waitUntilWithinCapacity(ctx, cache) {
		fmt.Fprintln(os.Stderr, "the eviction loop did not run in time")

		return
	}

	fmt.Fprintln(os.Stdout, "items once the cache has made room:", cache.Count(ctx))

	// What is left is what was written last.
	items, err := cache.List(ctx, backend.WithSortBy(hypercache.SortByKey.String()))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	for _, item := range items {
		fmt.Fprintln(os.Stdout, item.Key, item.Value)
	}
}

// waitUntilWithinCapacity polls until a background pass has brought the
// cache back within its capacity.
func waitUntilWithinCapacity(ctx context.Context, cache *hypercache.HyperCache[backend.InMemory]) bool {
	deadline := time.Now().Add(waitForEviction)

	for cache.Count(ctx) > cache.Capacity() {
		if time.Now().After(deadline) {
			return false
		}

		time.Sleep(pollInterval)
	}

	return true
}
