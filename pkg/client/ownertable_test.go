package client

import (
	"slices"
	"strconv"
	"testing"

	"github.com/hyp3rd/hypercache/internal/cluster"
)

// ringFixture builds a cluster ring of the given shape and the owner
// table for the same members. Every member is addressable, at a URL
// equal to its id, except the ones listed in hidden.
func ringFixture(members, replication, virtualNodes int, hidden ...string) (*cluster.Ring, *ownerTable) {
	nodes := make([]*cluster.Node, 0, members)
	byNode := make(map[string]*endpoint, members)

	for i := range members {
		id := "node-" + strconv.Itoa(i)

		nodes = append(nodes, &cluster.Node{ID: cluster.NodeID(id)})

		if !slices.Contains(hidden, id) {
			byNode[id] = &endpoint{url: id}
		}
	}

	ring := cluster.NewRing(cluster.WithReplication(replication), cluster.WithVirtualNodes(virtualNodes))
	ring.Build(nodes)

	return ring, newOwnerTable(replication, virtualNodes, nodes, byNode)
}

// ownerIDs returns the ids of the owners the table names for key.
func ownerIDs(table *ownerTable, key string) []string {
	owners := table.owners(key, nil)

	ids := make([]string, 0, len(owners))
	for _, ep := range owners {
		ids = append(ids, ep.url)
	}

	return ids
}

// TestOwnerTable_AgreesWithTheClusterRing pins the client's routing
// table to the ring the nodes use: every owner the ring names comes
// back as that member's endpoint, in the ring's order, across cluster
// shapes that include a single node, more replicas than nodes, and more
// virtual nodes than fit the ring's one-byte index.
func TestOwnerTable_AgreesWithTheClusterRing(t *testing.T) {
	t.Parallel()

	shapes := []struct{ members, replication, virtualNodes int }{
		{1, 1, 64},
		{1, 3, 64},
		{2, 3, 64},
		{3, 1, 1},
		{3, 2, 8},
		{3, 3, 64},
		{5, 3, 64},
		{12, 3, 64},
		{12, 5, 128},
		{4, 2, 300},
	}

	const keys = 2000

	for _, shape := range shapes {
		ring, table := ringFixture(shape.members, shape.replication, shape.virtualNodes)
		if table == nil {
			t.Fatalf("%+v: no owner table was built", shape)
		}

		for i := range keys {
			key := "key:" + strconv.Itoa(i) + "/" + strconv.Itoa(i*7919)

			want := make([]string, 0, shape.replication)
			for _, id := range ring.Lookup(key) {
				want = append(want, string(id))
			}

			if got := ownerIDs(table, key); !slices.Equal(got, want) {
				t.Fatalf("%+v: owners of %q are %v, the cluster ring says %v", shape, key, got, want)
			}
		}
	}
}

// TestOwnerTable_OwnersWithoutAnAddressAreNotReplaced pins what the table
// does with a member the client cannot reach: it is left out, and the
// member after the key's owners on the ring does not take its place.
// A request sent there would land on a node that holds no copy.
func TestOwnerTable_OwnersWithoutAnAddressAreNotReplaced(t *testing.T) {
	t.Parallel()

	const hidden = "node-1"

	ring, table := ringFixture(5, 2, 64, hidden)

	for i := range 2000 {
		key := "key:" + strconv.Itoa(i)

		want := make([]string, 0, 2)

		for _, id := range ring.Lookup(key) {
			if string(id) != hidden {
				want = append(want, string(id))
			}
		}

		if got := ownerIDs(table, key); !slices.Equal(got, want) {
			t.Fatalf("owners of %q are %v, want the addressable owners %v", key, got, want)
		}
	}
}

// TestOwnerTable_IsNotBuiltWithoutARing pins the cases in which the
// client routes without a ring rather than with a wrong one.
func TestOwnerTable_IsNotBuiltWithoutARing(t *testing.T) {
	t.Parallel()

	nodes := []*cluster.Node{{ID: "node-0"}, {ID: "node-1"}}
	byNode := map[string]*endpoint{"node-0": {url: "node-0"}}

	tests := []struct {
		name                      string
		replication, virtualNodes int
		nodes                     []*cluster.Node
		byNode                    map[string]*endpoint
	}{
		{"no replication factor", 0, 64, nodes, byNode},
		{"no virtual node count", 3, 0, nodes, byNode},
		{"no members", 3, 64, nil, byNode},
		{"no addressable member", 3, 64, nodes, map[string]*endpoint{}},
		{"an absurd ring size", 3, ringSizeLimit, nodes, byNode},
	}

	for _, tc := range tests {
		if newOwnerTable(tc.replication, tc.virtualNodes, tc.nodes, tc.byNode) != nil {
			t.Errorf("%s: an owner table was built", tc.name)
		}
	}
}

// BenchmarkOwnerTableLookup measures one owner lookup, alone and from
// every processor at once: with nothing shared being written, the
// parallel figure should fall with the number of processors.
func BenchmarkOwnerTableLookup(b *testing.B) {
	_, table := ringFixture(5, 3, 64)

	b.Run("serial", func(b *testing.B) {
		var buf [inlinePlan]*endpoint

		b.ReportAllocs()

		for b.Loop() {
			_ = table.owners("user:12345/profile", buf[:0])
		}
	})

	b.Run("parallel", func(b *testing.B) {
		b.ReportAllocs()
		b.RunParallel(func(pb *testing.PB) {
			var buf [inlinePlan]*endpoint

			for pb.Next() {
				_ = table.owners("user:12345/profile", buf[:0])
			}
		})
	})
}
