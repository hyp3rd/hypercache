# Operations runbook — DistMemory

This document is for operators running the `pkg/backend.DistMemory` distributed backend in production. It
assumes the design background in [distributed.md](distributed.md). Sections are deliberately short — each one
stands on its own and links to code.

<!-- prettier-ignore -->
!!! tip "Paged right now?"
    Start at the [on-call cheatsheet](oncall.md). It maps a symptom (heartbeat flap, hint queue building,
    auth failure, drain stuck) to the exact log lines and metrics to grep for, then back-links to the
    relevant section here.

## At a glance

| Concern                    | First place to look                                                              |
| -------------------------- | -------------------------------------------------------------------------------- |
| Node not receiving traffic | `dist.members.alive`, `/readyz` on the client API                                |
| Writes failing             | `dist.write.quorum_failures`; 503 answers with `QUORUM_FAILED` or `DRAINING`     |
| Replicas falling behind    | `dist.hinted.queued`, `dist.hinted.replayed`, `dist.hinted.dropped`              |
| Bandwidth pressure         | `DistHTTPLimits.CompressionThreshold`                                            |
| Spurious peer flapping     | `dist.heartbeat.indirect_probe.refuted`, `WithDistIndirectProbes`                |
| Slow rebalance             | `dist.rebalance.throttle`, `dist.rebalance.last_ns`                              |
| Anti-entropy backlog       | `dist.merkle.last_diff_ns`, `dist.auto_sync.last_ns`                             |

Live metric values come from `DistMemory.Metrics()` (Go struct), `/dist/metrics` (JSON, when wrapped in
`hypercache.HyperCache`), or the OpenTelemetry pipeline you wired via `WithDistMeterProvider`. The OTel names
use the `dist.` prefix.

## Wiring observability

Three opt-in entry points, all defaulting to no-op:

- **Logging** — `backend.WithDistLogger(*slog.Logger)` routes background loops (heartbeat, hint replay,
  rebalance, merkle sync) and operational errors into your logger. Records are pre-bound with
  `component=dist_memory` and `node_id=<id>`.
- **Tracing** — `backend.WithDistTracerProvider(trace.TracerProvider)` opens spans on `Get`/`Set`/`Remove`
  plus per-peer `dist.replicate.*` child spans. Cache key _values_ are never put on spans (they can be PII);
  only `cache.key.length`.
- **Metrics** — `backend.WithDistMeterProvider(metric.MeterProvider)` exposes every field on `DistMetrics` as
  an observable instrument.

Wire all three to the same `otel.SetTracerProvider` / `otel.SetMeterProvider` your application uses; the
logger inherits via `slog.Default()` if you want a one-liner.

## Failure mode — split-brain

**Symptom.** Two subsets of the cluster lose connectivity to each other. After the dead timeout each subset
takes the other off its ring and places every key on the members it still sees. Writes from clients on
subset A land on A-side owners; writes from B-side clients land on B-side owners; a delete made on one side
is not seen on the other. When the partition heals, the two sides hold different versions.

**Detection.** `dist.heartbeat.failure` rises on both sides during the partition. After healing,
`dist.version.conflicts` increments as anti-entropy reconciles.

**Resolution.** DistMemory uses last-write-wins by `(version, origin)` ordering — the higher version wins,
ties broken by origin string. This is automatic. Anti-entropy via `SyncWith` (manual) or
`WithDistMerkleAutoSync` (background) closes the gap. There is no manual reconciliation step today.

**Mitigation.** A consistency level does not prevent this by itself: once a side has declared the other dead,
`QUORUM` and `ALL` are counted over the members that side still sees. Set a minimum cluster size
(`WithDistMinClusterSize`, `HYPERCACHE_MIN_CLUSTER_SIZE`, `cluster.minClusterSize` in the chart) to a
majority of the cluster's intended size, 2 of 3 or 3 of 5, and run an odd number of nodes. A node that sees
fewer members stops serving: writes return `ErrClusterTooSmall`, reads miss, the server answers 503 with the
code `CLUSTER_TOO_SMALL` and fails `/readyz`. At most one side of a partition can be large enough, so only
that side carries on. `dist.refused.cluster_too_small` counts the operations refused. The cost is
availability: a cluster that loses more nodes than it can spare stops serving.

## Failure mode — hint queue overflow

**Symptom.** A peer is unreachable for a long time. Every replicated write to that peer turns into a queued
hint. Eventually the queue hits `WithDistHintMaxPerNode` or `WithDistHintMaxBytes` and new hints get dropped.

**Detection.** `dist.hinted.bytes` (gauge) climbs steadily. `dist.hinted.global_dropped` increments when caps
are exceeded. `dist.hinted.dropped` (a different metric — replay errors) also rises if the peer is reachable
but rejecting writes (auth, schema mismatch).

**Resolution.**

1. Restore the unreachable peer; the replay loop drains automatically (`dist.hinted.replayed` rises).
1. If the peer is permanently gone, remove it from membership (`DistMemory.RemovePeer(addr)`); queued hints
   expire on the `WithDistHintTTL` timer.
1. If hints are dropping faster than they replay, raise `WithDistHintMaxPerNode` / `WithDistHintMaxBytes` —
   but understand that the cap exists to bound process memory under sustained failure. Raising it without
   fixing the underlying peer just delays the bound.

**Phase B note.** Migration failures during rebalance now also funnel through the hint queue (Phase B.2). A
surge in `dist.hinted.queued` during a rolling deploy is expected; it should drain as the new node becomes
reachable.

## Failure mode — rebalance under load

**Symptom.** A change of membership moves keys. The nodes that lost ownership of a key hand it to its new
primary, and after a node left or died the remaining owners send its keys to the members that take its place.
(A node that joins pulls its own share; see [distributed.md](distributed.md#rebalancing).) Under sustained
write load the hand-over saturates and `dist.rebalance.throttle` increments — batches queue behind the
configured concurrency cap.

**Detection.** `dist.rebalance.last_ns` (gauge — duration of the last pass) climbs. `dist.rebalance.throttle`
(counter) increments when the concurrency limit blocks a batch dispatch. `dist.rebalance.batches` should still
climb steadily. `dist.rebalance.replica_diff_throttle` counts the passes cut short by
`WithDistReplicaDiffMaxPerTick`, the limit on keys sent per tick to members that gained them.

**Resolution.**

1. Raise `WithDistRebalanceMaxConcurrent` (default 1) if CPU and network headroom allow.
1. Lower `WithDistRebalanceBatchSize` (default 64) so individual batches finish faster and concurrency slots
   cycle more often — counter-intuitively, smaller batches sometimes throughput-win.
1. Pause writes (drain a subset of clients via your LB) until the scan finishes. The dist backend has no
   built-in write-throttling — that's the application's job.

**Phase C note.** Drain (`POST /dist/drain`) does _not_ trigger an expedited rebalance today; the next
scheduled `WithDistRebalanceInterval` tick does the work. If you need to force a faster ownership transfer,
call `Stop` after Drain to cancel in-flight work and let restart-time rebalance handle migration.

## Failure mode — replica loss

**Symptom.** A replica node dies hard (kernel panic, hardware failure). Its keys still have other replicas
(when `replication >= 2`), but until membership notices, writes try to fan out to it and silently retry via
the hint queue.

**Detection.** `dist.heartbeat.failure` increments steadily for the lost peer. After `WithDistHeartbeat`'s
`deadAfter` window, the peer is declared dead (`dist.nodes.dead` increments) and ring lookups stop
including it. It stays listed as `dead` in `/cluster/members` for a while, then it is forgotten
(`dist.nodes.removed` increments).

**Resolution.**

1. Wait for the heartbeat to detect the dead peer. With default timing, this is on the order of seconds.
1. Spin up a replacement node with the same membership (or let gossip discover it).
1. The new node pulls the keys it now owns from the surviving replicas before it reports ready
   (`/readyz`), and anti-entropy keeps reconciling afterwards.

**Indirect probes.** `WithDistIndirectProbes(k, timeout)` filters caller-side network blips that would
otherwise mark a healthy peer suspect. `dist.heartbeat.indirect_probe.refuted` rising indicates indirect
probes are saving you from spurious flapping; rising `dist.heartbeat.indirect_probe.failure` indicates the
peer is genuinely unreachable from multiple vantage points.

## Tuning — read-repair batching

Quorum reads (`ConsistencyQuorum` / `ConsistencyAll`) issue best-effort read-repair to every owner of the
chosen item — one `ForwardSet` per owner per read. Under read-heavy workloads on hot keys with stale replicas,
this fan-out becomes the dominant network cost on the dist transport.

`backend.WithDistReadRepairBatch(interval, maxBatchSize)` opts into async coalescing: repairs are queued by
destination peer + key (last-write-wins by `(version, origin)`) and dispatched by a background flusher on the
configured interval or when a per-peer batch hits `maxBatchSize`. Concurrent reads of the same hot key
produce one repair through the queue, not N.

```go
dm, _ := backend.NewDistMemory(ctx,
    backend.WithDistReadConsistency(backend.ConsistencyQuorum),
    backend.WithDistReadRepairBatch(100*time.Millisecond, 64),
)
```

**Trade-off.** Batched mode introduces a divergence window of up to `interval` where a stale replica stays
stale. Merkle anti-entropy (`WithDistMerkleAutoSync`) is the safety net for any repair the queue drops on
crash exit; clean shutdown drains the queue inside `Stop()`. Disabled by default — the existing synchronous
read-repair path is preserved when the option is not set.

**Detection.** Two new metrics quantify the amortisation:

- `dist.read_repair.batched` — repairs dispatched via the queue's flusher (one bump per actual `ForwardSet`).
- `dist.read_repair.coalesced` — repairs short-circuited because a same-version-or-higher entry was already
  queued for the same `(peer, key)`. Every concurrent same-key read past the first bumps this.

The aggregate `dist.read_repair` counter still bumps per repair attempt (sync dispatch or enqueue). Operators
read `dist.read_repair.batched / dist.read_repair` for the fraction routed through the queue, and
`dist.read_repair.coalesced` as the saved-wire-call counter.

**When to enable.** High read-amplification with stable hot keys; the typical pattern is a partitioned
workload where a small set of keys takes the majority of reads and one of the owners drops out briefly. Not
useful for write-heavy paths (which don't go through read-repair) or for workloads with a flat key
distribution (the coalescer has little to collapse).

## Operational tasks

### Drain a node

The drain route is on the peer port and takes the peer credential. The server binary also drains by itself
when it receives `SIGTERM`.

```sh
curl -X POST -H "Authorization: Bearer $HYPERCACHE_DIST_TOKEN" http://node-A:7946/dist/drain
```

After drain:

- `GET /readyz` on the client API returns 503, as does `GET /health` on the peer port; load balancers and
  readiness probes should stop routing. `GET /healthz` keeps returning 200: the process is alive.
- New `Set`/`Remove` calls return `sentinel.ErrDraining` (HTTP 503 with code `DRAINING` on the client API).
- `Get` continues to serve until the process exits.
- Peers keep seeing the node as alive: `GET /internal/ping` answers through a drain.

Drain is one-way. Restart the process to clear it.

### Remove a node for good

A drain prepares a restart. To take a node out of the cluster permanently, decommission it on its management
port, wait for the answer, then stop it:

```sh
curl -X POST 'http://node-E:8081/cluster/decommission?timeout=5m'
# {"decommissioned":true,"members":4,"informed":4,"handed_over":18231}
```

The node tells every member it is leaving and hands its keys to their new owners before it answers. The
members take it off their rings at once: no dead timeout, no `dist.heartbeat` alarm, and `dist.members.left`
goes up instead of `dist.members.dead`.

- 200: done. Stop the node and remove it from the other nodes' seed lists.
- 409: it is the only node. Nothing changed.
- 503: the time ran out with keys still to deliver (`handed_over` says how far it got). The node has left and
  keeps what it could not deliver; run the same call again.

Remove one node at a time. On Kubernetes a StatefulSet scales down from the highest ordinal, so decommission
that pod first (see the [chart guide](helm.md#scaling-down)).

### Inspect cluster state

```sh
# Membership as this node sees it, dead and departed members included (management port).
curl http://node-A:8081/cluster/members

# The same for clients: members, their API URLs and the ring parameters (client API).
curl http://node-A:8080/v1/cluster/topology

# Keys across the cluster, deduplicated and paged (client API).
curl 'http://node-A:8080/v1/cache/keys?q=user:*&limit=100'
# ... pass next_cursor back as cursor= until it comes back empty. Each request costs every node one scan of
# its keys and one page on the wire, however many keys match.
```

### Force anti-entropy sync

```go
// Pull missing keys from peer "node-B" onto this node.
err := dm.SyncWith(ctx, "node-B")
```

`WithDistMerkleAutoSync(interval)` runs this on a timer; manual calls are useful for debugging.

## Chaos hooks (resilience testing)

The dist backend exposes fault-injection hooks via the `Chaos` type
and `WithDistChaos` option. **Tests only** — there's no production
safety net; pointing a live cluster at a Chaos with `DropRate=1.0`
will drop every transport call.

What's covered today:

- **Drop**: with configurable probability, return `ErrChaosDrop`
  instead of forwarding the call. Useful for "what if the peer's
  down for N seconds?" scenarios — the hint queue should absorb
  the drops and replay them once chaos is disabled.
- **Latency**: with configurable probability, sleep before
  forwarding. Useful for "what if the peer's slow?" — exercises
  the timeout + retry surface.

What's deliberately out of scope for v1:

- Per-peer partition simulation (block a specific peer ID).
  Tracked as a follow-up; the current hooks treat every peer
  uniformly. Workaround: spin a third node, configure chaos on
  it only, and observe what happens when "node N misbehaves".

### Usage

```go
import "github.com/hyp3rd/hypercache/pkg/backend"

chaos := backend.NewChaos()

bm, _ := backend.NewDistMemory(ctx,
    backend.WithDistNode("A", addr),
    backend.WithDistChaos(chaos),
    // ... other options ...
)

// Mid-test: enable 50% drops + 10ms latency on every call.
chaos.SetDropRate(0.5)
chaos.SetLatency(10*time.Millisecond, 1.0)

// ... drive the cluster, observe behavior ...

// Heal: turn faults off.
chaos.SetDropRate(0)

// Verify the chaos counters fired AND the cluster recovered.
metrics := bm.(*backend.DistMemory).Metrics()
fmt.Println("drops:", metrics.ChaosDrops)
fmt.Println("hint replays after heal:", metrics.HintedReplayed)
```

### Metrics

- `dist.chaos.drops` (counter) — calls dropped since construction.
- `dist.chaos.latencies` (counter) — calls that had latency injected.

Both stay at zero when chaos isn't configured (the wrapper isn't
installed at all — `WithDistChaos` is opt-in).

### What this gives you

The rebalance flake we caught manually in May 2026
(`TestDistRebalanceThrottle` failing under `-shuffle` due to a
transient quorum miss) is exactly the class of bug the chaos hooks
exist to surface. Wire chaos at 5-10% drop rate against the test
suite, run under `-race`, and the timing-sensitive paths surface
deterministically rather than as 1-in-50 CI flakes.

See [`pkg/backend/dist_chaos_test.go`](../pkg/backend/dist_chaos_test.go)
and [`tests/integration/dist_chaos_test.go`](../tests/integration/dist_chaos_test.go)
for runnable examples.

## Capacity planning notes

- Each shard mutex is independent — write throughput scales with shard count up to CPU saturation.
- Hint queue memory is approximately `HintedBytes` + 64 bytes of bookkeeping per queued hint. Cap via
  `WithDistHintMaxBytes` to bound total process memory under partition.
- An anti-entropy tree has a fixed number of leaves (`WithDistMerkleLeaves`, default 4096, 8 bytes each)
  whatever the number of keys. It is built on demand for one peer at a time and not kept: about 9 ms per
  100k keys.
- Replication factor 3 with quorum reads/writes tolerates 1 failure; raise to 5 for tolerating 2 failures, at
  5× the storage cost.

## Where things are

| Concern             | File                                                                        |
| ------------------- | --------------------------------------------------------------------------- |
| Public surface      | [pkg/backend/dist_memory.go](../pkg/backend/dist_memory.go)                 |
| Transport interface | [pkg/backend/dist_transport.go](../pkg/backend/dist_transport.go)           |
| HTTP transport      | [pkg/backend/dist_http_transport.go](../pkg/backend/dist_http_transport.go) |
| HTTP server         | [pkg/backend/dist_http_server.go](../pkg/backend/dist_http_server.go)       |
| Membership / ring   | [internal/cluster/](../internal/cluster)                                    |
