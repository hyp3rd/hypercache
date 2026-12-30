package backend

import (
	"context"
	"fmt"
	"hash/fnv"
	"log/slog"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hyp3rd/ewrap"
	"github.com/hyp3rd/sectools/pkg/converters"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/hyp3rd/hypercache/internal/cluster"
	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/internal/eventbus"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// distTracerName is the OpenTelemetry instrumentation-library name for
// dist-backend spans. Stable, package-qualified — operators can grep
// span streams by it without depending on individual span names.
const distTracerName = "github.com/hyp3rd/hypercache/pkg/backend"

// Internal tuning constants.
const (
	defaultDistShardCount = 8  // default number of shards
	listPrealloc          = 32 // pre-allocation size for List results
)

var errNoTransport = ewrap.New("no transport")

// DistMemory is the distributed in-memory backend: one instance per
// node. Keys are placed on a consistent-hash ring with virtual nodes and
// kept on ReplicationFactor owners. Any node can coordinate a read or a
// write; replicas reconcile with last-write-wins on a (version, origin)
// stamp, hinted handoff, read repair and Merkle anti-entropy. Nodes talk
// through a DistTransport — HTTP between processes, in-process for tests.
type DistMemory struct {
	shards     []*distShard
	shardCount int
	// shardCountU is shardCount as the type shard rotation counts in.
	shardCountU uint64
	// capacity bounds the items this node holds (0 = no bound); see
	// dist_capacity.go. evictTurn rotates the shard evictions sample
	// from, and evictNotes holds the evictions to announce to peers.
	capacity   atomic.Int64
	evictTurn  atomic.Uint64
	evictNotes evictionNotifier
	localNode  *cluster.Node
	membership *cluster.Membership
	ring       *cluster.Ring
	// eventBus broadcasts topology changes (`members`, `heartbeat`)
	// to in-process subscribers — primarily the management HTTP
	// server's SSE endpoint. Nil-safe: methods on *eventbus.Bus
	// panic on nil receiver, so we always construct one in
	// initMembershipIfNeeded even when the bus has no subscribers
	// yet (publish to a no-subscriber bus is a no-op).
	eventBus *eventbus.Bus
	// transport holds the active DistTransport behind an atomic.Pointer so that
	// callers (including the hint-replay goroutine) can read it without racing
	// against SetTransport / WithDistTransport / lazy HTTP server bring-up.
	// Use loadTransport() / storeTransport() instead of touching this directly.
	transport  atomic.Pointer[distTransportSlot]
	httpServer *distHTTPServer // optional internal HTTP server
	metrics    distMetrics
	// chaos (optional) wraps the configured transport with fault injection
	// for resilience testing. Set via WithDistChaos; nil in production.
	// storeTransport applies the wrapper transparently when chaos is set,
	// so the rest of the code path is unaware of the chaos surface.
	chaos *Chaos
	// repairQueue (optional) coalesces read-repair fan-out across the
	// read path. Set via WithDistReadRepairBatch with interval > 0;
	// nil means repairs dispatch synchronously inline (the historical
	// behavior). repairRemoteReplica checks this field on every call
	// and routes accordingly.
	repairQueue *repairQueue
	// repairBatchInterval + repairBatchSize hold the option values
	// captured at construction so the queue is built once with the
	// final config after all options have been applied. Zero
	// interval means batching is disabled.
	repairBatchInterval time.Duration
	repairBatchSize     int
	// configuration (static for now, future: dynamic membership/gossip)
	replication  int
	virtualNodes int
	// nodeAddr is the address the node listens on; advertiseAddr, when
	// set, is the one it gives its peers instead.
	nodeAddr      string
	advertiseAddr string
	nodeID        string
	// apiURL is the base URL of this node's client-facing API, announced
	// to the other members.
	apiURL string
	// seedAddrs holds the seeds as configured; seeds is the parsed list
	// with the retry state of each.
	seedAddrs []string
	seeds     seedBook
	// deadRetention is how long a dead member is remembered (zero means
	// the default, see deadMemberRetention).
	deadRetention time.Duration

	// heartbeat / failure detection. Phase E added SWIM
	// self-refutation (refuteIfSuspected) and HTTP gossip
	// dissemination, retiring the prior "experimental" marker —
	// the path now disseminates suspect/dead transitions across
	// the cluster and lets a falsely-accused node bump its
	// incarnation to clear suspicion.
	hbInterval     time.Duration
	hbSuspectAfter time.Duration
	hbDeadAfter    time.Duration

	// heartbeat sampling (Phase 2)
	hbSampleSize int // number of random peers to probe each tick (0=probe all)

	// indirectProbeK is the number of relay peers asked to probe a
	// target when the direct probe fails. SWIM-style filter for
	// caller-side network blips: the target is only marked suspect if
	// every relay also fails to reach it. 0 disables — direct probe
	// alone decides liveness, matching the pre-Phase-B behavior.
	indirectProbeK int

	// indirectProbeTimeout caps how long the per-relay probe call may
	// block. Defaults to half the heartbeat interval; tunable via
	// WithDistIndirectProbes for clusters with high inter-node RTT.
	indirectProbeTimeout time.Duration

	// consistency / versioning (initial)
	readConsistency  ConsistencyLevel
	writeConsistency ConsistencyLevel
	// minClusterSize is the number of ring members below which this node
	// stops coordinating reads and writes. See WithDistMinClusterSize.
	minClusterSize int
	// clock issues the version of every write and delete this node
	// coordinates and absorbs the versions it sees from peers. See
	// versionClock.
	clock versionClock
	// clearedUpTo is the version of the last Clear this node knows of:
	// every write and delete up to it is gone, here and on every node
	// that has heard of the clear. Zero means the cache was never
	// cleared. See dist_clear.go.
	clearedUpTo atomic.Uint64
	// clearSettled is the mark whose items this node has finished
	// dropping, and clearMu lets one adoption run at a time. Between the
	// two, a caller that brings a mark already being adopted waits for
	// the drop to finish instead of returning while it is under way.
	clearSettled atomic.Uint64
	clearMu      sync.Mutex

	// hinted handoff
	hintTTL        time.Duration
	hintReplayInt  time.Duration
	hintMaxPerNode int
	hintMaxTotal   int   // global cap on total queued hints (0 = unlimited)
	hintMaxBytes   int64 // approximate total bytes cap across all hints (0 = unlimited)
	hintsMu        sync.Mutex
	hints          map[string]map[string]hintedEntry // nodeID -> key -> pending hint (one per key, newest write wins)
	hintTotal      int                               // current total hints queued (under hintsMu)
	hintBytes      int64                             // approximate bytes of queued hints (under hintsMu)
	// hintReplayStarted is set once the replay loop runs, so it is
	// started at most once.
	hintReplayStarted atomic.Bool

	// parallel reads
	parallelReads bool

	// gossipInterval paces the membership exchange loop (0 = off).
	gossipInterval time.Duration

	// anti-entropy
	merkleLeaves int // slices the key space is cut into for anti-entropy (0 = default)
	listKeysMax  int // cap for fallback ListKeys pulls (0 = unlimited)

	// periodic merkle auto-sync
	autoSyncInterval         time.Duration
	autoSyncPeersPerInterval int // limit number of peers synced per tick (0=all)
	// autoSyncCursor rotates the peers a tick starts with, so a per-tick
	// limit reaches every peer in turn. Touched only by the sync loop.
	autoSyncCursor int

	// hydration: a node that starts with peers pulls the data it shares
	// with them, and reports ready once it has.
	skipHydration    bool
	hydrationTimeout time.Duration
	hydrated         atomic.Bool

	lastAutoSyncDuration atomic.Int64 // nanoseconds of last full loop
	lastAutoSyncError    atomic.Value // error string or nil

	// adaptive backoff: when enabled (autoSyncMaxBackoffFactor > 1), the
	// auto-sync loop doubles its sleep after each tick that found zero
	// divergence across all peers, capped at autoSyncMaxBackoffFactor.
	// Any tick that pulls keys resets the factor to 1 immediately.
	autoSyncMaxBackoffFactor int          // 0/1 = disabled
	autoSyncBackoffFactor    atomic.Int64 // current multiplier; >=1 when adaptive enabled
	autoSyncCleanTicks       atomic.Int64 // cumulative clean ticks (whole-cycle, not per-peer)

	// tombstone retention / compaction
	tombstoneTTL      time.Duration
	tombstoneSweepInt time.Duration

	// latency histograms for core ops (Phase 1)
	latency *distLatencyCollector

	// rebalancing (Phase 3)
	rebalanceInterval      time.Duration
	rebalanceBatchSize     int
	rebalanceMaxConcurrent int
	rebalance              rebalanceState

	// httpLimits caps inbound request bodies (server) and inbound response
	// bodies (auto-created client) plus tunes timeouts and concurrency.
	// Zero-valued fields fall back to defaultDistHTTP* in
	// dist_http_server.go via DistHTTPLimits.withDefaults().
	httpLimits DistHTTPLimits

	// httpAuth configures bearer-token / signing-fn auth applied to both
	// the dist HTTP server (inbound validation) and the auto-created
	// HTTP client (outbound signing). Zero-value disables auth — same
	// behavior as before WithDistHTTPAuth was added.
	httpAuth DistHTTPAuth

	// serializer, when set, carries the values that have no wire tag of
	// their own to the other nodes and restores the ones they send; see
	// WithDistSerializer.
	serializer Serializer

	// lifeCtx is the server-lifetime context. Derived from the
	// constructor ctx but with its own cancel func wired into Stop, so
	// in-flight HTTP handlers and replica forwards observe Done() when
	// the user calls Stop — not just when the constructor ctx happens
	// to cancel (which it usually doesn't, since callers pass
	// context.Background()).
	lifeCtx    context.Context //nolint:containedctx // server-lifecycle, not request-scope
	lifeCancel context.CancelFunc

	// replica-only diff scan limits
	replicaDiffMaxPerTick int // 0 = unlimited

	// shedding / cleanup of keys we no longer own (grace period before delete to aid late reads / hinted handoff)
	removalGracePeriod time.Duration // if >0 we delay deleting keys we no longer own; after grace we remove locally

	// stopped guards Stop() against double-invocation (idempotent shutdown).
	stopped atomic.Bool

	// loops counts the background goroutines that end when lifeCtx is
	// cancelled; Stop waits for them.
	loops sync.WaitGroup

	// leaving is set once Decommission has announced this node's
	// departure. From then on the node does not contradict claims that it
	// is gone, and its shards are closed to new items.
	leaving atomic.Bool
	// decommissionMu lets one Decommission run at a time.
	decommissionMu sync.Mutex

	// draining is set by Drain to mark this node for graceful shutdown:
	// /health returns 503, Set/Remove reject with sentinel.ErrDraining,
	// Get continues to serve. One-way — operators restart the process
	// to clear it. The CAS in Drain ensures the metric increment fires
	// exactly once per drain transition.
	draining atomic.Bool

	// tracer is the OpenTelemetry tracer used to create spans on the
	// public Get/Set/Remove ops and on replication fan-out. Defaults
	// to noop.NewTracerProvider so library code emits no spans unless
	// the caller opts in via WithDistTracerProvider. The noop tracer's
	// Span values are zero-allocation, so the always-on instrumentation
	// is cheap on the hot path when tracing is disabled.
	tracer trace.Tracer
	// traced is true when a tracer provider was supplied. Without one the
	// data path skips span creation altogether: even a no-op tracer makes
	// every operation build its span options and attributes.
	traced bool

	// meter is the OpenTelemetry meter used to register observable
	// counters/gauges that mirror the in-process distMetrics atomics.
	// Defaults to noop.NewMeterProvider so library code emits no
	// metrics unless the caller opts in via WithDistMeterProvider.
	// metricRegistration retains the registration handle returned by
	// meter.RegisterCallback so Stop can unregister cleanly — without
	// it the SDK would keep invoking the callback after shutdown.
	meter              metric.Meter
	metricRegistration metric.Registration

	// logger is the structured logger used by background loops
	// (heartbeat, hint replay, rebalance, gossip, merkle sync) and
	// error surfaces (transport bind failures, sync errors, dropped
	// hints). Defaults to a no-op handler writing to io.Discard so
	// library code does not write to stderr unless the caller opts
	// in via WithDistLogger. All log lines are pre-bound with
	// `node_id` so operators can grep/filter without the call sites
	// having to weave the ID through every record.
	logger *slog.Logger
}

const (
	defaultRebalanceBatchSize     = 128
	defaultRebalanceMaxConcurrent = 2
)

// Tombstone retention defaults. A tombstone must outlive every path that
// can still deliver a write older than the delete — hint replay above
// all — so the constructor raises the retention to tombstoneHintFactor
// times the hint TTL when the configured value is shorter.
const (
	defaultTombstoneTTL   = 10 * time.Minute
	defaultTombstoneSweep = time.Minute
	tombstoneHintFactor   = 2
)

// idleConnCloser is implemented by transports that pool connections.
type idleConnCloser interface {
	closeIdleConnections()
}

// distTransportSlot wraps a DistTransport interface value so it can be stored
// in atomic.Pointer (atomic.Pointer requires a concrete pointer type).
type distTransportSlot struct{ t DistTransport }

// ConsistencyLevel defines read/write consistency semantics.
type ConsistencyLevel int

const (
	// ConsistencyOne returns after a single owner success (fast, may be stale).
	ConsistencyOne ConsistencyLevel = iota
	// ConsistencyQuorum waits for majority (floor(n/2)+1).
	ConsistencyQuorum
	// ConsistencyAll waits for all owners.
	ConsistencyAll
)

// String returns the human-readable form for logs and span attributes.
// Unknown values render as `consistency(<int>)` rather than panicking
// so a corrupted/forwards-compatible value still produces useful telemetry.
func (l ConsistencyLevel) String() string {
	switch l {
	case ConsistencyOne:
		return "ONE"
	case ConsistencyQuorum:
		return "QUORUM"
	case ConsistencyAll:
		return "ALL"
	default:
		return "consistency(" + strconv.Itoa(int(l)) + ")"
	}
}

// WithDistReadConsistency sets read consistency (default ONE).
func WithDistReadConsistency(l ConsistencyLevel) DistMemoryOption {
	return func(dm *DistMemory) { dm.readConsistency = l }
}

// WithDistWriteConsistency sets write consistency (default QUORUM).
func WithDistWriteConsistency(l ConsistencyLevel) DistMemoryOption {
	return func(dm *DistMemory) { dm.writeConsistency = l }
}

// WithDistTombstoneTTL configures how long tombstones are retained before
// compaction (default 10 minutes; <=0 keeps them indefinitely). Values
// shorter than twice the hint TTL are raised to that floor.
func WithDistTombstoneTTL(d time.Duration) DistMemoryOption {
	return func(dm *DistMemory) { dm.tombstoneTTL = d }
}

// WithDistTombstoneSweep sets the sweep interval for tombstone compaction
// (default 1 minute; <=0 disables automatic sweeps).
func WithDistTombstoneSweep(interval time.Duration) DistMemoryOption {
	return func(dm *DistMemory) { dm.tombstoneSweepInt = interval }
}

// Membership returns current membership reference (read-only usage).
func (dm *DistMemory) Membership() *cluster.Membership { return dm.membership }

// Ring returns the ring reference.
func (dm *DistMemory) Ring() *cluster.Ring { return dm.ring }

// LifecycleContext returns the server-lifecycle context derived from the
// ctx supplied to NewDistMemory. Stop cancels this context, so callers
// (including HTTP handlers and background loops) can observe shutdown
// without polling the various stopCh channels. Read-only — modifying
// the returned ctx has no effect.
func (dm *DistMemory) LifecycleContext() context.Context { return dm.lifeCtx }

type distShard struct {
	items cache.ConcurrentMap
	// mu serializes the versioned applies for this shard's keys (see
	// storeItem / storeTombstone) and guards tombs. Readers of items do
	// not take it; only code that must see or change an item and its
	// tombstone as one unit does. It is always acquired before the map
	// shard lock inside items, never while iterating items.
	mu sync.RWMutex
	// closed is set, under mu, once the node has left the cluster: from
	// then on the shard takes no new item (see applyItem). Because the
	// flag is read under the lock every store takes anyway, no write can
	// land behind the hand-over that follows.
	closed bool
	tombs  map[string]tombstone // per-key tombstones; guarded by mu
	// removedAt holds, for a key handed to its new owner and kept for the
	// removal grace, when it was handed over.
	removedAt   map[string]time.Time
	removedAtMu sync.Mutex // guards removedAt
}

// DistMemoryOption configures DistMemory backend.
type DistMemoryOption func(*DistMemory)

// WithDistShardCount sets number of shards (min 1).
func WithDistShardCount(n int) DistMemoryOption {
	return func(dm *DistMemory) {
		if n > 0 {
			dm.shardCount = n
		}
	}
}

// WithDistMerkleAutoSync enables periodic anti-entropy sync attempts. If interval <= 0 disables.
func WithDistMerkleAutoSync(interval time.Duration) DistMemoryOption {
	return func(dm *DistMemory) {
		dm.autoSyncInterval = interval
	}
}

// WithDistMerkleAdaptiveBackoff enables adaptive scheduling for the Merkle
// anti-entropy loop. When maxFactor > 1, the loop doubles its sleep
// interval (1×, 2×, 4×, 8×, …) after each tick that found zero divergence
// across every peer, capped at maxFactor. Any tick with at least one
// dirty peer resets the factor to 1 on the next sleep — recovery is
// always immediate, never lazy.
//
// maxFactor <= 1 disables backoff (the default): the loop wakes at every
// `WithDistMerkleAutoSync` interval regardless of recent divergence.
//
// The current factor is exposed as `dist.auto_sync.backoff_factor` and
// the cumulative count of clean ticks as `dist.auto_sync.clean_ticks`.
// Each factor change is logged once at Info; no per-tick spam.
func WithDistMerkleAdaptiveBackoff(maxFactor int) DistMemoryOption {
	return func(dm *DistMemory) {
		if maxFactor < 1 {
			maxFactor = 0
		}

		dm.autoSyncMaxBackoffFactor = maxFactor
	}
}

// WithDistMerkleAutoSyncPeers limits number of peers synced per interval (0 or <0 = all).
func WithDistMerkleAutoSyncPeers(n int) DistMemoryOption {
	return func(dm *DistMemory) {
		dm.autoSyncPeersPerInterval = n
	}
}

// WithDistListKeysCap caps number of keys fetched via fallback ListKeys (0 = unlimited).
func WithDistListKeysCap(n int) DistMemoryOption {
	return func(dm *DistMemory) {
		if n >= 0 {
			dm.listKeysMax = n
		}
	}
}

// WithDistRebalanceInterval enables periodic ownership rebalancing checks (<=0 disables).
func WithDistRebalanceInterval(d time.Duration) DistMemoryOption {
	return func(dm *DistMemory) {
		dm.rebalanceInterval = d
	}
}

// WithDistRebalanceBatchSize sets max keys per transfer batch.
func WithDistRebalanceBatchSize(n int) DistMemoryOption {
	return func(dm *DistMemory) {
		if n > 0 {
			dm.rebalanceBatchSize = n
		}
	}
}

// WithDistRebalanceMaxConcurrent limits concurrent batch transfers.
func WithDistRebalanceMaxConcurrent(n int) DistMemoryOption {
	return func(dm *DistMemory) {
		if n > 0 {
			dm.rebalanceMaxConcurrent = n
		}
	}
}

// WithDistReplicaDiffMaxPerTick limits how many keys a node sends, per
// rebalance tick, to members that became owners of them (0 = unlimited).
// A pass that reaches the limit goes on where it stopped on the next tick.
//
// The limit paces the node that is to send a key after the ring changed.
// It does not apply to a node that joins, which pulls its share itself,
// nor to the anti-entropy round an old owner runs to check a new one.
func WithDistReplicaDiffMaxPerTick(n int) DistMemoryOption {
	return func(dm *DistMemory) {
		if n > 0 {
			dm.replicaDiffMaxPerTick = n
		}
	}
}

// WithDistRemovalGrace sets grace period before shedding data for keys we no longer own (<=0 immediate remove disabled for now).
func WithDistRemovalGrace(d time.Duration) DistMemoryOption {
	return func(dm *DistMemory) {
		if d > 0 {
			dm.removalGracePeriod = d
		}
	}
}

// WithDistMembership injects an existing membership and (optionally) a local node for multi-node tests.
// If node is nil a new one will be created.
func WithDistMembership(m *cluster.Membership, node *cluster.Node) DistMemoryOption {
	return func(dm *DistMemory) {
		if m != nil {
			dm.membership = m
			dm.localNode = node
		}
	}
}

// WithDistTransport sets a transport used for forwarding / replication.
func WithDistTransport(t DistTransport) DistMemoryOption {
	return func(dm *DistMemory) { dm.storeTransport(t) }
}

// WithDistHeartbeatSample sets how many random peers to probe per heartbeat tick (0=all).
func WithDistHeartbeatSample(k int) DistMemoryOption {
	return func(dm *DistMemory) { dm.hbSampleSize = k }
}

// SetTransport sets the transport post-construction (testing helper).
func (dm *DistMemory) SetTransport(t DistTransport) { dm.storeTransport(t) }

// WithDistHeartbeat configures heartbeat interval and suspect/dead thresholds.
// If interval <= 0 heartbeat is disabled.
func WithDistHeartbeat(interval, suspectAfter, deadAfter time.Duration) DistMemoryOption {
	return func(dm *DistMemory) {
		dm.hbInterval = interval
		dm.hbSuspectAfter = suspectAfter
		dm.hbDeadAfter = deadAfter
	}
}

// WithDistIndirectProbes enables SWIM-style indirect probing for the
// heartbeat path. When a direct probe to a peer fails, this node asks
// `k` random alive peers to probe the target on its behalf; the target
// is only marked suspect if every relay also fails. Filters
// caller-side network blips (NIC reset, brief upstream outage, single
// stuck connection in a pool) that would otherwise cause spurious
// suspect/dead transitions.
//
// `timeout` caps each relay's probe call. Pass 0 to inherit the
// default (half the configured heartbeat interval).
//
// k = 0 disables indirect probing — direct probe alone decides
// liveness, matching the pre-Phase-B behavior. Recommended k = 3 for
// production clusters; clusters with fewer than k+1 alive peers scale
// down automatically (probe whatever's available).
func WithDistIndirectProbes(k int, timeout time.Duration) DistMemoryOption {
	return func(dm *DistMemory) {
		if k < 0 {
			k = 0
		}

		dm.indirectProbeK = k
		dm.indirectProbeTimeout = timeout
	}
}

// WithDistMinClusterSize makes a node stop serving while its ring names
// fewer than n members, itself included: it refuses the writes and
// deletes it is asked to coordinate with sentinel.ErrClusterTooSmall,
// applying nothing, and answers the reads it is asked to coordinate as
// misses. Zero or one, the default, turns the check off.
//
// Without it a node cut off from its peers declares them dead, takes them
// off its ring and carries on with the members it still sees. Both sides
// of a partition then accept writes for the same keys, and a side that
// missed a delete keeps serving the deleted value until the partition
// heals. That favors availability. Setting n to a majority of the
// cluster's intended size (two of three, three of five) favors
// consistency instead: at most one side can be that large, so the other
// stops serving, and a client that is refused there goes to a node that
// still serves.
//
// The check applies to the operations a node coordinates. A node below
// its minimum still applies the writes and answers the reads that a peer
// coordinates, because that peer has counted members for itself.
//
// A node that has just started sees only itself until it has met its
// peers, so a cluster with a minimum serves nothing until that many
// members are up.
func WithDistMinClusterSize(n int) DistMemoryOption {
	return func(dm *DistMemory) {
		dm.minClusterSize = max(n, 0)
	}
}

// WithDistReplication sets ring replication factor (owners per key).
func WithDistReplication(n int) DistMemoryOption {
	return func(dm *DistMemory) {
		if n > 0 {
			dm.replication = n
		}
	}
}

// WithDistVirtualNodes sets number of virtual nodes per physical node for consistent hash ring.
func WithDistVirtualNodes(n int) DistMemoryOption {
	return func(dm *DistMemory) {
		if n > 0 {
			dm.virtualNodes = n
		}
	}
}

// WithDistHintTTL sets TTL for hinted handoff entries.
func WithDistHintTTL(d time.Duration) DistMemoryOption {
	return func(dm *DistMemory) { dm.hintTTL = d }
}

// WithDistHintReplayInterval sets how often to attempt replay of hints.
func WithDistHintReplayInterval(d time.Duration) DistMemoryOption {
	return func(dm *DistMemory) { dm.hintReplayInt = d }
}

// WithDistHintMaxPerNode caps number of queued hints per target node.
func WithDistHintMaxPerNode(n int) DistMemoryOption {
	return func(dm *DistMemory) {
		if n > 0 {
			dm.hintMaxPerNode = n
		}
	}
}

// WithDistHintMaxTotal sets a global cap on total queued hints across all nodes.
func WithDistHintMaxTotal(n int) DistMemoryOption {
	return func(dm *DistMemory) {
		if n > 0 {
			dm.hintMaxTotal = n
		}
	}
}

// WithDistHintMaxBytes sets an approximate byte cap for all queued hints.
func WithDistHintMaxBytes(b int64) DistMemoryOption {
	return func(dm *DistMemory) {
		if b > 0 {
			dm.hintMaxBytes = b
		}
	}
}

// WithDistParallelReads enables parallel quorum/all read fan-out.
func WithDistParallelReads(enable bool) DistMemoryOption {
	return func(dm *DistMemory) { dm.parallelReads = enable }
}

// WithDistGossipInterval enables simple membership gossip at provided interval.
func WithDistGossipInterval(d time.Duration) DistMemoryOption {
	return func(dm *DistMemory) { dm.gossipInterval = d }
}

// WithDistNode sets the node's identity. id may be empty, in which case
// it is derived from the address. address is the host:port the node
// listens on for its peers and, unless WithDistAdvertiseAddr says
// otherwise, the address it gives them. An address that is not host:port
// (a bare name) labels the node without opening a listener, for nodes
// that share a process or stand alone.
func WithDistNode(id, address string) DistMemoryOption {
	return func(dm *DistMemory) {
		if address != "" {
			dm.nodeAddr = address
		}

		dm.nodeID = id
	}
}

// WithDistSeeds configures the nodes this one contacts to find the
// cluster. Each entry is `id@host:port` or a bare `host:port`. With an ID
// the node is assumed to be a member from the start; with a bare address
// the node listening there is asked who it is. Seeds are contacted at
// startup and again whenever this node is not in touch with them, so a
// node that loses sight of the cluster finds it again.
func WithDistSeeds(addresses []string) DistMemoryOption {
	cp := make([]string, 0, len(addresses))
	for _, a := range addresses {
		if a != "" {
			cp = append(cp, a)
		}
	}

	return func(dm *DistMemory) { dm.seedAddrs = cp }
}

// WithDistHTTPLimits configures the HTTP transport limits for the dist
// HTTP server (inbound request bodies, timeouts, concurrency) and the
// auto-created HTTP client (response body cap, request timeout). Partial
// overrides are honored: zero-valued fields inherit the package defaults
// from DistHTTPLimits.withDefaults.
//
// This option only affects the *internal* HTTP server/client created by
// tryStartHTTP — explicitly-supplied transports via WithDistTransport are
// the caller's responsibility to bound.
func WithDistHTTPLimits(limits DistHTTPLimits) DistMemoryOption {
	return func(dm *DistMemory) { dm.httpLimits = limits }
}

// WithDistHTTPAuth configures bearer-token (or custom verify/sign)
// authentication for the dist HTTP server and auto-created HTTP client.
// See DistHTTPAuth for the policy struct shape and defaults.
//
// Operators must apply the same auth policy to every node in the
// cluster — peers with mismatched tokens will reject each other's
// requests with HTTP 401. Like WithDistHTTPLimits this only affects the
// internal transport; an externally-supplied DistTransport is the
// caller's responsibility to authenticate.
//
// NewDistMemory validates the resulting policy and returns
// sentinel.ErrInsecureAuthConfig if ClientSign is set without a
// matching inbound verifier (Token or ServerVerify) and
// AllowAnonymousInbound is not set — see DistHTTPAuth for the rationale.
func WithDistHTTPAuth(auth DistHTTPAuth) DistMemoryOption {
	return func(dm *DistMemory) { dm.httpAuth = auth }
}

// WithDistSerializer makes structs, maps and slices keep their Go type
// from node to node.
//
// Byte slices, strings, booleans and the integer and float types always
// arrive as the type that was written. Any other value travels as JSON
// and, without this option, arrives in the shapes JSON has: a node that
// stores it holds a map[string]any, a []any or a float64, and a node that
// reads it from another is handed the raw JSON. The value then has a
// different type depending on which node answers.
//
// With a serializer such a value is encoded by the node that sends it and
// restored by the node that receives it, so a node holds what the
// serializer's Unmarshal returns: a V with NewTypedJSONSerializer[V], the
// named type with NewNamedTypesJSONSerializer. The node a value is written
// on keeps the value it was given; the serializer is what makes the other
// nodes agree with it.
//
// Every node of a cluster needs the same serializer, and a cluster that
// is being upgraded should turn it on once all its nodes run a version
// that knows it. A node without a serializer refuses a serialized value
// instead of storing its bytes, and so does a node whose serializer does
// not know the value's type.
//
// This option covers the HTTP server and client a node creates for
// itself. A transport handed over with WithDistTransport is configured by
// its owner: see DistHTTPTransport.SetSerializer.
func WithDistSerializer(serializer Serializer) DistMemoryOption {
	return func(dm *DistMemory) { dm.serializer = serializer }
}

// WithDistLogger supplies a structured logger for the dist backend's
// background loops (heartbeat, hint replay, rebalance, gossip, merkle
// auto-sync) and operational error surfaces (HTTP listener failures,
// transport errors, dropped hints). The supplied logger is wrapped with
// `node_id` and `component=dist_memory` attributes before use, so call
// sites do not need to weave the node ID through every record.
//
// Pass slog.Default() to inherit the application's logger, or supply a
// custom *slog.Logger with the desired level / handler. Zero-value (no
// option call) keeps the dist backend silent — the default uses an
// io.Discard handler, which means library code never writes to stderr
// unless the caller opts in.
//
// nil is treated as "no change" — useful when callers conditionally
// build options.
func WithDistLogger(logger *slog.Logger) DistMemoryOption {
	return func(dm *DistMemory) {
		if logger != nil {
			dm.logger = logger
		}
	}
}

// WithDistReadRepairBatch enables async coalescing of read-repair
// fan-out. When interval > 0, repairs from the read path are
// queued by destination peer; the queue flushes periodically OR
// when a peer's pending count hits maxBatchSize. Repairs to the
// same (peer, key) collapse to the highest-version entry —
// concurrent reads of the same hot key produce one repair, not N.
//
// Default (interval = 0 or maxBatchSize <= 0): repairs dispatch
// synchronously inside the Get path. Existing callers asserting
// "replica healed by the time Get returns" see byte-identical
// behavior.
//
// Trade-off: batched mode introduces a window (up to `interval`)
// where a divergent replica stays divergent. Merkle anti-entropy
// is the convergence safety net; the read-repair path is and
// always was best-effort. Stop() drains pending entries before
// returning so a clean shutdown doesn't lose queued repairs.
func WithDistReadRepairBatch(interval time.Duration, maxBatchSize int) DistMemoryOption {
	return func(dm *DistMemory) {
		if interval <= 0 || maxBatchSize <= 0 {
			// Out-of-range values disable batching rather than
			// silently coercing to a tiny non-zero value the caller
			// didn't intend.
			dm.repairBatchInterval = 0
			dm.repairBatchSize = 0

			return
		}

		dm.repairBatchInterval = interval
		dm.repairBatchSize = maxBatchSize
	}
}

// WithDistTracerProvider supplies an OpenTelemetry TracerProvider for
// the dist backend. When set, every public Get/Set/Remove call opens a
// span (`dist.get` / `dist.set` / `dist.remove`) carrying consistency
// level and key length attributes; replication fan-out adds child spans
// (`dist.replicate.set` / `dist.replicate.remove`) per peer so operators
// can see where time is spent under load.
//
// Span attributes intentionally omit the cache key value — keys can be
// PII (user IDs, session tokens). Only `cache.key.length` is recorded.
// Callers needing the key value should add their own outer span before
// invoking the dist backend.
//
// Pass otel.GetTracerProvider() to inherit the application's globally
// registered provider, or supply a custom *sdktrace.TracerProvider to
// route dist spans to a dedicated exporter. nil is treated as "no
// change" — useful for conditional option building.
//
// Library default (no option call) installs a no-op tracer, so library
// code emits no spans unless the caller opts in.
func WithDistTracerProvider(tp trace.TracerProvider) DistMemoryOption {
	return func(dm *DistMemory) {
		if tp != nil {
			dm.tracer = tp.Tracer(distTracerName)
			dm.traced = true
		}
	}
}

// WithDistMeterProvider supplies an OpenTelemetry MeterProvider for the
// dist backend. When set, NewDistMemory registers an observable
// instrument for every field on DistMetrics — counters for cumulative
// totals (writes, forwards, hints, rebalance batches, etc.), gauges for
// current state (active tombstones, hint queue size, alive/suspect/dead
// member counts) and last-operation latencies (merkle build/diff/fetch
// nanoseconds, last rebalance/auto-sync duration). Instrument names use
// the `dist.` prefix so a Prometheus exporter can route them under a
// dedicated subsystem.
//
// A single registered callback drives all instruments: on each
// collection cycle it takes one Metrics() snapshot and observes every
// instrument from that snapshot. There is no per-operation overhead
// when a real meter is configured beyond the existing atomic counters
// the dist backend already maintains.
//
// Pass otel.GetMeterProvider() to inherit the application's globally
// registered provider, or supply a custom MeterProvider built via the
// otel/sdk/metric package (typically wrapping a Prometheus exporter or
// OTLP pipeline). nil is treated as "no change" — useful for
// conditional option building.
//
// Library default (no option call) installs a no-op meter, so library
// code emits no metrics unless the caller opts in.
func WithDistMeterProvider(mp metric.MeterProvider) DistMemoryOption {
	return func(dm *DistMemory) {
		if mp != nil {
			dm.meter = mp.Meter(distTracerName)
		}
	}
}

// NewDistMemory creates a new DistMemory backend.
func NewDistMemory(ctx context.Context, opts ...DistMemoryOption) (IBackend[DistMemory], error) {
	// Derive a server-lifetime context from the caller's ctx so that:
	//   1. If the caller cancels their ctx, our background work and HTTP
	//      handlers see it (chains via WithCancel parent).
	//   2. Stop() can independently cancel without touching the caller's
	//      ctx — gives operators a deterministic shutdown signal even
	//      when they pass context.Background().
	lifeCtx, lifeCancel := context.WithCancel(ctx)

	dm := &DistMemory{
		shardCount:       defaultDistShardCount,
		replication:      1,
		readConsistency:  ConsistencyOne,
		writeConsistency: ConsistencyQuorum,
		// Tombstones are collected by default: kept forever, every delete
		// would hold memory for the life of the process.
		tombstoneTTL:      defaultTombstoneTTL,
		tombstoneSweepInt: defaultTombstoneSweep,
		latency:           newDistLatencyCollector(),
		lifeCtx:           lifeCtx,
		lifeCancel:        lifeCancel,
	}
	for _, opt := range opts {
		opt(dm)
	}

	// Reject incoherent auth configs (e.g. ClientSign-only) before
	// any subsystem captures the policy. validate returns
	// sentinel.ErrInsecureAuthConfig for the misconfiguration that
	// previously caused silent inbound bypass.
	authErr := dm.httpAuth.validate()
	if authErr != nil {
		lifeCancel()

		return nil, authErr
	}

	dm.installTelemetryDefaults()
	dm.settleLimits()
	dm.ensureShardConfig()
	dm.initMembershipIfNeeded()
	dm.settleRebalanceBase()

	// Pass the lifecycle ctx to subsystems that capture it (HTTP handlers,
	// background loops). The constructor ctx is used only for operations
	// that must complete during NewDistMemory itself (e.g. listener bind).
	startErr := dm.tryStartHTTP(ctx)
	if startErr != nil {
		lifeCancel()

		return nil, startErr
	}

	dm.joinSeedsOnStart(ctx)
	dm.logClusterJoin()
	dm.startBackgroundWork(lifeCtx)

	return dm, nil
}

// NewDistMemoryWithConfig builds a DistMemory from options. The cfg
// argument is not read.
//
// Deprecated: use NewDistMemory. This constructor was meant to accept a
// configuration struct but could never recognize one, and it lowered the
// write consistency to ONE as a side effect of trying. It now behaves
// exactly like NewDistMemory(ctx, opts...).
func NewDistMemoryWithConfig(ctx context.Context, _ any, opts ...DistMemoryOption) (IBackend[DistMemory], error) {
	return NewDistMemory(ctx, opts...)
}

// ensureShardConfig initializes shards respecting configured shardCount.
// helper methods relocated after exported methods for lint ordering.

// Count returns total items across shards.
func (dm *DistMemory) Count(_ context.Context) int { return dm.itemsHeld() }

// Get fetches item.
func (dm *DistMemory) Get(ctx context.Context, key string) (*cache.Item, bool) {
	if !dm.traced {
		start := time.Now()
		item, hit := dm.getImpl(ctx, key)

		if dm.latency != nil {
			dm.latency.observe(opGet, time.Since(start))
		}

		return item, hit
	}

	ctx, span := dm.tracer.Start(
		ctx, "dist.get",
		trace.WithAttributes(
			attribute.Int("cache.key.length", len(key)),
			attribute.String("dist.consistency", dm.readConsistency.String()),
		),
	)
	defer span.End()

	start := time.Now()
	item, hit := dm.getImpl(ctx, key)

	span.SetAttributes(attribute.Bool("cache.hit", hit))

	if dm.latency != nil {
		dm.latency.observe(opGet, time.Since(start))
	}

	return item, hit
}

// Set stores item.
func (dm *DistMemory) Set(ctx context.Context, item *cache.Item) error {
	validateErr := item.Valid()
	if validateErr != nil {
		return validateErr
	}

	if len(item.Key) > MaxDistKeyBytes {
		return sentinel.ErrKeyTooLong
	}

	// The key outlives this call: it becomes a map key in the store and
	// travels with hints and rebalance records. Callers such as HTTP
	// handlers often pass a string backed by a buffer their framework
	// reuses for the next request, so take a private copy once, here.
	item.Key = strings.Clone(item.Key)

	if !dm.traced {
		start := time.Now()
		err := dm.setImpl(ctx, item, noop.Span{})

		if dm.latency != nil {
			dm.latency.observe(opSet, time.Since(start))
		}

		return err
	}

	ctx, span := dm.tracer.Start(
		ctx, "dist.set",
		trace.WithAttributes(
			attribute.Int("cache.key.length", len(item.Key)),
			attribute.String("dist.consistency", dm.writeConsistency.String()),
		),
	)
	defer span.End()

	start := time.Now()

	err := dm.setImpl(ctx, item, span)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}

	if dm.latency != nil {
		dm.latency.observe(opSet, time.Since(start))
	}

	return err
}

// --- Consistency helper methods. ---

// List returns a copy of every live item held on this node, with the
// given filters applied in order. It reports local contents only —
// including replicas held for other primaries — and never items whose
// TTL has elapsed.
func (dm *DistMemory) List(_ context.Context, filters ...IFilter) ([]*cache.Item, error) {
	items := make([]*cache.Item, 0, listPrealloc)
	now := time.Now()

	for _, s := range dm.shards {
		for _, it := range s.items.All() {
			if expiredAt(it, now) {
				continue
			}

			cloned := *it

			items = append(items, &cloned)
		}
	}

	return applyFilters(constants.DistMemoryBackend, items, filters)
}

// Remove deletes keys.
func (dm *DistMemory) Remove(ctx context.Context, keys ...string) error {
	if !dm.traced {
		start := time.Now()
		err := dm.removeImpl(ctx, keys)

		if dm.latency != nil {
			dm.latency.observe(opRemove, time.Since(start))
		}

		return err
	}

	ctx, span := dm.tracer.Start(
		ctx, "dist.remove",
		trace.WithAttributes(attribute.Int("dist.keys.count", len(keys))),
	)
	defer span.End()

	start := time.Now()

	err := dm.removeImpl(ctx, keys)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}

	if dm.latency != nil {
		dm.latency.observe(opRemove, time.Since(start))
	}

	return err
}

// LocalItem returns a copy of the live item this node holds for key,
// ignoring ownership and never consulting other nodes. Unlike Get it
// cannot be satisfied by a peer, which makes it the right probe for
// "did this replica actually receive the write".
func (dm *DistMemory) LocalItem(key string) (*cache.Item, bool) {
	return dm.loadLocal(key)
}

// LocalContains returns true if key exists in local shard (ignores ownership).
func (dm *DistMemory) LocalContains(key string) bool {
	_, ok := dm.shardFor(key).items.Get(key)

	return ok
}

// Touch updates the last access time and access count for a key.
func (dm *DistMemory) Touch(_ context.Context, key string) bool {
	return dm.shardFor(key).items.Touch(key)
}

// DebugDropLocal removes a key only from the local shard (for tests / read-repair validation).
func (dm *DistMemory) DebugDropLocal(key string) { dm.shardFor(key).items.Remove(key) }

// DebugInject stores an item directly into the local shard (no replication / ownership checks) for tests.
func (dm *DistMemory) DebugInject(it *cache.Item) {
	if it == nil {
		return
	}

	sh := dm.shardFor(it.Key)

	// Test helper: injecting an item states the intent to have it
	// present, so any tombstone is cleared and the item is planted as-is,
	// bypassing the version comparison every other path applies.
	sh.mu.Lock()

	if _, ok := sh.tombs[it.Key]; ok {
		delete(sh.tombs, it.Key)
		dm.metrics.tombstonesActive.Add(-1)
	}

	sh.items.Set(it.Key, it)
	sh.mu.Unlock()

	// Every other way in refuses a key this node does not own, so the
	// rebalancer only looks at the keys again when the ring changes. A
	// key planted here may be out of place with the ring as it is: have
	// the next tick walk the keys.
	dm.rebalance.sweep.Store(true)
}

// LocalNodeID returns this instance's node ID (testing helper).
func (dm *DistMemory) LocalNodeID() cluster.NodeID { return dm.localNode.ID }

// LocalNodeAddr returns the configured node address (host:port) used by HTTP server.
func (dm *DistMemory) LocalNodeAddr() string {
	return dm.nodeAddr
}

// SetLocalNode manually sets the local node (testing helper before starting HTTP).
func (dm *DistMemory) SetLocalNode(node *cluster.Node) {
	dm.localNode = node
	if dm.nodeAddr == "" && node != nil {
		dm.nodeAddr = node.Address
	}

	if dm.membership != nil && node != nil {
		dm.membership.Upsert(node)
	}
}

// DebugOwners returns current owners slice for a key (for tests).
func (dm *DistMemory) DebugOwners(key string) []cluster.NodeID {
	if dm.ring == nil {
		return nil
	}

	return dm.ring.Lookup(key)
}

// Transport interfaces & in-process implementation are defined in dist_transport.go

// distMetrics holds internal counters (best-effort, not atomic snapshot consistent).
type distMetrics struct {
	forwardGet                   atomic.Int64
	forwardSet                   atomic.Int64
	forwardRemove                atomic.Int64
	replicaFanoutSet             atomic.Int64
	replicaFanoutRemove          atomic.Int64
	readRepair                   atomic.Int64
	readRepairBatched            atomic.Int64 // repairs dispatched via the batched flush path
	readRepairCoalesced          atomic.Int64 // repairs short-circuited because a queued entry already covered the (peer, key)
	replicaGetMiss               atomic.Int64
	heartbeatSuccess             atomic.Int64
	heartbeatFailure             atomic.Int64
	indirectProbeSuccess         atomic.Int64 // indirect probes that succeeded (target reachable via relay)
	indirectProbeFailure         atomic.Int64 // indirect probes that failed (relay confirmed target unreachable)
	indirectProbeRefuted         atomic.Int64 // direct probe failed but indirect probe succeeded — target reachable, caller's network was the issue
	drains                       atomic.Int64 // number of drain transitions observed on this node (one-way, so 0 or 1 in normal use)
	nodesSuspect                 atomic.Int64 // number of times a node transitioned to suspect
	nodesDead                    atomic.Int64 // peers declared dead and taken off the ring
	nodesRemoved                 atomic.Int64 // dead peers forgotten once their retention has passed
	versionConflicts             atomic.Int64 // times a newer version (or tie-broken origin) replaced previous candidate
	versionTieBreaks             atomic.Int64 // subset of conflicts decided by origin tie-break
	readPrimaryPromote           atomic.Int64 // times read path skipped unreachable primary and promoted next owner
	hintedQueued                 atomic.Int64 // hints queued (both sources)
	hintedReplayed               atomic.Int64 // hints successfully replayed
	hintedExpired                atomic.Int64 // hints expired before delivery
	hintedDropped                atomic.Int64 // hints refused because the target node's queue is at its per-node cap
	hintedGlobalDropped          atomic.Int64 // hints dropped due to global caps (count/bytes)
	hintedBytes                  atomic.Int64 // approximate total bytes currently queued (best-effort)
	migrationHintQueued          atomic.Int64 // subset of hintedQueued: rebalance migration source only
	migrationHintReplayed        atomic.Int64 // subset of hintedReplayed: migration-source hints that drained
	migrationHintExpired         atomic.Int64 // subset of hintedExpired: migration-source hints aged out
	migrationHintDropped         atomic.Int64 // migration-source hints dropped by global cap overflow (replay errors no longer bump this)
	migrationHintLastAgeNanos    atomic.Int64 // queue residency of the most-recently-replayed migration hint (ns)
	merkleSyncs                  atomic.Int64 // merkle sync operations completed
	merkleKeysPulled             atomic.Int64 // keys applied during sync
	merkleBuildNanos             atomic.Int64 // last build duration (ns)
	merkleDiffNanos              atomic.Int64 // last diff duration (ns)
	merkleFetchNanos             atomic.Int64 // last remote fetch duration (ns)
	autoSyncLoops                atomic.Int64 // number of auto-sync ticks executed
	tombstonesActive             atomic.Int64 // approximate active tombstones
	tombstonesPurged             atomic.Int64 // cumulative purged tombstones
	evictions                    atomic.Int64 // items this node evicted to stay within its capacity
	evictionsFromPeers           atomic.Int64 // items dropped because another owner evicted them
	writeQuorumFailures          atomic.Int64 // number of write operations that failed quorum
	refusedClusterTooSmall       atomic.Int64 // reads, writes and deletes not coordinated because the node saw fewer members than its minimum
	writeAcks                    atomic.Int64 // cumulative replica write acks (includes primary)
	writeAttempts                atomic.Int64 // total write operations attempted (Set)
	writeForwardPromotion        atomic.Int64 // times a Set forward to primary failed and the local replica self-promoted
	writeApplyRefused            atomic.Int64 // forwarded writes and deletes refused because this node does not own the key (sender's ring view differs)
	rebalancedKeys               atomic.Int64 // keys migrated during rebalancing
	rebalanceBatches             atomic.Int64 // number of batches processed
	rebalanceThrottle            atomic.Int64 // times rebalance was throttled due to concurrency limits
	rebalanceLastNanos           atomic.Int64 // duration of the last rebalance pass (ns)
	rebalanceScans               atomic.Int64 // walks over the local keys made by the rebalancer
	rebalanceReplicaDiff         atomic.Int64 // keys sent to members that became owners of them
	rebalanceReplicaDiffThrottle atomic.Int64 // passes cut short by the per-tick limit on those sends
	rebalancedPrimary            atomic.Int64 // number of keys whose primary ownership changed (migrations to new primary)
}

// DistMetrics snapshot.
type DistMetrics struct {
	ForwardGet                   int64
	ForwardSet                   int64
	ForwardRemove                int64
	ReplicaFanoutSet             int64
	ReplicaFanoutRemove          int64
	ReadRepair                   int64
	ReadRepairBatched            int64 // subset of ReadRepair dispatched via the async coalescer
	ReadRepairCoalesced          int64 // repairs short-circuited by the coalescer (duplicate same-version entries)
	ReplicaGetMiss               int64
	HeartbeatSuccess             int64
	HeartbeatFailure             int64
	IndirectProbeSuccess         int64
	IndirectProbeFailure         int64
	IndirectProbeRefuted         int64
	Drains                       int64
	NodesSuspect                 int64
	NodesDead                    int64
	NodesRemoved                 int64
	VersionConflicts             int64
	VersionTieBreaks             int64
	ReadPrimaryPromote           int64
	HintedQueued                 int64
	HintedReplayed               int64
	HintedExpired                int64
	HintedDropped                int64
	HintedGlobalDropped          int64
	HintedBytes                  int64
	MigrationHintQueued          int64 // subset of HintedQueued attributable to rebalance migrations
	MigrationHintReplayed        int64 // subset of HintedReplayed for migration hints
	MigrationHintExpired         int64 // subset of HintedExpired for migration hints
	MigrationHintDropped         int64 // subset of HintedDropped + HintedGlobalDropped for migration hints
	MigrationHintLastAgeNanos    int64 // queue residency of the most-recently-replayed migration hint (ns)
	MerkleSyncs                  int64
	MerkleKeysPulled             int64
	MerkleBuildNanos             int64
	MerkleDiffNanos              int64
	MerkleFetchNanos             int64
	AutoSyncLoops                int64
	LastAutoSyncNanos            int64
	LastAutoSyncError            string
	AutoSyncCleanTicks           int64 // cumulative ticks where every peer returned no divergence
	AutoSyncBackoffFactor        int64 // current adaptive-backoff multiplier (1 when disabled or freshly reset)
	ChaosDrops                   int64 // transport calls dropped by configured Chaos (test-only; zero in prod)
	ChaosLatencies               int64 // transport calls that had latency injected by Chaos (test-only)
	TombstonesActive             int64
	TombstonesPurged             int64
	Evictions                    int64 // items this node evicted to stay within its capacity
	EvictionsFromPeers           int64 // items dropped because another owner evicted them
	WriteQuorumFailures          int64
	RefusedClusterTooSmall       int64 // reads, writes and deletes not coordinated because the node saw fewer members than its minimum
	WriteAcks                    int64
	WriteAttempts                int64
	WriteForwardPromotion        int64
	WriteApplyRefused            int64
	RebalancedKeys               int64
	RebalanceBatches             int64
	RebalanceThrottle            int64
	RebalanceLastNanos           int64 // duration of the last rebalance pass
	RebalanceScans               int64 // walks over the local keys made by the rebalancer
	RebalancedReplicaDiff        int64
	RebalanceReplicaDiffThrottle int64
	RebalancedPrimary            int64
	MembershipVersion            uint64 // current membership version (incremented on changes)
	MembersAlive                 int64  // current alive members
	MembersSuspect               int64  // current suspect members
	MembersDead                  int64  // current dead members
	MembersLeft                  int64  // members that were decommissioned and are still remembered
}

// Metrics returns a snapshot of distributed metrics.
func (dm *DistMemory) Metrics() DistMetrics {
	memSnap := dm.membershipSnapshot()

	return DistMetrics{
		ForwardGet:                   dm.metrics.forwardGet.Load(),
		ForwardSet:                   dm.metrics.forwardSet.Load(),
		ForwardRemove:                dm.metrics.forwardRemove.Load(),
		ReplicaFanoutSet:             dm.metrics.replicaFanoutSet.Load(),
		ReplicaFanoutRemove:          dm.metrics.replicaFanoutRemove.Load(),
		ReadRepair:                   dm.metrics.readRepair.Load(),
		ReadRepairBatched:            dm.metrics.readRepairBatched.Load(),
		ReadRepairCoalesced:          dm.metrics.readRepairCoalesced.Load(),
		ReplicaGetMiss:               dm.metrics.replicaGetMiss.Load(),
		HeartbeatSuccess:             dm.metrics.heartbeatSuccess.Load(),
		HeartbeatFailure:             dm.metrics.heartbeatFailure.Load(),
		IndirectProbeSuccess:         dm.metrics.indirectProbeSuccess.Load(),
		IndirectProbeFailure:         dm.metrics.indirectProbeFailure.Load(),
		IndirectProbeRefuted:         dm.metrics.indirectProbeRefuted.Load(),
		Drains:                       dm.metrics.drains.Load(),
		NodesSuspect:                 dm.metrics.nodesSuspect.Load(),
		NodesDead:                    dm.metrics.nodesDead.Load(),
		NodesRemoved:                 dm.metrics.nodesRemoved.Load(),
		VersionConflicts:             dm.metrics.versionConflicts.Load(),
		VersionTieBreaks:             dm.metrics.versionTieBreaks.Load(),
		ReadPrimaryPromote:           dm.metrics.readPrimaryPromote.Load(),
		HintedQueued:                 dm.metrics.hintedQueued.Load(),
		HintedReplayed:               dm.metrics.hintedReplayed.Load(),
		HintedExpired:                dm.metrics.hintedExpired.Load(),
		HintedDropped:                dm.metrics.hintedDropped.Load(),
		HintedGlobalDropped:          dm.metrics.hintedGlobalDropped.Load(),
		HintedBytes:                  dm.metrics.hintedBytes.Load(),
		MigrationHintQueued:          dm.metrics.migrationHintQueued.Load(),
		MigrationHintReplayed:        dm.metrics.migrationHintReplayed.Load(),
		MigrationHintExpired:         dm.metrics.migrationHintExpired.Load(),
		MigrationHintDropped:         dm.metrics.migrationHintDropped.Load(),
		MigrationHintLastAgeNanos:    dm.metrics.migrationHintLastAgeNanos.Load(),
		MerkleSyncs:                  dm.metrics.merkleSyncs.Load(),
		MerkleKeysPulled:             dm.metrics.merkleKeysPulled.Load(),
		MerkleBuildNanos:             dm.metrics.merkleBuildNanos.Load(),
		MerkleDiffNanos:              dm.metrics.merkleDiffNanos.Load(),
		MerkleFetchNanos:             dm.metrics.merkleFetchNanos.Load(),
		AutoSyncLoops:                dm.metrics.autoSyncLoops.Load(),
		LastAutoSyncNanos:            dm.lastAutoSyncDuration.Load(),
		LastAutoSyncError:            dm.lastSyncError(),
		AutoSyncCleanTicks:           dm.autoSyncCleanTicks.Load(),
		AutoSyncBackoffFactor:        dm.autoSyncBackoffFactor.Load(),
		ChaosDrops:                   dm.chaos.Drops(),
		ChaosLatencies:               dm.chaos.Latencies(),
		TombstonesActive:             dm.metrics.tombstonesActive.Load(),
		TombstonesPurged:             dm.metrics.tombstonesPurged.Load(),
		Evictions:                    dm.metrics.evictions.Load(),
		EvictionsFromPeers:           dm.metrics.evictionsFromPeers.Load(),
		WriteQuorumFailures:          dm.metrics.writeQuorumFailures.Load(),
		RefusedClusterTooSmall:       dm.metrics.refusedClusterTooSmall.Load(),
		WriteAcks:                    dm.metrics.writeAcks.Load(),
		WriteAttempts:                dm.metrics.writeAttempts.Load(),
		WriteForwardPromotion:        dm.metrics.writeForwardPromotion.Load(),
		WriteApplyRefused:            dm.metrics.writeApplyRefused.Load(),
		RebalancedKeys:               dm.metrics.rebalancedKeys.Load(),
		RebalanceBatches:             dm.metrics.rebalanceBatches.Load(),
		RebalanceThrottle:            dm.metrics.rebalanceThrottle.Load(),
		RebalanceLastNanos:           dm.metrics.rebalanceLastNanos.Load(),
		RebalanceScans:               dm.metrics.rebalanceScans.Load(),
		RebalancedReplicaDiff:        dm.metrics.rebalanceReplicaDiff.Load(),
		RebalanceReplicaDiffThrottle: dm.metrics.rebalanceReplicaDiffThrottle.Load(),
		RebalancedPrimary:            dm.metrics.rebalancedPrimary.Load(),
		MembershipVersion:            memSnap.version,
		MembersAlive:                 memSnap.alive,
		MembersSuspect:               memSnap.suspect,
		MembersDead:                  memSnap.dead,
		MembersLeft:                  memSnap.left,
	}
}

// DistMembershipSnapshot returns lightweight membership view (states & version).
func (dm *DistMemory) DistMembershipSnapshot() map[string]any {
	if dm.membership == nil {
		return nil
	}

	states := dm.membership.Counts()
	counts := map[string]int{"alive": states.Alive, "suspect": states.Suspect, "dead": states.Dead, "left": states.Left}

	return map[string]any{
		"version": dm.membership.Version(),
		"counts":  counts,
	}
}

// LatencyHistograms returns a snapshot of latency bucket counts per operation (ns buckets; last bucket +Inf).
func (dm *DistMemory) LatencyHistograms() map[string][]uint64 {
	if dm.latency == nil {
		return nil
	}

	return dm.latency.snapshot()
}

// Stop terminates every background goroutine started by NewDistMemory and
// shuts down the optional HTTP server. Idempotent and safe to call concurrently
// — repeat calls are no-ops. Tests SHOULD register Stop via t.Cleanup to avoid
// goroutine leaks across `-count=N` iterations under -race.
func (dm *DistMemory) Stop(ctx context.Context) error {
	if !dm.stopped.CompareAndSwap(false, true) {
		return nil
	}

	// Cancelling the lifecycle context ends every background loop and
	// every call they have in flight; wait for them before tearing down
	// what they use.
	if dm.lifeCancel != nil {
		dm.lifeCancel()
	}

	dm.waitForLoops(ctx)

	if dm.repairQueue != nil {
		// Drain pending entries before returning so a clean shutdown
		// dispatches in-flight repairs rather than dropping them.
		// stop() blocks until the flusher goroutine emits its final
		// flushAll and exits.
		dm.repairQueue.stop()
	}

	if closer, ok := dm.loadTransport().(idleConnCloser); ok {
		closer.closeIdleConnections()
	}

	// Unregister the OTel metric callback before tearing down the HTTP
	// server so the SDK does not invoke a callback against a
	// half-stopped DistMemory (Metrics() reads membership which is
	// still safe, but the snapshot would be misleading). Errors are
	// logged, not propagated — Stop is idempotent and the unregister
	// path is best-effort.
	if dm.metricRegistration != nil {
		err := dm.metricRegistration.Unregister()
		if err != nil {
			dm.logger.Error("dist meter: callback unregister failed", slog.Any("err", err))
		}

		dm.metricRegistration = nil
	}

	if dm.httpServer != nil {
		err := dm.httpServer.stop(ctx) // best-effort

		dm.httpServer = nil

		if err != nil {
			return err
		}
	}

	return nil
}

// Drain marks this node for graceful shutdown: future Set/Remove
// return sentinel.ErrDraining, /health reports HTTP 503 so external
// load balancers stop routing traffic, and the operator should
// follow up with Stop after Drain has settled. Get continues to
// serve so in-flight reads complete with consistent data.
//
// Drain is one-way and idempotent — the second call is a no-op
// (returns nil). Operators clear it by restarting the process.
//
// Returns nil today; the signature retains an error so future
// versions can wait for active replication fan-out to flush before
// returning (Phase B's hint queue makes that meaningful) without a
// breaking change.
func (dm *DistMemory) Drain(_ context.Context) error {
	if !dm.draining.CompareAndSwap(false, true) {
		return nil // already draining
	}

	dm.metrics.drains.Add(1)

	dm.logger.Info(
		"dist node draining",
		slog.String("addr", dm.nodeAddr),
	)

	return nil
}

// IsDraining reports whether Drain has been called on this node.
// Operator helper for dashboards / readiness probes that want to
// surface drain state independently of the dist HTTP endpoint.
func (dm *DistMemory) IsDraining() bool { return dm.draining.Load() }

// --- Sync helper methods (placed after exported methods to satisfy ordering linter) ---

// IsOwner reports whether this node is an owner (primary or replica) for key.
// Exported for tests / external observability (thin wrapper over internal logic).
func (dm *DistMemory) IsOwner(key string) bool {
	return dm.ownsKeyInternal(key)
}

// startRepairQueueIfEnabled builds + starts the read-repair queue
// when WithDistReadRepairBatch was set with a non-zero interval +
// batch size. The queue holds a closure over loadTransport so it
// always sees the currently-active transport (including chaos-wrapped
// or post-Stop nil transports).
func (dm *DistMemory) startRepairQueueIfEnabled(ctx context.Context) {
	if dm.repairBatchInterval <= 0 || dm.repairBatchSize <= 0 {
		return
	}

	dm.repairQueue = newRepairQueue(
		dm.repairBatchInterval,
		dm.repairBatchSize,
		dm.loadTransport,
		&dm.metrics,
		dm.logger,
	)
	dm.repairQueue.start(ctx)

	dm.logger.Info(
		"read-repair batching enabled",
		slog.Duration("interval", dm.repairBatchInterval),
		slog.Int("max_batch_size", dm.repairBatchSize),
	)
}

// waitForLoops waits for the goroutines that end with lifeCtx, or until
// ctx gives up on them.
func (dm *DistMemory) waitForLoops(ctx context.Context) {
	done := make(chan struct{})

	go func() {
		dm.loops.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-ctx.Done():
		dm.logger.Warn("stop: background loops still running when the deadline passed")
	}
}

// logClusterJoin emits a single structured line summarizing the cluster
// shape this node is about to join. The most operator-visible event in
// the cluster lifecycle: one log per node startup that captures every
// knob that affects placement and replication (so log archaeology can
// reconstruct what shape the cluster believed itself to have when a
// given node booted).
func (dm *DistMemory) logClusterJoin() {
	if dm.logger == nil {
		return
	}

	peers := []string{}
	if dm.membership != nil {
		for _, n := range dm.membership.List() {
			if dm.localNode != nil && n.ID == dm.localNode.ID {
				continue
			}

			peers = append(peers, fmt.Sprintf("%s@%s", n.ID, n.Address))
		}
	}

	nodeID := ""
	nodeAddr := ""

	if dm.localNode != nil {
		nodeID = string(dm.localNode.ID)
		nodeAddr = dm.localNode.Address
	}

	dm.logger.Info(
		"cluster join: node starting",
		slog.String("node_id", nodeID),
		slog.String("node_addr", nodeAddr),
		slog.Int("replication", dm.replication),
		slog.Int("virtual_nodes", dm.virtualNodes),
		slog.Int("peers_known", len(peers)),
		slog.Any("peers", peers),
		slog.Duration("heartbeat_interval", dm.hbInterval),
		slog.Duration("rebalance_interval", dm.rebalanceInterval),
		slog.Duration("gossip_interval", dm.gossipInterval),
		slog.Duration("auto_sync_interval", dm.autoSyncInterval),
	)
}

// distMembershipSnap is the result of membershipSnapshot — bundled
// into a struct because returning four scalars hits the per-function
// result-count lint cap.
type distMembershipSnap struct {
	version uint64
	alive   int64
	suspect int64
	dead    int64
	left    int64
}

// lastSyncError returns the error of the last background sync that
// failed, or the empty string.
func (dm *DistMemory) lastSyncError() string {
	if recorded, ok := dm.lastAutoSyncError.Load().(string); ok {
		return recorded
	}

	return ""
}

// membershipSnapshot returns the current membership version plus the
// count of alive/suspect/dead members. Extracted from Metrics() to
// keep that method under the function-length lint cap.
func (dm *DistMemory) membershipSnapshot() distMembershipSnap {
	if dm.membership == nil {
		return distMembershipSnap{}
	}

	counts := dm.membership.Counts()

	return distMembershipSnap{
		version: dm.membership.Version(),
		alive:   int64(counts.Alive),
		suspect: int64(counts.Suspect),
		dead:    int64(counts.Dead),
		left:    int64(counts.Left),
	}
}

// loadTransport returns the currently configured transport, or nil. Safe to
// call concurrently with storeTransport.
func (dm *DistMemory) loadTransport() DistTransport {
	if slot := dm.transport.Load(); slot != nil {
		return slot.t
	}

	return nil
}

// storeTransport replaces the active transport. Safe to call concurrently
// with loadTransport.
//
// When a Chaos is configured via WithDistChaos, the supplied transport is
// transparently wrapped before being stored — every chaos roll happens
// inside the wrapper so callers (Forward*, Health, Gossip, Sync)
// don't have to know chaos exists. Double-wrapping is detected and
// short-circuited, so this is safe to call from option appliers in any
// order.
func (dm *DistMemory) storeTransport(t DistTransport) {
	if dm.chaos != nil && t != nil {
		if _, already := t.(*chaosTransport); !already {
			t = newChaosTransport(t, dm.chaos)
		}
	}

	dm.transport.Store(&distTransportSlot{t: t})
}

// ensureShardConfig initializes shards respecting configured shardCount.
func (dm *DistMemory) ensureShardConfig() {
	if dm.shardCount <= 0 {
		dm.shardCount = defaultDistShardCount
	}

	dm.shardCountU, _ = converters.SafeUint64FromInt(dm.shardCount) // shardCount is positive here

	for len(dm.shards) < dm.shardCount { // grow
		dm.shards = append(dm.shards,
			&distShard{
				items:     cache.New(),
				tombs:     make(map[string]tombstone),
				removedAt: make(map[string]time.Time),
			})
	}
}

// tryStartHTTP starts the internal HTTP listener and transport when the
// node has an address to listen on and was not given a transport.
//
// The bind ctx (parameter) controls the listener.Listen call only; the
// server stores dm.lifeCtx as its handler-side operation context, so
// in-flight backend work observes Stop's cancellation independent of
// the constructor ctx the caller supplied.
//
// A node that cannot bind its peer address is not a member of anything:
// it would run, accept client writes and never hear from or reach a
// peer. The failure is returned so construction fails instead.
func (dm *DistMemory) tryStartHTTP(ctx context.Context) error {
	if dm.loadTransport() != nil || dm.nodeAddr == "" {
		return nil
	}

	// An address that is not host:port names the node without asking it
	// to listen: in-process clusters and single nodes are built that
	// way. Only an address that could be listened on and cannot be bound
	// is a failure.
	if !listenable(dm.nodeAddr) {
		dm.logger.Info(
			"node address is not host:port; running without a peer listener",
			slog.String("addr", dm.nodeAddr),
		)

		return nil
	}

	// Resolve once so server and auto-created client share the same
	// timeouts / body caps — a request that the server would reject as
	// too large is also one the client should not attempt to send.
	limits := dm.httpLimits.withDefaults()

	server := newDistHTTPServer(dm.nodeAddr, limits, dm.httpAuth)

	server.ctx = dm.lifeCtx // handler-side cancellation tied to Stop
	server.logger = dm.logger
	server.values = wireValues{serializer: dm.serializer}

	err := server.start(ctx, dm)
	if err != nil {
		dm.logger.Error(
			"dist HTTP listener bind failed",
			slog.String("addr", dm.nodeAddr),
			slog.Any("err", err),
		)

		return ewrap.Wrapf(err, "dist node %s: listen on %s", dm.localNode.ID, dm.nodeAddr)
	}

	dm.httpServer = server

	dm.logger.Info(
		"dist HTTP listener started",
		slog.String("addr", dm.nodeAddr),
		slog.String("advertised_as", dm.localNode.Address),
		slog.Bool("tls", limits.TLSConfig != nil),
		slog.Bool("auth", dm.httpAuth.inboundConfigured()),
	)

	resolver := dm.makePeerURLResolver(limits)

	transport := NewDistHTTPTransportWithAuth(limits, dm.httpAuth, resolver)
	transport.SetSerializer(dm.serializer)

	dm.storeTransport(transport)

	return nil
}

// listenable reports whether addr has the host:port shape of an address
// a listener can be bound to.
func listenable(addr string) bool {
	_, _, err := net.SplitHostPort(addr)

	return err == nil
}

// makePeerURLResolver returns a resolver that maps node IDs to base URLs.
// The scheme follows whether TLS is configured: https:// when
// limits.TLSConfig is non-nil, http:// otherwise.
func (dm *DistMemory) makePeerURLResolver(limits DistHTTPLimits) func(string) (string, bool) {
	scheme := schemeHTTP + "://"
	if limits.TLSConfig != nil {
		scheme = schemeHTTPS + "://"
	}

	return func(nodeID string) (string, bool) {
		if dm.membership != nil {
			if addr, ok := dm.membership.Address(cluster.NodeID(nodeID)); ok {
				return scheme + addr, true
			}
		}

		if dm.localNode != nil && string(dm.localNode.ID) == nodeID {
			return scheme + dm.localNode.Address, true
		}

		return "", false
	}
}

// lookupOwners returns ring owners slice for a key (nil if no ring).
func (dm *DistMemory) lookupOwners(key string) []cluster.NodeID {
	if dm.ring == nil {
		return nil
	}

	return dm.ring.Lookup(key)
}

// requiredAcks computes required acknowledgements for given consistency level.
func (*DistMemory) requiredAcks(total int, lvl ConsistencyLevel) int {
	//nolint:revive
	switch lvl {
	case ConsistencyAll:
		return total
	case ConsistencyQuorum:
		return (total / 2) + 1
	case ConsistencyOne:
		return 1 // identical-switch-branches kept for clarity.
	default:
		return 1
	}
}

// --- Internal helpers (after exported methods) ---

// hashKey returns shard index for key.
func (dm *DistMemory) hashKey(key string) int {
	h := fnv.New32a()

	_, _ = h.Write([]byte(key)) // hash write cannot error per docs

	return int(h.Sum32()) % dm.shardCount
}

func (dm *DistMemory) shardFor(key string) *distShard { return dm.shards[dm.hashKey(key)] }

// isOwner returns true if this instance is among ring owners (primary or replica) for key.
func (dm *DistMemory) ownsKeyInternal(key string) bool {
	if dm.ring == nil { // treat nil ring as local-only mode
		return true
	}

	// An empty ring has no owners to defer to, so the node keeps the key.
	return dm.ring.Owns(key, dm.localNode.ID) || dm.ring.Nodes() == 0
}

// distMetricSpec describes one OTel observable instrument backed by a
// field on DistMetrics. The kind selects between cumulative-counter and
// gauge semantics (OTel exporters render them differently); `get` reads
// the value from a DistMetrics snapshot.
type distMetricSpec struct {
	name    string
	desc    string
	unit    string
	counter bool // true = ObservableCounter, false = ObservableGauge
	get     func(DistMetrics) int64
}

// OTel UCUM-compatible unit annotations for the dist metrics. Pulled
// out as constants so adjacent table entries don't repeat the literal
// (and trip the goconst linter).
const (
	unitOp         = "{op}"
	unitProbe      = "{probe}"
	unitTransition = "{transition}"
	unitResolution = "{resolution}"
	unitHint       = "{hint}"
	unitBytes      = "By"
	unitSync       = "{sync}"
	unitKey        = "{key}"
	unitTick       = "{tick}"
	unitTombstone  = "{tombstone}"
	unitAck        = "{ack}"
	unitBatch      = "{batch}"
	unitEvent      = "{event}"
	unitNanos      = "ns"
	unitNode       = "{node}"
	unitVersion    = "{version}"
)

// distMetricSpecs is the registry of every DistMetrics field exposed
// via OpenTelemetry. Names are dot-separated and `dist.`-prefixed so a
// Prometheus exporter renders them as `dist_<metric>` under a single
// subsystem. New atomics on distMetrics MUST be mirrored here — the
// JSON snapshot at /dist/metrics is the human-facing surface, OTel is
// the production-pipeline surface, and divergence between them creates
// confusing operator handoffs.
//
//nolint:gochecknoglobals // package-level table is the registration source of truth; alternatives hurt readability
var distMetricSpecs = []distMetricSpec{
	// --- Routing / forwarding (cumulative) ---
	{
		name: "dist.forward.get", unit: unitOp, counter: true,
		desc: "Get requests forwarded to a remote owner",
		get:  func(m DistMetrics) int64 { return m.ForwardGet },
	},
	{
		name: "dist.forward.set", unit: unitOp, counter: true,
		desc: "Set requests forwarded to a remote primary",
		get:  func(m DistMetrics) int64 { return m.ForwardSet },
	},
	{
		name: "dist.forward.remove", unit: unitOp, counter: true,
		desc: "Remove requests forwarded to a remote primary",
		get:  func(m DistMetrics) int64 { return m.ForwardRemove },
	},
	{
		name: "dist.replica.fanout.set", unit: unitOp, counter: true,
		desc: "Replica fan-out attempts on Set",
		get:  func(m DistMetrics) int64 { return m.ReplicaFanoutSet },
	},
	{
		name: "dist.replica.fanout.remove", unit: unitOp, counter: true,
		desc: "Replica fan-out attempts on Remove",
		get:  func(m DistMetrics) int64 { return m.ReplicaFanoutRemove },
	},
	{
		name: "dist.read.repair", unit: unitOp, counter: true,
		desc: "Read-repair operations triggered by stale-replica reads",
		get:  func(m DistMetrics) int64 { return m.ReadRepair },
	},
	{
		name: "dist.read.repair.batched", unit: unitOp, counter: true,
		desc: "Read-repair operations dispatched via the async coalescer (subset of dist.read.repair)",
		get:  func(m DistMetrics) int64 { return m.ReadRepairBatched },
	},
	{
		name: "dist.read.repair.coalesced", unit: unitOp, counter: true,
		desc: "Read-repair operations short-circuited by the coalescer because a queued entry already covered the (peer, key)",
		get:  func(m DistMetrics) int64 { return m.ReadRepairCoalesced },
	},
	{
		name: "dist.replica.get.miss", unit: unitOp, counter: true,
		desc: "Reads that found an owner without a key another owner holds",
		get:  func(m DistMetrics) int64 { return m.ReplicaGetMiss },
	},
	{
		name: "dist.read.primary_promote", unit: unitOp, counter: true,
		desc: "Read path promoted to next owner after primary unreachable",
		get:  func(m DistMetrics) int64 { return m.ReadPrimaryPromote },
	},

	// --- Heartbeat / membership transitions (cumulative) ---
	{
		name: "dist.heartbeat.success", unit: unitProbe, counter: true,
		desc: "Successful heartbeat probes",
		get:  func(m DistMetrics) int64 { return m.HeartbeatSuccess },
	},
	{
		name: "dist.heartbeat.failure", unit: unitProbe, counter: true,
		desc: "Failed heartbeat probes",
		get:  func(m DistMetrics) int64 { return m.HeartbeatFailure },
	},
	{
		name: "dist.heartbeat.indirect_probe.success", unit: unitProbe, counter: true,
		desc: "Indirect probes that succeeded (relay reached target)",
		get:  func(m DistMetrics) int64 { return m.IndirectProbeSuccess },
	},
	{
		name: "dist.heartbeat.indirect_probe.failure", unit: unitProbe, counter: true,
		desc: "Indirect probes that failed (relay confirmed target unreachable)",
		get:  func(m DistMetrics) int64 { return m.IndirectProbeFailure },
	},
	{
		name: "dist.heartbeat.indirect_probe.refuted", unit: unitProbe, counter: true,
		desc: "Direct probe failed but indirect probe succeeded — caller-side network was the issue",
		get:  func(m DistMetrics) int64 { return m.IndirectProbeRefuted },
	},
	{
		name: "dist.drains", unit: unitTransition, counter: true,
		desc: "Drain transitions observed on this node (cumulative; 0 or 1 in normal use)",
		get:  func(m DistMetrics) int64 { return m.Drains },
	},
	{
		name: "dist.nodes.suspect", unit: unitTransition, counter: true,
		desc: "Cumulative peer transitions to suspect state",
		get:  func(m DistMetrics) int64 { return m.NodesSuspect },
	},
	{
		name: "dist.nodes.dead", unit: unitTransition, counter: true,
		desc: "Peers declared dead and taken off the ring",
		get:  func(m DistMetrics) int64 { return m.NodesDead },
	},
	{
		name: "dist.nodes.removed", unit: unitTransition, counter: true,
		desc: "Dead peers forgotten once their retention has passed",
		get:  func(m DistMetrics) int64 { return m.NodesRemoved },
	},

	// --- Versioning (cumulative) ---
	{
		name: "dist.version.conflicts", unit: unitResolution, counter: true,
		desc: "Version-conflict resolutions (later version replaced earlier)",
		get:  func(m DistMetrics) int64 { return m.VersionConflicts },
	},
	{
		name: "dist.version.tie_breaks", unit: unitResolution, counter: true,
		desc: "Version-conflict tie-breaks decided by origin",
		get:  func(m DistMetrics) int64 { return m.VersionTieBreaks },
	},

	// --- Hinted handoff (cumulative + bytes gauge) ---
	{
		name: "dist.hinted.queued", unit: unitHint, counter: true,
		desc: "Hints queued for unreachable peers",
		get:  func(m DistMetrics) int64 { return m.HintedQueued },
	},
	{
		name: "dist.hinted.replayed", unit: unitHint, counter: true,
		desc: "Hints successfully replayed",
		get:  func(m DistMetrics) int64 { return m.HintedReplayed },
	},
	{
		name: "dist.hinted.expired", unit: unitHint, counter: true,
		desc: "Hints expired before delivery",
		get:  func(m DistMetrics) int64 { return m.HintedExpired },
	},
	{
		name: "dist.hinted.dropped", unit: unitHint, counter: true,
		desc: "Hints refused because the target node's queue was at its per-node cap",
		get:  func(m DistMetrics) int64 { return m.HintedDropped },
	},
	{
		name: "dist.hinted.global_dropped", unit: unitHint, counter: true,
		desc: "Hints dropped due to global queue caps (count/bytes)",
		get:  func(m DistMetrics) int64 { return m.HintedGlobalDropped },
	},
	{
		name: "dist.hinted.bytes", unit: unitBytes, counter: false,
		desc: "Approximate total bytes currently queued in hints",
		get:  func(m DistMetrics) int64 { return m.HintedBytes },
	},
	{
		name: "dist.migration.queued", unit: unitHint, counter: true,
		desc: "Migration-source hints queued (subset of dist.hinted.queued from rebalance ticks)",
		get:  func(m DistMetrics) int64 { return m.MigrationHintQueued },
	},
	{
		name: "dist.migration.replayed", unit: unitHint, counter: true,
		desc: "Migration-source hints successfully delivered on replay",
		get:  func(m DistMetrics) int64 { return m.MigrationHintReplayed },
	},
	{
		name: "dist.migration.expired", unit: unitHint, counter: true,
		desc: "Migration-source hints that aged past hint TTL before delivery",
		get:  func(m DistMetrics) int64 { return m.MigrationHintExpired },
	},
	{
		name: "dist.migration.dropped", unit: unitHint, counter: true,
		desc: "Migration-source hints discarded by replay error or queue caps",
		get:  func(m DistMetrics) int64 { return m.MigrationHintDropped },
	},
	{
		name: "dist.migration.last_age_ns", unit: unitNanos, counter: false,
		desc: "Queue residency of the most-recently-replayed migration hint (ns)",
		get:  func(m DistMetrics) int64 { return m.MigrationHintLastAgeNanos },
	},

	// --- Anti-entropy (Merkle) ---
	{
		name: "dist.merkle.syncs", unit: unitSync, counter: true,
		desc: "Completed anti-entropy rounds, including those that found the peers in sync",
		get:  func(m DistMetrics) int64 { return m.MerkleSyncs },
	},
	{
		name: "dist.merkle.keys_pulled", unit: unitKey, counter: true,
		desc: "Keys applied during Merkle sync",
		get:  func(m DistMetrics) int64 { return m.MerkleKeysPulled },
	},
	{
		name: "dist.merkle.last_build_ns", unit: unitNanos, counter: false,
		desc: "Duration of last Merkle tree build",
		get:  func(m DistMetrics) int64 { return m.MerkleBuildNanos },
	},
	{
		name: "dist.merkle.last_diff_ns", unit: unitNanos, counter: false,
		desc: "Duration of last Merkle diff computation",
		get:  func(m DistMetrics) int64 { return m.MerkleDiffNanos },
	},
	{
		name: "dist.merkle.last_fetch_ns", unit: unitNanos, counter: false,
		desc: "Duration of last remote Merkle tree fetch",
		get:  func(m DistMetrics) int64 { return m.MerkleFetchNanos },
	},
	{
		name: "dist.auto_sync.loops", unit: unitTick, counter: true,
		desc: "Auto-sync ticks executed",
		get:  func(m DistMetrics) int64 { return m.AutoSyncLoops },
	},
	{
		name: "dist.auto_sync.last_ns", unit: unitNanos, counter: false,
		desc: "Duration of last auto-sync loop",
		get:  func(m DistMetrics) int64 { return m.LastAutoSyncNanos },
	},
	{
		name: "dist.auto_sync.clean_ticks", unit: unitTick, counter: true,
		desc: "Auto-sync ticks where every peer returned zero divergence (drives adaptive backoff)",
		get:  func(m DistMetrics) int64 { return m.AutoSyncCleanTicks },
	},
	{
		name: "dist.auto_sync.backoff_factor", unit: unitTick, counter: false,
		desc: "Current adaptive auto-sync backoff multiplier (1 when disabled or reset)",
		get:  func(m DistMetrics) int64 { return m.AutoSyncBackoffFactor },
	},
	{
		name: "dist.chaos.drops", unit: unitEvent, counter: true,
		desc: "Transport calls dropped by configured Chaos (test-only; zero in production)",
		get:  func(m DistMetrics) int64 { return m.ChaosDrops },
	},
	{
		name: "dist.chaos.latencies", unit: unitEvent, counter: true,
		desc: "Transport calls that had latency injected by Chaos (test-only; zero in production)",
		get:  func(m DistMetrics) int64 { return m.ChaosLatencies },
	},

	// --- Tombstones ---
	{
		name: "dist.tombstones.active", unit: unitTombstone, counter: false,
		desc: "Approximate active tombstones across all shards",
		get:  func(m DistMetrics) int64 { return m.TombstonesActive },
	},
	{
		name: "dist.tombstones.purged", unit: unitTombstone, counter: true,
		desc: "Cumulative tombstones purged by sweeper",
		get:  func(m DistMetrics) int64 { return m.TombstonesPurged },
	},

	// --- Capacity ---
	{
		name: "dist.evictions", unit: unitKey, counter: true,
		desc: "Items this node evicted to stay within its capacity",
		get:  func(m DistMetrics) int64 { return m.Evictions },
	},
	{
		name: "dist.evictions.from_peers", unit: unitKey, counter: true,
		desc: "Items dropped because another owner evicted them",
		get:  func(m DistMetrics) int64 { return m.EvictionsFromPeers },
	},

	// --- Writes / quorum ---
	{
		name: "dist.write.attempts", unit: unitOp, counter: true,
		desc: "Total Set operations attempted",
		get:  func(m DistMetrics) int64 { return m.WriteAttempts },
	},
	{
		name: "dist.write.acks", unit: unitAck, counter: true,
		desc: "Cumulative Set replica acks (includes primary)",
		get:  func(m DistMetrics) int64 { return m.WriteAcks },
	},
	{
		name: "dist.write.quorum_failures", unit: unitOp, counter: true,
		desc: "Set operations that failed quorum",
		get:  func(m DistMetrics) int64 { return m.WriteQuorumFailures },
	},
	{
		name: "dist.refused.cluster_too_small", unit: unitOp, counter: true,
		desc: "Reads, writes and deletes not coordinated because the node saw fewer members than its minimum cluster size",
		get:  func(m DistMetrics) int64 { return m.RefusedClusterTooSmall },
	},
	{
		name: "dist.write.forward_promotion", unit: unitOp, counter: true,
		desc: "Set forwards that promoted the local replica because the primary was unreachable",
		get:  func(m DistMetrics) int64 { return m.WriteForwardPromotion },
	},
	{
		name: "dist.write.apply_refused", unit: unitOp, counter: true,
		desc: "Forwarded writes and deletes refused because this node does not own the key (sender had a divergent ring view)",
		get:  func(m DistMetrics) int64 { return m.WriteApplyRefused },
	},

	// --- Rebalance ---
	{
		name: "dist.rebalance.keys", unit: unitKey, counter: true,
		desc: "Keys migrated during rebalance",
		get:  func(m DistMetrics) int64 { return m.RebalancedKeys },
	},
	{
		name: "dist.rebalance.batches", unit: unitBatch, counter: true,
		desc: "Rebalance batches processed",
		get:  func(m DistMetrics) int64 { return m.RebalanceBatches },
	},
	{
		name: "dist.rebalance.throttle", unit: unitEvent, counter: true,
		desc: "Rebalance throttle events (concurrency cap reached)",
		get:  func(m DistMetrics) int64 { return m.RebalanceThrottle },
	},
	{
		name: "dist.rebalance.last_ns", unit: unitNanos, counter: false,
		desc: "Duration of the last rebalance pass",
		get:  func(m DistMetrics) int64 { return m.RebalanceLastNanos },
	},
	{
		name: "dist.rebalance.scans", unit: unitTick, counter: true,
		desc: "Walks over the local keys made by the rebalancer",
		get:  func(m DistMetrics) int64 { return m.RebalanceScans },
	},
	{
		name: "dist.rebalance.replica_diff", unit: unitKey, counter: true,
		desc: "Keys pushed to newly added replicas (replica-only diff)",
		get:  func(m DistMetrics) int64 { return m.RebalancedReplicaDiff },
	},
	{
		name: "dist.rebalance.replica_diff_throttle", unit: unitEvent, counter: true,
		desc: "Replica-diff scans that exited early due to per-tick limit",
		get:  func(m DistMetrics) int64 { return m.RebalanceReplicaDiffThrottle },
	},
	{
		name: "dist.rebalance.primary", unit: unitKey, counter: true,
		desc: "Keys whose primary ownership changed",
		get:  func(m DistMetrics) int64 { return m.RebalancedPrimary },
	},

	// --- Membership state (gauges) ---
	{
		name: "dist.members.alive", unit: unitNode, counter: false,
		desc: "Currently alive members in the cluster",
		get:  func(m DistMetrics) int64 { return m.MembersAlive },
	},
	{
		name: "dist.members.suspect", unit: unitNode, counter: false,
		desc: "Currently suspect members in the cluster",
		get:  func(m DistMetrics) int64 { return m.MembersSuspect },
	},
	{
		name: "dist.members.dead", unit: unitNode, counter: false,
		desc: "Currently dead members in the cluster",
		get:  func(m DistMetrics) int64 { return m.MembersDead },
	},
	{
		name: "dist.members.left", unit: unitNode, counter: false,
		desc: "Members that were decommissioned and are still remembered",
		get:  func(m DistMetrics) int64 { return m.MembersLeft },
	},
	{
		name: "dist.membership.version", unit: unitVersion, counter: false,
		desc: "Membership version (monotonic, increments on changes)",
		get:  func(m DistMetrics) int64 { return saturatingInt64(m.MembershipVersion) },
	},
}

// saturatingInt64 narrows a uint64 to the int64 that OTel's Int64
// observable instruments carry, clamping at math.MaxInt64 instead of
// wrapping. A wrapped value would surface as a negative gauge — for
// dist.membership.version that reads as the cluster epoch running
// backwards. Unreachable in practice (the version advances by one per
// membership change), but the narrowing must not rely on that.
func saturatingInt64(value uint64) int64 {
	narrowed, err := converters.ToInt64(value)
	if err != nil {
		return math.MaxInt64
	}

	return narrowed
}

// installTelemetryDefaults wires the no-op fallbacks for logger,
// tracer, and meter so every call site downstream can use them without
// nil-checks; binds node identity onto the logger so call sites don't
// have to re-attach it on every record; and registers the OTel metric
// callback. Extracted from NewDistMemory to keep that constructor
// under the function-length lint cap.
func (dm *DistMemory) installTelemetryDefaults() {
	if dm.logger == nil {
		dm.logger = slog.New(slog.DiscardHandler)
	}

	dm.logger = dm.logger.With(
		slog.String("component", "dist_memory"),
		slog.String("node_id", dm.nodeID),
	)

	if dm.tracer == nil {
		dm.tracer = noop.NewTracerProvider().Tracer(distTracerName)
	}

	if dm.meter == nil {
		dm.meter = metricnoop.NewMeterProvider().Meter(distTracerName)
	}

	dm.setupOTelMetrics()
}

// distMetricInstruments holds the OTel observable instruments created
// for each distMetricSpec. Indexed by spec position so the callback
// can pair each spec back with its instrument; counter/gauge maps are
// disjoint.
type distMetricInstruments struct {
	counters    map[int]metric.Int64ObservableCounter
	gauges      map[int]metric.Int64ObservableGauge
	instruments []metric.Observable
}

// createInstrument turns one spec into the appropriate observable
// instrument and stashes it on `inst`. Errors are logged and the spec
// is skipped — registration glue must never abort cache startup.
func (dm *DistMemory) createInstrument(idx int, spec distMetricSpec, inst *distMetricInstruments) {
	if spec.counter {
		counter, err := dm.meter.Int64ObservableCounter(spec.name,
			metric.WithDescription(spec.desc), metric.WithUnit(spec.unit))
		if err != nil {
			dm.logger.Error("dist meter: counter registration failed",
				slog.String("metric", spec.name), slog.Any("err", err))

			return
		}

		inst.counters[idx] = counter
		inst.instruments = append(inst.instruments, counter)

		return
	}

	gauge, err := dm.meter.Int64ObservableGauge(spec.name,
		metric.WithDescription(spec.desc), metric.WithUnit(spec.unit))
	if err != nil {
		dm.logger.Error("dist meter: gauge registration failed",
			slog.String("metric", spec.name), slog.Any("err", err))

		return
	}

	inst.gauges[idx] = gauge
	inst.instruments = append(inst.instruments, gauge)
}

// setupOTelMetrics registers every distMetricSpec as an observable
// instrument and wires a single callback that observes all of them
// from one Metrics() snapshot per collection cycle. Failures are
// logged (not returned) because metric registration is library-side
// glue: the cache must remain functional even if the meter pipeline
// rejects an instrument.
func (dm *DistMemory) setupOTelMetrics() {
	inst := &distMetricInstruments{
		counters:    make(map[int]metric.Int64ObservableCounter, len(distMetricSpecs)),
		gauges:      make(map[int]metric.Int64ObservableGauge, len(distMetricSpecs)),
		instruments: make([]metric.Observable, 0, len(distMetricSpecs)),
	}

	for i, spec := range distMetricSpecs {
		dm.createInstrument(i, spec, inst)
	}

	if len(inst.instruments) == 0 {
		return
	}

	reg, regErr := dm.meter.RegisterCallback(
		func(_ context.Context, observer metric.Observer) error {
			snapshot := dm.Metrics()

			for i, spec := range distMetricSpecs {
				if c, ok := inst.counters[i]; ok {
					observer.ObserveInt64(c, spec.get(snapshot))

					continue
				}

				if g, ok := inst.gauges[i]; ok {
					observer.ObserveInt64(g, spec.get(snapshot))
				}
			}

			return nil
		},
		inst.instruments...,
	)
	if regErr != nil {
		dm.logger.Error("dist meter: callback registration failed", slog.Any("err", regErr))

		return
	}

	dm.metricRegistration = reg
}

// settleLimits fills in the limits options left unset and corrects the
// ones that would be unsafe.
func (dm *DistMemory) settleLimits() {
	// The rebalancer's limits apply to every pass, whoever starts it, so
	// they are settled here and not when the loop is launched.
	if dm.rebalanceBatchSize <= 0 {
		dm.rebalanceBatchSize = defaultRebalanceBatchSize
	}

	if dm.rebalanceMaxConcurrent <= 0 {
		dm.rebalanceMaxConcurrent = defaultRebalanceMaxConcurrent
	}

	if floor := tombstoneHintFactor * dm.hintTTL; dm.tombstoneTTL > 0 && dm.tombstoneTTL < floor {
		dm.logger.Warn(
			"tombstone TTL is shorter than twice the hint TTL; raising it so a replayed hint cannot resurrect a deleted key",
			slog.Duration("configured", dm.tombstoneTTL),
			slog.Duration("effective", floor),
		)

		dm.tombstoneTTL = floor
	}
}

// startBackgroundWork launches every loop the node runs for its lifetime.
func (dm *DistMemory) startBackgroundWork(ctx context.Context) {
	dm.startHeartbeatIfEnabled(ctx)
	dm.startHintReplayIfEnabled(ctx)
	dm.startGossipIfEnabled(ctx)
	dm.startEvictionNotifier(ctx)
	dm.startHydration(ctx)
	dm.startAutoSyncIfEnabled(ctx)
	dm.startTombstoneSweeper(ctx)
	dm.startRebalancerIfEnabled(ctx)
	dm.startRepairQueueIfEnabled(ctx)
}
