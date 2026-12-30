package backend

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// ownViewNode builds a node with its own membership, as a real process
// has, on a shared in-process transport. A nil registry leaves the node
// unreachable until the test registers it. Hydration is off so that only
// the rebalancer moves data.
func ownViewNode(
	t *testing.T,
	transport DistTransport,
	registry *InProcessTransport,
	id string,
	peers []string,
	opts ...DistMemoryOption,
) *DistMemory {
	t.Helper()

	seeds := make([]string, 0, len(peers))

	for _, peer := range peers {
		if peer != id {
			seeds = append(seeds, peer+"@"+peer+":7946")
		}
	}

	all := append([]DistMemoryOption{
		WithDistNode(id, id+":7946"),
		WithDistSeeds(seeds),
		WithDistTransport(transport),
		WithDistHydration(false),
	}, opts...)

	bi, err := NewDistMemory(context.Background(), all...)
	if err != nil {
		t.Fatalf("node %s: %v", id, err)
	}

	dm, ok := bi.(*DistMemory)
	if !ok {
		t.Fatalf("node %s: expected *DistMemory, got %T", id, bi)
	}

	t.Cleanup(func() { _ = dm.Stop(context.Background()) })

	if registry != nil {
		registry.Register(dm)
	}

	return dm
}

func seedKeys(t *testing.T, dm *DistMemory, n int) []string {
	t.Helper()

	keys := make([]string, 0, n)

	for i := range n {
		key := fmt.Sprintf("k%d", i)

		err := dm.Set(context.Background(), &cache.Item{Key: key, Value: []byte("v")})
		if err != nil {
			t.Fatalf("seed %q: %v", key, err)
		}

		keys = append(keys, key)
	}

	return keys
}

// countingTransport counts the writes forwarded through it.
type countingTransport struct {
	*InProcessTransport

	sets atomic.Int64
}

func (c *countingTransport) ForwardSet(ctx context.Context, nodeID string, item *cache.Item, replicate bool) error {
	c.sets.Add(1)

	return c.InProcessTransport.ForwardSet(ctx, nodeID, item, replicate)
}

// With a limit on replica pushes per tick, a key whose push is cut short
// must be finished on a later tick. The limit used to mark the key done
// for every new replica although only some had been sent it, and the
// others never received it.
func TestRebalance_ReplicaDiffLimitDoesNotSkipReplicas(t *testing.T) {
	t.Parallel()

	transport := NewInProcessTransport()
	ctx := context.Background()

	a := ownViewNode(t, transport, transport, "a", []string{"a"}, WithDistReplication(3), WithDistReplicaDiffMaxPerTick(1))
	keys := seedKeys(t, a, 60)

	b := ownViewNode(t, transport, transport, "b", []string{"a", "b", "c"}, WithDistReplication(3))
	c := ownViewNode(t, transport, transport, "c", []string{"a", "b", "c"}, WithDistReplication(3))

	// Two new replicas join at once.
	a.membership.Upsert(cluster.NewNode("b", "b:7946"))
	a.membership.Upsert(cluster.NewNode("c", "c:7946"))

	for range 500 { // far more ticks than keys
		a.runRebalanceTick(ctx)
	}

	missing := 0

	for _, key := range keys {
		if a.ring.Lookup(key)[0] != "a" {
			continue
		}

		if !b.LocalContains(key) {
			missing++
		}

		if !c.LocalContains(key) {
			missing++
		}
	}

	if missing > 0 {
		t.Fatalf("%d replica copies were skipped by the per-tick limit and never sent", missing)
	}
}

// A key handed to its new primary through a queued hint, because the
// primary was unreachable when the ring changed, must reach the new
// primary's replicas too.
func TestRebalance_MigrationThroughHintReachesReplicas(t *testing.T) {
	t.Parallel()

	transport := NewInProcessTransport()
	ctx := context.Background()
	all := []string{"a", "b", "c"}
	opts := []DistMemoryOption{WithDistReplication(2), WithDistHintTTL(time.Minute)}

	a := ownViewNode(t, transport, transport, "a", []string{"a"}, opts...)
	keys := seedKeys(t, a, 600)

	// b and c join; b, the new primary for some keys, is unreachable at first.
	b := ownViewNode(t, transport, nil, "b", all, opts...)
	c := ownViewNode(t, transport, transport, "c", all, opts...)

	a.membership.Upsert(cluster.NewNode("b", "b:7946"))
	a.membership.Upsert(cluster.NewNode("c", "c:7946"))

	a.runRebalanceTick(ctx) // forwards to b fail and are queued as hints

	transport.Register(b)
	a.replayHints(ctx)

	owned, missingOnReplica := 0, 0

	for _, key := range keys {
		owners := b.ring.Lookup(key)
		if owners[0] != "b" || owners[1] != "c" {
			continue
		}

		owned++

		if b.LocalContains(key) && !c.LocalContains(key) {
			missingOnReplica++
		}
	}

	if owned == 0 {
		t.Fatalf("setup: no key ended up owned by b then c")
	}

	if missingOnReplica > 0 {
		t.Fatalf("%d of %d keys delivered to the new primary through a hint never reached its replica", missingOnReplica, owned)
	}
}

// A key this node no longer owns is handed over once. With a removal
// grace the local copy is kept for a while afterwards; it must not be
// sent again on every tick until the grace runs out.
func TestRebalance_GraceDoesNotResendHandedOverKeys(t *testing.T) {
	t.Parallel()

	registry := NewInProcessTransport()
	counting := &countingTransport{InProcessTransport: registry}
	ctx := context.Background()

	a := ownViewNode(t, counting, registry, "a", []string{"a"}, WithDistReplication(1), WithDistRemovalGrace(time.Hour))
	keys := seedKeys(t, a, 400)

	b := ownViewNode(t, registry, registry, "b", []string{"a", "b"}, WithDistReplication(1))

	a.membership.Upsert(cluster.NewNode("b", "b:7946"))

	moved := 0

	for _, key := range keys {
		if a.ring.Lookup(key)[0] == "b" {
			moved++
		}
	}

	if moved == 0 {
		t.Fatalf("setup: no key moved to the new node")
	}

	counting.sets.Store(0)

	const ticks = 20

	for range ticks {
		a.runRebalanceTick(ctx)
	}

	if sent := counting.sets.Load(); sent != int64(moved) {
		t.Fatalf("%d keys changed owner and %d writes were forwarded over %d ticks; each key must be handed over once", moved, sent, ticks)
	}

	for _, key := range keys {
		if a.ring.Lookup(key)[0] == "b" && !b.LocalContains(key) {
			t.Fatalf("key %q was not handed over", key)
		}

		if !a.LocalContains(key) {
			t.Fatalf("key %q was dropped before the removal grace ran out", key)
		}
	}
}

// The removal grace starts when a key has been handed over, not when the
// node notices it no longer owns it. A key whose new owner cannot be
// reached must outlive the grace: nobody else holds it.
func TestRebalance_GraceDoesNotDropUndeliveredKeys(t *testing.T) {
	t.Parallel()

	registry := NewInProcessTransport()
	ctx := context.Background()

	const grace = 30 * time.Millisecond

	a := ownViewNode(t, registry, registry, "a", []string{"a"}, WithDistReplication(1), WithDistRemovalGrace(grace))
	keys := seedKeys(t, a, 300)

	// The new owner is known to a but never reachable.
	a.membership.Upsert(cluster.NewNode("b", "b:7946"))

	a.runRebalanceTick(ctx)
	time.Sleep(3 * grace)

	for range 5 {
		a.runRebalanceTick(ctx)
	}

	for _, key := range keys {
		if !a.LocalContains(key) {
			t.Fatalf("key %q was dropped after the grace although its new owner never received it", key)
		}
	}
}

// A rebalance pass walks every key the node holds. With nothing changed
// in the ring and nothing left to hand over there is nothing to find, so
// the tick must not walk at all.
func TestRebalance_IdleTicksDoNotScan(t *testing.T) {
	t.Parallel()

	transport := NewInProcessTransport()
	ctx := context.Background()

	a := ownViewNode(t, transport, transport, "a", []string{"a"}, WithDistReplication(1))
	seedKeys(t, a, 100)

	a.runRebalanceTick(ctx)

	settled := a.Metrics().RebalanceScans

	for range 50 {
		a.runRebalanceTick(ctx)
	}

	if scans := a.Metrics().RebalanceScans - settled; scans != 0 {
		t.Fatalf("%d scans ran over 50 ticks although nothing changed", scans)
	}

	// A change in the ring brings the scan back.
	ownViewNode(t, transport, transport, "b", []string{"a", "b"}, WithDistReplication(1))
	a.membership.Upsert(cluster.NewNode("b", "b:7946"))

	a.runRebalanceTick(ctx)

	if scans := a.Metrics().RebalanceScans - settled; scans == 0 {
		t.Fatalf("no scan ran after the ring changed")
	}
}

// deliveryLog is a transport that notes every item it carries to a node
// outside a client write: forwarded writes and the items of an apply
// call.
type deliveryLog struct {
	*InProcessTransport

	mu   sync.Mutex
	sent map[string]map[string]int // node -> key -> times
}

func newDeliveryLog() *deliveryLog {
	return &deliveryLog{InProcessTransport: NewInProcessTransport(), sent: map[string]map[string]int{}}
}

func (d *deliveryLog) ForwardSet(ctx context.Context, nodeID string, item *cache.Item, replicate bool) error {
	d.note(nodeID, item.Key)

	return d.InProcessTransport.ForwardSet(ctx, nodeID, item, replicate)
}

func (d *deliveryLog) Sync(ctx context.Context, nodeID string, req *SyncRequest) (*SyncResponse, error) {
	if req.Op == SyncOpApply {
		for _, item := range req.Items {
			d.note(nodeID, item.Key)
		}
	}

	return d.InProcessTransport.Sync(ctx, nodeID, req)
}

func (d *deliveryLog) note(nodeID, key string) {
	d.mu.Lock()
	defer d.mu.Unlock()

	if d.sent[nodeID] == nil {
		d.sent[nodeID] = map[string]int{}
	}

	d.sent[nodeID][key]++
}

// reset forgets what was carried so far.
func (d *deliveryLog) reset() {
	d.mu.Lock()
	defer d.mu.Unlock()

	d.sent = map[string]map[string]int{}
}

// times returns how often key was carried to nodeID.
func (d *deliveryLog) times(nodeID, key string) int {
	d.mu.Lock()
	defer d.mu.Unlock()

	return d.sent[nodeID][key]
}

// total returns how many items were carried to nodeID, or to every node
// when nodeID is empty.
func (d *deliveryLog) total(nodeID string) int {
	d.mu.Lock()
	defer d.mu.Unlock()

	sum := 0

	for node, keys := range d.sent {
		if nodeID != "" && node != nodeID {
			continue
		}

		for _, times := range keys {
			sum += times
		}
	}

	return sum
}

// ownViewCluster builds nodes that each know all of ids from the start,
// on one logging transport.
func ownViewCluster(t *testing.T, log *deliveryLog, ids []string, opts ...DistMemoryOption) map[string]*DistMemory {
	t.Helper()

	nodes := make(map[string]*DistMemory, len(ids))
	for _, id := range ids {
		nodes[id] = ownViewNode(t, log, log.InProcessTransport, id, ids, opts...)
	}

	return nodes
}

// tickAll runs the given number of rebalance ticks on every node.
func tickAll(ctx context.Context, nodes map[string]*DistMemory, ticks int) {
	for range ticks {
		for _, node := range nodes {
			node.runRebalanceTick(ctx)
		}
	}
}

// forget takes member off the ring of every node, as its peers do when
// it leaves or is declared dead.
func forget(nodes map[string]*DistMemory, member string) {
	for _, node := range nodes {
		node.membership.Remove(cluster.NodeID(member))
	}
}

// A ring is rebuilt whenever a member changes state, and most of those
// rebuilds leave every key with the owners it had. A pass used to walk
// every key after each of them.
func TestRebalance_RebuildWithoutOwnerChangeWalksNoKeys(t *testing.T) {
	t.Parallel()

	log := newDeliveryLog()
	ctx := context.Background()
	nodes := ownViewCluster(t, log, []string{"a", "b", "c"}, WithDistReplication(2))
	a := nodes["a"]

	seedKeys(t, a, 200)
	a.runRebalanceTick(ctx)

	walks := a.Metrics().RebalanceScans

	log.reset()

	for range 10 {
		a.ring.Build(a.membership.List())
		a.runRebalanceTick(ctx)
	}

	if got := a.Metrics().RebalanceScans - walks; got != 0 {
		t.Errorf("%d walks over the keys after 10 rebuilds that changed no owner", got)
	}

	if sent := log.total(""); sent != 0 {
		t.Errorf("%d items were sent although no owner changed", sent)
	}
}

// When a member leaves, each key it held needs one new owner, and that
// owner needs the key once. The old owners that remain all hold it; the
// first of them sends it and the others do not.
func TestRebalance_OneOldOwnerSendsEachKeyToItsNewOwner(t *testing.T) {
	t.Parallel()

	log := newDeliveryLog()
	ctx := context.Background()
	nodes := ownViewCluster(t, log, []string{"a", "b", "c", "d", "e"}, WithDistReplication(3))
	keys := seedKeys(t, nodes["a"], 400)

	tickAll(ctx, nodes, 2)

	before := map[string][]cluster.NodeID{}
	for _, key := range keys {
		before[key] = nodes["a"].ring.Lookup(key)
	}

	delete(nodes, "e")
	forget(nodes, "e")
	log.reset()
	tickAll(ctx, nodes, 3)

	moved := requireSentOnceToNewOwners(t, log, nodes, before)
	if moved == 0 {
		t.Fatal("setup: no key changed owners")
	}

	if sent := log.total(""); sent != moved {
		t.Errorf("%d items were sent for %d keys that needed a new owner", sent, moved)
	}
}

// requireSentOnceToNewOwners checks every key against the owners it had
// before a change: each owner that is new was sent the key once and
// holds it, and no other owner was sent it. It returns how many owners
// were new.
func requireSentOnceToNewOwners(t *testing.T, log *deliveryLog, nodes map[string]*DistMemory, before map[string][]cluster.NodeID) int {
	t.Helper()

	var view *DistMemory

	for _, node := range nodes {
		view = node

		break
	}

	moved := 0

	for key, had := range before {
		for _, owner := range view.ring.Lookup(key) {
			want := 0
			if !slices.Contains(had, owner) {
				want = 1
				moved++
			}

			if got := log.times(string(owner), key); got != want {
				t.Fatalf("%q was sent to %s %d times, want %d", key, owner, got, want)
			}

			if !nodes[string(owner)].LocalContains(key) {
				t.Fatalf("%s owns %q and does not hold it", owner, key)
			}
		}
	}

	return moved
}

// A node that joins pulls its share from its peers while it starts. Its
// peers used to send it the same keys at the same time, so every key was
// moved twice.
func TestRebalance_JoiningMemberIsNotSentWhatItPulls(t *testing.T) {
	t.Parallel()

	log := newDeliveryLog()
	ctx := context.Background()
	old := ownViewCluster(t, log, []string{"a", "b"}, WithDistReplication(3))
	keys := seedKeys(t, old["a"], 300)

	tickAll(ctx, old, 2)
	log.reset()

	joiner := ownViewNode(t, log, log.InProcessTransport, "c", []string{"a", "b", "c"}, WithDistReplication(3), WithDistHydration(true))

	for _, node := range old {
		node.membership.Upsert(cluster.NewNode("c", "c:7946"))
	}

	for range 50 {
		tickAll(ctx, old, 1)

		if joiner.Ready() {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	if !joiner.Ready() {
		t.Fatal("the joining node did not finish catching up")
	}

	tickAll(ctx, old, 3)

	for _, key := range keys {
		if !joiner.LocalContains(key) {
			t.Fatalf("the joining node does not hold %q", key)
		}
	}

	if sent := log.total("c"); sent != 0 {
		t.Errorf("%d items were sent to the joining node on top of the %d it pulled", sent, len(keys))
	}

	for id, node := range old {
		if moved := node.Metrics().RebalancedKeys; moved != 0 {
			t.Errorf("%s counts %d rebalanced keys", id, moved)
		}
	}
}

// A member that joins without pulling, or whose pull fell short, still
// has to end up with its keys: the node that would have sent them finds
// what is missing when it compares notes.
func TestRebalance_MemberThatDoesNotPullIsBroughtUpToDate(t *testing.T) {
	t.Parallel()

	log := newDeliveryLog()
	ctx := context.Background()
	old := ownViewCluster(t, log, []string{"a", "b"}, WithDistReplication(3))
	keys := seedKeys(t, old["a"], 300)

	tickAll(ctx, old, 2)
	log.reset()

	joiner := ownViewNode(t, log, log.InProcessTransport, "c", []string{"a", "b", "c"}, WithDistReplication(3))

	for _, node := range old {
		node.membership.Upsert(cluster.NewNode("c", "c:7946"))
	}

	tickAll(ctx, old, 3)

	for _, key := range keys {
		if !joiner.LocalContains(key) {
			t.Fatalf("the new member does not hold %q", key)
		}

		if got := log.times("c", key); got != 1 {
			t.Fatalf("%q was sent to the new member %d times", key, got)
		}
	}
}

// The node that is to send a key to its new owner can fail before it
// has. The next of the old owners must notice that it is gone and see to
// the new owner itself, without waiting out the long delay it gives a
// source that is still there.
func TestRebalance_NextOldOwnerTakesOverWhenTheSourceIsGone(t *testing.T) {
	t.Parallel()

	log := newDeliveryLog()
	ctx := context.Background()
	nodes := ownViewCluster(t, log, []string{"a", "b", "c", "d", "e", "f"}, WithDistReplication(3))
	keys := seedKeys(t, nodes["a"], 600)

	tickAll(ctx, nodes, 2)

	// f leaves. Every node but a acts on it: a, which keeps running and
	// is never ticked again, stands for a source that stopped before it
	// sent anything.
	delete(nodes, "f")
	forget(nodes, "f")
	delete(nodes, "a")
	tickAll(ctx, nodes, 3)

	// Now a is gone as well.
	forget(nodes, "a")
	tickAll(ctx, nodes, 3)

	for _, key := range keys {
		for _, owner := range nodes["b"].ring.Lookup(key) {
			if !nodes[string(owner)].LocalContains(key) {
				t.Fatalf("%s owns %q and does not hold it", owner, key)
			}
		}
	}
}

// The limit on keys sent per tick paces the node that sends: a pass cut
// short goes on where it stopped on the next tick, and every key still
// arrives once.
func TestRebalance_PushLimitSpreadsTheWorkOverTicks(t *testing.T) {
	t.Parallel()

	const perTick = 5

	log := newDeliveryLog()
	ctx := context.Background()
	nodes := ownViewCluster(t, log, []string{"a", "b", "c", "d"}, WithDistReplication(3), WithDistReplicaDiffMaxPerTick(perTick))
	keys := seedKeys(t, nodes["a"], 200)

	tickAll(ctx, nodes, 2)

	before := map[string][]cluster.NodeID{}
	for _, key := range keys {
		before[key] = nodes["a"].ring.Lookup(key)
	}

	delete(nodes, "d")
	forget(nodes, "d")
	log.reset()

	tickAll(ctx, nodes, 1)

	if sent := log.total(""); sent == 0 || sent > perTick*len(nodes) {
		t.Fatalf("%d items were sent in one tick by %d nodes limited to %d each", sent, len(nodes), perTick)
	}

	tickAll(ctx, nodes, len(keys))

	throttled := int64(0)
	for _, node := range nodes {
		throttled += node.Metrics().RebalanceReplicaDiffThrottle
	}

	if throttled == 0 {
		t.Error("the limit was never reported as reached")
	}

	requireSentOnceToNewOwners(t, log, nodes, before)
}

// A key a node holds without owning it, however it got there, is found
// by the walk over all keys and handed to its owner.
func TestRebalance_StrayKeyIsHandedToItsOwner(t *testing.T) {
	t.Parallel()

	log := newDeliveryLog()
	ctx := context.Background()
	nodes := ownViewCluster(t, log, []string{"a", "b", "c"}, WithDistReplication(1))
	a := nodes["a"]

	tickAll(ctx, nodes, 1)

	stray := ""

	for i := range 1000 {
		key := fmt.Sprintf("stray-%d", i)
		if a.ring.Lookup(key)[0] != "a" {
			stray = key

			break
		}
	}

	a.DebugInject(&cache.Item{Key: stray, Value: []byte("v"), Version: 1, Origin: "test"})
	a.runRebalanceTick(ctx)

	owner := nodes[string(a.ring.Lookup(stray)[0])]
	if !owner.LocalContains(stray) {
		t.Fatalf("the stray key did not reach its owner %s", owner.LocalNodeID())
	}

	if a.LocalContains(stray) {
		t.Error("the node still holds the stray key after handing it over")
	}
}

// A walk over all keys that was asked for must not be forgotten because
// the ring changed before it ran: the comparison of rings only sees the
// keys of the stretches that changed.
func TestRebalance_StrayKeyIsFoundWhenTheRingChangesToo(t *testing.T) {
	t.Parallel()

	log := newDeliveryLog()
	ctx := context.Background()
	nodes := ownViewCluster(t, log, []string{"a", "b", "c"}, WithDistReplication(1))
	a := nodes["a"]

	tickAll(ctx, nodes, 1)

	// A fourth member is known to a and never reachable, so the ring
	// changes and nothing the change calls for can be delivered there.
	a.membership.Upsert(cluster.NewNode("d", "d:7946"))

	stray := ""

	for i := range 1000 {
		key := fmt.Sprintf("stray-%d", i)
		if owner := a.ring.Lookup(key)[0]; owner != "a" && owner != "d" {
			stray = key

			break
		}
	}

	a.DebugInject(&cache.Item{Key: stray, Value: []byte("v"), Version: 1, Origin: "test"})

	for range 3 {
		a.runRebalanceTick(ctx)
	}

	owner := nodes[string(a.ring.Lookup(stray)[0])]
	if !owner.LocalContains(stray) {
		t.Fatalf("the stray key did not reach its owner %s", owner.LocalNodeID())
	}
}

// A new member can be on the ring before it answers. The node that is to
// check it waits for it instead of giving up after a few ticks.
func TestRebalance_NewMemberIsCheckedOnceItAnswers(t *testing.T) {
	t.Parallel()

	const silentTicks = 20

	log := newDeliveryLog()
	ctx := context.Background()
	old := ownViewCluster(t, log, []string{"a", "b"}, WithDistReplication(3))
	keys := seedKeys(t, old["a"], 100)

	tickAll(ctx, old, 2)

	// c is built and not registered with the transport: its peers know
	// of it and cannot reach it.
	joiner := ownViewNode(t, log, nil, "c", []string{"a", "b", "c"}, WithDistReplication(3))

	for _, node := range old {
		node.membership.Upsert(cluster.NewNode("c", "c:7946"))
	}

	tickAll(ctx, old, silentTicks)

	log.Register(joiner)
	tickAll(ctx, old, 3)

	for _, key := range keys {
		if !joiner.LocalContains(key) {
			t.Fatalf("the new member does not hold %q", key)
		}
	}
}
