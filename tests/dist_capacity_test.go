package tests

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// localKeys returns the keys a node holds, sorted.
func localKeys(ctx context.Context, t *testing.T, dm *backend.DistMemory) []string {
	t.Helper()

	items, err := dm.List(ctx)
	if err != nil {
		t.Fatalf("list %s: %v", dm.LocalNodeID(), err)
	}

	keys := make([]string, 0, len(items))
	for _, item := range items {
		keys = append(keys, item.Key)
	}

	slices.Sort(keys)

	return keys
}

// alignedWithinCapacity reports whether every node is within capacity and
// all of them hold exactly the same, non-empty, set of keys.
func alignedWithinCapacity(ctx context.Context, t *testing.T, nodes map[string]*backend.DistMemory, capacity int) bool {
	t.Helper()

	var reference []string

	for _, dm := range nodes {
		keys := localKeys(ctx, t, dm)

		if len(keys) == 0 || len(keys) > capacity {
			return false
		}

		if reference == nil {
			reference = keys

			continue
		}

		if !slices.Equal(keys, reference) {
			return false
		}
	}

	return true
}

// A node with a capacity never holds more items than that, however many
// are written, and what it gives up is old data, not what was just
// written.
func TestDistCapacity_NodeNeverHoldsMoreThanItsCapacity(t *testing.T) {
	t.Parallel()

	const (
		capacity = 500
		writes   = 5000
		recent   = 100
	)

	ctx := context.Background()
	net := NewSplitNetwork()
	node := net.AddNode(t, "solo", nil, backend.WithDistCapacity(capacity))

	for i := range writes {
		err := node.Set(ctx, &cache.Item{Key: fmt.Sprintf("item-%05d", i), Value: []byte("v")})
		if err != nil {
			t.Fatalf("write %d: %v", i, err)
		}

		if held := node.Count(ctx); held > capacity {
			t.Fatalf("after %d writes the node holds %d items, over its capacity of %d", i+1, held, capacity)
		}
	}

	if held := node.Count(ctx); held < capacity*9/10 {
		t.Fatalf("the node holds %d items; it should stay close to its capacity of %d", held, capacity)
	}

	for i := writes - recent; i < writes; i++ {
		if _, held := node.LocalItem(fmt.Sprintf("item-%05d", i)); !held {
			t.Fatalf("item %d, among the last %d written, was evicted", i, recent)
		}
	}

	survivors := 0

	for i := range recent {
		if _, held := node.LocalItem(fmt.Sprintf("item-%05d", i)); held {
			survivors++
		}
	}

	if survivors > recent/10 {
		t.Fatalf("%d of the first %d items written survived %d later writes", survivors, recent, writes)
	}

	m := node.Metrics()
	if m.Evictions < writes-capacity {
		t.Fatalf("evictions: got %d, want at least %d", m.Evictions, writes-capacity)
	}

	// Making room is not deleting: nothing must be left behind to block
	// the key from being written again.
	if m.TombstonesActive != 0 {
		t.Fatalf("evictions left %d tombstones", m.TombstonesActive)
	}
}

// Without a capacity nothing is ever evicted.
func TestDistCapacity_UnlimitedByDefault(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	net := NewSplitNetwork()
	node := net.AddNode(t, "roomy", nil)

	const writes = 2000

	for i := range writes {
		_ = node.Set(ctx, &cache.Item{Key: fmt.Sprintf("item-%d", i), Value: []byte("v")})
	}

	if held := node.Count(ctx); held != writes {
		t.Fatalf("a node without capacity holds %d of %d items", held, writes)
	}

	if evicted := node.Metrics().Evictions; evicted != 0 {
		t.Fatalf("a node without capacity evicted %d items", evicted)
	}
}

// Lowering the capacity of a running node brings it down to the new
// bound.
func TestDistCapacity_SetCapacityShrinks(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	net := NewSplitNetwork()
	node := net.AddNode(t, "shrinking", nil)

	for i := range 1000 {
		_ = node.Set(ctx, &cache.Item{Key: fmt.Sprintf("item-%d", i), Value: []byte("v")})
	}

	node.SetCapacity(200)

	if held := node.Count(ctx); held > 200 {
		t.Fatalf("after lowering the capacity to 200 the node holds %d items", held)
	}

	if got := node.Capacity(); got != 200 {
		t.Fatalf("capacity: got %d, want 200", got)
	}
}

// In a cluster every node stays within its capacity, and the owners of a
// key agree on whether it is held: a node that makes room tells the
// other owners, so replicas do not drift apart and anti-entropy has
// nothing to put back.
func TestDistCapacity_OwnersStayAlignedUnderPressure(t *testing.T) {
	t.Parallel()

	const (
		capacity = 300
		writes   = 3000
	)

	ctx := context.Background()
	net := NewSplitNetwork()
	ids := []string{"c1", "c2", "c3"}
	nodes := startSplitCluster(t, net, ids,
		backend.WithDistReplication(3),
		backend.WithDistCapacity(capacity),
		backend.WithDistHydration(false),
	)

	for i := range writes {
		err := nodes[ids[i%len(ids)]].Set(ctx, &cache.Item{Key: fmt.Sprintf("pressure-%05d", i), Value: []byte("v")})
		if err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}

	if !Eventually(settleTimeout, func() bool { return alignedWithinCapacity(ctx, t, nodes, capacity) }) {
		for _, id := range ids {
			t.Logf("node %s holds %d items", id, nodes[id].Count(ctx))
		}

		t.Fatalf("the owners did not settle on the same set of keys within their capacity")
	}

	for _, id := range ids {
		if tombs := nodes[id].Metrics().TombstonesActive; tombs != 0 {
			t.Fatalf("node %s holds %d tombstones after evictions", id, tombs)
		}
	}

	// Aligned replicas give anti-entropy nothing to do.
	pulledBefore := nodes["c1"].Metrics().MerkleKeysPulled

	for _, peer := range []string{"c2", "c3"} {
		err := nodes["c1"].SyncWith(ctx, peer)
		if err != nil {
			t.Fatalf("sync with %s: %v", peer, err)
		}
	}

	if pulled := nodes["c1"].Metrics().MerkleKeysPulled - pulledBefore; pulled != 0 {
		t.Fatalf("anti-entropy pulled %d evicted keys back", pulled)
	}
}
