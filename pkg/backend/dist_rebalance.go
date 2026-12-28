package backend

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// Rebalancing moves data when key ownership changes: a node joined, left
// or was declared dead, and the ring now names different owners for some
// keys. Each node looks after the keys it holds:
//
//   - a key it no longer owns is handed to the key's primary, which
//     passes it on to its replicas, and the local copy is released once
//     the primary has confirmed it;
//   - a key whose primary moved away from this node is handed over the
//     same way, this node staying a replica;
//   - a key it is still primary for is sent to the replicas that are new.
//
// Ownership only changes when the ring does, so a pass over the local
// keys runs when the ring has been rebuilt, when the previous pass left
// work undone, and once in a while as a safety net - not on every tick.

const (
	// rebalanceSafetyTicks is how many idle ticks may pass before a pass
	// runs regardless, to catch anything the triggers missed.
	rebalanceSafetyTicks = 240
	// rebalanceOwnersBuffer sizes the stack buffer for owner lookups
	// during a pass.
	rebalanceOwnersBuffer = 8
)

// rebalanceState is what the rebalancer remembers between ticks.
type rebalanceState struct {
	// mu lets one pass over the local keys run at a time: the periodic
	// one, or the hand-over of a node that is being decommissioned.
	mu sync.Mutex
	// ringVersion is the ring the last complete pass looked at.
	ringVersion atomic.Uint64
	// pending is set when a pass left work for the next one: a hand-over
	// that failed, replica pushes cut short by the per-tick limit.
	pending atomic.Bool
	// idleTicks counts ticks since the last pass.
	idleTicks atomic.Int64
	// passed is false until the first pass has run.
	passed atomic.Bool
}

// replicaPush is one key to send to the replicas that are new for it.
type replicaPush struct {
	key      string
	owners   []cluster.NodeID // the key's current owners, primary first
	replicas []cluster.NodeID // those among them not sent the key yet
}

// startRebalancerIfEnabled launches the rebalance loop.
func (dm *DistMemory) startRebalancerIfEnabled(ctx context.Context) {
	if dm.rebalanceInterval <= 0 || dm.membership == nil || dm.ring == nil {
		return
	}

	dm.loops.Go(func() { dm.rebalanceLoop(ctx) })

	dm.logger.Info(
		"rebalance loop started",
		slog.Duration("interval", dm.rebalanceInterval),
		slog.Int("batch_size", dm.rebalanceBatchSize),
		slog.Int("max_concurrent", dm.rebalanceMaxConcurrent),
		slog.Int("replica_diff_max_per_tick", dm.replicaDiffMaxPerTick),
	)
}

func (dm *DistMemory) rebalanceLoop(ctx context.Context) {
	ticker := time.NewTicker(dm.rebalanceInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			dm.runRebalanceTick(ctx)
		case <-ctx.Done():
			return
		}
	}
}

// runRebalanceTick runs a pass over the local keys when there can be
// something for it to find, and releases the keys whose removal grace
// has run out.
func (dm *DistMemory) runRebalanceTick(ctx context.Context) {
	if dm.ring == nil {
		return
	}

	// A tick that finds a pass running leaves the work to it.
	if dm.rebalanceDue() && dm.rebalance.mu.TryLock() {
		dm.rebalancePass(ctx)
		dm.rebalance.mu.Unlock()
	}

	dm.shedRemovedKeys()
}

// rebalanceDue reports whether a pass over the local keys is called for.
func (dm *DistMemory) rebalanceDue() bool {
	switch {
	case !dm.rebalance.passed.Load():
		return true
	case dm.ring.Version() != dm.rebalance.ringVersion.Load():
		return true
	case dm.rebalance.pending.Load():
		return true
	default:
		return dm.rebalance.idleTicks.Add(1) >= rebalanceSafetyTicks
	}
}

// rebalancePass walks the local keys once and does what ownership calls
// for. Passes are serialized through rebalance.mu by their callers.
func (dm *DistMemory) rebalancePass(ctx context.Context) {
	start := time.Now()
	ringVersion := dm.ring.Version()

	dm.metrics.rebalanceScans.Add(1)

	work := dm.collectRebalanceWork()

	undelivered := dm.migrateItems(ctx, work.handOver)
	unsent := dm.pushToNewReplicas(ctx, work.pushes)

	dm.rebalance.pending.Store(undelivered > 0 || unsent)
	dm.rebalance.ringVersion.Store(ringVersion)
	dm.rebalance.idleTicks.Store(0)
	dm.rebalance.passed.Store(true)

	dm.metrics.rebalanceLastNanos.Store(time.Since(start).Nanoseconds())
}

// rebalanceWork is what a pass found to do.
type rebalanceWork struct {
	handOver []string      // keys to hand to their primary
	pushes   []replicaPush // keys to send to new replicas
}

// collectRebalanceWork walks every local key and returns what ownership
// calls for. Only the keys that need something are copied.
func (dm *DistMemory) collectRebalanceWork() rebalanceWork {
	var (
		work rebalanceWork
		buf  [rebalanceOwnersBuffer]cluster.NodeID
	)

	for _, sh := range dm.shards {
		for key := range sh.items.All() {
			dm.classifyKey(sh, key, dm.ring.LookupInto(key, buf[:0]), &work)
		}
	}

	return work
}

// classifyKey adds the key to the work it calls for, if any.
func (dm *DistMemory) classifyKey(sh *distShard, key string, owners []cluster.NodeID, work *rebalanceWork) {
	self := dm.localNode.ID

	switch {
	case len(owners) == 0:
		// An empty ring: the key stays where it is.

	case !slices.Contains(owners, self):
		if !dm.handedOver(sh, key) {
			work.handOver = append(work.handOver, key)
		}

	case owners[0] != self:
		if dm.wasPrimary(sh, key) {
			work.handOver = append(work.handOver, key)
		}

	default:
		if fresh := dm.newReplicas(sh, key, owners); len(fresh) > 0 {
			work.pushes = append(work.pushes, replicaPush{key: key, owners: slices.Clone(owners), replicas: fresh})
		}
	}
}

// handedOver reports whether the key was already delivered to its new
// owner and is only kept for the removal grace.
func (*DistMemory) handedOver(sh *distShard, key string) bool {
	sh.removedAtMu.Lock()
	defer sh.removedAtMu.Unlock()

	_, done := sh.removedAt[key]

	return done
}

// wasPrimary reports whether this node was the key's primary when it
// last recorded the key's ownership.
func (dm *DistMemory) wasPrimary(sh *distShard, key string) bool {
	sh.originalPrimaryMu.RLock()
	defer sh.originalPrimaryMu.RUnlock()

	return sh.originalPrimary[key] == dm.localNode.ID
}

// newReplicas returns the replicas among owners that have not been sent
// the key. The first time a key is seen its current owners are recorded
// as already served: they received it when it was written.
func (*DistMemory) newReplicas(sh *distShard, key string, owners []cluster.NodeID) []cluster.NodeID {
	sh.originalOwnersMu.Lock()
	defer sh.originalOwnersMu.Unlock()

	served, recorded := sh.originalOwners[key]
	if !recorded {
		sh.originalOwners[key] = slices.Clone(owners)

		return nil
	}

	var fresh []cluster.NodeID

	for _, replica := range owners[1:] {
		if !slices.Contains(served, replica) {
			fresh = append(fresh, replica)
		}
	}

	return fresh
}

// pushToNewReplicas sends each key to the replicas that are new for it,
// up to the per-tick limit. It reports whether anything was left unsent.
//
// A key's record of served owners advances only by the replicas actually
// sent to, so a push cut short by the limit is finished on a later pass.
func (dm *DistMemory) pushToNewReplicas(ctx context.Context, pushes []replicaPush) bool {
	transport := dm.loadTransport()
	if transport == nil || len(pushes) == 0 {
		return len(pushes) > 0
	}

	limit := dm.replicaDiffMaxPerTick
	sent := 0

	for _, push := range pushes {
		item, held := dm.loadLocal(push.key)
		if !held {
			continue // deleted or expired since the pass collected it
		}

		for _, replica := range push.replicas {
			if limit > 0 && sent >= limit {
				dm.metrics.rebalanceReplicaDiffThrottle.Add(1)

				return true
			}

			err := transport.ForwardSet(ctx, string(replica), item, false)
			if err != nil {
				dm.queueHint(string(replica), item, hintSourceReplication)
			}

			dm.metrics.replicaFanoutSet.Add(1)
			dm.metrics.rebalancedKeys.Add(1)
			dm.metrics.rebalanceReplicaDiff.Add(1)

			dm.markServed(push.key, push.owners, replica)

			sent++
		}
	}

	return false
}

// markServed records that replica now holds the key. The record keeps
// only nodes that still own the key.
func (dm *DistMemory) markServed(key string, owners []cluster.NodeID, replica cluster.NodeID) {
	sh := dm.shardFor(key)

	sh.originalOwnersMu.Lock()
	defer sh.originalOwnersMu.Unlock()

	served := sh.originalOwners[key]
	updated := make([]cluster.NodeID, 0, len(owners))

	for _, owner := range owners {
		if owner == replica || slices.Contains(served, owner) {
			updated = append(updated, owner)
		}
	}

	sh.originalOwners[key] = updated
}

// migrateItems hands over the given keys in batches, a few batches at a
// time. It returns how many could not be delivered.
func (dm *DistMemory) migrateItems(ctx context.Context, keys []string) int {
	if len(keys) == 0 {
		return 0
	}

	var (
		wg          sync.WaitGroup
		undelivered atomic.Int64
	)

	sem := make(chan struct{}, dm.rebalanceMaxConcurrent)

	for batch := range slices.Chunk(keys, dm.rebalanceBatchSize) {
		select {
		case sem <- struct{}{}:
		default:
			// saturated; record throttle and then block
			dm.metrics.rebalanceThrottle.Add(1)

			sem <- struct{}{}
		}

		wg.Go(func() {
			defer func() { <-sem }()

			dm.metrics.rebalanceBatches.Add(1)

			for _, key := range batch {
				if !dm.migrateKey(ctx, key) {
					undelivered.Add(1)
				}
			}
		})
	}

	wg.Wait()

	return int(undelivered.Load())
}

// migrateKey hands one key to its primary. It reports false when the
// primary did not confirm it; the key then stays here, untouched, and
// the next pass tries again.
func (dm *DistMemory) migrateKey(ctx context.Context, key string) bool {
	owners := dm.lookupOwners(key)
	if len(owners) == 0 || owners[0] == dm.localNode.ID {
		return true // ownership moved back since the pass collected the key
	}

	item, held := dm.loadLocal(key)
	if !held {
		return true
	}

	transport := dm.loadTransport()
	if transport == nil {
		return false
	}

	dm.metrics.rebalancedKeys.Add(1)
	dm.metrics.rebalancedPrimary.Add(1)

	// Hand the item to the new primary, asking it to pass the item on
	// to its replicas.
	err := transport.ForwardSet(ctx, string(owners[0]), item, true)
	if err != nil {
		dm.logger.Info(
			"rebalance migration forward failed; queued for hint replay",
			slog.Int("key_length", len(key)),
			slog.String("new_primary", string(owners[0])),
			slog.Any("err", err),
		)

		// The new owner did not confirm the item - unreachable, or its
		// ring view differs. The local copy and its bookkeeping stay as
		// they are: a key is never released before another node is known
		// to hold it. The hint queue keeps one entry per key, so retries
		// do not pile up.
		dm.queueHint(string(owners[0]), item, hintSourceMigration)

		return false
	}

	dm.releaseAfterHandOver(key, item, owners)

	return true
}

// releaseAfterHandOver updates the bookkeeping of a key its new primary
// confirmed, and releases the local copy when this node no longer owns
// the key: at once, or after the removal grace when one is configured.
func (dm *DistMemory) releaseAfterHandOver(key string, item *cache.Item, owners []cluster.NodeID) {
	sh := dm.shardFor(key)

	sh.originalPrimaryMu.Lock()

	sh.originalPrimary[key] = owners[0]
	sh.originalPrimaryMu.Unlock()

	if slices.Contains(owners, dm.localNode.ID) {
		return // still a replica: the copy stays
	}

	if dm.removalGracePeriod <= 0 {
		dm.dropIfUnchanged(sh, key, stampOf(item))

		return
	}

	// The grace starts now, with the key safely delivered.
	sh.removedAtMu.Lock()

	sh.removedAt[key] = time.Now()
	sh.removedAtMu.Unlock()
}

// shedRemovedKeys releases the keys that were handed over and whose
// removal grace has run out.
func (dm *DistMemory) shedRemovedKeys() {
	if dm.removalGracePeriod <= 0 {
		return
	}

	now := time.Now()

	for _, sh := range dm.shards {
		dm.shedShard(sh, now)
	}
}

func (dm *DistMemory) shedShard(sh *distShard, now time.Time) {
	var expired []string

	sh.removedAtMu.Lock()

	for key, at := range sh.removedAt {
		if now.Sub(at) >= dm.removalGracePeriod {
			expired = append(expired, key)

			delete(sh.removedAt, key)
		}
	}

	sh.removedAtMu.Unlock()

	for _, key := range expired {
		if dm.ownsKeyInternal(key) {
			continue // ownership came back during the grace
		}

		if cur, ok := sh.items.Get(key); ok {
			dm.dropIfUnchanged(sh, key, stampOf(cur))
		}
	}
}

// recordOriginalPrimary notes who the key's primary and owners are when
// the key is first stored here. The rebalancer compares later ownership
// against this to tell which replicas are new and whether the primary
// moved away from this node.
func (dm *DistMemory) recordOriginalPrimary(sh *distShard, key string) {
	if dm.ring == nil {
		return
	}

	sh.originalPrimaryMu.RLock()

	_, known := sh.originalPrimary[key]

	sh.originalPrimaryMu.RUnlock()

	if known {
		return
	}

	owners := dm.ring.Lookup(key)
	if len(owners) == 0 {
		return
	}

	sh.originalPrimaryMu.Lock()

	if _, raced := sh.originalPrimary[key]; !raced {
		sh.originalPrimary[key] = owners[0]
	}

	sh.originalPrimaryMu.Unlock()

	sh.originalOwnersMu.Lock()

	if _, recorded := sh.originalOwners[key]; !recorded {
		sh.originalOwners[key] = owners
	}

	sh.originalOwnersMu.Unlock()
}
