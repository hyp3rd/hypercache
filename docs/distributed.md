# Distributed backend (DistMemory)

`DistMemory` is the distributed in-memory backend: one instance per node, keys placed on a consistent-hash
ring and kept on several nodes. This page describes how it behaves and why, for people operating a cluster or
changing the code. For deployment see [server.md](server.md) and [helm.md](helm.md); for failure handling see
[operations.md](operations.md).

## At a glance

- **Placement.** A consistent-hash ring with virtual nodes decides the owners of each key: one primary and
  `replication - 1` replicas.
- **Writes and deletes.** Any node coordinates. It stamps the operation, applies it locally if it is an owner,
  and sends it to the other owners in parallel. Replicas keep the newest stamp (last write wins).
- **Reads.** `ONE` answers from one owner; `QUORUM` and `ALL` ask several, return the newest answer and repair
  the owners that were behind.
- **Repair.** Hinted handoff covers short outages, anti-entropy covers everything else, and a node that
  starts pulls its data from its peers before it reports ready.
- **Membership.** Nodes find each other from seeds, watch each other with probes, and spread what they learn
  by gossip.
- **Capacity.** Each node can bound how many items it holds and evicts to stay within the bound.

## Versions and ordering

Every write and delete carries a `(version, origin)` stamp. The version comes from a hybrid logical clock on
the coordinating node: wall-clock microseconds, never repeated, advanced past every version seen from a peer.
On equal versions the lower origin wins. Replicas apply both writes and deletes last-write-wins on that stamp,
so a re-delivered or reordered message is harmless.

Concurrent writes to one key are ordered, not merged, and the order follows wall clocks: run NTP on every node.
Two operations on one key that are sent through different nodes, closer together than the clocks of those
nodes are apart, can be ordered the wrong way round: a write or a delete sent through the node whose clock is
behind is acknowledged and loses to the copy it was meant to replace. A node knows the version of a copy only
when it holds one.

## Consistency levels

`ONE`, `QUORUM` (`floor(n/2)+1`) and `ALL` apply to reads and to writes; deletes use the write level. A node
that does not own a key refuses it with `ErrNotOwner` instead of acknowledging something it did not keep. A
write that misses its level returns `ErrQuorumFailed`; the server answers it with 503 and the code
`QUORUM_FAILED`. It is not undone: it stays applied where it landed and is still hinted to the owners that
missed it, so it may yet become visible everywhere. Sending it again is safe.

A read at `ONE` is answered by one owner. When the node serving it owns the key and has caught up with its
peers, that owner is the node itself, hit or miss, with no call to another node. A node that does not own the
key, or is still pulling its data after a start, asks the owners in turn. `ONE` can therefore miss a write an
owner has not received yet; use `QUORUM` for reads that must see every acknowledged write.

A read at `QUORUM` or `ALL` counts the owners that answered, whether with an item, a tombstone or a clean
miss. The node serving the read answers first when it is an owner, because that costs no round trip; the
other owners follow in ring order until the level is reached. The newest answer is returned and the owners
that answered with something older are repaired.

A node that is still pulling its data after a start does not answer for a consistency level, neither as the
node serving the read nor when a peer asks it. It has forgotten the writes it acknowledged before it
restarted, and counting it would let a quorum form without any node that still holds them. The read goes to
the other owners instead; when they cannot reach the level without the restarting node, the read reports a
miss until that node is ready.

The level is counted over the owners the ring currently names. A node cut off from its peers declares them
dead after the dead timeout and takes them off its ring; from then on every level, `ALL` included, is counted
over the members it still sees. Both sides of a partition therefore accept writes for the same key, and a
side that missed a delete keeps serving the deleted value. When the partition heals the newer stamp wins on
every owner. This favors availability, which is the usual choice for a cache.

`WithDistMinClusterSize(n)` favors consistency instead. A node whose ring names fewer than `n` members,
itself included, stops coordinating: it refuses writes and deletes with `ErrClusterTooSmall`, applying
nothing, and answers reads as misses, because what it holds may have been replaced on the other side. Set
`n` to a majority of the cluster's intended size, 2 of 3 or 3 of 5: at most one side of a partition can be
that large. Three things to know:

- The check covers what a node coordinates. A node below its minimum still applies the writes and answers
  the reads that a peer coordinates, since that peer counted members for itself.
- It takes effect once the node has declared its unreachable peers dead. Until then the ring names everyone
  and the levels are counted over the full set of owners, so a write succeeds where a majority of the key's
  owners can be reached and fails with `ErrQuorumFailed` elsewhere.
- A node that has just started sees only itself, so a cluster with a minimum serves nothing until that many
  members are up.

`DistMemory.ClusterTooSmall` reports the state; the server turns it into 503 answers with the code
`CLUSTER_TOO_SMALL` and a failing `/readyz`.

## Membership

Each node keeps its own view of the cluster: every member it knows, with a state and an incarnation.

| State | Meaning | On the ring |
| --- | --- | --- |
| `alive` | answering | yes |
| `suspect` | failed recent probes; being checked | yes |
| `dead` | declared gone by the failure detector; remembered for a while | no |
| `left` | decommissioned: it announced its own departure; remembered for a while | no |

Claims about a member are ordered by incarnation first, state second (`alive` < `suspect` < `dead` <
`left`). Only the member itself raises its incarnation, to contradict a suspicion or a death notice about
itself, or to announce that it leaves. Everybody else repeats the incarnation they last heard. Whatever order
claims arrive in, every node therefore settles on the same record.

### Seeds and joining

`WithDistSeeds` (the server's `HYPERCACHE_SEEDS`) lists where to find the cluster. An entry is either
`id@host:port` or a bare `host:port`.

- With an ID the member is assumed present from the start, so a cluster whose configuration lists every node
  has a complete ring from its first operation.
- With a bare address the node listening there is asked who it is. No member is invented for it.

A starting node contacts every seed once before it serves. Afterwards it keeps contacting, with a growing
delay, any seed it is not in touch with. That is how a node finds a seed that started later, and how a node
that lost sight of the cluster finds it again.

### Failure detection

Every heartbeat interval a node probes the other members, concurrently, each with a timeout. A member's state
changes only on evidence from a probe that was just sent:

- An `alive` member that fails its probe, and every indirect probe through other members, becomes `suspect`
  once it has been silent for the suspect timeout.
- A `suspect` member that keeps failing becomes `dead` when the suspicion has stood for the rest of the dead
  timeout.
- A member that answers while under suspicion is told about the suspicion immediately; it raises its
  incarnation and the suspicion is replaced everywhere.

Nothing is concluded from the time since a member was last seen unless a probe to it has just failed, so
heartbeat sampling or a late tick cannot get a healthy member removed. A peer's report that a member is dead
is treated as a suspicion and checked the same way: a node does not drop a member it can still reach.

Probes use `GET /internal/ping`, which names the node that answered. A different node at the same address (a
restart under another ID) fails the probe. The route answers while the node drains: draining is not dying.

### Dead members and partitions

A dead member stays in the view, off the ring, for `WithDistDeadMemberRetention` (default: ten times the dead
timeout, at least a minute). While it is remembered, a stale claim that it is alive is rejected. The member
itself can always return, by announcing a higher incarnation.

Every node forgets a dead member at the same moment: a death notice carries its age, nodes that saw the same
death keep the earliest date, and a node that holds no record of a member does not learn a death in the last
tenth of its retention, so a member is not handed back and forth between nodes that are about to forget it.

Each tick a node also contacts one dead member. After a partition both sides hold the other dead; this
contact is what lets them meet again. The returning member sees the death notice, contradicts it, and
rejoins.

### Gossip

With `WithDistGossipInterval` a node exchanges views with one random member per tick: it sends the members it
knows and receives the members the other knows. The exchange carries each member's client API URL
(`WithDistAPIURL`), so any node can tell a client where every other node serves.

## Hinted handoff

When an owner cannot be reached for a write or delete, the coordinator queues a hint for it and retries on
the replay interval until the hint TTL passes.

- One hint per (node, key), holding the newest write.
- Capped per node (`WithDistHintMaxPerNode`) and globally (`WithDistHintMaxTotal`, `WithDistHintMaxBytes`);
  at a cap the incoming hint is dropped and counted.
- Replay delivers outside the queue lock and stops retrying a node after its first failure in a pass.

## Anti-entropy

Anti-entropy reconciles two nodes over the keys both own. `SyncWith(peer)` runs one round;
`WithDistMerkleAutoSync` runs rounds with every peer on a timer (`WithDistMerkleAutoSyncPeers` limits how many
per tick, in rotation).

1. Each side summarizes the shared keys in a tree: the key space is cut into equal slices by key hash
   (`WithDistMerkleLeaves`, default 4096), and each leaf combines the keys of one slice with the stamp of
   their latest write or delete.
1. Leaves that differ are compared key by key, a few leaves at a time.
1. Each side takes whatever the other holds newer, deletes included. Items move in batches bounded in count
   and bytes.

Two nodes in sync exchange one tree and stop, so the cost of a round follows what differs, not what is
stored. One changed key changes one leaf.

A delete is propagated only on the evidence of a tombstone. A peer that simply does not hold a key never
causes a local delete.

## Starting and restarting a node

A node that starts with peers pulls the data it shares with each of them before it reports ready
(`DistMemory.Ready()`, the server's `/readyz`). It accepts writes in the meantime and serves reads by asking
its peers; what it holds does not count toward `QUORUM` or `ALL` until it is ready (see
[Consistency levels](#consistency-levels)).

- An orchestrator that waits for readiness before restarting the next node never takes down the copies a
  restarted node has yet to recover. A rolling restart keeps the data when `replication` is 2 or more.
- Peers that have never answered (seeds of a cluster that is itself starting) are tried once and not waited
  for, so the first nodes of a new cluster are ready at once.
- `WithDistHydrationTimeout` (default 30 s) bounds the wait for peers that should be up.
  `WithDistHydration(false)` starts a node empty on purpose.

## Listing keys

`ListKeysAfter(ctx, pattern, after, limit)` returns one page of the cluster's keys: those that match the
pattern and sort after `after`, at most `limit`, in key order, each once however many nodes own it. Pass the
last key of a page to read the next; `Truncated` says whether there is one. The server serves it as
`GET /v1/cache/keys`, with the last key wrapped in an opaque cursor.

The keys live in hash maps, so no node holds them in order. Every member is asked for its own first page
after the cursor, which it finds in one scan of its keys while keeping only a page in memory, and the pages
are merged: the first `limit` keys of the cluster are among the first `limit` keys of each node. A page
therefore costs each node one scan and one page on the wire, however many keys match. On three nodes holding
the same 100,000 keys a page of 100 takes 7.5 ms and 21 KB; merging every node's full key set, as before,
took 13.5 ms and 32 MB for the same page.

Because the cursor is a key and not a position, keys written or deleted between two pages do not make the
listing skip or repeat a key that stays. `Total` is the number of matching keys in the cluster: each node
counts the ones it is the primary owner of, and the counts are added. A member that does not answer is named
in `PartialNodes`; a node of an earlier version does not serve the page route and is reported the same way.

`ListKeys(ctx, pattern, max)` remains for callers that want the first `max` keys in one call; it reads pages.

## Clearing the cache

`Clear` empties the cache on every node, not on the node it is called on. A node that only dropped its own
copies would look, to its peers, like a replica that fell behind, and anti-entropy, hints and read repair
would bring everything back. Telling every node to drop its copies is not enough either: a node that could
not be reached would keep everything and hand it back.

A clear is therefore recorded the way a write is, as a version. `Clear` takes the next version from the
node's clock; that version is the clear mark, and every write and delete up to it is gone:

- a node that adopts a mark drops the items and tombstones it holds up to it, and the hints it had queued
  for them;
- from then on it treats a write or a delete up to the mark as stale, whoever offers it;
- marks only grow, and two nodes that reconcile exchange theirs before they compare what they hold, so a
  node that missed a clear learns of it before it can hand anything back.

The mark has to be past every write made before the clear, and a write gets its version from the clock of
the node that coordinated it. That clock can be ahead of the clock of the node that clears: machines disagree
about the time, and a node that issues versions faster than one a microsecond runs ahead of it. So every
member answers a clear with how far its own clock has run. When one is past the mark, it holds writes the
mark does not cover: the mark is raised to that clock and every member is told again. A clear takes one call
to each member when the clocks agree and two when they do not.

When `Clear` returns, the node and every member it could reach have dropped what they held, whatever clock
the writes were made by. A member that could not be reached catches up at its next reconciliation
(`WithDistMerkleAutoSync`, 30 s on the server); with anti-entropy off it keeps its copies, and serves them,
until it is restarted. Its clock is not known to the clear either: what it wrote with a clock ahead of every
node that was reached counts as written after the clear, and stays. A write made after the clear carries a
higher version and is kept. A write made on another node while the clear is under way lands on one side of
the mark or the other, like any two operations ordered by version.

`Clear` is a write: a draining node refuses it with `ErrDraining`, a node below its minimum cluster size
with `ErrClusterTooSmall`. The server exposes it as `POST /clear` on the management port.

## Decommissioning a node

Stopping a node leaves its place on the ring to the failure detector: the peers notice the silence, wait
out the dead timeout, and re-create its copies from the replicas that remain. What only that node held is
lost. `DistMemory.Decommission` (the server's `POST /cluster/decommission` on the management port) is for a
node that will not come back:

1. The node drains: it refuses the writes clients send it.
1. It raises its own incarnation and declares itself `left`. Its own ring no longer names it.
1. Its shards stop taking new items. A write that passed the ownership check a moment earlier either lands
   before its shard closes, and is found by the hand-over, or is refused and not acknowledged; nothing can be
   stored behind the hand-over.
1. It tells every member directly. A departure is the member's own word, so the members take it as said,
   where a death notice from a third party is first checked as a suspicion. They rebuild their rings at once.
1. It delivers its pending hints, then hands every key it holds to the key's new primary, which passes it on
   to its replicas. A key is released only once the primary confirmed it, and the receivers keep the newer of
   what they hold and what they are handed.

The call returns when no key is left, or with an error when its context ends first; the undelivered keys are
then still on the node and calling again resumes. A member that could not be told refuses the keys as not
its own until gossip reaches it, so the hand-over tells it again between rounds.

The record of a member that left is kept and forgotten like a dead member's, and guards against stale alive
claims the same way. The node does not contradict its own departure, so it stays out while it runs; started
again under the same ID it announces a higher incarnation and rejoins. `MembersLeft` counts the records
held; `NodesDead` does not move, since nothing failed.

Reads at `ONE` served by the leaving node itself can return a value that was replaced on the new owners
after the node left, until that key has been handed over. Clients that follow `/readyz` or the topology
route have moved away by then.

A node of an earlier version does not know the `left` state and ignores the announcement. It notices the
departure through its failure detector instead, and takes the keys once it has.

## Capacity and eviction

`WithDistCapacity(n)` bounds the items a node holds, primaries and replicas together. A node over its bound
evicts the least recently used of a few sampled items.

Evicting is not deleting: no tombstone is recorded, and the key can be written again at once. The other
owners of an evicted key are told, in batches, and drop their copies too. Replicas therefore stay aligned and
anti-entropy has nothing to put back. An owner that misses the notice keeps a valid item a little longer.

Recency follows writes on every owner, and reads on the node that served them.

## Rebalancing

A node remembers the ring it last brought its keys in line with. When the ring has been rebuilt it compares
the two, which gives the stretches of the hash space whose owners changed. Keys outside those stretches are
not looked at, and a rebuild that changed no owner, such as a member that was suspected and is alive again,
costs no walk over the keys at all. Nothing is recorded per key.

For a stretch a node was an owner of:

- **It is no longer an owner.** Every key it holds there is handed to the key's primary, which passes it to
  its replicas. The local copy is released once the primary confirmed it, at once or after
  `WithDistRemovalGrace`.
- **It still is, and other members became owners.** One node sends them the keys: the first of the old owners
  that is still on the ring. Every node works that out the same way, so a key reaches a new owner once. The
  sends go in batches, at most `WithDistReplicaDiffMaxPerTick` keys per tick.
- **The new owner has just joined.** A joining node pulls its share itself while it starts (see
  [Starting and restarting a node](#starting-and-restarting-a-node)), so it is sent nothing. Once it reports
  that it has caught up, the node that would have sent the keys compares notes with it in one anti-entropy
  round, which moves only what is missing: nothing after a complete start, everything when the new node was
  told not to pull.

The node that is to send can fail before it has. The other old owners of a stretch check the new owner in
the same way when that node drops off the ring, or after 240 ticks for each place they stand behind it,
whichever comes first.

A pass that could not finish leaves the remembered ring where it was, so the next pass finds the same work
plus whatever changed in between. A hand-over that fails is queued as a hint as well. A key is never released
before another node is known to hold it. Every 240 ticks a walk over all keys looks for the ones a node holds
without owning them; an idle tick does no work.

## Tombstones and expiry

- A delete is a versioned write that leaves a tombstone on every owner. A replica removes an item only if the
  delete is newer than the item, and a write newer than the tombstone clears it.
- Reads, hint replay, read repair, rebalancing and anti-entropy all use the same comparison, so none of them
  can bring back a key with a write older than its delete.
- Tombstones are kept for 10 minutes by default and swept every minute (`WithDistTombstoneTTL`,
  `WithDistTombstoneSweep`), never less than twice the hint TTL. A replica unreachable for longer than that
  can reintroduce a deleted key when it returns.
- TTL expiry is local: every replica drops the item when the absolute deadline carried with it passes. It
  leaves no tombstone and sends nothing.

## Value types between nodes

A value keeps its Go type from node to node when it is a `[]byte`, a `string`, a `bool`, or one of the
integer and float types. The server binary stores bytes only, so this is all it needs.

A program that embeds the backend and stores structs, maps or slices has to say how they travel. Without
that they go as JSON: a node that stores a replicated copy holds a `map[string]any`, a `[]any` or a
`float64`, and a node that reads the value from another is handed the raw JSON, so the type depends on which
node answered. `WithDistSerializer` fixes it with the same `Serializer` the Redis backends take:

```go
serializer, err := backend.NewNamedTypesJSONSerializer(
    backend.TypeNamed[Session]("session"),
    backend.TypeNamed[map[string]int]("counters"),
)
// ...
backend.WithDistSerializer(serializer)
```

| Serializer | A struct or map arrives on another node as |
| --- | --- |
| none (the default) | `map[string]any`, slices as `[]any`, numbers as `float64`; raw JSON on a forwarded read |
| `backend.NewTypedJSONSerializer[V]()` | `V`, for a cache whose serialized values all have one type |
| `backend.NewNamedTypesJSONSerializer(...)` | the named type; a type that was not named arrives as with none |
| your own `backend.Serializer` | whatever it decodes into the `*any` it is given |

- Every node needs the same serializer. A node without one refuses a serialized value instead of storing its
  bytes, and a node whose serializer does not know a value's type name refuses that value: the write is kept
  as a hint and delivered once the node can read it.
- In a cluster that is being upgraded, turn the serializer on once every node runs a version that knows it:
  a node of an earlier version stores the encoded bytes as a string.
- The node a value is written on keeps the value it was given. The serializer is what makes the other nodes
  agree with it.
- A transport built by the caller and passed with `WithDistTransport` is given the serializer with
  `DistHTTPTransport.SetSerializer`.

## Transports

`DistTransport` is the interface nodes talk through. `DistHTTPTransport` is used between processes;
`InProcessTransport` connects nodes inside one process for tests. Nodes on the in-process transport hand each
other the values themselves, so no serializer is involved there.

| Route (peer port) | Purpose |
| --- | --- |
| `POST /internal/set`, `GET /internal/get`, `DELETE /internal/del` | replication and reads |
| `GET /internal/ping` | liveness between peers |
| `GET /internal/probe` | indirect probe on behalf of another node |
| `POST /internal/gossip` | membership exchange, also used to join |
| `POST /internal/sync` | anti-entropy, eviction notices and clears |
| `GET /internal/keys/after` | one page of the node's keys for a cluster-wide listing |
| `GET /internal/keys` | key listing by shard, kept for nodes of an earlier version |
| `GET /health` | 503 while draining; the server's client API exposes the same state, plus start-up catch-up, as `/readyz` |
| `POST /dist/drain` | start draining |

A node address that is not `host:port` labels the node without opening a listener. An address that is
`host:port` and cannot be bound fails construction.

## Security

- **Peer port.** `DistHTTPAuth` authenticates peers with a shared token (constant-time compare) or custom
  verify and sign functions; `DistHTTPLimits.TLSConfig` adds TLS or mutual TLS. Whoever reaches this port
  unauthenticated can read and rewrite the cache and add members, so protect it.
- **Server binary.** `HYPERCACHE_DIST_TOKEN` sets the peer token and falls back to `HYPERCACHE_AUTH_TOKEN`.
  `HYPERCACHE_DIST_TLS_CERT`, `_KEY` and `_CA` enable TLS and mutual TLS. A node whose client API is
  protected refuses to start with an open peer port unless `HYPERCACHE_DIST_ALLOW_INSECURE=true`.
- **Client API and management port.** See [server.md](server.md).

## Metrics

`DistMemory.Metrics()` returns a snapshot; `WithDistMeterProvider` exports the same values through
OpenTelemetry under the `dist.` prefix.

- Replication: `WriteAttempts`, `WriteAcks`, `WriteQuorumFailures`, `RefusedClusterTooSmall`, `ForwardSet`,
  `ForwardGet`, `ForwardRemove`, `WriteApplyRefused`.
- Repair: `ReadRepair`, `HintedQueued`, `HintedReplayed`, `HintedExpired`, `HintedDropped`, `HintedBytes`.
- Anti-entropy: `MerkleSyncs`, `MerkleKeysPulled`, `MerkleBuildNanos`, `MerkleDiffNanos`, `MerkleFetchNanos`,
  `AutoSyncLoops`.
- Membership: `MembershipVersion`, `MembersAlive`, `MembersSuspect`, `MembersDead`, `MembersLeft`,
  `NodesSuspect`, `NodesDead`, `HeartbeatSuccess`, `HeartbeatFailure`.
- Capacity: `Evictions`, `EvictionsFromPeers`.
- Rebalancing: `RebalanceScans`, `RebalancedKeys`, `RebalancedPrimary`, `RebalancedReplicaDiff`,
  `RebalanceBatches`, `RebalanceThrottle`, `RebalanceReplicaDiffThrottle`, `RebalanceLastNanos`.
- Tombstones: `TombstonesActive`, `TombstonesPurged`.

## Limits

- Data lives in memory only. A cluster that loses every owner of a key at once loses the key.
- `[]byte`, `string`, `bool`, every integer type and both float types keep their Go type and their exact
  value between processes, the floats JSON cannot write included (a `NaN` arrives as a `NaN`, without its
  payload bits). Structs, maps and slices travel as JSON and arrive as the generic values JSON decodes to;
  store those as `[]byte` in an encoding of your own when their type has to survive.
- A key is at most 1024 bytes (`backend.MaxDistKeyBytes`); `Set` refuses a longer one with
  `sentinel.ErrKeyTooLong`. Nodes send each other the key of a read or a delete in the request line, where a
  byte can take three once escaped, and the limit is what always fits.
- A write that misses its consistency level is not rolled back.
- Decommissioning hands over items, not tombstones. A delete the leaving node alone had recorded is delivered
  through its hints before it goes; one whose hint expired is not.

## Changing the code

- Go through `storeItem` and `storeTombstone` for anything that writes local state; they hold the comparison
  that makes replication safe.
- Read membership through `Membership.Get`, `List` or `Address`. The membership hands out copies; do not keep
  a pointer and expect it to change.
- Background work joins `dm.loops` and ends when the lifecycle context is cancelled, so `Stop` can wait for it.
- Test helpers that need build tag `test` live in `dist_memory_test_helpers.go`; the gates run with that tag.
- Tests that need nodes to disagree about membership use `tests.SplitNetwork`, which gives every node its own
  view and can cut links.
