package tests

import (
	"context"
	"testing"

	"github.com/hyp3rd/hypercache/pkg/backend"
)

// merklePair is two nodes that form one cluster and both own every key,
// which is what anti-entropy works on: the keys two nodes share. Node A
// is "A", node B is "B".
type merklePair struct {
	A, B      *backend.DistMemory
	Transport *backend.InProcessTransport
}

// newMerklePair builds the pair on an in-process transport. Each node is
// seeded with the other and the replication factor is 2, so every key
// belongs to both. Hydration is off: these tests drive every
// reconciliation themselves.
func newMerklePair(t *testing.T) merklePair {
	t.Helper()

	transport := backend.NewInProcessTransport()

	mk := func(id, peer string) *backend.DistMemory {
		bi, err := backend.NewDistMemory(
			context.Background(),
			backend.WithDistNode(id, id+":7946"),
			backend.WithDistSeeds([]string{peer + "@" + peer + ":7946"}),
			backend.WithDistReplication(2),
			backend.WithDistTransport(transport),
			backend.WithDistHydration(false),
		)
		if err != nil {
			t.Fatalf("new merkle node %s: %v", id, err)
		}

		dm, ok := bi.(*backend.DistMemory)
		if !ok {
			t.Fatalf("expected *backend.DistMemory, got %T", bi)
		}

		StopOnCleanup(t, dm)
		transport.Register(dm)

		return dm
	}

	return merklePair{A: mk("A", "B"), B: mk("B", "A"), Transport: transport}
}
