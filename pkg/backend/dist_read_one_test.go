package backend

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// A read at consistency ONE asks one owner. When the node serving it is
// an owner that has caught up with its peers, that owner is the node
// itself: a miss must not be turned into a round trip to every other
// owner, or the commonest read of a cache becomes its most expensive.
func TestGetOne_ReadyOwnerAnswersAMissItself(t *testing.T) {
	t.Parallel()

	nodes := newLocalTrio(t)
	ctx := context.Background()

	const misses = 200

	for i := range misses {
		if _, found := nodes[0].Get(ctx, "absent-"+string(rune('a'+i%26))); found {
			t.Fatalf("a key that was never written was found")
		}
	}

	if asked := nodes[0].Metrics().ForwardGet; asked != 0 {
		t.Fatalf("%d misses on an owner made %d reads on other owners", misses, asked)
	}

	// A hit is still served, and a write through any node is visible.
	err := nodes[1].Set(ctx, &cache.Item{Key: "present", Value: []byte("v")})
	if err != nil {
		t.Fatalf("set: %v", err)
	}

	if _, found := nodes[0].Get(ctx, "present"); !found {
		t.Fatalf("a replicated key was not found on its owner")
	}
}

// newLocalTrio builds three nodes that all own every key.
func newLocalTrio(t *testing.T, opts ...DistMemoryOption) []*DistMemory {
	t.Helper()

	transport := NewInProcessTransport()
	ids := []string{"one-a", "one-b", "one-c"}
	nodes := make([]*DistMemory, 0, len(ids))

	for _, id := range ids {
		all := append([]DistMemoryOption{WithDistReplication(len(ids))}, opts...)

		nodes = append(nodes, ownViewNode(t, transport, transport, id, ids, all...))
	}

	return nodes
}

// hydratingTransport lets a node join a peer and then fails every
// attempt to pull data from it, so the node stays in its start-up state.
// It serves reads from a fixed item.
type hydratingTransport struct {
	*InProcessTransport

	peer  string
	item  *cache.Item
	reads atomic.Int64
}

func (h *hydratingTransport) Join(_ context.Context, _ string, _ []GossipMember) ([]GossipMember, error) {
	return []GossipMember{{ID: h.peer, Address: h.peer + ":7946", State: "alive", Incarnation: 1}}, nil
}

func (*hydratingTransport) Sync(_ context.Context, _ string, _ *SyncRequest) (*SyncResponse, error) {
	return nil, sentinel.ErrBackendNotFound
}

func (h *hydratingTransport) ForwardGet(_ context.Context, _, key string) (*cache.Item, bool, error) {
	h.reads.Add(1)

	if key != h.item.Key {
		return nil, false, nil
	}

	found := *h.item

	return &found, true, nil
}

// A node that is still pulling its data after a start does not trust its
// own miss: it asks the other owners, which is how it serves keys it has
// not recovered yet.
func TestGetOne_NodeStillCatchingUpAsksItsPeers(t *testing.T) {
	t.Parallel()

	transport := &hydratingTransport{
		InProcessTransport: NewInProcessTransport(),
		peer:               "holder",
		item:               &cache.Item{Key: "not-recovered-yet", Value: []byte("v"), Version: 5, Origin: "holder"},
	}

	bi, err := NewDistMemory(
		context.Background(),
		WithDistNode("starting", "starting:7946"),
		WithDistSeeds([]string{"holder:7946"}),
		WithDistTransport(transport),
		WithDistReplication(2),
		WithDistHydrationTimeout(time.Hour),
	)
	if err != nil {
		t.Fatalf("new node: %v", err)
	}

	dm, ok := bi.(*DistMemory)
	if !ok {
		t.Fatalf("expected *DistMemory, got %T", bi)
	}

	t.Cleanup(func() { _ = dm.Stop(context.Background()) })

	if dm.Ready() {
		t.Fatalf("setup: the node reported ready although it could not pull from its peer")
	}

	item, found := dm.Get(context.Background(), "not-recovered-yet")
	if !found || transport.reads.Load() == 0 {
		t.Fatalf("a node still catching up did not ask its peer: found=%v peer reads=%d", found, transport.reads.Load())
	}

	if value, isBytes := item.Value.([]byte); !isBytes || string(value) != "v" {
		t.Fatalf("got %v from the peer, want the stored bytes", item.Value)
	}
}
