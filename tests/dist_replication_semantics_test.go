package tests

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// These tests pin the replication contract of the distributed backend:
// last-write-wins on a (version, origin) stamp, for writes and deletes
// alike, no matter which node a client talks to. Each one reproduces a
// defect that used to lose or resurrect data, and each asserts on the
// replicas' own stores (LocalItem / LocalContains): a Get can be
// answered by a peer and proves nothing about the node it was sent to.

// threeOwnerCluster builds a 3-node, RF=3 in-process cluster and returns
// it with a key whose owners are exactly [n1, n2, n3] in ring order.
func threeOwnerCluster(t *testing.T, opts ...backend.DistMemoryOption) (*DistCluster, string) {
	t.Helper()

	dc := SetupInProcessCluster(t, 3, opts...)

	want := []cluster.NodeID{dc.Nodes[0].LocalNodeID(), dc.Nodes[1].LocalNodeID(), dc.Nodes[2].LocalNodeID()}

	key, ok := FindOwnerKey(dc.Nodes[0], "sem-", want, 20000)
	if !ok {
		t.Fatalf("no key with owner order [n1 n2 n3] found")
	}

	return dc, key
}

// requireLocalValue fails unless node holds key locally with the given value.
func requireLocalValue(t *testing.T, node *backend.DistMemory, key string, want any) *cache.Item {
	t.Helper()

	item, ok := node.LocalItem(key)
	if !ok {
		t.Fatalf("node %s does not hold %q locally, want value %v", node.LocalNodeID(), key, want)
	}

	if item.Value != want {
		t.Fatalf("node %s holds %v for %q, want %v", node.LocalNodeID(), item.Value, key, want)
	}

	return item
}

// TestDistConcurrentRemovesAreSafe runs deletes, tombstone compaction and
// Merkle builds against one node at once. The per-shard tombstone map
// used to be written without a lock, so two concurrent deletes aborted
// the whole process with "fatal error: concurrent map writes".
func TestDistConcurrentRemovesAreSafe(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	bi, err := backend.NewDistMemory(
		ctx,
		backend.WithDistNode("solo", "solo"),
		backend.WithDistReplication(1),
		backend.WithDistTombstoneTTL(time.Millisecond),
		backend.WithDistTombstoneSweep(time.Millisecond),
	)
	if err != nil {
		t.Fatalf("new node: %v", err)
	}

	node, ok := bi.(*backend.DistMemory)
	if !ok {
		t.Fatalf("unexpected backend type %T", bi)
	}

	StopOnCleanup(t, node)

	const (
		workers = 8
		keys    = 4000
	)

	for i := range keys {
		setErr := node.Set(ctx, &cache.Item{Key: "k" + strconv.Itoa(i), Value: i})
		if setErr != nil {
			t.Fatalf("seed: %v", setErr)
		}
	}

	var wg sync.WaitGroup

	for w := range workers {
		wg.Go(func() {
			for i := w; i < keys; i += workers {
				_ = node.Remove(ctx, "k"+strconv.Itoa(i))
			}
		})
	}

	done := make(chan struct{})

	go func() {
		defer close(done)

		for range 200 {
			_ = node.BuildMerkleTree()
			_ = node.Metrics()
		}
	}()

	wg.Wait()
	<-done

	if got := node.Count(ctx); got != 0 {
		t.Fatalf("items left after removing every key: %d", got)
	}
}

// TestDistWriteThroughAnyNodeIsVersioned checks that a write entering
// through a node that is not the key's primary is stamped, replicated
// and counted exactly like one entering through the primary. It used to
// be forwarded and stored with version 0 and no origin, with no quorum
// check and no hints.
func TestDistWriteThroughAnyNodeIsVersioned(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dc, key := threeOwnerCluster(t,
		backend.WithDistWriteConsistency(backend.ConsistencyAll),
		backend.WithDistHintTTL(time.Minute),
	)
	n1, n2, n3 := dc.Nodes[0], dc.Nodes[1], dc.Nodes[2]

	err := n2.Set(ctx, &cache.Item{Key: key, Value: "via-replica"})
	if err != nil {
		t.Fatalf("set through a replica: %v", err)
	}

	first := requireLocalValue(t, n1, key, "via-replica")
	if first.Version == 0 || first.Origin != string(n2.LocalNodeID()) {
		t.Fatalf("write through a replica stored with version=%d origin=%q, want a version and the coordinator's ID",
			first.Version, first.Origin)
	}

	for _, node := range dc.Nodes {
		got := requireLocalValue(t, node, key, "via-replica")
		if got.Version != first.Version {
			t.Fatalf("node %s holds version %d, others hold %d", node.LocalNodeID(), got.Version, first.Version)
		}
	}

	// A later write through the primary must order after it.
	err = n1.Set(ctx, &cache.Item{Key: key, Value: "via-primary"})
	if err != nil {
		t.Fatalf("set through the primary: %v", err)
	}

	second := requireLocalValue(t, n3, key, "via-primary")
	if second.Version <= first.Version {
		t.Fatalf("later write has version %d, not above the earlier %d", second.Version, first.Version)
	}

	// With one owner unreachable, ALL must fail the same way whichever
	// node coordinates, and the unreachable owner must get a hint.
	dc.Transport.Unregister(string(n3.LocalNodeID()))

	for _, coordinator := range []*backend.DistMemory{n1, n2} {
		before := coordinator.Metrics().HintedQueued

		err = coordinator.Set(ctx, &cache.Item{Key: key, Value: "one-owner-down"})
		if !errors.Is(err, sentinel.ErrQuorumFailed) {
			t.Fatalf("ALL write via %s with an owner down: got %v, want ErrQuorumFailed", coordinator.LocalNodeID(), err)
		}

		if coordinator.Metrics().HintedQueued == before {
			t.Fatalf("no hint queued by %s for the unreachable owner", coordinator.LocalNodeID())
		}
	}
}

// TestDistAcknowledgedWriteSurvivesQuorumRead reproduces a lost update:
// a replica misses a write, and the next quorum read used to pick that
// replica's older value (it carried the higher version, because versions
// came from unrelated per-node counters) and "repair" the others with it.
func TestDistAcknowledgedWriteSurvivesQuorumRead(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dc, key := threeOwnerCluster(t,
		backend.WithDistReadConsistency(backend.ConsistencyQuorum),
		backend.WithDistWriteConsistency(backend.ConsistencyQuorum),
		backend.WithDistHintTTL(0), // no hinted handoff: only replication and read repair are in play
	)
	n1, n2, n3 := dc.Nodes[0], dc.Nodes[1], dc.Nodes[2]

	// Unrelated traffic through n1, so a per-node counter there would be
	// far ahead of the other nodes'.
	for i := range 50 {
		_ = n1.Set(ctx, &cache.Item{Key: "warm-" + strconv.Itoa(i), Value: i})
	}

	err := n1.Set(ctx, &cache.Item{Key: key, Value: "old"})
	if err != nil {
		t.Fatalf("set old: %v", err)
	}

	dc.Transport.Unregister(string(n2.LocalNodeID())) // n2 misses the next write

	err = n3.Set(ctx, &cache.Item{Key: key, Value: "new"}) // the client happens to hit a replica
	if err != nil {
		t.Fatalf("set new was not acknowledged: %v", err)
	}

	dc.Transport.Register(n2)
	requireLocalValue(t, n2, key, "old") // n2 really is behind

	for _, reader := range dc.Nodes {
		got, ok := reader.Get(ctx, key)
		if !ok || got.Value != "new" {
			t.Fatalf("quorum read via %s after the acknowledged write: got (%v, %v), want \"new\"",
				reader.LocalNodeID(), got, ok)
		}
	}

	// The read consulted n2 and must have repaired it — forwards, never back.
	requireLocalValue(t, n1, key, "new")
	requireLocalValue(t, n2, key, "new")
	requireLocalValue(t, n3, key, "new")
}

// TestDistReplicaIgnoresStaleDeliveries sends a replica an older write
// after a newer one, and an older write after a delete. Hint replay,
// read repair and rebalance all produce such late deliveries; the
// replica used to store whatever arrived last.
func TestDistReplicaIgnoresStaleDeliveries(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dc, key := threeOwnerCluster(t)
	n1, n2 := dc.Nodes[0], dc.Nodes[1]
	replica := string(n2.LocalNodeID())

	err := n1.Set(ctx, &cache.Item{Key: key, Value: "v1"})
	if err != nil {
		t.Fatalf("set v1: %v", err)
	}

	stale := requireLocalValue(t, n2, key, "v1") // a copy of the first write, to deliver late

	err = n1.Set(ctx, &cache.Item{Key: key, Value: "v2"})
	if err != nil {
		t.Fatalf("set v2: %v", err)
	}

	// The late delivery is acknowledged — the replica holds something
	// newer — but must not replace it.
	err = dc.Transport.ForwardSet(ctx, replica, stale, false)
	if err != nil {
		t.Fatalf("late delivery of an older write: got %v, want nil", err)
	}

	requireLocalValue(t, n2, key, "v2")

	err = n1.Remove(ctx, key)
	if err != nil {
		t.Fatalf("remove: %v", err)
	}

	err = dc.Transport.ForwardSet(ctx, replica, stale, false)
	if err != nil {
		t.Fatalf("late delivery after a delete: got %v, want nil", err)
	}

	if n2.LocalContains(key) {
		t.Fatalf("a write older than the delete resurrected the key on the replica")
	}

	// A write made after the delete is newer than the tombstone and
	// must be accepted: deleting a key does not block re-creating it.
	err = n1.Set(ctx, &cache.Item{Key: key, Value: "v3"})
	if err != nil {
		t.Fatalf("re-create after delete: %v", err)
	}

	requireLocalValue(t, n2, key, "v3")
}

// TestDistDeleteReachesReplicaThatMissedIt covers the three ways a
// delete used to be undone when one replica was unreachable: the next
// read re-planted the key from that replica, no hint was queued for the
// delete, and the write consistency level was not applied to it.
func TestDistDeleteReachesReplicaThatMissedIt(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dc, key := threeOwnerCluster(t,
		backend.WithDistReadConsistency(backend.ConsistencyOne),
		backend.WithDistWriteConsistency(backend.ConsistencyQuorum),
		backend.WithDistHintTTL(time.Minute),
		backend.WithDistHintReplayInterval(10*time.Millisecond),
	)
	n1, n3 := dc.Nodes[0], dc.Nodes[2]

	err := n1.Set(ctx, &cache.Item{Key: key, Value: "secret"})
	if err != nil {
		t.Fatalf("set: %v", err)
	}

	dc.Transport.Unregister(string(n3.LocalNodeID())) // n3 misses the delete

	err = n1.Remove(ctx, key)
	if err != nil {
		t.Fatalf("quorum delete with one replica down: got %v, want nil", err)
	}

	requireLocalValue(t, n3, key, "secret") // n3 still holds the deleted value

	dc.Transport.Register(n3)

	// A read through n1 walks the owners on a local miss and finds n3's
	// stale copy. It must not return it, and must not plant it locally.
	if got, ok := n1.Get(ctx, key); ok {
		t.Fatalf("deleted key readable again via n1: %v", got.Value)
	}

	if n1.LocalContains(key) {
		t.Fatalf("read re-planted the deleted key on n1")
	}

	// The hint queued for the delete (or the repair the read sent)
	// removes the stale copy from n3.
	deadline := time.Now().Add(2 * time.Second)
	for n3.LocalContains(key) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	if n3.LocalContains(key) {
		t.Fatalf("replica that missed the delete still holds the key")
	}
}

// TestDistRemoveHonorsWriteConsistency checks a delete reports a missed
// consistency level instead of always returning nil.
func TestDistRemoveHonorsWriteConsistency(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dc, key := threeOwnerCluster(t, backend.WithDistWriteConsistency(backend.ConsistencyAll))
	n1, n2, n3 := dc.Nodes[0], dc.Nodes[1], dc.Nodes[2]

	err := n1.Set(ctx, &cache.Item{Key: key, Value: "v"})
	if err != nil {
		t.Fatalf("set: %v", err)
	}

	dc.Transport.Unregister(string(n2.LocalNodeID()))
	dc.Transport.Unregister(string(n3.LocalNodeID()))

	err = n1.Remove(ctx, key)
	if !errors.Is(err, sentinel.ErrQuorumFailed) {
		t.Fatalf("ALL delete with two owners unreachable: got %v, want ErrQuorumFailed", err)
	}
}

// TestDistMerkleSyncKeepsDataThePeerLacks syncs a node against a peer
// that holds nothing — an in-memory node that restarted. The sync used
// to read "peer does not have the key" as "peer deleted the key" and
// wipe the local copy.
func TestDistMerkleSyncKeepsDataThePeerLacks(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dc, _ := threeOwnerCluster(t)
	n1, n2 := dc.Nodes[0], dc.Nodes[1]

	const keys = 200

	for i := range keys {
		err := n1.Set(ctx, &cache.Item{Key: "data-" + strconv.Itoa(i), Value: i})
		if err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	for i := range keys {
		n2.DebugDropLocal("data-" + strconv.Itoa(i)) // n2 "restarted" empty
	}

	err := n1.SyncWith(ctx, string(n2.LocalNodeID()))
	if err != nil {
		t.Fatalf("sync: %v", err)
	}

	if got := n1.Count(ctx); got != keys {
		t.Fatalf("syncing with an empty peer left %d of %d local keys", got, keys)
	}

	// The empty peer recovers by pulling from a node that has the data.
	err = n2.SyncWith(ctx, string(n1.LocalNodeID()))
	if err != nil {
		t.Fatalf("recovery sync: %v", err)
	}

	if got := n2.Count(ctx); got != keys {
		t.Fatalf("restarted peer recovered %d of %d keys from anti-entropy", got, keys)
	}
}

// TestDistMerkleSyncPropagatesDeletes checks anti-entropy carries a
// delete to a replica that missed it, in both directions, on the
// evidence of an explicit tombstone.
func TestDistMerkleSyncPropagatesDeletes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dc, key := threeOwnerCluster(t, backend.WithDistHintTTL(0))
	n1, n2, n3 := dc.Nodes[0], dc.Nodes[1], dc.Nodes[2]

	err := n1.Set(ctx, &cache.Item{Key: key, Value: "doomed"})
	if err != nil {
		t.Fatalf("set: %v", err)
	}

	dc.Transport.Unregister(string(n2.LocalNodeID()))
	dc.Transport.Unregister(string(n3.LocalNodeID()))

	_ = n1.Remove(ctx, key) // only n1 learns of the delete

	dc.Transport.Register(n2)
	dc.Transport.Register(n3)

	requireLocalValue(t, n2, key, "doomed")
	requireLocalValue(t, n3, key, "doomed")

	// Pull direction: the stale replica syncs with the node holding the tombstone.
	err = n2.SyncWith(ctx, string(n1.LocalNodeID()))
	if err != nil {
		t.Fatalf("pull sync: %v", err)
	}

	if n2.LocalContains(key) {
		t.Fatalf("replica kept the deleted key after syncing with the node that deleted it")
	}

	// Push direction: the node holding the tombstone syncs with a stale replica.
	err = n1.SyncWith(ctx, string(n3.LocalNodeID()))
	if err != nil {
		t.Fatalf("push sync: %v", err)
	}

	if n3.LocalContains(key) {
		t.Fatalf("stale replica kept the deleted key after the deleting node synced with it")
	}

	if n1.LocalContains(key) {
		t.Fatalf("syncing with a stale replica resurrected the deleted key")
	}
}

// TestDistExpiryIsAbsoluteAndLocal checks every replica drops an item at
// the deadline set by the write — reads do not extend it — and that an
// expiry pass removes only expired items, leaves no tombstones and
// touches no other node.
func TestDistExpiryIsAbsoluteAndLocal(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dc, key := threeOwnerCluster(t)
	n1, n2, n3 := dc.Nodes[0], dc.Nodes[1], dc.Nodes[2]

	const ttl = 150 * time.Millisecond

	readKey, idleKey, keepKey := key, key+"-idle", key+"-keep"

	for _, k := range []string{readKey, idleKey} {
		err := n1.Set(ctx, &cache.Item{Key: k, Value: "short-lived", Expiration: ttl})
		if err != nil {
			t.Fatalf("set %q with ttl: %v", k, err)
		}
	}

	err := n1.Set(ctx, &cache.Item{Key: keepKey, Value: "no-ttl"})
	if err != nil {
		t.Fatalf("set without ttl: %v", err)
	}

	// Reading a key repeatedly must not keep it alive past its deadline.
	deadline := time.Now().Add(ttl + 100*time.Millisecond)
	for time.Now().Before(deadline) {
		_, _ = n2.Get(ctx, readKey)
		n2.Touch(ctx, readKey)

		time.Sleep(10 * time.Millisecond)
	}

	for _, node := range dc.Nodes {
		if _, ok := node.Get(ctx, readKey); ok {
			t.Fatalf("node %s still serves the key after its TTL", node.LocalNodeID())
		}
	}

	// Nobody read idleKey, so every replica still has it in its map
	// until its own expiry pass collects it. A pass is local: running it
	// on n3 must not remove n1's copy.
	removed, err := n3.RemoveExpired(ctx)
	if err != nil {
		t.Fatalf("expiry pass on n3: %v", err)
	}

	if removed != 1 {
		t.Fatalf("expiry pass on n3 removed %d items, want 1", removed)
	}

	removed, err = n1.RemoveExpired(ctx)
	if err != nil {
		t.Fatalf("expiry pass on n1: %v", err)
	}

	if removed != 1 {
		t.Fatalf("expiry pass on n1 removed %d items, want 1 (n3's pass must not have touched it)", removed)
	}

	for _, node := range dc.Nodes {
		requireLocalValue(t, node, keepKey, "no-ttl")

		if tombs := node.Metrics().TombstonesActive; tombs != 0 {
			t.Fatalf("node %s holds %d tombstones after expiry, want 0", node.LocalNodeID(), tombs)
		}
	}
}

// TestDistConcurrentWritesToOneKeyConverge hammers a single key from
// many goroutines through every node at once. Whatever the interleaving,
// every owner must end up holding the same write: the one with the
// highest stamp.
func TestDistConcurrentWritesToOneKeyConverge(t *testing.T) {
	t.Parallel()

	const (
		writers        = 12
		writesEach     = 150
		contendedKey   = "contended"
		settleInterval = 5 * time.Millisecond
	)

	ctx := context.Background()
	dc := SetupInProcessCluster(t, 3)

	var wg sync.WaitGroup

	for w := range writers {
		wg.Go(func() {
			for i := range writesEach {
				node := dc.Nodes[(w+i)%len(dc.Nodes)]

				_ = node.Set(ctx, &cache.Item{Key: contendedKey, Value: fmt.Sprintf("writer-%d-write-%d", w, i)})
			}
		})
	}

	wg.Wait()

	time.Sleep(settleInterval)

	reference, held := dc.Nodes[0].LocalItem(contendedKey)
	if !held {
		t.Fatalf("the key is missing on %s after %d writes", dc.Nodes[0].LocalNodeID(), writers*writesEach)
	}

	for _, node := range dc.Nodes[1:] {
		got, ok := node.LocalItem(contendedKey)
		if !ok {
			t.Fatalf("the key is missing on %s", node.LocalNodeID())
		}

		if got.Version != reference.Version || got.Origin != reference.Origin || got.Value != reference.Value {
			t.Fatalf("owners diverged: %s holds %v@%d/%s, %s holds %v@%d/%s",
				dc.Nodes[0].LocalNodeID(), reference.Value, reference.Version, reference.Origin,
				node.LocalNodeID(), got.Value, got.Version, got.Origin)
		}
	}
}
