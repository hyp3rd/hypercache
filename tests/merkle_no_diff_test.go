package tests

import (
	"context"
	"testing"
	"time"

	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// TestMerkleNoDiff ensures SyncWith returns quickly when trees are identical.
func TestMerkleNoDiff(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pair := newMerklePair(t)
	da, db := pair.A, pair.B

	// Inject identical data
	for i := range 10 {
		itA := &cache.Item{Key: keyf("nd", i), Value: []byte("v"), Version: uint64(i + 1), Origin: "A", LastUpdated: time.Now()}
		itB := &cache.Item{Key: keyf("nd", i), Value: []byte("v"), Version: uint64(i + 1), Origin: "A", LastUpdated: time.Now()}

		da.DebugInject(itA)
		db.DebugInject(itB)
	}

	err := da.SyncWith(ctx, string(db.LocalNodeID()))
	if err != nil {
		t.Fatalf("sync: %v", err)
	}

	err = db.SyncWith(ctx, string(da.LocalNodeID()))
	if err != nil {
		t.Fatalf("sync2: %v", err)
	}

	// Two nodes holding the same writes summarize them identically, and
	// reconciling them moves nothing.
	if diff := da.BuildMerkleTree().Diff(db.BuildMerkleTree()); len(diff) != 0 {
		t.Fatalf("identical nodes differ on %d leaves", len(diff))
	}

	if pulled := da.Metrics().MerkleKeysPulled + db.Metrics().MerkleKeysPulled; pulled != 0 {
		t.Fatalf("reconciling identical nodes moved %d keys", pulled)
	}

	// A round that finds nothing to do is still a completed round; the
	// counter used to move only when there was something to repair, so
	// a healthy cluster looked as if it never synced.
	if syncs := da.Metrics().MerkleSyncs; syncs != 1 {
		t.Fatalf("one completed round was counted as %d", syncs)
	}
}
