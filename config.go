// Package hypercache provides a high-performance, generic caching library with configurable backends and eviction algorithms.
// It supports multiple backend types including in-memory and Redis, with various eviction strategies like LRU, LFU, and more.
// The package is designed to be flexible and extensible, allowing users to customize cache behavior through configuration options.
//
// Example usage:
//
//	cache, err := hypercache.NewInMemoryWithDefaults(ctx, 1000)
//	if err != nil { /* ... */ }
//	defer cache.Stop(ctx)
//
//	err = cache.Set(ctx, "key", "value", time.Hour)
//	value, found := cache.Get(ctx, "key")
//
// For other backends and for tuning, build a Config with NewConfig, add
// options to it and pass it to New.
package hypercache

import (
	"log/slog"
	"strings"
	"time"

	"github.com/hyp3rd/ewrap"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
	"github.com/hyp3rd/hypercache/pkg/eviction"
)

// Config is a struct that wraps all the configuration options to setup `HyperCache` and its backend.
type Config[T backend.IBackendConstrain] struct {
	// BackendType is the type of the backend to use.
	BackendType string
	// InMemoryOptions is a slice of options that can be used to configure the `InMemory`.
	InMemoryOptions []backend.Option[backend.InMemory]
	// RedisOptions is a slice of options that can be used to configure the `Redis`.
	RedisOptions []backend.Option[backend.Redis]
	// RedisClusterOptions is a slice of options to configure the `RedisCluster` backend.
	RedisClusterOptions []backend.Option[backend.RedisCluster]
	// DistMemoryOptions configure the distributed in-memory (sharded) backend.
	DistMemoryOptions []backend.DistMemoryOption
	// HyperCacheOptions is a slice of options that can be used to configure `HyperCache`.
	HyperCacheOptions []Option[T]
}

// NewConfig returns a new `Config` struct with default values:
//   - `InMemoryOptions` is empty
//   - `RedisOptions` is empty
//   - `HyperCacheOptions` is set to:
//     -- `WithExpirationInterval[T](30 * time.Minute)`
//     -- `WithEvictionAlgorithm[T]("lfu")`
//     -- `WithEvictionInterval[T](10 * time.Minute)`
//
// Each of the above options can be overridden by passing a different option to the `NewConfig` function.
// It can be used to configure `HyperCache` and its backend and customize the behavior of the cache.
//
// NewConfig returns sentinel.ErrParamCannotBeEmpty if backendType is empty or
// whitespace-only. Previous versions panicked in that case; v2 returns the
// error so callers can handle invalid configuration without unwinding.
func NewConfig[T backend.IBackendConstrain](backendType string) (*Config[T], error) {
	if strings.TrimSpace(backendType) == "" {
		return nil, ewrap.Wrap(sentinel.ErrParamCannotBeEmpty, "backendType")
	}

	return &Config[T]{
		BackendType:         backendType,
		InMemoryOptions:     []backend.Option[backend.InMemory]{},
		RedisOptions:        []backend.Option[backend.Redis]{},
		RedisClusterOptions: []backend.Option[backend.RedisCluster]{},
		DistMemoryOptions:   []backend.DistMemoryOption{},
		HyperCacheOptions: []Option[T]{
			WithExpirationInterval[T](constants.DefaultExpirationInterval),
			WithEvictionAlgorithm[T]("lfu"),
			WithEvictionInterval[T](constants.DefaultEvictionInterval),
		},
	}, nil
}

// Names of the backends a BackendManager created by GetDefaultManager
// knows. Pass one of them to NewConfig.
const (
	// InMemoryBackend stores items in the memory of this process.
	InMemoryBackend = constants.InMemoryBackend
	// RedisBackend stores items in a Redis server.
	RedisBackend = constants.RedisBackend
	// RedisClusterBackend stores items in a Redis Cluster.
	RedisClusterBackend = constants.RedisClusterBackend
	// DistMemoryBackend stores items in memory and replicates them
	// between the nodes of a cluster.
	DistMemoryBackend = constants.DistMemoryBackend
)

// Defaults a configuration created by NewConfig starts with.
const (
	// DefaultExpirationInterval is how often expired items are removed.
	DefaultExpirationInterval = constants.DefaultExpirationInterval
	// DefaultEvictionInterval is how often the cache is brought back
	// within its capacity.
	DefaultEvictionInterval = constants.DefaultEvictionInterval
	// DefaultEvictionAlgorithm is the algorithm NewInMemoryWithDefaults
	// selects.
	DefaultEvictionAlgorithm = constants.DefaultEvictionAlgorithm
	// DefaultTimeout is a timeout suited to a single cache operation.
	DefaultTimeout = constants.DefaultTimeout
)

// SortingField names an item field List can sort by; pass its String to
// backend.WithSortBy.
type SortingField = constants.SortingField

// Fields List can sort by.
const (
	// SortByKey sorts by the key of the item.
	SortByKey = constants.SortByKey
	// SortBySize sorts by the size of the item in bytes. Sizes are
	// recorded only while a maximum cache size is configured.
	SortBySize = constants.SortBySize
	// SortByLastAccess sorts by the time the item was last accessed.
	SortByLastAccess = constants.SortByLastAccess
	// SortByAccessCount sorts by the number of times the item was accessed.
	SortByAccessCount = constants.SortByAccessCount
	// SortByExpiration sorts by the expiration duration of the item.
	SortByExpiration = constants.SortByExpiration
)

// Option is a function type that can be used to configure the `HyperCache` struct.
type Option[T backend.IBackendConstrain] func(*HyperCache[T])

// ApplyHyperCacheOptions applies the given options to the given cache.
//
// Applied to a cache that is already in use, the options that tune its
// behavior take effect at once and are safe to apply while other
// goroutines use the cache: the eviction and expiration intervals, the
// expiration debounce, the maximum eviction count, the maximum cache
// size and the logger. The options that shape how a cache is built —
// the eviction algorithm and its registry, the eviction shard count,
// the stats collector and the management HTTP server — are ignored once
// the cache has been built.
func ApplyHyperCacheOptions[T backend.IBackendConstrain](cache *HyperCache[T], options ...Option[T]) {
	for _, option := range options {
		option(cache)
	}

	if cache.started.Load() {
		cache.settingsChanged()
	}
}

// WithManagementHTTP enables the optional management HTTP server with the provided address and options.
// addr format example: ":8080" or "127.0.0.1:9090".
func WithManagementHTTP[T backend.IBackendConstrain](addr string, opts ...ManagementHTTPOption) Option[T] {
	return func(cache *HyperCache[T]) {
		if addr == "" || cache.started.Load() { // noop when empty, and once the cache is built
			return
		}

		cache.mgmtHTTP = NewManagementHTTPServer(addr, opts...)
	}
}

// WithMaxCacheSize is an option that sets the maximum size of the cache
// in bytes; zero or less means unlimited.
//
// While a maximum is set, every stored value is sized and Allocation
// reports the sum. A write that would take the sum over the maximum is
// rejected with ErrCacheFull; nothing is evicted to make room for it.
// Replacing a value counts only the difference between the old and the
// new size. Sizing a value other than a string or a byte slice means
// encoding it, which is why it is done only on request.
//
// The maximum applies to backends that keep their items in this process.
// The distributed and the Redis backends manage their own memory.
func WithMaxCacheSize[T backend.IBackendConstrain](maxCacheSize int64) Option[T] {
	return func(cache *HyperCache[T]) {
		// If the max cache size is less than 0, set it to 0.
		cache.maxCacheSize.Store(max(maxCacheSize, 0))
	}
}

// WithEvictionShardCount sets the number of independent eviction-algorithm
// shards. Default 32 (matches pkg/cache/v2.ShardCount). Must be a positive
// power of two; values <= 1 disable sharding (single eviction instance and
// a single lock for all writes).
//
// Sharding does not change what the capacity means or which key is
// evicted: the capacity is that of the whole cache, and the key to go is
// the one the algorithm ranks lowest among all shards. Across shards the
// order of writes is taken from the clock, so two keys written within
// one clock tick may be evicted in either order; with a single shard the
// order is exact. See pkg/eviction.Tracker.
func WithEvictionShardCount[T backend.IBackendConstrain](shardCount int) Option[T] {
	return func(cache *HyperCache[T]) {
		if cache.started.Load() {
			return
		}

		cache.evictionShardCount = shardCount
	}
}

// WithEvictionAlgorithm is an option that sets the eviction algorithm name field of the `HyperCache` struct.
// The eviction algorithm name determines which eviction algorithm will be used to evict items from the cache.
// Names are matched without regard to case. The algorithms available by default are:
//   - "lru" - evicts the item that was written longest ago
//   - "lfu" - evicts the item that was written the fewest times since it was added, the oldest
//     among equals; the count ages, so an item written often long ago does not stay for good
//   - "clock" - second chance: first in, first out, sparing once an item that was written again
//   - "cawolfu" - "lfu" with a memory of how often keys were written that outlives their
//     eviction: a key that keeps coming back is kept longer than a key seen once
//   - "arc" - Adaptive Replacement Cache: balances items written once against items written
//     again, and remembers up to as many evicted keys as the cache holds to learn the balance
//
// The algorithms see writes only. Reading an item does not protect it
// from eviction: "lru" is least recently written, not least recently
// read. A cache that is written only when a read misses writes every
// item once per stay, and "lru", "lfu" and "clock" then all evict in
// the order the items arrived; "cawolfu" and "arc" are the ones that
// tell the keys that come back from the rest. See eviction.CAWOLFU.
//
// Other algorithms can be registered with an eviction.AlgorithmRegistry
// passed to WithEvictionAlgorithmRegistry. New reports a name that is
// not registered.
func WithEvictionAlgorithm[T backend.IBackendConstrain](name string) Option[T] {
	return func(cache *HyperCache[T]) {
		if cache.started.Load() {
			return
		}

		cache.evictionAlgorithmName = name
	}
}

// WithEvictionAlgorithmRegistry sets the registry the eviction algorithm
// name is looked up in. Use it to make an algorithm of your own
// selectable:
//
//	registry := eviction.NewAlgorithmRegistry()
//	registry.Register("mine", newMine)
//
//	config.HyperCacheOptions = append(config.HyperCacheOptions,
//	    hypercache.WithEvictionAlgorithmRegistry[backend.InMemory](registry),
//	    hypercache.WithEvictionAlgorithm[backend.InMemory]("mine"),
//	)
//
// Without this option the cache knows the algorithms of
// eviction.NewAlgorithmRegistry. A nil registry selects those as well.
func WithEvictionAlgorithmRegistry[T backend.IBackendConstrain](registry *eviction.AlgorithmRegistry) Option[T] {
	return func(cache *HyperCache[T]) {
		if cache.started.Load() {
			return
		}

		cache.evictionRegistry = registry
	}
}

// WithStatsCollector is an option that sets the stats collector field of the `HyperCache` struct.
// The stats collector is used to collect statistics about the cache.
func WithStatsCollector[T backend.IBackendConstrain](name string) Option[T] {
	return func(cache *HyperCache[T]) {
		if cache.started.Load() {
			return
		}

		cache.statsCollectorName = name
	}
}

// WithExpirationInterval is an option that sets the expiration interval field of the `HyperCache` struct.
// The expiration interval determines how often the cache will check for and remove expired items.
// Zero or less disables the periodic check; expired items are then
// removed when they are read and when TriggerExpiration is called.
func WithExpirationInterval[T backend.IBackendConstrain](expirationInterval time.Duration) Option[T] {
	return func(cache *HyperCache[T]) {
		cache.expirationInterval.Store(int64(expirationInterval))
	}
}

// WithEvictionInterval is an option that sets the eviction interval field of the `HyperCache` struct.
// The eviction interval determines how often the cache brings itself back within its capacity.
// Between two passes the cache may hold more items than its capacity.
// With an interval of zero there are no passes: a write that takes the
// cache over its capacity evicts before it returns.
func WithEvictionInterval[T backend.IBackendConstrain](evictionInterval time.Duration) Option[T] {
	return func(cache *HyperCache[T]) {
		cache.evictionInterval.Store(int64(evictionInterval))
	}
}

// WithLogger sets the structured logger used by HyperCache for background-
// loop and lifecycle events: eviction-loop trigger, expiration-loop trigger,
// management HTTP server startup, and (when paired with a DistMemory
// backend) the cluster-shape summary at boot.
//
// Defaults to a discard handler so library-mode embedded uses stay silent.
// The hypercache-server binary wires its own slog.Logger here so operators
// see structured JSON for every background task without needing the OTel
// metrics pipeline. Pass nil to reset to the default discard handler.
//
// Note: the DistMemory backend has its own WithDistLogger option for
// distributed-transport events (heartbeat, hint replay, rebalance). The
// two are intentionally separate so an embedded user can silence one
// surface without affecting the other.
func WithLogger[T backend.IBackendConstrain](logger *slog.Logger) Option[T] {
	return func(cache *HyperCache[T]) {
		if logger == nil {
			logger = slog.New(slog.DiscardHandler)
		}

		cache.logger.Store(logger)
	}
}

// WithExpirationTriggerBuffer is kept for compatibility and has no
// effect. Requests for an expiration pass are folded together: while a
// pass runs at most one more is pending, so there is nothing to buffer.
func WithExpirationTriggerBuffer[T backend.IBackendConstrain](size int) Option[T] {
	return func(cache *HyperCache[T]) {
		if cache.started.Load() {
			return
		}

		cache.expirationTriggerBufSize = size
	}
}

// WithExpirationTriggerDebounce sets an optional debounce interval for coalescing expiration triggers.
// Triggers arriving within this interval after the last accepted trigger may be dropped.
func WithExpirationTriggerDebounce[T backend.IBackendConstrain](interval time.Duration) Option[T] {
	return func(cache *HyperCache[T]) {
		cache.expirationDebounce.Store(int64(interval))
	}
}

// WithMaxEvictionCount is an option that sets the max eviction count field of the `HyperCache` struct.
// The max eviction count determines the maximum number of items that can be removed during a single
// background eviction run. With a maximum the cache may need several runs to get back within its
// capacity. Zero, the default, sets no maximum: one run removes as many items as it takes.
//
// The maximum bounds the work of one background run. It does not apply
// to the eviction a write performs when the eviction interval is zero,
// nor to SetCapacity.
func WithMaxEvictionCount[T backend.IBackendConstrain](maxEvictionCount uint) Option[T] {
	return func(cache *HyperCache[T]) {
		cache.maxEvictionCount.Store(uint64(maxEvictionCount))
	}
}
