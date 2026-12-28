// Command stats fills a cache past its capacity, lets it evict, and
// prints what is left together with the statistics the cache recorded.
//
// The cache evicts in the background here, at an interval. Between two
// cycles it may hold more than its capacity; each cycle brings it back.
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
	cacheCapacity = 100
	itemsWritten  = 300
	// evictionInterval is how often the cache is brought back within
	// its capacity. The default is ten minutes; an example cannot wait
	// that long.
	evictionInterval = time.Second
	// evictionWait is long enough for an eviction cycle to have run.
	evictionWait = 3 * evictionInterval
	// runTimeout bounds the whole program, the wait included.
	runTimeout = 10 * evictionWait
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), runTimeout)
	defer cancel()

	hyperCache, err := newCache(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	// Stop the cache when the program exits
	defer func() {
		stopErr := hyperCache.Stop(ctx)
		if stopErr != nil {
			fmt.Fprintln(os.Stderr, stopErr)
		}
	}()

	fmt.Fprintf(os.Stdout, "Adding %d items to the cache\n", itemsWritten)

	for i := range itemsWritten {
		err = hyperCache.Set(ctx, fmt.Sprintf("key%d", i), fmt.Sprintf("val%d", i), time.Minute)
		if err != nil {
			fmt.Fprintf(os.Stderr, "unexpected error: %v\n", err)

			return
		}
	}

	fmt.Fprintln(os.Stdout, "Sleeping to allow the cache to run its eviction cycle")
	time.Sleep(evictionWait)

	list, err := hyperCache.List(ctx)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	fmt.Fprintf(os.Stdout, "Printing the list of items in the cache (should be %v items)\n\n", hyperCache.Capacity())

	for i, item := range list {
		fmt.Fprintln(os.Stdout, i, item.Value)
	}

	fmt.Fprintf(os.Stdout, "\nDisplaying the stats the cache recorded while it evicted down to %v items\n\n", hyperCache.Capacity())

	printStats(hyperCache)
}

// newCache builds an in-memory cache that evicts in the background.
func newCache(ctx context.Context) (*hypercache.HyperCache[backend.InMemory], error) {
	config, err := hypercache.NewConfig[backend.InMemory](hypercache.InMemoryBackend)
	if err != nil {
		return nil, err
	}

	config.HyperCacheOptions = []hypercache.Option[backend.InMemory]{
		hypercache.WithEvictionInterval[backend.InMemory](evictionInterval),
		hypercache.WithEvictionAlgorithm[backend.InMemory](hypercache.DefaultEvictionAlgorithm),
		hypercache.WithExpirationInterval[backend.InMemory](hypercache.DefaultExpirationInterval),
	}

	config.InMemoryOptions = []backend.Option[backend.InMemory]{
		backend.WithCapacity[backend.InMemory](cacheCapacity),
	}

	return hypercache.New(ctx, hypercache.GetDefaultManager(), config)
}

// printStats prints every statistic the cache recorded.
func printStats(hyperCache *hypercache.HyperCache[backend.InMemory]) {
	for stat, statData := range hyperCache.GetStats() {
		fmt.Fprintf(os.Stdout, "# Stat: %s\n", stat)
		fmt.Fprintf(os.Stdout, "Mean: %f\n", statData.Mean)
		fmt.Fprintf(os.Stdout, "Median: %f\n", statData.Median)
		fmt.Fprintf(os.Stdout, "Min: %d\n", statData.Min)
		fmt.Fprintf(os.Stdout, "Max: %d\n", statData.Max)
		fmt.Fprintf(os.Stdout, "Values: %v\n", statData.Values)
		fmt.Fprintf(os.Stdout, "Count: %d\n", statData.Count)
		fmt.Fprintf(os.Stdout, "Sum: %d\n", statData.Sum)
		fmt.Fprintf(os.Stdout, "Variance: %f\n\n", statData.Variance)
	}
}
