package tests

import (
	"context"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// TestSetupInProcessCluster_HandsOutReadyNodes pins what every test
// built on the fixture relies on: the nodes have finished the pull they
// run at start. A node still pulling would restore a key a test has just
// dropped from it, and the test would then wait for a repair that never
// comes.
func TestSetupInProcessCluster_HandsOutReadyNodes(t *testing.T) {
	t.Parallel()

	const (
		rounds = 40
		// settleWindow is far longer than the start-up pull of an empty
		// node takes, so a pull still running would show within it.
		settleWindow = 5 * time.Millisecond
	)

	for round := range rounds {
		dc := SetupInProcessClusterRF(t, 3, 3, backend.WithDistReadConsistency(backend.ConsistencyQuorum))

		for _, node := range dc.Nodes {
			if !node.Ready() {
				t.Fatalf("round %d: node %s was handed out before it was ready", round, node.LocalNodeID())
			}
		}

		const key = "planted-divergence"

		owners := dc.Ring.Lookup(key)
		primary, replica := dc.ByID(owners[0]), dc.ByID(owners[1])

		err := primary.Set(context.Background(), &cache.Item{Key: key, Value: "v"})
		if err != nil {
			t.Fatalf("round %d: set: %v", round, err)
		}

		replica.DebugDropLocal(key)

		// Nothing reconciles in the background here: no periodic
		// anti-entropy is configured and the start-up pull is over. The
		// replica stays without the key until a read repairs it.
		if Eventually(settleWindow, func() bool { return replica.LocalContains(key) }) {
			t.Fatalf("round %d: key dropped from %s came back by itself", round, replica.LocalNodeID())
		}
	}
}
