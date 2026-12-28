package hypercache

import (
	"context"
	"log/slog"
	"time"

	"github.com/hyp3rd/ewrap"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
	"github.com/hyp3rd/hypercache/pkg/eviction"
	"github.com/hyp3rd/hypercache/pkg/stats"
)

// resolveBackend constructs a typed backend instance based on the config.BackendType.
func resolveBackend[T backend.IBackendConstrain](ctx context.Context, bm *BackendManager, config *Config[T]) (backend.IBackend[T], error) {
	constructor, exists := bm.backendRegistry[config.BackendType]
	if !exists {
		return nil, ewrap.Newf("unknown backend type: %s", config.BackendType)
	}

	switch config.BackendType {
	case constants.InMemoryBackend:
		return resolveInMemoryBackend[T](ctx, constructor, config)
	case constants.RedisBackend:
		return resolveRedisBackend[T](ctx, constructor, config)
	case constants.RedisClusterBackend:
		return resolveRedisClusterBackend[T](ctx, constructor, config)
	case constants.DistMemoryBackend:
		return resolveDistMemoryBackend[T](ctx, constructor, config)
	default:
		return nil, ewrap.Newf("unknown backend type: %s", config.BackendType)
	}
}

// castBackend tries to cast a backend instance of any concrete type to backend.IBackend[T].
func castBackend[T backend.IBackendConstrain](bi any) (backend.IBackend[T], error) {
	if b, ok := bi.(backend.IBackend[T]); ok {
		return b, nil
	}

	return nil, sentinel.ErrInvalidBackendType
}

func resolveInMemoryBackend[T backend.IBackendConstrain](ctx context.Context, constructor, cfgAny any) (backend.IBackend[T], error) {
	inMemCtor, ok := constructor.(InMemoryBackendConstructor)
	if !ok {
		return nil, sentinel.ErrInvalidBackendType
	}

	cfg, ok := cfgAny.(*Config[backend.InMemory])
	if !ok {
		return nil, sentinel.ErrInvalidBackendType
	}

	bi, err := inMemCtor.Create(ctx, cfg)
	if err != nil {
		return nil, err
	}

	return castBackend[T](bi)
}

func resolveRedisBackend[T backend.IBackendConstrain](ctx context.Context, constructor, cfgAny any) (backend.IBackend[T], error) {
	redisCtor, ok := constructor.(RedisBackendConstructor)
	if !ok {
		return nil, sentinel.ErrInvalidBackendType
	}

	cfg, ok := cfgAny.(*Config[backend.Redis])
	if !ok {
		return nil, sentinel.ErrInvalidBackendType
	}

	bi, err := redisCtor.Create(ctx, cfg)
	if err != nil {
		return nil, err
	}

	return castBackend[T](bi)
}

func resolveDistMemoryBackend[T backend.IBackendConstrain](ctx context.Context, constructor, cfgAny any) (backend.IBackend[T], error) {
	distCtor, ok := constructor.(DistMemoryBackendConstructor)
	if !ok {
		return nil, sentinel.ErrInvalidBackendType
	}

	cfg, ok := cfgAny.(*Config[backend.DistMemory])
	if !ok {
		return nil, sentinel.ErrInvalidBackendType
	}

	bi, err := distCtor.Create(ctx, cfg)
	if err != nil {
		return nil, err
	}

	return castBackend[T](bi)
}

func resolveRedisClusterBackend[T backend.IBackendConstrain](ctx context.Context, constructor, cfgAny any) (backend.IBackend[T], error) {
	clusterCtor, ok := constructor.(RedisClusterBackendConstructor)
	if !ok {
		return nil, sentinel.ErrInvalidBackendType
	}

	cfg, ok := cfgAny.(*Config[backend.RedisCluster])
	if !ok {
		return nil, sentinel.ErrInvalidBackendType
	}

	bi, err := clusterCtor.Create(ctx, cfg)
	if err != nil {
		return nil, err
	}

	return castBackend[T](bi)
}

// newHyperCacheBase builds a HyperCache with default timings and no
// backend yet. Nothing here starts a goroutine: a cache whose
// construction fails later has nothing to release.
func newHyperCacheBase[T backend.IBackendConstrain]() *HyperCache[T] {
	hyperCache := &HyperCache[T]{
		itemPoolManager: cache.NewItemPoolManager(),
		// One pending request each: a request made while one is pending
		// asks for nothing the pending one does not deliver.
		expirationTriggerCh:  make(chan struct{}, 1),
		evictCh:              make(chan struct{}, 1),
		expirationSettingsCh: make(chan struct{}, 1),
		evictionSettingsCh:   make(chan struct{}, 1),
		stopCh:               make(chan struct{}),
		// Default eviction shard count matches pkg/cache/v2.ShardCount so a
		// key's data shard and eviction shard map to the same logical position.
		// Users can override with WithEvictionShardCount; <=1 disables sharding.
		evictionShardCount: cache.ShardCount,
	}

	hyperCache.expirationInterval.Store(int64(constants.DefaultExpirationInterval))
	hyperCache.evictionInterval.Store(int64(constants.DefaultEvictionInterval))
	// Default to a discard handler so library-mode embedded uses stay
	// silent unless the operator opts in via WithLogger. The
	// hypercache-server binary wires a structured slog.Logger here so
	// background-loop and cluster lifecycle events surface in JSON.
	hyperCache.logger.Store(slog.New(slog.DiscardHandler))

	return hyperCache
}

// configureStats sets the stats collector, using default if none specified.
func configureStats[T backend.IBackendConstrain](hc *HyperCache[T]) error {
	if hc.statsCollectorName == "" {
		hc.StatsCollector = stats.NewHistogramStatsCollector()

		return nil
	}

	var err error

	hc.StatsCollector, err = stats.NewCollector(hc.statsCollectorName)

	return err
}

// checkCapacity validates the backend capacity and returns an error if invalid.
func checkCapacity[T backend.IBackendConstrain](hc *HyperCache[T]) error {
	if hc.backend.Capacity() < 0 {
		return sentinel.ErrInvalidCapacity
	}

	return nil
}

// algorithmName returns the configured eviction algorithm, or the
// default when none was configured.
func (hyperCache *HyperCache[T]) algorithmName() string {
	if hyperCache.evictionAlgorithmName == "" {
		return constants.DefaultEvictionAlgorithm
	}

	return hyperCache.evictionAlgorithmName
}

// algorithmRegistry returns the registry the eviction algorithm is
// looked up in.
func (hyperCache *HyperCache[T]) algorithmRegistry() *eviction.AlgorithmRegistry {
	if hyperCache.evictionRegistry == nil {
		return eviction.NewAlgorithmRegistry()
	}

	return hyperCache.evictionRegistry
}

// trackerShardCount returns the number of shards the key tracker is
// built with. Values of one or less ask for a single shard.
func (hyperCache *HyperCache[T]) trackerShardCount() int {
	return max(hyperCache.evictionShardCount, 1)
}

// validateSettings reports settings no cache can be built with. It needs
// no backend, so New calls it before it creates one.
func (hyperCache *HyperCache[T]) validateSettings() error {
	name := hyperCache.algorithmName()

	if !hyperCache.algorithmRegistry().Has(name) {
		return ewrap.Wrapf(sentinel.ErrAlgorithmNotFound, "eviction algorithm %q", name)
	}

	shards := hyperCache.trackerShardCount()
	if shards&(shards-1) != 0 {
		return ewrap.Wrapf(sentinel.ErrInvalidCapacity, "eviction shard count %d must be a power of two", shards)
	}

	return nil
}

// attachBackend wires the cache to its freshly built backend: it checks
// the capacity and, unless the backend enforces its own, sets up the key
// tracking that eviction and byte accounting rest on.
func (hyperCache *HyperCache[T]) attachBackend() error {
	err := checkCapacity(hyperCache)
	if err != nil {
		return err
	}

	capacity := hyperCache.backend.Capacity()

	hyperCache.capacity.Store(int64(capacity))
	hyperCache.inlineEviction.Store(hyperCache.EvictionInterval() <= 0)

	if owner, ok := any(hyperCache.backend).(backend.ExpirationOwner); ok && owner.OwnsExpiration() {
		hyperCache.backendExpires = true
	}

	if owner, ok := any(hyperCache.backend).(backend.EvictionOwner); ok && owner.OwnsEviction() {
		hyperCache.warnIfByteLimitIgnored()

		return nil
	}

	store, ok := any(hyperCache.backend).(localStore)
	if !ok {
		hyperCache.warnIfByteLimitIgnored()

		return nil
	}

	tracker, err := hyperCache.algorithmRegistry().NewTracker(hyperCache.algorithmName(), hyperCache.trackerShardCount(), capacity)
	if err != nil {
		return err
	}

	hyperCache.store = store
	hyperCache.tracker = tracker
	hyperCache.tracking = capacity > 0

	return nil
}

// warnIfByteLimitIgnored tells the operator that a configured maximum
// cache size has no effect with the backend in use.
func (hyperCache *HyperCache[T]) warnIfByteLimitIgnored() {
	if hyperCache.MaxCacheSize() <= 0 {
		return
	}

	hyperCache.log().Warn(
		"maximum cache size is not enforced: the backend manages its own memory",
		slog.Int64("max_cache_size", hyperCache.MaxCacheSize()),
	)
}

// startBackgroundJobs starts the expiration and eviction loops and
// returns the context they run under. That context is the lifetime of
// the cache: it is canceled when Stop closes stopCh, which ends the
// loops and whatever pass one of them is in the middle of.
func (hyperCache *HyperCache[T]) startBackgroundJobs(base context.Context) context.Context {
	hyperCache.announceLoops()

	lifetime, end := context.WithCancel(base)

	hyperCache.loops.Go(func() {
		<-hyperCache.stopCh
		end()
	})

	if !hyperCache.backendExpires {
		hyperCache.loops.Go(func() { hyperCache.runExpirationLoop(lifetime) })
	}

	if hyperCache.tracker != nil {
		hyperCache.loops.Go(func() { hyperCache.runEvictionLoop(lifetime) })
	}

	return lifetime
}

// announceLoops logs how the background loops are set up. It runs
// before the loops start, so the lines are in the log by the time New
// returns.
func (hyperCache *HyperCache[T]) announceLoops() {
	logger := hyperCache.log()

	if hyperCache.backendExpires {
		logger.Info("expiration loop not started", slog.String("reason", "backend_owns_expiration"))
	} else {
		logger.Info(
			"expiration loop starting",
			slog.Duration("interval", hyperCache.ExpirationInterval()),
			slog.Duration("debounce", time.Duration(hyperCache.expirationDebounce.Load())),
		)
	}

	if hyperCache.tracker == nil {
		logger.Info("eviction loop not started", slog.String("reason", "backend_owns_eviction"))

		return
	}

	logger.Info(
		"eviction loop starting",
		slog.Duration("interval", hyperCache.EvictionInterval()),
		slog.Uint64("max_per_tick", hyperCache.MaxEvictionCount()),
		slog.String("algorithm", hyperCache.algorithmName()),
	)
}

// settingsChanged makes the settings an option changed on a running
// cache take effect: it recomputes what is derived from them and tells
// the loops to look at their intervals again.
func (hyperCache *HyperCache[T]) settingsChanged() {
	hyperCache.inlineEviction.Store(hyperCache.EvictionInterval() <= 0)

	notify(hyperCache.expirationSettingsCh)
	notify(hyperCache.evictionSettingsCh)
}

// notify leaves a signal on a channel that holds one, unless one is
// waiting there already.
func notify(signal chan struct{}) bool {
	select {
	case signal <- struct{}{}:
		return true
	default:
		return false
	}
}

// intervalTimer delivers ticks at an interval that can change, and none
// at all while the interval is zero or less.
type intervalTimer struct {
	ticker *time.Ticker
}

// newIntervalTimer returns a timer ticking at the given interval.
func newIntervalTimer(interval time.Duration) *intervalTimer {
	timer := &intervalTimer{}
	timer.reset(interval)

	return timer
}

// ticks returns the channel ticks arrive on. It is nil, and so never
// ready, while the timer is off.
func (t *intervalTimer) ticks() <-chan time.Time {
	if t.ticker == nil {
		return nil
	}

	return t.ticker.C
}

// reset changes the interval; zero or less turns the timer off.
func (t *intervalTimer) reset(interval time.Duration) {
	switch {
	case interval <= 0:
		t.stop()
	case t.ticker == nil:
		t.ticker = time.NewTicker(interval)
	default:
		t.ticker.Reset(interval)
	}
}

// stop turns the timer off.
func (t *intervalTimer) stop() {
	if t.ticker == nil {
		return
	}

	t.ticker.Stop()

	t.ticker = nil
}

// shutdownTimeout caps the wait for graceful shutdown of optional management
// HTTP servers in Stop. Kept short — Stop is meant to be quick and tests
// don't have minutes to spare.
const shutdownTimeout = 2 * time.Second
