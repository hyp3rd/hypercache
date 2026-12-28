package backend

import (
	"context"
	"sync"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// Capacity on the distributed backend is a bound on what one node holds:
// every item stored on it, whether it is the primary for the key or a
// replica. A node over its bound makes room by evicting.
//
// Evicting is not deleting. The item was valid; there was no space for
// it. So an eviction records no tombstone and does not have to reach
// every owner to be correct. The other owners are told all the same, in
// batches and without waiting, and drop their copies too: replicas that
// each made room on their own would end up holding different keys, and
// anti-entropy would spend every round copying back what the others had
// just evicted. An owner that misses the notice simply keeps a valid
// item a little longer.

const (
	// evictionSamples is how many items are compared to choose a victim.
	// The oldest of a handful is a close stand-in for the oldest of all
	// at a fraction of the cost of keeping every item in order.
	evictionSamples = 5
	// maxEvictionsPerStore bounds the work one write does to make room.
	// A node far over its bound (its capacity was just lowered) is
	// brought down by SetCapacity, not by whichever write comes next.
	maxEvictionsPerStore = 8
	// setCapacityPasses is how many times SetCapacity brings the node
	// down to its new bound.
	setCapacityPasses = 3
	// evictionNoticeBatch is how many evictions one notice to a peer
	// carries at most, and evictionNoticeDelay how long evictions wait
	// to be sent together.
	evictionNoticeBatch = 256
	evictionNoticeDelay = 25 * time.Millisecond
	// evictionNoticeBacklog bounds the notices waiting for one peer. A
	// peer that cannot be reached stops being told; it keeps valid
	// items, which is harmless.
	evictionNoticeBacklog = 8192
)

// evictionNotifier batches the evictions to announce to each peer.
type evictionNotifier struct {
	mu      sync.Mutex
	pending map[cluster.NodeID][]KeyDigest
	wake    chan struct{}
}

// WithDistCapacity bounds how many items the node holds, primaries and
// replicas together (0, the default, means no bound). A node over its
// capacity evicts items it wrote or read least recently and tells their
// other owners to do the same.
func WithDistCapacity(capacity int) DistMemoryOption {
	return func(dm *DistMemory) {
		if capacity >= 0 {
			dm.capacity.Store(int64(capacity))
		}
	}
}

// Capacity returns the bound on the number of items the node holds, or 0
// when there is none.
func (dm *DistMemory) Capacity() int { return int(dm.capacity.Load()) }

// SetCapacity changes the bound on the number of items the node holds
// and, when the node is over the new bound, evicts down to it before
// returning.
func (dm *DistMemory) SetCapacity(capacity int) {
	if capacity < 0 {
		return
	}

	dm.capacity.Store(int64(capacity))

	// An eviction that loses a race with a write removes nothing, so one
	// pass can leave the node slightly over: look again a few times.
	for range setCapacityPasses {
		dm.makeRoom(-1)
	}
}

// OwnsEviction reports that the backend bounds its own size: the cache
// wrapper must not track and evict its keys.
func (*DistMemory) OwnsEviction() bool { return true }

// itemsHeld returns how many items the node holds, read from the shards'
// own counters without taking a lock.
func (dm *DistMemory) itemsHeld() int {
	total := 0

	for _, s := range dm.shards {
		total += s.items.Count()
	}

	return total
}

// makeRoom evicts items while the node holds more than its capacity, at
// most limit of them (a negative limit means as many as it takes).
func (dm *DistMemory) makeRoom(limit int) {
	bound := dm.capacity.Load()
	if bound <= 0 {
		return
	}

	excess := int64(dm.itemsHeld()) - bound

	for ; excess > 0 && limit != 0; excess-- {
		if !dm.evictOne() {
			return
		}

		limit--
	}
}

// evictionCandidate is the item an eviction settled on.
type evictionCandidate struct {
	key   string
	stamp writeStamp
	used  time.Time
	found bool
}

// consider keeps the item if it is a better victim than the one held: an
// expired item always is, and otherwise the one used longest ago.
func (c *evictionCandidate) consider(key string, item *cache.Item, now time.Time) bool {
	if expiredAt(item, now) {
		*c = evictionCandidate{key: key, stamp: stampOf(item), found: true}

		return false // nothing beats an item that is already dead
	}

	used := item.LastAccess
	if used.Before(item.LastUpdated) {
		used = item.LastUpdated
	}

	if !c.found || used.Before(c.used) {
		*c = evictionCandidate{key: key, stamp: stampOf(item), used: used, found: true}
	}

	return true
}

// evictOne drops one item and queues the notice to its other owners. It
// reports false when it found nothing to evict.
//
// The victim is the least recently used of a few items taken from one
// shard; shards take turns, so every part of the key space gives up
// items at the same rate.
func (dm *DistMemory) evictOne() bool {
	now := time.Now()

	for range dm.shards {
		turn := dm.evictTurn.Add(1)
		shard := dm.shards[turn%dm.shardCountU]

		var victim evictionCandidate

		shard.items.Sample(evictionSamples, turn/dm.shardCountU, func(key string, item *cache.Item) bool {
			return victim.consider(key, item, now)
		})

		if !victim.found {
			continue // an empty shard; try the next
		}

		// The item may have been rewritten since it was sampled, in which
		// case it is no longer the old item it was chosen for: leave it
		// and let the caller look again.
		if dm.dropIfUnchanged(shard, victim.key, victim.stamp) {
			dm.metrics.evictions.Add(1)
			dm.announceEviction(victim.key, victim.stamp)
		}

		return true
	}

	return false
}

// announceEviction queues a notice of the eviction for the key's other
// owners.
func (dm *DistMemory) announceEviction(key string, stamp writeStamp) {
	if dm.ring == nil || dm.loadTransport() == nil {
		return
	}

	var buf [syncOwnersBuffer]cluster.NodeID

	notice := KeyDigest{Key: key, Version: stamp.version, Origin: stamp.origin}
	queued := false

	dm.evictNotes.mu.Lock()

	for _, owner := range dm.ring.LookupInto(key, buf[:0]) {
		if owner == dm.localNode.ID || len(dm.evictNotes.pending[owner]) >= evictionNoticeBacklog {
			continue
		}

		if dm.evictNotes.pending == nil {
			dm.evictNotes.pending = make(map[cluster.NodeID][]KeyDigest)
		}

		dm.evictNotes.pending[owner] = append(dm.evictNotes.pending[owner], notice)
		queued = true
	}

	dm.evictNotes.mu.Unlock()

	if queued {
		select {
		case dm.evictNotes.wake <- struct{}{}:
		default: // the sender is already due to run
		}
	}
}

// startEvictionNotifier launches the goroutine that sends queued
// eviction notices.
func (dm *DistMemory) startEvictionNotifier(ctx context.Context) {
	dm.evictNotes.wake = make(chan struct{}, 1)

	dm.loops.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-dm.evictNotes.wake:
			}

			// Let evictions that are about to follow ride along.
			select {
			case <-ctx.Done():
				return
			case <-time.After(evictionNoticeDelay):
			}

			dm.sendEvictionNotices(ctx)
		}
	})
}

// sendEvictionNotices sends every queued notice. A peer that cannot be
// reached is not retried: an eviction it never hears of leaves it with a
// valid item.
func (dm *DistMemory) sendEvictionNotices(ctx context.Context) {
	transport := dm.loadTransport()
	if transport == nil {
		return
	}

	dm.evictNotes.mu.Lock()

	pending := dm.evictNotes.pending

	dm.evictNotes.pending = nil
	dm.evictNotes.mu.Unlock()

	for peer, notices := range pending {
		for start := 0; start < len(notices); start += evictionNoticeBatch {
			batch := notices[start:min(start+evictionNoticeBatch, len(notices))]

			_, err := transport.Sync(ctx, string(peer), &SyncRequest{Op: SyncOpEvict, From: string(dm.localNode.ID), Evict: batch})
			if err != nil {
				break
			}
		}
	}
}

// applyEvictions drops the local copies a peer says it evicted, as long
// as they are still the same writes. It returns how many it dropped.
func (dm *DistMemory) applyEvictions(evicted []KeyDigest) int {
	dropped := 0

	for _, notice := range evicted {
		if notice.Key == "" {
			continue
		}

		if dm.dropIfUnchanged(dm.shardFor(notice.Key), notice.Key, notice.stamp()) {
			dropped++
		}
	}

	dm.metrics.evictionsFromPeers.Add(int64(dropped))

	return dropped
}
