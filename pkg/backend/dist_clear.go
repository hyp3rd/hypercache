package backend

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"

	"github.com/hyp3rd/hypercache/internal/sentinel"
)

// Clearing a replicated cache cannot be done one node at a time. A node
// that drops what it holds is, to its peers, a replica that fell behind:
// anti-entropy, hints and read repair all exist to bring its copies back,
// and they do. Telling every node to drop its copies is not enough either,
// because a node that could not be reached keeps everything and hands it
// back to the others once it can.
//
// So a clear is recorded the way a write is: as a version. Clear takes the
// next version from the node's clock and that version becomes the clear
// mark. Every write and delete up to the mark is gone, on every node that
// knows the mark:
//
//   - a node that adopts a mark drops the items and tombstones it holds up
//     to it;
//   - from then on it treats any write or delete up to the mark as stale,
//     whoever offers it: a replica, a hint, a repair, a migration;
//   - marks only grow, and two nodes that reconcile exchange theirs first,
//     so a node that missed a clear learns of it before it can hand
//     anything back.
//
// A write made after the clear carries a higher version and is kept: the
// clock of every node that adopts a mark moves past it. As with any two
// operations ordered by version, a write made on another node at about
// the same time as the clear lands on one side or the other of the mark.

// Clear empties the cache on every node of the cluster. When it returns,
// this node and every member it could reach have dropped what they held.
// A member that could not be reached drops it when it next reconciles
// with a node that has, and cannot bring a cleared key back meanwhile.
// With anti-entropy off (WithDistMerkleAutoSync) such a member keeps its
// copies, and serves them, until it is restarted.
//
// A node that refuses writes refuses Clear: sentinel.ErrDraining while it
// drains, sentinel.ErrClusterTooSmall below its minimum cluster size.
func (dm *DistMemory) Clear(ctx context.Context) error {
	if ctx.Err() != nil {
		return sentinel.ErrTimeoutOrCanceled
	}

	if dm.draining.Load() {
		return sentinel.ErrDraining
	}

	if dm.refuseBelowMinimum() {
		return sentinel.ErrClusterTooSmall
	}

	mark := dm.clock.next()

	dm.adoptClear(mark)

	dm.announceClear(ctx, mark)

	return nil
}

// adoptClear makes mark this node's clear mark when it is newer than the
// one it holds, and drops everything written up to it. It reports whether
// the mark was new.
//
// A node hears of the same clear from several sides at once: the node
// that cleared tells it, and its own reconciliation may have learned the
// mark a moment earlier. Every caller returns only once the node holds
// nothing up to the mark, whichever of them did the dropping. The common
// call, with a mark the node settled long ago, takes no lock.
func (dm *DistMemory) adoptClear(mark uint64) bool {
	if mark <= dm.clearSettled.Load() {
		return false
	}

	dm.clearMu.Lock()
	defer dm.clearMu.Unlock()

	if mark <= dm.clearSettled.Load() {
		return false // another caller dropped it while this one waited
	}

	// From here on the apply paths turn away anything up to the mark.
	dm.clearedUpTo.Store(mark)

	// What this node coordinates from now on is ordered after the clear,
	// even if its wall clock lags the clock of the node that cleared.
	dm.clock.observe(mark)

	dropped := 0

	for _, sh := range dm.shards {
		dropped += dm.dropShardUpTo(sh, mark)
	}

	dm.dropHintsUpTo(mark)
	dm.clearSettled.Store(mark)

	dm.logger.Info(
		"cache cleared",
		slog.Uint64("up_to_version", mark),
		slog.Int("items_dropped", dropped),
	)

	return true
}

// dropShardUpTo removes the items and tombstones of one shard written up
// to mark and returns how many items went.
//
// It holds the shard's apply lock throughout. The mark is already set, so
// a write that takes the lock afterwards is refused by its own check, and
// one that took it before is in the shard and dropped here.
func (dm *DistMemory) dropShardUpTo(sh *distShard, mark uint64) int {
	sh.mu.Lock()
	defer sh.mu.Unlock()

	// Collected first: the iterator holds the map's read lock, which
	// Remove needs for writing.
	var doomed []string

	for key, item := range sh.items.All() {
		if item.Version <= mark {
			doomed = append(doomed, key)
		}
	}

	for _, key := range doomed {
		sh.items.Remove(key)
		dm.forgetOwnership(sh, key)
	}

	purged := int64(0)

	for key, tomb := range sh.tombs {
		if tomb.version <= mark {
			delete(sh.tombs, key)

			purged++
		}
	}

	dm.metrics.tombstonesActive.Add(-purged)

	return len(doomed)
}

// dropHintsUpTo discards the queued hints for writes and deletes up to
// mark. Their receivers would refuse them as stale.
func (dm *DistMemory) dropHintsUpTo(mark uint64) {
	dm.hintsMu.Lock()

	for nodeID, queue := range dm.hints {
		for key, entry := range queue {
			if entry.item.Version > mark {
				continue
			}

			delete(queue, key)

			dm.hintTotal--

			dm.hintBytes -= entry.size
		}

		if len(queue) == 0 {
			delete(dm.hints, nodeID)
		}
	}

	bytesNow := dm.hintBytes

	dm.hintsMu.Unlock()

	dm.metrics.hintedBytes.Store(bytesNow)
}

// announceClear tells every member on the ring about a clear, all at
// once. A member that does not confirm catches up when it reconciles.
func (dm *DistMemory) announceClear(ctx context.Context, mark uint64) {
	transport := dm.loadTransport()
	if transport == nil || dm.membership == nil {
		return
	}

	peers := dm.ringPeers()

	var (
		wg   sync.WaitGroup
		told atomic.Int64
	)

	for _, peer := range peers {
		wg.Go(func() {
			_, err := transport.Sync(ctx, string(peer.ID), &SyncRequest{
				Op: SyncOpClear, From: string(dm.localNode.ID), ClearedUpTo: mark,
			})
			if err != nil {
				dm.logger.Debug(
					"a member could not be told about the clear",
					slog.String("peer_id", string(peer.ID)),
					slog.Any("err", err),
				)

				return
			}

			told.Add(1)
		})
	}

	wg.Wait()

	if missed := len(peers) - int(told.Load()); missed > 0 {
		dm.logger.Warn(
			"cache cleared; some members could not be told and catch up when they reconcile",
			slog.Int("members", len(peers)),
			slog.Int("not_told", missed),
		)
	}
}
