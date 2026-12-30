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
// The mark has to be past every write made before the clear, and a write
// is versioned by the clock of the node that coordinated it. That clock
// can be ahead of the clock of the node that clears: machines disagree
// about the time, and a node that issues versions faster than one a
// microsecond runs ahead of it. So a member that is told of a clear
// answers with how far its own clock has run. When that is past the mark,
// the member holds writes the mark does not cover, and the clear is told
// again with a mark that does.
//
// A write made after the clear carries a higher version and is kept: the
// clock of every node that adopts a mark moves past it. As with any two
// operations ordered by version, a write made on another node while the
// clear is under way lands on one side or the other of the mark.

// clearRounds bounds how often a clear is told to the members: once with
// the mark of the node that clears, and again for as long as a member
// answers that its clock is past the mark. The second round covers what
// every member it reached had written before the clear. A third covers a
// member that only then could be reached. Past that, a clock that is
// still ahead belongs to a member that keeps writing while it is told,
// and those writes are not older than the clear.
const clearRounds = 3

// Clear empties the cache on every node of the cluster. When it returns,
// this node and every member it could reach have dropped what they held,
// whatever clock the writes were made by.
//
// A member that could not be reached drops what it holds when it next
// reconciles with a node that was, and cannot bring a cleared key back
// meanwhile. With anti-entropy off (WithDistMerkleAutoSync) such a member
// keeps its copies, and serves them, until it is restarted. Its clock is
// not known to the clear either: what it wrote with a clock ahead of
// every node that was reached is ordered after the clear, and stays.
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

	var (
		mark = dm.clock.next()
		told clearTold
	)

	for range clearRounds {
		dm.adoptClear(mark)

		told = dm.announceClear(ctx, mark)
		if told.furthest <= mark {
			break
		}

		// A member's clock is past the mark: it holds writes made before
		// the clear that the mark does not cover.
		mark = told.furthest
	}

	if told.missed > 0 {
		dm.logger.Warn(
			"cache cleared; some members could not be told and catch up when they reconcile",
			slog.Int("members", told.members),
			slog.Int("not_told", told.missed),
		)
	}

	return nil
}

// clearTold is what telling the members about a clear came to.
type clearTold struct {
	// furthest is how far the clock of the member furthest ahead has run,
	// zero when no member answered.
	furthest uint64
	// members is the number of members there were to tell, and missed
	// how many of them could not be told.
	members int
	missed  int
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
func (dm *DistMemory) announceClear(ctx context.Context, mark uint64) clearTold {
	transport := dm.loadTransport()
	if transport == nil || dm.membership == nil {
		return clearTold{}
	}

	peers := dm.ringPeers()

	var (
		wg   sync.WaitGroup
		told atomic.Int64
		// The furthest any member's clock has run: a clock is a value
		// that only moves up, which is what is wanted here too.
		furthest versionClock
	)

	for _, peer := range peers {
		wg.Go(func() {
			resp, err := transport.Sync(ctx, string(peer.ID), &SyncRequest{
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

			if resp != nil {
				furthest.observe(resp.Clock)
			}
		})
	}

	wg.Wait()

	return clearTold{furthest: furthest.latest(), members: len(peers), missed: len(peers) - int(told.Load())}
}
