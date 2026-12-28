// Package benchmarkdist measures the distributed backend through its
// public API, the way a program embedding it would use it: three nodes
// that form one cluster over the in-process transport, every key stored
// on all three.
//
// The benchmarks of the pieces underneath — transports, anti-entropy,
// rebalancing, the ring — live next to the code they measure.
package benchmarkdist

import (
	"context"
	"strconv"
	"testing"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

const (
	clusterSize = 3
	keyCount    = 4096
	valueSize   = 128
)

// newCluster starts clusterSize nodes that know each other and own every
// key between them, and fails the benchmark if they do not: three nodes
// that never met would each answer alone, and the numbers would describe
// a local map.
func newCluster(b *testing.B, opts ...backend.DistMemoryOption) []*backend.DistMemory {
	b.Helper()

	transport := backend.NewInProcessTransport()
	nodes := make([]*backend.DistMemory, 0, clusterSize)

	for i := range clusterSize {
		id := nodeID(i)

		seeds := make([]string, 0, clusterSize-1)

		for j := range clusterSize {
			if j != i {
				seeds = append(seeds, nodeID(j)+"@"+nodeAddr(j))
			}
		}

		all := append([]backend.DistMemoryOption{
			backend.WithDistNode(id, nodeAddr(i)),
			backend.WithDistSeeds(seeds),
			backend.WithDistTransport(transport),
			backend.WithDistReplication(clusterSize),
		}, opts...)

		bi, err := backend.NewDistMemory(context.Background(), all...)
		if err != nil {
			b.Fatalf("node %s: %v", id, err)
		}

		node, ok := bi.(*backend.DistMemory)
		if !ok {
			b.Fatalf("node %s: expected *backend.DistMemory, got %T", id, bi)
		}

		b.Cleanup(func() { _ = node.Stop(context.Background()) })
		transport.Register(node)

		nodes = append(nodes, node)
	}

	for _, node := range nodes {
		if owners := node.Ring().Lookup("any-key"); len(owners) != clusterSize {
			b.Fatalf("node %s sees %d owners for a key, want %d: the nodes did not form a cluster",
				node.LocalNodeID(), len(owners), clusterSize)
		}
	}

	return nodes
}

func nodeID(i int) string { return "bench-" + strconv.Itoa(i+1) }

func nodeAddr(i int) string { return nodeID(i) + ":7946" }

func benchKeys() []string {
	keys := make([]string, keyCount)
	for i := range keys {
		keys[i] = "key-" + strconv.Itoa(i)
	}

	return keys
}

// BenchmarkDistMemory_Set measures a write acknowledged by a quorum of
// three owners. Writes rotate over the nodes, so each takes its turn as
// coordinator.
func BenchmarkDistMemory_Set(b *testing.B) {
	nodes := newCluster(b, backend.WithDistWriteConsistency(backend.ConsistencyQuorum))
	ctx := context.Background()
	keys := benchKeys()
	value := make([]byte, valueSize)

	b.ReportAllocs()

	i := 0
	for b.Loop() {
		err := nodes[i%clusterSize].Set(ctx, &cache.Item{Key: keys[i%keyCount], Value: value})
		if err != nil {
			b.Fatalf("set: %v", err)
		}

		i++
	}
}

// BenchmarkDistMemory_Get measures a read that takes the answers of a
// quorum of three owners.
func BenchmarkDistMemory_Get(b *testing.B) {
	nodes := newCluster(b, backend.WithDistReadConsistency(backend.ConsistencyQuorum))
	ctx := context.Background()
	keys := benchKeys()
	value := make([]byte, valueSize)

	for _, key := range keys {
		err := nodes[0].Set(ctx, &cache.Item{Key: key, Value: value})
		if err != nil {
			b.Fatalf("seed %q: %v", key, err)
		}
	}

	b.ReportAllocs()

	i := 0
	for b.Loop() {
		if _, found := nodes[i%clusterSize].Get(ctx, keys[i%keyCount]); !found {
			b.Fatalf("key %q not found", keys[i%keyCount])
		}

		i++
	}
}
