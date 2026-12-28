package tests

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// testRepairItemValue is the placeholder payload these read-repair
// fixtures store. Extracted so the package-level goconst rule has
// one shared symbol instead of the literal repeating across the
// readrepair tests in this directory.
const testRepairItemValue = "val"

// TestDistReadRepair_BatchDispatchesViaQueue is the end-to-end
// integration smoke for WithDistReadRepairBatch. It mirrors
// TestDistMemoryReadRepair's shape (write, drop the key on one
// replica, read at quorum) but uses the batched path —
// proving the queue → flusher → ForwardSet chain actually heals
// the replica without the Get path doing the wire call inline.
//
// Polls for completion within a deadline rather than asserting
// synchronously: the batched path is async by design, so the
// "replica healed" condition is observable only AFTER the flush
// window. The poll cadence + deadline are loose enough to absorb
// CI scheduling jitter; the assertion is "convergence happens",
// not "convergence within an exact wall-clock budget".
func TestDistReadRepair_BatchDispatchesViaQueue(t *testing.T) {
	t.Parallel()

	// 3 nodes / RF=3 / ConsistencyQuorum: the read takes two answers,
	// compares them, and sends the newer state to the owner that is
	// behind — through the queue when batching is on. A read at ONE
	// takes a single answer and compares nothing, so the queue would
	// never see an enqueue under the default.
	dc := SetupInProcessClusterRF(
		t, 3, 3,
		backend.WithDistReadConsistency(backend.ConsistencyQuorum),
		backend.WithDistReadRepairBatch(50*time.Millisecond, 16),
	)

	const key = "rr-batch-key"

	owners := dc.Ring.Lookup(key)
	if len(owners) < 3 {
		t.Fatalf("expected 3 owners with RF=3 setup, got %d", len(owners))
	}

	// A quorum read on three owners takes two answers: the reader's own,
	// then the first other owner in ring order. That is the replica to
	// drop the key from, so the read is sure to find it behind.
	dropped := dc.ByID(owners[0])
	writer := dc.ByID(owners[1])
	reader := dc.ByID(owners[2])

	err := writer.Set(context.Background(), &cache.Item{Key: key, Value: testRepairItemValue})
	if err != nil {
		t.Fatalf("set: %v", err)
	}

	dropped.DebugDropLocal(key)

	if dropped.LocalContains(key) {
		t.Fatalf("dropped node still has key after drop")
	}

	// Get from another owner. The reader holds the key and the replica
	// it asks does not, so a repair for that replica goes into the
	// queue — the flush window heals it.
	if _, ok := reader.Get(context.Background(), key); !ok {
		t.Fatalf("get returned not-found")
	}

	// Poll for replica healing — bounded to 2s so a genuine
	// failure surfaces as a test fail, not a hang.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if dropped.LocalContains(key) && reader.Metrics().ReadRepairBatched > 0 {
			break
		}

		time.Sleep(10 * time.Millisecond)
	}

	if !dropped.LocalContains(key) {
		t.Errorf("dropped node did not heal within deadline (batched flush should have fired)")
	}

	if got := reader.Metrics().ReadRepairBatched; got == 0 {
		t.Errorf("ReadRepairBatched: got 0, want > 0 (queue flush didn't dispatch)")
	}
}

// TestDistReadRepair_BatchCoalescesParallelReads pins the
// amortisation win: many concurrent Gets of the same stale key
// produce ONE repair through the queue, not N. The coalescer
// keys on (peer, key) and drops same-version duplicates;
// ReadRepairCoalesced bumps for each collapsed duplicate.
//
// The flush interval is longer than the test, so nothing leaves the
// queue while the reads pile in: every read finds the replica behind,
// every read asks for the same repair, and the counts are exact rather
// than a matter of where a flush tick happened to fall. Stop's drain
// then sends what is left.
func TestDistReadRepair_BatchCoalescesParallelReads(t *testing.T) {
	t.Parallel()

	// Same 3/3/Quorum shape as BatchDispatchesViaQueue — see that
	// test for the reasoning.
	dc := SetupInProcessClusterRF(
		t, 3, 3,
		backend.WithDistReadConsistency(backend.ConsistencyQuorum),
		backend.WithDistReadRepairBatch(time.Hour, 64), // the ticker won't fire during the test
	)

	const (
		key            = "rr-coalesce-key"
		concurrentGets = 10
	)

	owners := dc.Ring.Lookup(key)
	if len(owners) < 3 {
		t.Fatalf("expected 3 owners")
	}

	// A quorum read on three owners takes two answers: the reader's own,
	// then the first other owner in ring order. That is the replica to
	// drop the key from, so the read is sure to find it behind.
	dropped := dc.ByID(owners[0])
	writer := dc.ByID(owners[1])
	reader := dc.ByID(owners[2])

	err := writer.Set(context.Background(), &cache.Item{Key: key, Value: testRepairItemValue})
	if err != nil {
		t.Fatalf("set: %v", err)
	}

	dropped.DebugDropLocal(key)

	// Drive N concurrent Gets from `reader`. Each one compares its own
	// copy with the replica that lost its copy, finds the replica
	// behind and enqueues a repair for (dropped, key). The first
	// enqueue is kept; every later one is a duplicate of it.
	var readers sync.WaitGroup

	for range concurrentGets {
		readers.Go(func() {
			_, _ = reader.Get(context.Background(), key)
		})
	}

	readers.Wait()

	if got := reader.Metrics().ReadRepairCoalesced; got != concurrentGets-1 {
		t.Errorf("ReadRepairCoalesced: got %d, want %d (every read after the first asks for a repair already queued)",
			got, concurrentGets-1)
	}

	if got := reader.Metrics().ReadRepairBatched; got != 0 {
		t.Errorf("ReadRepairBatched before any flush: got %d, want 0", got)
	}

	// Stop drains the queue: the one surviving repair goes out.
	err = reader.Stop(context.Background())
	if err != nil {
		t.Fatalf("stop reader: %v", err)
	}

	if got := reader.Metrics().ReadRepairBatched; got != 1 {
		t.Errorf("ReadRepairBatched: got %d, want 1 (%d reads of one stale key are one repair on the wire)",
			got, concurrentGets)
	}

	if !dropped.LocalContains(key) {
		t.Errorf("the replica that lost its copy was not repaired")
	}
}

// TestDistReadRepair_StopDrainsBatchedQueue pins that a clean
// Stop() drains in-flight repairs before returning. Without the
// drain, queued repairs would be lost on shutdown.
//
// Uses a long flush interval so the only path that fires the
// final flush is Stop's drain — if the drain is missing or
// broken, the assertion fails because the replica never heals.
func TestDistReadRepair_StopDrainsBatchedQueue(t *testing.T) {
	t.Parallel()

	// 3/3/Quorum so the read can hit quorum with one node's local
	// copy dropped (see BatchDispatchesViaQueue for the full
	// reasoning). Long flush interval so the only path that fires
	// the final flush is Stop's drain.
	dc := SetupInProcessClusterRF(
		t, 3, 3,
		backend.WithDistReadConsistency(backend.ConsistencyQuorum),
		backend.WithDistReadRepairBatch(10*time.Second, 64), // ticker won't fire during the test
	)

	const key = "rr-drain-key"

	owners := dc.Ring.Lookup(key)
	if len(owners) < 3 {
		t.Fatalf("expected 3 owners")
	}

	// A quorum read on three owners takes two answers: the reader's own,
	// then the first other owner in ring order. That is the replica to
	// drop the key from, so the read is sure to find it behind.
	dropped := dc.ByID(owners[0])
	writer := dc.ByID(owners[1])
	reader := dc.ByID(owners[2])

	err := writer.Set(context.Background(), &cache.Item{Key: key, Value: testRepairItemValue})
	if err != nil {
		t.Fatalf("set: %v", err)
	}

	dropped.DebugDropLocal(key)

	// Triggers enqueue on `reader`; the ticker won't fire for 10s.
	if _, ok := reader.Get(context.Background(), key); !ok {
		t.Fatalf("get returned not-found")
	}

	// Pre-Stop: the repair is queued but not yet dispatched.
	if dropped.LocalContains(key) {
		t.Logf("dropped node already healed before Stop (size-threshold flush?); test still valid")
	}

	// Stop must drain the queue before returning. The queue lives on
	// `reader` (the node that did the Get), so Stop is called there.
	_ = reader.Stop(context.Background())

	// Post-Stop: the dropped node should have the key (the drain
	// dispatched the queued ForwardSet).
	if !dropped.LocalContains(key) {
		t.Errorf("dropped node did not heal after Stop drain — queue drain is missing or broken")
	}
}
