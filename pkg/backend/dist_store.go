package backend

import (
	"context"
	"time"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// This file is the single place where the local state of a key changes.
// Every path that plants or removes data on this node — a coordinated
// client write, a replica fan-out arriving from a peer, hint replay, read
// repair, rebalance migration, Merkle anti-entropy — goes through
// storeItem or storeTombstone, and both apply the same rule:
//
//	the state with the higher (version, origin) stamp wins.
//
// Because the rule depends only on the stamps, applying the same write
// twice, or applying two writes in either order, leaves a replica in the
// same state. That is what lets replication retry freely and what makes
// replicas converge without coordination.
//
// A Clear is one more stamp in that order: a version below which every
// write and delete is gone (see dist_clear.go). It is compared the same
// way, so a clear and a write can arrive in either order too.

// applyOutcome reports what a versioned local apply did.
type applyOutcome uint8

const (
	// applyStored means the incoming write superseded the local state.
	applyStored applyOutcome = iota
	// applyStale means the local state is that same write or a newer
	// one, so nothing changed. Callers still treat this as success: the
	// replica holds at least what the sender offered.
	applyStale
	// applyRefused means the node has left the cluster and keeps nothing
	// new. The write was not stored and must not be acknowledged.
	applyRefused
)

// stamp returns the write stamp a tombstone was recorded with.
func (t tombstone) stamp() writeStamp {
	return writeStamp{version: t.version, origin: t.origin}
}

// expiryDeadline returns the instant an item expires, or the zero time
// when it never does.
//
// The deadline is anchored on LastUpdated — the moment the coordinator
// accepted the write — so every replica computes the same instant no
// matter when the item reached it or how often it is read locally.
// Items planted without a write timestamp fall back to LastAccess.
func expiryDeadline(item *cache.Item) time.Time {
	if item.Expiration <= 0 {
		return time.Time{}
	}

	anchor := item.LastUpdated
	if anchor.IsZero() {
		anchor = item.LastAccess
	}

	if anchor.IsZero() {
		return time.Time{}
	}

	return anchor.Add(item.Expiration)
}

// expiredAt reports whether an item's TTL has elapsed at now.
func expiredAt(item *cache.Item, now time.Time) bool {
	deadline := expiryDeadline(item)

	return !deadline.IsZero() && !now.Before(deadline)
}

// storeItem applies a versioned write to the local shard.
//
// The write is stored only when its stamp supersedes both the item and
// the tombstone currently held for the key; a stored write clears an
// older tombstone. A write whose TTL already elapsed in transit (a late
// hint, a slow migration) still supersedes older local state, so the
// older value is dropped rather than left behind as data the rest of the
// cluster has replaced.
//
// A node that has left the cluster stores nothing (applyRefused): what it
// held is being handed over, and an item accepted behind that hand-over
// would be lost when the node stops.
func (dm *DistMemory) storeItem(item *cache.Item) applyOutcome {
	outcome := dm.applyItem(item)

	// Making room happens after the shard lock is released: evicting
	// takes the lock of whichever shard the victim is in.
	if outcome == applyStored {
		dm.makeRoom(maxEvictionsPerStore)
	}

	return outcome
}

// applyItem is storeItem without the capacity check.
func (dm *DistMemory) applyItem(item *cache.Item) applyOutcome {
	incoming := stampOf(item)

	dm.clock.observe(item.Version)

	sh := dm.shardFor(item.Key)

	sh.mu.Lock()
	defer sh.mu.Unlock()

	if sh.closed {
		return applyRefused
	}

	// Written before the cache was cleared: the clear supersedes it. The
	// mark is read under the shard lock, which the clear takes to drop
	// what the shard holds, so a write cannot slip in between the two.
	if incoming.version <= dm.clearedUpTo.Load() {
		return applyStale
	}

	if cur, ok := sh.items.Get(item.Key); ok && !incoming.supersedes(stampOf(cur)) {
		return applyStale
	}

	if tomb, ok := sh.tombs[item.Key]; ok {
		if !incoming.supersedes(tomb.stamp()) {
			return applyStale
		}

		delete(sh.tombs, item.Key)
		dm.metrics.tombstonesActive.Add(-1)
	}

	if item.Expiration > 0 && expiredAt(item, time.Now()) {
		sh.items.Remove(item.Key)
		dm.forgetOwnership(sh, item.Key)

		return applyStored
	}

	cloned := *item

	dm.recordOriginalPrimary(sh, cloned.Key)
	sh.items.Set(cloned.Key, &cloned)

	return applyStored
}

// storeTombstone applies a versioned delete to the local shard.
//
// The local item is removed only when the delete's stamp supersedes it:
// a write newer than the delete survives. The tombstone is recorded
// only when it supersedes the one already held, so a re-delivered or
// reordered delete can never lower a tombstone's version.
func (dm *DistMemory) storeTombstone(key string, stamp writeStamp) applyOutcome {
	dm.clock.observe(stamp.version)

	sh := dm.shardFor(key)

	sh.mu.Lock()
	defer sh.mu.Unlock()

	// A delete from before the cache was cleared has nothing left to
	// delete, and nothing older can come back for it to guard against.
	if stamp.version <= dm.clearedUpTo.Load() {
		return applyStale
	}

	if cur, ok := sh.items.Get(key); ok {
		if !stamp.supersedes(stampOf(cur)) {
			return applyStale
		}

		sh.items.Remove(key)
	}

	prev, hadTomb := sh.tombs[key]
	if hadTomb && !stamp.supersedes(prev.stamp()) {
		return applyStale
	}

	if !hadTomb {
		dm.metrics.tombstonesActive.Add(1)
	}

	sh.tombs[key] = tombstone{version: stamp.version, origin: stamp.origin, at: time.Now()}

	dm.forgetOwnership(sh, key)

	return applyStored
}

// loadLocal returns a private copy of the live local item for key.
// Items whose TTL elapsed are dropped on the way and reported as a miss,
// so no read path — local, forwarded, or anti-entropy — serves them.
func (dm *DistMemory) loadLocal(key string) (*cache.Item, bool) {
	sh := dm.shardFor(key)

	item, ok := sh.items.GetCopy(key)
	if !ok {
		return nil, false
	}

	// The clock is read only for items that can expire at all.
	if item.Expiration > 0 && expiredAt(item, time.Now()) {
		dm.dropIfUnchanged(sh, key, stampOf(item))

		return nil, false
	}

	return item, true
}

// localTombstone returns the tombstone recorded for key, if any.
func (dm *DistMemory) localTombstone(key string) (tombstone, bool) {
	sh := dm.shardFor(key)

	sh.mu.RLock()

	tomb, ok := sh.tombs[key]
	sh.mu.RUnlock()

	return tomb, ok
}

// dropIfUnchanged removes key from the local shard without recording a
// tombstone, but only while the shard still holds the write identified
// by stamp. A value written after the caller took its snapshot is left
// alone. Used for local-only removals: TTL expiry and ownership
// shedding.
func (dm *DistMemory) dropIfUnchanged(sh *distShard, key string, stamp writeStamp) bool {
	sh.mu.Lock()
	defer sh.mu.Unlock()

	cur, ok := sh.items.Get(key)
	if !ok || stampOf(cur) != stamp {
		return false
	}

	sh.items.Remove(key)
	dm.forgetOwnership(sh, key)

	return true
}

// forgetOwnership drops the per-key rebalance bookkeeping for a key that
// left the local shard, so those maps track live keys instead of every
// key the node has ever seen.
func (*DistMemory) forgetOwnership(sh *distShard, key string) {
	sh.originalPrimaryMu.Lock()
	delete(sh.originalPrimary, key)
	sh.originalPrimaryMu.Unlock()

	sh.originalOwnersMu.Lock()
	delete(sh.originalOwners, key)
	sh.originalOwnersMu.Unlock()

	sh.removedAtMu.Lock()
	delete(sh.removedAt, key)
	sh.removedAtMu.Unlock()
}

// expiredEntry identifies one expired item found by a shard scan.
type expiredEntry struct {
	key   string
	stamp writeStamp
}

// RemoveExpired drops every locally held item whose TTL has elapsed and
// returns how many were removed.
//
// Expiry is a local decision: each replica holds the same absolute
// deadline and drops its own copy when it passes. Nothing is replicated
// and no tombstone is written, so an expiry pass on one node can never
// delete data on another.
func (dm *DistMemory) RemoveExpired(ctx context.Context) (int, error) {
	now := time.Now()
	removed := 0

	for _, sh := range dm.shards {
		if ctx.Err() != nil {
			return removed, sentinel.ErrTimeoutOrCanceled
		}

		// Collect first: the iterator holds the map shard's read lock,
		// and dropIfUnchanged takes the apply lock before the map lock.
		var expired []expiredEntry

		for key, item := range sh.items.All() {
			if expiredAt(item, now) {
				expired = append(expired, expiredEntry{key: key, stamp: stampOf(item)})
			}
		}

		for _, entry := range expired {
			if dm.dropIfUnchanged(sh, entry.key, entry.stamp) {
				removed++
			}
		}
	}

	return removed, nil
}

// tombstone records that a key was deleted, and by which write stamp, so
// that an older write arriving later (a replayed hint, a stale replica,
// a slow migration) cannot bring the key back.
type tombstone struct {
	version uint64
	origin  string
	at      time.Time
}

// tombstoneItem renders a tombstone as the item-shaped marker read paths
// exchange: Key, Version and Origin only, no value.
func tombstoneItem(key string, stamp writeStamp) *cache.Item {
	return &cache.Item{Key: key, Version: stamp.version, Origin: stamp.origin}
}

// startTombstoneSweeper launches periodic tombstone compaction when both
// a retention period and a sweep interval are configured.
func (dm *DistMemory) startTombstoneSweeper(ctx context.Context) {
	if dm.tombstoneTTL <= 0 || dm.tombstoneSweepInt <= 0 {
		return
	}

	dm.loops.Go(func() {
		ticker := time.NewTicker(dm.tombstoneSweepInt)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				dm.metrics.tombstonesPurged.Add(dm.compactTombstones())
			case <-ctx.Done():
				return
			}
		}
	})
}

// compactTombstones drops tombstones older than the retention period
// and returns how many were purged.
//
// Retention must outlast every path that can still deliver a write
// older than the delete — hint replay and anti-entropy — or a purged
// tombstone lets that write resurrect the key.
func (dm *DistMemory) compactTombstones() int64 {
	if dm.tombstoneTTL <= 0 {
		return 0
	}

	now := time.Now()

	var purged int64

	for _, sh := range dm.shards {
		sh.mu.Lock()

		for key, tomb := range sh.tombs {
			if now.Sub(tomb.at) >= dm.tombstoneTTL {
				delete(sh.tombs, key)

				purged++
			}
		}

		sh.mu.Unlock()
	}

	dm.metrics.tombstonesActive.Add(-purged)

	return purged
}
