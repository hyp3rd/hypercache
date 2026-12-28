package tests

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// syncOpts turns on the background work that moves data between nodes
// without being asked: anti-entropy, hint replay and rebalancing, all at
// test speed. A clear has to hold against every one of them.
func syncOpts(extra ...backend.DistMemoryOption) []backend.DistMemoryOption {
	return append([]backend.DistMemoryOption{
		backend.WithDistMerkleAutoSync(testHeartbeat),
		backend.WithDistHintReplayInterval(testHeartbeat),
		backend.WithDistRebalanceInterval(testHeartbeat),
	}, extra...)
}

// itemsHeld returns how many items the given nodes hold between them.
func itemsHeld(ctx context.Context, nodes map[string]*backend.DistMemory, ids ...string) int {
	total := 0

	for _, id := range ids {
		total += nodes[id].Count(ctx)
	}

	return total
}

// requireStaysEmpty fails if any of the nodes holds an item now, or comes
// to hold one while the background work of the cluster runs for a while.
func requireStaysEmpty(ctx context.Context, t *testing.T, nodes map[string]*backend.DistMemory, ids []string, when string) {
	t.Helper()

	const rounds = 25

	for range rounds {
		if held := itemsHeld(ctx, nodes, ids...); held != 0 {
			for _, id := range ids {
				t.Logf("%s holds %d items", id, nodes[id].Count(ctx))
			}

			t.Fatalf("%s: the cluster holds %d items, want none", when, held)
		}

		time.Sleep(testHeartbeat)
	}
}

// Clear empties the cache, not the node it is called on. Every node has
// dropped its copies when the call returns, and nothing the cluster does
// by itself afterwards brings a cleared key back. What is written after
// the clear is kept.
func TestDistClear_EmptiesEveryNodeForGood(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"a", "b", "c"}
	nodes := startSplitCluster(t, net, ids, syncOpts(backend.WithDistReplication(2))...)

	requireAllSeeAllAlive(t, nodes, ids, "at the start")

	ctx := context.Background()

	writeKeys(ctx, t, nodes["a"], "cleared", 200)

	for _, id := range ids {
		if nodes[id].Count(ctx) == 0 {
			t.Fatalf("%s holds nothing before the clear: the test would prove nothing", id)
		}
	}

	err := nodes["b"].Clear(ctx)
	if err != nil {
		t.Fatalf("clear: %v", err)
	}

	requireStaysEmpty(ctx, t, nodes, ids, "after the clear")

	kept := writeKeys(ctx, t, nodes["c"], "kept", 50)

	requireReadableFrom(ctx, t, nodes, ids, kept)
}

// A node that could not be reached when the cache was cleared still holds
// everything. When it is back, the clear has to win: the node drops what
// it holds, and its copies do not flow back to the nodes that cleared,
// whether through anti-entropy, through the hints queued for it, or
// through a read.
func TestDistClear_NodeThatMissedItDoesNotBringTheDataBack(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"a", "b", "c"}
	nodes := startSplitCluster(t, net, ids, syncOpts(backend.WithDistReplication(3))...)

	requireAllSeeAllAlive(t, nodes, ids, "at the start")

	ctx := context.Background()

	before := writeKeys(ctx, t, nodes["a"], "before", 100)

	net.Isolate("c", "a", "b")

	// Written while c is away: a and b keep them and queue hints for c.
	writeKeys(ctx, t, nodes["a"], "during", 100)

	err := nodes["a"].Clear(ctx)
	if err != nil {
		t.Fatalf("clear with one node unreachable: %v", err)
	}

	if held := itemsHeld(ctx, nodes, "a", "b"); held != 0 {
		t.Fatalf("the nodes that were reached hold %d items after the clear", held)
	}

	if nodes["c"].Count(ctx) == 0 {
		t.Fatal("the unreachable node holds nothing: the test would prove nothing")
	}

	net.Heal()

	caughtUp := Eventually(settleTimeout, func() bool { return nodes["c"].Count(ctx) == 0 })
	if !caughtUp {
		t.Fatalf("the node that missed the clear still holds %d items", nodes["c"].Count(ctx))
	}

	requireStaysEmpty(ctx, t, nodes, ids, "after the node that missed the clear came back")

	for _, id := range ids {
		if _, found := nodes[id].Get(ctx, before[0]); found {
			t.Fatalf("a key cleared from the cache is readable through %s", id)
		}
	}
}

// A clear is a write to the whole cache. A node that refuses writes
// refuses it too, and clears nothing.
func TestDistClear_RefusedWhereWritesAre(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	draining := SetupInProcessClusterRF(t, 2, 2)

	writeEach(t, draining.Nodes[0], []string{"held"}, "v")

	err := draining.Nodes[0].Drain(ctx)
	if err != nil {
		t.Fatalf("drain: %v", err)
	}

	err = draining.Nodes[0].Clear(ctx)
	if !errors.Is(err, sentinel.ErrDraining) {
		t.Fatalf("clear on a draining node: %v, want ErrDraining", err)
	}

	if !draining.Nodes[1].LocalContains("held") || !draining.Nodes[0].LocalContains("held") {
		t.Fatal("a refused clear dropped data")
	}

	alone := NewSplitNetwork().AddNode(t, "alone", nil, backend.WithDistReplication(1), backend.WithDistMinClusterSize(2))

	WaitReady(t, alone)

	alone.DebugInject(&cache.Item{Key: "held", Value: []byte("v"), Version: 1, Origin: "alone"})

	err = alone.Clear(ctx)
	if !errors.Is(err, sentinel.ErrClusterTooSmall) {
		t.Fatalf("clear on a node below its minimum cluster size: %v, want ErrClusterTooSmall", err)
	}

	if !alone.LocalContains("held") {
		t.Fatal("a refused clear dropped data")
	}
}
