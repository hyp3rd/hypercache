package tests

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// restartNode replaces a node with a fresh process under the same ID: the
// old one is crashed, the new one starts with nothing in memory.
func restartNode(
	t *testing.T,
	net *SplitNetwork,
	nodes map[string]*backend.DistMemory,
	id string,
	ids []string,
	opts ...backend.DistMemoryOption,
) {
	t.Helper()

	net.Crash(nodes[id])

	nodes[id] = net.AddNode(t, id, seedsExcept(id, ids...), opts...)
}

// requireEveryOwnerHolds fails unless each key is stored on every node the
// ring names as its owner.
func requireEveryOwnerHolds(t *testing.T, nodes map[string]*backend.DistMemory, keys []string, when string) {
	t.Helper()

	missing := 0

	for _, key := range keys {
		for _, owner := range nodes[keys2owner(nodes)].Ring().Lookup(key) {
			if _, held := nodes[string(owner)].LocalItem(key); !held {
				missing++
			}
		}
	}

	if missing != 0 {
		t.Fatalf("%s: %d owner copies are missing across %d keys", when, missing, len(keys))
	}
}

// keys2owner picks any node to read the ring from; they all agree.
func keys2owner(nodes map[string]*backend.DistMemory) string {
	for id := range nodes {
		return id
	}

	return ""
}

// Restarting every node of a cluster in turn, waiting for each to report
// ready before taking the next one down, must not lose data: a node that
// comes back empty pulls what it owns from the others before it says it
// is ready.
func TestDistHydration_RollingRestartKeepsTheData(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	net := NewSplitNetwork()
	ids := []string{"r1", "r2", "r3", "r4", "r5"}
	opts := detectorOpts(backend.WithDistReplication(3))
	nodes := startSplitCluster(t, net, ids, opts...)

	requireAllSeeAllAlive(t, nodes, ids, "at start")

	const count = 300

	keys := make([]string, 0, count)

	for i := range count {
		key := fmt.Sprintf("survivor-%d", i)

		err := nodes[ids[i%len(ids)]].Set(ctx, &cache.Item{Key: key, Value: []byte("v")})
		if err != nil {
			t.Fatalf("seed %q: %v", key, err)
		}

		keys = append(keys, key)
	}

	requireEveryOwnerHolds(t, nodes, keys, "before any restart")

	for _, id := range ids {
		restartNode(t, net, nodes, id, ids, opts...)

		if !Eventually(settleTimeout, nodes[id].Ready) {
			t.Fatalf("restarted node %s never reported ready", id)
		}

		// Ready means the data is back, not merely that the node listens.
		for _, key := range keys {
			if _, held := nodes[id].LocalItem(key); !held && nodes[id].IsOwner(key) {
				t.Fatalf("node %s reported ready without %q, which it owns", id, key)
			}
		}
	}

	requireAllSeeAllAlive(t, nodes, ids, "after the rolling restart")
	requireEveryOwnerHolds(t, nodes, keys, "after the rolling restart")

	for _, key := range keys {
		if _, found := nodes["r1"].Get(ctx, key); !found {
			t.Fatalf("key %q was lost by the rolling restart", key)
		}
	}
}

// A node whose seeds are not running has nothing to pull and nobody to
// wait for: it must be ready at once, or the first nodes of a new cluster
// would each sit out the whole hydration timeout.
func TestDistHydration_NodeStartingAloneIsReadyAtOnce(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()

	start := time.Now()
	first := net.AddNode(t, "first", []string{"second@" + SplitNodeAddr("second"), SplitNodeAddr("third")},
		backend.WithDistHydrationTimeout(time.Minute))

	if !Eventually(2*time.Second, first.Ready) {
		t.Fatalf("a node with no reachable peer was not ready after %v", time.Since(start))
	}

	alone := net.AddNode(t, "alone", nil)
	if !alone.Ready() {
		t.Fatalf("a node with no peers at all must be ready as soon as it is built")
	}
}

// A node told to start empty does not pull, and says it is ready.
func TestDistHydration_CanBeTurnedOff(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	net := NewSplitNetwork()
	ids := []string{"o1", "o2"}
	nodes := startSplitCluster(t, net, ids, backend.WithDistReplication(2))

	err := nodes["o1"].Set(ctx, &cache.Item{Key: "kept-on-o1", Value: []byte("v")})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	restartNode(t, net, nodes, "o2", ids, backend.WithDistReplication(2), backend.WithDistHydration(false))

	if !nodes["o2"].Ready() {
		t.Fatalf("a node that does not hydrate must be ready at once")
	}

	if _, held := nodes["o2"].LocalItem("kept-on-o1"); held {
		t.Fatalf("a node told not to hydrate pulled data anyway")
	}
}

// A node that restarted has forgotten the writes it acknowledged. While
// it is still pulling its data back it must not be counted toward a read
// quorum, or the quorum stops meaning what it promises: that a read
// reaches at least one node holding every acknowledged write.
//
// Here a write is acknowledged by q1 and q2 while q3 is cut off, then q1
// restarts and cannot reach q2 — the only node left holding the write.
// q1 recovers the older value from q3 and keeps trying q2.
func TestDistHydration_NodeStillCatchingUpDoesNotAnswerForAQuorum(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	net := NewSplitNetwork()
	ids := []string{"q1", "q2", "q3"}
	opts := []backend.DistMemoryOption{
		backend.WithDistReplication(3),
		backend.WithDistReadConsistency(backend.ConsistencyQuorum),
		backend.WithDistWriteConsistency(backend.ConsistencyQuorum),
		backend.WithDistHydrationTimeout(time.Minute),
	}
	nodes := startSplitCluster(t, net, ids, opts...)

	requireAllSeeAllAlive(t, nodes, ids, "at start")

	const count = 40

	keys := make([]string, 0, count)

	for i := range count {
		keys = append(keys, fmt.Sprintf("acknowledged-%d", i))
	}

	writeEach(t, nodes["q1"], keys, "first")
	requireEveryOwnerHolds(t, nodes, keys, "after the first write")

	net.Isolate("q3", "q1", "q2")
	writeEach(t, nodes["q1"], keys, "second") // acknowledged by q1 and q2

	// q1 goes down before it can hand q3 what it missed, and comes back
	// with nothing while its link to q2 is down.
	net.Crash(nodes["q1"])
	net.Heal()
	net.Isolate("q1", "q2")

	nodes["q1"] = net.AddNode(t, "q1", seedsExcept("q1", ids...), opts...)

	recovered := Eventually(settleTimeout, func() bool {
		_, held := nodes["q1"].LocalItem(keys[count-1])

		return held
	})
	if !recovered || nodes["q1"].Ready() {
		t.Fatalf("setup: q1 should hold what q3 has and still be catching up with q2 (recovered=%v ready=%v)",
			recovered, nodes["q1"].Ready())
	}

	for _, key := range keys {
		// q1 can reach q3 only: one ready owner is not a quorum. Counting
		// itself, q1 would answer with the value it recovered from q3 —
		// a write that was overwritten.
		if item, found := nodes["q1"].Get(ctx, key); found {
			t.Fatalf("q1, still catching up and cut off from q2, answered a quorum read of %q with %q", key, item.Value)
		}

		// q3 reaches both others. q1 does not vouch for what it holds, so
		// the quorum is q3 and q2 — and q2 has the acknowledged write.
		requireValue(t, nodes["q3"], key, "second")
	}

	net.Heal()

	if !Eventually(settleTimeout, nodes["q1"].Ready) {
		t.Fatalf("q1 never finished catching up once it could reach q2")
	}

	for _, key := range keys {
		requireValue(t, nodes["q1"], key, "second")
	}
}

// writeEach writes value under every key through dm.
func writeEach(t *testing.T, dm *backend.DistMemory, keys []string, value string) {
	t.Helper()

	for _, key := range keys {
		err := dm.Set(context.Background(), &cache.Item{Key: key, Value: []byte(value)})
		if err != nil {
			t.Fatalf("write %q=%s through %s: %v", key, value, dm.LocalNodeID(), err)
		}
	}
}

// requireValue fails unless a read of key through dm returns want.
func requireValue(t *testing.T, dm *backend.DistMemory, key, want string) {
	t.Helper()

	item, found := dm.Get(context.Background(), key)
	if !found {
		t.Fatalf("read of %q through %s: not found, want %q", key, dm.LocalNodeID(), want)
	}

	if value, isBytes := item.Value.([]byte); !isBytes || string(value) != want {
		t.Fatalf("read of %q through %s: got %q, want %q", key, dm.LocalNodeID(), item.Value, want)
	}
}
