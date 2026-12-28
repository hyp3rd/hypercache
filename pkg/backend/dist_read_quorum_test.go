package backend

import (
	"context"
	"fmt"
	"testing"

	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// A quorum read needs answers from a majority of the owners, and when the
// node serving it is one of them its own answer costs no round trip.
// Asking the owners strictly in ring order made a node that sits last in
// that order fetch from two peers a read it could settle with one.
func TestGetQuorum_AsksTheLocalReplicaFirst(t *testing.T) {
	t.Parallel()

	nodes := newLocalTrio(t, WithDistReadConsistency(ConsistencyQuorum))
	ctx := context.Background()

	const count = 60

	keys := make([]string, 0, count)

	for i := range count {
		key := fmt.Sprintf("local-first-%d", i)

		err := nodes[i%len(nodes)].Set(ctx, &cache.Item{Key: key, Value: []byte("v")})
		if err != nil {
			t.Fatalf("seed %q: %v", key, err)
		}

		keys = append(keys, key)
	}

	for _, node := range nodes {
		before := node.Metrics().ForwardGet

		for _, key := range keys {
			if _, found := node.Get(ctx, key); !found {
				t.Fatalf("node %s: %q was not found", node.LocalNodeID(), key)
			}
		}

		// Three owners, a quorum of two: this node and one other.
		if asked := node.Metrics().ForwardGet - before; asked != count {
			t.Fatalf("node %s: %d quorum reads asked other owners %d times, want one each", node.LocalNodeID(), count, asked)
		}
	}
}

// A node that comes back from a restart has forgotten every write it had
// acknowledged. Until it has pulled its data back it cannot stand for a
// quorum: counted, it lets a read return without reaching any node that
// still holds an acknowledged write.
//
// Each key here was written twice. The second write reached a quorum —
// the node that then restarted, and one other. The third owner still
// holds the first write.
func TestGetQuorum_NodeStillCatchingUpDoesNotVote(t *testing.T) {
	t.Parallel()

	nodes := newLocalTrio(t, WithDistReadConsistency(ConsistencyQuorum))
	ctx := context.Background()
	restarted, current, behind := nodes[0], nodes[1], nodes[2]

	const count = 48

	keys := make([]string, 0, count)

	for i := range count {
		key := fmt.Sprintf("acknowledged-%d", i)

		behind.DebugInject(&cache.Item{Key: key, Value: []byte("first"), Version: 1, Origin: "writer"})
		current.DebugInject(&cache.Item{Key: key, Value: []byte("second"), Version: 2, Origin: "writer"})

		keys = append(keys, key)
	}

	restarted.hydrated.Store(false) // back up, empty, and not caught up yet

	for _, coordinator := range nodes {
		for _, key := range keys {
			item, found := coordinator.Get(ctx, key)
			if !found {
				t.Fatalf("read through %s: %q not found although two ready owners hold it", coordinator.LocalNodeID(), key)
			}

			if value, isBytes := item.Value.([]byte); !isBytes || string(value) != "second" {
				t.Fatalf("read through %s: %q returned %q: the acknowledged write was missed because the restarted node was counted",
					coordinator.LocalNodeID(), key, item.Value)
			}
		}
	}

	if asked := restarted.Metrics().ForwardGet; asked < 2*count {
		t.Fatalf("the restarted node answered %d reads with %d peer reads: it counted itself toward the quorum", count, asked)
	}
}
