package tests

import (
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	"github.com/hyp3rd/hypercache/pkg/backend"
)

// waitForAllAlive polls the membership view until every node reports alive
// or the deadline expires. Used by heartbeat-liveness tests to ensure the
// initial probe round has completed before the test starts perturbing the
// cluster.
func waitForAllAlive(membership *cluster.Membership, expected int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		alive := 0

		for _, n := range membership.List() {
			if n.State == cluster.NodeAlive {
				alive++
			}
		}

		if alive == expected {
			return true
		}

		time.Sleep(20 * time.Millisecond)
	}

	return false
}

// nodeRemovalResult captures the outcome of waitForNodeRemoval — using a
// struct instead of two bool returns avoids the revive `confusing-results`
// lint while keeping the call site readable at the expense of one more
// type definition.
type nodeDeathResult struct {
	SawSuspect bool
	Dead       bool
}

// waitForNodeDeath waits for target to pass through suspect and end up
// dead. A dead member stays listed, outside the ring, until it is reaped;
// one already reaped counts as dead too.
func waitForNodeDeath(membership *cluster.Membership, target cluster.NodeID, timeout time.Duration) nodeDeathResult {
	var result nodeDeathResult

	deadline := time.Now().Add(timeout)

	for time.Now().Before(deadline) {
		node, known := membership.Get(target)

		if known && node.State == cluster.NodeSuspect {
			result.SawSuspect = true
		}

		if result.SawSuspect && (!known || node.State == cluster.NodeDead) {
			result.Dead = true

			return result
		}

		time.Sleep(10 * time.Millisecond)
	}

	return result
}

func waitForNodesDeadMetric(b *backend.DistMemory, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if b.Metrics().NodesDead > 0 {
			return true
		}

		time.Sleep(10 * time.Millisecond)
	}

	return false
}

// assertHeartbeatLiveness verifies the post-condition of a heartbeat removal
// scenario: removed node is gone from membership, alive node is still
// present and alive, and the heartbeat metrics reflect the activity.
func assertHeartbeatLiveness(t *testing.T, membership *cluster.Membership, dead, stillAlive cluster.NodeID, m backend.DistMetrics) {
	t.Helper()

	if node, known := membership.Get(dead); known && node.State != cluster.NodeDead {
		t.Fatalf("node %s should be dead, state=%s", dead, node.State)
	}

	if membership.Ring().Nodes() != 2 {
		t.Fatalf("a dead node must leave the ring; ring has %d nodes", membership.Ring().Nodes())
	}

	alive, known := membership.Get(stillAlive)
	if !known {
		t.Fatalf("alive node %s missing", stillAlive)
	}

	if alive.State != cluster.NodeAlive {
		t.Fatalf("alive node %s not alive: %s", stillAlive, alive.State)
	}

	if m.HeartbeatFailure == 0 {
		t.Errorf("expected heartbeat failures > 0")
	}

	if m.HeartbeatSuccess == 0 {
		t.Errorf("expected heartbeat successes > 0")
	}

	if m.NodesDead == 0 {
		t.Errorf("expected nodes dead metric > 0")
	}

	if m.NodesRemoved != 0 {
		t.Errorf("a member still listed as dead was counted as removed %d times", m.NodesRemoved)
	}

	if m.MembersDead != 1 {
		t.Errorf("expected the dead member to be counted, got MembersDead=%d", m.MembersDead)
	}
}

func TestDistMemoryHeartbeatLiveness(t *testing.T) { //nolint:paralleltest // mutates shared transport
	// Intervals chosen so the test tolerates the 3-5x slowdown imposed by
	// the race detector. Previous values (interval=30ms, dead=120ms) were
	// tight enough that a delayed heartbeat tick could push *alive* nodes
	// past deadAfter under -race, removing them from membership.
	const interval = 80 * time.Millisecond

	suspectAfter := 4 * interval // 320ms
	deadAfter := 8 * interval    // 640ms

	ring := cluster.NewRing(cluster.WithReplication(1))
	membership := cluster.NewMembership(ring)
	transport := backend.NewInProcessTransport()

	b1 := newDistPeerNode(
		t, membership, transport, "n1",
		backend.WithDistHeartbeat(interval, suspectAfter, deadAfter),
	)
	b2 := newDistPeerNode(t, membership, transport, "n2")
	b3 := newDistPeerNode(t, membership, transport, "n3")

	if !waitForAllAlive(membership, 3, 2*time.Second) {
		t.Fatalf("nodes never reached alive state within 2s")
	}

	target := b2.LocalNodeID()
	transport.Unregister(string(target))

	// 4*deadAfter (= 2560ms) gives the heartbeat goroutine slack under
	// -race -shuffle -count=10. Earlier 2*deadAfter (1280ms) was tight
	// enough that goroutine scheduling latency could miss the deadline
	// even when the probe logic was working correctly.
	res := waitForNodeDeath(membership, target, 4*deadAfter)
	if !res.SawSuspect {
		t.Fatalf("node2 never became suspect")
	}

	if !res.Dead {
		t.Fatalf("node2 not declared dead within 4*deadAfter")
	}

	// Bridge the preemption window between the membership transition
	// and the heartbeat goroutine counting it. Without this poll the
	// metric assertion below races and reports 0.
	if !waitForNodesDeadMetric(b1, 500*time.Millisecond) {
		t.Fatalf("nodes-dead metric never reached >0 after membership transition")
	}

	assertHeartbeatLiveness(t, membership, target, b3.LocalNodeID(), b1.Metrics())
}
