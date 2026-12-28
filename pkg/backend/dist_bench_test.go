package backend

import (
	"context"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// The benchmarks below run against a real three-node cluster: the nodes
// share one membership and one in-process transport, every key has three
// owners, and a write replicates to all of them. Requests rotate across
// the nodes, so a benchmark covers the coordinator being the key's
// primary, a replica, and — in the five-node variants — not an owner.

const (
	benchKeyCount  = 4096
	benchValueSize = 256
)

// benchDistCluster builds an n-node, RF=3 in-process cluster.
func benchDistCluster(b *testing.B, n int, opts ...DistMemoryOption) []*DistMemory {
	b.Helper()

	ring := cluster.NewRing(cluster.WithReplication(3))
	membership := cluster.NewMembership(ring)
	transport := NewInProcessTransport()
	nodes := make([]*DistMemory, 0, n)

	for i := range n {
		node := cluster.NewNode("", "bench-"+strconv.Itoa(i+1)+":0")

		nodeOpts := append([]DistMemoryOption{
			WithDistMembership(membership, node),
			WithDistTransport(transport),
			WithDistReplication(3),
		}, opts...)

		bi, err := NewDistMemory(context.Background(), nodeOpts...)
		if err != nil {
			b.Fatalf("new node: %v", err)
		}

		dm, ok := bi.(*DistMemory)
		if !ok {
			b.Fatalf("unexpected backend type %T", bi)
		}

		transport.Register(dm)
		b.Cleanup(func() { _ = dm.Stop(context.Background()) })

		nodes = append(nodes, dm)
	}

	return nodes
}

func benchKeys() []string {
	keys := make([]string, benchKeyCount)
	for i := range keys {
		keys[i] = "bench-key-" + strconv.Itoa(i)
	}

	return keys
}

func benchmarkDistSet(b *testing.B, nodeCount int, level ConsistencyLevel) {
	b.Helper()

	nodes := benchDistCluster(b, nodeCount, WithDistWriteConsistency(level))
	ctx := context.Background()
	keys := benchKeys()
	value := make([]byte, benchValueSize)

	b.ReportAllocs()

	i := 0
	for b.Loop() {
		err := nodes[i%nodeCount].Set(ctx, &cache.Item{Key: keys[i%benchKeyCount], Value: value})
		if err != nil {
			b.Fatalf("set: %v", err)
		}

		i++
	}
}

func BenchmarkDistSet_3Nodes_Quorum(b *testing.B) { benchmarkDistSet(b, 3, ConsistencyQuorum) }
func BenchmarkDistSet_5Nodes_Quorum(b *testing.B) { benchmarkDistSet(b, 5, ConsistencyQuorum) }

func benchmarkDistGet(b *testing.B, nodeCount int, level ConsistencyLevel) {
	b.Helper()

	nodes := benchDistCluster(b, nodeCount, WithDistReadConsistency(level))
	ctx := context.Background()
	keys := benchKeys()
	value := make([]byte, benchValueSize)

	for _, key := range keys {
		err := nodes[0].Set(ctx, &cache.Item{Key: key, Value: value})
		if err != nil {
			b.Fatalf("seed: %v", err)
		}
	}

	b.ReportAllocs()

	i := 0
	for b.Loop() {
		_, ok := nodes[i%nodeCount].Get(ctx, keys[i%benchKeyCount])
		if !ok {
			b.Fatalf("get missed a seeded key")
		}

		i++
	}
}

func BenchmarkDistGet_3Nodes_One(b *testing.B)    { benchmarkDistGet(b, 3, ConsistencyOne) }
func BenchmarkDistGet_3Nodes_Quorum(b *testing.B) { benchmarkDistGet(b, 3, ConsistencyQuorum) }
func BenchmarkDistGet_5Nodes_One(b *testing.B)    { benchmarkDistGet(b, 5, ConsistencyOne) }
func BenchmarkDistGet_5Nodes_Quorum(b *testing.B) { benchmarkDistGet(b, 5, ConsistencyQuorum) }

// BenchmarkDistGet_3Nodes_One_Miss reads keys nobody wrote: the cost of
// a cache miss, which walks the key's other owners.
func BenchmarkDistGet_3Nodes_One_Miss(b *testing.B) {
	nodes := benchDistCluster(b, 3, WithDistReadConsistency(ConsistencyOne))
	ctx := context.Background()
	keys := benchKeys()

	b.ReportAllocs()

	i := 0
	for b.Loop() {
		_, _ = nodes[i%3].Get(ctx, keys[i%benchKeyCount])

		i++
	}
}

// BenchmarkDistSetRemove_3Nodes writes and deletes one key per
// iteration: the delete path, tombstone included.
func BenchmarkDistSetRemove_3Nodes(b *testing.B) {
	nodes := benchDistCluster(b, 3)
	ctx := context.Background()
	keys := benchKeys()
	value := make([]byte, benchValueSize)

	b.ReportAllocs()

	i := 0
	for b.Loop() {
		key := keys[i%benchKeyCount]

		err := nodes[i%3].Set(ctx, &cache.Item{Key: key, Value: value})
		if err != nil {
			b.Fatalf("set: %v", err)
		}

		err = nodes[(i+1)%3].Remove(ctx, key)
		if err != nil {
			b.Fatalf("remove: %v", err)
		}

		i++
	}
}

// BenchmarkDistSet_3Nodes_Parallel drives writes from many goroutines.
func BenchmarkDistSet_3Nodes_Parallel(b *testing.B) {
	nodes := benchDistCluster(b, 3)
	ctx := context.Background()
	keys := benchKeys()
	value := make([]byte, benchValueSize)

	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			_ = nodes[i%3].Set(ctx, &cache.Item{Key: keys[i%benchKeyCount], Value: value})

			i++
		}
	})
}

// BenchmarkDistGet_3Nodes_One_Parallel drives local-hit reads from many
// goroutines.
func BenchmarkDistGet_3Nodes_One_Parallel(b *testing.B) {
	nodes := benchDistCluster(b, 3, WithDistReadConsistency(ConsistencyOne))
	ctx := context.Background()
	keys := benchKeys()
	value := make([]byte, benchValueSize)

	for _, key := range keys {
		err := nodes[0].Set(ctx, &cache.Item{Key: key, Value: value})
		if err != nil {
			b.Fatalf("seed: %v", err)
		}
	}

	b.ReportAllocs()

	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			_, _ = nodes[i%3].Get(ctx, keys[i%benchKeyCount])

			i++
		}
	})
}

// benchLoopbackAddr returns a free loopback address for a benchmark node.
func benchLoopbackAddr(b *testing.B) string {
	b.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		b.Fatalf("allocate port: %v", err)
	}

	addr := ln.Addr().String()

	err = ln.Close()
	if err != nil {
		b.Fatalf("release port: %v", err)
	}

	return addr
}

// benchHTTPCluster builds a three-node, RF=3 cluster whose nodes
// replicate over the real HTTP transport on loopback.
func benchHTTPCluster(b *testing.B, opts ...DistMemoryOption) []*DistMemory {
	b.Helper()

	const nodeCount = 3

	ids := make([]string, nodeCount)
	addrs := make([]string, nodeCount)

	for i := range nodeCount {
		ids[i] = "http-bench-" + strconv.Itoa(i+1)
		addrs[i] = benchLoopbackAddr(b)
	}

	nodes := make([]*DistMemory, 0, nodeCount)

	for i := range nodeCount {
		seeds := make([]string, 0, nodeCount-1)

		for j := range nodeCount {
			if j != i {
				seeds = append(seeds, ids[j]+"@"+addrs[j])
			}
		}

		nodeOpts := append([]DistMemoryOption{
			WithDistNode(ids[i], addrs[i]),
			WithDistSeeds(seeds),
			WithDistReplication(nodeCount),
		}, opts...)

		bi, err := NewDistMemory(context.Background(), nodeOpts...)
		if err != nil {
			b.Fatalf("new node: %v", err)
		}

		dm, ok := bi.(*DistMemory)
		if !ok {
			b.Fatalf("unexpected backend type %T", bi)
		}

		b.Cleanup(func() { _ = dm.Stop(context.Background()) })

		nodes = append(nodes, dm)
	}

	// The listeners accept as soon as they are bound; give the nodes a
	// moment to finish wiring before the timer starts.
	time.Sleep(50 * time.Millisecond)

	return nodes
}

// BenchmarkDistSet_HTTP_3Nodes_Quorum measures a replicated write over
// the HTTP transport, the path a real cluster takes. The coordinator
// rotates across the nodes.
func BenchmarkDistSet_HTTP_3Nodes_Quorum(b *testing.B) {
	nodes := benchHTTPCluster(b, WithDistWriteConsistency(ConsistencyQuorum))
	ctx := context.Background()
	keys := benchKeys()
	value := []byte(strings.Repeat("v", benchValueSize))

	b.ReportAllocs()

	i := 0
	for b.Loop() {
		err := nodes[i%len(nodes)].Set(ctx, &cache.Item{Key: keys[i%benchKeyCount], Value: value})
		if err != nil {
			b.Fatalf("set: %v", err)
		}

		i++
	}
}

// BenchmarkDistSet_HTTP_3Nodes_Parallel drives replicated writes over
// HTTP from many goroutines: the connection pool between nodes is what
// this exercises.
func BenchmarkDistSet_HTTP_3Nodes_Parallel(b *testing.B) {
	nodes := benchHTTPCluster(b, WithDistWriteConsistency(ConsistencyQuorum))
	ctx := context.Background()
	keys := benchKeys()
	value := []byte(strings.Repeat("v", benchValueSize))

	b.ReportAllocs()
	b.SetParallelism(4)

	b.RunParallel(func(pb *testing.PB) {
		i := 0
		for pb.Next() {
			_ = nodes[i%len(nodes)].Set(ctx, &cache.Item{Key: keys[i%benchKeyCount], Value: value})

			i++
		}
	})
}

// BenchmarkDistGet_HTTP_3Nodes_Quorum measures a quorum read over HTTP.
func BenchmarkDistGet_HTTP_3Nodes_Quorum(b *testing.B) {
	nodes := benchHTTPCluster(b,
		WithDistWriteConsistency(ConsistencyAll),
		WithDistReadConsistency(ConsistencyQuorum),
	)
	ctx := context.Background()
	keys := benchKeys()[:256]
	value := []byte(strings.Repeat("v", benchValueSize))

	for _, key := range keys {
		err := nodes[0].Set(ctx, &cache.Item{Key: key, Value: value})
		if err != nil {
			b.Fatalf("seed: %v", err)
		}
	}

	b.ReportAllocs()

	i := 0
	for b.Loop() {
		_, ok := nodes[i%len(nodes)].Get(ctx, keys[i%len(keys)])
		if !ok {
			b.Fatalf("get missed a seeded key")
		}

		i++
	}
}
