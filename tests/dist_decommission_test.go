package tests

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// decommissionTimeout bounds one decommission in these tests. It is far
// longer than a decommission takes: a test that reaches it has failed.
const decommissionTimeout = 20 * time.Second

// writeKeys writes count keys named prefix-N through node and returns
// their names.
func writeKeys(ctx context.Context, t *testing.T, node *backend.DistMemory, prefix string, count int) []string {
	t.Helper()

	keys := make([]string, 0, count)

	for i := range count {
		key := fmt.Sprintf("%s-%d", prefix, i)

		err := node.Set(ctx, &cache.Item{Key: key, Value: []byte("value of " + key)})
		if err != nil {
			t.Fatalf("write %q: %v", key, err)
		}

		keys = append(keys, key)
	}

	return keys
}

// requireReadableFrom fails unless every key can be read through every
// given node.
func requireReadableFrom(ctx context.Context, t *testing.T, nodes map[string]*backend.DistMemory, readers, keys []string) {
	t.Helper()

	for _, id := range readers {
		for _, key := range keys {
			item, found := nodes[id].Get(ctx, key)
			if !found {
				t.Fatalf("%q is not readable through %s", key, id)
			}

			if got, _ := valueAsBytes(item.Value); string(got) != "value of "+key {
				t.Fatalf("%q read through %s holds %q", key, id, got)
			}
		}
	}
}

// requireDeparted fails unless every given node holds the member as left,
// off its ring, without having declared it dead.
func requireDeparted(t *testing.T, nodes map[string]*backend.DistMemory, observers []string, member string) {
	t.Helper()

	for _, id := range observers {
		state, known := MemberState(nodes[id], member)
		if !known || state != cluster.NodeLeft {
			t.Fatalf("%s holds %s as %s (known: %v), want left", id, member, state, known)
		}

		if got := nodes[id].Ring().Nodes(); got != len(observers) {
			t.Fatalf("the ring of %s names %d nodes, want the %d that stay", id, got, len(observers))
		}

		if dead := nodes[id].Metrics().NodesDead; dead != 0 {
			t.Fatalf("%s counted %d deaths: a node that leaves on purpose is not a failure", id, dead)
		}
	}
}

// A node taken out of the cluster for good hands over what it holds
// before it goes. With one owner per key nothing else has a copy, so
// every key the node held has to be readable from the rest afterwards,
// and the rest has to know at once that the node is gone: waiting for
// the failure detector would leave its keys without an owner meanwhile.
func TestDistDecommission_HandsOverKeysNoOtherNodeHolds(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"a", "b", "c"}
	nodes := startSplitCluster(t, net, ids, detectorOpts(backend.WithDistReplication(1))...)

	requireAllSeeAllAlive(t, nodes, ids, "at the start")

	ctx, cancel := context.WithTimeout(context.Background(), decommissionTimeout)
	defer cancel()

	keys := writeKeys(ctx, t, nodes["a"], "solo", 300)

	held := nodes["c"].Count(ctx)
	if held == 0 {
		t.Fatal("the node to decommission holds no key: the test would prove nothing")
	}

	result, err := nodes["c"].Decommission(ctx)
	if err != nil {
		t.Fatalf("decommission: %v", err)
	}

	if result.HandedOver != held || result.Informed != 2 || result.Members != 2 {
		t.Fatalf("decommission reported %+v, want %d keys handed over and 2 of 2 members informed", result, held)
	}

	// No waiting here: the members were told, they did not have to notice.
	requireDeparted(t, nodes, []string{"a", "b"}, "c")
	requireReadableFrom(ctx, t, nodes, []string{"a", "b"}, keys)

	if left := nodes["c"].Count(ctx); left != 0 {
		t.Fatalf("the decommissioned node still holds %d keys", left)
	}
}

// acknowledgedWrites records, for each key, the value of the last write a node
// acknowledged.
type acknowledgedWrites struct {
	mu   sync.Mutex
	last map[string]string
}

func (a *acknowledgedWrites) record(key, value string) {
	a.mu.Lock()
	defer a.mu.Unlock()

	a.last[key] = value
}

func (a *acknowledgedWrites) keys() int {
	a.mu.Lock()
	defer a.mu.Unlock()

	return len(a.last)
}

// writeUntil overwrites keysPerWriter keys through node, round after
// round, until stop is set. A write refused while ownership moves is not
// acknowledged, and the writer makes no claim about it.
func (a *acknowledgedWrites) writeUntil(ctx context.Context, node *backend.DistMemory, writer, keysPerWriter int, stop *atomic.Bool) {
	for round := 0; !stop.Load(); round++ {
		key := fmt.Sprintf("writer-%d-key-%d", writer, round%keysPerWriter)
		value := fmt.Sprintf("round-%d", round)

		err := node.Set(ctx, &cache.Item{Key: key, Value: []byte(value)})
		if err == nil {
			a.record(key, value)
		}
	}
}

// requireLastAcknowledged fails unless every key reads back, through every given
// node, with the value of its last acknowledged write.
func (a *acknowledgedWrites) requireLastAcknowledged(ctx context.Context, t *testing.T, nodes map[string]*backend.DistMemory, readers []string) {
	t.Helper()

	for key, want := range a.last {
		for _, id := range readers {
			item, found := nodes[id].Get(ctx, key)
			if !found {
				t.Fatalf("%q, acknowledged with %q, is not readable through %s", key, want, id)
			}

			if got, _ := valueAsBytes(item.Value); string(got) != want {
				t.Fatalf("%q read through %s holds %q, the last acknowledged write was %q", key, id, got, want)
			}
		}
	}
}

// Writes go on while a node is decommissioned. A write acknowledged at
// any moment of it must be readable afterwards with the value written
// last, whichever node held the key when the write arrived.
func TestDistDecommission_WritesDuringTheHandOverAreKept(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"a", "b", "c"}
	nodes := startSplitCluster(t, net, ids, detectorOpts(backend.WithDistReplication(1))...)

	requireAllSeeAllAlive(t, nodes, ids, "at the start")

	ctx, cancel := context.WithTimeout(context.Background(), decommissionTimeout)
	defer cancel()

	const (
		writers       = 4
		keysPerWriter = 50
	)

	var (
		wg   sync.WaitGroup
		stop atomic.Bool
	)

	writes := &acknowledgedWrites{last: map[string]string{}}

	for w := range writers {
		wg.Go(func() { writes.writeUntil(ctx, nodes["a"], w, keysPerWriter, &stop) })
	}

	// Let every key be written at least once before the node goes.
	if !Eventually(settleTimeout, func() bool { return writes.keys() == writers*keysPerWriter }) {
		stop.Store(true)
		wg.Wait()
		t.Fatal("the writers did not cover their keys")
	}

	_, err := nodes["c"].Decommission(ctx)

	stop.Store(true)
	wg.Wait()

	if err != nil {
		t.Fatalf("decommission: %v", err)
	}

	writes.requireLastAcknowledged(ctx, t, nodes, []string{"a", "b"})
}

// A decommissioned node that keeps running does not drift back into the
// cluster: it hears its own departure repeated by its peers and must not
// contradict it, the way it contradicts a death notice. A node started
// again under the same name does rejoin.
func TestDistDecommission_NodeStaysOutUntilItIsStartedAgain(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"a", "b", "c"}
	nodes := startSplitCluster(t, net, ids, detectorOpts(backend.WithDistReplication(2))...)

	requireAllSeeAllAlive(t, nodes, ids, "at the start")

	ctx, cancel := context.WithTimeout(context.Background(), decommissionTimeout)
	defer cancel()

	_, err := nodes["c"].Decommission(ctx)
	if err != nil {
		t.Fatalf("decommission: %v", err)
	}

	// Many rounds of gossip and probing, all three nodes still running.
	time.Sleep(20 * testHeartbeat)

	requireDeparted(t, nodes, []string{"a", "b"}, "c")

	if state, _ := MemberState(nodes["c"], "c"); state != cluster.NodeLeft {
		t.Fatalf("the decommissioned node holds itself as %s, want left", state)
	}

	err = nodes["c"].Set(ctx, &cache.Item{Key: "late", Value: []byte("v")})
	if !errors.Is(err, sentinel.ErrDraining) {
		t.Fatalf("a write through the decommissioned node: %v, want ErrDraining", err)
	}

	net.Crash(nodes["c"])

	nodes["c"] = net.AddNode(t, "c", seedsExcept("c", ids...), detectorOpts(backend.WithDistReplication(2))...)
	WaitReady(t, nodes["c"])

	requireAllSeeAllAlive(t, nodes, ids, "after the node was started again")
}

// The last node of a cluster has nobody to hand its data to. Asking it
// to leave is refused, and the node keeps serving.
func TestDistDecommission_LastNodeIsRefused(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	node := net.AddNode(t, "only", nil, backend.WithDistReplication(1))

	WaitReady(t, node)

	ctx := context.Background()

	_, err := node.Decommission(ctx)
	if !errors.Is(err, sentinel.ErrNoOtherMember) {
		t.Fatalf("decommission of the only node: %v, want ErrNoOtherMember", err)
	}

	err = node.Set(ctx, &cache.Item{Key: "still-serving", Value: []byte("v")})
	if err != nil {
		t.Fatalf("the node stopped serving after a refused decommission: %v", err)
	}
}

// A hand-over that cannot finish says so and keeps what it could not
// deliver: a key is never released before another node is known to hold
// it. Calling again once the cluster can take the keys finishes the job.
func TestDistDecommission_UndeliveredKeysAreKeptAndReported(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"a", "b"}
	nodes := startSplitCluster(t, net, ids, backend.WithDistReplication(1))

	requireAllSeeAllAlive(t, nodes, ids, "at the start")

	ctx := context.Background()

	writeKeys(ctx, t, nodes["a"], "stuck", 200)

	held := nodes["b"].Count(ctx)
	if held == 0 {
		t.Fatal("the node to decommission holds no key: the test would prove nothing")
	}

	// The only other node cannot be reached.
	net.Isolate("b", "a")

	short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
	result, err := nodes["b"].Decommission(short)

	cancel()

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("decommission with the rest of the cluster unreachable: %v, want the deadline", err)
	}

	if result.HandedOver != 0 || nodes["b"].Count(ctx) != held {
		t.Fatalf("handed over %d keys and holds %d of %d although nobody could take them", result.HandedOver, nodes["b"].Count(ctx), held)
	}

	net.Heal()

	result, err = nodes["b"].Decommission(ctx)
	if err != nil {
		t.Fatalf("decommission after the network healed: %v", err)
	}

	if result.HandedOver != held || nodes["b"].Count(ctx) != 0 {
		t.Fatalf("second attempt handed over %d of %d keys and left %d behind", result.HandedOver, held, nodes["b"].Count(ctx))
	}

	if got := nodes["a"].Count(ctx); got != 200 {
		t.Fatalf("the remaining node holds %d of 200 keys", got)
	}
}
