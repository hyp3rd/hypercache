package backend_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	driver "github.com/redis/go-redis/v9"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/pkg/backend"
	"github.com/hyp3rd/hypercache/pkg/backend/redis"
	"github.com/hyp3rd/hypercache/pkg/backend/rediscluster"
)

const (
	// racers is the number of callers that ask for the same missing key.
	racers = 8
	// lookoutPatience bounds how long a caller that has looked waits for
	// the others to look. It only runs out when the callers do not all
	// look, and then the wait says nothing.
	lookoutPatience = 2 * time.Second
)

// lookFirst is a go-redis hook that lets every plain GET through and then
// holds its caller back until a given number of callers has read. Callers
// that look before they write therefore all look before any of them
// writes: each of them finds the key missing. A caller that never sends a
// plain GET is not held at all.
type lookFirst struct {
	mu      sync.Mutex
	pending int
	all     chan struct{}
}

func newLookFirst(callers int) *lookFirst {
	return &lookFirst{pending: callers, all: make(chan struct{})}
}

func (*lookFirst) DialHook(next driver.DialHook) driver.DialHook { return next }

func (h *lookFirst) ProcessHook(next driver.ProcessHook) driver.ProcessHook {
	return func(ctx context.Context, cmd driver.Cmder) error {
		err := next(ctx, cmd)

		if cmd.Name() == "get" {
			h.looked()

			select {
			case <-h.all:
			case <-time.After(lookoutPatience):
			}
		}

		return err
	}
}

func (*lookFirst) ProcessPipelineHook(next driver.ProcessPipelineHook) driver.ProcessPipelineHook {
	return next
}

// looked notes that one more caller has read.
func (h *lookFirst) looked() {
	h.mu.Lock()
	defer h.mu.Unlock()

	h.pending--
	if h.pending == 0 {
		close(h.all)
	}
}

// getOrSetter is the call under test, as both cache configurations offer
// it.
type getOrSetter interface {
	GetOrSet(ctx context.Context, key string, value any, expiration time.Duration) (any, error)
	Get(ctx context.Context, key string) (any, bool)
}

// newHookedRedisCache builds a cache on a single-node store whose client
// runs the given hook.
func newHookedRedisCache(t *testing.T, hook driver.Hook) getOrSetter {
	t.Helper()

	store, err := redis.New(redis.WithAddr(miniredis.RunT(t).Addr()), redis.WithMaxRetries(-1), redis.WithMinIdleConns(0))
	if err != nil {
		t.Fatalf("redis.New: %v", err)
	}

	t.Cleanup(func() { _ = store.Client.Close() })

	store.Client.AddHook(hook)

	built, err := hypercache.New(t.Context(), hypercache.GetDefaultManager(), &hypercache.Config[backend.Redis]{
		BackendType:  redisBackendName,
		RedisOptions: []backend.Option[backend.Redis]{backend.WithRedisClient(store.Client)},
	})
	if err != nil {
		t.Fatalf("hypercache.New: %v", err)
	}

	ctx := context.WithoutCancel(t.Context())

	t.Cleanup(func() { _ = built.Stop(ctx) })

	return built
}

// newHookedRedisClusterCache builds a cache on a cluster store whose
// client runs the given hook. The double presents itself as a cluster of
// one master.
func newHookedRedisClusterCache(t *testing.T, hook driver.Hook) getOrSetter {
	t.Helper()

	addr := miniredis.RunT(t).Addr()

	store, err := rediscluster.New(
		rediscluster.WithAddrs(addr),
		rediscluster.WithMaxRetries(-1),
		rediscluster.WithMinIdleConns(0),
		func(opt *driver.ClusterOptions) {
			opt.ClusterSlots = func(context.Context) ([]driver.ClusterSlot, error) {
				return []driver.ClusterSlot{{Start: 0, End: allSlots, Nodes: []driver.ClusterNode{{Addr: addr}}}}, nil
			}
		},
	)
	if err != nil {
		t.Fatalf("rediscluster.New: %v", err)
	}

	t.Cleanup(func() { _ = store.Client.Close() })

	store.Client.AddHook(hook)

	built, err := hypercache.New(t.Context(), hypercache.GetDefaultManager(), &hypercache.Config[backend.RedisCluster]{
		BackendType:         redisClusterBackendName,
		RedisClusterOptions: []backend.Option[backend.RedisCluster]{backend.WithRedisClusterClient(store.Client)},
	})
	if err != nil {
		t.Fatalf("hypercache.New: %v", err)
	}

	ctx := context.WithoutCancel(t.Context())

	t.Cleanup(func() { _ = built.Stop(ctx) })

	return built
}

// raceGetOrSet lets every racer ask for the same missing key with a value
// of its own and returns what each of them was given.
func raceGetOrSet(t *testing.T, built getOrSetter, key string) []any {
	t.Helper()

	var (
		wg      sync.WaitGroup
		results = make([]any, racers)
		errs    = make([]error, racers)
	)

	for i := range racers {
		wg.Go(func() {
			results[i], errs[i] = built.GetOrSet(t.Context(), key, fmt.Sprintf("value of caller %d", i), time.Minute)
		})
	}

	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("GetOrSet of caller %d: %v", i, err)
		}
	}

	return results
}

// TestHyperCacheOnRedis_GetOrSetGivesEveryCallerTheStoredValue checks that
// callers who ask for the same missing key at the same time agree: one of
// them stores its value, and all of them are given that value. A cache
// that looks first and writes afterwards lets each of them store, and
// return, a value of its own.
func TestHyperCacheOnRedis_GetOrSetGivesEveryCallerTheStoredValue(t *testing.T) {
	t.Parallel()

	builders := map[string]func(t *testing.T, hook driver.Hook) getOrSetter{
		redisBackendName:        newHookedRedisCache,
		redisClusterBackendName: newHookedRedisClusterCache,
	}

	for name, build := range builders {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			built := build(t, newLookFirst(racers))
			results := raceGetOrSet(t, built, "contested")

			stored, found := built.Get(t.Context(), "contested")
			if !found {
				t.Fatal("the key is missing after GetOrSet")
			}

			for i, got := range results {
				if got != stored {
					t.Errorf("caller %d was given %q, the cache holds %q", i, got, stored)
				}
			}
		})
	}
}

// TestHyperCacheOnRedis_GetOrSetReplacesAnItemPastItsTime checks an item
// the server still holds after its own expiration has passed counts as
// missing, as it does for a read. The double never ages a key by itself,
// which is what a server does for the last fraction of a millisecond.
func TestHyperCacheOnRedis_GetOrSetReplacesAnItemPastItsTime(t *testing.T) {
	t.Parallel()

	const (
		lifetime = time.Millisecond
		pastIt   = 20 * time.Millisecond
	)

	caches := map[string]getOrSetter{
		redisBackendName:        newRedisCache(t),
		redisClusterBackendName: newRedisClusterCache(t),
	}

	for name, built := range caches {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ctx := t.Context()

			_, err := built.GetOrSet(ctx, "short-lived", "old", lifetime)
			assertSucceeds(t, err, "GetOrSet of a missing key")

			time.Sleep(pastIt)

			if got, found := built.Get(ctx, "short-lived"); found {
				t.Fatalf("Get of an item past its time found %v", got)
			}

			got, err := built.GetOrSet(ctx, "short-lived", "new", time.Minute)
			assertSucceeds(t, err, "GetOrSet over an item past its time")

			if got != "new" {
				t.Errorf("GetOrSet over an item past its time returned %v, want the new value", got)
			}

			if held, found := built.Get(ctx, "short-lived"); !found || held != "new" {
				t.Errorf("the cache holds (%v, %v) afterwards, want the new value", held, found)
			}
		})
	}
}
