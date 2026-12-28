# Changelog

All notable changes to HyperCache are recorded here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and the project adheres to
[Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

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
