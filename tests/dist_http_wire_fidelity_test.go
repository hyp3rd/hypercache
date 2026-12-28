package tests

import (
	"bytes"
	"context"
	"errors"
	"math"
	"reflect"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// httpNodePair is two nodes that replicate to each other over HTTP.
type httpNodePair struct {
	a, b *backend.DistMemory
}

// newHTTPPair starts two nodes that replicate to each other over the
// real HTTP transport, and returns once both are ready: a node still
// catching up after its start does not answer for a consistency level,
// so a test that read at once would be measuring the pair's first
// milliseconds. Seeds carry node IDs, so both nodes build the same ring.
func newHTTPPair(t *testing.T, replication int, opts ...backend.DistMemoryOption) httpNodePair {
	t.Helper()

	addrA, addrB := AllocatePort(t), AllocatePort(t)

	newNode := func(id, addr, peer string) *backend.DistMemory {
		nodeOpts := append([]backend.DistMemoryOption{
			backend.WithDistNode(id, addr),
			backend.WithDistSeeds([]string{peer}),
			backend.WithDistReplication(replication),
		}, opts...)

		bi, err := backend.NewDistMemory(context.Background(), nodeOpts...)
		if err != nil {
			t.Fatalf("new node %s: %v", id, err)
		}

		node, ok := bi.(*backend.DistMemory)
		if !ok {
			t.Fatalf("node %s: unexpected backend type %T", id, bi)
		}

		StopOnCleanup(t, node)

		return node
	}

	pair := httpNodePair{a: newNode("A", addrA, "B@"+addrB), b: newNode("B", addrB, "A@"+addrA)}

	WaitReady(t, pair.a, pair.b)

	return pair
}

// TestDistHTTPWireKeepsValueTypeAndExpiry replicates items between two
// processes' worth of nodes over HTTP and checks what arrives.
//
// The wire used to be JSON over the storage struct: a []byte value
// became a base64 string on the replica and raw JSON on a forwarded
// read, the TTL was sent in nanoseconds and read back as milliseconds
// (a 3-hour TTL overflowed into "never expires"), and every hop
// restarted the TTL from the moment of arrival.
func TestDistHTTPWireKeepsValueTypeAndExpiry(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	// Quorum reads, so that a read on a node that lost its copy asks the
	// other owner over the wire.
	pair := newHTTPPair(t, 2,
		backend.WithDistWriteConsistency(backend.ConsistencyAll),
		backend.WithDistReadConsistency(backend.ConsistencyQuorum),
	)
	a, b := pair.a, pair.b

	const (
		ttl     = 3 * time.Hour
		binKey  = "wire-bytes"
		textKey = "wire-text"
	)

	payload := []byte{0x00, 0xff, 'h', 'i', 0x80}
	want := &cache.Item{Key: binKey, Value: payload, Expiration: ttl}

	err := a.Set(ctx, want)
	if err != nil {
		t.Fatalf("set bytes over HTTP replication: %v", err)
	}

	err = a.Set(ctx, &cache.Item{Key: textKey, Value: "dGVzdA=="}) // text that happens to look like base64
	if err != nil {
		t.Fatalf("set text over HTTP replication: %v", err)
	}

	requireSameCopyOverWire(t, "after replication", a, b, want)

	if text, ok := b.LocalItem(textKey); !ok || text.Value != "dGVzdA==" {
		t.Fatalf("replica holds %v for the text value, want the string unchanged", text)
	}

	// A forwarded read: B lost its copy and fetches it back from A.
	time.Sleep(20 * time.Millisecond) // let the clock move, so a restarted TTL would show

	b.DebugDropLocal(binKey)

	fetched, ok := b.Get(ctx, binKey)
	if !ok {
		t.Fatalf("forwarded read missed")
	}

	if got, isBytes := fetched.Value.([]byte); !isBytes || !bytes.Equal(got, payload) {
		t.Fatalf("forwarded read returned %T %v, want the []byte that was written", fetched.Value, fetched.Value)
	}

	requireSameCopyOverWire(t, "after a forwarded read re-planted the key", a, b, want)
}

// requireSameCopyOverWire fails unless replica holds the same []byte
// value, TTL, expiry instant and write stamp for want.Key as writer does.
func requireSameCopyOverWire(t *testing.T, stage string, writer, replica *backend.DistMemory, want *cache.Item) {
	t.Helper()

	onWriter, okWriter := writer.LocalItem(want.Key)
	onReplica, okReplica := replica.LocalItem(want.Key)

	if !okWriter || !okReplica {
		t.Fatalf("%s: key held by writer=%v replica=%v, want both", stage, okWriter, okReplica)
	}

	payload, wantsBytes := want.Value.([]byte)
	if !wantsBytes {
		t.Fatalf("%s: the reference item must carry a []byte value, got %T", stage, want.Value)
	}

	got, isBytes := onReplica.Value.([]byte)
	if !isBytes || !bytes.Equal(got, payload) {
		t.Fatalf("%s: replica holds %T %v, want the []byte that was written", stage, onReplica.Value, onReplica.Value)
	}

	if onReplica.Expiration != want.Expiration {
		t.Fatalf("%s: replica TTL is %v, want %v", stage, onReplica.Expiration, want.Expiration)
	}

	writerDeadline := onWriter.LastUpdated.Add(onWriter.Expiration)
	replicaDeadline := onReplica.LastUpdated.Add(onReplica.Expiration)

	if drift := writerDeadline.Sub(replicaDeadline).Abs(); drift > 5*time.Millisecond {
		t.Fatalf("%s: replicas expire %v apart; the deadline must travel with the item", stage, drift)
	}

	if onWriter.Version != onReplica.Version || onWriter.Origin != onReplica.Origin {
		t.Fatalf("%s: write stamp differs across the wire: writer=(%d,%s) replica=(%d,%s)",
			stage, onWriter.Version, onWriter.Origin, onReplica.Version, onReplica.Origin)
	}
}

// TestDistHTTPWireCarriesDeletesAndExpiry checks a delete crosses the
// wire with its version (so a later write still wins) and that a replica
// stops serving an item when the writer's deadline passes.
func TestDistHTTPWireCarriesDeletesAndExpiry(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pair := newHTTPPair(t, 2, backend.WithDistWriteConsistency(backend.ConsistencyAll))
	a, b := pair.a, pair.b

	const key = "wire-delete"

	err := a.Set(ctx, &cache.Item{Key: key, Value: "v1"})
	if err != nil {
		t.Fatalf("set: %v", err)
	}

	err = b.Remove(ctx, key)
	if err != nil {
		t.Fatalf("remove through the other node: %v", err)
	}

	if a.LocalContains(key) || b.LocalContains(key) {
		t.Fatalf("key still held after a replicated delete: A=%v B=%v", a.LocalContains(key), b.LocalContains(key))
	}

	err = a.Set(ctx, &cache.Item{Key: key, Value: "v2"})
	if err != nil {
		t.Fatalf("re-create after delete: %v", err)
	}

	if got, ok := b.LocalItem(key); !ok || got.Value != "v2" {
		t.Fatalf("replica holds %v after re-creating a deleted key, want v2", got)
	}

	const ttl = 200 * time.Millisecond

	err = a.Set(ctx, &cache.Item{Key: "wire-ttl", Value: "short", Expiration: ttl})
	if err != nil {
		t.Fatalf("set with ttl: %v", err)
	}

	if !b.LocalContains("wire-ttl") {
		t.Fatalf("replica did not receive the item with a TTL")
	}

	time.Sleep(ttl + 50*time.Millisecond)

	if _, ok := b.LocalItem("wire-ttl"); ok {
		t.Fatalf("replica still holds the item after the writer's deadline")
	}
}

// TestDistHTTPWireRefusesNonOwnerWrites checks a node that does not own
// a key says so over HTTP, instead of answering 200 for a write it
// discarded — which the sender used to count as an acknowledgement.
func TestDistHTTPWireRefusesNonOwnerWrites(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pair := newHTTPPair(t, 1) // RF=1: every key has exactly one owner
	a, b := pair.a, pair.b

	addrOf := map[string]string{"A": a.LocalNodeAddr(), "B": b.LocalNodeAddr()}

	transport := backend.NewDistHTTPTransport(2*time.Second, func(nodeID string) (string, bool) {
		addr, ok := addrOf[nodeID]

		return "http://" + addr, ok
	})

	var key string

	for i := range 1000 {
		candidate := "owned-by-b-" + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26))
		if b.IsOwner(candidate) && !a.IsOwner(candidate) {
			key = candidate

			break
		}
	}

	if key == "" {
		t.Fatalf("no key owned by B only")
	}

	item := &cache.Item{Key: key, Value: "v", Version: 1, Origin: "test"}

	err := transport.ForwardSet(ctx, "A", item, false)
	if !errors.Is(err, sentinel.ErrNotOwner) {
		t.Fatalf("write to a non-owner over HTTP: got %v, want ErrNotOwner", err)
	}

	err = transport.ForwardRemove(ctx, "A", key, 2, "test", false)
	if !errors.Is(err, sentinel.ErrNotOwner) {
		t.Fatalf("delete to a non-owner over HTTP: got %v, want ErrNotOwner", err)
	}

	err = transport.ForwardSet(ctx, "B", item, false)
	if err != nil {
		t.Fatalf("write to the owner over HTTP: %v", err)
	}

	if a.LocalContains(key) || !b.LocalContains(key) {
		t.Fatalf("after the writes: A holds=%v (want false), B holds=%v (want true)", a.LocalContains(key), b.LocalContains(key))
	}
}

// TestDistHTTPWireKeepsScalarTypes writes numbers and booleans through
// one node and expects the other to hold them as the Go types they were
// written as, with their exact values, both as a replica and when it has
// to fetch them back with a forwarded read. A number used to arrive as a
// float64, which fails the type assertion of the code that stored an
// int, and an integer past 2^53 arrived as a different number.
func TestDistHTTPWireKeepsScalarTypes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pair := newHTTPPair(t, 2,
		backend.WithDistWriteConsistency(backend.ConsistencyAll),
		backend.WithDistReadConsistency(backend.ConsistencyQuorum),
	)
	a, b := pair.a, pair.b

	values := map[string]any{
		"an-int":       int(-42),
		"a-large-int":  int64(1<<53 + 1),
		"a-uint64":     uint64(math.MaxUint64),
		"a-small-uint": uint8(200),
		"a-float":      float64(2.5),
		"a-float32":    float32(0.1),
		"a-bool":       true,
	}

	for key, value := range values {
		err := a.Set(ctx, &cache.Item{Key: key, Value: value})
		if err != nil {
			t.Fatalf("set %s (%T): %v", key, value, err)
		}
	}

	for key, want := range values {
		replica, held := b.LocalItem(key)
		if !held {
			t.Fatalf("%s: the replica does not hold the key", key)
		}

		if !reflect.DeepEqual(replica.Value, want) {
			t.Fatalf("%s: the replica holds %T %v, want %T %v", key, replica.Value, replica.Value, want, want)
		}

		// The replica loses its copy and reads it back from the writer.
		b.DebugDropLocal(key)

		fetched, found := b.Get(ctx, key)
		if !found {
			t.Fatalf("%s: a forwarded read missed", key)
		}

		if !reflect.DeepEqual(fetched.Value, want) {
			t.Fatalf("%s: a forwarded read returned %T %v, want %T %v", key, fetched.Value, fetched.Value, want, want)
		}
	}
}
