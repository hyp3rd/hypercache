package backend

import (
	"context"
	"time"
)

// fetchAndAdopt reconciles one key with a remote node during Merkle
// anti-entropy.
//
// Only what the remote explicitly holds changes local state: a live item
// or a tombstone is applied with last-write-wins, so it is adopted when
// newer and ignored otherwise. A remote that holds nothing for the key
// proves nothing — it may have restarted empty, missed the write, or not
// be an owner — so absence never deletes local data. When this node
// holds a tombstone newer than the item the remote returned, the remote
// is sent the tombstone.
func (dm *DistMemory) fetchAndAdopt(ctx context.Context, nodeID, key string) {
	transport := dm.loadTransport()
	if transport == nil {
		return
	}

	remote, found, err := transport.ForwardGet(ctx, nodeID, key)
	if err != nil || remote == nil {
		return
	}

	if !found { // the remote holds a tombstone
		dm.storeTombstone(key, stampOf(remote))

		return
	}

	if dm.storeItem(remote) == applyStored {
		dm.metrics.merkleKeysPulled.Add(1)

		return
	}

	if tomb, ok := dm.localTombstone(key); ok && tomb.stamp().supersedes(stampOf(remote)) {
		_ = transport.ForwardRemove(ctx, nodeID, key, tomb.version, tomb.origin, false)
	}
}

// merkleEntries gathers the (key, version) pairs — live items and
// tombstones — that the Merkle tree is built over. Items whose TTL has
// elapsed are skipped, so a replica that has not lazily dropped an
// expired item yet does not look divergent from one that has.
func (dm *DistMemory) merkleEntries() []merkleKV {
	entries := make([]merkleKV, 0, merklePreallocEntries)
	now := time.Now()

	for _, shard := range dm.shards {
		if shard == nil {
			continue
		}

		for key, item := range shard.items.All() {
			if expiredAt(item, now) {
				continue
			}

			entries = append(entries, merkleKV{k: key, v: item.Version})
		}

		shard.mu.RLock()

		for key, tomb := range shard.tombs {
			entries = append(entries, merkleKV{k: key, v: tomb.version})
		}

		shard.mu.RUnlock()
	}

	return entries
}
