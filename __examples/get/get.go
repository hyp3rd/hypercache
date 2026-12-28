// Command get reads items back with Get, GetMultiple and GetOrSet.
package main

import (
	"context"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/hyp3rd/hypercache"
)

const cacheCapacity = 10

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), hypercache.DefaultTimeout)
	defer cancel()

	// Create a new HyperCache with a capacity of 10
	cache, err := hypercache.NewInMemoryWithDefaults(ctx, cacheCapacity)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	// Stop the cache when the program exits
	defer func() {
		stopErr := cache.Stop(ctx)
		if stopErr != nil {
			fmt.Fprintln(os.Stderr, stopErr)
		}
	}()

	log.Println("adding items to the cache")

	// Add 10 items to the cache
	for i := range cacheCapacity {
		key := fmt.Sprintf("key%d", i)
		val := fmt.Sprintf("val%d", i)

		err = cache.Set(ctx, key, val, time.Minute)
		if err != nil {
			fmt.Fprintf(os.Stderr, "unexpected error: %v\n", err)

			return
		}
	}

	log.Println("fetching items from the cache using the `GetMultiple` method, key11 does not exist")

	// Retrieve several items at once. Keys that could not be read come
	// back in the second result, each with the reason.
	items, errs := cache.GetMultiple(ctx, "key1", "key7", "key9", "key11")

	for k, e := range errs {
		log.Printf("error fetching item %s: %s\n", k, e)
	}

	for k, v := range items {
		fmt.Fprintln(os.Stdout, k, v)
	}

	log.Println("fetching items from the cache using the `GetOrSet` method")

	// Retrieve an item, storing the given value first when the key is
	// not in the cache.
	val, err := cache.GetOrSet(ctx, "key11", "val11", time.Minute)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	fmt.Fprintln(os.Stdout, val)

	log.Println("fetching items from the cache using the simple `Get` method")

	item, ok := cache.Get(ctx, "key7")
	if !ok {
		fmt.Fprintln(os.Stdout, "item not found")

		return
	}

	fmt.Fprintln(os.Stdout, item)
}
