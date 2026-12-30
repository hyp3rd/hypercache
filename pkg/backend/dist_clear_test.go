package backend

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// clearCalls is an in-process transport that counts the clear calls it
// carries.
type clearCalls struct {
	*InProcessTransport

	sent atomic.Int64
}

func (c *clearCalls) Sync(ctx context.Context, nodeID string, req *SyncRequest) (*SyncResponse, error) {
	if req.Op == SyncOpClear {
		c.sent.Add(1)
	}

	return c.InProcessTransport.Sync(ctx, nodeID, req)
}

// clearCluster starts nodes that replicate every key twice and reports
// the clear calls that travel between them.
func clearCluster(t *testing.T, ids []string) (map[string]*DistMemory, *clearCalls) {
	t.Helper()

	var (
		calls = &clearCalls{InProcessTransport: NewInProcessTransport()}
		nodes = make(map[string]*DistMemory, len(ids))
	)

	for _, id := range ids {
		nodes[id] = ownViewNode(t, calls, calls.InProcessTransport, id, ids, WithDistReplication(2))
	}

	return nodes, calls
}

// writeUnseenBy writes count keys through the coordinator that the node
// named unseen holds no copy of, so that nothing tells that node how far
// the coordinator's clock has run.
func writeUnseenBy(ctx context.Context, t *testing.T, coordinator *DistMemory, unseen string, count int) {
	t.Helper()

	written := 0

	for i := 0; written < count; i++ {
		key := fmt.Sprintf("key-%d", i)
		if slices.Contains(coordinator.lookupOwners(key), cluster.NodeID(unseen)) {
			continue
		}

		err := coordinator.Set(ctx, &cache.Item{Key: key, Value: []byte("v")})
		if err != nil {
			t.Fatalf("write %q: %v", key, err)
		}

		written++
	}
}

// requireKeptAfterClear writes one key through every node and fails
// unless each of its owners holds it: what is written after a clear is
// newer than the clear, whichever node takes the write.
func requireKeptAfterClear(ctx context.Context, t *testing.T, nodes map[string]*DistMemory) {
	t.Helper()

	for id, node := range nodes {
		key := "after-" + id

		err := node.Set(ctx, &cache.Item{Key: key, Value: []byte("v")})
		if err != nil {
			t.Fatalf("write %q after the clear: %v", key, err)
		}

		for _, owner := range node.lookupOwners(key) {
			if !nodes[string(owner)].LocalContains(key) {
				t.Errorf("%s, written through %s after the clear, is not held by its owner %s", key, id, owner)
			}
		}
	}
}

// The version of a write comes from the clock of the node that
// coordinated it, and that clock can be ahead of the clock of the node
// that is asked to clear: its machine's clock runs fast, or it issued
// versions faster than time passed. What it wrote before the clear then
// carries versions the clearing node has not reached. The clear was asked
// for after those writes were made, and takes them too.
func TestClear_TakesWhatANodeWithAFasterClockWrote(t *testing.T) {
	t.Parallel()

	// One second, in the microseconds versions are counted in.
	const ahead = 1_000_000

	ctx := context.Background()
	ids := []string{"a", "b", "c"}
	nodes, calls := clearCluster(t, ids)

	nodes["a"].clock.observe(wallMicros() + ahead)

	writeUnseenBy(ctx, t, nodes["a"], "b", 20)

	err := nodes["b"].Clear(ctx)
	if err != nil {
		t.Fatalf("clear: %v", err)
	}

	for _, id := range ids {
		if held := nodes[id].itemsHeld(); held != 0 {
			t.Errorf("%s holds %d items after the clear, want none", id, held)
		}
	}

	requireKeptAfterClear(ctx, t, nodes)

	// Each of the two members was told twice: with the mark of the node
	// that cleared, and with one that covers the faster clock.
	if sent := calls.sent.Load(); sent != 4 {
		t.Errorf("the clear took %d calls, want 4", sent)
	}
}

// With clocks that agree, a clear takes one call per member.
func TestClear_TellsEveryMemberOnceWhenClocksAgree(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	ids := []string{"a", "b", "c"}
	nodes, calls := clearCluster(t, ids)

	writeUnseenBy(ctx, t, nodes["a"], "b", 20)

	// Twenty writes can put the clock of a at most twenty microseconds
	// ahead of the time of day. Past that, every clock is behind it.
	time.Sleep(time.Millisecond)

	err := nodes["b"].Clear(ctx)
	if err != nil {
		t.Fatalf("clear: %v", err)
	}

	for _, id := range ids {
		if held := nodes[id].itemsHeld(); held != 0 {
			t.Errorf("%s holds %d items after the clear, want none", id, held)
		}
	}

	requireKeptAfterClear(ctx, t, nodes)

	if sent := calls.sent.Load(); sent != 2 {
		t.Errorf("the clear took %d calls, want one for each of the two members", sent)
	}
}

// How far a member's clock has run has to reach the node that clears over
// the wire a cluster uses, not only between the nodes of one process.
func TestClear_OverHTTPTakesWhatANodeWithAFasterClockWrote(t *testing.T) {
	t.Parallel()

	const ahead = 1_000_000

	ctx := context.Background()
	trio := httpCluster(t, WithDistReplication(2))
	fast, clearing := trio[0], trio[1]

	nodes := make(map[string]*DistMemory, len(trio))
	for _, node := range trio {
		nodes[string(node.localNode.ID)] = node
	}

	fast.clock.observe(wallMicros() + ahead)

	writeUnseenBy(ctx, t, fast, string(clearing.localNode.ID), 20)

	err := clearing.Clear(ctx)
	if err != nil {
		t.Fatalf("clear: %v", err)
	}

	for id, node := range nodes {
		if held := node.itemsHeld(); held != 0 {
			t.Errorf("%s holds %d items after the clear, want none", id, held)
		}
	}

	requireKeptAfterClear(ctx, t, nodes)
}
