package cluster

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cespare/xxhash/v2"
)

func ringNodes(ids ...string) []*Node {
	out := make([]*Node, 0, len(ids))
	for _, id := range ids {
		out = append(out, NewNode(id, id+":7946"))
	}

	return out
}

// spotParts splits one VNodeHashes entry, "hash:nodeID", at the last colon.
type spotParts struct {
	hash string
	node NodeID
}

func splitSpot(spot string) spotParts {
	hash, node, found := strings.CutLast(spot, ":")
	if !found {
		return spotParts{hash: spot}
	}

	return spotParts{hash: hash, node: NodeID(node)}
}

// distinctPositions counts the distinct hash positions a ring holds.
func distinctPositions(r *Ring) int {
	seen := map[string]struct{}{}

	for _, spot := range r.VNodeHashes() {
		seen[splitSpot(spot).hash] = struct{}{}
	}

	return len(seen)
}

// A ring must place every virtual node at its own position: with more
// than 256 virtual nodes per node the index used to wrap at one byte, so
// 1024 virtual nodes collapsed onto 256 positions.
func TestRing_VirtualNodesBeyondOneByteStayDistinct(t *testing.T) {
	t.Parallel()

	const vnodes = 1024

	r := NewRing(WithVirtualNodes(vnodes))
	r.Build(ringNodes("solo"))

	if got := distinctPositions(r); got != vnodes {
		t.Fatalf("distinct positions: got %d, want %d", got, vnodes)
	}
}

// Placement for up to 256 virtual nodes must not change: a node running
// this code has to agree on key ownership with peers that built their
// ring before the index was widened.
func TestRing_PlacementUnchangedUpTo256VirtualNodes(t *testing.T) {
	t.Parallel()

	const vnodes = 256

	r := NewRing(WithVirtualNodes(vnodes))
	r.Build(ringNodes("node-a"))

	want := make([]string, 0, vnodes)

	for i := range vnodes {
		legacy := append([]byte("node-a"), byte(i))

		want = append(want, fmt.Sprintf("%016x:%s", xxhash.Sum64(legacy), "node-a"))
	}

	slices.Sort(want)

	got := r.VNodeHashes()
	slices.Sort(got)

	if !slices.Equal(got, want) {
		t.Fatalf("ring positions differ from the single-byte index encoding")
	}
}

func TestRing_LookupIsIndependentOfBuildOrder(t *testing.T) {
	t.Parallel()

	forward := NewRing(WithReplication(3))
	forward.Build(ringNodes("a", "b", "c", "d", "e"))

	reverse := NewRing(WithReplication(3))
	reverse.Build(ringNodes("e", "d", "c", "b", "a"))

	for i := range 500 {
		key := fmt.Sprintf("key-%d", i)

		if !slices.Equal(forward.Lookup(key), reverse.Lookup(key)) {
			t.Fatalf("owners of %q depend on build order: %v vs %v", key, forward.Lookup(key), reverse.Lookup(key))
		}
	}
}

func TestRing_LookupReturnsDistinctOwners(t *testing.T) {
	t.Parallel()

	r := NewRing(WithReplication(3))
	r.Build(ringNodes("a", "b", "c", "d"))

	for i := range 500 {
		owners := r.Lookup(fmt.Sprintf("key-%d", i))
		if len(owners) != 3 {
			t.Fatalf("owners: got %d, want 3 (%v)", len(owners), owners)
		}

		seen := map[NodeID]struct{}{}
		for _, id := range owners {
			seen[id] = struct{}{}
		}

		if len(seen) != len(owners) {
			t.Fatalf("duplicate owner in %v", owners)
		}
	}
}

// With fewer nodes than the replication factor every node is an owner,
// and the lookup must stop there rather than walk the whole ring looking
// for a node that does not exist.
func TestRing_FewerNodesThanReplication(t *testing.T) {
	t.Parallel()

	r := NewRing(WithReplication(3))
	r.Build(ringNodes("a", "b"))

	owners := r.Lookup("some-key")
	if len(owners) != 2 {
		t.Fatalf("owners: got %v, want both nodes", owners)
	}

	if !r.Owns("some-key", "a") || !r.Owns("some-key", "b") {
		t.Fatalf("both nodes must own the key")
	}

	if r.Owns("some-key", "c") {
		t.Fatalf("an absent node cannot own a key")
	}
}

func TestRing_EmptyRing(t *testing.T) {
	t.Parallel()

	r := NewRing(WithReplication(3))

	if owners := r.Lookup("k"); owners != nil {
		t.Fatalf("empty ring returned owners %v", owners)
	}

	if r.Owns("k", "a") {
		t.Fatalf("empty ring owns nothing")
	}

	if got := r.Nodes(); got != 0 {
		t.Fatalf("nodes: got %d, want 0", got)
	}
}

func TestRing_LookupIntoReusesTheBuffer(t *testing.T) { //nolint:paralleltest // testing.AllocsPerRun refuses to run in a parallel test
	r := NewRing(WithReplication(3))
	r.Build(ringNodes("a", "b", "c", "d"))

	var buf [4]NodeID

	allocs := testing.AllocsPerRun(200, func() {
		owners := r.LookupInto("alloc-key", buf[:0])
		if len(owners) != 3 {
			panic("unexpected owner count")
		}
	})
	if allocs != 0 {
		t.Fatalf("LookupInto allocated %.1f times per call", allocs)
	}

	if !slices.Equal(r.LookupInto("alloc-key", buf[:0]), r.Lookup("alloc-key")) {
		t.Fatalf("LookupInto and Lookup disagree")
	}
}

// Every node should own a share of the key space close to 1/N.
func TestRing_KeysSpreadAcrossNodes(t *testing.T) {
	t.Parallel()

	const (
		nodes = 5
		keys  = 20000
	)

	ids := make([]string, 0, nodes)
	for i := range nodes {
		ids = append(ids, fmt.Sprintf("node-%d", i))
	}

	r := NewRing(WithVirtualNodes(128))
	r.Build(ringNodes(ids...))

	counts := map[NodeID]int{}

	for i := range keys {
		counts[r.Lookup(fmt.Sprintf("key-%d", i))[0]]++
	}

	for id, n := range counts {
		share := float64(n) / keys
		if share < 0.10 || share > 0.30 {
			t.Errorf("node %s owns %.1f%% of keys, want roughly 20%%", id, share*100)
		}
	}

	if len(counts) != nodes {
		t.Fatalf("only %d of %d nodes own keys", len(counts), nodes)
	}
}

// Lookups read a snapshot, so they must be safe while the ring is rebuilt.
func TestRing_ConcurrentBuildAndLookup(t *testing.T) {
	t.Parallel()

	r := NewRing(WithReplication(2))
	r.Build(ringNodes("a", "b", "c"))

	var wg sync.WaitGroup

	wg.Go(func() {
		for i := range 200 {
			if i%2 == 0 {
				r.Build(ringNodes("a", "b", "c", "d"))
			} else {
				r.Build(ringNodes("a", "b"))
			}
		}
	})

	var wrong atomic.Int64

	for range 4 {
		wg.Go(func() {
			for i := range 2000 {
				if len(r.Lookup(fmt.Sprintf("key-%d", i))) != 2 {
					wrong.Add(1)
				}
			}
		})
	}

	wg.Wait()

	if got := wrong.Load(); got != 0 {
		t.Fatalf("%d lookups did not return two owners while the ring was rebuilt", got)
	}
}

func BenchmarkRing_Lookup(b *testing.B) {
	r := NewRing(WithReplication(3))
	r.Build(ringNodes("a", "b", "c", "d", "e"))

	b.ReportAllocs()

	for b.Loop() {
		_ = r.Lookup("benchmark-key")
	}
}

func BenchmarkRing_LookupInto(b *testing.B) {
	r := NewRing(WithReplication(3))
	r.Build(ringNodes("a", "b", "c", "d", "e"))

	var buf [4]NodeID

	b.ReportAllocs()

	for b.Loop() {
		_ = r.LookupInto("benchmark-key", buf[:0])
	}
}

func BenchmarkRing_LookupParallel(b *testing.B) {
	r := NewRing(WithReplication(3))
	r.Build(ringNodes("a", "b", "c", "d", "e"))

	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		var buf [4]NodeID

		for pb.Next() {
			_ = r.LookupInto("benchmark-key", buf[:0])
		}
	})
}
