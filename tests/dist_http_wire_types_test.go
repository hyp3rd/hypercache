package tests

import (
	"context"
	"reflect"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// wireProfile is a struct an application keeps in its cache.
type wireProfile struct {
	Name   string   `json:"name"`
	Visits int64    `json:"visits"`
	Tags   []string `json:"tags"`
}

const (
	// largeVisits has more digits than a float64 holds, so it only
	// survives a decoder that knows it is reading an integer.
	largeVisits = int64(1)<<60 + 1
	// arrivalTimeout bounds the wait for a replicated write to arrive.
	arrivalTimeout = 5 * time.Second
)

// wireTypes returns the serializer a cluster uses to keep its values'
// types, and the values the tests send through it.
func wireTypes(t *testing.T) (backend.Serializer, map[string]any) {
	t.Helper()

	serializer, err := backend.NewNamedTypesJSONSerializer(
		backend.TypeNamed[wireProfile]("profile"),
		backend.TypeNamed[*wireProfile]("profile-pointer"),
		backend.TypeNamed[map[string]int]("counts"),
		backend.TypeNamed[[]string]("labels"),
	)
	if err != nil {
		t.Fatalf("NewNamedTypesJSONSerializer: %v", err)
	}

	values := map[string]any{
		"a-struct":  wireProfile{Name: "ann", Visits: largeVisits, Tags: []string{"a", "b"}},
		"a-pointer": &wireProfile{Name: "bob", Visits: 2},
		"a-map":     map[string]int{"hits": 3, "misses": 1},
		"a-slice":   []string{"x", "y"},
	}

	return serializer, values
}

// requireSameTypedValue fails the test unless got has the type and the
// content of want.
func requireSameTypedValue(t *testing.T, stage, key string, got, want any) {
	t.Helper()

	if reflect.TypeOf(got) != reflect.TypeOf(want) || !reflect.DeepEqual(got, want) {
		t.Fatalf("%s: %s is %T %v, want %T %v", stage, key, got, got, want, want)
	}
}

// TestDistHTTPWireKeepsNamedTypes replicates structs, maps and slices
// between two nodes over HTTP and checks every node holds them as the
// type that was written. Without a serializer that names its types they
// arrive as map[string]any, []any and float64 on the replica and as raw
// JSON on a forwarded read, so a value had a different Go type depending
// on which node answered.
func TestDistHTTPWireKeepsNamedTypes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	serializer, values := wireTypes(t)

	pair := newHTTPPair(t, 2,
		backend.WithDistWriteConsistency(backend.ConsistencyAll),
		backend.WithDistReadConsistency(backend.ConsistencyQuorum),
		backend.WithDistSerializer(serializer),
	)
	a, b := pair.a, pair.b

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

		requireSameTypedValue(t, "after replication", key, replica.Value, want)

		// The replica loses its copy and reads it back from the writer.
		b.DebugDropLocal(key)

		fetched, found := b.Get(ctx, key)
		if !found {
			t.Fatalf("%s: a forwarded read missed", key)
		}

		requireSameTypedValue(t, "a forwarded read", key, fetched.Value, want)
	}
}

// TestDistHTTPWireKeepsNamedTypesThroughAntiEntropy checks the items a
// node pulls from a peer during reconciliation arrive typed as well: they
// travel in a different message than a replicated write.
func TestDistHTTPWireKeepsNamedTypesThroughAntiEntropy(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	serializer, values := wireTypes(t)

	pair := newHTTPPair(t, 2,
		backend.WithDistWriteConsistency(backend.ConsistencyAll),
		backend.WithDistSerializer(serializer),
	)
	a, b := pair.a, pair.b

	for key, value := range values {
		err := a.Set(ctx, &cache.Item{Key: key, Value: value})
		if err != nil {
			t.Fatalf("set %s (%T): %v", key, value, err)
		}

		b.DebugDropLocal(key)
	}

	err := b.SyncWith(ctx, "A")
	if err != nil {
		t.Fatalf("reconciling with the writer: %v", err)
	}

	for key, want := range values {
		replica, held := b.LocalItem(key)
		if !held {
			t.Fatalf("%s: reconciliation did not bring the key back", key)
		}

		requireSameTypedValue(t, "after reconciliation", key, replica.Value, want)
	}
}

// TestDistHTTPWireRefusesTypesItCannotRestore checks a node that is sent
// a serialized value and has no serializer to restore it with does not
// store it. Keeping the bytes as they came would hand its readers a value
// nobody wrote.
func TestDistHTTPWireRefusesTypesItCannotRestore(t *testing.T) {
	t.Parallel()

	serializer, values := wireTypes(t)

	addrA, addrB := AllocatePort(t), AllocatePort(t)

	newNode := func(id, addr, peer string, opts ...backend.DistMemoryOption) *backend.DistMemory {
		nodeOpts := append([]backend.DistMemoryOption{
			backend.WithDistNode(id, addr),
			backend.WithDistSeeds([]string{peer}),
			backend.WithDistReplication(2),
			backend.WithDistWriteConsistency(backend.ConsistencyOne),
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

	a := newNode("A", addrA, "B@"+addrB, backend.WithDistSerializer(serializer))
	b := newNode("B", addrB, "A@"+addrA)
	ctx := context.Background()

	WaitReady(t, a, b)

	// The write succeeds on its own copy, which is all its consistency
	// level asks for; the replica is what this test looks at.
	err := a.Set(ctx, &cache.Item{Key: "a-struct", Value: values["a-struct"]})
	if err != nil {
		t.Fatalf("set at consistency ONE: %v", err)
	}

	err = a.Set(ctx, &cache.Item{Key: "plain", Value: "text"})
	if err != nil {
		t.Fatalf("set of a string: %v", err)
	}

	// The string is replicated in the same way and arrives; once it is
	// there the struct has been sent too.
	if !Eventually(arrivalTimeout, func() bool { return b.LocalContains("plain") }) {
		t.Fatal("the plain value did not reach the replica")
	}

	if held, found := b.LocalItem("a-struct"); found {
		t.Fatalf("the node without a serializer stored %T %v", held.Value, held.Value)
	}
}
