package backend_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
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

// This file uses the backends the way an application does: through the
// packages a module outside this repository can import, and through the
// cache built on top of the backend. It imports nothing internal.

// Backend names as an application writes them in its configuration.
const (
	redisBackendName        = "redis"
	redisClusterBackendName = "redis-cluster"
)

// allSlots is the last hash slot of a Redis Cluster.
const allSlots = 16383

type session struct {
	User  string `json:"user"`
	Visit int    `json:"visit"`
}

func sampleSession() session {
	return session{User: "ann", Visit: 3}
}

// handWritten is a serializer an application brings itself.
type handWritten struct{}

func (handWritten) Marshal(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, fmt.Errorf("encoding: %w", err)
	}

	return data, nil
}

func (handWritten) Unmarshal(data []byte, v any) error {
	err := json.Unmarshal(data, v)
	if err != nil {
		return fmt.Errorf("decoding: %w", err)
	}

	return nil
}

// newRedisCache builds a cache on a single-node store.
func newRedisCache(t *testing.T, options ...backend.Option[backend.Redis]) *hypercache.HyperCache[backend.Redis] {
	t.Helper()

	server := miniredis.RunT(t)

	store, err := redis.New(redis.WithAddr(server.Addr()), redis.WithMaxRetries(-1), redis.WithMinIdleConns(0))
	if err != nil {
		t.Fatalf("redis.New: %v", err)
	}

	t.Cleanup(func() { _ = store.Client.Close() })

	config := &hypercache.Config[backend.Redis]{
		BackendType:  redisBackendName,
		RedisOptions: append([]backend.Option[backend.Redis]{backend.WithRedisClient(store.Client)}, options...),
	}

	built, err := hypercache.New(t.Context(), hypercache.GetDefaultManager(), config)
	if err != nil {
		t.Fatalf("hypercache.New: %v", err)
	}

	ctx := context.WithoutCancel(t.Context())

	t.Cleanup(func() { _ = built.Stop(ctx) })

	return built
}

// newRedisClusterCache builds a cache on a cluster store. The double
// presents itself as a cluster of one master.
func newRedisClusterCache(
	t *testing.T,
	options ...backend.Option[backend.RedisCluster],
) *hypercache.HyperCache[backend.RedisCluster] {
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

	config := &hypercache.Config[backend.RedisCluster]{
		BackendType: redisClusterBackendName,
		RedisClusterOptions: append(
			[]backend.Option[backend.RedisCluster]{backend.WithRedisClusterClient(store.Client)}, options...,
		),
	}

	built, err := hypercache.New(t.Context(), hypercache.GetDefaultManager(), config)
	if err != nil {
		t.Fatalf("hypercache.New: %v", err)
	}

	ctx := context.WithoutCancel(t.Context())

	t.Cleanup(func() { _ = built.Stop(ctx) })

	return built
}

// cacheUnderTest is the part of the cache both configurations share.
type cacheUnderTest interface {
	Set(ctx context.Context, key string, value any, expiration time.Duration) error
	Get(ctx context.Context, key string) (any, bool)
	Remove(ctx context.Context, keys ...string) error
	Clear(ctx context.Context) error
	Count(ctx context.Context) int
}

// assertHolds fails the test unless the cache returns want for key.
func assertHolds(t *testing.T, built cacheUnderTest, key string, want any) {
	t.Helper()

	got, found := built.Get(t.Context(), key)
	if !found || fmt.Sprintf("%T %v", got, got) != fmt.Sprintf("%T %v", want, want) {
		t.Errorf("Get of %s = (%T %v, %v), want %T %v", key, got, got, found, want, want)
	}
}

// assertSucceeds fails the test when a call that worked says it did not.
func assertSucceeds(t *testing.T, err error, call string) {
	t.Helper()

	if err != nil {
		t.Fatalf("%s returned %T %v", call, err, err)
	}
}

// exerciseCache runs the calls an application starts with.
func exerciseCache(t *testing.T, built cacheUnderTest) {
	t.Helper()

	ctx := t.Context()

	assertSucceeds(t, built.Set(ctx, "greeting", "hello", time.Minute), "Set on a cache with default options")
	assertSucceeds(t, built.Set(ctx, "payload", []byte{0, 1, 2}, 0), "Set")

	assertHolds(t, built, "greeting", "hello")
	assertHolds(t, built, "payload", []byte{0, 1, 2})

	if got := built.Count(ctx); got != 2 {
		t.Errorf("Count = %d, want 2", got)
	}

	assertSucceeds(t, built.Remove(ctx, "greeting"), "Remove")

	if _, found := built.Get(ctx, "greeting"); found {
		t.Error("Get finds a removed key")
	}

	assertSucceeds(t, built.Clear(ctx), "Clear")

	if got := built.Count(ctx); got != 0 {
		t.Errorf("Count after Clear = %d", got)
	}
}

// TestHyperCacheOnRedis_WorksOutOfTheBox checks a cache configured with
// nothing but a store works end to end, on both Redis backends.
func TestHyperCacheOnRedis_WorksOutOfTheBox(t *testing.T) {
	t.Parallel()

	t.Run("redis", func(t *testing.T) {
		t.Parallel()

		exerciseCache(t, newRedisCache(t))
	})

	t.Run("redis cluster", func(t *testing.T) {
		t.Parallel()

		exerciseCache(t, newRedisClusterCache(t))
	})
}

// TestHyperCacheOnRedis_SerializerIsSelectable checks an application can
// pick each serializer with what the public packages export: the built-in
// ones by constructor and by name, and one of its own.
func TestHyperCacheOnRedis_SerializerIsSelectable(t *testing.T) {
	t.Parallel()

	named, err := backend.NewSerializer("json")
	assertSucceeds(t, err, "NewSerializer")

	choices := map[string]backend.Serializer{
		"built-in by constructor": backend.NewJSONSerializer(),
		"built-in by name":        named,
		"typed":                   backend.NewTypedJSONSerializer[session](),
		"hand-written":            handWritten{},
	}

	for name, choice := range choices {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			caches := map[string]cacheUnderTest{
				"redis":         newRedisCache(t, backend.WithSerializer(choice)),
				"redis cluster": newRedisClusterCache(t, backend.WithClusterSerializer(choice)),
			}

			for label, built := range caches {
				assertSucceeds(t, built.Set(t.Context(), "k", sampleSession(), time.Minute), label+": Set")

				if _, found := built.Get(t.Context(), "k"); !found {
					t.Errorf("%s: Get misses the stored value", label)
				}
			}
		})
	}
}

// TestHyperCacheOnRedis_TypedCacheOfStructs checks the typed wrapper works
// over a Redis backend for a struct, given the serializer that names it,
// and for an integer too large for a float64 with no serializer at all.
func TestHyperCacheOnRedis_TypedCacheOfStructs(t *testing.T) {
	t.Parallel()

	const large = int64(1)<<60 + 1

	sessions := hypercache.NewTyped[backend.Redis, session](newRedisCache(t,
		backend.WithSerializer(backend.NewTypedJSONSerializer[session]()),
		backend.WithRedisNamespace("sessions"),
	))

	assertSucceeds(t, sessions.Set(t.Context(), "s1", sampleSession(), time.Minute), "Set")

	got, err := sessions.GetTyped(t.Context(), "s1")
	if err != nil || got != sampleSession() {
		t.Errorf("GetTyped = (%+v, %v), want %+v", got, err, sampleSession())
	}

	counters := hypercache.NewTyped[backend.Redis, int64](newRedisCache(t))

	assertSucceeds(t, counters.Set(t.Context(), "n", large, 0), "Set")

	count, err := counters.GetTyped(t.Context(), "n")
	if err != nil || count != large {
		t.Errorf("typed int64 read as (%d, %v), want %d", count, err, large)
	}
}

// commandCounter counts the commands a client sends, by name.
type commandCounter struct {
	mu     sync.Mutex
	counts map[string]int
}

func (*commandCounter) DialHook(next driver.DialHook) driver.DialHook { return next }

func (c *commandCounter) ProcessHook(next driver.ProcessHook) driver.ProcessHook {
	return func(ctx context.Context, cmd driver.Cmder) error {
		c.note(cmd.Name())

		return next(ctx, cmd)
	}
}

func (c *commandCounter) ProcessPipelineHook(next driver.ProcessPipelineHook) driver.ProcessPipelineHook {
	return func(ctx context.Context, cmds []driver.Cmder) error {
		for _, cmd := range cmds {
			c.note(cmd.Name())
		}

		return next(ctx, cmds)
	}
}

func (c *commandCounter) note(names ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()

	for _, name := range names {
		c.counts[name]++
	}
}

func (c *commandCounter) snapshot() map[string]int {
	c.mu.Lock()
	defer c.mu.Unlock()

	return maps.Clone(c.counts)
}

// TestHyperCacheOnRedis_SendsOnlyTheCommandsOfTheCall pins what a cache
// on Redis costs the server: a write is one SET and a read one GET, and
// nothing runs in the background. Redis expires and evicts by itself, so
// the cache counts nothing, tracks nothing and sweeps nothing there —
// each of which would be a scan of the whole database, the first of them
// on every write of a cache that evicts on the write path.
func TestHyperCacheOnRedis_SendsOnlyTheCommandsOfTheCall(t *testing.T) {
	t.Parallel()

	server := miniredis.RunT(t)

	store, err := redis.New(redis.WithAddr(server.Addr()), redis.WithMaxRetries(-1), redis.WithMinIdleConns(0))
	if err != nil {
		t.Fatalf("redis.New: %v", err)
	}

	t.Cleanup(func() { _ = store.Client.Close() })

	counter := &commandCounter{counts: map[string]int{}}
	store.Client.AddHook(counter)

	config := &hypercache.Config[backend.Redis]{
		BackendType: redisBackendName,
		RedisOptions: []backend.Option[backend.Redis]{
			backend.WithRedisClient(store.Client),
			backend.WithCapacity[backend.Redis](10),
		},
		HyperCacheOptions: []hypercache.Option[backend.Redis]{
			hypercache.WithEvictionInterval[backend.Redis](0), // evict on the write path
			hypercache.WithExpirationInterval[backend.Redis](2 * time.Millisecond),
		},
	}

	built, err := hypercache.New(t.Context(), hypercache.GetDefaultManager(), config)
	if err != nil {
		t.Fatalf("hypercache.New: %v", err)
	}

	ctx := context.WithoutCancel(t.Context())

	t.Cleanup(func() { _ = built.Stop(ctx) })

	const calls = 40

	for i := range calls {
		key := fmt.Sprintf("k%d", i)

		err = built.Set(ctx, key, "v", time.Minute)
		if err != nil {
			t.Fatalf("set %s: %v", key, err)
		}

		if _, found := built.Get(ctx, key); !found {
			t.Fatalf("get %s: not found", key)
		}
	}

	// Many expiration intervals pass.
	time.Sleep(40 * time.Millisecond)

	sent := counter.snapshot()
	if sent["set"] != calls || sent["get"] != calls {
		t.Fatalf("%d writes and %d reads sent %v", calls, calls, sent)
	}

	delete(sent, "set")
	delete(sent, "get")

	// The client's own handshake on a new connection is not the cache's.
	for _, handshake := range []string{"hello", "client", "ping", "auth", "select"} {
		delete(sent, handshake)
	}

	if len(sent) != 0 {
		t.Fatalf("the cache sent commands no call asked for: %v", sent)
	}
}
