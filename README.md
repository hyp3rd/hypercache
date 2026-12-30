# HyperCache

[![Go](https://github.com/hyp3rd/hypercache/actions/workflows/go.yml/badge.svg)][build-link] [![CodeQL](https://github.com/hyp3rd/hypercache/actions/workflows/codeql.yml/badge.svg)][codeql-link] [![Docs](https://img.shields.io/badge/docs-github--pages-blue)](https://hyp3rd.github.io/hypercache/)

> **📖 Full documentation**: <https://hyp3rd.github.io/hypercache/>

## Synopsis

HyperCache is a **thread-safe** **high-performance** cache implementation in `Go` that supports multiple backends with optional size limits, item expiration, and pluggable eviction algorithms. It can be used as a standalone cache (single process or distributed via Redis / Redis Cluster) or wrapped by the [service interface](./service.go) to decorate operations with middleware (logging, metrics, tracing, etc.).

It is optimized for performance and flexibility:

- Tunable expiration and eviction intervals (or eviction on the write path when the eviction interval is set to `0`).
- Debounced & coalesced expiration trigger channel to avoid thrashing.
- Non-blocking manual `TriggerEviction(context.Context)` signal.
- A capacity that is honored: the in-memory cache never stays above it, and what it evicts is what the selected algorithm ranks lowest.
- Exact byte accounting for the in-memory backend when a maximum cache size is set.
- Multiple eviction algorithms with the ability to register custom ones.
- Multiple stats collectors (default histogram) and middleware hooks.

It ships with a default [histogram stats collector](./pkg/stats/histogramcollector.go) and several eviction algorithms. You can register new ones by implementing the [Eviction Algorithm interface](./pkg/eviction/eviction.go) and passing a registry to `WithEvictionAlgorithmRegistry` (see [Eviction algorithms](#eviction-algorithms)):

- [Least recently written (`lru`)](./pkg/eviction/policy_lru.go)
- [Least frequently written, with aging (`lfu`)](./pkg/eviction/policy_lfu.go)
- [Second chance (`clock`)](./pkg/eviction/policy_clock.go)
- [Cache-Aware Write-Optimized LFU (`cawolfu`)](./pkg/eviction/policy_cawolfu.go): `lfu` with a memory of how often keys were written that outlives their eviction
- [Adaptive Replacement Cache (`arc`)](./pkg/eviction/policy_arc.go)

### Features

- Thread-safe & lock‑optimized (sharded map + worker pool)
- High-performance (low allocations on hot paths, pooled items, values sized only when a size limit asks for it)
- Multiple backends (extensible): 1. [In-memory](./pkg/backend/inmemory.go) 1. [Redis](./pkg/backend/redis.go) 1. [Redis Cluster](./pkg/backend/redis_cluster.go)
- Item expiration & proactive expiration triggering (debounced/coalesced). An item's time to live counts from the write, on every backend: reading an item does not extend its life
- Background or write-path (interval = 0) eviction using pluggable algorithms
- Manual, non-blocking eviction triggering (`TriggerEviction()`)
- Maximum cache size (bytes) & capacity (item count) controls for the in-memory backend
- Backends that manage their own capacity (Redis, Redis Cluster, the distributed backend) are left to do so
- Stats collection (histogram by default) + pluggable collectors
- Middleware-friendly service wrapper (logging, metrics, tracing, custom)
- Zero-cost if an interval is disabled (tickers are only created when > 0)

### Optional Management HTTP API

You can enable a lightweight management HTTP server to inspect and control a running cache instance.

Add the option when creating the config:

```go
cfg, err := hypercache.NewConfig[backend.InMemory](hypercache.InMemoryBackend)
if err != nil {
    log.Fatal(err)
}

cfg.HyperCacheOptions = append(cfg.HyperCacheOptions,
    hypercache.WithManagementHTTP[backend.InMemory]("127.0.0.1:9090"),
)

hc, err := hypercache.New(context.Background(), hypercache.GetDefaultManager(), cfg)
if err != nil {
    log.Fatal(err)
}
```

Endpoints (subject to change):

- GET /health – liveness check
- GET /stats – current stats snapshot
- GET /config – sanitized runtime config (now includes replication + virtual node settings when using DistMemory)
- GET /dist/metrics – distributed backend forwarding / replication counters (DistMemory only)
- GET /dist/owners?key=K – current ring owners (IDs) for key K (DistMemory only, debug)
- GET /internal/keys/after – one page of a node's keys, on the peer port (behind the cluster-wide key listing)
- GET /cluster/members – membership snapshot (id, address, state, incarnation, replication factor, virtual nodes)
- GET /cluster/ring – ring vnode hashes (debug / diagnostics)
- POST /evict – trigger eviction cycle
- POST /trigger-expiration – trigger expiration scan
- POST /clear – clear all items (on the distributed backend: on every node of the cluster)
- POST /cluster/decommission – take this node out of the cluster for good, handing its keys over first (DistMemory only)

Bind to 127.0.0.1 by default and wrap with an auth function via `WithMgmtAuth` for production use.

## Installation

Install HyperCache:

```bash
go get -u github.com/hyp3rd/hypercache
```

### Performance

Sample benchmark output (numbers will vary by hardware / Go version):

```bash
goos: darwin
goarch: arm64
pkg: github.com/hyp3rd/hypercache/tests/benchmark
cpu: Apple M2 Pro
BenchmarkHyperCache_Get-12                        72005894          66.71 ns/op         0 B/op           0 allocs/op
BenchmarkHyperCache_Get_ProactiveEviction-12      71068249          67.22 ns/op         0 B/op           0 allocs/op
BenchmarkHyperCache_List-12                       36435114          129.5 ns/op        80 B/op           1 allocs/op
BenchmarkHyperCache_Set-12                        10365289          587.4 ns/op       191 B/op           3 allocs/op
BenchmarkHyperCache_Set_Proactive_Eviction-12      3264818           1521 ns/op       282 B/op           5 allocs/op
PASS
ok   github.com/hyp3rd/hypercache/tests/benchmark 26.853s
```

### Examples

To run the examples, use the following command:

```bash
make run-example group=eviction  # or any other example
```

For a complete list of examples, refer to the [examples](./examples/README.md) directory.

### Observability (OpenTelemetry)

HyperCache provides optional middleware for tracing, metrics and logging.

- Tracing: wrap the service with `middleware.NewOTelTracingMiddleware` using a `trace.Tracer`. A failed call
  ends its span with status Error.
- Metrics: wrap with `middleware.NewOTelMetricsMiddleware` using a `metric.Meter`. It records
  `hypercache.operation.duration` (seconds), with the attributes `cache.operation` and `cache.outcome`
  (`hit`, `miss`, `partial`, `ok`, `error`), and the histograms `hypercache.operation.keys`,
  `hypercache.operation.items`, `hypercache.operation.failed_keys` and `hypercache.key.size`. Keys and values
  are never attributes, so the number of series does not grow with the data.
- Logging: `middleware.NewSlogLoggingMiddleware` (or `NewLoggingMiddleware` for a `Printf`-style logger)
  writes one record per call: the operation, the key length or count, the outcome and the elapsed time, at
  Error level when the call failed. Values are never logged; keys only with `middleware.WithKeyLogging()`.

Example wiring:

```go
svc := hypercache.ApplyMiddleware(svc,
    func(next hypercache.Service) hypercache.Service { return middleware.NewOTelTracingMiddleware(next, tracer) },
    func(next hypercache.Service) hypercache.Service { mw, _ := middleware.NewOTelMetricsMiddleware(next, meter); return mw },
)
```

Use your preferred OpenTelemetry SDK setup for exporters and processors in production; the snippet uses no-op providers for simplicity.

### Eviction algorithms

Algorithm names you can pass to `WithEvictionAlgorithm` (matched without regard to case):

- "lru": evicts the item that was written longest ago (default of `NewInMemoryWithDefaults`)
- "lfu": evicts the item that was written the fewest times since it was added, the oldest among equals (default of `NewConfig`). The count ages: an item written often long ago is overtaken by newer items and evicted, where a plain count would keep it for good (LFU with dynamic aging)
- "clock": second chance: first in, first out, sparing once an item that was written again while it waited
- "cawolfu": Cache-Aware Write-Optimized LFU: "lfu" with a memory of how often keys were written that outlives their eviction. A key that keeps coming back after it was evicted is kept longer than a key seen once
- "arc": Adaptive Replacement Cache (Megiddo and Modha, FAST 2003): keeps items written once apart from items written again, and learns from the keys it evicted how to divide the cache between the two

`New` returns an error for a name that is not registered.

**The algorithms see writes, not reads.** Reading an item with `Get` does not protect it from eviction: "lru" is least recently *written*, and "lfu" counts writes. Reads are kept off the eviction path on purpose, so that a `Get` never takes the eviction lock; see [RFC 0001](docs/rfcs/0001-backend-owned-eviction.md) for the measurements behind that choice.

#### Choosing an algorithm

Because the algorithms see writes only, what matters is how the application writes.

- **It writes a key only when a read misses** (cache-aside, `GetOrSet`). Every item is then written exactly once per stay in the cache. The time of the last write, a count of writes and a second chance for rewritten items all come to the same thing, and "lru", "lfu" and "clock" evict in the order the items arrived. What such a workload still tells an algorithm is that a popular key is written again soon after it was evicted. "cawolfu" exists for this case: it counts every write in a small sketch that is kept apart from the items held, and an item that is added starts with the count the sketch has for its key, from 1 to 15, where "lfu" starts every item at 1. "arc" picks up the same signal through the evicted keys it remembers.
- **It writes keys again while they are cached** (write-through, counters, periodic refreshes). The writes then carry recency and frequency. "lfu" and "cawolfu" keep what is written often, and "arc" balances recently written against repeatedly written items. All three hold on to items in steady use while a long run of items that are written once passes through, which "lru" does not.

Hit ratios in percent on three synthetic workloads, each replayed both ways: a cache of 500 items with the default 32 eviction shards, 100,000 requests, Zipf popularity over 10,000 keys. "Shifting" hands the popularity to other keys eight times during the run; "scans" interrupts a popular set at regular intervals with a run of keys that are requested once. The numbers come from `go test -tags test -run TestHitRatio -v ./pkg/eviction/`, which replays the same traces on every run.

| Algorithm | Static, cache-aside | Static, write-through | Shifting, cache-aside | Shifting, write-through | Scans, cache-aside | Scans, write-through |
| --------- | ------------------- | --------------------- | --------------------- | ----------------------- | ------------------ | -------------------- |
| "lru"     | 53.7                | 58.4                  | 53.4                  | 57.8                    | 37.5               | 41.3                 |
| "clock"   | 53.7                | 59.6                  | 53.4                  | 58.9                    | 37.5               | 42.6                 |
| "lfu"     | 53.7                | 63.1                  | 53.4                  | 57.6                    | 37.5               | 46.7                 |
| "cawolfu" | 59.0                | 64.7                  | 55.6                  | 59.1                    | 43.2               | 48.7                 |
| "arc"     | 60.2                | 62.0                  | 56.6                  | 59.5                    | 46.7               | 48.5                 |

Two things the table does not show:

- **Memory.** Every algorithm keeps the key and a list node for each item. "cawolfu" adds its sketch, 16 to 32 bytes per item of the capacity whatever the keys are, allocated as the cache fills. "arc" remembers evicted keys, up to as many as the cache holds; each costs its key and a list node, about what tracking a cached item costs without its value.
- **"arc" with a single eviction shard.** Each eviction shard runs its own ARC on its share of the capacity. With `WithEvictionShardCount(1)` ARC balances the whole cache at once, which serves a write-through workload better (65.6 instead of 62.0 on the static one above). A cache-aside workload it then cannot learn from at all: every item it holds was written once, those items fill the cache, and ARC keeps no memory of an item evicted in that state, so it evicts in arrival order like "lru". With several shards, the shards that hold less than their share at the moment remember what they evict, and that is where the numbers above come from.

#### Capacity

The capacity is the number of items the cache holds (`backend.WithCapacity`, `SetCapacity`). A capacity of `0` means unlimited: nothing is evicted and nothing is tracked.

- With an eviction interval of `0` the cache evicts as part of the write that takes it over its capacity: after a `Set` it holds at most `capacity` items. Goroutines that write at the same moment evict exactly as many items as they added, never more; while such writes are in flight the count can be above the capacity by their number.
- With an interval the cache may hold more than its capacity between two passes; after each pass it is back within it. `WithMaxEvictionCount` bounds the work of one pass, in which case getting back within capacity can take several passes.
- `SetCapacity` evicts down to a smaller capacity before it returns.

What is evicted is what the algorithm ranks lowest in the whole cache. The cache tracks every key it stores and removes a key from the tracker exactly when the item leaves the cache, so no item can escape eviction and no evicted key lingers in the tracker.

Capacity and eviction apply to the in-memory backend. The Redis, Redis Cluster and distributed backends decide for themselves what to drop (`backend.EvictionOwner`); the cache neither tracks their keys nor evicts from them.

#### Size limit

`WithMaxCacheSize` limits the cache by the size of its values in bytes. While it is set, every value is sized when it is stored, `Allocation()` reports the exact total, and a write that would exceed the limit is rejected with `hypercache.ErrCacheFull` (nothing is evicted to make room). Replacing a value counts only the difference in size. Strings and byte slices count their length, values implementing `encoding.BinaryMarshaler` or `SizeBytes() int` report their own size, and everything else is measured by its CBOR encoding.

Without a size limit values are not sized at all: `Allocation()` and `Item.Size` stay `0`, and storing a value costs no encoding.

#### Sharded eviction (default since v0.5.0)

Eviction state is spread over 32 shards, each with its own lock, using the same key hash as `ConcurrentMap`, so writers of different keys do not queue up behind one eviction lock. Sharding does not change what the capacity means: it is the capacity of the whole cache, not of each shard, and the victim is the lowest-ranked key of all shards.

The order of writes across shards is taken from the clock, so two keys in different shards written within one clock tick may be evicted in either order, and concurrent writers that evict at the same moment each take one of the lowest-ranked keys rather than queue for the very lowest. Use `WithEvictionShardCount(1)` when you need the exact order at the cost of a single lock. Pass any other positive power of two to tune (e.g. `WithEvictionShardCount(64)`).

#### Custom eviction algorithms

Implement `eviction.IAlgorithm`, register it with a registry and hand the registry to the cache:

```go
registry := eviction.NewAlgorithmRegistry() // comes with lru, lfu, clock, cawolfu, arc
registry.Register("mine", func(capacity int) (eviction.IAlgorithm, error) {
    return newMine(capacity), nil
})

config.HyperCacheOptions = append(config.HyperCacheOptions,
    hypercache.WithEvictionAlgorithmRegistry[backend.InMemory](registry),
    hypercache.WithEvictionAlgorithm[backend.InMemory]("mine"),
)
```

The cache tracks keys only: it passes a `nil` value to `Set` and never calls `Get`. A registered algorithm runs as a single instance (it is not sharded) and is built for the capacity of the cache. It is never asked to hold more keys than that: once it is full, a write of a new key evicts first, also when an eviction interval is set.

## API

`NewInMemoryWithDefaults(ctx, capacity)` is the quickest way to start:

```golang
cache, err := hypercache.NewInMemoryWithDefaults(context.Background(), 100)
if err != nil {
    // handle error
}
```

For fine‑grained control use `NewConfig` + `New`:

```golang
config, err := hypercache.NewConfig[backend.InMemory](hypercache.InMemoryBackend)
if err != nil {
    fmt.Fprintln(os.Stderr, err)
    return
}

config.HyperCacheOptions = []hypercache.Option[backend.InMemory]{
    hypercache.WithEvictionInterval[backend.InMemory](time.Minute * 5),
    hypercache.WithEvictionAlgorithm[backend.InMemory]("lfu"),
    hypercache.WithExpirationTriggerDebounce[backend.InMemory](250 * time.Millisecond),
    hypercache.WithMaxEvictionCount[backend.InMemory](100),
    hypercache.WithMaxCacheSize[backend.InMemory](64 * 1024 * 1024), // 64 MiB of values
}
config.InMemoryOptions = []backend.Option[backend.InMemory]{ backend.WithCapacity[backend.InMemory](10) }

cache, err := hypercache.New(context.Background(), hypercache.GetDefaultManager(), config)
if err != nil {
    fmt.Fprintln(os.Stderr, err)
    return
}
defer cache.Stop(context.Background())

err = cache.Set(context.Background(), "key", "value", time.Hour)
if errors.Is(err, hypercache.ErrCacheFull) {
    // the value does not fit under the size limit
}
```

The backend names (`hypercache.InMemoryBackend`, `RedisBackend`, `RedisClusterBackend`, `DistMemoryBackend`), the errors (`hypercache.ErrKeyNotFound`, `ErrCacheFull`, …) and the sort fields (`hypercache.SortByKey`, …) are exported by the root package; code outside this module does not need, and cannot import, the `internal` packages.

### Advanced options quick reference

| Option                          | Purpose                                                                                           |
| ------------------------------- | ------------------------------------------------------------------------------------------------- |
| `WithEvictionInterval`          | Periodic eviction loop; set to `0` to evict as part of the write that exceeds the capacity.       |
| `WithExpirationInterval`        | Periodic scan for expired items.                                                                  |
| `WithExpirationTriggerBuffer`   | Kept for compatibility; no effect (at most one expiration request is ever pending).               |
| `WithExpirationTriggerDebounce` | Drop rapid-fire triggers within a window.                                                         |
| `WithEvictionAlgorithm`         | Select eviction algorithm (lru, lfu, clock, cawolfu, arc, or one you registered).                 |
| `WithEvictionAlgorithmRegistry` | Registry the algorithm name is looked up in; use it to add algorithms of your own.                |
| `WithEvictionShardCount`        | Number of eviction-algorithm shards (default 32; 1 disables sharding).                            |
| `WithMaxEvictionCount`          | Cap number of items evicted per background pass (default `0`: as many as needed).                 |
| `WithMaxCacheSize`              | Max total size of the stored values in bytes (in-memory backend); also turns on size accounting.  |
| `WithStatsCollector`            | Choose stats collector implementation.                                                            |
| `WithManagementHTTP`            | Start optional management HTTP server.                                                            |
| `WithDistReplication`           | (DistMemory) Set replication factor (owners per key).                                             |
| `WithDistVirtualNodes`          | (DistMemory) Virtual nodes per physical node for consistent hashing.                              |
| `WithDistMerkleLeaves`          | (DistMemory) Slices the key space is cut into for anti-entropy (default 4096).                    |
| `WithDistCapacity`              | (DistMemory) Items a node holds at most, primaries and replicas together (0 = no bound).          |
| `WithDistHydration`             | (DistMemory) Whether a starting node pulls its data from peers before reporting ready.            |
| `WithDistMerkleAutoSync`        | (DistMemory) Interval for background Merkle sync (<=0 disables).                                  |
| `WithDistMerkleAutoSyncPeers`   | (DistMemory) Limit peers synced per auto-sync tick (0=all).                                       |
| `WithDistListKeysCap`           | (DistMemory) Cap number of keys fetched via fallback enumeration.                                 |
| `WithDistNode`                  | (DistMemory) Explicit node identity (id/address).                                                 |
| `WithDistSeeds`                 | (DistMemory) Static seed addresses to pre-populate membership.                                    |
| `WithDistTombstoneTTL`          | (DistMemory) Retain delete tombstones for this duration before compaction (<=0 = infinite).       |
| `WithDistTombstoneSweep`        | (DistMemory) Interval to run tombstone compaction (<=0 disables).                                 |
| `WithDistHTTPLimits`            | (DistMemory) Body / response / timeout / concurrency caps for the dist HTTP server + auto-client. |
| `WithDistHTTPAuth`              | (DistMemory) Bearer-token auth (`Token`) plus optional `ServerVerify` / `ClientSign` hooks.       |

### Type-safe access (`Typed[V]`)

The untyped `HyperCache.Get` returns `(any, bool)`, so callers must
type-assert at every call site. `hypercache.NewTyped[T, V]` wraps an
existing `*HyperCache[T]` to provide a compile-time-typed surface
without changing the underlying storage:

```go
hc, _ := hypercache.NewInMemoryWithDefaults(ctx, 10_000)
sessions := hypercache.NewTyped[backend.InMemory, *Session](hc)

_ = sessions.Set(ctx, "u:42", &Session{UserID: "u-42"}, time.Hour)
s, ok := sessions.Get(ctx, "u:42") // s is *Session — no type assert
```

Multiple `Typed[V1]`, `Typed[V2]` views can share one underlying
cache over disjoint keyspaces. Wrong-type reads return `(zero, false)`
by default (fail-soft); use `GetTyped` for an explicit
`sentinel.ErrTypeMismatch`. See
[docs/rfcs/0002-generic-item-typing.md](docs/rfcs/0002-generic-item-typing.md)
for the design and the v3 deep-generics roadmap.

### Redis / Redis Cluster notes

Redis and Redis Cluster manage their own memory: the cache does not track their keys, evict from them, or account for the size of their values, so `WithMaxCacheSize`, the capacity and the eviction options have no effect with these backends. Configure `maxmemory` and an eviction policy on the server instead.

Both backends need Redis 6.0 or later and store each item as one Redis string named `<namespace>:<key>`, with the item's expiration as the key's own TTL. Nothing else is written: there is no index of keys to fall out of step when Redis expires or evicts an item.

```go
store, err := redis.New( // pkg/backend/redis; pkg/backend/rediscluster for a cluster
    redis.WithAddr("cache.internal:6379"),
    redis.WithPassword(password),
    redis.WithTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12}), // without it the connection is plaintext
)

hc, err := hypercache.New(ctx, hypercache.GetDefaultManager(), &hypercache.Config[backend.Redis]{
    BackendType: "redis",
    RedisOptions: []backend.Option[backend.Redis]{
        backend.WithRedisClient(store.Client),
        backend.WithRedisNamespace("sessions"), // default: "hypercache"
    },
})
```

**Namespace.** `WithRedisNamespace` / `WithRedisClusterNamespace` name the cache. `Count`, `List` and `Clear` only see the string keys under `<namespace>:`, so a database can be shared with other applications and with other caches. Give every cache its own namespace, and do not let one namespace be the start of another up to a colon (`app` also owns the keys of `app:sessions`).

**Expiration.** The TTL has millisecond resolution and is rounded up; `0` means no expiry. Writing an item replaces the TTL of the item it overwrites. Expiry and eviction are left to Redis (`maxmemory-policy`).

**Cost.** `Set`, `Get` and `Remove` are one command and one round trip. `Count`, `List` and `Clear` scan the database for the namespace, so their cost grows with the number of keys in the database, not in the cache: keep them off hot paths.

| Operation          | Redis                                   | Redis Cluster                                                      |
| ------------------ | --------------------------------------- | ------------------------------------------------------------------ |
| `Set`, `Get`       | 1 command                               | 1 command                                                          |
| `GetOrSet`         | 1 command (1 transaction before 7.0)    | the same                                                           |
| `Remove` of n keys | 1 command per 1000 keys, 1 round trip   | n commands, 1 pipeline per master                                  |
| `Count`            | 1 scan step per ~1000 keys in the DB    | the same on every master, in parallel                              |
| `List`             | scan, then 1 read per 1000 items        | scan of every master, then n reads, 1 pipeline per master          |
| `Clear`            | scan, with 1 delete per scan step       | scan of every master, with 1 pipeline of deletes per scan step     |

**Redis Cluster.** No command or transaction of the backend addresses more than one hash slot, so the keys of a cache spread over all masters. A hash tag in a key (`{user42}:profile`) places it as usual; a hash tag in the namespace confines the whole cache to one slot.

**Values.** A read returns what was written for these types, whatever the serializer: `[]byte`, `string`, `bool`, `int`, `int8`…`int64`, `uint`, `uint8`…`uint64`, `float32`, `float64`. Every other value goes through the serializer (`WithSerializer` / `WithClusterSerializer`):

| Serializer                                  | A struct or map comes back as                    | Numbers inside it      |
| ------------------------------------------- | ------------------------------------------------ | ---------------------- |
| `backend.NewJSONSerializer()` (the default) | `map[string]any`, slices as `[]any`              | `float64`              |
| `backend.NewTypedJSONSerializer[V]()`       | `V` — use it with `hypercache.NewTyped[T, V]`    | as declared in `V`     |
| `backend.NewNamedTypesJSONSerializer(...)`  | its own type, for each type given a name         | as the type declares   |
| your own `backend.Serializer`               | whatever it decodes into the `*any` it is given  | up to the serializer   |

A named type such as `time.Duration` is not one of the listed types and goes through the serializer too. The cache measures the size of every value with the configured serializer.

A cache that holds several types names them: `backend.NewNamedTypesJSONSerializer(backend.TypeNamed[Session]("session"), backend.TypeNamed[map[string]int]("counters"))`. A value of a named type is stored with its name and read back as that type; a value of any other type is stored as plain JSON. Reading a name the serializer was not given fails with `backend.ErrUnknownTypeName`. The distributed backend takes the same serializers through `backend.WithDistSerializer`, which is what makes a struct or a map arrive on another node as itself (see [docs/distributed.md](./docs/distributed.md#value-types-between-nodes)).

**`GetOrSet`.** On the Redis backends the check and the write are one step on the server: of several callers that store under the same missing key at the same time, one writes and all of them are given its value. It is a single `SET` with `NX` and `GET` on Redis 7.0 or later; on an older server the backend switches by itself to a transaction of two commands, still one round trip. The value travels with every call, whether the key is there or not: where a large value is nearly always present, a `Get` first saves sending it.

**Errors.** `Set`, `Remove`, `List` and `Clear` return the go-redis error, wrapped. `Get` and `Count` cannot return one and report a miss and zero. Code that uses a backend directly can call `GetE` and `CountE` on `*backend.Redis` / `*backend.RedisCluster` for the reason; `backend.ErrInvalidRedisRecord` in that error marks a key holding something this backend did not write.

**Refer to [config.go](./config.go) for complete option definitions and the GoDoc on pkg.go.dev for an exhaustive API reference.**

## Usage

### Distributed backend (DistMemory)

`DistMemory` is the distributed in-memory backend: one instance per node, keys placed on a consistent-hash ring
with virtual nodes and kept on several nodes. Nodes talk over HTTP between processes, or in process for tests.
The [`hypercache-server`](./cmd/hypercache-server/README.md) binary runs one node with a REST API in front;
the same backend can be embedded in any Go program.

How it behaves is described in [docs/distributed.md](./docs/distributed.md). In short:

- **Replication.** Any node coordinates a write or delete and sends it to the key's owners in parallel.
  Replicas keep the newest `(version, origin)` stamp, so re-delivery and reordering are harmless.
- **Consistency.** `ONE`, `QUORUM` or `ALL`, set independently for reads and writes. Quorum reads repair the
  owners that were behind.
- **Repair.** Hinted handoff covers short outages. Anti-entropy reconciles the keys two nodes share and costs
  in proportion to what differs. A node that starts pulls its data from its peers before it reports ready, so
  a rolling restart keeps the cache's content.
- **Membership.** Nodes find each other from seeds, detect failures with direct and indirect probes, and
  spread membership by gossip. A node cut off by a partition rejoins when the partition heals.
- **Partitions.** By default every side of a partition keeps serving and the newer write wins when it heals.
  With a minimum cluster size, the side that is too small stops serving instead.
- **Leaving.** A node taken out for good is decommissioned: it tells its peers and hands its keys over before
  it goes. `Clear` empties the cache on every node, and what was cleared stays cleared.
- **Capacity.** A node can bound the items it holds and evicts least recently used items to stay within it.
- **Rebalancing.** When ownership changes, keys are handed to their new owners and released only once
  delivered.
- **Security.** Shared-token or custom authentication and TLS or mutual TLS on the peer port.

Data lives in memory only: a cluster that loses every owner of a key at once loses the key.

Minimal setup, three nodes that find each other from seeds:

```go
cfg, err := hypercache.NewConfig[backend.DistMemory](hypercache.DistMemoryBackend)
if err != nil { log.Fatal(err) }

cfg.DistMemoryOptions = []backend.DistMemoryOption{
    backend.WithDistNode("node-a", "10.0.0.1:7946"),
    backend.WithDistSeeds([]string{"node-b@10.0.0.2:7946", "node-c@10.0.0.3:7946"}),
    backend.WithDistReplication(3),
    backend.WithDistWriteConsistency(backend.ConsistencyQuorum),
    backend.WithDistHeartbeat(time.Second, 3*time.Second, 6*time.Second),
    backend.WithDistGossipInterval(time.Second),
    backend.WithDistMerkleAutoSync(30*time.Second),
    backend.WithDistHintTTL(30*time.Second),
    backend.WithDistHintReplayInterval(200*time.Millisecond),
    backend.WithDistRebalanceInterval(250*time.Millisecond),
    backend.WithDistHTTPAuth(backend.DistHTTPAuth{Token: os.Getenv("CLUSTER_TOKEN")}),
}

hc, err := hypercache.New(context.Background(), hypercache.GetDefaultManager(), cfg)
if err != nil { log.Fatal(err) }
defer hc.Stop(context.Background())
```

A seed is `id@host:port` or a bare `host:port`; with a bare address the node listening there is asked who it
is. A node address that is not `host:port` labels the node without opening a listener, for nodes that share a
process.

#### Peer transport

The peer listener and the client each node creates for it share one configuration; apply the same options to
every node.

```go
limits := backend.DistHTTPLimits{
    BodyLimit:     16 * 1024 * 1024, // largest request a node accepts
    ResponseLimit: 16 * 1024 * 1024, // largest response a node reads
    IdleTimeout:   60 * time.Second,
    TLSConfig:     tlsConfig,        // non-nil enables HTTPS on both sides
}

auth := backend.DistHTTPAuth{Token: "shared-cluster-secret"}

bi, err := backend.NewDistMemory(ctx,
    backend.WithDistNode("node-a", "127.0.0.1:7001"),
    backend.WithDistReplication(3),
    backend.WithDistHTTPLimits(limits),
    backend.WithDistHTTPAuth(auth),
)
```

`ServerVerify` and `ClientSign` on `DistHTTPAuth` replace the token check with custom logic (JWT, HMAC,
identities derived from client certificates). Without `WithDistHTTPLimits` the defaults are a 16 MiB body cap,
5 s read, write and client timeouts and a 60 s idle timeout. Authentication is off unless configured: protect
the peer port, because whoever reaches it can read and rewrite the cache.

`NewDistMemory` returns an error when the peer address cannot be bound. `DistMemory.Stop` waits for the node's
background work to end.

#### Metrics

`DistMemory.Metrics()`, the management endpoint `/dist/metrics` and, with `WithDistMeterProvider`,
OpenTelemetry instruments under the `dist.` prefix expose replication, repair, anti-entropy, membership,
capacity and rebalancing counters. The list is in [docs/distributed.md](./docs/distributed.md#metrics).

#### Build tags

Test helpers that inspect internals (hint queue size, forced hint replay) are compiled only with the `test`
build tag, which the repository's test targets set:

```bash
go test -tags test ./...
```

Examples can be too broad for a readme, refer to the [examples](./__examples/README.md) directory for a more comprehensive overview.

## License

The code and documentation in this project are released under Mozilla Public License 2.0.

## Author

I'm a surfer, and a software architect with 15 years of experience designing highly available distributed production systems and developing cloud-native apps in public and private clouds. Feel free to connect with me on LinkedIn.

[![LinkedIn](https://img.shields.io/badge/LinkedIn-0077B5?style=for-the-badge&logo=linkedin&logoColor=white)](https://www.linkedin.com/in/francesco-cosentino/)

[build-link]: https://github.com/hyp3rd/hypercache/actions/workflows/go.yml
[codeql-link]: https://github.com/hyp3rd/hypercache/actions/workflows/codeql.yml
