package hypercache

// Copyright 2023 F. All rights reserved.
// Use of this source code is governed by a Mozilla Public License 2.0
// license that can be found in the LICENSE file.
// HyperCache is a cache implementation for Go that supports multiple backends with the expiration and eviction of items.
// It can be used as a standalone cache or as a cache middleware for a service.
// It can implement a service interface to interact with the cache with middleware support (default or custom).

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/internal/introspect"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
	"github.com/hyp3rd/hypercache/pkg/eviction"
	"github.com/hyp3rd/hypercache/pkg/stats"
)

// Errors returned by the cache. They are the values the packages of this
// module use internally, exported here so that code outside the module
// can match them with errors.Is.
var (
	// ErrInvalidBackendType is returned when the backend type of a
	// configuration does not match the cache it is used for.
	ErrInvalidBackendType = sentinel.ErrInvalidBackendType
	// ErrInvalidKey is returned for a key that is empty or blank.
	ErrInvalidKey = sentinel.ErrInvalidKey
	// ErrKeyNotFound is returned when a key is not in the cache.
	ErrKeyNotFound = sentinel.ErrKeyNotFound
	// ErrNilValue is returned when a nil value is stored.
	ErrNilValue = sentinel.ErrNilValue
	// ErrKeyExpired reports a key that is in the cache but has expired.
	// The cache treats such a key as missing and does not return this
	// error itself; it is exported for backends and callers that use it.
	ErrKeyExpired = sentinel.ErrKeyExpired
	// ErrInvalidExpiration is returned for a negative expiration.
	ErrInvalidExpiration = sentinel.ErrInvalidExpiration
	// ErrInvalidCapacity is returned for a negative capacity, and for an
	// eviction shard count that is not a power of two.
	ErrInvalidCapacity = sentinel.ErrInvalidCapacity
	// ErrAlgorithmNotFound is returned when the configured eviction
	// algorithm is not registered.
	ErrAlgorithmNotFound = sentinel.ErrAlgorithmNotFound
	// ErrStatsCollectorNotFound is returned when the configured stats
	// collector is not registered.
	ErrStatsCollectorNotFound = sentinel.ErrStatsCollectorNotFound
	// ErrParamCannotBeEmpty is returned when a required parameter is empty.
	ErrParamCannotBeEmpty = sentinel.ErrParamCannotBeEmpty
	// ErrInvalidSize is returned when the size of a value cannot be
	// computed, for example because the value refers to itself.
	ErrInvalidSize = sentinel.ErrInvalidSize
	// ErrCacheFull is returned when a write would exceed the maximum
	// cache size.
	ErrCacheFull = sentinel.ErrCacheFull
	// ErrBackendNotFound is returned when the configured backend type is
	// not registered.
	ErrBackendNotFound = sentinel.ErrBackendNotFound
	// ErrTimeoutOrCanceled is returned when the context of an operation
	// is done before the operation ran.
	ErrTimeoutOrCanceled = sentinel.ErrTimeoutOrCanceled
	// ErrTypeMismatch is returned by Typed when a stored value does not
	// have the type the caller asked for.
	ErrTypeMismatch = sentinel.ErrTypeMismatch
	// ErrDraining is returned by writes to a distributed node that is
	// shutting down.
	ErrDraining = sentinel.ErrDraining
	// ErrNotOwner is returned when a distributed node does not own a key.
	ErrNotOwner = sentinel.ErrNotOwner
	// ErrQuorumFailed is returned when a distributed operation does not
	// reach the configured consistency level.
	ErrQuorumFailed = sentinel.ErrQuorumFailed
	// ErrClusterTooSmall is returned by writes to a distributed node that
	// sees fewer cluster members than backend.WithDistMinClusterSize
	// asks for. Nothing was written.
	ErrClusterTooSmall = sentinel.ErrClusterTooSmall
	// ErrKeyTooLong is returned by writes to a distributed cache for a
	// key of more than backend.MaxDistKeyBytes bytes.
	ErrKeyTooLong = sentinel.ErrKeyTooLong
	// ErrNoOtherMember is returned by DistDecommission when the node
	// sees no other member to hand its data to. Nothing changed.
	ErrNoOtherMember = sentinel.ErrNoOtherMember
)

// Names of the statistics the cache records with its stats collector.
const (
	statEvictionLoopCount    constants.Stat = "eviction_loop_count"
	statEvictionLoopDuration constants.Stat = "eviction_loop_duration"
	statItemEvictedCount     constants.Stat = "item_evicted_count"
	statEvictedItemCount     constants.Stat = "evicted_item_count"
	statItemCount            constants.Stat = "item_count"

	statExpirationLoopCount    constants.Stat = "expiration_loop_count"
	statExpirationLoopDuration constants.Stat = "expiration_loop_duration"
	statItemExpiredCount       constants.Stat = "item_expired_count"
	statExpiredItemCount       constants.Stat = "expired_item_count"

	// statExpirationTriggerDropped counts requests for an expiration
	// pass that were not queued: one was pending already, or the
	// request fell inside the debounce interval.
	statExpirationTriggerDropped constants.Stat = "expiration_trigger_dropped_count"
	// statEvictionTriggerDropped counts requests for an eviction pass
	// that were not queued because one was pending already.
	statEvictionTriggerDropped constants.Stat = "eviction_trigger_dropped_count"
)

// HyperCache stores items with a key and optional expiration. It supports multiple backends
// and eviction algorithms. Configuration is provided via the Config struct using With* options.
//
// File layout (this package):
//   - hypercache.go            type, constructors (New, NewInMemoryWithDefaults), Stop, accessors
//   - hypercache_construct.go  backend resolution, base init, stats config, validation, background jobs
//   - hypercache_io.go         Set/Get/GetWithInfo/GetOrSet/GetMultiple/Remove/Clear/List
//   - hypercache_eviction.go   eviction loop + key tracking + SetCapacity + TriggerEviction
//   - hypercache_expiration.go expiration loop + trigger coalescing + TriggerExpiration
//   - hypercache_dist.go       DistMemory-only inspection methods
//
// Capacity and eviction:
//
// The in-memory backend holds what it is given; the cache keeps it within
// its capacity. Every key the backend stores is tracked in an eviction
// algorithm, and when the cache holds more items than its capacity the
// algorithm names the ones to remove. A capacity of zero means unlimited:
// nothing is tracked and nothing is evicted. With an eviction interval of
// zero the cache evicts as part of the write that exceeded the capacity;
// with an interval it evicts in the background, and the item count is back
// within the capacity after each pass.
//
// Backends that enforce their own capacity (backend.EvictionOwner: the
// distributed and the Redis backends) are left alone: the cache neither
// tracks their keys nor evicts from them.
//
// Background loops, one goroutine each, stopped by Stop:
//   - expiration loop: scans for expired items every expirationInterval
//     and on demand; requests made while a pass runs are folded into one
//   - eviction loop: brings the cache back within capacity every
//     evictionInterval and on demand
type HyperCache[T backend.IBackendConstrain] struct {
	backend             backend.IBackend[T]               // backend used to store items
	cacheBackendChecker introspect.CacheBackendChecker[T] // backend type helper
	itemPoolManager     *cache.ItemPoolManager            // recycles the items of replaced and removed keys

	// store is the backend seen as a store of items held in this
	// process. It is nil for backends that keep their items elsewhere or
	// manage them themselves; those are driven through the backend
	// interface alone, without key tracking or byte accounting.
	store localStore
	// tracker follows the keys held in store and names the next one to
	// evict. Its shard locks also serialize every change to a key: the
	// item, its place in the tracker and its bytes in memoryAllocation
	// change under the lock of the key's shard. It is nil exactly when
	// store is.
	tracker *eviction.Tracker
	// tracking is set while the cache has a capacity and therefore
	// tracks its keys. It changes only with every tracker shard locked
	// and is read with at least one of them locked.
	tracking bool
	// backendExpires is set for a backend that drops expired items by
	// itself. No expiration pass runs for it. It is written once, before
	// the cache is used.
	backendExpires bool
	// capacity mirrors the capacity of the backend for the write path.
	capacity atomic.Int64
	// capacityMu serializes SetCapacity calls.
	capacityMu sync.Mutex

	// Settings an option may change while the cache is in use.
	expirationInterval atomic.Int64                // interval of the expiration loop, in nanoseconds
	evictionInterval   atomic.Int64                // interval of the eviction loop, in nanoseconds
	expirationDebounce atomic.Int64                // minimum time between accepted expiration requests, in nanoseconds
	maxEvictionCount   atomic.Uint64               // most items one background eviction pass removes; 0 = as many as needed
	maxCacheSize       atomic.Int64                // most bytes the cache accounts for; 0 = unlimited
	inlineEviction     atomic.Bool                 // evict as part of the write that exceeds the capacity
	logger             atomic.Pointer[slog.Logger] // structured logger; a discard logger unless WithLogger is used

	// Settings that take effect when the cache is built. Options that
	// set them are ignored once started is set.
	evictionAlgorithmName    string                      // name of eviction algorithm
	evictionShardCount       int                         // number of tracker shards (default 32; <=1 disables sharding)
	evictionRegistry         *eviction.AlgorithmRegistry // where the algorithm name is looked up; nil = the default algorithms
	statsCollectorName       string                      // configured stats collector name
	expirationTriggerBufSize int                         // kept for WithExpirationTriggerBuffer; one pending request is all there is
	mgmtHTTP                 *ManagementHTTPServer       // optional management HTTP server
	started                  atomic.Bool

	// memoryAllocation is the sum of the sizes of the stored items.
	memoryAllocation atomic.Int64
	// inlineEvictions counts items evicted on the write path since the
	// count was last handed to the stats collector.
	inlineEvictions atomic.Int64

	// Background work.
	expirationTriggerCh   chan struct{}  // pending request for an expiration pass
	evictCh               chan struct{}  // pending request for an eviction pass
	expirationSettingsCh  chan struct{}  // tells the expiration loop its interval changed
	evictionSettingsCh    chan struct{}  // tells the eviction loop its settings changed
	lastExpirationTrigger atomic.Int64   // unix nano timestamp of the last accepted expiration request
	loops                 sync.WaitGroup // the background loops
	stopCh                chan struct{}  // closed by Stop to end the background loops
	stopOnce              sync.Once
	stopErr               error

	// StatsCollector to collect cache statistics
	StatsCollector stats.ICollector
}

// localStore is implemented by backends that hold their items in this
// process and can say what a write replaced and what a removal took
// away. With that the cache keeps its key tracking and its byte
// accounting exact, reads a value under one lock, and removes an expired
// item only if it is still the expired one.
type localStore interface {
	// Swap stores item and returns the item it replaced, if any.
	Swap(item *cache.Item) (*cache.Item, error)
	// Take removes the item stored under key and returns it.
	Take(key string) (*cache.Item, bool)
	// TakeExpired removes the item stored under key if it has expired at now.
	TakeExpired(key string, now time.Time) (*cache.Item, bool)
	// Read returns the value stored under key and records the access.
	Read(key string) (any, cache.ReadStatus)
	// ReadAt is Read for a caller that has read the clock already.
	ReadAt(key string, now time.Time) (any, cache.ReadStatus)
	// ReadItem is Read returning a copy of the whole item.
	ReadItem(key string) (cache.Item, cache.ReadStatus)
	// SizeOf returns the size recorded for the item stored under key.
	SizeOf(key string) (int64, bool)
	// Expired passes the keys of expired items to visit, in batches.
	Expired(now time.Time, visit func(keys []string) bool)
}

// touchBackend is the optional interface a backend implements when it wants
// to be notified that a key was just accessed — used by Get* methods to
// update LRU/clock state without imposing a hard dependency.
type touchBackend interface {
	Touch(ctx context.Context, key string) bool
}

// conditionalBackend is the optional interface of a backend that can look
// a key up and store an item under it as one step. GetOrSet returns the
// item the key held, and true, when it held one; the given item was stored
// otherwise.
type conditionalBackend interface {
	GetOrSet(ctx context.Context, item *cache.Item) (*cache.Item, bool, error)
}

// stoppableBackend is implemented by backends that own resources of
// their own — listeners, background loops — which must be released when
// the cache stops.
type stoppableBackend interface {
	Stop(ctx context.Context) error
}

// NewInMemoryWithDefaults initializes a new HyperCache with the default configuration.
// The default configuration is:
//   - The eviction interval is set to 10 minutes.
//   - The eviction algorithm is set to LRU.
//   - The expiration interval is set to 30 minutes.
//   - The capacity of the in-memory backend is set to 0 items (no limitations) unless specified.
//   - The maximum cache size in bytes is set to 0 (no limitations).
func NewInMemoryWithDefaults(ctx context.Context, capacity int) (*HyperCache[backend.InMemory], error) {
	// Initialize the configuration
	config, err := NewConfig[backend.InMemory](constants.InMemoryBackend)
	if err != nil {
		return nil, err
	}

	// Set the default options
	config.HyperCacheOptions = []Option[backend.InMemory]{
		WithEvictionInterval[backend.InMemory](constants.DefaultEvictionInterval),
		WithEvictionAlgorithm[backend.InMemory](constants.DefaultEvictionAlgorithm),
		WithExpirationInterval[backend.InMemory](constants.DefaultExpirationInterval),
	}

	// Set the in-memory backend options
	config.InMemoryOptions = []backend.Option[backend.InMemory]{
		backend.WithCapacity[backend.InMemory](capacity),
	}

	hcm := GetDefaultManager()

	// Initialize the cache
	hyperCache, err := New(ctx, hcm, config)
	if err != nil {
		return nil, err
	}

	return hyperCache, nil
}

// New initializes a new HyperCache with the given configuration.
// The default configuration is:
//   - The eviction interval is set to 10 minutes.
//   - The eviction algorithm is set to LRU.
//   - The expiration interval is set to 30 minutes.
//   - The stats collector is set to the HistogramStatsCollector stats collector.
//
// ctx bounds the construction of the cache, for example the time a
// backend may take to connect. It is not the lifetime of the cache: the
// background loops keep running after ctx is done, until Stop is called.
//
// New returns either a working cache or an error, never both. A
// configuration that cannot work — an eviction algorithm that is not
// registered, a shard count that is not a power of two, a negative
// capacity — is reported here, and whatever was started on the way is
// stopped again.
func New[T backend.IBackendConstrain](ctx context.Context, bm *BackendManager, config *Config[T]) (*HyperCache[T], error) {
	hyperCache := newHyperCacheBase[T]()

	ApplyHyperCacheOptions(hyperCache, config.HyperCacheOptions...)

	// Everything that can be checked without a backend is checked before
	// one is built: a backend may open listeners and start goroutines.
	err := hyperCache.validateSettings()
	if err != nil {
		return nil, err
	}

	err = configureStats(hyperCache)
	if err != nil {
		return nil, err
	}

	// Resolve typed backend from registry
	hyperCache.backend, err = resolveBackend(ctx, bm, config)
	if err != nil {
		return nil, err
	}

	// Initialize the cache backend type checker
	hyperCache.cacheBackendChecker = introspect.CacheBackendChecker[T]{
		Backend:     hyperCache.backend,
		BackendType: config.BackendType,
	}

	err = hyperCache.attachBackend()
	if err != nil {
		return nil, errors.Join(err, hyperCache.stopBackend(ctx))
	}

	// The loops live until Stop, whatever becomes of the caller's ctx.
	lifetime := hyperCache.startBackgroundJobs(context.WithoutCancel(ctx))

	// Start optional management HTTP server (non-fatal if start fails)
	if hyperCache.mgmtHTTP != nil {
		err = hyperCache.mgmtHTTP.Start(lifetime, hyperCache) // optional
		if err != nil {
			hyperCache.log().Warn("management HTTP server did not start", slog.Any("error", err))

			hyperCache.mgmtHTTP = nil
		}
	}

	hyperCache.started.Store(true)

	return hyperCache, nil
}

// Stop ends the background loops, closes the optional management HTTP
// server and stops a backend that owns resources of its own. The
// shutdown of the management server is bounded by shutdownTimeout to
// keep tests responsive.
//
// Stop may be called more than once and from several goroutines: the
// cache is stopped once, and every call returns the result of that one
// shutdown. The cache can still be read and written after Stop; it no
// longer expires or evicts in the background.
func (hyperCache *HyperCache[T]) Stop(ctx context.Context) error {
	hyperCache.stopOnce.Do(func() {
		hyperCache.stopErr = hyperCache.shutdown(ctx)
	})

	return hyperCache.stopErr
}

// Capacity returns the capacity of the cache.
func (hyperCache *HyperCache[T]) Capacity() int {
	return hyperCache.backend.Capacity()
}

// Allocation returns the number of bytes the cache accounts for: the sum
// of the sizes of the stored items.
//
// Sizes are computed only while a maximum cache size is configured
// (WithMaxCacheSize), because computing one means encoding the value.
// Without a maximum, and for backends that do not keep their items in
// this process, Allocation is zero.
func (hyperCache *HyperCache[T]) Allocation() int64 {
	return hyperCache.memoryAllocation.Load()
}

// MaxCacheSize returns the maximum size in bytes of the cache.
func (hyperCache *HyperCache[T]) MaxCacheSize() int64 {
	return hyperCache.maxCacheSize.Load()
}

// Count returns the number of items in the cache.
func (hyperCache *HyperCache[T]) Count(ctx context.Context) int {
	return hyperCache.backend.Count(ctx)
}

// EvictionInterval returns configured eviction interval.
func (hyperCache *HyperCache[T]) EvictionInterval() time.Duration {
	return time.Duration(hyperCache.evictionInterval.Load())
}

// ExpirationInterval returns configured expiration interval.
func (hyperCache *HyperCache[T]) ExpirationInterval() time.Duration {
	return time.Duration(hyperCache.expirationInterval.Load())
}

// EvictionAlgorithm returns eviction algorithm name.
func (hyperCache *HyperCache[T]) EvictionAlgorithm() string { return hyperCache.evictionAlgorithmName }

// MaxEvictionCount returns the most items one background eviction pass
// removes. Zero means a pass removes as many as it takes to bring the
// cache back within its capacity.
func (hyperCache *HyperCache[T]) MaxEvictionCount() uint64 {
	return hyperCache.maxEvictionCount.Load()
}

// GetStats returns the stats collected by the cache. Thread-safety is
// delegated to the configured StatsCollector implementation (the default
// HistogramStatsCollector is fully thread-safe with no global lock).
func (hyperCache *HyperCache[T]) GetStats() stats.Stats {
	hyperCache.flushInlineEvictions()

	return hyperCache.StatsCollector.GetStats()
}

// ManagementHTTPAddress returns the bound address of the optional management HTTP server.
// Empty string when the server is disabled or failed to start.
func (hyperCache *HyperCache[T]) ManagementHTTPAddress() string {
	if hyperCache.mgmtHTTP == nil {
		return ""
	}

	return hyperCache.mgmtHTTP.Address()
}

// log returns the configured logger.
func (hyperCache *HyperCache[T]) log() *slog.Logger {
	return hyperCache.logger.Load()
}

// shutdown does the work of Stop.
func (hyperCache *HyperCache[T]) shutdown(ctx context.Context) error {
	close(hyperCache.stopCh)
	hyperCache.loops.Wait()
	hyperCache.flushInlineEvictions()

	var mgmtErr error

	if hyperCache.mgmtHTTP != nil {
		mgmtCtx, cancel := context.WithTimeout(ctx, shutdownTimeout)
		defer cancel()

		mgmtErr = hyperCache.mgmtHTTP.Shutdown(mgmtCtx)
	}

	// A backend that runs its own listeners and background loops — the
	// distributed backend does — is stopped with the cache that owns it,
	// also when the management server did not shut down cleanly.
	return errors.Join(mgmtErr, hyperCache.stopBackend(ctx))
}

// stopBackend stops a backend that owns resources of its own.
func (hyperCache *HyperCache[T]) stopBackend(ctx context.Context) error {
	stopper, ok := any(hyperCache.backend).(stoppableBackend)
	if !ok {
		return nil
	}

	return stopper.Stop(ctx)
}
