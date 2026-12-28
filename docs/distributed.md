# Distributed Backend (DistMemory) Deep Dive

This document captures the current state, design, limitations, and roadmap deltas for the experimental in‑process distributed backend `DistMemory`.

## High-Level Goals

Provide a feature playground to iterate on ownership, replication, consistency, and anti‑entropy mechanics before committing to a production multi‑process implementation (real gossip + RPC + resilience). The emphasis is on correctness observability and incremental layering.

## Implemented Capabilities

- Consistent hashing ring with virtual nodes (configurable replication factor).
- Versioning: every write and delete carries a `(version, origin)` stamp. The version comes from a hybrid
  logical clock on the coordinating node (wall-clock microseconds, never repeated, advanced past every version
  seen from a peer); on equal versions the lower origin wins. Replicas apply both writes and deletes
  last-write-wins on that stamp, so re-delivery and reordering are harmless.
- Read/Write consistency levels: ONE, QUORUM, ALL (quorum math: floor(R/2)+1). Deletes honor the write level.
- Coordination: any node coordinates a write or delete. It applies locally when it owns the key and sends to
  the other owners in parallel; there is no forwarding hop through the primary.
- Write acknowledgements with failure accounting. A node that does not own a key refuses it (`ErrNotOwner`)
  instead of acknowledging; a write that misses its consistency level stays applied where it landed and is
  still hinted to the owners that missed it.
- Read repair: a QUORUM/ALL read counts the owners that answered (item, tombstone or clean miss), takes the
  newest state among the answers, and repairs only the owners that answered with something older.
- Hinted handoff with TTL, replay interval, per-node & global caps (count + bytes) + lifecycle metrics.
- Tombstones (versioned delete intents) with TTL + compaction and anti‑resurrection semantics.
- Merkle tree anti‑entropy (build, diff, pull) + metrics (fetch/build/diff nanos, pulled keys).
- Periodic auto Merkle sync with optional peer cap per tick.
- Heartbeat-based failure detection (alive→suspect→dead, prune) + metrics.
- Lightweight in-process gossip snapshot exchange (non-authoritative, best-effort convergence of membership records).
- Rebalancing (primary-change & full ownership loss migrations) with batching, concurrency cap, throttle metric, replica-only diff pushes, and grace-based shedding of keys no longer owned.
- Latency histograms for Get/Set/Remove (ns buckets) exposed via `LatencyHistograms()`.
- Management endpoints: owners, metrics, membership snapshot, ring dump, Merkle tree, key enumeration (debug), tombstone metrics.
- HTTP JSON transport abstraction (`DistHTTPTransport`) + in-process transport for tests.

## Metrics Overview (Key Subsets)

- Forwarding: `ForwardGet`, `ForwardSet`, `ForwardRemove`.
- Replication & Consistency: `WriteAttempts`, `WriteAcks`, `WriteQuorumFailures`, `ReadPrimaryPromote`.
- Repairs & Versioning: `ReadRepair`, `VersionConflicts`, `VersionTieBreaks`.
- Hinted Handoff: `HintedQueued`, `HintedReplayed`, `HintedExpired`, `HintedDropped`, `HintedGlobalDropped`, `HintedBytes`.
- Merkle: `MerkleSyncs`, `MerkleKeysPulled`, `MerkleBuildNanos`, `MerkleDiffNanos`, `MerkleFetchNanos`, `AutoSyncLoops`.
- Tombstones: `TombstonesActive`, `TombstonesPurged`.
- Rebalancing: `RebalancedKeys`, `RebalancedPrimary`, `RebalanceBatches`, `RebalanceThrottle`, `RebalanceLastNanos`, `RebalancedReplicaDiff`, `RebalanceReplicaDiffThrottle`.
- Membership State Snapshot: `MembershipVersion`, `MembersAlive`, `MembersSuspect`, `MembersDead`.

## Rebalancing Details

Current migration / replication triggers:

1. Node lost all ownership (no longer primary nor replica) for key (record timestamp for shedding).
1. Node was previously the recorded primary and current primary changed (increments `RebalancedPrimary`).
1. New replicas added while we remain primary (replica diff replication, per-tick capped).
1. Grace-elapsed keys we no longer own are deleted locally (shedding) if `WithDistRemovalGrace` set.

Limitations:

- No retry queue: migration is best-effort fire-and-forget (forward failures silent).
- Full shard scan every interval (O(N) per tick); future work: incremental token / cursor scanning.
- Shedding performs local deletion only (no tombstones emitted); late routed reads may rely on anti-entropy for convergence.

Configuration knobs:

- `WithDistRebalanceInterval(d)` – scan period.
- `WithDistRebalanceBatchSize(n)` – max keys per batch.
- `WithDistRebalanceMaxConcurrent(n)` – concurrent batch goroutines (bounded via semaphore).
- `WithDistReplicaDiffMaxPerTick(n)` – cap replica-only diff replications per tick (0 = unlimited).
- `WithDistRemovalGrace(d)` – grace before local deletion of keys we no longer own (0 disables shedding).

## Tombstones & Delete Semantics

- A delete is a versioned write: the coordinator stamps it from the same clock as item writes, sends it to
  every owner, queues a hint for owners it could not reach, and applies the write-consistency level.
- A replica records the tombstone only if its stamp is newer than what it holds, and removes the item only if
  the delete is newer than the item. A write newer than the tombstone clears it, so a deleted key can be
  re-created.
- Reads, hint replay, read repair, rebalance and anti-entropy all go through the same comparison, so none of
  them can bring back a key with a write older than its delete.
- Anti-entropy propagates a delete only on the evidence of a tombstone. A peer that simply does not hold a key
  — it restarted, missed the write, or is not an owner — never causes a local delete.
- Tombstones are retained for 10 minutes by default and swept every minute (`WithDistTombstoneTTL`,
  `WithDistTombstoneSweep`); the retention is never shorter than twice the hint TTL. A replica that stays
  unreachable for longer than the retention can still reintroduce a deleted key when it returns.
- TTL expiry is not a delete: each replica drops the item when the absolute deadline carried with it passes,
  leaving no tombstone and sending nothing to other nodes.

## Hinted Handoff

- Enqueue when a replica write or delete fails for any reason (unreachable peer, timeout, refusal).
- One hint per (node, key), holding the newest write; capped per node by `WithDistHintMaxPerNode` and globally
  via `WithDistHintMaxTotal` & `WithDistHintMaxBytes` (approximate size). At a cap the incoming hint is dropped.
- The replay loop delivers outside the queue lock and stops retrying a node after its first failure in a pass;
  outcomes increment replay, expired, dropped, or global dropped metrics.
- Test-only helpers gated behind `//go:build test` tag allow forced replay & queue inspection.

## Anti-Entropy (Merkle)

- Tree built over key+version (tombstones included) chunked by `WithDistMerkleChunkSize`.
- Diff identifies differing leaf indexes; missing remote-only keys enumerated via in-process introspection or `/internal/keys` fallback (capped by `WithDistListKeysCap`).
- Remote items and tombstones are adopted when their stamp is newer than the local state. Equal roots end the
  sync without listing keys.
- Future: incremental scheduling (adaptive intervals based on recent diffs), deletion reconciliation matrix tests, rolling hash fast-path.

## Failure Detection & Membership

- Heartbeat loop probes peers (optionally sampling via `WithDistHeartbeatSample`).
- Timeouts mark nodes suspect, then dead; dead nodes pruned from membership map (ring rebuild via membership internals).
- Gossip loop periodically exchanges snapshots with one random peer (in-process transport only) to spread membership state.
- Lacks: full SWIM-style dissemination, incarnation conflict resolution rules, indirect probes, suspicion suppression.

## Latency Histograms

- Internal fixed-width ns buckets (implementation detail subject to change) per operation: get, set, remove.
- Snapshot via `LatencyHistograms()` returns a Go map of bucket counts (`map[string][]uint64`).
- Not yet exposed via external metrics exporter / OpenTelemetry.

## Limitations Summary

- Single process simulation (even HTTP transport resolves in-process in current tests).
- No persistent storage or WAL.
- No network partitions / latency injection (future chaos tooling).
- No tracing spans for distributed operations.
- Compression unsupported.
- Migration & repair actions are fire-and-forget (no retry backoff queues).
- Migration retry queue absent.

## Security

The `hypercache-server` binary supports three auth surfaces and TLS
on every listener:

- **Client API** (port 8080): bearer-token + mTLS via the
  [`pkg/httpauth/`](https://github.com/hyp3rd/hypercache/blob/main/pkg/httpauth)
  package. Multi-token configs with per-identity scopes
  (Read/Write/Admin) load from `HYPERCACHE_AUTH_CONFIG` (YAML);
  the legacy `HYPERCACHE_AUTH_TOKEN` env var still works as a
  one-token shortcut. mTLS is enabled with
  `HYPERCACHE_API_TLS_CERT`/`KEY`/`CLIENT_CA`; the verified peer
  cert's Subject CN maps to a configured `CertIdentity`.
- **Dist transport** (port 7946): symmetric peer auth via
  `DistHTTPAuth{Token, ServerVerify, ClientSign}` with
  constant-time compare. Reads `HYPERCACHE_AUTH_TOKEN` for the
  shared peer token. TLS via `DistHTTPLimits.TLSConfig`.
- **Management HTTP** (port 8081): operator-supplied auth via
  `WithMgmtAuth(func(fiber.Ctx) error)` — unauthenticated by
  default. Unifying it with `pkg/httpauth/` is deferred to a
  future round.

## Near-Term Roadmap Deltas

1. Migration retry queue + success/failure counters.
1. Incremental / adaptive Merkle scheduling (skip if repeated clean cycles).
1. Tracing spans (OpenTelemetry) for Set/Get/Repair/Merkle/Rebalance/HintReplay.
1. Enhanced failure detector (indirect probes, exponential backoff, state gossip).
1. Client SDK (direct owner routing; bypass proxy hop).
1. Chaos hooks (latency, drop %, partition segments) for test harness.

## Design Trade-offs

- Simplicity over perfect consistency: one hybrid-clock version plus an origin tie-break gives every replica
  the same deterministic winner without vector clocks. Concurrent writes to one key are resolved by that order,
  not merged, and the order follows wall clocks: nodes are expected to run NTP.
- Full-shard scans for rebalance are acceptable for moderate key counts; complexity postponed until ownership change frequency justified.
- Fire-and-forget migrations & repairs minimize tail latency but lack durability; acceptable while experimenting with correctness semantics.

## Contributing Guidance

When extending DistMemory:

- Favor introducing metrics before complex logic (observability first).
- Keep value-copy semantics for iteration snapshots to avoid pointer races.
- Guard new shared maps with RWMutex (pattern used for originalPrimary).
- Maintain test-only helpers behind build tags.
- Update `distributed.md`, `ROADMAP.md`, and README progress tables within the same PR.

---

DistMemory is intentionally experimental; treat its interfaces as unstable until promoted out of the feature branch.
