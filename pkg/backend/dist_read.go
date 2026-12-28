package backend

import (
	"context"
	"slices"

	"github.com/hyp3rd/hypercache/internal/cluster"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// ownerRead is what one owner answered for a key.
type ownerRead struct {
	owner cluster.NodeID
	// state is the live item, or — when deleted is set — an item-shaped
	// marker carrying only the tombstone's key and write stamp. It is nil
	// when the owner holds nothing for the key.
	state *cache.Item
	// deleted reports that the owner holds a tombstone for the key.
	deleted bool
	// reached reports that the owner answered at all. A reached owner
	// with a nil state is a clean miss, which is a valid answer.
	reached bool
}

// getImpl is the business logic for Get, separated so the public Get
// stays a thin tracing/latency wrapper.
func (dm *DistMemory) getImpl(ctx context.Context, key string) (*cache.Item, bool) {
	if dm.readConsistency == ConsistencyOne { // fast local path
		if item, ok := dm.loadLocal(key); ok {
			return item, true
		}
	}

	owners := dm.lookupOwners(key)
	if len(owners) == 0 {
		return nil, false
	}

	if dm.readConsistency == ConsistencyOne {
		return dm.getOne(ctx, key, owners)
	}

	return dm.getWithConsistency(ctx, key, owners)
}

// readOwner asks one owner — this node or a remote one — what it holds
// for key.
func (dm *DistMemory) readOwner(ctx context.Context, key string, owner cluster.NodeID) ownerRead {
	if owner == dm.localNode.ID {
		if item, ok := dm.loadLocal(key); ok {
			return ownerRead{owner: owner, state: item, reached: true}
		}

		if tomb, ok := dm.localTombstone(key); ok {
			return ownerRead{owner: owner, state: tombstoneItem(key, tomb.stamp()), deleted: true, reached: true}
		}

		return ownerRead{owner: owner, reached: true}
	}

	transport := dm.loadTransport()
	if transport == nil {
		return ownerRead{owner: owner}
	}

	dm.metrics.forwardGet.Add(1)

	item, found, err := transport.ForwardGet(ctx, string(owner), key)
	if err != nil {
		return ownerRead{owner: owner}
	}

	return ownerRead{owner: owner, state: item, deleted: !found && item != nil, reached: true}
}

// getOne serves a ConsistencyOne read that missed locally by asking the
// other owners in ring order until one of them has an answer.
//
// A clean miss on one owner is not final: the walk continues, which is
// what lets a node that restarted empty serve — and re-learn — keys its
// peers still hold. A tombstone is final. An item older than a tombstone
// this node holds is a stale copy: that owner is sent the tombstone and
// the walk moves on.
func (dm *DistMemory) getOne(ctx context.Context, key string, owners []cluster.NodeID) (*cache.Item, bool) {
	isOwner := slices.Contains(owners, dm.localNode.ID)
	primaryReached := owners[0] == dm.localNode.ID

	for idx, owner := range owners {
		if owner == dm.localNode.ID { // getImpl already missed locally
			continue
		}

		read := dm.readOwner(ctx, key, owner)
		if !read.reached {
			continue
		}

		if idx == 0 {
			primaryReached = true
		}

		switch dm.judgeOneRead(ctx, key, read, isOwner) {
		case oneReadMiss:
			return nil, false

		case oneReadHit:
			if !primaryReached {
				dm.metrics.readPrimaryPromote.Add(1)
			}

			return read.state, true

		case oneReadContinue:
			continue // this owner settles nothing: ask the next

		default:
			// Unreachable: every verdict is handled above.
		}
	}

	return nil, false
}

// oneReadVerdict is what a ConsistencyOne read does with one owner's
// answer.
type oneReadVerdict uint8

const (
	oneReadContinue oneReadVerdict = iota // nothing conclusive: ask the next owner
	oneReadMiss                           // the key is deleted: stop with a miss
	oneReadHit                            // serve this owner's item
)

// judgeOneRead decides what one reachable owner's answer means for a
// ConsistencyOne read, and applies the repairs that answer calls for.
func (dm *DistMemory) judgeOneRead(ctx context.Context, key string, read ownerRead, isOwner bool) oneReadVerdict {
	if read.state == nil {
		return oneReadContinue
	}

	if read.deleted {
		if isOwner {
			dm.storeTombstone(key, stampOf(read.state))
		}

		return oneReadMiss
	}

	if tomb, ok := dm.localTombstone(key); ok && !stampOf(read.state).supersedes(tomb.stamp()) {
		dm.repairOwner(ctx, read.owner, tombstoneItem(key, tomb.stamp()), true)

		return oneReadContinue
	}

	if isOwner && dm.storeItem(read.state) == applyStored {
		dm.metrics.readRepair.Add(1)
	}

	return oneReadHit
}

// getWithConsistency serves QUORUM and ALL reads.
//
// The consistency level counts owners that answered — with an item, a
// tombstone or a clean miss — not owners that hold the key. That is what
// lets a quorum read succeed with one owner down even when the reachable
// ones disagree: the newest state among the answers wins, and owners
// that answered with something older are repaired.
func (dm *DistMemory) getWithConsistency(ctx context.Context, key string, owners []cluster.NodeID) (*cache.Item, bool) {
	needed := dm.requiredAcks(len(owners), dm.readConsistency)

	var reads []ownerRead

	if dm.parallelReads {
		reads = dm.readOwnersParallel(ctx, key, owners, needed)
	} else {
		reads = dm.readOwnersInOrder(ctx, key, owners, needed)
	}

	reached := 0
	primaryReached := false

	var newest *ownerRead

	for i := range reads {
		read := &reads[i]
		if !read.reached {
			continue
		}

		reached++

		if read.owner == owners[0] {
			primaryReached = true
		}

		if read.state == nil {
			continue
		}

		if newest == nil || dm.chooseNewer(newest.state, read.state) == read.state {
			newest = read
		}
	}

	if reached < needed {
		return nil, false
	}

	if !primaryReached {
		dm.metrics.readPrimaryPromote.Add(1)
	}

	if newest == nil {
		return nil, false
	}

	dm.repairBehind(ctx, reads, newest)

	if newest.deleted {
		return nil, false
	}

	return newest.state, true
}

// readOwnersInOrder asks owners one at a time, in ring order, and stops
// as soon as enough of them have answered.
func (dm *DistMemory) readOwnersInOrder(ctx context.Context, key string, owners []cluster.NodeID, needed int) []ownerRead {
	reads := make([]ownerRead, 0, len(owners))
	reached := 0

	for _, owner := range owners {
		read := dm.readOwner(ctx, key, owner)

		reads = append(reads, read)

		if read.reached {
			reached++
		}

		if reached >= needed {
			break
		}
	}

	return reads
}

// readOwnersParallel asks every owner at once and returns as soon as
// enough of them have answered; the remaining calls are cancelled.
func (dm *DistMemory) readOwnersParallel(ctx context.Context, key string, owners []cluster.NodeID, needed int) []ownerRead {
	results := make(chan ownerRead, len(owners)) // buffered: a late answer never blocks its goroutine

	fetchCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	for _, owner := range owners {
		go func() { results <- dm.readOwner(fetchCtx, key, owner) }()
	}

	reads := make([]ownerRead, 0, len(owners))
	reached := 0

	for range owners {
		read := <-results

		reads = append(reads, read)

		if read.reached {
			reached++
		}

		if reached >= needed {
			break
		}
	}

	return reads
}

// chooseNewer returns whichever of two states carries the newer write
// stamp, recording version conflicts and origin tie-breaks.
func (dm *DistMemory) chooseNewer(itemA, itemB *cache.Item) *cache.Item {
	if itemA == nil {
		return itemB
	}

	if itemB == nil {
		return itemA
	}

	stampA, stampB := stampOf(itemA), stampOf(itemB)
	if stampA == stampB {
		return itemA
	}

	dm.metrics.versionConflicts.Add(1)

	if stampA.version == stampB.version {
		dm.metrics.versionTieBreaks.Add(1)
	}

	if stampB.supersedes(stampA) {
		return itemB
	}

	return itemA
}

// repairBehind brings every owner that answered with something older
// than newest up to date. Owners that were not asked, or did not answer,
// are left to hinted handoff and anti-entropy: a read never writes to an
// owner whose state it has not seen.
func (dm *DistMemory) repairBehind(ctx context.Context, reads []ownerRead, newest *ownerRead) {
	newestStamp := stampOf(newest.state)

	for i := range reads {
		read := &reads[i]
		if !read.reached || read == newest {
			continue
		}

		if read.state == nil && newest.deleted {
			continue // nothing there to delete
		}

		if read.state != nil && !newestStamp.supersedes(stampOf(read.state)) {
			continue // already holds the same write
		}

		dm.repairOwner(ctx, read.owner, newest.state, newest.deleted)
	}
}

// repairOwner sends state to one owner that is behind. deleted selects
// between repairing with an item and repairing with a tombstone. The
// receiver applies it with last-write-wins, so a repair can never undo a
// write that reached the owner in the meantime.
func (dm *DistMemory) repairOwner(ctx context.Context, owner cluster.NodeID, state *cache.Item, deleted bool) {
	if owner == dm.localNode.ID {
		var outcome applyOutcome

		if deleted {
			outcome = dm.storeTombstone(state.Key, stampOf(state))
		} else {
			outcome = dm.storeItem(state)
		}

		if outcome == applyStored {
			dm.metrics.readRepair.Add(1)
		}

		return
	}

	transport := dm.loadTransport()
	if transport == nil {
		return
	}

	dm.metrics.readRepair.Add(1)

	if deleted {
		_ = transport.ForwardRemove(ctx, string(owner), state.Key, state.Version, state.Origin, false)

		return
	}

	if dm.repairQueue != nil {
		dm.repairQueue.enqueue(ctx, owner, state)

		return
	}

	_ = transport.ForwardSet(ctx, string(owner), state, false)
}
