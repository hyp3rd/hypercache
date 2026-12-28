package backend

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/goccy/go-json"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// Hinted handoff: when an owner cannot be reached during a write or a
// delete, the coordinator keeps the operation as a hint and replays it
// once the owner answers again, until the hint's TTL runs out.
//
// The queue holds at most one hint per (node, key) — the newest write.
// Replicas apply hints with last-write-wins, so older hints for the same
// key would be discarded on arrival anyway; keeping only the newest
// bounds the queue by the number of distinct keys written during an
// outage instead of by the number of writes.

// hintedEntry is one deferred replica operation.
type hintedEntry struct {
	// item is the write to deliver. For a delete it carries only the
	// key and the tombstone's write stamp.
	item     *cache.Item
	remove   bool // deliver as a delete
	queuedAt time.Time
	expire   time.Time
	size     int64      // approximate bytes, for the global byte cap
	source   hintSource // why this hint exists (replication fan-out vs rebalance migration)
}

// hintSource records why a hint landed in the queue. It splits the
// aggregate hint counters into a migration-only view for operators
// tracking ownership-transfer liveness during rebalancing.
type hintSource int8

const (
	// hintSourceReplication marks hints produced by a failed write or
	// delete fan-out to a peer replica.
	hintSourceReplication hintSource = iota
	// hintSourceMigration marks hints produced by a rebalance tick that
	// could not deliver an item to its new primary owner.
	hintSourceMigration
)

// hintAttempt is the result of trying to deliver one hint.
type hintAttempt uint8

const (
	hintSettled     hintAttempt = iota // delivered or expired: drop it
	hintRefused                        // the node answered but does not own the key in its ring view
	hintUnreachable                    // the node could not be reached, or failed the request
)

// hintRefusalBudget is how many refusals one replay pass accepts from a
// node before leaving its remaining hints for the next pass. A refusal
// means the two nodes' ring views disagree, which clears up on its own;
// re-offering every refused hint on every pass would only add load.
const hintRefusalBudget = 8

// hintAdmission is the result of offering a hint to the queue.
type hintAdmission uint8

const (
	hintQueued         hintAdmission = iota // stored (new, or replacing an older hint for the key)
	hintRedundant                           // an equal or newer hint for the key is already queued
	hintDroppedPerNode                      // the per-node cap is reached
	hintDroppedGlobal                       // a global count or byte cap is reached
)

// queueHint defers a write for nodeID.
func (dm *DistMemory) queueHint(nodeID string, item *cache.Item, source hintSource) {
	if dm.hintTTL <= 0 {
		return
	}

	cloned := *item

	dm.enqueueHint(nodeID, hintedEntry{item: &cloned, size: approxHintSize(item), source: source})
}

// queueRemoveHint defers a delete for nodeID.
func (dm *DistMemory) queueRemoveHint(nodeID, key string, stamp writeStamp) {
	if dm.hintTTL <= 0 {
		return
	}

	dm.enqueueHint(nodeID, hintedEntry{
		item:   tombstoneItem(key, stamp),
		remove: true,
		size:   int64(len(key)),
		source: hintSourceReplication,
	})
}

// enqueueHint offers entry to nodeID's queue and records the outcome.
func (dm *DistMemory) enqueueHint(nodeID string, entry hintedEntry) {
	now := time.Now()

	entry.queuedAt = now
	entry.expire = now.Add(dm.hintTTL)

	dm.hintsMu.Lock()

	admission := dm.admitHintLocked(nodeID, entry)
	bytesNow := dm.hintBytes

	dm.hintsMu.Unlock()

	migration := entry.source == hintSourceMigration

	switch admission {
	case hintQueued:
		dm.metrics.hintedQueued.Add(1)
		dm.metrics.hintedBytes.Store(bytesNow)

		if migration {
			dm.metrics.migrationHintQueued.Add(1)
		}

	case hintDroppedPerNode:
		dm.metrics.hintedDropped.Add(1)

		if migration {
			dm.metrics.migrationHintDropped.Add(1)
		}

	case hintDroppedGlobal:
		dm.metrics.hintedGlobalDropped.Add(1)

		if migration {
			dm.metrics.migrationHintDropped.Add(1)
		}

	case hintRedundant:
		return // the queue already covers this write

	default:
		// Unreachable: every admission outcome is handled above.
	}
}

// admitHintLocked stores entry unless a newer hint for the key is
// already queued or a cap is reached. Caller holds hintsMu.
func (dm *DistMemory) admitHintLocked(nodeID string, entry hintedEntry) hintAdmission {
	key := entry.item.Key
	queue := dm.hints[nodeID]

	if prev, ok := queue[key]; ok {
		if !stampOf(entry.item).supersedes(stampOf(prev.item)) {
			return hintRedundant
		}

		queue[key] = entry

		dm.hintBytes += entry.size - prev.size

		return hintQueued
	}

	if dm.hintMaxPerNode > 0 && len(queue) >= dm.hintMaxPerNode {
		return hintDroppedPerNode
	}

	if (dm.hintMaxTotal > 0 && dm.hintTotal >= dm.hintMaxTotal) ||
		(dm.hintMaxBytes > 0 && dm.hintBytes+entry.size > dm.hintMaxBytes) {
		return hintDroppedGlobal
	}

	if dm.hints == nil {
		dm.hints = make(map[string]map[string]hintedEntry)
	}

	if queue == nil {
		queue = make(map[string]hintedEntry)
		dm.hints[nodeID] = queue
	}

	queue[key] = entry

	dm.hintTotal++

	dm.hintBytes += entry.size

	return hintQueued
}

// approxHintSize estimates the bytes a hinted write holds, for the
// global byte cap.
func approxHintSize(item *cache.Item) int64 {
	if item == nil {
		return 0
	}

	total := int64(len(item.Key))

	switch v := item.Value.(type) {
	case string:
		total += int64(len(v))
	case []byte:
		total += int64(len(v))
	default:
		if item.Size > 0 {
			return total + item.Size
		}

		b, err := json.Marshal(v)
		if err == nil {
			total += int64(len(b))
		}
	}

	return total
}

func (dm *DistMemory) startHintReplayIfEnabled(ctx context.Context) {
	if dm.hintReplayInt <= 0 || dm.hintTTL <= 0 {
		return
	}

	if !dm.hintReplayStarted.CompareAndSwap(false, true) {
		return // already running
	}

	dm.loops.Go(func() { dm.hintReplayLoop(ctx) })

	dm.logger.Info(
		"hint replay loop started",
		slog.Duration("interval", dm.hintReplayInt),
		slog.Duration("hint_ttl", dm.hintTTL),
	)
}

func (dm *DistMemory) hintReplayLoop(ctx context.Context) {
	ticker := time.NewTicker(dm.hintReplayInt)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			dm.replayHints(ctx)
		case <-ctx.Done():
			return
		}
	}
}

// replayHints makes one delivery pass over every queued hint.
//
// The queues are detached under the lock and all network I/O happens
// outside it, so a write that needs to queue a new hint never waits on a
// slow or unreachable peer. Hints queued while the pass runs land in a
// fresh queue; what the pass could not deliver is merged back afterwards.
func (dm *DistMemory) replayHints(ctx context.Context) {
	if dm.loadTransport() == nil {
		return
	}

	dm.hintsMu.Lock()

	pending := dm.hints

	dm.hints = nil

	dm.hintsMu.Unlock()

	now := time.Now()

	var (
		settled      int
		settledBytes int64
	)

	for nodeID, queue := range pending {
		count, bytes := dm.replayNodeHints(ctx, nodeID, queue, now)

		settled += count
		settledBytes += bytes
	}

	dm.hintsMu.Lock()

	dm.hintTotal -= settled
	dm.hintBytes -= settledBytes
	dm.restoreHintsLocked(pending)

	bytesNow := dm.hintBytes

	dm.hintsMu.Unlock()

	dm.metrics.hintedBytes.Store(bytesNow)
}

// replayNodeHints tries to deliver one node's hints, removing the ones
// that were delivered or expired from queue. It returns the count and
// bytes of the removed hints.
//
// Once the node proves unreachable it is treated as down for the rest
// of the pass: its remaining hints are kept without another attempt, so
// an unreachable peer costs one timeout per pass rather than one per
// queued hint. A refusal is different — the node is up but does not own
// that key in its view — so the pass moves on to the next hint, up to
// hintRefusalBudget refusals.
func (dm *DistMemory) replayNodeHints(
	ctx context.Context,
	nodeID string,
	queue map[string]hintedEntry,
	now time.Time,
) (int, int64) {
	var (
		settled      int
		settledBytes int64
		refusals     int
		giveUp       bool
	)

	for key, entry := range queue {
		if giveUp && !now.After(entry.expire) {
			continue
		}

		switch dm.attemptHint(ctx, nodeID, entry, now) {
		case hintSettled:
			delete(queue, key)

			settled++

			settledBytes += entry.size

		case hintRefused:
			refusals++

			giveUp = refusals >= hintRefusalBudget

		case hintUnreachable:
			giveUp = true

		default:
			// Unreachable: every attempt outcome is handled above.
		}
	}

	return settled, settledBytes
}

// restoreHintsLocked merges the hints a replay pass could not deliver
// back into the live queues. A hint queued for the same key while the
// pass ran wins when it is newer. Caller holds hintsMu.
func (dm *DistMemory) restoreHintsLocked(pending map[string]map[string]hintedEntry) {
	for nodeID, leftovers := range pending {
		if len(leftovers) == 0 {
			continue
		}

		if dm.hints == nil {
			dm.hints = make(map[string]map[string]hintedEntry, len(pending))
		}

		queue := dm.hints[nodeID]
		if queue == nil {
			dm.hints[nodeID] = leftovers

			continue
		}

		for key, entry := range leftovers {
			current, ok := queue[key]
			if !ok {
				queue[key] = entry

				continue
			}

			// Both are counted; exactly one survives.
			dm.hintTotal--

			if stampOf(entry.item).supersedes(stampOf(current.item)) {
				queue[key] = entry

				dm.hintBytes -= current.size
			} else {
				dm.hintBytes -= entry.size
			}
		}
	}
}

// attemptHint tries to deliver one hint and classifies what happened.
func (dm *DistMemory) attemptHint(ctx context.Context, nodeID string, entry hintedEntry, now time.Time) hintAttempt {
	migration := entry.source == hintSourceMigration

	if now.After(entry.expire) {
		dm.metrics.hintedExpired.Add(1)

		if migration {
			dm.metrics.migrationHintExpired.Add(1)
		}

		return hintSettled
	}

	transport := dm.loadTransport()
	if transport == nil {
		return hintUnreachable
	}

	var err error

	if entry.remove {
		err = transport.ForwardRemove(ctx, nodeID, entry.item.Key, entry.item.Version, entry.item.Origin, false)
	} else {
		// A hint queued by a hand-over stands in for the hand-over: the
		// new primary must pass the item on to its replicas, as it would
		// have had the first attempt reached it.
		err = transport.ForwardSet(ctx, nodeID, entry.item, entry.source == hintSourceMigration)
	}

	if err != nil {
		// Retain on any error: a briefly unreachable peer surfaces as a
		// dial error, EOF or deadline depending on the transport. The
		// hint TTL bounds how long a permanently broken target is retried.
		dm.logger.Debug(
			"hint replay attempt failed; retaining for retry",
			slog.String("peer_id", nodeID),
			slog.Int("key_length", len(entry.item.Key)),
			slog.Any("err", err),
		)

		if errors.Is(err, sentinel.ErrNotOwner) {
			return hintRefused
		}

		return hintUnreachable
	}

	dm.metrics.hintedReplayed.Add(1)

	if migration {
		dm.metrics.migrationHintReplayed.Add(1)

		// last_age_ns is the queue residency of the most recently
		// replayed migration hint: how long the last migration retry
		// waited for the new primary to come back.
		if !entry.queuedAt.IsZero() {
			dm.metrics.migrationHintLastAgeNanos.Store(now.Sub(entry.queuedAt).Nanoseconds())
		}
	}

	return hintSettled
}
