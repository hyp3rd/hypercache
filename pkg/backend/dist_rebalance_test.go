package backend

import (
	"context"
	"fmt"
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
