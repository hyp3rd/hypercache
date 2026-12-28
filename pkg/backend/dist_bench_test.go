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

	benchWaitReady(b, nodes)

	return nodes
}

// benchWaitReady blocks until every node has finished the pull it runs
// at start. A node still catching up does not answer reads for its
// peers, so a benchmark started earlier would time the cluster's first
// moments instead of its steady state.
func benchWaitReady(b *testing.B, nodes []*DistMemory) {
	b.Helper()

	deadline := time.Now().Add(10 * time.Second)

	for _, node := range nodes {
		for !node.Ready() {
			if time.Now().After(deadline) {
				b.Fatalf("node %s is not ready", node.LocalNodeID())
			}

			time.Sleep(time.Millisecond)
		}
	}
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
// a cache miss, which an owner that has caught up answers by itself.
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

	benchWaitReady(b, nodes)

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

// BenchmarkDistSet_3Nodes_AtCapacity writes new keys into a cluster whose
// nodes are full, so every write makes each owner evict and tell the
// others: the cost of the capacity bound on the write path.
func BenchmarkDistSet_3Nodes_AtCapacity(b *testing.B) {
	const capacity = 2048

	nodes := benchDistCluster(b, 3, WithDistWriteConsistency(ConsistencyQuorum), WithDistCapacity(capacity))
	value := make([]byte, benchValueSize)
	ctx := context.Background()

	for i := range capacity {
		err := nodes[0].Set(ctx, &cache.Item{Key: "warm-" + strconv.Itoa(i), Value: value})
		if err != nil {
			b.Fatalf("warm up: %v", err)
		}
	}

	b.ReportAllocs()

	i := 0

	for b.Loop() {
		err := nodes[i%len(nodes)].Set(ctx, &cache.Item{Key: "fresh-" + strconv.Itoa(i), Value: value})
		if err != nil {
			b.Fatalf("set: %v", err)
		}

		i++
	}
}

// BenchmarkDistSync_InSync reconciles two nodes that already agree on
// 100k shared keys: the steady-state cost of one anti-entropy round with
// one peer.
func BenchmarkDistSync_InSync(b *testing.B) {
	const keys = 100_000

	nodes := benchDistCluster(b, 3, WithDistHydration(false))
	value := make([]byte, benchValueSize)
	ctx := context.Background()

	for i := range keys {
		err := nodes[0].Set(ctx, &cache.Item{Key: "sync-" + strconv.Itoa(i), Value: value})
		if err != nil {
			b.Fatalf("seed: %v", err)
		}
	}

	peer := string(nodes[1].LocalNodeID())

	b.ReportAllocs()

	for b.Loop() {
		err := nodes[0].SyncWith(ctx, peer)
		if err != nil {
			b.Fatalf("sync: %v", err)
		}
	}
}

// BenchmarkDistSync_BuildTree summarizes 100k keys for one peer.
func BenchmarkDistSync_BuildTree(b *testing.B) {
	const keys = 100_000

	nodes := benchDistCluster(b, 3, WithDistHydration(false))
	value := make([]byte, benchValueSize)
	ctx := context.Background()

	for i := range keys {
		err := nodes[0].Set(ctx, &cache.Item{Key: "tree-" + strconv.Itoa(i), Value: value})
		if err != nil {
			b.Fatalf("seed: %v", err)
		}
	}

	peer := nodes[1].LocalNodeID()

	b.ReportAllocs()

	for b.Loop() {
		_ = nodes[0].buildTree(peer, defaultMerkleLeaves)
	}
}

// BenchmarkDistRebalance_IdleTick measures a rebalance tick on a node
// holding 60k keys when nothing changed since the last pass: the cost a
// node pays every interval, forever.
func BenchmarkDistRebalance_IdleTick(b *testing.B) {
	const keys = 60_000

	nodes := benchDistCluster(b, 3, WithDistHydration(false))
	value := make([]byte, benchValueSize)
	ctx := context.Background()

	for i := range keys {
		err := nodes[0].Set(ctx, &cache.Item{Key: "idle-" + strconv.Itoa(i), Value: value})
		if err != nil {
			b.Fatalf("seed: %v", err)
		}
	}

	nodes[0].runRebalanceTick(ctx) // the first pass settles the bookkeeping

	b.ReportAllocs()

	for b.Loop() {
		nodes[0].runRebalanceTick(ctx)
	}
}

// BenchmarkDistRebalance_Pass measures a full pass over 60k keys, as runs
// after the ring changed, when no key has to move.
func BenchmarkDistRebalance_Pass(b *testing.B) {
	const keys = 60_000

	nodes := benchDistCluster(b, 3, WithDistHydration(false))
	value := make([]byte, benchValueSize)
	ctx := context.Background()

	for i := range keys {
		err := nodes[0].Set(ctx, &cache.Item{Key: "pass-" + strconv.Itoa(i), Value: value})
		if err != nil {
			b.Fatalf("seed: %v", err)
		}
	}

	b.ReportAllocs()

	for b.Loop() {
		nodes[0].rebalancePass(ctx)
	}
}

// benchKeyListing seeds a three-node cluster with 100k keys that every
// node holds.
func benchKeyListing(b *testing.B) []*DistMemory {
	b.Helper()

	const keys = 100_000

	nodes := benchDistCluster(b, 3, WithDistHydration(false))
	value := make([]byte, benchValueSize)
	ctx := context.Background()

	for i := range keys {
		err := nodes[0].Set(ctx, &cache.Item{Key: "list-" + strconv.Itoa(i), Value: value})
		if err != nil {
			b.Fatalf("seed: %v", err)
		}
	}

	return nodes
}

// BenchmarkDistListKeys_NodePage is what one node pays for one page of a
// listing: a scan of the 100k keys it holds, keeping a page of 100.
func BenchmarkDistListKeys_NodePage(b *testing.B) {
	nodes := benchKeyListing(b)

	matcher, err := buildKeyMatcher("list-")
	if err != nil {
		b.Fatalf("matcher: %v", err)
	}

	b.ReportAllocs()

	for b.Loop() {
		page := nodes[1].localKeyPage(matcher, "list-5", 100)
		if len(page.Keys) != 100 {
			b.Fatalf("page of %d keys", len(page.Keys))
		}
	}
}

// BenchmarkDistListKeys_ClusterPage is one page of a listing over three
// nodes that each hold all 100k keys: three node pages, merged.
func BenchmarkDistListKeys_ClusterPage(b *testing.B) {
	nodes := benchKeyListing(b)
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		page, err := nodes[0].ListKeysAfter(ctx, "list-", "list-5", 100)
		if err != nil || len(page.Keys) != 100 {
			b.Fatalf("page of %d keys, %v", len(page.Keys), err)
		}
	}
}
