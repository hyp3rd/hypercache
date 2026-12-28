// Command list lists the items of a cache, filtered and sorted.
package main

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

const (
	cacheCapacity = 400
	items         = 100
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), hypercache.DefaultTimeout)
	defer cancel()

	// Create a new HyperCache with a capacity of 400
	hyperCache, err := hypercache.NewInMemoryWithDefaults(ctx, cacheCapacity)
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

	// Add 100 items to the cache
	for i := range items {
		key := strconv.Itoa(i)
		val := fmt.Sprintf("val%d", i)

		err = hyperCache.Set(ctx, key, val, time.Minute)
		if err != nil {
			fmt.Fprintf(os.Stderr, "unexpected error: %v\n", err)

			return
		}
	}

	// A selection keeps the items it returns true for. Filters apply in
	// a fixed order whatever order they are passed in: selections first,
	// then the sort field, then the direction.
	withoutEight := backend.WithFilterFunc(func(item *cache.Item) bool { return item.Value != "val8" })
	byExpiration := backend.WithSortBy(hypercache.SortByExpiration.String())
	ascending := backend.WithSortOrderAsc(true)

	listed, err := hyperCache.List(ctx, byExpiration, ascending, withoutEight)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	for _, item := range listed {
		fmt.Fprintln(os.Stdout, item.Key, item.Value)
	}
}
