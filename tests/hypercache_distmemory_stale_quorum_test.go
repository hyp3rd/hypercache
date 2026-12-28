package tests

import (
	"context"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// pickNonAheadRequester returns the first cluster node that is not the
// `ahead` replica — quorum-read tests need the read to come from a lagging
// or correct node so the quorum fan-out forces reconciliation.
func pickNonAheadRequester(dc *DistCluster, ahead *backend.DistMemory) *backend.DistMemory {
	for _, n := range dc.Nodes {
		if n.LocalNodeID() != ahead.LocalNodeID() {
			return n
		}
	}

	return dc.Nodes[0]
}

// TestDistMemoryStaleQuorum ensures quorum read returns newest version and repairs stale replicas.
func TestDistMemoryStaleQuorum(t *testing.T) {
	t.Parallel()

	dc := SetupInProcessCluster(
		t, 3,
		backend.WithDistReadConsistency(backend.ConsistencyQuorum),
	)

	const key = "sq-key"

	// Setup uses RF=3 with 3 nodes registered — Lookup must return all
	// three. A non-3 result indicates a test-environment regression
	// (e.g., a node failed to join membership), not a benign condition
	// to skip past.
	owners := dc.Ring.Lookup(key)
	if len(owners) != 3 {
		t.Fatalf("expected 3 owners with RF=3 setup, got %d", len(owners))
	}

	err := dc.ByID(owners[0]).Set(context.Background(), &cache.Item{Key: key, Value: "v1"})
	if err != nil {
		t.Fatalf("seed set: %v", err)
	}

	stored, ok := dc.ByID(owners[0]).LocalItem(key)
	if !ok {
		t.Fatalf("primary does not hold the seeded key")
	}

	// Plant a write one version ahead on owners[1] to simulate a newer
	// write the others missed, and drop the key from owners[2].
	newerVersion := stored.Version + 1
	ahead := dc.ByID(owners[1])
	ahead.DebugInject(&cache.Item{
		Key: key, Value: "v2", Version: newerVersion,
		Origin: string(ahead.LocalNodeID()), LastUpdated: time.Now(),
	})
	dc.ByID(owners[2]).DebugDropLocal(key)

	got, ok := pickNonAheadRequester(dc, ahead).Get(context.Background(), key)
	if !ok {
		t.Fatalf("quorum get failed")
	}

	sval, okCast := got.Value.(string)
	if !okCast || sval != "v2" {
		t.Fatalf("expected quorum to return newer version v2, got=%v (type %T)", got.Value, got.Value)
	}

	// A sequential quorum read consults owners[0] and owners[1]: the
	// stale primary must have been repaired to the newer write. Assert
	// on each node's own store — a Get would be answered by a peer and
	// prove nothing about this replica. owners[2] was not consulted, so
	// the read must not have written to it.
	for _, oid := range owners[:2] {
		it, ok2 := dc.ByID(oid).LocalItem(key)
		if !ok2 || it.Version != newerVersion || it.Value != "v2" {
			t.Fatalf("owner %s does not hold the newer write locally -> (%v,%v)", oid, ok2, it)
		}
	}

	if dc.ByID(owners[2]).LocalContains(key) {
		t.Fatalf("quorum read wrote to owner %s, which it never consulted", owners[2])
	}

	totalRepair := dc.Nodes[0].Metrics().ReadRepair +
		dc.Nodes[1].Metrics().ReadRepair +
		dc.Nodes[2].Metrics().ReadRepair
	if totalRepair == 0 {
		t.Fatalf("expected read repair metric >0")
	}
}
