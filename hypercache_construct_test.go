package hypercache

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
	"github.com/hyp3rd/hypercache/pkg/eviction"
)

// TestNew_ConstructorContextIsNotTheLifetime builds a cache with a
// context that expires right after. The background loops must keep
// running: the context bounds the construction, not the life of the
// cache.
func TestNew_ConstructorContextIsNotTheLifetime(t *testing.T) {
	t.Parallel()

	setup, cancel := context.WithCancel(t.Context())

	config, err := NewConfig[backend.InMemory](constants.InMemoryBackend)
	require.NoError(t, err)

	config.HyperCacheOptions = append(config.HyperCacheOptions,
		WithExpirationInterval[backend.InMemory](5*time.Millisecond),
		WithEvictionInterval[backend.InMemory](5*time.Millisecond),
	)
	config.InMemoryOptions = []backend.Option[backend.InMemory]{backend.WithCapacity[backend.InMemory](10)}

	hyperCache, err := New(setup, GetDefaultManager(), config)
	require.NoError(t, err)

	t.Cleanup(func() { _ = hyperCache.Stop(context.Background()) })

	// The setup is over; the cache is used from here on.
	cancel()

	ctx := t.Context()

	for i := range 50 {
		require.NoError(t, hyperCache.Set(ctx, numbered(i), i, 0))
	}

	require.Eventually(t, func() bool { return hyperCache.Count(ctx) <= 10 }, waitFor, pollEvery,
		"the eviction loop stopped with the constructor's context")

	require.NoError(t, hyperCache.Clear(ctx))

	for i := range 10 {
		require.NoError(t, hyperCache.Set(ctx, numbered(i), i, time.Millisecond))
	}

	require.Eventually(t, func() bool { return hyperCache.Count(ctx) == 0 }, waitFor, pollEvery,
		"the expiration loop stopped with the constructor's context")
}

// unusableSettings is a configuration no cache can be built with, and
// the error New reports for it.
type unusableSettings struct {
	option   Option[backend.InMemory]
	capacity int
	want     error
}

// unusableConfigurations lists configurations that cannot work, by what
// is wrong with them.
func unusableConfigurations() map[string]unusableSettings {
	return map[string]unusableSettings{
		"unknown eviction algorithm": {
			option: algorithm("no-such-algorithm"),
			want:   sentinel.ErrAlgorithmNotFound,
		},
		"algorithm missing from the registry given": {
			option: WithEvictionAlgorithmRegistry[backend.InMemory](eviction.NewEmptyAlgorithmRegistry()),
			want:   sentinel.ErrAlgorithmNotFound,
		},
		"shard count that is not a power of two": {
			option: WithEvictionShardCount[backend.InMemory](12),
			want:   sentinel.ErrInvalidCapacity,
		},
		"unknown stats collector": {
			option: WithStatsCollector[backend.InMemory]("no-such-collector"),
			want:   sentinel.ErrStatsCollectorNotFound,
		},
		"negative capacity": {
			option:   inline(),
			capacity: -1,
			want:     sentinel.ErrInvalidCapacity,
		},
	}
}

// build calls New with the settings.
func (s unusableSettings) build(ctx context.Context) (*HyperCache[backend.InMemory], error) {
	config, err := NewConfig[backend.InMemory](constants.InMemoryBackend)
	if err != nil {
		return nil, err
	}

	config.HyperCacheOptions = append(config.HyperCacheOptions, s.option)
	config.InMemoryOptions = []backend.Option[backend.InMemory]{backend.WithCapacity[backend.InMemory](s.capacity)}

	return New(ctx, GetDefaultManager(), config)
}

// TestNew_ReportsSettingsItCannotUse checks that New returns an error
// and no cache for a configuration that cannot work.
func TestNew_ReportsSettingsItCannotUse(t *testing.T) {
	t.Parallel()

	for name, settings := range unusableConfigurations() {
		hyperCache, err := settings.build(t.Context())
		require.ErrorIs(t, err, settings.want, name)
		require.Nil(t, hyperCache, "%s: New must return no cache along with an error", name)
	}

	_, err := New(t.Context(), GetDefaultManager(), &Config[backend.InMemory]{BackendType: "no-such-backend"})
	require.Error(t, err)
}

// goroutinesLabeled reports whether any goroutine carries value in its
// profiler labels.
func goroutinesLabeled(t *testing.T, value string) bool {
	t.Helper()

	var profile bytes.Buffer

	require.NoError(t, pprof.Lookup("goroutine").WriteTo(&profile, 1))

	return strings.Contains(profile.String(), value)
}

// TestNew_FailedConstructionLeavesNothingRunning builds caches that
// cannot work, over and over, and checks that no attempt leaves a
// goroutine behind. A goroutine inherits the profiler labels of the one
// that started it, which tells whatever New started apart from the
// goroutines of the tests running alongside.
func TestNew_FailedConstructionLeavesNothingRunning(t *testing.T) {
	t.Parallel()

	const (
		attempts = 10
		label    = "construction-that-fails"
	)

	pprof.Do(t.Context(), pprof.Labels("started-by", label), func(ctx context.Context) {
		for range attempts {
			for name, settings := range unusableConfigurations() {
				_, err := settings.build(ctx)
				require.Error(t, err, name)
			}
		}
	})

	// A goroutine that was told to stop may take a moment to be gone;
	// one that was never told stays.
	require.Eventually(t, func() bool { return !goroutinesLabeled(t, label) }, waitFor, pollEvery,
		"a cache that could not be built left goroutines running")
}

// TestStop_IsSafeToCallConcurrentlyAndAgain stops one cache from several
// goroutines at once and then once more. Every call returns, and the
// cache can still be used afterwards.
func TestStop_IsSafeToCallConcurrentlyAndAgain(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 10,
		WithExpirationInterval[backend.InMemory](time.Millisecond),
		WithEvictionInterval[backend.InMemory](time.Millisecond),
	)
	ctx := t.Context()

	setNumbered(t, hyperCache, 0, 100)

	var wg sync.WaitGroup

	for range 8 {
		wg.Go(func() {
			err := hyperCache.Stop(context.Background())
			if err != nil {
				t.Errorf("Stop: %v", err)
			}
		})
	}

	wg.Wait()

	require.NoError(t, hyperCache.Stop(ctx))

	// A stopped cache no longer works in the background, but it still
	// stores, reads and makes room on the write path.
	require.NoError(t, hyperCache.Set(ctx, "after-stop", "value", 0))

	value, ok := hyperCache.Get(ctx, "after-stop")
	require.True(t, ok)
	require.Equal(t, "value", value)

	hyperCache.TriggerEviction(ctx)
	hyperCache.TriggerExpiration()
	hyperCache.SetCapacity(ctx, 5)

	require.LessOrEqual(t, hyperCache.Count(ctx), 5)
	requireTrackerMatchesStore(t, hyperCache)
}

// changeSettings applies every option there is to a cache in use. round
// varies the values.
func changeSettings(hyperCache *HyperCache[backend.InMemory], round int) {
	maxEvictions := [...]uint{0, 1, 2, 3, 4}

	ApplyHyperCacheOptions(hyperCache,
		WithEvictionInterval[backend.InMemory](time.Duration(round%2)*time.Hour),
		WithExpirationInterval[backend.InMemory](time.Duration(1+round%3)*time.Hour),
		WithMaxEvictionCount[backend.InMemory](maxEvictions[round%len(maxEvictions)]),
		WithMaxCacheSize[backend.InMemory](int64(round%2)<<30),
		WithExpirationTriggerDebounce[backend.InMemory](time.Duration(round%2)*time.Millisecond),
		WithLogger[backend.InMemory](slog.New(slog.DiscardHandler)),
		// These shape how a cache is built and are ignored now.
		WithEvictionAlgorithm[backend.InMemory]("lfu"),
		WithEvictionShardCount[backend.InMemory](4),
		WithStatsCollector[backend.InMemory]("other"),
		WithManagementHTTP[backend.InMemory]("127.0.0.1:0"),
		WithEvictionAlgorithmRegistry[backend.InMemory](eviction.NewEmptyAlgorithmRegistry()),
		WithExpirationTriggerBuffer[backend.InMemory](7),
	)
}

// useCache writes, reads and looks at the settings of a cache until done
// is set, counting its rounds in progress.
func useCache(ctx context.Context, hyperCache *HyperCache[backend.InMemory], worker int, done *atomic.Bool, progress *atomic.Int64) {
	for i := 0; !done.Load(); i++ {
		key := numbered(worker*100_000 + i)

		_ = hyperCache.Set(ctx, key, i, time.Minute)
		hyperCache.Get(ctx, key)
		hyperCache.EvictionInterval()
		hyperCache.ExpirationInterval()
		hyperCache.MaxCacheSize()
		hyperCache.MaxEvictionCount()
		hyperCache.EvictionAlgorithm()

		progress.Add(1)
	}
}

// TestOptions_CanBeAppliedToACacheInUse changes settings while other
// goroutines read and write, for the race detector, and checks that the
// changes take effect.
func TestOptions_CanBeAppliedToACacheInUse(t *testing.T) {
	t.Parallel()

	const (
		capacity       = 50
		workers        = 4
		minRounds      = 200
		readsAlongside = 2000
	)

	hyperCache := newTestCache(t, capacity)
	ctx := t.Context()

	var (
		wg       sync.WaitGroup
		done     atomic.Bool
		progress atomic.Int64
	)

	for worker := range workers {
		wg.Go(func() { useCache(ctx, hyperCache, worker, &done, &progress) })
	}

	// The settings keep changing until the workers have demonstrably
	// read and written alongside the changes.
	for round := 0; round < minRounds || progress.Load() < readsAlongside; round++ {
		changeSettings(hyperCache, round)
	}

	done.Store(true)
	wg.Wait()

	require.Equal(t, constants.DefaultEvictionAlgorithm, hyperCache.EvictionAlgorithm(), "the algorithm of a built cache cannot change")
	require.Empty(t, hyperCache.ManagementHTTPAddress())

	// Eviction moves to the write path: the cache comes back within its
	// capacity and stays there.
	ApplyHyperCacheOptions(hyperCache, inline(), WithMaxEvictionCount[backend.InMemory](0), limit(0))

	require.Eventually(t, func() bool { return hyperCache.Count(ctx) <= capacity }, waitFor, pollEvery)

	setNumbered(t, hyperCache, 1_000_000, 1_000_200)

	// The pass the change of settings set off may be removing the item
	// the last write made room for; once it has, the cache is exactly
	// full and nothing is left to evict.
	require.Eventually(t, func() bool { return hyperCache.Count(ctx) == capacity }, waitFor, pollEvery)
	requireTrackerMatchesStore(t, hyperCache)

	// A periodic pass starts on a cache that was built without one.
	ApplyHyperCacheOptions(hyperCache, WithExpirationInterval[backend.InMemory](time.Millisecond))
	require.NoError(t, hyperCache.Set(ctx, "short-lived", "value", time.Millisecond))
	require.Eventually(t, func() bool { return statSum(hyperCache, statItemExpiredCount) > 0 }, waitFor, pollEvery)
}

// TestSetCapacity_IsSafeAlongsideWriters changes the capacity while
// other goroutines write, for the race detector, and checks that the
// cache ends up within the capacity set last.
func TestSetCapacity_IsSafeAlongsideWriters(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 100, inline())
	ctx := t.Context()

	var wg sync.WaitGroup

	for worker := range 4 {
		wg.Go(func() {
			for i := range 5000 {
				_ = hyperCache.Set(ctx, numbered(worker*10_000+i), i, 0)
			}
		})
	}

	for worker := range 2 {
		wg.Go(func() {
			for i := range 300 {
				hyperCache.SetCapacity(ctx, (worker+i)%3*50)
				hyperCache.Capacity()
			}
		})
	}

	wg.Wait()

	hyperCache.SetCapacity(ctx, 75)

	require.LessOrEqual(t, hyperCache.Count(ctx), 75)
	requireTrackerMatchesStore(t, hyperCache)
}

// TestExports_AreTheInternalValues checks that the names exported for
// callers outside the module are the values the module works with, so
// that errors.Is and comparisons behave the same on both sides.
func TestExports_AreTheInternalValues(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 1, limit(1))
	ctx := t.Context()

	require.ErrorIs(t, hyperCache.Set(ctx, "", "value", 0), ErrInvalidKey)
	require.ErrorIs(t, hyperCache.Set(ctx, "key", nil, 0), ErrNilValue)
	require.ErrorIs(t, hyperCache.Set(ctx, "key", "value", -1), ErrInvalidExpiration)
	require.ErrorIs(t, hyperCache.Set(ctx, "key", "too large", 0), ErrCacheFull)

	_, failed := hyperCache.GetMultiple(ctx, "absent")
	require.ErrorIs(t, failed["absent"], ErrKeyNotFound)

	_, err := NewConfig[backend.InMemory](" ")
	require.ErrorIs(t, err, ErrParamCannotBeEmpty)

	pairs := map[string][2]error{
		"ErrInvalidBackendType":     {ErrInvalidBackendType, sentinel.ErrInvalidBackendType},
		"ErrKeyExpired":             {ErrKeyExpired, sentinel.ErrKeyExpired},
		"ErrInvalidCapacity":        {ErrInvalidCapacity, sentinel.ErrInvalidCapacity},
		"ErrAlgorithmNotFound":      {ErrAlgorithmNotFound, sentinel.ErrAlgorithmNotFound},
		"ErrStatsCollectorNotFound": {ErrStatsCollectorNotFound, sentinel.ErrStatsCollectorNotFound},
		"ErrInvalidSize":            {ErrInvalidSize, sentinel.ErrInvalidSize},
		"ErrBackendNotFound":        {ErrBackendNotFound, sentinel.ErrBackendNotFound},
		"ErrTimeoutOrCanceled":      {ErrTimeoutOrCanceled, sentinel.ErrTimeoutOrCanceled},
		"ErrTypeMismatch":           {ErrTypeMismatch, sentinel.ErrTypeMismatch},
		"ErrDraining":               {ErrDraining, sentinel.ErrDraining},
		"ErrNotOwner":               {ErrNotOwner, sentinel.ErrNotOwner},
		"ErrQuorumFailed":           {ErrQuorumFailed, sentinel.ErrQuorumFailed},
	}

	for name, pair := range pairs {
		require.True(t, errors.Is(pair[0], pair[1]) && errors.Is(pair[1], pair[0]), name)
	}

	require.Equal(t, constants.InMemoryBackend, InMemoryBackend)
	require.Equal(t, constants.RedisBackend, RedisBackend)
	require.Equal(t, constants.RedisClusterBackend, RedisClusterBackend)
	require.Equal(t, constants.DistMemoryBackend, DistMemoryBackend)
	require.Equal(t, constants.DefaultEvictionAlgorithm, DefaultEvictionAlgorithm)
	require.Equal(t, constants.DefaultEvictionInterval, DefaultEvictionInterval)
	require.Equal(t, constants.DefaultExpirationInterval, DefaultExpirationInterval)
	require.Equal(t, constants.DefaultTimeout, DefaultTimeout)

	for exported, internal := range map[SortingField]constants.SortingField{
		SortByKey:         constants.SortByKey,
		SortBySize:        constants.SortBySize,
		SortByLastAccess:  constants.SortByLastAccess,
		SortByAccessCount: constants.SortByAccessCount,
		SortByExpiration:  constants.SortByExpiration,
	} {
		require.Equal(t, internal, exported)
	}
}

// remoteBackend is a backend that offers nothing beyond the backend
// interface, the way a backend that keeps its items in another process
// does. It lets the tests drive the path the cache takes for those.
type remoteBackend struct {
	mu       sync.Mutex
	items    map[string]*cache.Item
	capacity int
	setErr   error
	// listEverything makes List ignore its filters, as a backend may.
	listEverything bool
}

func newRemoteBackend() *remoteBackend {
	return &remoteBackend{items: make(map[string]*cache.Item)}
}

func (b *remoteBackend) Get(_ context.Context, key string) (*cache.Item, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()

	item, ok := b.items[key]
	if !ok {
		return nil, false
	}

	cloned := *item

	return &cloned, true
}

func (b *remoteBackend) Set(_ context.Context, item *cache.Item) error {
	if b.setErr != nil {
		return b.setErr
	}

	err := item.Valid()
	if err != nil {
		return err
	}

	b.mu.Lock()
	defer b.mu.Unlock()

	cloned := *item

	b.items[item.Key] = &cloned

	return nil
}

func (b *remoteBackend) Capacity() int { return b.capacity }

func (b *remoteBackend) SetCapacity(capacity int) { b.capacity = capacity }

func (b *remoteBackend) Count(context.Context) int {
	b.mu.Lock()
	defer b.mu.Unlock()

	return len(b.items)
}

func (b *remoteBackend) Remove(_ context.Context, keys ...string) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	for _, key := range keys {
		delete(b.items, key)
	}

	return nil
}

func (b *remoteBackend) List(_ context.Context, filters ...backend.IFilter) ([]*cache.Item, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	items := make([]*cache.Item, 0, len(b.items))

	for _, item := range b.items {
		cloned := *item

		items = append(items, &cloned)
	}

	if b.listEverything {
		return items, nil
	}

	var err error

	for _, filter := range filters {
		items, err = filter.ApplyFilter("remote", items)
		if err != nil {
			return nil, err
		}
	}

	return items, nil
}

func (b *remoteBackend) Clear(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()

	clear(b.items)

	return nil
}

// awaitExpiry blocks until the item stored under key has expired.
func (b *remoteBackend) awaitExpiry(t *testing.T, key string) {
	t.Helper()

	require.Eventually(t, func() bool {
		item, ok := b.Get(t.Context(), key)

		return ok && item.Expired()
	}, waitFor, pollEvery, "key %q never expired", key)
}

// newRemoteCache builds a cache around a remoteBackend, the way New
// builds one around a backend it resolved.
func newRemoteCache(t *testing.T, store *remoteBackend, opts ...Option[backend.Redis]) *HyperCache[backend.Redis] {
	t.Helper()

	return newCacheOn(t, store, opts...)
}

// newCacheOn builds a cache around any backend that is not a store in
// this process.
func newCacheOn(t *testing.T, store backend.IBackend[backend.Redis], opts ...Option[backend.Redis]) *HyperCache[backend.Redis] {
	t.Helper()

	hyperCache := newHyperCacheBase[backend.Redis]()
	ApplyHyperCacheOptions(hyperCache, append([]Option[backend.Redis]{
		WithExpirationInterval[backend.Redis](time.Hour),
	}, opts...)...)

	require.NoError(t, configureStats(hyperCache))

	hyperCache.backend = store

	require.NoError(t, hyperCache.attachBackend())

	hyperCache.startBackgroundJobs(context.Background())
	hyperCache.started.Store(true)

	t.Cleanup(func() { _ = hyperCache.Stop(context.Background()) })

	return hyperCache
}

// TestRemoteBackend_IsDrivenThroughItsInterface covers the path for a
// backend that is not a store in this process: reads and writes go
// straight to the backend, the cache tracks no keys, accounts for no
// bytes and evicts nothing.
func TestRemoteBackend_IsDrivenThroughItsInterface(t *testing.T) {
	t.Parallel()

	store := newRemoteBackend()

	store.capacity = 2

	hyperCache := newRemoteCache(t, store, WithEvictionInterval[backend.Redis](0), WithMaxCacheSize[backend.Redis](1))
	ctx := t.Context()

	require.Nil(t, hyperCache.tracker)
	require.Nil(t, hyperCache.store)

	for i := range 10 {
		require.NoError(t, hyperCache.Set(ctx, numbered(i), "value", 0))
	}

	require.Equal(t, 10, hyperCache.Count(ctx), "the cache does not evict from a backend it does not track")
	require.Zero(t, hyperCache.Allocation())
	require.ErrorIs(t, hyperCache.Set(ctx, "", "value", 0), sentinel.ErrInvalidKey)

	value, ok := hyperCache.Get(ctx, numbered(3))
	require.True(t, ok)
	require.Equal(t, "value", value)

	item, ok := hyperCache.GetWithInfo(ctx, numbered(3))
	require.True(t, ok)
	require.Equal(t, uint32(1), item.AccessCount)

	existing, err := hyperCache.GetOrSet(ctx, numbered(3), "other", 0)
	require.NoError(t, err)
	require.Equal(t, "value", existing)

	created, err := hyperCache.GetOrSet(ctx, "new", "created", 0)
	require.NoError(t, err)
	require.Equal(t, "created", created)

	require.NoError(t, hyperCache.Remove(ctx, numbered(0), "new"))
	require.Equal(t, 9, hyperCache.Count(ctx))

	hyperCache.SetCapacity(ctx, 1)
	hyperCache.TriggerEviction(ctx)

	require.Equal(t, 1, hyperCache.Capacity())
	require.Equal(t, 9, hyperCache.Count(ctx))

	store.setErr = sentinel.ErrQuorumFailed

	require.ErrorIs(t, hyperCache.Set(ctx, "failing", "value", 0), sentinel.ErrQuorumFailed)

	_, err = hyperCache.GetOrSet(ctx, "failing", "value", 0)
	require.ErrorIs(t, err, sentinel.ErrQuorumFailed)

	require.NoError(t, hyperCache.Clear(ctx))
	require.Zero(t, hyperCache.Count(ctx))
}

// TestRemoteBackend_ExpiredItems covers how the cache treats expired
// items of a backend that is not a store in this process: a read reports
// a miss and asks for a pass, the pass removes only what has really
// expired, even when the backend hands back more than it was asked for,
// and GetOrSet replaces an expired item.
func TestRemoteBackend_ExpiredItems(t *testing.T) {
	t.Parallel()

	const live = 20

	store := newRemoteBackend()

	store.listEverything = true

	// The debounce lets the first request for a pass through and drops
	// the ones that follow, so exactly one pass runs and the test knows
	// which read set it off.
	hyperCache := newRemoteCache(t, store, WithExpirationTriggerDebounce[backend.Redis](time.Hour))
	ctx := t.Context()

	for i := range live {
		require.NoError(t, hyperCache.Set(ctx, numbered(i), "live", 0))
	}

	require.NoError(t, hyperCache.Set(ctx, "short-lived", "stale", time.Nanosecond))
	store.awaitExpiry(t, "short-lived")

	_, ok := hyperCache.Get(ctx, "short-lived")
	require.False(t, ok)

	_, ok = hyperCache.GetWithInfo(ctx, "short-lived")
	require.False(t, ok)

	require.Eventually(t, func() bool { return hyperCache.Count(ctx) == live }, waitFor, pollEvery,
		"the read of an expired key must lead to an expiration pass")

	// The pass records what it removed after it removed it.
	require.Eventually(t, func() bool { return anyBackendStat(hyperCache, statItemExpiredCount) == 1 }, waitFor, pollEvery)

	for i := range live {
		_, ok := hyperCache.Get(ctx, numbered(i))
		require.True(t, ok, "live key %d was removed by the expiration pass", i)
	}

	// No further pass runs, so the expired item is still in the backend
	// when GetOrSet looks for it.
	require.NoError(t, hyperCache.Set(ctx, "replaced", "stale", time.Nanosecond))
	store.awaitExpiry(t, "replaced")

	value, err := hyperCache.GetOrSet(ctx, "replaced", "fresh", 0)
	require.NoError(t, err)
	require.Equal(t, "fresh", value, "an expired item counts as missing")

	stored, ok := hyperCache.Get(ctx, "replaced")
	require.True(t, ok)
	require.Equal(t, "fresh", stored)
	require.Equal(t, live+1, hyperCache.Count(ctx))
	require.Positive(t, anyBackendStat(hyperCache, statExpirationTriggerDropped), "requests inside the debounce interval are counted")
}

// selfExpiringBackend is a remote backend that removes expired items by
// itself, the way a Redis server does for keys with a TTL. It counts how
// often it is asked for everything it holds, which for such a backend is
// a scan of the whole store.
type selfExpiringBackend struct {
	*remoteBackend

	scans atomic.Int64
}

func (*selfExpiringBackend) OwnsExpiration() bool { return true }

func (b *selfExpiringBackend) Count(ctx context.Context) int {
	b.scans.Add(1)

	return b.remoteBackend.Count(ctx)
}

func (b *selfExpiringBackend) List(ctx context.Context, filters ...backend.IFilter) ([]*cache.Item, error) {
	b.scans.Add(1)

	return b.remoteBackend.List(ctx, filters...)
}

// TestRemoteBackend_ThatExpiresItsOwnItemsIsNotSwept covers a backend
// that drops expired items itself. The cache has nothing to remove
// there, and what a pass costs is a scan of the whole store — on the
// timer, and again whenever a read meets an item on the edge of its
// expiry. No pass runs for such a backend and nothing is counted.
func TestRemoteBackend_ThatExpiresItsOwnItemsIsNotSwept(t *testing.T) {
	t.Parallel()

	store := &selfExpiringBackend{remoteBackend: newRemoteBackend()}
	hyperCache := newCacheOn(t, store, WithExpirationInterval[backend.Redis](5*time.Millisecond))
	ctx := t.Context()

	require.NoError(t, hyperCache.Set(ctx, "live", "value", 0))
	require.NoError(t, hyperCache.Set(ctx, "short-lived", "stale", time.Nanosecond))
	store.awaitExpiry(t, "short-lived")

	// A read that meets the expired item reports a miss, and asks for
	// nothing: removing the item is the backend's business.
	for range 20 {
		_, ok := hyperCache.Get(ctx, "short-lived")
		require.False(t, ok)

		hyperCache.TriggerExpiration()
	}

	// Many timer intervals pass.
	time.Sleep(60 * time.Millisecond)

	require.Zero(t, store.scans.Load(), "the cache scanned a backend that expires its own items")
	require.Zero(t, anyBackendStat(hyperCache, statExpirationLoopCount), "no expiration pass may run")

	value, ok := hyperCache.Get(ctx, "live")
	require.True(t, ok)
	require.Equal(t, "value", value)

	_, stillStored := store.Get(ctx, "short-lived")
	require.True(t, stillStored, "the cache removed an item the backend is in charge of expiring")
}

// TestExpirationOwner_MarksBackendsThatExpireTheirOwnItems pins which
// backends the cache leaves to expire by themselves: the Redis ones,
// where the server drops a key when its TTL runs out. The distributed
// backend is not one: its expired items are swept when the cache asks.
func TestExpirationOwner_MarksBackendsThatExpireTheirOwnItems(t *testing.T) {
	t.Parallel()

	for name, candidate := range map[string]any{
		"redis":         &backend.Redis{},
		"redis cluster": &backend.RedisCluster{},
	} {
		owner, ok := candidate.(backend.ExpirationOwner)
		require.True(t, ok && owner.OwnsExpiration(), "%s must be left to expire its own items", name)
	}

	for name, candidate := range map[string]any{
		"distributed": &backend.DistMemory{},
		"in memory":   &backend.InMemory{},
	} {
		owner, ok := candidate.(backend.ExpirationOwner)
		require.False(t, ok && owner.OwnsExpiration(), "%s relies on the cache to sweep expired items", name)
	}
}

// anyBackendStat returns the sum recorded for a statistic of a cache on
// any backend.
func anyBackendStat[T backend.IBackendConstrain](hyperCache *HyperCache[T], name constants.Stat) int64 {
	return statSum(anyBackend(hyperCache), name)
}
