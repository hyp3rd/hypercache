// Command size shows how to limit a cache by the size of the values it
// holds and what happens to a write that does not fit.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/pkg/backend"
)

const (
	usersPerList = 100
	// maxCacheSize leaves room for two of the lists this example
	// stores, not for three.
	maxCacheSize  = 24 * 1024
	cacheCapacity = 100000
)

type user struct {
	Name       string
	Age        int
	LastAccess time.Time
	Pass       string
	Email      string
	Phone      string
	IsAdmin    bool
	IsGuest    bool
	IsBanned   bool
}

func generateUsers() []user {
	users := make([]user, 0, usersPerList)

	for i := range usersPerList {
		users = append(users, user{
			Name:       fmt.Sprintf("User%d", i),
			Age:        i,
			LastAccess: time.Now(),
			Pass:       fmt.Sprintf("Pass%d", i),
			Email:      fmt.Sprintf("user%d@example.com", i),
			Phone:      fmt.Sprintf("123456789%d", i),
			IsAdmin:    i%2 == 0,
			IsGuest:    i%3 == 0,
			IsBanned:   i%5 == 0,
		})
	}

	return users
}

// This example demonstrates how to limit the cache by the size of the
// values it holds. A write that would take the cache over the limit is
// rejected with ErrCacheFull; nothing is evicted to make room for it.
func main() {
	ctx := context.Background()

	config, err := hypercache.NewConfig[backend.InMemory](hypercache.InMemoryBackend)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	config.HyperCacheOptions = []hypercache.Option[backend.InMemory]{
		hypercache.WithEvictionInterval[backend.InMemory](0),
		// Values are sized, and Allocation reports the total, only while
		// a maximum cache size is set.
		hypercache.WithMaxCacheSize[backend.InMemory](maxCacheSize),
	}

	config.InMemoryOptions = []backend.Option[backend.InMemory]{
		backend.WithCapacity[backend.InMemory](cacheCapacity),
	}

	cache, err := hypercache.New(ctx, hypercache.GetDefaultManager(), config)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	defer func() { _ = cache.Stop(ctx) }()

	for i := range 3 {
		key := fmt.Sprintf("key-%d", i)

		err = cache.Set(ctx, key, generateUsers(), 0)

		switch {
		case errors.Is(err, hypercache.ErrCacheFull):
			fmt.Fprintln(os.Stdout, key, "does not fit:", err)
		case err != nil:
			fmt.Fprintln(os.Stderr, "unexpected error:", err)

			return

		default:
			fmt.Fprintln(os.Stdout, key, "stored; bytes allocated:", cache.Allocation())
		}
	}

	item, ok := cache.GetWithInfo(ctx, "key-1")
	if ok {
		fmt.Fprintln(os.Stdout, "size of key-1:", item.Size)
	}

	// Replacing a value counts only the difference in size, so a value of
	// the same size always fits, even into a cache that is nearly full.
	err = cache.Set(ctx, "key-1", generateUsers(), 0)
	fmt.Fprintln(os.Stdout, "replacing key-1:", err, "- bytes allocated:", cache.Allocation())

	// Removing an item gives its bytes back, and the third list fits.
	err = cache.Remove(ctx, "key-0")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	err = cache.Set(ctx, "key-2", generateUsers(), 0)
	fmt.Fprintln(os.Stdout, "storing key-2 after removing key-0:", err)

	fmt.Fprintln(os.Stdout, "items:", cache.Count(ctx), "bytes allocated:", cache.Allocation(), "of", cache.MaxCacheSize())
}
