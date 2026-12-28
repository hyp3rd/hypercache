package tests

import (
	"context"
	"errors"
	"testing"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// isolateUntilSplit cuts the lone node off from the others and waits
// until both sides have taken each other off their rings.
func isolateUntilSplit(t *testing.T, net *SplitNetwork, nodes map[string]*backend.DistMemory, lone string, others ...string) {
	t.Helper()

	net.Isolate(lone, others...)

	split := Eventually(settleTimeout, func() bool {
		if nodes[lone].Ring().Nodes() != 1 {
			return false
		}

		for _, id := range others {
			if nodes[id].Ring().Nodes() != len(others) {
				return false
			}
		}

		return true
	})
	if !split {
		logViews(t, nodes)
		t.Fatalf("the two sides of the partition never took each other off their rings")
	}
}

// Without a minimum cluster size a node cut off from its peers keeps
// serving on its own once it has declared them dead: the consistency
// level is counted over the owners its ring still names, and that is the
// node itself. This is the availability choice, and the test pins it so
// that the guard below is known to be what changes it.
func TestDistMinClusterSize_OffByDefaultALoneNodeKeepsServing(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"a", "b", "c"}
	nodes := startSplitCluster(t, net, ids, detectorOpts(backend.WithDistReplication(3))...)

	requireAllSeeAllAlive(t, nodes, ids, "before the partition")
	isolateUntilSplit(t, net, nodes, "c", "a", "b")

	err := nodes["c"].Set(context.Background(), &cache.Item{Key: "written-alone", Value: []byte("v")})
	if err != nil {
		t.Fatalf("a node on its own, with no minimum cluster size, refused a write: %v", err)
	}
}

// With a minimum cluster size, the side of a partition that is too small
// stops serving: it refuses writes and deletes without applying them and
// answers reads as misses, because what it holds may have been overwritten
// or deleted on the other side. The side that is large enough carries on,
// and the small side serves again once the partition heals.
func TestDistMinClusterSize_SmallSideOfAPartitionStopsServing(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"a", "b", "c"}
	nodes := startSplitCluster(t, net, ids, detectorOpts(
		backend.WithDistReplication(3),
		backend.WithDistMinClusterSize(2),
	)...)

	requireAllSeeAllAlive(t, nodes, ids, "before the partition")

	ctx := context.Background()

	err := nodes["c"].Set(ctx, &cache.Item{Key: "before", Value: []byte("v")})
	if err != nil {
		t.Fatalf("write with the whole cluster up: %v", err)
	}

	isolateUntilSplit(t, net, nodes, "c", "a", "b")

	err = nodes["c"].Set(ctx, &cache.Item{Key: "during", Value: []byte("v")})
	if !errors.Is(err, sentinel.ErrClusterTooSmall) {
		t.Fatalf("a write on the small side: %v, want ErrClusterTooSmall", err)
	}

	if nodes["c"].LocalContains("during") {
		t.Fatal("the refused write was applied on the node that refused it")
	}

	err = nodes["c"].Remove(ctx, "before")
	if !errors.Is(err, sentinel.ErrClusterTooSmall) {
		t.Fatalf("a delete on the small side: %v, want ErrClusterTooSmall", err)
	}

	if !nodes["c"].LocalContains("before") {
		t.Fatal("the refused delete was applied on the node that refused it")
	}

	if _, found := nodes["c"].Get(ctx, "before"); found {
		t.Fatal("the small side answered a read from data it cannot know to be current")
	}

	if got := nodes["c"].Metrics().RefusedClusterTooSmall; got != 3 {
		t.Fatalf("the small side counted %d refused operations, want 3 (a write, a delete, a read)", got)
	}

	err = nodes["a"].Set(ctx, &cache.Item{Key: "during", Value: []byte("on-the-large-side")})
	if err != nil {
		t.Fatalf("a write on the side that is large enough: %v", err)
	}

	if _, found := nodes["b"].Get(ctx, "before"); !found {
		t.Fatal("the side that is large enough lost a key written before the partition")
	}

	net.Heal()
	requireAllSeeAllAlive(t, nodes, ids, "after the partition healed")

	err = nodes["c"].Set(ctx, &cache.Item{Key: "after", Value: []byte("v")})
	if err != nil {
		t.Fatalf("a write on the rejoined node: %v", err)
	}

	if _, found := nodes["c"].Get(ctx, "before"); !found {
		t.Fatal("the rejoined node does not serve the key it held all along")
	}
}

// The minimum is a floor, not a threshold to exceed: a cluster of exactly
// that many members serves.
func TestDistMinClusterSize_ExactlyTheMinimumServes(t *testing.T) {
	t.Parallel()

	dc := SetupInProcessClusterRF(t, 3, 3, backend.WithDistMinClusterSize(3))
	ctx := context.Background()

	err := dc.Nodes[0].Set(ctx, &cache.Item{Key: "shared", Value: []byte("v")})
	if err != nil {
		t.Fatalf("write with exactly the minimum number of members: %v", err)
	}

	if _, found := dc.Nodes[2].Get(ctx, "shared"); !found {
		t.Fatal("a read with exactly the minimum number of members missed")
	}
}

// A node asked by a peer for its copy, or handed a write by a coordinator,
// is not coordinating: the peer that asks counts members for itself. A
// node whose own minimum is not met still plays its part as a replica.
func TestDistMinClusterSize_AReplicaStillAnswersItsPeers(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"a", "b", "strict"}

	// Every read must hear from all three owners, so a read through "a"
	// succeeds only if "strict" answers it. minimum is the node's own
	// minimum cluster size.
	everyOwner := func(minimum int) []backend.DistMemoryOption {
		return []backend.DistMemoryOption{
			backend.WithDistReplication(3),
			backend.WithDistReadConsistency(backend.ConsistencyAll),
			backend.WithDistWriteConsistency(backend.ConsistencyAll),
			backend.WithDistMinClusterSize(minimum),
		}
	}

	nodes := map[string]*backend.DistMemory{
		"a": net.AddNode(t, "a", seedsExcept("a", ids...), everyOwner(0)...),
		"b": net.AddNode(t, "b", seedsExcept("b", ids...), everyOwner(0)...),
		// A minimum this cluster never reaches.
		"strict": net.AddNode(t, "strict", seedsExcept("strict", ids...), everyOwner(5)...),
	}

	for _, id := range ids {
		WaitReady(t, nodes[id])
	}

	requireAllSeeAllAlive(t, nodes, ids, "at the start")

	ctx := context.Background()

	err := nodes["a"].Set(ctx, &cache.Item{Key: "shared", Value: []byte("v")})
	if err != nil {
		t.Fatalf("a write that needs every owner, one of which is below its own minimum: %v", err)
	}

	if !nodes["strict"].LocalContains("shared") {
		t.Fatal("the node below its minimum did not take the write a peer coordinated")
	}

	if _, found := nodes["a"].Get(ctx, "shared"); !found {
		t.Fatal("the node below its minimum did not answer the read a peer coordinated")
	}

	err = nodes["strict"].Set(ctx, &cache.Item{Key: "own", Value: []byte("v")})
	if !errors.Is(err, sentinel.ErrClusterTooSmall) {
		t.Fatalf("a write coordinated by the node below its minimum: %v, want ErrClusterTooSmall", err)
	}
}
