// Command redis shows a cache that keeps its items in Redis: how to connect,
// how to name the cache's keys, what comes back for each type of value, and
// that counting, listing and clearing stay within the cache's own keys.
//
// It expects the Redis server of docker-compose.yml on localhost:6379.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/pkg/backend"
	"github.com/hyp3rd/hypercache/pkg/backend/redis"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

const (
	// redisBackend is the backend type as an application names it.
	redisBackend = "redis"
	// namespace keeps this example's keys apart from anything else in the
	// database: every item is stored as "example:<key>".
	namespace = "example"

	items   = 50
	shown   = 3
	timeout = 10 * time.Second
)

// profile is a value that is not one of the types the backend restores by
// itself; the serializer decides what it comes back as.
type profile struct {
	Name  string `json:"name"`
	Score int    `json:"score"`
}

type redisCache = hypercache.HyperCache[backend.Redis]

func main() {
	err := run()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run() error {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	// The store builds the go-redis client. Pass redis.WithTLSConfig to
	// encrypt the connection: the password is then sent inside TLS.
	redisStore, err := redis.New(
		redis.WithAddr("localhost:6379"),
		redis.WithPassword(
			"k7oMs2G5bc4mRN45jPZjLBZxuMFrCLahvPn648Zwq1lT41gSYZqapBRnSF2L995FaYcZBz8c7xkKXku94HeReDgdwBu1N4CzgfQ94Z504hjfzrST1u0idVkbXe8ust",
		),
		redis.WithDB(0),
	)
	if err != nil {
		return fmt.Errorf("creating the redis store: %w", err)
	}

	defer func() { _ = redisStore.Client.Close() }()

	hyperCache, err := hypercache.New(ctx, hypercache.GetDefaultManager(), &hypercache.Config[backend.Redis]{
		BackendType: redisBackend,
		RedisOptions: []backend.Option[backend.Redis]{
			backend.WithRedisClient(redisStore.Client),
			backend.WithRedisNamespace(namespace),
			// JSON is the default serializer. The typed variant makes
			// a profile come back as a profile instead of a map.
			backend.WithSerializer(backend.NewTypedJSONSerializer[profile]()),
		},
	})
	if err != nil {
		return fmt.Errorf("creating the cache: %w", err)
	}

	defer func() { _ = hyperCache.Stop(ctx) }()

	err = store(ctx, hyperCache)
	if err != nil {
		return err
	}

	err = list(ctx, hyperCache)
	if err != nil {
		return err
	}

	return remove(ctx, hyperCache)
}

// store writes values of several types. Redis expires them by itself when
// their time is up.
func store(ctx context.Context, hyperCache *redisCache) error {
	fmt.Fprintln(os.Stdout, "storing", items, "items for an hour")

	for i := range items {
		err := hyperCache.Set(ctx, fmt.Sprintf("key-%02d", i), fmt.Sprintf("value-%02d", i), time.Hour)
		if err != nil {
			return fmt.Errorf("storing an item: %w", err)
		}
	}

	err := hyperCache.Set(ctx, "answer", int64(items), time.Hour)
	if err != nil {
		return fmt.Errorf("storing a number: %w", err)
	}

	err = hyperCache.Set(ctx, "ann", profile{Name: "Ann", Score: shown}, time.Hour)
	if err != nil {
		return fmt.Errorf("storing a struct: %w", err)
	}

	// Strings, byte slices, booleans and numbers come back as the Go type
	// that was stored; the struct comes back as a struct because of the
	// typed serializer.
	answer, _ := hyperCache.Get(ctx, "answer")
	ann, _ := hyperCache.Get(ctx, "ann")

	fmt.Fprintf(os.Stdout, "answer is a %T: %v\nann is a %T: %+v\n", answer, answer, ann, ann)

	return nil
}

// list counts and lists the cache. Both look at this cache's namespace
// only: other keys in the database are neither counted nor returned.
func list(ctx context.Context, hyperCache *redisCache) error {
	fmt.Fprintln(os.Stdout, "count", hyperCache.Count(ctx))

	listed, err := hyperCache.List(
		ctx,
		backend.WithSortBy("Key"),
		backend.WithFilterFunc(func(item *cache.Item) bool { return item.Value != "value-16" }),
	)
	if err != nil {
		return fmt.Errorf("listing the items: %w", err)
	}

	fmt.Fprintln(os.Stdout, "listed", len(listed), "items sorted by key, without value-16; the first ones:")

	for _, item := range listed[:shown] {
		fmt.Fprintln(os.Stdout, " ", item.Key, item.Value)
	}

	return nil
}

// remove deletes two items and then the rest. Clear deletes the keys of
// the namespace, not the database.
func remove(ctx context.Context, hyperCache *redisCache) error {
	err := hyperCache.Remove(ctx, "key-00", "key-01")
	if err != nil {
		return fmt.Errorf("removing items: %w", err)
	}

	fmt.Fprintln(os.Stdout, "count after removing two items", hyperCache.Count(ctx))

	err = hyperCache.Clear(ctx)
	if err != nil {
		return fmt.Errorf("clearing the cache: %w", err)
	}

	fmt.Fprintln(os.Stdout, "count after clear", hyperCache.Count(ctx))

	return nil
}
