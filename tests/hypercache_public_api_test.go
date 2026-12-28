package tests

import (
	"context"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/pkg/backend"
	"github.com/hyp3rd/hypercache/pkg/eviction"
)

// The tests in this file use nothing but what the module exports, the
// way an application outside the module has to. They import no internal
// package: if one of them stops compiling, something an application
// needs is no longer reachable.

// newPublicCache builds an in-memory cache from exported names only.
func newPublicCache(t *testing.T, capacity int, opts ...hypercache.Option[backend.InMemory]) *hypercache.HyperCache[backend.InMemory] {
	t.Helper()

	config, err := hypercache.NewConfig[backend.InMemory](hypercache.InMemoryBackend)
	require.NoError(t, err)

	config.HyperCacheOptions = append(config.HyperCacheOptions, opts...)
	config.InMemoryOptions = []backend.Option[backend.InMemory]{
		backend.WithCapacity[backend.InMemory](capacity),
	}

	cache, err := hypercache.New(context.Background(), hypercache.GetDefaultManager(), config)
	require.NoError(t, err)

	t.Cleanup(func() { _ = cache.Stop(context.Background()) })

	return cache
}

// TestPublicAPI_ErrorsCanBeMatched checks that the errors a cache
// returns can be told apart with errors.Is and exported values.
func TestPublicAPI_ErrorsCanBeMatched(t *testing.T) {
	t.Parallel()

	cache := newPublicCache(t, 10, hypercache.WithMaxCacheSize[backend.InMemory](8))
	ctx := t.Context()

	require.ErrorIs(t, cache.Set(ctx, "", "value", 0), hypercache.ErrInvalidKey)
	require.ErrorIs(t, cache.Set(ctx, "key", nil, 0), hypercache.ErrNilValue)
	require.ErrorIs(t, cache.Set(ctx, "key", "value", -time.Second), hypercache.ErrInvalidExpiration)
	require.ErrorIs(t, cache.Set(ctx, "key", "a value of more than eight bytes", 0), hypercache.ErrCacheFull)

	_, failed := cache.GetMultiple(ctx, "absent")
	require.ErrorIs(t, failed["absent"], hypercache.ErrKeyNotFound)

	require.NoError(t, cache.Set(ctx, "number", 42, 0))

	_, err := hypercache.NewTyped[backend.InMemory, string](cache).GetTyped(ctx, "number")
	require.ErrorIs(t, err, hypercache.ErrTypeMismatch)

	_, err = hypercache.NewConfig[backend.InMemory]("")
	require.ErrorIs(t, err, hypercache.ErrParamCannotBeEmpty)

	config, err := hypercache.NewConfig[backend.InMemory](hypercache.InMemoryBackend)
	require.NoError(t, err)

	config.HyperCacheOptions = append(config.HyperCacheOptions, hypercache.WithEvictionAlgorithm[backend.InMemory]("no-such-algorithm"))

	_, err = hypercache.New(ctx, hypercache.GetDefaultManager(), config)
	require.ErrorIs(t, err, hypercache.ErrAlgorithmNotFound)

	canceled, cancel := context.WithCancel(ctx)
	cancel()

	require.ErrorIs(t, cache.Remove(canceled, "number"), hypercache.ErrTimeoutOrCanceled)
}

// TestPublicAPI_DistributedRefusalsCanBeMatched checks that what a
// distributed cache refuses can be told apart with exported values.
func TestPublicAPI_DistributedRefusalsCanBeMatched(t *testing.T) {
	t.Parallel()

	config, err := hypercache.NewConfig[backend.DistMemory](hypercache.DistMemoryBackend)
	require.NoError(t, err)

	config.DistMemoryOptions = []backend.DistMemoryOption{
		backend.WithDistNode("public-api", "local"),
		backend.WithDistReplication(1),
		// A node on its own is below this minimum.
		backend.WithDistMinClusterSize(2),
	}

	cache, err := hypercache.New(t.Context(), hypercache.GetDefaultManager(), config)
	require.NoError(t, err)

	t.Cleanup(func() { _ = cache.Stop(context.Background()) })

	ctx := t.Context()

	tooLong := strings.Repeat("k", backend.MaxDistKeyBytes+1)

	require.ErrorIs(t, cache.Set(ctx, tooLong, "value", 0), hypercache.ErrKeyTooLong)
	require.ErrorIs(t, cache.Set(ctx, "key", "value", 0), hypercache.ErrClusterTooSmall)
	require.ErrorIs(t, cache.Remove(ctx, "key"), hypercache.ErrClusterTooSmall)
}

// TestPublicAPI_CapacityIsHonored is the short version of what a cache
// with a capacity promises: it holds no more items than that, and what
// it keeps is what was written last.
func TestPublicAPI_CapacityIsHonored(t *testing.T) {
	t.Parallel()

	const (
		capacity = 100
		writes   = 1000
	)

	cache := newPublicCache(t, capacity,
		hypercache.WithEvictionInterval[backend.InMemory](0),
		hypercache.WithEvictionAlgorithm[backend.InMemory](eviction.AlgorithmLRU),
		hypercache.WithEvictionShardCount[backend.InMemory](1),
	)
	ctx := t.Context()

	for i := range writes {
		require.NoError(t, cache.Set(ctx, "key-"+strconv.Itoa(i), i, 0))
		require.LessOrEqual(t, cache.Count(ctx), capacity)
	}

	// The keys left are the ones written last. They all have the same
	// length, so sorting by key lists them in the order of writing.
	items, err := cache.List(ctx,
		backend.WithSortOrderAsc(false),
		backend.WithSortBy(hypercache.SortByKey.String()),
	)
	require.NoError(t, err)
	require.Len(t, items, capacity)

	for position, item := range items {
		require.Equal(t, writes-1-position, item.Value, "the cache must hold the %d keys written last", capacity)
	}
}

// oldestFirst is an eviction algorithm written outside the module: it
// evicts keys in the order they were first written.
type oldestFirst struct {
	keys []string
}

func (a *oldestFirst) Set(key string, _ any) {
	if !slices.Contains(a.keys, key) {
		a.keys = append(a.keys, key)
	}
}

func (a *oldestFirst) Get(key string) (any, bool) {
	return nil, slices.Contains(a.keys, key)
}

func (a *oldestFirst) Delete(key string) {
	a.keys = slices.DeleteFunc(a.keys, func(held string) bool { return held == key })
}

func (a *oldestFirst) Evict() (string, bool) {
	if len(a.keys) == 0 {
		return "", false
	}

	key := a.keys[0]

	a.keys = a.keys[1:]

	return key, true
}

// TestPublicAPI_CustomEvictionAlgorithm registers an algorithm of the
// application's own and selects it by name.
func TestPublicAPI_CustomEvictionAlgorithm(t *testing.T) {
	t.Parallel()

	registry := eviction.NewAlgorithmRegistry()
	registry.Register("oldest-first", func(int) (eviction.IAlgorithm, error) { return &oldestFirst{}, nil })

	cache := newPublicCache(t, 3,
		hypercache.WithEvictionInterval[backend.InMemory](0),
		hypercache.WithEvictionAlgorithmRegistry[backend.InMemory](registry),
		hypercache.WithEvictionAlgorithm[backend.InMemory]("oldest-first"),
	)
	ctx := t.Context()

	for _, key := range []string{"a", "b", "c"} {
		require.NoError(t, cache.Set(ctx, key, key, 0))
	}

	// Writing "a" again does not matter to this algorithm: "a" was
	// written first and goes first.
	require.NoError(t, cache.Set(ctx, "a", "a2", 0))
	require.NoError(t, cache.Set(ctx, "d", "d", 0))

	_, ok := cache.Get(ctx, "a")
	require.False(t, ok, "the registered algorithm decides what is evicted")
	require.Equal(t, 3, cache.Count(ctx))

	for _, key := range []string{"b", "c", "d"} {
		_, ok := cache.Get(ctx, key)
		require.True(t, ok, "key %q", key)
	}
}

// TestPublicAPI_ListSortsBySize sorts by the size recorded while a
// maximum cache size is set.
func TestPublicAPI_ListSortsBySize(t *testing.T) {
	t.Parallel()

	cache := newPublicCache(t, 0, hypercache.WithMaxCacheSize[backend.InMemory](1<<20))
	ctx := t.Context()

	for _, value := range []string{"ccc", "a", "bb"} {
		require.NoError(t, cache.Set(ctx, value, value, 0))
	}

	items, err := cache.List(ctx, backend.WithSortBy(hypercache.SortBySize.String()))
	require.NoError(t, err)
	require.Len(t, items, 3)

	for position, want := range []string{"a", "bb", "ccc"} {
		require.Equal(t, want, items[position].Key)
		require.Equal(t, int64(len(want)), items[position].Size)
	}

	require.Equal(t, int64(6), cache.Allocation())
}
