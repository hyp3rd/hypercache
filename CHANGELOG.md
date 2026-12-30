# Changelog

All notable changes to HyperCache are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project adheres to
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- **Structs, maps and slices keep their Go type between nodes, when the nodes are told how.**
  [`WithDistSerializer`](pkg/backend/dist_memory.go) gives the distributed backend the `Serializer` the Redis
  backends already take. Without one, a value that is not bytes, a string or a number still travels as JSON:
  a replica holds a `map[string]any`, a `[]any` or a `float64`, a forwarded read hands back raw JSON, and the
  type a caller sees depends on which node answered. With one, such a value is encoded by the node that sends
  it and restored by the node that receives it, on replication, on a forwarded read and in anti-entropy.
   - New [`NewNamedTypesJSONSerializer`](pkg/backend/serializer.go) and `TypeNamed[V](name)`, for a cache that
     holds several types: a value of a named type is written with its name and read back as that type, a
     `map[string]int` as a `map[string]int`, an `int64` field with all its digits. It works for the Redis
     backends as well. `NewTypedJSONSerializer[V]` remains the choice for a cache of one type.
   - A node without a serializer refuses a serialized value, and a node whose serializer does not know a
     value's type name refuses that value (`ErrUnknownTypeName`), instead of storing something nobody wrote.
     The sender keeps the write as a hint. A set of names that cannot be told apart is refused when the
     serializer is built (`ErrInvalidTypeName`).
   - Every node needs the same serializer. A node of an earlier version stores the encoded bytes as a string,
     so turn the option on once the whole cluster runs this version. The default, no serializer, changes
     nothing on the wire.
   - A value the serializer cannot encode fails the one write it belongs to and is left out of an
     anti-entropy batch, which goes on without it.
   - A transport built by the caller takes the serializer through `DistHTTPTransport.SetSerializer`.
- **`GetOrSet` is one step on the Redis backends.** New `GetOrSet` on
  [`backend.Redis`](pkg/backend/redis.go) and [`backend.RedisCluster`](pkg/backend/redis_cluster.go), which
  the cache uses for its own `GetOrSet`. It used to read the key and then write it, two round trips between
  which every caller that found the key missing stored, and returned, a value of its own. It is now a single
  `SET` with `NX` and `GET`: of several callers that store under the same missing key, one writes and all of
  them are given its value, and the call is one round trip whether the key is there or not.
   - A server older than Redis 7.0 does not know that form and answers with a syntax error. The backend then
     switches, for good, to a transaction of a conditional `SET` and a `GET`: still one step on the server and
     one round trip, at the cost of the stored value being sent back to the caller that stored it.
   - The value travels with every call. Where a large value is nearly always present, a `Get` first saves
     sending it.
   - As before, a value under the key that is not an item of this cache, or an item past its own expiration
     that the server still holds, counts as missing and is replaced.
- **`arc` is a default eviction algorithm.** [`eviction.AlgorithmARC`](pkg/eviction/eviction.go),
  `WithEvictionAlgorithm("arc")`: the Adaptive Replacement Cache of Megiddo and Modha (FAST 2003). It keeps
  items written once apart from items written again and learns how to divide the cache between the two from
  the keys it evicted, of which it remembers up to as many as the cache holds. Every eviction shard runs its
  own ARC on its share of the capacity. The policy follows Fig. 4 of the paper request by request;
  `TestARC_FollowsThePaper` holds it to the figure, written out separately, on seeded traces. With a single
  eviction shard and a cache that is written only when a read misses, ARC has nothing to learn from and
  evicts in arrival order; the README explains why.
- **A comparison of the eviction algorithms in the README**: which one fits which way of writing, what they
  cost in memory, and hit ratios on three seeded traces that
  `go test -tags test -run TestHitRatio -v ./pkg/eviction/` reproduces.
- **The Go client sends every item of a batch to a node that owns its key.** `BatchSet`, `BatchGet` and
  `BatchDelete` ([`pkg/client/batch.go`](pkg/client/batch.go),
  [`pkg/client/batch_split.go`](pkg/client/batch_split.go)) sent a batch to whichever node the rotation
  pointed at, and that node sent on every item it did not own. A client that knows the ring
  (`WithTopologyRefresh`, or a call to `RefreshTopology`) now groups the items by the first owner of their key
  it can address and sends each group to that owner, the groups in flight together. A batch whose keys all
  belong to one node stays one request and goes to that node; without the ring a batch is one request, as
  before. Each request fails over and is retried like any other call. Against three nodes on one machine a
  batch of 200 items took 3.5 ms as one request and 0.32 ms divided by owner for writes at a replication
  factor of 1, 2.06 ms against 0.35 ms for reads at a factor of 2, and the same 9.5 ms for writes at a
  factor of 3, where every node owns every key.
   - A batch may hold any number of items. A group above the 10,000 items a node takes in one request
     (`client.MaxBatchItems`, held equal to the server's limit by a test) goes out in several requests, one
     after the other, all asking the same node first; such a batch used to be refused with 400. The limit on
     the size of one request body is unchanged.
   - The results mirror the input, one per item and in its order, however the batch was divided. The items
     of one node keep their order, so a key written twice in one batch still ends with the later value.
   - New sentinel `client.ErrPartialBatch`, new field `BatchGetResult.Err`. When some requests of a batch
     were answered and others failed, the command returns the results together with an error matching
     `ErrPartialBatch`. The items of the failed requests carry the failure in their `Err`, and the error also
     wraps the failure of the request with the earliest such item. A batch none of whose requests was
     answered returns nil results and the error it returned before.
- **The Go client retries a call that every endpoint failed.**
  [`client.WithRetry(retries, backoff)`](pkg/client/options.go). A call used to fail as soon as each endpoint
  had failed once, which is what a blip of the network or the wrong moment of a rolling restart does to all
  of them together. It now waits and goes over the endpoints again, twice by default: after 50 ms and after
  100 ms, each wait shortened by up to half so that callers which failed together do not return together,
  and never longer than a second. The caller's context bounds the waits: a call whose deadline falls before
  the next retry returns the failure it has at once, and cancelling ends a wait. The error after the last
  walk is what the endpoints answered on that walk and matches the sentinels it matched before.
- **A benchmark gate and a coverage floor in CI.**
   - [`bench`](.github/workflows/bench.yml) runs on every pull request that touches Go code. It measures the
     base and the head on the same runner in ten alternating rounds, each a process of its own, over the
     single-goroutine benchmarks of the hot paths: the ring, the store, the eviction policies, the cache, the
     distributed backend in one process, and the client's routing. It fails when the samples vouch for a
     loss: when the whole confidence interval of the change from base to head lies above a limit. The limit
     is 10% for time and for bytes per operation, and any growth for allocations. A benchmark whose samples
     agree fails on a loss little above the limit; one whose samples are spread needs a larger loss, and a
     difference that could be the machine's doing is not held against the change. The selection and the
     limits are in [`scripts/ci/bench-compare.sh`](scripts/ci/bench-compare.sh), the method in
     [`scripts/ci/bench-judge.awk`](scripts/ci/bench-judge.awk); `make bench-compare BASE=<checkout>` runs
     the same comparison locally, in about twenty minutes.
   - The limits are measured, on a developer machine. One tree was compared with itself in two runs of 110
     benchmarks and twenty rounds, and the rounds divided at random into two sides 20,000 times: the gate
     fails 0.1% to 0.3% of the divisions. Judged by medians more than 20% apart that `benchstat` tells from
     noise, which is what the gate did at first, 2.4% to 3.6% of them fail, and a limit of 10% fails a fifth.
     A loss of 15% is caught nine times in ten for 66 to 83 of the 110 benchmarks. The ones on a million
     keys, whose samples are spread by a quarter, need 30% to 50%. Planted in the read path of the store, a
     loss of 13% failed the gate and one of 2% passed it. A shared runner has not been measured.
   - A change that makes something slower on purpose says so in
     [`scripts/ci/bench-accepted.txt`](scripts/ci/bench-accepted.txt), where its reviewer reads it: the
     benchmarks, the reason, and a date after which the line no longer counts. The gate reports what such a
     line covers and does not fail. The change that brings in the workflow has two lines: `cawolfu` does
     real work now where it was `lru` order, and the exported `LFUAlgorithm` is slower at a million keys
     (under "Changed"). The label `bench-accepted` on a pull request makes a single run report only.
   - The gate checks itself before it measures:
     [`scripts/ci/bench-judge-test.sh`](scripts/ci/bench-judge-test.sh) gives the judge measurements whose
     verdict is known. A judge that stopped working with the runner's `awk` would find nothing, and a gate
     that finds nothing passes.
   - The `test` workflow takes coverage in a job of its own, counted across packages: a line of
     `pkg/backend` that only a test under `tests/` reaches now counts. The old artifact looked at each
     package through its own tests only. The job writes a table per package to its summary
     ([`scripts/ci/coverage-summary.sh`](scripts/ci/coverage-summary.sh)); `make cover` does the same
     locally. `COVERAGE_MIN` in `.project-settings.env` is the floor, 89%: below it the job fails, and so
     does `make cover`. The module stands at 90.4% (8,735 of 9,662 statements; a second run differed by one
     statement), and at 90.3% on Linux in a container with four processors.

- **Decommissioning: a node can leave the cluster for good without losing what it holds.**
  [`DistMemory.Decommission`](pkg/backend/dist_decommission.go), `HyperCache.DistDecommission`, and
  `POST /cluster/decommission` on the server's management port. Until now a node removed from a cluster was
  noticed like one that crashed: its peers waited out the failure detector and rebuilt its copies from the
  replicas that remained, and with a replication factor of 1 its keys were gone. A decommissioned node
  drains, announces its own departure, and hands every key it holds to the key's new owners before the call
  returns. Its peers take it off their rings at once, without counting a death. Writes made during the
  hand-over are kept: the node stops taking new items under the same lock a store takes, so nothing can land
  behind the hand-over, and the receivers keep the newer of what they hold and what they are handed.
   - Membership has a fourth state, `left`, ordered above `dead`. Only the member itself declares it, under a
     raised incarnation, so peers take it as said where a death notice from a third party is first checked as
     a suspicion. The record is kept and forgotten like a dead member's; a node started again under the same
     ID rejoins.
   - A call that cannot deliver every key in time returns an error and keeps those keys; calling again
     resumes. The only node of a cluster refuses with the new `ErrNoOtherMember`.
   - A decommissioned member is not listed by `GET /v1/cluster/topology`, and the Go client now uses only
     members reported `alive` or `suspect`. New metric `MembersLeft` (`dist.members.left`).
   - A node of an earlier version ignores the announcement and notices the departure through its failure
     detector, as before.
- **A minimum cluster size, for a cluster that must not serve from the small side of a partition.**
  [`WithDistMinClusterSize`](pkg/backend/dist_memory.go) (`HYPERCACHE_MIN_CLUSTER_SIZE`,
  `cluster.minClusterSize` in the chart; off by default). A node cut off from its peers declares them dead
  and carries on with the members it still sees, so without this both sides of a partition accept writes and
  a side that missed a delete keeps serving the deleted value. With a minimum, a node that sees fewer members
  stops coordinating: writes and deletes return the new `ErrClusterTooSmall` and apply nothing, and reads
  miss. The server answers its data routes with 503 and the new code `CLUSTER_TOO_SMALL`, reads included,
  and fails `/readyz`; the Go client rests such an endpoint, asks the others, and reports
  `client.ErrClusterTooSmall` when none serves. Set it to a majority of the intended cluster size. New metric
  `RefusedClusterTooSmall` (`dist.refused.cluster_too_small`). The docs claimed that `QUORUM` or `ALL` kept a
  minority from accepting writes; that holds only until the failure detector takes the other side off the
  ring, and the docs now say so.
- **The Go client replaces an OIDC token the cache refuses.** A cache stops accepting a token before its
  expiry when its signing keys rotate or the token is revoked; the client used to return `ErrUnauthorized`
  until the token expired by itself. It now drops the token, fetches another and repeats the request once.
  Requests refused together share one exchange, and a token refused within 30 seconds of its issue is not
  replaced, so a cache that refuses every token costs the identity provider one exchange per 30 seconds.
- **`hypercache.ErrKeyTooLong` and `hypercache.ErrClusterTooSmall`.** The distributed backend returned the
  first since keys were limited, but an application could not match it: the error lived in an internal
  package only.
- **A restarted node recovers its data before it reports ready.** A node that starts with peers pulls the
  keys it shares with each of them and only then reports ready ([`DistMemory.Ready`](pkg/backend/dist_antientropy.go),
  the server's new public `GET /readyz`). An orchestrator that waits for readiness between restarts therefore
  keeps the cache's content through a rolling restart when the replication factor is 2 or more; before, each
  restarted node came back empty and five nodes restarted in turn ended with nothing. Peers that have never
  answered are not waited for, so the first nodes of a new cluster are ready at once.
  `WithDistHydration(false)` starts a node empty on purpose; `WithDistHydrationTimeout` bounds the wait.
- **Capacity on the distributed backend.** [`WithDistCapacity`](pkg/backend/dist_capacity.go) bounds the items
  a node holds, primaries and replicas together, and the server applies `HYPERCACHE_CAPACITY`, which it used
  to parse and ignore. A node over its bound evicts the least recently used of a few sampled items. An
  eviction leaves no tombstone; the other owners are told and drop their copies, so replicas stay aligned.
  New metrics `Evictions` and `EvictionsFromPeers` (`dist.evictions`, `dist.evictions.from_peers`).
- **`GET /v1/cluster/topology`** on the client API returns every member with the base URL of its client API
  and the ring parameters, so a client can learn where the other nodes are and route by key. Nodes announce
  their API URL through membership ([`WithDistAPIURL`](pkg/backend/dist_membership.go),
  `HYPERCACHE_API_ADVERTISE`, derived from the peer address when unset).
- **Server settings:** `HYPERCACHE_DIST_ADVERTISE` (address peers dial when it differs from the listen
  address), `HYPERCACHE_DIST_TOKEN`, `HYPERCACHE_DIST_TLS_CERT` / `_KEY` / `_CA` (TLS and mutual TLS on the
  peer port), `HYPERCACHE_DIST_ALLOW_INSECURE`, `HYPERCACHE_SYNC_INTERVAL` (anti-entropy, 30 s by default; the
  server did not run it before) and `HYPERCACHE_SHUTDOWN_GRACE`.
- **Backend options:** `WithDistAdvertiseAddr`, `WithDistDeadMemberRetention`, `WithDistMerkleLeaves`. New
  metric `RebalanceScans` (`dist.rebalance.scans`).
- **Redis backends: namespaces, typed values and reads that report errors.**
  [`WithRedisNamespace` / `WithRedisClusterNamespace`](pkg/backend/redis.go) name a cache inside a database it
  may share (default `hypercache`). [`backend.Serializer`](pkg/backend/redis_common.go) is the exported
  serializer interface, with `NewJSONSerializer`, `NewTypedJSONSerializer[V]` (structs come back as `V`, which
  makes `hypercache.NewTyped` usable on Redis) and `NewSerializer(name)`. `GetE` and `CountE` on `*Redis` and
  `*RedisCluster` return the error that `Get` and `Count` can only show as a miss and a zero.
  `rediscluster.WithDialTimeout` is new.
- **`HYPERCACHE_API_TLS_CLIENT_AUTH=optional`** lets callers without a client certificate through the TLS
  handshake of the client API, to authenticate with a token, a password or OIDC. With a client CA configured
  the listener required a certificate from everyone, which locked every other kind of caller out; `require`
  stays the default.
- **Root package: errors, backend names and sort fields without internal imports.** The `Err*` values, the
  backend names (`InMemoryBackend`, `RedisBackend`, `RedisClusterBackend`, `DistMemoryBackend`), the
  `Default*` settings and `SortBy*` are exported from `hypercache`, so a program can match an error or name a
  backend without importing `internal/...`. `WithEvictionAlgorithmRegistry` makes an algorithm registered by
  the application usable by name, and `New` validates the name.
- **`eviction.Tracker`** ([`pkg/eviction/tracker.go`](pkg/eviction/tracker.go)) orders the keys a cache holds
  and names the one to evict, across shards; `backend.EvictionOwner` and `backend.ExpirationOwner` mark
  backends that enforce their own capacity or drop expired items by themselves.
- **Middleware: a `log/slog` logging middleware and options for the metrics one.**
  [`NewSlogLoggingMiddleware`](pkg/middleware/logging.go) logs through a `*slog.Logger` (success at Debug,
  failure at Error; `WithLogLevel`, `WithKeyLogging`). `NewOTelMetricsMiddleware` takes `WithMetricsBackend`
  and `WithMetricsAttributes`. The metric and attribute names are exported constants.
- **Stats: collectors can be implemented outside the module.** `stats.Name` and the `stats.Stat*` constants
  are exported, so `ICollector` no longer mentions a type from an internal package. `Stat` gains `Kind` and
  `Value`.
- **Go client: owner-aware routing and four new error values.** With the topology known, single-key commands
  go to the key's owners first, primary first ([`pkg/client/routing.go`](pkg/client/routing.go)); the client
  builds its ring with the same code as the nodes. New sentinels `ErrRedirect`, `ErrTokenAcquisition`,
  `ErrTopologyUnsupported` and `ErrClosed`.

- **Cluster-wide key browser (`GET /v1/cache/keys`).** New v1 client-API endpoint that fans out across every
  alive peer, dedupes replicas, sorts, and returns a paged slice — designed for the operator-debug workflow of
  "browse / refine a search" rather than as a primary data-access path. The `q` parameter switches between two
  modes via a small classifier: patterns containing any of `*`, `?`, `[` go through Go's `path.Match`
  (platform-agnostic glob — `filepath.Match`'s OS-specific separator semantics are wrong for arbitrary string
  keys); everything else is treated as a literal prefix via `strings.HasPrefix`. Two hard caps bound the worst
  case: `max` (default 10000, ceiling 50000) for the full deduplicated result set held in memory, and `limit`
  (default 100, ceiling 500) for the page size — `cursor` paging is offset-based against the sorted set so
  successive pages are stable across requests. Per-peer fan-out failures are best-effort: the failed peer ID
  lands in `partial_nodes` rather than failing the whole call, mirroring the read-repair and hint-replay
  contracts elsewhere in the cluster. Returns 501 when the underlying backend isn't `DistMemory` (this
  endpoint requires a cluster). The new method [`(*DistMemory).ListKeys`](pkg/backend/dist_keys.go) drives the
  fan-out via `errgroup` with a `listKeysAccumulator` merge struct keyed by a single mutex; the self-peer
  slice walks local shards directly (no HTTP self-hop). The `DistTransport` interface grows a new method
  `ListKeys(ctx, nodeID, pattern)` with implementations in `InProcessTransport` (direct shard scan),
  `DistHTTPTransport` (extends the existing `/internal/keys` path with an optional `q` query param — backward
  compatible; cursor semantics unchanged), and `chaosTransport` (pass-through with the same drop/latency
  injection hooks as the other verbs). Unit tests in
  [`pkg/backend/dist_keys_test.go`](pkg/backend/dist_keys_test.go) pin the prefix-vs-glob classifier across
  twelve table cases and the malformed-glob → `path.ErrBadPattern` surface; HTTP smoke tests in
  [`cmd/hypercache-server/handlers_test.go`](cmd/hypercache-server/handlers_test.go) drive seed → paged walk →
  assert union and no cross-page duplicates, plus 400 surfaces for invalid cursor and malformed glob; five
  integration tests in
  [`tests/hypercache_distmemory_listkeys_test.go`](tests/hypercache_distmemory_listkeys_test.go) cover
  cluster-wide dedup at RF=3 across 5 nodes (50 unique seeds → 50 keys, not 150 = 50 × RF=3), prefix vs glob
  filters, and `max`-triggered truncation. Route registration order matters in Fiber's trie router:
  `/v1/cache/keys` must come before `/v1/cache/:key`, otherwise the parameterized handler shadows it with
  `key="keys"`. OpenAPI spec entry (`ListKeysResponse` schema + operation) added to
  [`cmd/hypercache-server/openapi.yaml`](cmd/hypercache-server/openapi.yaml); the drift-detector test in
  [`cmd/hypercache-server/openapi_test.go`](cmd/hypercache-server/openapi_test.go) catches future spec / route
  mismatches.
- **Async read-repair batching (Phase 4) + unconditional `ForwardSet`-only repair.** Two composing changes in
  the same PR that together cut the wire-call cost of read-repair under quorum reads. (1) The defensive
  `ForwardGet` probe in `repairRemoteReplica` is gone — every repair is now exactly one `ForwardSet`, because
  the receiver's `applySet` already version-compares and noops downgrades, so the probe was pure duplication.
  ~50% wire-call reduction per repair regardless of batching. (2) New opt-in
  [`backend.WithDistReadRepairBatch(interval, maxBatchSize)`](pkg/backend/dist_memory.go) option queues
  repairs by destination peer + key (last-write-wins by `(version, origin)`) and dispatches per-peer batches
  on the interval or when a peer's pending count hits `maxBatchSize`. Concurrent reads of the same hot key
  produce ONE repair through the queue, not N — the coalescer collapses duplicate `(peer, key)` entries and
  bumps the new `dist.read_repair.coalesced` counter per collapsed enqueue. Disabled by default
  (`interval == 0` = current synchronous behavior preserved, so `TestDistMemoryReadRepair` and
  `TestDistMemoryRemoveReplication` pass byte-identical). Clean shutdown drains the queue inside `Stop()`;
  crash exit loses queued repairs by design, with merkle anti-entropy as the convergence safety net. New
  [`pkg/backend/dist_read_repair.go`](pkg/backend/dist_read_repair.go) hosts the `repairQueue` type with
  errgroup-driven per-peer parallel `ForwardSet` dispatch. Eight unit tests in
  [`pkg/backend/dist_read_repair_test.go`](pkg/backend/dist_read_repair_test.go) cover the coalesce rule (same
  `(peer, key)` keeps the higher version, distinct peers stay independent), the size-threshold inline flush,
  the nil-transport noop path, the `Stop()` drain semantics, the `(version, origin)` tie-break rule, and
  concurrent-enqueue race-safety. Three integration tests in
  [`tests/hypercache_distmemory_readrepair_batch_test.go`](tests/hypercache_distmemory_readrepair_batch_test.go)
  drive the end-to-end shape — a 3-node RF=3 ConsistencyQuorum cluster, one node's local copy dropped, N
  concurrent Gets from a third node — and assert the batched flush heals the dropped node, parallel reads
  coalesce to ≤2 dispatches (one per remote owner) regardless of N, and `Stop()` drains queued repairs before
  returning. Two new OTel metrics: `dist.read_repair.batched` (per actual `ForwardSet` dispatched by the
  queue's flusher) and `dist.read_repair.coalesced` (per duplicate-enqueue collapsed). New "Tuning —
  read-repair batching" section in [`docs/operations.md`](docs/operations.md) covers the option shape, the
  divergence-window trade-off, the two metrics, and when to enable it (high read-amplification with stable hot
  keys).
- **Token-refresh visibility for the OIDC source.** Closes RFC 0003 open question 6: the
  `WithOIDCClientCredentials` source now wraps its `oauth2.TokenSource` with a logger that emits one
  `"oidc token rotated"` Info line per real rotation (expiry change), staying silent on cached returns.
  Operators debugging "why are my requests suddenly 401?" now see token age in the structured log alongside
  the other lifecycle events. The wrapper holds the `*Client` by reference rather than capturing `c.logger` at
  construction time, so `WithLogger` applied AFTER `WithOIDCClientCredentials` still reaches the rotation log
  surface. Three unit tests in [`pkg/client/oidc_logging_test.go`](pkg/client/oidc_logging_test.go) cover the
  rotation-logs case, the cached-returns-stay-silent case, and the nil-Client defensive path.
- **`GET /v1/me/can` capability probe + `Client.Can(ctx, capability)` SDK method.** Closes RFC 0003 open
  question 5: callers can now check "do I have write?" without the speculative-write pattern (try the action,
  catch the 403). The server endpoint validates against a closed set of capability strings (`cache.read` /
  `cache.write` / `cache.admin`); unknown values return 400 BAD_REQUEST so typos surface as client errors
  rather than silently degrading to allowed=false. The SDK method mirrors this: `(true, nil)` / `(false, nil)`
  for the allow/deny answers; `errors.Is(err, ErrBadRequest)` for the spelling-mistake path.
  `Identity.HasCapability` added to [`pkg/httpauth/policy.go`](pkg/httpauth/policy.go) as the single
  authoritative check used by both the server handler and the SDK. Three handler tests in
  [`cmd/hypercache-server/me_test.go`](cmd/hypercache-server/me_test.go) cover allowed/denied/unknown; three
  SDK tests in [`pkg/client/client_test.go`](pkg/client/client_test.go) cover the parallel surface. OpenAPI
  spec ([`cmd/hypercache-server/openapi.yaml`](cmd/hypercache-server/openapi.yaml)) gains the `/v1/me/can`
  operation + `CanResponse` schema. New "Probing a single capability with `Can`" and "Token-refresh
  visibility" sections in [`docs/client-sdk.md`](docs/client-sdk.md).
- **Chaos hooks for resilience testing (Phase 7).** New
  [`backend.WithDistChaos(*Chaos)`](pkg/backend/dist_chaos.go) option transparently wraps the dist transport
  with configurable fault injection — drop rate and latency injection, both with per-call probability rolls
  off a crypto-seeded math/rand source. The wrapper is automatic for both the explicit `WithDistTransport`
  path and the auto-wired HTTP transport, so chaos covers every dist call uniformly. Disabled by default (zero
  overhead) and opt-in by design — the doc comment is explicit that this is a test-only surface with no
  production safety net. Atomic mutators (`SetDropRate`, `SetLatency`) let tests enable chaos mid-run, drive
  the cluster, then heal — exactly the shape the rebalance flake we caught in May 2026 needed to be surfaced
  deterministically. Two new OTel metrics: `dist.chaos.drops` (calls dropped) and `dist.chaos.latencies`
  (calls with latency injected). Eight unit tests in
  [`pkg/backend/dist_chaos_test.go`](pkg/backend/dist_chaos_test.go) cover every branch (DropRate=1 always
  drops, DropRate=0 never drops, latency injection fires + delays the call, nil-Chaos passes through
  unchanged, the disabled-but-installed wrapper is a pass-through, concurrent calls are race-free under -race,
  boundary clamping for out-of-range probabilities, nil-receiver safety on the Metrics() snapshot path). Two
  integration tests in [`tests/integration/dist_chaos_test.go`](tests/integration/dist_chaos_test.go) drive
  the canonical resilience scenario — 80% drops force the hint queue to absorb replica fan-out failures;
  disabling chaos lets the replay loop drain the queue. New "Chaos hooks (resilience testing)" section in
  [`docs/operations.md`](docs/operations.md) with the usage shape and the "what this catches that CI flake
  hunting won't" rationale.
- **Batch operations on the client SDK.** `BatchSet`, `BatchGet`, `BatchDelete` close the v1 SDK gap PR3's
  stopping conditions called out — the raw OIDC example demonstrated batch round-trips but the SDK had no
  equivalent. Each method takes a slice and returns per-item results so a single HTTP call can carry
  mixed-outcome batches (some stored, some draining) without forcing the caller to either fail-the-whole-batch
  or parse the wire envelope by hand. Per-item `Err` is the standard `*StatusError`, so
  `errors.Is(result.Err, client.ErrDraining)` works inside per-item handling the same way it does for
  single-key calls. Empty input short-circuits to an empty result slice without dispatching an HTTP request.
  Eight new test cases in [`pkg/client/batch_test.go`](pkg/client/batch_test.go) cover the happy path for each
  verb, per-item failures, mixed found/missing in `BatchGet`, empty-input no-op, and the HTTP-level
  failure-wraps-`ErrAllEndpointsFailed` regression guard. The OIDC example
  ([`__examples/distributed-oidc-client/main.go`](__examples/distributed-oidc-client/main.go)) gains a final
  `BatchSet` step demonstrating the surface, and [`docs/client-sdk.md`](docs/client-sdk.md) grows a dedicated
  "Batch operations" section explaining the per-item granularity contract.
- **Client SDK reference + example migration.** New [`docs/client-sdk.md`](docs/client-sdk.md) is the
  recommended starting point for Go consumers — covers every auth mode (bearer / Basic / OIDC client
  credentials / custom mTLS via `WithHTTPClient`), the multi-endpoint failover policy, topology refresh
  semantics with the 1s floor and seed fallback, the full sentinel + `*StatusError` recipe set, and the
  production caveats (connection pooling, retry policy, OTel propagation, OIDC refresh visibility). The
  existing hand-rolled HTTP demo at `__examples/distributed-oidc-client/` was renamed to
  [`__examples/distributed-oidc-client-raw/`](__examples/distributed-oidc-client-raw/) — kept in-tree as the
  "what the SDK does under the hood" reference and for non-Go consumers reading along — while
  [`__examples/distributed-oidc-client/`](__examples/distributed-oidc-client/) is now the ~150-line SDK
  consumer that collapses the prior 480 lines down by ~70%. Top-level
  [`__examples/README.md`](__examples/README.md) lists both with the SDK version flagged as recommended. The
  SDK page is registered under Reference in [`mkdocs.yml`](mkdocs.yml) alongside the API reference and
  changelog.
- **`pkg/client` — Go SDK for hypercache-server clusters.** Closes the three operational gaps the OIDC-client
  example surfaced: - **Multi-endpoint HA without an external LB.** `client.New([]string{...}, opts...)`
  accepts a slice of seed endpoints. Each request picks one at random; on transport failure / 5xx / 503
  (draining) the client walks to the next. 4xx (auth, scope, not-found, bad-request) are deterministic and do
  NOT trigger failover. See [RFC 0003](docs/rfcs/0003-client-sdk-and-redis-style-affordances.md) for the
  failover policy rationale (F2 random with crypto-seeded math/rand). - **Optional topology refresh.**
  `WithTopologyRefresh(interval)` enables a background loop that pulls `/cluster/members` and updates the
  in-memory endpoint view, so nodes added or removed after deploy become visible without redeploying
  consumers. The original seeds remain as a permanent fallback when the live view ever empties. - **Four auth
  modes coexisting in one API.** `WithBearerAuth`, `WithBasicAuth`, `WithOIDCClientCredentials` (full OAuth2
  client-credentials flow with auto-refresh), and `WithHTTPClient` (bring your own mTLS-configured client).
  Mutually exclusive: the last applied wins. - **Stable, typed error surface.** Sentinels (`ErrNotFound`,
  `ErrUnauthorized`, `ErrForbidden`, `ErrDraining`, `ErrBadRequest`, `ErrInternal`, `ErrAllEndpointsFailed`,
  `ErrNoEndpoints`) compose with `errors.Is`. `*StatusError` carries the cache's canonical
  `{ code, error, details }` envelope for callers that need finer discrimination via `errors.As`. - **Typed
  command surface.** `Set`, `Get` (raw bytes), `GetItem` (full envelope with version/owners), `Delete`,
  `Identity` (the `/v1/me` canary including the new capabilities field), `Endpoints` (the current view),
  `RefreshTopology` (manual refresh for tests/operators), `Close`. - **Full test coverage** in
  [`pkg/client/client_test.go`](pkg/client/client_test.go): happy-path round-trip, JSON-envelope decode, every
  auth mode against httptest stubs, 5xx failover, 4xx no-failover (regression guard), exhaustive-failure
  wrapping, every sentinel's `errors.Is` mapping, topology refresh, partition-survives-empty-refresh failsafe,
  and constructor input validation.
- **HTTP Basic auth as a first-class credential class (Redis-style `AUTH user pass`).** New top-level `users:`
  block in `HYPERCACHE_AUTH_CONFIG` accepts bcrypt-hashed passwords. Each user resolves to the same
  `Identity{ID, Scopes}` shape as every other auth mode, so all four mechanisms (static bearer → Basic → mTLS
  → OIDC) coexist in one cluster with consistent downstream behavior. Fail-closed posture: Basic over
  plaintext is refused by default; operators opt into dev-only plaintext via `allow_basic_without_tls: true`.
  Implementation in [`pkg/httpauth/policy.go`](pkg/httpauth/policy.go) with bcrypt verification via
  `golang.org/x/crypto/bcrypt`. Threat note: bcrypt-per-request is CPU-bound; rate-limiting is left to a
  fronting LB (see [RFC 0003](docs/rfcs/0003-client-sdk-and-redis-style-affordances.md) open question 3).
- **`/v1/me` now returns a `capabilities` field.** Stable capability strings derived 1:1 from scopes (`read` →
  `cache.read`, etc.). Clients should prefer `capabilities` over `scopes` for forward-compatibility: if a
  scope is later split into multiple capabilities, scope-keyed clients break but capability-keyed clients keep
  working. OpenAPI spec ([`cmd/hypercache-server/openapi.yaml`](cmd/hypercache-server/openapi.yaml)) updated
  to reflect the new required field; the binary's embedded spec is the contract.
- **Tests pinning the new auth contract.** [`pkg/httpauth/policy_test.go`](pkg/httpauth/policy_test.go) covers
  Basic resolves on correct credentials, rejects on wrong passwords/users/malformed headers, refuses plaintext
  by default, and documents the bearer-wins-over-Basic chain order via a Locals-introspection test.
  [`pkg/httpauth/loader_test.go`](pkg/httpauth/loader_test.go) covers the YAML round-trip plus the
  fail-loud-at-boot guards for malformed bcrypt hashes and empty usernames.
- **Operator runbook updates.** [`docs/oncall.md`](docs/oncall.md) Auth failures section gains a Basic-auth
  debugging row covering the `curl -u user:pass /v1/me` canary and the plaintext-refused failure mode.
- **Migration-source observability for the hint queue.** Hints produced by rebalance migrations are now tagged
  at queue time and tracked in a dedicated set of counters alongside the existing aggregate metrics. Five new
  OTel metrics: `dist.migration.queued`, `dist.migration.replayed`, `dist.migration.expired`,
  `dist.migration.dropped`, and `dist.migration.last_age_ns` (queue residency of the most-recently-replayed
  migration hint — direct signal of new-primary reachability during rolling deploys). Existing `dist.hinted.*`
  counters keep their meaning as the aggregate across both sources, so operators can derive replication-only
  as `aggregate - migration`. Implementation reuses the proven hint queue infrastructure (TTL, caps, replay,
  drop logic) — no second queue, no second drain loop. Tests in
  [`pkg/backend/dist_migration_hint_test.go`](pkg/backend/dist_migration_hint_test.go) cover source-tag
  preservation through queue→replay, per-source counter increments on every terminal path (replay success,
  expired, transport drop, global-cap drop), and the not-found keep-in-queue path.
- **Adaptive Merkle anti-entropy scheduling.** New
  [`backend.WithDistMerkleAdaptiveBackoff(maxFactor)`](pkg/backend/dist_memory.go) option lets the auto-sync
  loop double its sleep interval after each tick that finds zero divergence across every peer, capped at
  `maxFactor`. Any tick with at least one dirty peer snaps the factor back to 1× immediately — recovery is
  never lazy. Disabled by default (factor=0 or 1) so existing deployments see no behavior change. Two new OTel
  metrics expose the state: `dist.auto_sync.backoff_factor` (gauge) and `dist.auto_sync.clean_ticks`
  (counter). Each factor change is logged once at Info (`merkle auto-sync backoff factor changed`) — no
  per-tick log spam. Unit tests in
  [`pkg/backend/dist_adaptive_backoff_test.go`](pkg/backend/dist_adaptive_backoff_test.go) cover the ramp, the
  cap, the dirty-tick reset, and the disabled-by-default back-compat invariant.
- **Structured logging for background loops and cluster lifecycle.** HyperCache gained a
  `WithLogger(*slog.Logger)` option ([config.go](config.go)) that wires a structured logger through the
  wrapper. Previously the eviction loop, expiration loop, and HyperCache lifecycle ran fully silent —
  operators had to infer activity from counters. Now: - `eviction loop starting / stopped` with interval,
  max_per_tick, algorithm; per-tick `eviction tick` at Info when items were evicted, Debug when idle
  ([hypercache_eviction.go](hypercache_eviction.go)). - `expiration loop starting / stopped`; per-tick
  `expiration tick` with the same shape ([hypercache_expiration.go](hypercache_expiration.go)). -
  `eviction triggered` on every manual `TriggerEviction` call; debounced/ coalesced triggers log at Debug.
- **DistMemory background-loop startup + cluster-lifecycle logging.** Each loop announces itself with its
  operational knobs so operators can verify configuration from logs alone:
- **AddPeer / RemovePeer log records.** `peer added to membership` and `peer removed from membership` with
  addr, id, and post-mutation member count. Dynamic cluster joins were previously invisible to log-based
  observers. ([pkg/backend/dist_memory.go](pkg/backend/dist_memory.go))
- **Tests pinning the new log contract.** [`hypercache_logging_test.go`](hypercache_logging_test.go) asserts
  the eviction/expiration startup records on a real cache instance with a JSON-captured logger.
  [`tests/integration/dist_logging_test.go`](tests/integration/dist_logging_test.go) asserts the
  cluster-join + AddPeer records against a real DistMemory node. WithLogger(nil) is covered as a documented
  reset-to-discard contract so embedded callers can silence the surface at runtime.

### Wiring

- The `hypercache-server` binary now passes its structured slog.Logger through `WithLogger` so the new lines
  surface in the binary's JSON output alongside the existing dist-transport logs.

- **OIDC verifier on the client API (`Policy.ServerVerify` hook).** When `HYPERCACHE_OIDC_ISSUER` +
  `HYPERCACHE_OIDC_AUDIENCE` are set, the binary fetches the IdP's `/.well-known/openid-configuration` at
  boot, builds a go-oidc-backed JWT verifier, and attaches it to
  [`Policy.ServerVerify`](pkg/httpauth/policy.go). JWTs presented via `Authorization: Bearer <jwt>` are
  validated for signature and `iss`/`aud`/`exp`/`iat`/`nbf`, then the configured identity claim
  (`HYPERCACHE_OIDC_IDENTITY_CLAIM`, default `sub`; common override `email`) becomes `Identity.ID` and the
  configured scope claim (`HYPERCACHE_OIDC_SCOPE_CLAIM`, default `scope` — standard OAuth2 space-separated
  string; arrays also supported) maps to `Identity.Scopes` (only `read`/`write`/`admin` survive; unknown OIDC
  scopes are dropped silently). Coexists with the static-bearer flow: a JWT that doesn't match any configured
  `Tokens` entry falls through `resolveBearer` → `ServerVerify`, so operators can run hybrid deployments
  (machine integrations on static bearers, humans on OIDC). Fail-fast at boot on an unreachable issuer URL or
  partial config (one of issuer/audience set without the other). New dep: `github.com/coreos/go-oidc/v3`
  (justified — JWKS rotation, key id selection, alg validation, claim validation are non-trivial; rolling our
  own is a CVE-magnet). 10 unit tests in [oidc_test.go](cmd/hypercache-server/oidc_test.go) drive an
  in-process IdP stub (signs JWTs with a hand-rolled RSA key, serves discovery + JWKS); 4 integration tests in
  [management_http_test.go](tests/management_http_test.go) verify bearer + OIDC coexistence on the management
  port.
- **`GET /cluster/events` — SSE stream of topology updates.** New Server-Sent Events endpoint on the
  management HTTP port that pushes `members` (full membership snapshot) and `heartbeat` (counters snapshot)
  frames to subscribers, replacing the monitor's 2-second poll cadence with a live stream. Connect-time frames
  carry the current snapshot so a fresh subscriber doesn't wait for the next mutation. The cache wires an
  in-process broadcaster ([`internal/eventbus`](internal/eventbus/bus.go)) that drops events for slow
  consumers (per-subscriber bounded buffer) so the SWIM heartbeat loop never backpressures on a stuck
  operator's browser. Membership state changes propagate via the new
  [`Membership.OnStateChange`](internal/cluster/membership.go) observer hook; heartbeat snapshots tick at 1 Hz
  aligned with the SWIM interval. Read-scope auth (matches existing `/cluster/*` routes); honors the
  management server's lifecycle context for graceful drain on `Stop()`.

### Changed

- **An in-memory item expires when its time to live is up, whether or not it was read** (CO-6).
  **Breaking** change of behavior. `Set` documents the expiration as a duration after the write, and the
  Redis and distributed backends have always counted it that way. The in-memory backend counted from the
  last read instead: every `Get` pushed the deadline out, so an item in steady use never expired and one
  value could be served for as long as it kept being asked for. The time to live now counts from the write
  on every backend ([`Item.ExpiredAt`](pkg/cache/v2/item.go), new `Item.WrittenAt`). A read still updates
  `LastAccess` and `AccessCount`; neither decides when the item expires. An application that relied on
  reads keeping an item alive has to write the item again to extend its life.
   - A cache that is given its first capacity while it already holds keys hands them to the eviction
     algorithm in the order they were written, not in the order they were last read: the algorithms see
     writes only.
   - A read costs what it did: the check the in-memory store makes on every hit is kept small enough to be
     inlined (99 ns before and after for a hit).
- **`lfu` ages, `cawolfu` remembers, and `eviction.ARC` follows the paper** (EV-11 to EV-13). **Breaking**
  changes of behavior:
   - **`lfu` is LFU with dynamic aging.** It counted writes and never forgot: an item written often and then
     no more stayed until every other item had been written as often. Now an item ranks by the age at its
     last write plus its count, which stops at 255, and every eviction raises the age to the rank of the item
     that left, so newer items overtake an old one. On a trace whose popular keys change, the hit ratio of a
     write-through cache goes from 15.7% to 57.6%. Every operation is still O(1); a write costs 5% to 10%
     more than before. `lfu` is the algorithm of `NewConfig`, so a cache built from it ages its counts now.
   - **`cawolfu` no longer evicts in the order of `lru`.** It is `lfu` with a memory of write frequency that
     outlives eviction: every write is counted in a count-min sketch with four-bit counters, halved
     periodically, and an item that is added starts with the count the sketch has for its key, 1 to 15. The
     algorithms see writes only, and a cache that is filled on a miss writes each key once per stay: exact
     counts are then all 1, and `lru`, `lfu` and `clock` evict in arrival order. That a popular key returns
     soon after each eviction is what such a workload does tell, and what the sketch records: 59.0% hit
     ratio on the cache-aside Zipf trace against 53.7% for arrival order. The sketch takes 16 to 32 bytes per
     item of the capacity, allocated as the cache fills. A write to a cached key costs about 6 ns more than
     with `lfu`, the write of a new key with its eviction 20 to 33 ns more.
   - **`eviction.ARC` is the paper's ARC.** The previous type could hold more keys than its capacity (a new
     key that found T1 and B1 full dropped a ghost and evicted nothing) and kept ghosts beyond the paper's
     bound.
   - **`eviction.LFUAlgorithm`, `eviction.CAWOLFU` and `eviction.ARC` run the code the cache runs.** Their
     constructors and methods are unchanged, and `Get` still counts as a use. The exported helper types
     `eviction.Node`, `eviction.FrequencyHeap`, `eviction.CAWOLFUNode` and `eviction.CAWOLFULinkedList`,
     internals of the implementations that were replaced, are gone. `LFUAlgorithm` no longer allocates for a
     new key and is a third faster up to 65,536 keys; `CAWOLFU`, which was a bare linked list, takes about
     twice as long per operation. The three types keep their values in a map of their own, next to the map
     of the policy that orders the keys. Where neither fits the processor's cache that shows: at a million
     keys, adding a key and evicting one takes `LFUAlgorithm` a quarter to a half longer than before (+26%,
     +45% and +54% in three runs, from about 600 ns; a profile puts 38% of the time in each map). A cache is
     not affected, its tracker holds keys only.
   - `eviction.Tracker.Resize` now also tells `arc` and `cawolfu` each shard's share of the new capacity. A
     tracker that is told no capacity leaves `arc` next to no ghosts and `cawolfu` no sketch, which makes it
     rank keys as `lfu` does.
- **The rebalancer acts on what changed in the ring, and a joining node is no longer sent what it pulls.**
  ([`pkg/backend/dist_rebalance.go`](pkg/backend/dist_rebalance.go),
  [`internal/cluster/ring_changes.go`](internal/cluster/ring_changes.go)) A pass used to walk every key a node
  holds each time the ring was rebuilt, look each one up, and compare its owners with a record kept per key.
  A node now compares the ring it last settled on with the current one, which yields the stretches of the hash
  space whose owners changed, and looks only at the keys in those.
   - A rebuild that changes no owner, which is what a member going suspect and alive again causes, walks no
     keys: 8.1 ms before, 22 µs now, for a node holding 60,000 keys. A walk that does have stretches to check
     costs 0.7 ms for those keys.
   - The two records kept per key are gone. A write no longer updates them: a quorum write is about 6% faster
     in process, a write followed by a delete 20% faster with 11 allocations instead of 14.
   - Members that became owners of a stretch are sent its keys by one node, the first of the old owners that
     is still on the ring, in batches. Before, the primary sent them key by key, and a node that used to be
     primary handed the key to the new primary, which sent it to every replica again.
   - A node that joins pulls its share itself while it starts. Its peers used to send it the same keys at the
     same time: in a test of three nodes and 300 keys the joiner received 300 items it had already pulled.
     They now send nothing, and the node that would have sent compares notes with the joiner in one
     anti-entropy round once it reports ready. A joiner that was told not to pull gets its keys in that round.
   - If the node that is to send fails first, the other old owners check the new owner themselves: as soon as
     that node is off the ring, or after 240 ticks for each place they stand behind it.
   - `WithDistReplicaDiffMaxPerTick` now limits the keys sent per tick to members that gained them after a
     node left or died. It no longer applies to a join, where nothing is sent. `RebalanceScans` counts walks
     over the keys, not passes, and `RebalanceLastNanos` is the duration of the last pass.
   - Handing over the keys a node no longer owns, the removal grace and decommissioning work as before.
- **Go client: three changes a caller may notice.** Retries are on by default: a call no endpoint serves
  takes 75 to 150 ms longer to fail and reaches every endpoint three times, and an application with a retry
  loop of its own multiplies the two unless it passes `client.WithRetry(0, 0)`. A batch command can return
  results together with an error (`ErrPartialBatch`): code that drops the error of `BatchGet` reads a key the
  cache was not heard on as a miss, so check `Err`. A batch answer that does not hold one result for every
  item sent is an error instead of a shorter slice.
- **The key listing pages by key, and a page costs each node one page.**
  ([`pkg/backend/dist_keys.go`](pkg/backend/dist_keys.go)) `GET /v1/cache/keys` used to ask every node for
  every matching key on every request, merge them all and cut the page out by position: on three nodes
  holding 100,000 keys, 13.5 ms and 32 MB per page in process, and every key over the wire. Each node now
  returns only its own page after the cursor, found in one scan with a bounded heap, and the pages are
  merged: 7.5 ms and 21 KB for the same page. New `DistMemory.ListKeysAfter` and
  `HyperCache.ClusterKeysPage`; `ListKeys` reads pages. **Breaking:**
   - `next_cursor` is opaque and stands for the last key of the page, so a key deleted between two requests
     no longer makes the next page skip one. A numeric cursor built by the client is refused with 400.
   - `total_matched` counts every matching key in the cluster instead of stopping at `max`; `max` is accepted
     and ignored, and `truncated` is gone from the response. An empty page is `[]`, not `null`.
   - `DistTransport.ListKeys` takes a cursor and a limit and returns a `KeyPage`. Nodes list through the new
     peer route `GET /internal/keys/after`; a node of an earlier version does not serve it and is reported in
     `partial_nodes`.
- **`Clear` on the distributed backend empties the cluster, and what it cleared stays cleared.**
  ([`pkg/backend/dist_clear.go`](pkg/backend/dist_clear.go)) It used to drop the copies of the node it was
  called on; the other owners kept theirs and anti-entropy brought everything back, so the call, and the
  management port's `POST /clear`, changed nothing that lasted. A clear is now recorded as a version: every
  write and delete up to that mark is gone on every node that knows it, a node that adopts the mark drops
  what it holds up to it and refuses anything older from then on, and two nodes that reconcile exchange
  their marks first. A node that could not be reached therefore cannot hand the data back, and drops its own
  copies at its next reconciliation. Writes made after the clear are kept. **Breaking:** code that called
  `Clear` on one node to empty that node alone now empties the cluster; a draining node, and one below its
  minimum cluster size, refuse the call. A node of an earlier version ignores a clear.
- **A write that misses its consistency level is answered 503 `QUORUM_FAILED`, not 500 `INTERNAL`.**
  ([`cmd/hypercache-server/main.go`](cmd/hypercache-server/main.go)) The node that answers is working; the
  cluster is short of reachable owners for the key. An alert on `INTERNAL` no longer fires for it, and a
  caller can tell it from a defect. Batch items carry the same code. The Go client reports it as the new
  `client.ErrQuorumFailed`, asks the other endpoints and keeps the endpoint in rotation. The write itself is
  unchanged: it stays on the owners that took it and is hinted to the rest. **Breaking** for callers that
  matched status 500 or `client.ErrInternal` for this case.
- **The Redis and Redis Cluster backends store one Redis string per item and nothing else.**
  ([`pkg/backend/redis_common.go`](pkg/backend/redis_common.go)) An item is the key `<namespace>:<key>` holding
  a compact binary record, with the item's expiration as the key's own TTL. There is no index of keys any
  more: Redis expires and evicts keys by itself and an index beside them could not follow, and on a cluster
  an item and a shared index live in different hash slots. `Set`, `Get` and `Remove` are one command and one
  round trip (`Set` was 5 commands, a `Get` hit 2 round trips). **Breaking:**
   - Data written by earlier versions is neither read nor deleted; remove the old hashes and the index set by
     hand.
   - `Clear` deletes the cache's own keys (it sent `FLUSHDB`). `Count` counts them by scanning (it sent
     `DBSIZE`): its cost now grows with the keys in the database, as `List` and `Clear` do.
   - `[]byte` comes back as `[]byte` (it came back as a base64 string) and integers as their own type (they
     came back as `float64`). Other values go through the serializer, which now receives the value, not the
     whole item.
   - TTLs are milliseconds, rounded up (they were whole seconds); writing an item without a TTL clears the
     TTL of the item it replaces.
   - `List` is sorted by key and fails on a record it cannot decode instead of skipping it. Redis 6.0 or
     later is required. `WithKeysSetName` / `WithClusterKeysSetName` are deprecated and name the namespace.
- **The default Redis serializer is JSON.** The default named a msgpack serializer that had been disabled, so
  a Redis backend built with default options failed every `Set`. `"msgpack"` is no longer a registered name.
- **Go client ([`pkg/client`](pkg/client)): failover with a memory, and stricter answers.**
   - An endpoint that failed is left alone for 500 ms, doubling to 30 s, and is then tried by one caller;
     before, every call paid for every dead endpoint again. A call ends with its context's error when the
     context ends.
   - Its own HTTP transport keeps up to 256 idle connections per node (it shared `http.DefaultTransport` and
     its two): 12,800 reads from 144 goroutines opened 168 connections instead of about 3,000.
   - The topology refresh uses `GET /v1/cluster/topology`, asks up to three endpoints and keeps the widest
     answer; the seeds stay as the last resort of every view.
   - **Breaking:** `BatchPutResult.Err` / `BatchDeleteResult.Err` are `error`; commands after `Close` return
     `ErrClosed`; `New` rejects seeds without an `http(s)` scheme and host; redirects are never followed;
     `ErrNotFound` matches only the server's `NOT_FOUND`, so a 404 from a wrong address is no longer a miss;
     the keys `""`, `"."`, `".."` and `"keys"` are refused locally on single-key commands (use the batch
     commands for the last three).
- **The cache enforces its capacity, and evicts what its algorithm ranks lowest.**
  ([`hypercache_io.go`](hypercache_io.go), [`hypercache_eviction.go`](hypercache_eviction.go)) The cache
  tracks keys only and decides itself when to evict; the store, the tracker and the byte count change under
  one lock per key. **Breaking** changes of behavior:
   - A capacity of 0 means unlimited (it evicted everything). `WithMaxEvictionCount(0)` means no cap per
     pass. `SetCapacity` is synchronous and evicts before it returns.
   - With the sharded algorithms the victim is the lowest-ranked key of the whole cache; it was the next
     shard's turn, whatever that shard held. "lru" ranks by write and "lfu" counts writes; reads do not move
     a key, as before.
   - `GetOrSet` is one step on the in-memory backend and replaces an expired item instead of returning
     `ErrKeyExpired`. `Remove` and `Clear` with a context that is done remove nothing.
   - `Allocation()` and `Item.Size` are computed only while `WithMaxCacheSize` is set, and `Allocation()` is
     then exactly the sum of the sizes stored.
   - `New` returns no cache on an error, and rejects an unknown algorithm or a shard count that is not a
     power of two. `Stop` is idempotent. `WithExpirationTriggerBuffer` no longer does anything: one pending
     request is all there is.
   - Capacity, the byte limit and eviction do not apply to Redis, Redis Cluster or the distributed backend,
     which enforce their own; no expiration pass runs for the Redis backends, which expire keys themselves.
  Measured on an Apple M5 Pro, old and new binaries run alternately: `Set` into a full cache 936 ns and 5
  allocations to 232 ns and none; `Get` hit 132 ns to 66 ns; `Set` then `Remove` 574 ns to 111 ns; an idle
  expiration pass over a million items 61 ms and 136 MB to 23 ms and 104 bytes. Two parallel write
  benchmarks read slower: many goroutines writing into a full cache (196 ns to 220 ns) and
  `HyperCache_SetParallel` (162 ns to 184 ns). In both, the old code did less than it owed: it did not bring
  the cache back within its capacity.
- **Statistics mean what their names say** ([`pkg/stats`](pkg/stats)). **Breaking** for readers of `GetStats`
  and of the management `/stats` JSON:
   - A counter (`Incr`/`Decr`) reports its running total in `Value`, a gauge the value last set; neither
     keeps samples (`Values` is `null`). Every kind used to append to one shared ring of samples.
   - Timings and histograms keep the most recent 4096 samples, and none is dropped: under contention the
     collector skipped recordings (1870 of 4096 samples survived a concurrent run).
   - Percentiles are nearest-rank (P50 of 1..100 is 50; it was 51), variance is about the window's own mean,
     the median of large values no longer overflows and `Sum` clamps instead of wrapping.
   - One name recorded through several kinds is one statistic per kind.
   - Recording a counter from 18 goroutines went from 52 ns to 2 ns; `GetStats` of 3 statistics from 27.5 µs
     and 98.8 KB to 10.5 µs and 33.4 KB. `Mean` of a timing now takes the snapshot locks: 8 ns to 96 ns.
- **OpenTelemetry metrics follow one contract** ([`pkg/middleware/otel_metrics.go`](pkg/middleware/otel_metrics.go)).
  **Breaking:** `hypercache.calls` and `hypercache.duration.ms` are replaced by
  `hypercache.operation.duration` (seconds, float: a call under a millisecond was recorded as zero), with the
  attributes `cache.operation` and `cache.outcome`. Key lengths and item counts are histograms of their own
  and no longer attributes, which made 1050 series per instrument in a test bounded at 64. A call allocates
  nothing (`Get`: 656 ns and 9 allocations to 132 ns and none).
- **The logging middleware writes one line per call and never a value.** **Breaking** for anything that
  parses its output: it wrote two lines per call, the first with the key and the value. Keys are logged only
  with `WithKeyLogging()`; an error is logged as its message, not with the metadata an error type may carry.
- **Tracing: failed calls end their span with status Error**, and `TriggerEviction` and `Stop` run inside
  their span. Per-call attributes are set when the call returns.
- **Client API errors always carry the envelope.** A request the auth layer turns away is answered with the
  JSON `{error, code}` body and the code `UNAUTHORIZED` or `FORBIDDEN`, as the OpenAPI document said; it was
  plain text.
- **Batch requests are bounded and work on several items at once.** A batch holds at most 10,000 items (it
  was bounded only by the 4 MiB body, room for over a hundred thousand), has 30 seconds, and the node works on
  up to 16 of its items side by side instead of one after another; a batch that writes one key more than once
  is still applied in order. 200 replicated writes in one batch against three nodes on loopback: 19.0 ms to
  10.5 ms. Results keep the order of the request.
- **`make bench` runs every benchmark in the module** (it ran 9 of 44). `BENCH` and `BENCHTIME` narrow it.
  The distributed benchmarks under `tests/benchmarkdist` now measure a cluster: the three nodes they started
  never met, so the figures described a local map.
- **`QUORUM` and `ALL` reads ask the local replica first.** ([`pkg/backend/dist_read.go`](pkg/backend/dist_read.go))
  When the node serving a read owns the key, its own answer is counted before any peer is asked; the other
  owners follow in ring order. Reads used to follow ring order alone, so a node last in that order fetched
  from two peers a read it could settle with one. With three nodes and three replicas that is one peer read
  per quorum read instead of 1.33 on average: 113 to 86 allocations and 10.2 KB to 7.8 KB per read over HTTP.
  A consequence: which replicas a read compares, and therefore repairs, depends on the node serving it.
- **Cluster membership follows one set of rules on every node, and nodes that lose each other meet again.**
  ([`internal/cluster/membership.go`](internal/cluster/membership.go),
  [`pkg/backend/dist_membership.go`](pkg/backend/dist_membership.go),
  [`pkg/backend/dist_liveness.go`](pkg/backend/dist_liveness.go))
   - Claims about a member are ordered by incarnation, then state (`alive` < `suspect` < `dead`). Only the
     member itself raises its incarnation, to contradict a suspicion or a death notice about itself.
   - A dead member is taken off the ring and stays listed as `dead` for a retention period (ten times the
     dead timeout, at least a minute) instead of being erased. `/cluster/members` and `MembersDead` show it.
   - A member's state changes only on evidence from a probe just sent. Probes run concurrently; every suspect
     is probed every tick; a peer's report that a member is dead is checked before it is believed.
   - Seeds are contacted at startup and again whenever the node is not in touch with them. A bare `host:port`
     seed is asked who it is rather than entered as a member under an ID made up from the address.
     `AddPeer` does the same.
   - Gossip is an exchange: one call sends a node's view and returns the peer's.
   - Peers probe `GET /internal/ping`, which names the node that answered and keeps answering while the node
     drains. `/health` on the peer port still reports a drain; load balancers in front of the client API use
     its `/readyz`.
   - **Breaking:** `DistTransport.Gossip` returns the peer's members; `DistTransport.Join(ctx, address,
     members)` is new; `Membership.Refute` takes the claimed incarnation; `Membership.Mark` no longer raises
     the incarnation. Custom transports must be updated.
- **Anti-entropy reconciles the keys two nodes share, in both directions, at a cost that follows what
  differs.** ([`pkg/backend/dist_antientropy.go`](pkg/backend/dist_antientropy.go)) The tree is cut into a
  fixed number of slices of the key hash space (`WithDistMerkleLeaves`, default 4096) over the keys both nodes
  own, so one changed key changes one leaf, and two nodes in sync exchange one tree and stop. It used to be
  cut every N keys in sorted order over everything a node held: one extra key changed every chunk, and with
  more nodes than replicas no two nodes ever compared equal. `SyncWith` now leaves both sides with the newer
  copy of every shared key; items move in batches bounded in count and bytes. Auto-sync rotates through
  peers when limited per tick.
   - **Breaking:** `DistTransport.FetchMerkle` is replaced by `Sync(ctx, nodeID, *SyncRequest)`;
     `MerkleTree` has fields `Leaves`, `Root` and `Entries`; the peer route `/internal/merkle` is replaced by
     `POST /internal/sync`. `WithDistMerkleChunkSize` is deprecated and has no effect.
- **Rebalancing works when the ring changes instead of scanning every key on every tick.**
  ([`pkg/backend/dist_rebalance.go`](pkg/backend/dist_rebalance.go)) A pass runs when the ring was rebuilt,
  when the previous pass left work undone, and occasionally as a safety net. An idle tick on a node with 60k
  keys went from 35 ms and 16 MB to about 27 µs amortized with no allocation.
- **A read at consistency ONE is answered by one owner.** When the node serving the read owns the key and
  has caught up with its peers, it answers itself, hit or miss. A miss used to be followed by a read on every
  other owner, which made the commonest read of a cache the most expensive: over HTTP, two extra round trips
  per miss on a three-replica key. A node that does not own the key, or is still pulling its data after a
  start, asks the owners in turn as before. Use QUORUM for reads that must see every acknowledged write; the
  server now takes `HYPERCACHE_READ_CONSISTENCY` and `HYPERCACHE_WRITE_CONSISTENCY`.
- **The distributed data path does no tracing work unless a tracer provider is configured.** With the
  default no-op tracer every operation still built its span options and attributes. Without them a quorum
  write on three in-process nodes went from 1,084 ns and 22 allocations to 777 ns and 8, a read at ONE from
  196 ns and 6 allocations to 102 ns and 1, and a miss at ONE to 108 ns with no allocation. Spans are
  unchanged when `WithDistTracerProvider` is set.
- **A node that cannot bind its peer address fails construction** (`NewDistMemory` returns the error) instead
  of running without a listener. An address that is not `host:port` still labels a node without opening one.
  The server binds its client API before reporting success and rejects listen addresses that are not
  `host:port`.
- **`Stop` waits for the distributed backend's background work**, which all ends with the lifecycle context;
  the per-loop stop channels are gone.
- **Server.** Batch writes to a draining node fail as a whole with HTTP 503 and code `DRAINING`, like single
  writes, instead of 200 around per-item failures. `ttl_ms`, `expires_at` and the `X-Cache-TTL-Ms` header
  count from the write, so they shrink as the item ages. A node with client auth configured refuses to start
  with an unauthenticated peer port (see Security). Routes are registered from one table that the OpenAPI and
  auth-coverage tests read, so a route cannot be added without being documented and checked.
- **Server startup is strict about its settings.** A number or duration that does not parse, a negative
  value, or a consistency level that is not `one`, `quorum` or `all` stops the node with an error naming
  every offending variable. These used to be replaced by the default without a word.
- **Errors the client API raises itself use the API's JSON error shape:** an unknown path or method answers
  with code `NO_ROUTE` (so it cannot be mistaken for `NOT_FOUND`, a key that is not in the cache), an
  oversized body with `BAD_REQUEST`, a failure inside a handler with `INTERNAL` and no internal detail.
- **Build and CI.** `make ci` fails when `pre-commit` is not installed instead of skipping the hooks;
  `make vet` vets packages instead of single files; the tool install path in `prepare-base-tools` is no
  longer empty; formatting, vet and staticcheck include files behind the `test` build tag; the lint workflow
  pins golangci-lint to the project's version and fails when gci or gofumpt had something to rewrite.
- **Helm chart.** Readiness probes the public `/readyz` on the API port. The image tag default drops the `v`
  of the app version to match the published tags. `clusterDomain` is a value. The disruption budget defaults
  to `maxUnavailable: 1`, which is right for any cluster size, instead of `minAvailable: 4`.
- **Ring placement for more than 256 virtual nodes per node changes** (see Fixed). Placement for 256 or fewer
  is unchanged.
- `NewDistMemoryWithConfig` is deprecated and now equals `NewDistMemory`; the unused `internal/dist` and
  `internal/transport` packages are removed.

- **Replication is last-write-wins on a hybrid-clock version — for writes and deletes, through any node.**
  Versions used to come from a per-node counter that restarted at zero, was never merged with versions seen
  from peers, and was only assigned when a write entered through the key's primary; replicas stored whatever
  arrived last. Now every write and delete is stamped by the node that coordinates it with a version from
  [`versionClock`](pkg/backend/dist_clock.go) (`max(previous+1, wall-clock microseconds)`, advanced past every
  version observed from peers), and every replica applies it through one compare-and-store
  ([`pkg/backend/dist_store.go`](pkg/backend/dist_store.go)): the higher `(version, origin)` stamp wins, against
  the stored item and against a tombstone. Applying the same write twice, or two writes in either order,
  leaves a replica in the same state. Consequences worth knowing:
   - Any node coordinates ([`pkg/backend/dist_write.go`](pkg/backend/dist_write.go)): it applies locally when
     it owns the key and sends to the other owners in parallel. The write-consistency level, ack counting and
     hinted handoff apply identically whichever node a client reaches; a write no longer hops through the
     primary first, and a coordinator that owns nothing can still write when the primary is down.
   - Deletes are versioned writes: they carry their stamp on the wire, honor the write-consistency level
     (`Remove` can now return `ErrQuorumFailed`), and are hinted to owners that were unreachable.
   - A node refuses a write or delete for a key it does not own with `ErrNotOwner` (HTTP 409 between nodes)
     instead of acknowledging and discarding it.
   - `Item.Version` values are microsecond-scale numbers, not small counters. They stay below 2^53.
   - **Breaking:** `DistTransport.ForwardRemove` takes the delete's `version` and `origin`; `ForwardGet`
     returns a non-nil item with `found == false` to report a tombstone. Custom transports must be updated.
- **Quorum reads count the owners that answered and repair only the ones they saw behind.** A QUORUM/ALL read
  used to count owners that *held* the key, so a key missing on one reachable replica could not be read with
  another replica down; and it rewrote every owner on every read, whether or not it had looked at them. Reads
  now take the newest state among the answers — item or tombstone — and repair exactly the owners that
  answered with something older ([`pkg/backend/dist_read.go`](pkg/backend/dist_read.go)).
- **TTL on the distributed backend is an absolute deadline, enforced locally.** The deadline is fixed when the
  coordinator accepts the write and travels with the item, so every replica drops it at the same instant;
  reads do not extend it. Expired items are never served, including to peers. Expiry is a local removal with
  no tombstone ([`DistMemory.RemoveExpired`](pkg/backend/dist_store.go)); the cache's expiration pass uses it
  instead of issuing replicated deletes. The in-memory backend keeps its existing sliding behavior.
- **Inter-node wire format.** Items travel as an explicit DTO ([`pkg/backend/dist_http_types.go`](pkg/backend/dist_http_types.go))
  carrying the value's type for `[]byte` and `string` (`value_type`), the absolute expiry (`expires_at_ms`) and
  the write stamp; internal reads report tombstones. New nodes read the previous shapes; during a rolling
  upgrade old nodes keep their old limitations for the items they handle.
- **Hinted handoff keeps one hint per key and replays without holding the queue lock.** The queue holds the
  newest write per (node, key), so it is bounded by distinct keys instead of by writes; a pass stops retrying
  a node after its first failure. When the per-node cap is reached the incoming hint is dropped (counted as
  `dist.hinted.dropped`) rather than the oldest one.
- **Tombstones are collected by default** (10 minute retention, swept every minute, never shorter than twice
  the hint TTL). They used to be kept for the life of the process unless both options were set.
- **`HyperCache.Stop` stops a backend that owns resources.** The distributed backend's listener and background
  loops used to keep running after `Stop` returned.
- **Client API keys in the URL path are percent-decoded**, so a key names the same entry on the single-key
  routes and in batch request bodies. Entries written earlier under their encoded spelling are no longer
  reachable through the single-key routes and age out.
- **Tests and helpers behind the `test` build tag run in every gate** (`make test`, `make test-race`, the test
  workflow, the unit-test hook, golangci-lint). Six tests, including the only one covering the indirect-probe
  relay, were compiled by nothing.
- **Management server `defaultWriteTimeout` 5 s → 0 (no cap).** fasthttp resets WriteTimeout per response; the
  5 s default force-closed the new SSE stream at exactly that mark, the consumer saw "other side closed", and
  the monitor fell back to polling. Lifting the cap is safe for the mgmt port because it's internal-only and
  JSON handlers complete in milliseconds; idle keep-alive connections are still bounded by the 60 s
  IdleTimeout. Operators who need a write cap can opt in via [`WithMgmtWriteTimeout`](management_http.go).
  Regression-pinned by `TestManagementHTTP_ClusterEvents`, which reads frames for 6 s past the historic
  deadline.
- **Per-route scope enforcement on the management HTTP port.** `WithMgmtControlAuth` is a new option that
  wraps the cluster- mutating control endpoints (`POST /evict`, `POST /clear`, `POST /trigger-expiration`) in
  a stricter auth gate than the observability surface. The hypercache-server binary now wires read-or-better
  on `/stats`/`/config`/`/cluster/*`/`/dist/*` and admin-only on the control routes (see
  `cmd/hypercache-server/ main.go`). `/health` is intentionally NOT auth-wrapped — k8s liveness probes don't
  carry credentials, and a probe failure cascades into a pod-restart loop. Also new: `httpauth.Policy.Verify`,
  the "block-with-error" sibling of `Middleware()` that adapters (like `WithMgmtAuth`/`WithMgmtControlAuth`)
  use when they own their own next-handler dispatch. Existing `Middleware()` is now thin sugar over
  `Verify() + c.Next()` so the auth logic lives in exactly one place.
- **`GET /v1/me` — resolved caller identity.** New scope-protected (`read`) route that reads the resolved
  `httpauth.Identity` from `c.Locals(httpauth.IdentityKey)` and returns `{ id, scopes }` JSON. Mirrors the new
  schema documented at [`/v1/me`](cmd/hypercache-server/openapi.yaml). Unblocks the HyperCache Monitor's Phase
  C2 swap from the legacy `/v1/owners/__probe__` probe to a real introspection of the bound bearer token's
  grants. Anonymous mode (`AllowAnonymous: true`) returns `id: "anonymous"` with all three scopes — same
  identity the policy emits internally. Drift test
  ([`openapi_test.go`](cmd/hypercache-server/openapi_test.go)) and auth-coverage table
  ([`auth_test.go`](cmd/hypercache-server/auth_test.go)) updated in lockstep.
- **Client API auth v2: multi-token, scoped, mTLS-capable.** New [`pkg/httpauth/`](pkg/httpauth/) package with
  `Policy`, `TokenIdentity`, `CertIdentity`, `Scope` types and a scope-enforcing fiber middleware. Replaces
  the single-token bearerAuth helper in `cmd/hypercache-server/main.go`. Three credential classes resolved in
  priority order (bearer → mTLS cert → ServerVerify hook), with constant-time multi-token compare that visits
  every configured token even on early match to prevent token-cardinality timing leaks. Per-route scope
  enforcement: `GET`/`HEAD`/owners-lookup/`batch-get` require `ScopeRead`;
  `PUT`/`DELETE`/`batch-put`/`batch-delete` require `ScopeWrite`. Anonymous identity (with
  `AllowAnonymous: true`) receives all scopes — used by the binary to preserve the zero-config dev posture.
- **YAML auth config + legacy env-var coexistence.** `HYPERCACHE_AUTH_CONFIG=/etc/hypercache/auth.yaml` (new)
  loads a multi-token policy with per-identity scopes:

  ```yaml
  tokens:
    - id: app-prod
      token: "<secret>"
      scopes: [read, write]
    - id: ops
      token: "<secret>"
      scopes: [admin]
  cert_identities:
    - subject_cn: app.internal
      scopes: [read]
  allow_anonymous: false
  ```

  The legacy `HYPERCACHE_AUTH_TOKEN` keeps working byte-identical: one synthesized identity with all three
  scopes. The two env vars are NOT mutually exclusive — `HYPERCACHE_AUTH_CONFIG` governs the client API,
  `HYPERCACHE_AUTH_TOKEN` continues to drive the dist transport's symmetric peer auth (single trust domain).
  Both can be set in the same deployment without conflict. Missing or malformed config files exit the binary
  non-zero rather than fall through to permissive open mode — fail-closed by design.

- **mTLS on the client API.** New env vars `HYPERCACHE_API_TLS_CERT`, `HYPERCACHE_API_TLS_KEY`, and
  `HYPERCACHE_API_TLS_CLIENT_CA` wrap the listener with `tls.NewListener`. With CA set,
  `RequireAndVerifyClientCert` is enabled and the verified peer cert's Subject CN is matched against the
  policy's `CertIdentities` to resolve the calling identity. Plaintext, standard-TLS, and mTLS shapes all
  share one listener path. End-to-end coverage at
  [cmd/hypercache-server/mtls_e2e_test.go](cmd/hypercache-server/mtls_e2e_test.go) drives a real handshake
  against an in-process CA / server-cert / client-cert chain and asserts CN-to-identity resolution works in
  both directions (matching CN → 200, non-matching CN → 401).

### Fixed

- **`Clear` takes what a node with a faster clock wrote.**
  ([`pkg/backend/dist_clear.go`](pkg/backend/dist_clear.go)) A clear is a version, taken from the clock of
  the node that clears, and everything written up to it is gone. A write gets its version from the clock of
  the node that coordinated it, and that clock can be ahead: two machines disagree about the time, or a node
  issues versions faster than one a microsecond. Such a write, though finished before `Clear` was called,
  carried a version above the clear's and survived on every node that held it, unless the clearing node
  held a copy too. A member that is told of a clear now answers with how far its own clock has run, and
  `Clear` raises its mark to the clock furthest ahead and tells the members again: one call to each member
  when the clocks agree, two when they do not. A member that could not be reached is not asked, and what it
  wrote ahead of the mark stays; so does what a node of an earlier version wrote, which does not report its
  clock. Found through `make test`: `TestDistClear_EmptiesEveryNodeForGood` writes 200 keys in less than
  200 µs and failed about one time in ten, with the last key left on two nodes.
- **Three tests no longer count what the tests beside them allocate.**
  `TestAlgorithms_BuildWithoutReservingMemory`, `TestTracker_BuildsWithoutReservingMemory` and
  `TestEviction_BuildingACacheReservesNoMemory` read the process's allocation counter once before and once
  after a constructor, while the other tests of the package ran, and failed when one of those built
  something large in between: once in eleven runs of `make test-race`. They take the lowest of five
  readings, which another test cannot raise.
- **Numbers keep their Go type and their value between nodes.**
  ([`pkg/backend/dist_http_types.go`](pkg/backend/dist_http_types.go)) Only `[]byte` and `string` were tagged
  on the wire. Every number arrived on a replica as a `float64`, which fails the type assertion of the code
  that stored an `int`, and an integer past 2^53 arrived as a different number (`9007199254740993` became
  `9007199254740992`). A forwarded read returned raw JSON instead. `NaN` and the infinities could not be
  replicated at all. `bool`, every integer type and both float types now carry their type and arrive exact.
  Structs, maps and slices still travel as JSON. A node of an earlier version reads the new tags as it read
  untagged numbers before.
- **Stopping a node no longer waits five seconds for connections that never sent anything.**
  ([`internal/freshconn`](internal/freshconn/freshconn.go)) The HTTP server library keeps such a connection
  for five seconds from the moment it was accepted before it will close it at shutdown, and HTTP clients
  leave them behind routinely: a connection dialed for a request that another connection served first.
  `DistMemory.Stop` waited for its peers' unused connections, the client API for its clients', and
  `HyperCache.Stop` with a management port returned `context deadline exceeded` after two seconds. The three
  listeners now close the connections that are still silent 100 ms into a shutdown; requests in progress
  finish as before.
- **The examples are checked, and six of them needed it.** Nothing built or linted `__examples`: the `./...`
  patterns skip a directory whose name starts with an underscore. `make examples`, part of `make ci` and of
  the lint workflow, now builds, vets and lints them. Six imported `internal/constants`, which code outside
  the module cannot do; they use the names the root package exports. The stats example waited ten seconds
  for an eviction cycle that runs every ten minutes and printed "should be 100 items" over 300; the service
  example deferred `Stop` on a cache that could be nil; the observability example ignored the error of the
  metrics middleware and used a deprecated provider; the README linked two files that do not exist.
- **`List` applies its filters in the same order on every backend.** The distributed and the Redis backends
  ran them in the order given, so a sort direction named before the sort field was lost and a selection
  given last sorted items it was about to drop. They now do what the in-memory backend does: select, sort,
  then apply the direction.
- **The in-memory cache did not hold its capacity and lost track of what it stored.** Eviction algorithms
  dropped keys the cache still held and kept keys it had removed; the interval mode stayed over capacity and
  evicted the newest keys; `SetCapacity` never resized; the clock algorithm evicted nothing while keys were
  fresh and took time in proportion to the capacity (3.98 ms per insert at a million keys, now 399 ns).
- **The byte count only grew.** A rejected `Set` and every overwrite added to `Allocation()` without ever
  giving anything back, so a cache with `WithMaxCacheSize` eventually refused every write.
- **The expiration pass copied every item and could delete one that had just been rewritten.** It scans in
  place and removes an item only if it is still expired when the removal happens. Requests for a pass are
  folded together: one running and one waiting, however many readers hit expired items.
- **A cache on Redis scanned the whole database on every write** when it evicted on the write path, and on
  every expiration tick: the wrapper asked the backend for its count, which for Redis is a scan. A cache on
  Redis now sends one `SET` per write, one `GET` per read and nothing else.
- **`Item.SetSize` crashed the process on a value that refers to itself;** it returns `ErrInvalidSize`.
- **Data races in `Stop`, `SetCapacity` and options applied to a running cache; a failed `New` left
  goroutines behind; the context given to `New` ended the cache when it ended.**
- **Redis Cluster: every write failed.** A write was a transaction over the item and a shared index, two keys
  in different hash slots, which a cluster refuses (`CROSSSLOT`): 50 of 50 writes failed. No command of the
  backend spans slots now, which a test checks for every operation against three masters.
- **Redis: an overwritten item kept the old TTL, and expired items stayed in the index** as ghost members
  that `List` and `Count` reported.
- **A long key could be written and then neither read through another node nor deleted on its replicas.**
  Nodes send each other the key of a read or a delete in the request line, and a write in the body: over
  HTTP a key of about 2.7 KB of non-ASCII bytes (9 KB of ASCII) was stored by every owner and then failed
  every peer read and peer delete. Keys are now at most 1024 bytes
  ([`backend.MaxDistKeyBytes`](pkg/backend/dist_key_limit.go)), the size the client API has always
  documented: `Set` returns `sentinel.ErrKeyTooLong`, the client API answers 400, and the peer listener's
  read buffer is sized for the longest key at its worst-case encoding. **Breaking** for keys over 1024 bytes.
- **Cache keys appeared in the errors of failed peer calls,** and from there in logs and traces: `net/http`
  reports a failed request with its full URL, and reads and deletes carry the key in theirs. The query
  string is cut from those errors.
- **Requests the cache refuses for what they ask were answered 500.** A negative TTL, an empty value or an
  invalid key is answered 400 `BAD_REQUEST`, on the single-key routes and per item in a batch.
- **A key named `keys` could be written through the client API and never read back.** `GET /v1/cache/keys`
  is the key listing, so the value came back as a listing with status 200. The single-key routes refuse the
  name with 400 and the batch routes carry it.
- **A peer write with a TTL too large for a duration was stored without expiry** (the conversion wrapped
  negative). It is refused, like a negative one.
- **Compressing a replication body allocated about a megabyte.** The gzip writer was built per request;
  it is reused now (1.08 MB and 17 allocations per body down to 1.3 KB and 2).
- **The key listing's glob stopped at slashes.** `GET /v1/cache/keys?q=` matched with `path.Match`, whose
  `*` and `?` do not cross a `/`: `user*` did not find `user/42/profile`, and `*` alone listed only keys
  without a slash. A slash is now a character like any other; the pattern syntax is unchanged. The listing
  also reported `truncated` when it met a replica's copy of a key it already held at the cap, and skipped
  suspected members without listing them under `partial_nodes`.
- **A node could learn a dead member again just after forgetting it.** Whether a death notice was still
  worth learning was decided before the merge, outside the membership's lock; a forgetting that landed in
  between brought the member back for another moment. The rule now sits in the merge itself, a death seen by
  several nodes takes the earliest of their dates, and a death in the last tenth of its retention is not
  learned by a node that holds no record of it.
- **Four counters reported the wrong thing.** `NodesRemoved` (`dist.nodes.removed`) moved together with
  `NodesDead` when a peer was declared dead; it now counts dead peers forgotten after their retention.
  `MerkleSyncs` (`dist.merkle.syncs`) counted only rounds that found something to repair, so a healthy
  cluster looked as if it never synced; it counts every completed round. `ReplicaGetMiss`
  (`dist.replica.get.miss`) was never incremented; it counts reads that found an owner without a key another
  owner holds.
- **New files under `cmd/hypercache-server/` were ignored by git.** The ignore patterns for the two binaries
  built at the repository root also matched the source directories of the same name.
- **A restarted node could make a quorum read return a value that had been overwritten.** A node that comes
  back empty has forgotten the writes it acknowledged, yet it was counted toward `QUORUM` and `ALL` reads
  like any other owner: with a write acknowledged by two of three owners, the restart of one of them let a
  read reach its quorum on the restarted node and the owner that had missed the write. A node still catching
  up now abstains, as the node serving the read and when a peer asks it
  ([`ErrNodeCatchingUp`](internal/sentinel/sentinel.go), HTTP 503 on `/internal/get`); the read goes to the
  other owners and reports a miss when they cannot reach the level without it.
- **A node cut off for longer than the dead timeout never rejoined.** Each side erased the other and seeds
  were only read at construction, so the two halves stayed apart after the network healed. Dead members are
  now remembered and contacted, and seeds are retried: both sides find each other again, and anti-entropy
  merges what each accepted meanwhile.
- **Dead members were brought back by gossip.** Erasing a member left nothing to reject a peer still listing
  it as alive; in a 13-node cluster a killed node was still listed after 757 removals.
- **The failure detector removed healthy members.** The timeout was judged before the probe, so with
  heartbeat sampling, or a tick slowed by unreachable peers, members that were never probed timed out. One
  sampled probe per tick over eight healthy peers produced 71 suspicions and 35 removals in a few seconds.
- **A suspected node could not clear the suspicion.** The observer raised the member's incarnation when it
  suspected it, so the member's own refutation only tied with the claim. Also a data race between the
  refutation and the membership.
- **The ring and the membership could disagree for good** after concurrent changes: the ring was rebuilt
  outside the membership lock, so two changes could install their rings in the wrong order.
- **Seeds without an ID created members that did not exist.** A bare `host:port` seed was entered under an ID
  hashed from the address while the real node used its own; rings disagreed and 87 of 300 acknowledged writes
  were stored nowhere. The server's documentation showed that format.
- **A draining node flapped between suspect and alive** in every peer, because peers probed the route that
  answers 503 while draining.
- **Another process at a member's address kept the member alive.** Probes now check who answered.
- **Malformed gossip created members:** an entry with no ID, no address or an unknown state (read as alive)
  was added to the view.
- **More than 256 virtual nodes per node collapsed onto 256 ring positions** (the index was one byte).
- **Rebalancing dropped keys that were never delivered when a removal grace was configured.** The grace
  started when a node noticed it no longer owned a key, not when the new owner confirmed it: with the new
  owner unreachable, 153 of 300 keys were dropped when the grace ran out. The same early bookkeeping re-sent
  every such key on every tick until the grace expired.
- **Replicas skipped by the per-tick limit were never sent their keys**, and a key handed to its new primary
  through a hint never reached that primary's replicas.
- **A rebalance pass hung** when its batch size had not been set by the loop that normally starts it.
- **`NewDistMemoryWithConfig` lowered the write consistency to ONE** as a side effect of not recognizing its
  configuration.
- **A panic in a request handler took the node down.** The client API, the peer port and the management
  port now recover it and answer 500 for that request.
- **Helm: pods never became ready with auth enabled.** The readiness probe sent the literal text
  `$(HYPERCACHE_AUTH_TOKEN)` as its credential.

- **Concurrent deletes no longer crash the node.** The per-shard tombstone map was written without a lock by
  deletes, by anti-entropy and by the tombstone sweeper; two deletes landing in the same shard aborted the
  process with `fatal error: concurrent map writes`. Tombstones are now guarded by the shard's apply lock.
- **The expiration pass no longer empties a distributed node.** `DistMemory.List` ignored its filters, so the
  pass received every item instead of the expired ones and removed them all — as replicated deletes. `List`
  now applies filters, and the pass re-checks each item before removing it.
- **Keys borrowed from a request buffer no longer corrupt hints and tombstones.** `DistMemory.Set` and `Remove`
  take a private copy of the key. Before, a hint queued while a replica was down could be replayed under a
  key written by a later HTTP request — one key's value stored under another key.
- **Merkle anti-entropy no longer treats "the peer does not have it" as a delete.** Syncing with a peer that
  had restarted empty, or that did not own a key, removed the local copy. A delete now propagates only on the
  evidence of a tombstone, in both directions; equal roots skip the key listing.
- **The rebalancer no longer drops a key before its new owner confirmed it.** A failed or refused hand-off
  keeps the local copy and retries on the next tick; a failed push to a new replica is hinted.
- **A failing background pass no longer hangs `Stop`.** Worker-pool workers blocked on an error channel nobody
  read; the send is now non-blocking.
- **Redis `Remove` and `Clear` no longer report success as an error** (a nil `*ewrap.Error` returned as a
  non-nil `error`).
- **Loop duration statistics record a duration**, not the wall-clock time at which the pass started.
- **`PUT /v1/cache/:key` stores the bytes the client sent.** A request with a `Content-Encoding` the server
  could not decode used to store the decoder's error message as the value.
- **Inter-node HTTP client.** It has its own connection pool (128 idle connections per peer, idle timeout
  below the server's) instead of the process-wide default of two per host, and is closed on `Stop`.
- **`scripts/tests/20-test-cluster-resilience.sh` reports failures.** Its cleanup trap ended in `exit 0`.
- **applySet now clones the key string before storing it as the shard's map key.** Under HTTP traffic (Fiber +
  the v1 cache API), path parameters returned by `c.Params("key")` are backed by a pooled request buffer that
  the framework reuses for the next request. The original `applySet` stored the caller's string directly as
  the `ConcurrentMap` key; when the next request landed, the buffer's bytes mutated, and so did every map key
  (and `Item.Key` field) we'd previously stored. The immediate symptom: the same logical key drifted across
  multiple shards (`first-24` showing up in shards 2, 3, 4, and twice in shard 6), and phantom keys like
  `first-479` materialized in the iteration (a "first-4" buffer overlaid with "79" from the next URL). The
  rebalance loop, scanning `sh.items.All()`, kept re-flagging these phantoms — `RebalancedPrimary` climbed at
  ~60/s on a 5-node cluster after a single 100-key write batch, even though MembershipVersion, hint queues,
  merkle counters, and the `WriteApplyRefused` guard were all quiet. The fix is one `strings.Clone(item.Key)`
  call in [`applySet`](pkg/backend/dist_memory.go) before recording the originalPrimary and storing: the
  cloned key has its own backing array, fully detached from the caller's pooled buffer. The `Item.Key` field
  on the stored clone gets the same stable value so any downstream code observes a coherent shard entry.
  Post-fix the cluster's rebalance counters stay at exactly zero in steady state across all 5 nodes.
- **Receiver-side ownership guard breaks the divergent-ring-view rebalance loop.** After the
  `migrateIfNeeded`-side fix (one migration per stuck key, then release) shipped, operators on a 5-node
  cluster running [`scripts/tests/30-test-cluster-writes.sh`](scripts/tests/30-test-cluster-writes.sh) still
  saw `RebalancedPrimary` climb at ~60/s post-script with no membership, hint, or merkle activity. Root cause:
  when the migration target's ring view still treated the original source as a replica, the target's
  `applySet` fan-out re-planted the key on the source. The source released it (per the earlier fix), then
  received it back on the next gossip tick, then migrated again — perpetual cycle even though no state was
  actually transitioning. New [`applyForwardedSet`](pkg/backend/dist_memory.go) is the entry point used by the
  transport-receiver paths (`InProcessTransport.ForwardSet` and the HTTP `/internal/set` handler) and applies
  an ownership guard: if the receiver's ring view says it isn't an owner of the key, the write is silently
  dropped. The sender's transport call still returns nil (no behavioral break — best-effort semantics already
  governed the hot path), but the receiver's shard stays clean. Merkle anti-entropy is the convergence safety
  net for any write refused here. The guard is deliberately NOT in `applySet` itself: legitimate internal
  callers (setImpl primary path, `migrateIfNeeded` forwarder, merkle pull, read-repair) have either already
  verified ownership or explicitly want to plant regardless — moving the guard would have broken
  `TestHTTPFetchMerkle`. New `dist.write.apply_refused` counter exposes how often the guard fires (zero on
  healthy views; non-zero indicates divergence operators may want to investigate). New test
  [`TestDistRebalance_ApplyOwnershipGuardRefusesForeignWrites`](tests/hypercache_distmemory_rebalance_steady_test.go)
  drives a direct `ForwardSet` to a non-owner and asserts the shard stays clean and the refused-counter ticks
  up.
- **Rebalance counters no longer climb in a steady-state cluster.** When a key was no longer owned by the
  current node — because the ring had shifted away from it (typical after a node joins or a singleton cluster
  gains peers) — [`migrateIfNeeded`](pkg/backend/dist_memory.go) forwarded the value to the new primary but
  only scheduled the LOCAL copy for deletion when `WithDistRemovalGrace > 0`. The default removal-grace
  setting is zero, which meant the local item was never released; on every subsequent rebalance tick
  `shouldRebalance` re-flagged the same key via its `!ownsKeyInternal` branch, and `migrateIfNeeded`
  re-emitted the migration. Operators saw `RebalancedKeys` and `RebalancedPrimary` climb at the scan-tick rate
  forever — e.g. 5,326 keys / 5,102 primary migrations on a 5-node cluster with ~14 stuck keys and a 100ms
  ticker, even though no membership had actually changed. Migration now releases the local copy immediately
  when `removalGracePeriod == 0` (and continues to schedule a deferred delete via `shedRemovedKeys` when a
  grace period is configured), so each stuck key produces exactly one migration and the loop quiesces. Two new
  integration tests in
  [`tests/hypercache_distmemory_rebalance_steady_test.go`](tests/hypercache_distmemory_rebalance_steady_test.go)
  pin both contracts: `TestDistRebalance_IdleClusterIsSilent` asserts a 5-node RF=3 cluster with no
  out-of-place keys produces zero counter bumps across many ticks, and
  `TestDistRebalance_LostOwnershipDrainsOnce` plants one stuck key per node via `DebugInject` and asserts the
  counters reach exactly one bump per stuck key and never advance after that.
- **Incarnation and MembershipVersion no longer churn on every heartbeat.** SWIM-style incarnation numbers and
  the membership version vector were both inflating roughly in lock-step with elapsed-probes — a 5-node
  cluster running for a few hours showed incarnations near 2,378 per peer and a MembershipVersion past 4,800,
  even though no nodes had actually changed state. [`Membership.Mark`](internal/cluster/membership.go) was
  unconditionally incrementing incarnation, advancing the version counter, AND firing observers on every call;
  the heartbeat-success path in `evaluateLiveness` calls `Mark(peer, NodeAlive)` once per probe per peer.
  Three downstream effects: (i) operators couldn't read incarnation as a state-change signal, (ii)
  gossip-merge fanned out spurious "version went up" deltas, (iii) SSE consumers received constant no-op
  `members` events. Mark now treats same-state as a full no-op — LastSeen still refreshes (the suspect-after
  timeout machinery needs that), but incarnation, version, and observers all stay quiet. Genuine state
  transitions (Alive↔Suspect) still bump all three, so the "higher incarnation wins" gossip merge continues to
  propagate real changes. New [`Membership.Refute`](internal/cluster/membership.go) is the explicit SWIM
  self-refute primitive: it always bumps incarnation and sets state to NodeAlive, even when the local view is
  already Alive — the one path that legitimately needs to publish a higher-incarnation refutation packet
  regardless of local-view state. `refuteIfSuspected` in
  [`pkg/backend/dist_memory.go`](pkg/backend/dist_memory.go) switched from `Mark(localID, NodeAlive)` to
  `Refute(localID)` so the divergent semantic is obvious at the call site. Five new unit tests in
  [`internal/cluster/membership_test.go`](internal/cluster/membership_test.go) pin: no-incarnation-bump on
  same-state Mark, no-version-bump and no-observer-fire on same-state Mark, bump-on-transition, refute always
  bumps, and the ghost-node guard. The existing `TestDistSWIM_SelfRefute` integration test continues to pass
  byte-identical.
- **Remove path no longer silently succeeds when the primary is unreachable.** Symmetric audit-fix to the
  Set-forward change: [`removeImpl`](pkg/backend/dist_memory.go) used to swallow the `ForwardRemove` error
  with `_ = transport.ForwardRemove(...)` and return `nil`, so a Remove against a downed primary "succeeded"
  while the stale value lingered on every owner. Promotion is now extracted into `forwardOrPromoteRemove`,
  mirroring `handleForwardPrimary`'s contract: on any non-nil error, if the local node is a replica owner,
  apply the remove locally + fan out to peer replicas via the existing `applyRemove(replicate=true)` path;
  otherwise return the error. The promotion path bumps the shared `dist.write.forward_promotion` counter, so
  operators see Set + Remove promotions on the same observable instrument. The dead primary catches up via
  merkle anti-entropy on restart — the same convergence mechanism that already handles replica-side tombstones
  in `replicateRemoveWithSpan`. New test
  [`TestDistRemove_PromotesOnGenericForwardError`](tests/hypercache_distmemory_audit_fixes_test.go) drives
  chaos at `DropRate=1.0` and asserts the Remove returns `nil` (promotion succeeded), the local copy is
  cleared, and the promotion counter bumped.
- **Hint replay retains the queue on any transient transport error.**
  [`processHint`](pkg/backend/dist_memory.go) used to drop the hint unless the in-process
  `errors.Is(err, sentinel.ErrBackendNotFound)` matched. Production HTTP/gRPC transports surface `net.OpError`
  / `io.EOF` / `context.DeadlineExceeded` for a peer that's mid-restart or briefly unreachable — none of which
  matched the gate, so the hint was abandoned on its very first replay attempt instead of being retained
  through the outage. The exact failure mode behind the
  `recovery on :8083 timed out after 60s: pre=50/50, during=43/50` symptom in the cluster-resilience workflow:
  even with the Set-forward promotion in place, the hint queue lost the writes to the dead primary before it
  came back. Now any non-nil error retains the hint; the configured `WithDistHintTTL` bounds total retry time,
  so a permanently-broken target still drains. The deprecated `HintedDropped` / `MigrationHintDropped` OTel
  counters remain registered for stability but now only bump on queue-capacity overflow, not replay errors.
  New test [`TestDistHintReplay_RetainsOnGenericReplayError`](tests/hypercache_distmemory_audit_fixes_test.go)
  forces a 150ms window of failed replays under chaos, heals chaos, and asserts the hint still replays onto
  the recovered peer.
- **Set-forward promotion no longer requires the in-process `ErrBackendNotFound` sentinel, and the dead
  primary now converges via the hint queue (not just the next merkle tick).**
  [`handleForwardPrimary`](pkg/backend/dist_memory.go) used to gate "primary unreachable → promote to replica"
  on `errors.Is(errFwd, sentinel.ErrBackendNotFound)`, the error the in-process transport returns for an
  unregistered peer. HTTP/gRPC transports against a stopped container surface `net.OpError` / `io.EOF` /
  `context.DeadlineExceeded` instead — none of which matched the condition. Result: when a cluster node was
  killed (e.g. `docker stop` in
  [`scripts/tests/20-test-cluster-resilience.sh`](scripts/tests/20-test-cluster-resilience.sh)), writes for
  keys whose primary was the dead node failed immediately at the forwarding hop, no hint was queued, and the
  data never landed anywhere — the same 7 of 50 "during-\*" writes failed reproducibly in CI's cluster
  workflow. Promotion now triggers on **any** non-nil forward error when the local node is in `owners[1:]`,
  matching the in-process and production transport behavior under the same resilience contract. Spurious
  promotion on a transient blip is benign — `applySet` version-compares on the receiver, and merkle
  anti-entropy / `chooseNewer` reconcile any divergent `(version, origin)` pair via the existing
  last-write-wins rule. Defense-in-depth follow-up: when promotion fires, `setImpl` now widens the replica
  fan-out from `owners[1:]` to the full `owners` list, so `replicateTo`'s existing best-effort hint queueing
  catches the failed forward to the dead primary. Its post-restart convergence window is bounded by
  hint-replay (`WithDistHintReplayInterval`, ~200ms in the default cluster config) rather than waiting for the
  next merkle tick. New OTel counter `dist.write.forward_promotion` exposes how often promotion fired — a
  flapping primary surfaces as a steady rise here, well before any read- or write-side error spikes. Test
  [`TestDistSet_PromotesOnGenericForwardError`](tests/hypercache_distmemory_forward_primary_promotion_test.go)
  uses the chaos hooks at `DropRate=1.0` to deterministically force a generic forward error, asserts the Set
  succeeds via promotion, that `HintedQueued` bumps, and — after chaos clears — that the original primary
  receives the write through the natural hint-replay loop. The existing `TestDistFailureRecovery` continues to
  pass byte-identical (the change widens the promotion gate, doesn't narrow it).
- **`TestDistRebalanceReplicaDiffThrottle` no longer flakes under `make test-race`.** The test's 900ms hard
  sleep wasn't enough wall-clock budget for the rebalancer's 80ms-tick loop to actually fire 11 ticks under
  `-race` + `-shuffle=on`'s scheduler pressure. Replaced the sleep with a 5-second polling loop that exits as
  soon as the throttle metric increments — happy path stays fast, slow runners get headroom. Same shape as the
  cache's other timing-sensitive integration tests.
  ([tests/integration/dist_rebalance_replica_diff_throttle_test.go](tests/integration/dist_rebalance_replica_diff_throttle_test.go))

### Security

- **`allow_anonymous` next to credentials gave every caller every scope.** A caller with no credential, or
  with a wrong one, was served as an anonymous identity holding read, write and admin, which made the
  configured tokens decorative. Anonymous callers now hold what `anonymous_scopes` says
  ([`Policy.AnonymousScopes`](pkg/httpauth/policy.go)); a policy file with credentials and `allow_anonymous`
  but no `anonymous_scopes` is refused at start, and a request that presents a credential nothing accepts is
  answered 401 instead of being served as anonymous. With no credential configured at all (the zero-config
  development posture) anonymous callers keep every scope. **Breaking** for policy files that combine the two.
- **Ambiguous policy entries are refused**: one token under two identities, a username or certificate name
  listed twice, a token containing whitespace, a username containing a colon. Which identity a caller became
  used to depend on the order of the file.
- **HTTP Basic no longer costs a bcrypt per request.** A verified password is recognized afterwards by a
  keyed digest kept in memory ([`pkg/httpauth/verified.go`](pkg/httpauth/verified.go)), so a caller pays
  bcrypt once instead of tens of milliseconds of CPU on every request; wrong passwords still pay it in full,
  on at most half of the processors, so a stream of guesses cannot take the whole node.
- **A 401 carries `WWW-Authenticate`** naming the schemes the policy accepts, as HTTP requires.
- **OIDC: a forged token no longer makes the node call the identity provider, and a silent provider no
  longer hangs requests.** The verifier fetched the provider's keys again for every token that did not
  verify, through a client with no timeout: 40 forged tokens were 41 requests to the provider, and each
  request that needed the keys waited for as long as the provider stayed silent. Requests to the provider
  now time out after 10 s, its documents are fetched at most every 30 s, and one verification is bounded
  as a whole ([`cmd/hypercache-server/oidc_guard.go`](cmd/hypercache-server/oidc_guard.go)). A verified
  token is remembered until it expires, for a minute at most, instead of having its signature checked on
  every request.
- **The Redis stores ignored their TLS configuration.** Both installed their own dialer, which go-redis uses
  in place of TLS: a store built with `WithTLSConfig` connected in plaintext and sent the password in the
  clear. The stores now leave dialing to go-redis; a TLS configuration encrypts the connection and
  credentials are sent after the handshake.
- **Go client: credentials stay where they were meant to go.** Redirects are not followed, so a bearer token
  or Basic credential cannot be carried to another host; cache credentials are never sent to the identity
  provider's token endpoint; a member address learned from the cluster is refused when it is plaintext and
  every seed is `https`; seed credentials are kept out of errors and logs.
- **The peer port is no longer left open next to a protected client API.** The peer token came only from
  `HYPERCACHE_AUTH_TOKEN`, so a node configured with a policy file or OIDC served its peer port, which
  carries every read, write and membership change, without authentication. `HYPERCACHE_DIST_TOKEN` now sets
  the peer token (falling back to `HYPERCACHE_AUTH_TOKEN`), the binary can enable TLS and mutual TLS on the
  peer port, and a node whose client API is protected **refuses to start** without a peer token or peer
  mutual TLS unless `HYPERCACHE_DIST_ALLOW_INSECURE=true`. Deployments using `HYPERCACHE_AUTH_CONFIG` or OIDC
  without `HYPERCACHE_AUTH_TOKEN` must set one of these.
- **Gossip entries are validated** before they can add a member: an identity, an address that can be dialed, a known
  state and a non-zero incarnation are required.

- **An OIDC-only deployment is no longer open to anonymous callers.** Anonymous mode was decided before the
  OIDC verifier was attached, so a node configured with only `HYPERCACHE_OIDC_ISSUER` served every request —
  including ones with no credentials — as read, write and admin. The decision now runs after every credential
  source is attached ([cmd/hypercache-server/main.go](cmd/hypercache-server/main.go)).
- **A policy file that defines no credentials no longer boots open.** When any auth setting is present and the
  resulting policy has no credential and no explicit `allow_anonymous: true`, the server refuses to start.
- **The inter-node HTTP client does not follow redirects or honor `HTTP_PROXY`**, either of which could send
  cluster traffic and the peer token to another host.
- **Constant-time bearer-token compare on the client API.** Replaced the plaintext `got != want` check at
  [cmd/hypercache-server/main.go](cmd/hypercache-server/main.go) with `crypto/subtle.ConstantTimeCompare` to
  defeat timing side-channels. A naive string compare returns as soon as the first differing byte is found,
  leaking per-byte equality of `HYPERCACHE_AUTH_TOKEN` to a remote attacker who can measure response time. The
  fix mirrors the dist transport's existing constant-time check at
  [pkg/backend/dist_http_server.go:144-152](pkg/backend/dist_http_server.go#L144-L152). No public API change;
  the env-var contract and "empty token → open mode" back-compatible behavior are unchanged. New auth-test
  suite at [cmd/hypercache-server/auth_test.go](cmd/hypercache-server/auth_test.go) pins the contract:
  missing/wrong/malformed/lowercase/wrong-length bearer headers all return 401, public meta routes
  (`/healthz`, `/v1/openapi.yaml`) stay reachable without credentials, every protected route fires the
  wrapper. The new `newAuthedServer` helper drives `registerClientRoutes` directly so future wiring
  regressions are caught (the existing `handlers_test.go::newTestServer` deliberately bypasses auth for
  handler-correctness coverage).

### Added

- **OpenAPI 3.1 specification + drift-detection.** The `hypercache-server` binary now embeds its own contract
  via [`cmd/hypercache-server/openapi.yaml`](cmd/hypercache-server/openapi.yaml) (`//go:embed`) and serves it
  at `GET /v1/openapi.yaml` — every running node is self-describing. The spec covers all nine client routes
  (single-key PUT/GET/HEAD/DELETE, owners lookup, three batch operations, plus the `/healthz` and
  `/v1/openapi.yaml` meta endpoints), with reusable `ErrorResponse`, `ItemEnvelope`, and batch-operation
  schemas, the `bearerAuth` security scheme, and `operationId` on every operation for codegen-friendliness. A
  drift detector at [cmd/hypercache-server/openapi_test.go](cmd/hypercache-server/openapi_test.go) drives
  `registerClientRoutes` directly and asserts every fiber-registered route has a matching path in the spec —
  and vice-versa — so the contract cannot silently fall out of sync with the binary. Two CI workflows back
  this up at [.github/workflows/openapi.yml](.github/workflows/openapi.yml): `redocly lint` validates the
  schema against the OpenAPI 3.1 meta-spec, and the Go drift test runs on every change to `main.go` or the
  spec. The docs site renders the same spec inline at the new [API Reference](docs/api.md) page via the
  `mkdocs-swagger-ui-tag` plugin — a single source of truth for the binary, the docs, and any client codegen
  that points at a live cluster.
- **Documentation site on GitHub Pages**, built with MkDocs Material and published automatically on every push
  to `main`. Eight navigated pages — landing, quickstart, 5-node cluster tutorial, Helm chart guide,
  server-binary reference, distributed-backend architecture, operations runbook, RFC index — plus the
  CHANGELOG and the `cmd/hypercache-server/README.md` pulled in via the include-markdown plugin so they don't
  drift. A build-time hook at [`_mkdocs/hooks.py`](_mkdocs/hooks.py) rewrites repo-relative source-code
  references (`../pkg/foo.go`) into canonical GitHub URLs so the same markdown renders correctly both on
  github.com and on the rendered Pages site. Workflow at
  [`.github/workflows/docs.yml`](.github/workflows/docs.yml) builds with `--strict` on every PR (catches
  broken docs-internal links on submission) and deploys via `actions/deploy-pages@v4` on main pushes. The
  README now links to the rendered site. Polishing pass on the existing markdown surface: relaxed `mdl` rules
  that fight MkDocs/frontmatter idioms (MD041 for YAML frontmatter pages, MD010 for Go's tab-in-code-blocks
  convention, MD033/MD032 for Material's grid-cards HTML).
- **Richer client API — metadata inspection, JSON envelopes, batch operations.** Three additions to the
  `cmd/hypercache-server` HTTP surface: - `HEAD /v1/cache/:key` returns the value's metadata in `X-Cache-*`
  response headers (Version, Origin, Last-Updated, TTL-Ms, Expires-At, Owners, Node) with no body — fast
  existence + TTL inspection without paying the value-transfer cost. 200 if present, 404 if not. -
  `GET /v1/cache/:key` now honors `Accept: application/json` and returns an `itemEnvelope` with the same
  metadata as HEAD plus the base64-encoded value. The bare-`curl` default remains raw bytes via
  `application/octet-stream` — current clients are unaffected. - `POST /v1/cache/batch/{get,put,delete}`
  enable bulk operations in a single round-trip. Each request carries an array; the response carries one
  result entry per item with per-item status, owners, and error reporting. `batch-put` items accept either
  UTF-8 strings (default) or base64-encoded byte payloads via `value_encoding: "base64"`. Per-item errors are
  surfaced in `error` + `code` fields without failing the whole batch. Six unit tests at
  [cmd/hypercache-server/handlers_test.go](cmd/hypercache-server/handlers_test.go) pin the contracts: HEAD
  present/missing, Accept-JSON envelope shape, default-raw round-trip, mixed-encoding batch-put, batch-get
  found/missing, batch-delete cycle.
- **SWIM self-refutation + cross-process gossip dissemination.** Closes the last `experimental` marker on the
  heartbeat path. Three pieces: - **`acceptGossip` self-refute** — incoming entries that reference the local
  node as Suspect or Dead at incarnation ≥ ours now bump the local incarnation and re-mark Alive.
  Higher-incarnation-wins propagation in the same function disseminates the refutation cluster-wide, so a
  falsely- suspected node can clear suspicion through gossip alone (pre-fix the only path was a fresh
  probe). - **HTTP gossip wire** — new `Gossip(ctx, targetID, members)` method on `DistTransport`, new
  `POST /internal/gossip` server endpoint (auth-wrapped), new `GossipMember` wire DTO. `runGossipTick` now
  falls through to the HTTP path when the transport isn't an `InProcessTransport`, so cross-process clusters
  disseminate membership state — pre-Phase-E this was an in-process-only no-op. - The `experimental` qualifier
  is removed from `heartbeatLoop`'s comment + the heartbeat-section field doc; SWIM-style indirect probes
  (Phase B.1) and self-refutation (this round) together provide the SWIM properties the marker was tracking.
  Regression coverage at
  [tests/integration/dist_swim_refute_test.go](tests/integration/dist_swim_refute_test.go):
  `TestDistSWIM_HTTPGossipExchange` exercises the wire (A pushes membership to B over HTTP; B's view
  converges), `TestDistSWIM_SelfRefute` drives a forged "you are suspect" gossip into a node's
  `/internal/gossip` and asserts the local incarnation bumps + state returns to Alive.
- **End-to-end resilience test** at
  [scripts/tests/20-test-cluster-resilience.sh](scripts/tests/20-test-cluster-resilience.sh) — kills a docker
  container mid-run, asserts the surviving 4 nodes still serve every previously-written key AND every key
  written during the outage, then restarts the killed node and asserts it converges on the full state within
  60 s. Validates Phase B.2 (hint-replay) and the post-restart anti-entropy paths against the _actual_ docker
  network — a class of bugs in-process tests can't reach. 24 assertions across 6 phases. Wired into both
  `make test-cluster` (runs after the smoke, exit-code-propagated through the same teardown trap) and the
  `cluster` CI workflow as a follow-up step.
- **Cross-process cluster smoke in CI** — [.github/workflows/cluster.yml](.github/workflows/cluster.yml) boots
  the 5-node `docker-compose.cluster.yml` stack on every PR/push, waits for `/healthz` on every node, then
  runs the assertion script at [scripts/tests/10-test-cluster-api.sh](scripts/tests/10-test-cluster-api.sh).
  Container logs are dumped on failure for debuggability without a re-run. This catches the class of bugs that
  escaped the previous PR (factory dropped DistMemoryOptions, seeds without IDs, json.RawMessage on non-owner
  GET) — none would have been detected by unit/integration tests because they only exercised in-process
  behavior.
- **`make test-cluster` Makefile target** mirrors the CI flow for local development: brings the cluster up,
  waits, runs the smoke, and tears down on the way out (preserving the smoke's exit code).
- **`scripts/tests/wait-for-cluster.sh`** is the polling helper that blocks until every node's `/healthz`
  returns 200, with a default 30-second deadline configurable via `TIMEOUT_SECS`. Used by both the Makefile
  and the CI workflow so the assertion script downstream never races the listener bind.
- **`scripts/tests/10-test-cluster-api.sh` hardened** from a print-only smoke into a real regression test: 17
  explicit assertions across propagation / wire-encoding / cross-node delete, color-coded `OK`/`FAIL` output,
  exit code reflects total failure count.
- **`cmd/hypercache-server/main_test.go`** — fast Go unit tests pinning the wire-encoding contracts on
  `writeValue` / `decodeBase64Bytes`. Covers `[]byte` (writer path), `string` (replica path),
  `json.RawMessage` (non-owner-GET path), and the base64-heuristic length floors. Runs without docker for
  tight feedback during development.
- **GitHub Release automation** — [.github/workflows/release.yml](.github/workflows/release.yml) triggers on
  `v*.*.*` tag pushes and creates the GitHub Release page via `softprops/action-gh-release@v2`. The release
  body pins readers to the matching container image tag in GHCR and the CHANGELOG.md at that ref;
  PR-since-previous-tag notes are appended automatically. Pre-release tags (`v1.2.3-rc1`, `v1.2.3-beta`) are
  flagged via the `prerelease` field; `workflow_dispatch` lets operators (re-)create a release for an existing
  tag without re-tagging.
- **Helm chart for k8s deployment** at [chart/hypercache/](chart/hypercache). Renders into a StatefulSet
  (stable per-pod hostnames so the `id@addr` seed list resolves deterministically), a headless Service for
  peer DNS, separate client and management Services, an optional chart-managed Secret for the auth token (or
  external Secret reference for production rotation), a PodDisruptionBudget (default `minAvailable: 4`), pod
  anti-affinity, and a hardened pod security context (non-root, read-only rootfs, all caps dropped). The
  ServiceAccount + Service + StatefulSet composition matches what `helm install` emits via `helm lint` and
  `helm template` against any kube-version. Configure cluster size, replication factor, capacity, heartbeat,
  hint TTL, rebalance interval, and resources via standard Helm values — see
  [chart/hypercache/values.yaml](chart/hypercache/values.yaml) for the full surface.
- **Pre-commit excludes Helm templates** from `check-yaml` and `yamllint`. Both validators choke on
  Go-template `{{ ... }}` syntax inside the chart manifests; `helm lint` is the right validator for those, and
  CI runs that separately.
- **Multi-arch container image workflow** — [.github/workflows/image.yml](.github/workflows/image.yml) builds
  the `hypercache-server` Docker image for `linux/amd64` and `linux/arm64` via buildx + QEMU, publishing to
  GHCR (`ghcr.io/<owner>/<repo>/hypercache-server`). PR triggers build-only (no registry pollution), `main`
  pushes publish `:main` and `:sha-<short>`, semver tag pushes (`v*.*.*`) publish `:v1.2.3`, `:1.2.3`, `:1.2`,
  `:1`, and `:latest`. `:latest` is **deliberately restricted to semver tag pushes** — production deployments
  pinning `:latest` always get a stable release, never an in-flight `main` commit. GHA cache speeds re-builds
  when only Go source has changed.

### Fixed

- **Cluster propagation was completely broken.** The `DistMemoryBackendConstructor.Create` factory in
  `factory.go` silently discarded `cfg.DistMemoryOptions` and called `backend.NewDistMemory(ctx)` with **no
  arguments**. Every `WithDistNode`, `WithDistSeeds`, `WithDistReplication`, etc. that callers wired through
  `hypercache.NewConfig` was a silent no-op, leaving every node with a default standalone configuration that
  only knew itself. The factory now forwards `cfg.DistMemoryOptions...` like every other backend constructor
  does. This was the production-blocking bug — a Set on one node never reached its peers because the other
  nodes weren't actually in any node's ring.
- **Seed addresses without node IDs produced a broken ring.** `initStandaloneMembership` added every seed to
  membership with an empty `NodeID`, so the consistent-hash ring was built over empty-string owners. `Set`
  would resolve owners as `["", "", "self"]`, fan-outs to `""` failed with `ErrBackendNotFound`, the writer
  self-promoted, and the data never reached its peers. The HTTP transport has no node-discovery protocol, so
  the only way to populate node IDs in the ring is at configuration time. Seeds now accept an optional
  `id@addr` syntax (`node-2@hypercache-2:7946`) — bare `addr` keeps the legacy empty-ID behavior for
  in-process tests. Production deployments must use `id@addr`.
- **`Remove` from a non-primary owner skipped the primary.** `removeImpl` checked `dm.ownsKeyInternal(key)`
  (true for any ring owner) and ran `applyRemove` locally — but `applyRemove`'s fan-out only covers
  `owners[1:]` under the assumption the caller is `owners[0]`. When a replica initiated the remove, the
  primary never got the delete. The Remove path now mirrors Set: non-primary callers forward to the primary,
  primary applies + fans out. Tombstones now propagate cluster-wide regardless of which node receives the
  DELETE.
- **Client API responses were unhelpful.** Set/Remove returned `204 No Content` with empty bodies; errors were
  raw text via `SendString`. Replaced with structured JSON: PUT/DELETE return
  `{key, stored|deleted, bytes, node, owners}` so operators can immediately see where the value landed; errors
  return `{error, code}` with stable code strings (`BAD_REQUEST`, `NOT_FOUND`, `DRAINING`, `INTERNAL`). Added
  `GET /v1/owners/:key` for client-side ring visibility.
- **GET response leaked base64 on replicas.** `[]byte` values round-trip through JSON as base64 strings;
  replica nodes that received a value via the dist HTTP transport stored it as a `string` and returned it raw,
  so a `PUT world` on node-A resulted in `d29ybGQ=` from `GET` on node-B. The client GET handler now
  base64-decodes string values when they look like valid byte content, restoring writer-receiver symmetry.
- **GET on non-owner nodes returned a JSON-quoted base64 string.** The dist HTTP transport's `decodeGetBody`
  decodes `Item.Value` as `json.RawMessage` to preserve wire-bytes type fidelity. The client GET handler's
  type switch only matched `[]byte` and `string`, so non-owner GETs (which always go through the forward-fetch
  path) fell to the `default` branch and re-emitted the value as JSON — producing `"d29ybGQ="` instead of
  `world`. Added an explicit `json.RawMessage` case that interprets the raw JSON as a string when possible,
  then base64-decodes if applicable. Verified end-to-end against the 5-node Docker cluster where two of the
  five nodes are non-owners for any given key.

- **Race in `queueHint` between hint enqueue and hint replay.** Pre-fix, the metric write
  `dm.metrics.hintedBytes.Store(dm.hintBytes)` happened _after_ releasing `hintsMu`, so a concurrent
  `adjustHintAccounting` call from the replay loop could race the read. Capturing the value under the lock
  closes the race. Surfaced when migration failures began funneling through `queueHint` (Phase B.2 below) —
  previously the migration path swallowed errors silently, so the hint enqueue rate from rebalance ticks was
  much lower.

### Added (earlier in this cycle)

- **Structured logging on the dist backend.** New `WithDistLogger(*slog.Logger)` option wires a structured
  logger into the dist backend's background loops (heartbeat, hint replay, rebalance, merkle sync) and
  operational error surfaces (HTTP listener bind failures, serve-goroutine exits, failed migrations during
  rebalance, dropped hints, peer state transitions). Library default is silent — `WithDistLogger` not called
  installs a `slog.DiscardHandler` so the dist backend never writes to stderr unless the caller opts in. Every
  record is pre-bound with `component=dist_memory` and `node_id=<id>` attributes for grep/filter. Phase A.1 of
  the production-readiness work.
- **OpenTelemetry tracing on the dist backend.** New `WithDistTracerProvider(trace.TracerProvider)` option
  opens spans on every public `Get` / `Set` / `Remove`, with child spans (`dist.replicate.set` /
  `dist.replicate.remove`) per peer during fan-out. Span attributes include `cache.key.length`,
  `dist.consistency`, `dist.owners.count`, `dist.acks`, `cache.hit`, and `peer.id`. Cache key _values_ are
  intentionally never recorded on spans — keys can be PII (user IDs, session tokens). Library default is a
  no-op tracer (`noop.NewTracerProvider`), so spans cost nothing unless the caller opts in. New
  `ConsistencyLevel.String()` method renders consistency levels human-readably for log/span attrs. Phase A.2
  of the production-readiness work.
- **OpenTelemetry metrics on the dist backend.** New `WithDistMeterProvider(metric.MeterProvider)` option
  registers an observable instrument for every field on `DistMetrics` — counters for cumulative totals
  (`dist.write.attempts`, `dist.forward.*`, `dist.hinted.*`, `dist.merkle.syncs`, `dist.rebalance.*`, etc.),
  gauges for current state (`dist.members.alive`, `dist.tombstones.active`, `dist.hinted.bytes`,
  last-operation latencies in nanoseconds, etc.). A single registered callback observes all instruments from
  one `Metrics()` snapshot per collection cycle, so there is no per-operation overhead beyond the existing
  atomic counters. Names use the `dist.` prefix so a Prometheus exporter renders them under a single
  subsystem. `Stop` unregisters the callback so the SDK does not invoke it against a stopped backend. Library
  default is a no-op meter, so metrics cost nothing unless the caller opts in. Phase A.3 of the
  production-readiness work.
- **SWIM-style indirect heartbeat probes.** New `WithDistIndirectProbes(k, timeout)` option enables the
  indirect- probe refutation path: when a direct heartbeat to a peer fails, this node asks `k` random alive
  peers to probe the target on its behalf, and only marks the target suspect if every relay also fails.
  Filters caller-side network blips (transient NIC reset, single stuck connection in this node's pool) that
  would otherwise cause spurious suspect/dead transitions. New transport method
  `IndirectHealth(ctx, relayNodeID, targetNodeID)` and HTTP endpoint `GET /internal/probe?target=<id>` carry
  the probe; auth-wrapped identically to the rest of `/internal/*`. New metrics
  `dist.heartbeat.indirect_probe.success`, `.failure`, `.refuted` expose probe outcomes. `k = 0` (default)
  preserves the pre-Phase-B behavior. Phase B.1 of the production-readiness work — note that the heartbeat
  path still carries the `experimental` marker until self-refutation via incarnation-disseminating gossip
  lands in a later phase.
- **Migration failures now retry through the hint queue.** When a rebalance forwards a key to its new primary
  and the transport returns _any_ error (not just `ErrBackendNotFound`), the item is enqueued onto the
  existing hint-replay queue keyed by the new primary, instead of being logged and dropped. The hint-replay
  loop drains it on its configured schedule until the hint TTL expires. Same broadening applies to the
  `replicateTo` fan-out on the primary `Set` path — transient HTTP failures (timeout, 5xx, connection reset)
  no longer silently drop replicas. Phase B.2 of the production-readiness work.
- **On-wire compression for the dist HTTP transport.** New `DistHTTPLimits.CompressionThreshold` field opts
  the auto-created HTTP client into gzip-compressing Set request bodies whose serialized payload exceeds the
  configured byte threshold. The client sets `Content-Encoding: gzip` and the server transparently
  decompresses (via fiber v3's auto-decoding `Body()`). Threshold `0` (default) preserves the pre-Phase-B wire
  format byte-for-byte. Operators on bandwidth-constrained links with values above ~1 KiB typically see
  meaningful reductions; below-threshold values pay no compression cost. Roll out the threshold to all peers
  before raising it on any peer — a server with compression disabled will reject a gzip body with HTTP 400.
  Phase B.3 of the production-readiness work.
- **Drain endpoint for graceful shutdown.** New `DistMemory.Drain(ctx)` method and `POST /dist/drain` HTTP
  endpoint mark the node for shutdown: `/health` returns 503 so load balancers stop routing, `Set`/`Remove`
  return `sentinel.ErrDraining`, `Get` continues to serve so in-flight reads complete. New `IsDraining()`
  accessor for dashboards. New metric `dist.drains` records transitions. Drain is one-way and idempotent.
  Phase C.1 of the production-readiness work.
- **Cursor-based key enumeration** replaces the pre-Phase-C testing-only `/internal/keys` endpoint. The
  endpoint now returns shard-level pages with a `next_cursor` token; clients walk the cursor chain to
  enumerate the full key set. New `?limit=<n>` query parameter truncates within a shard for clusters with very
  large shards (response then carries `truncated=true` and the same `next_cursor`). The
  `DistHTTPTransport.ListKeys` helper now walks pages internally so existing callers (anti-entropy fallback,
  tests) keep their full-set semantics unchanged. Phase C.2 of the production-readiness work.
- **Operations runbook** at [docs/operations.md](docs/operations.md) covering split-brain, hint-queue
  overflow, rebalance under load, replica loss, observability wiring (logger/tracer/meter), drain procedure,
  and capacity-planning notes. Cross-links each failure mode to the metrics that surface it. Phase C.3 of the
  production-readiness work.
- **Production server binary** at [`cmd/hypercache-server`](cmd/hypercache-server). Wraps DistMemory via
  HyperCache and exposes three HTTP listeners per node: the client REST API
  (`PUT`/`GET`/`DELETE /v1/cache/:key`), management HTTP (`/health`, `/stats`, `/config`, `/dist/metrics`,
  `/cluster/*`), and the inter-node dist HTTP. 12-factor configuration via `HYPERCACHE_*` environment
  variables — same binary runs in Docker, k8s, and bare-metal. Graceful shutdown on SIGTERM/SIGINT runs Drain
  → API stop → HyperCache Stop with a 30 s deadline. JSON-formatted slog logger pre-bound with `node_id`.
  Multi-stage `Dockerfile` builds a distroless static image (`gcr.io/distroless/static-debian12:nonroot`).
- **5-node local cluster compose** at [`docker-compose.cluster.yml`](docker-compose.cluster.yml) — five
  hypercache-server nodes on a shared `hypercache-cluster` Docker network, each knowing the other four as
  seeds, replication=3. Client APIs exposed on host ports 8081–8085, management HTTP on 9081–9085. Includes a
  smoke-test recipe in the [server README](cmd/hypercache-server/README.md). Phase D of the
  production-readiness work.
- **`HyperCache.DistDrain(ctx)`** convenience method in [hypercache_dist.go](hypercache_dist.go) — calls Drain
  on the underlying DistMemory backend when one is configured, no-op on in-memory / Redis backends. Lets the
  server binary trigger drain without type-asserting through the unexported backend field.

## [0.5.0] — 2026-05-05

### Security

- **Fixed silent inbound auth bypass when `DistHTTPAuth.ClientSign` was set without a matching inbound
  verifier.** Previously, a config of `DistHTTPAuth{ClientSign: hmacSign}` flipped the internal `configured`
  predicate to true (causing the auto-client to sign outbound traffic), but `verify()` had no inbound material
  and silently allowed every request — so an operator wiring half of an HMAC scheme could end up with
  signed-out / open-in nodes that looked authenticated. The internal predicate is now split into
  `inboundConfigured()` / outbound-path checks, and `NewDistMemory` rejects this shape at construction with
  `sentinel.ErrInsecureAuthConfig`. Operators who legitimately want signed-out / open-in deployments (e.g.
  inbound is gated by an L4 firewall or service mesh below this server) must opt in via the new
  `DistHTTPAuth.AllowAnonymousInbound` field. All other configurations (`Token`-only, `Token+ServerVerify`,
  `Token+ClientSign`, `ServerVerify`-only) are unaffected. Reported by the post-tag security review; addressed
  before any v0.5.0 public announcement.

### Added

- `DistHTTPAuth.AllowAnonymousInbound` — explicit opt-in for asymmetric signed-out / open-in configurations.
- `sentinel.ErrInsecureAuthConfig` — surfaced from `NewDistMemory` when the auth policy would silently disable
  inbound enforcement.

## [0.4.3] — 2026-05-04

A modernization release. The headline themes:

- Eviction is now sharded by default for concurrency-friendly throughput.
- The distributed-memory backend (`DistMemory`) gained body limits, TLS, bearer-token auth, lifecycle-context
  cancellation, and surfaced listener errors.
- A typed wrapper (`Typed[T, V]`) is available for compile-time type-safe access without the caller-side type
  assertions of the untyped API.
- The legacy `pkg/cache` v1 store and the `longbridgeapp/assert` test dependency are gone.

The full course-correction plan (Phase 0 baseline → Phase 6 file split, plus Phase 5a–5e DistMemory hardening)
is in commit history. The two RFCs that informed the design decisions live under [docs/rfcs/](docs/rfcs/).

### Breaking changes

- **`pkg/cache` v1 removed.** All callers must use `pkg/cache/v2`.
- **`longbridgeapp/assert` test dependency removed.** Tests now use `stretchr/testify/require`. Internal test
  code only — no impact on library consumers, but downstream contributors authoring tests against this
  codebase must use `require`.
- **`sentinel.ErrMgmtHTTPShutdownTimeout` removed.** `ManagementHTTPServer.Shutdown` now calls
  `app.ShutdownWithContext` and returns the underlying ctx error directly. Callers comparing against the
  removed sentinel must switch to `errors.Is(err, context.DeadlineExceeded)` or equivalent.
- **Sharded eviction is default-on (32 shards).** Items no longer evict in strict global LRU/LFU order — the
  algorithm operates independently within each shard. Total capacity is honored within ±32 (one slot of slack
  per shard). Use `WithEvictionShardCount(1)` to restore strict-global ordering at the cost of single-mutex
  contention.
- **`hypercache.go` decomposed into 6 files** (`hypercache.go`, `hypercache_io.go`, `hypercache_eviction.go`,
  `hypercache_expiration.go`, `hypercache_dist.go`, `hypercache_construct.go`). No public API change;
  third-party patches against line numbers in the prior single-file layout will not apply.
- **`ManagementHTTPServer` constructor order fix.** `WithMgmtReadTimeout` and `WithMgmtWriteTimeout`
  previously mutated struct fields _after_ `fiber.New` had locked in the defaults — the options were silent
  no-ops. Construction order is now correct, so any code relying on the silent no-op (e.g., setting absurd
  values knowing they would be ignored) will see those values take effect.

### Performance

Measurements on Apple M4 Pro, `go test -bench`, `count=5`, benchstat.

- **Per-shard atomic `Count`.** `BenchmarkConcurrentMap_Count`: 53 → ~10 ns/op. `_CountParallel`: 1181 → ~13
  ns/op. Eliminates the lock-storm that previously serialized on a single mutex during eviction-loop count
  checks.
- **Sharded eviction algorithm** (`pkg/eviction/sharded.go`). Replaces the global eviction-algorithm mutex
  with 32 per-shard mutexes routed by the same hash `ConcurrentMap` uses, so a key's data shard and eviction
  shard align (cache-locality on Set).
- **`iter.Seq2` migration** replacing channel-based `IterBuffered`. `BenchmarkConcurrentMap_All` (renamed from
  `_IterBuffered`): 757µs → 26.5µs/op (-96.51%). Bytes/op: 1.73 MiB → 0 B/op. Allocs/op: 230 → 0. Eliminated
  32 goroutines + 32 channels per iteration.
- **xxhash consolidation** (`pkg/cache/v2/hash.go`). Replaced inlined FNV-1a with `xxhash.Sum64String` folded
  to 32 bits. `BenchmarkConcurrentMap_GetShard`: 10.07 → 3.46 ns/op (-65.63%).
- **Sharded item-aware eviction was tried and rejected** per
  [RFC 0001](docs/rfcs/0001-backend-owned-eviction.md). The hypothesis (duplicate-map overhead is the
  bottleneck) was falsified — sharded contention dominates. Code removed; lessons preserved in the RFC for
  future contributors.

### Features

- **`hypercache.Typed[T, V]` wrapper** for compile-time type-safe cache access. Wraps an existing
  `HyperCache[T]`; multiple `Typed` views can share one underlying cache over disjoint keyspaces. Includes
  `Set`, `Get`, `GetTyped` (explicit `ErrTypeMismatch`), `GetWithInfo`, `GetOrSet`, `GetMultiple`, `Remove`,
  `Clear`. See [hypercache_typed.go](hypercache_typed.go) and
  [RFC 0002 Phase 1](docs/rfcs/0002-generic-item-typing.md). Phase 2 (deep `Item[V]` generics) is v3
  territory, conditional on adoption signal.
- **`WithDistHTTPLimits(DistHTTPLimits)` option** for the dist transport: server `BodyLimit` / `ReadTimeout` /
  `WriteTimeout` / `IdleTimeout` / `Concurrency`, plus client `ResponseLimit` / `ClientTimeout`. Defaults: 16
  MiB request/response body cap, 5 s read/write/client timeout, 60 s idle, fiber's 256 KiB concurrency cap.
  Partial overrides honored — zero fields inherit defaults.
- **`WithDistHTTPAuth(DistHTTPAuth)` option** for bearer-token auth on `/internal/*` and `/health` (`Token`
  for the common case; `ServerVerify`/`ClientSign` hooks for JWT, mTLS-derived identity, HMAC, etc.).
  Constant-time token compare on the server side. The auto-created HTTP client signs every outgoing request
  with the same token. Mismatched-token peers are rejected with HTTP 401 (`sentinel.ErrUnauthorized`).
- **TLS support** via `DistHTTPLimits.TLSConfig`. The server wraps its listener with `tls.NewListener`; the
  auto-created HTTP client attaches the same `*tls.Config` to its `Transport.TLSClientConfig` with ALPN forced
  to `http/1.1` (fiber/fasthttp doesn't speak h2). Same `*tls.Config` configures both sides — operators
  applying it consistently across the cluster get encrypted intra-cluster traffic out of the box. Plaintext
  peers handshake-fail.
- **Dist server lifecycle context** — `DistMemory.LifecycleContext()` exposes a context derived from the
  constructor's that is canceled on `Stop()`. Replaces the prior pattern where handlers captured the
  constructor's `context.Background()` and never observed cancellation. In-flight handlers and replica
  forwards see `Done()` the moment `Stop` is called.
- **`LastServeError()` accessor** on both `distHTTPServer` and `ManagementHTTPServer`. Replaces the prior
  `_ = serveErr` pattern that silently swallowed listener-loop crashes — operators can now surface the failure
  to logs/alerts.
- **`Stop()` goroutine-leak fix.** Both `distHTTPServer.stop` and `ManagementHTTPServer.Shutdown` now call
  `app.ShutdownWithContext(ctx)` directly instead of wrapping `app.Shutdown()` in a goroutine and racing it
  against ctx done (which leaked the goroutine when ctx fired first).
- **New sentinels:** `sentinel.ErrTypeMismatch`, `sentinel.ErrUnauthorized`.

### Internal

Worth surfacing for contributors:

- **v2 module layout** is the file split listed under "Breaking changes" above — readability win, no API
  change.
- **Test helpers** introduced under `tests/`: `tests/dist_cluster_helper.go::SetupInProcessCluster[RF]`,
  `tests/merkle_node_helper.go`, `pkg/backend/dist_memory_test_helpers.go::EnableHTTPForTest` (build tag
  `test`).
- **Lint discipline:** 35 `nolint` directives total across the repo, each with a one-line justification.
  golangci-lint v2.16.0 runs clean with `--build-tags test`.

### Removed

- `pkg/cache` v1 (see "Breaking changes").
- `longbridgeapp/assert` test dependency (see "Breaking changes").
- `sentinel.ErrMgmtHTTPShutdownTimeout` (see "Breaking changes").
- Experimental `WithItemAwareEviction` option / `IAlgorithmItemAware` interface / `LRUItemAware` /
  `ShardedItemAware` types — landed briefly during the RFC 0001 spike, then torn out per the RFC's own
  discipline when the perf gate failed. The [RFC document](docs/rfcs/0001-backend-owned-eviction.md) preserves
  the measurement and the lessons.

Unreleased: <https://github.com/hyp3rd/hypercache/compare/v0.5.0...HEAD> Released:
[0.5.0](https://github.com/hyp3rd/hypercache/releases/tag/v0.5.0)
