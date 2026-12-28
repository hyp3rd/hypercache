package tests

import (
	"bytes"
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// inject plants an item on one node only, as if every other owner had
// missed the write.
func inject(dm *backend.DistMemory, key, value string, version uint64, origin string) {
	dm.DebugInject(&cache.Item{Key: key, Value: []byte(value), Version: version, Origin: origin, LastUpdated: time.Now()})
}

func requireLocalBytes(t *testing.T, dm *backend.DistMemory, key, want string) {
	t.Helper()

	item, held := dm.LocalItem(key)
	if !held {
		t.Fatalf("node %s does not hold %q", dm.LocalNodeID(), key)
	}

	got, ok := item.Value.([]byte)
	if !ok || string(got) != want {
		t.Fatalf("node %s holds %q = %v (%T), want %q", dm.LocalNodeID(), key, item.Value, item.Value, want)
	}
}

func requireLocalAbsent(t *testing.T, dm *backend.DistMemory, key string) {
	t.Helper()

	if _, held := dm.LocalItem(key); held {
		t.Fatalf("node %s still holds %q", dm.LocalNodeID(), key)
	}
}

// One reconciliation must leave both nodes with the newer copy of every
// key they share, whichever side held it, deletes included.
func TestDistSync_ReconcilesBothWays(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pair := newMerklePair(t)
	a, b := pair.A, pair.B

	inject(a, "only-on-a", "from-a", 10, "A")
	inject(b, "only-on-b", "from-b", 10, "B")

	inject(a, "newer-on-a", "new", 20, "A")
	inject(b, "newer-on-a", "old", 5, "B")

	inject(a, "newer-on-b", "old", 5, "A")
	inject(b, "newer-on-b", "new", 20, "B")

	// A deleted a key B still holds; B deleted one A still holds.
	inject(a, "deleted-on-a", "doomed", 1, "A")
	inject(b, "deleted-on-a", "doomed", 1, "A")
	inject(a, "deleted-on-b", "doomed", 1, "A")
	inject(b, "deleted-on-b", "doomed", 1, "A")

	// Deletes made while the other node was unreachable.
	deleteLocally := func(dm, other *backend.DistMemory, key string) {
		pair.Transport.Unregister(string(other.LocalNodeID()))

		_ = dm.Remove(ctx, key)

		pair.Transport.Register(other)
	}

	deleteLocally(a, b, "deleted-on-a")
	deleteLocally(b, a, "deleted-on-b")

	requireLocalBytes(t, b, "deleted-on-a", "doomed")
	requireLocalBytes(t, a, "deleted-on-b", "doomed")

	err := a.SyncWith(ctx, string(b.LocalNodeID()))
	if err != nil {
		t.Fatalf("sync: %v", err)
	}

	for _, dm := range []*backend.DistMemory{a, b} {
		requireLocalBytes(t, dm, "only-on-a", "from-a")
		requireLocalBytes(t, dm, "only-on-b", "from-b")
		requireLocalBytes(t, dm, "newer-on-a", "new")
		requireLocalBytes(t, dm, "newer-on-b", "new")
		requireLocalAbsent(t, dm, "deleted-on-a")
		requireLocalAbsent(t, dm, "deleted-on-b")
	}

	if diff := a.BuildMerkleTree().Diff(b.BuildMerkleTree()); len(diff) != 0 {
		t.Fatalf("after reconciling, the nodes still differ on %d leaves", len(diff))
	}

	// A second round finds nothing to do.
	pulled := a.Metrics().MerkleKeysPulled + b.Metrics().MerkleKeysPulled

	err = b.SyncWith(ctx, string(a.LocalNodeID()))
	if err != nil {
		t.Fatalf("second sync: %v", err)
	}

	if after := a.Metrics().MerkleKeysPulled + b.Metrics().MerkleKeysPulled; after != pulled {
		t.Fatalf("a second round moved %d more keys", after-pulled)
	}
}

// One key more on one side must show up as one differing leaf, not as a
// change to the whole tree.
func TestDistSync_OneKeyTouchesOneLeaf(t *testing.T) {
	t.Parallel()

	pair := newMerklePair(t)
	a, b := pair.A, pair.B

	const keys = 5000

	for i := range keys {
		key := fmt.Sprintf("stable-%d", i)

		inject(a, key, "v", 1, "A")
		inject(b, key, "v", 1, "A")
	}

	if diff := a.BuildMerkleTree().Diff(b.BuildMerkleTree()); len(diff) != 0 {
		t.Fatalf("identical nodes differ on %d leaves", len(diff))
	}

	inject(a, "the-extra-key", "v", 1, "A")

	treeA := a.BuildMerkleTree()
	if diff := treeA.Diff(b.BuildMerkleTree()); len(diff) != 1 {
		t.Fatalf("one extra key changed %d leaves of %d", len(diff), len(treeA.Leaves))
	}

	if treeA.Entries != keys+1 {
		t.Fatalf("tree covers %d keys, want %d", treeA.Entries, keys+1)
	}
}

// A node that starts empty pulls everything it shares with a peer, in as
// many calls as the size budget requires.
func TestDistSync_PullsALargeBacklogInBatches(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pair := newMerklePair(t)
	full, empty := pair.A, pair.B

	// Twelve megabytes of values against a budget of four per call.
	const (
		keys      = 1500
		valueSize = 8 << 10
	)

	value := bytes.Repeat([]byte{'x'}, valueSize)

	for i := range keys {
		full.DebugInject(&cache.Item{Key: fmt.Sprintf("big-%d", i), Value: value, Version: 1, Origin: "A", LastUpdated: time.Now()})
	}

	err := empty.SyncWith(ctx, string(full.LocalNodeID()))
	if err != nil {
		t.Fatalf("sync: %v", err)
	}

	if got := empty.Count(ctx); got != keys {
		t.Fatalf("the empty node recovered %d of %d keys", got, keys)
	}

	item, _ := empty.LocalItem("big-0")
	if got, ok := item.Value.([]byte); !ok || !bytes.Equal(got, value) {
		t.Fatalf("a pulled value does not match what was stored")
	}

	if pulled := empty.Metrics().MerkleKeysPulled; pulled != keys {
		t.Fatalf("keys pulled: got %d, want %d", pulled, keys)
	}
}

// Reconciliation moves the keys two nodes share and nothing else: a node
// is not handed keys it does not own, and two nodes that agree on what
// they share are in sync whatever else each holds.
func TestDistSync_OnlySharedKeysMove(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	net := NewSplitNetwork()
	ids := []string{"q1", "q2", "q3", "q4"}
	nodes := startSplitCluster(t, net, ids, backend.WithDistReplication(2), backend.WithDistHydration(false))

	const keys = 400

	for i := range keys {
		err := nodes["q1"].Set(ctx, &cache.Item{Key: fmt.Sprintf("spread-%d", i), Value: []byte("v")})
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	before := map[string]int{}
	for id, dm := range nodes {
		before[id] = dm.Count(ctx)
	}

	// Everything is replicated already: reconciling any pair moves nothing.
	syncEveryPair(ctx, t, nodes, ids)

	for id, dm := range nodes {
		if got := dm.Count(ctx); got != before[id] {
			t.Fatalf("node %s went from %d to %d keys by reconciling with nodes it already agreed with", id, before[id], got)
		}

		if pulled := dm.Metrics().MerkleKeysPulled; pulled != 0 {
			t.Fatalf("node %s pulled %d keys although every pair was in sync", id, pulled)
		}

		requireHoldsOnlyOwnedKeys(t, dm, "spread-", keys)
	}
}

// syncEveryPair reconciles each node with every other one.
func syncEveryPair(ctx context.Context, t *testing.T, nodes map[string]*backend.DistMemory, ids []string) {
	t.Helper()

	for _, from := range ids {
		for _, to := range ids {
			if from == to {
				continue
			}

			err := nodes[from].SyncWith(ctx, to)
			if err != nil {
				t.Fatalf("sync %s with %s: %v", from, to, err)
			}
		}
	}
}

// requireHoldsOnlyOwnedKeys fails if the node holds one of the numbered
// keys without being one of its owners.
func requireHoldsOnlyOwnedKeys(t *testing.T, dm *backend.DistMemory, prefix string, count int) {
	t.Helper()

	for i := range count {
		key := fmt.Sprintf("%s%d", prefix, i)

		if _, holds := dm.LocalItem(key); holds && !dm.IsOwner(key) {
			t.Fatalf("node %s holds %q, which it does not own", dm.LocalNodeID(), key)
		}
	}
}

// heldEverywhere reports whether every node holds every key locally.
func heldEverywhere(nodes map[string]*backend.DistMemory, keys []string) bool {
	for _, dm := range nodes {
		for _, key := range keys {
			if _, held := dm.LocalItem(key); !held {
				return false
			}
		}
	}

	return true
}

// IDs of the two nodes reconciled over HTTP.
const (
	syncNodeA = "sync-a"
	syncNodeB = "sync-b"
)

// Over HTTP the reconciliation must move values, value types and deletes
// exactly as the in-process transport does.
func TestDistSync_OverHTTPKeepsValuesAndDeletes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	addrA := AllocatePort(t)
	addrB := AllocatePort(t)

	opts := []backend.DistMemoryOption{backend.WithDistReplication(2), backend.WithDistHydration(false)}
	a := newHTTPMember(t, syncNodeA, addrA, []string{syncNodeB + "@" + addrB}, opts...)
	b := newHTTPMember(t, syncNodeB, addrB, []string{syncNodeA + "@" + addrA}, opts...)

	for _, addr := range []string{addrA, addrB} {
		if !waitForHealth(ctx, "http://"+addr, 10*time.Second) {
			t.Fatalf("listener at %s did not come up", addr)
		}
	}

	a.DebugInject(&cache.Item{Key: "bytes-on-a", Value: []byte{0x00, 0xff, 0x10}, Version: 7, Origin: syncNodeA, LastUpdated: time.Now()})
	a.DebugInject(&cache.Item{Key: "text-on-a", Value: "plain text", Version: 7, Origin: syncNodeA, LastUpdated: time.Now()})
	b.DebugInject(&cache.Item{Key: "bytes-on-b", Value: []byte("from-b"), Version: 9, Origin: syncNodeB, LastUpdated: time.Now()})
	a.DebugInject(&cache.Item{
		Key: "expiring", Value: []byte("soon"), Version: 3, Origin: syncNodeA,
		LastUpdated: time.Now(), Expiration: time.Hour,
	})

	// b holds a delete newer than a's copy.
	a.DebugInject(&cache.Item{Key: "deleted-on-b", Value: []byte("doomed"), Version: 1, Origin: syncNodeA, LastUpdated: time.Now()})

	_, err := backend.NewDistHTTPTransport(0, func(string) (string, bool) { return "http://" + addrB, true }).
		Sync(ctx, syncNodeB, &backend.SyncRequest{
			Op: backend.SyncOpApply, From: syncNodeA,
			Deletes: []backend.KeyDigest{{Key: "deleted-on-b", Version: 50, Origin: syncNodeB, Deleted: true}},
		})
	if err != nil {
		t.Fatalf("plant the delete on b: %v", err)
	}

	err = a.SyncWith(ctx, syncNodeB)
	if err != nil {
		t.Fatalf("sync over HTTP: %v", err)
	}

	for _, dm := range []*backend.DistMemory{a, b} {
		requireLocalBytes(t, dm, "bytes-on-a", "\x00\xff\x10")
		requireLocalBytes(t, dm, "bytes-on-b", "from-b")
		requireLocalAbsent(t, dm, "deleted-on-b")

		text, held := dm.LocalItem("text-on-a")
		if !held || text.Value != "plain text" {
			t.Fatalf("node %s holds text-on-a = %#v, want the string that was stored", dm.LocalNodeID(), text)
		}

		expiring, held := dm.LocalItem("expiring")
		if !held || expiring.Expiration != time.Hour {
			t.Fatalf("node %s lost the TTL of a reconciled item: %#v", dm.LocalNodeID(), expiring)
		}
	}

	if diff := a.BuildMerkleTree().Diff(b.BuildMerkleTree()); len(diff) != 0 {
		t.Fatalf("after reconciling over HTTP the nodes differ on %d leaves", len(diff))
	}
}

// With a cap on the peers reconciled per tick, every peer must still get
// its turn.
func TestDistSync_AutoSyncReachesEveryPeer(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"t1", "t2", "t3", "t4"}

	nodes := make(map[string]*backend.DistMemory, len(ids))
	for _, id := range ids {
		opts := []backend.DistMemoryOption{backend.WithDistReplication(len(ids)), backend.WithDistHydration(false)}
		if id == "t1" {
			opts = append(opts,
				backend.WithDistMerkleAutoSync(20*time.Millisecond),
				backend.WithDistMerkleAutoSyncPeers(1),
				backend.WithDistGossipInterval(20*time.Millisecond),
			)
		}

		nodes[id] = net.AddNode(t, id, seedsExcept(id, ids...), opts...)
	}

	// Each peer holds one key the syncing node lacks.
	for _, id := range ids[1:] {
		inject(nodes[id], "held-by-"+id, "v", 1, id)
	}

	caughtUp := Eventually(settleTimeout, func() bool {
		for _, id := range ids[1:] {
			if _, held := nodes["t1"].LocalItem("held-by-" + id); !held {
				return false
			}
		}

		return true
	})
	if !caughtUp {
		t.Fatalf("auto-sync limited to one peer per tick never reached every peer")
	}
}

// Writes accepted on both sides of a partition must all be present on
// every owner once the network heals.
func TestDistSync_HealsDataAfterPartition(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	net := NewSplitNetwork()
	ids := []string{"m1", "m2", "m3"}
	nodes := startSplitCluster(t, net, ids, detectorOpts(
		backend.WithDistReplication(3),
		backend.WithDistMerkleAutoSync(50*time.Millisecond),
	)...)

	requireAllSeeAllAlive(t, nodes, ids, "before the partition")

	net.Isolate("m3", "m1", "m2")

	if !Eventually(settleTimeout, func() bool {
		return nodes["m3"].Ring().Nodes() == 1 && nodes["m1"].Ring().Nodes() == 2 && nodes["m2"].Ring().Nodes() == 2
	}) {
		t.Fatalf("the partition was not detected")
	}

	const perSide = 40

	keys := make([]string, 0, 2*perSide)

	for i := range perSide {
		major := fmt.Sprintf("majority-%d", i)
		minor := fmt.Sprintf("minority-%d", i)

		err := nodes["m1"].Set(ctx, &cache.Item{Key: major, Value: []byte("v")})
		if err != nil {
			t.Fatalf("write on the majority side: %v", err)
		}

		err = nodes["m3"].Set(ctx, &cache.Item{Key: minor, Value: []byte("v")})
		if err != nil {
			t.Fatalf("write on the minority side: %v", err)
		}

		keys = append(keys, major, minor)
	}

	net.Heal()

	requireAllSeeAllAlive(t, nodes, ids, "after the partition healed")

	if !Eventually(settleTimeout, func() bool { return heldEverywhere(nodes, keys) }) {
		for id, dm := range nodes {
			t.Logf("node %s holds %d of %d keys", id, dm.Count(ctx), len(keys))
		}

		t.Fatalf("writes made during the partition did not reach every owner after it healed")
	}
}
