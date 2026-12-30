package integration

import (
	"context"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/backend"
)

// TestDistRebalanceReplicaDiffThrottle checks the per-tick limit paces
// the node that sends keys to a member that gained them, and reports
// each time it cut a pass short.
//
// The member that gains keys is one the cluster already had: when C
// leaves, A and B become owners of what C held with the other, and the
// one that held a key sends it. A node that joins is not sent anything,
// since it pulls its share itself, so a join does not exercise the limit.
func TestDistRebalanceReplicaDiffThrottle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	addrA := allocatePort(t)
	addrB := allocatePort(t)
	addrC := allocatePort(t)

	// A short rebalance interval and a limit of one key per tick, so that
	// any pass with more than one key to send is cut short.
	opts := []backend.DistMemoryOption{
		backend.WithDistReplication(2),
		backend.WithDistVirtualNodes(16),
		backend.WithDistRebalanceInterval(80 * time.Millisecond),
		backend.WithDistReplicaDiffMaxPerTick(1),
	}

	nodeA := mustDistNode(ctx, t, "A", addrA, []string{addrB, addrC}, opts...)
	nodeB := mustDistNode(ctx, t, "B", addrB, []string{addrA, addrC}, opts...)

	nodeC := mustDistNode(ctx, t, "C", addrC, []string{addrA, addrB}, opts...)
	defer func() { _ = nodeA.Stop(ctx); _ = nodeB.Stop(ctx); _ = nodeC.Stop(ctx) }()

	// Every node holds every key, so whichever of A and B is to send a
	// key after C left has it.
	populateKeysOnAll(ctx, t, 200, nodeA, nodeB, nodeC)

	time.Sleep(250 * time.Millisecond)

	nodeA.RemovePeer(addrC)
	nodeB.RemovePeer(addrC)

	// Poll for the metric instead of sleeping a fixed time: under the
	// race detector and a shuffled order the 80 ms loop can lose enough
	// scheduling that a second of wall clock holds no tick.
	var (
		m, m2    backend.DistMetrics
		deadline = time.Now().Add(5 * time.Second)
	)

	for time.Now().Before(deadline) {
		m = nodeA.Metrics()
		m2 = nodeB.Metrics()

		if (m.RebalanceReplicaDiffThrottle + m2.RebalanceReplicaDiffThrottle) > 0 {
			return
		}

		time.Sleep(50 * time.Millisecond)
	}

	t.Fatalf("expected throttle metric to increment within 5s; A:%+v B:%+v", m, m2)
}
