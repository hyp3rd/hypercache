package backend

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// busyTransport counts every call made through it and answers each one
// slowly, so that some call is always in flight.
type busyTransport struct {
	calls atomic.Int64
}

func (b *busyTransport) ForwardSet(ctx context.Context, _ string, _ *cache.Item, _ bool) error {
	return b.call(ctx)
}

func (b *busyTransport) ForwardGet(ctx context.Context, _, _ string) (*cache.Item, bool, error) {
	return nil, false, b.call(ctx)
}

func (b *busyTransport) ForwardRemove(ctx context.Context, _, _ string, _ uint64, _ string, _ bool) error {
	return b.call(ctx)
}

func (b *busyTransport) Health(ctx context.Context, _ string) error { return b.call(ctx) }

func (b *busyTransport) IndirectHealth(ctx context.Context, _, _ string) error { return b.call(ctx) }

func (b *busyTransport) Gossip(ctx context.Context, _ string, _ []GossipMember) ([]GossipMember, error) {
	return nil, b.call(ctx)
}

func (b *busyTransport) Join(ctx context.Context, _ string, _ []GossipMember) ([]GossipMember, error) {
	return nil, b.call(ctx)
}

func (b *busyTransport) Sync(ctx context.Context, _ string, _ *SyncRequest) (*SyncResponse, error) {
	return nil, b.call(ctx)
}

func (b *busyTransport) ListKeys(ctx context.Context, _, _, _ string, _ int) (KeyPage, error) {
	return KeyPage{}, b.call(ctx)
}

func (b *busyTransport) call(ctx context.Context) error {
	b.calls.Add(1)

	select {
	case <-ctx.Done():
	case <-time.After(2 * time.Millisecond):
	}

	return sentinel.ErrBackendNotFound
}

// Stop must not return while a background loop is still running: once it
// has returned, the node makes no further call to its peers.
func TestStop_WaitsForBackgroundLoops(t *testing.T) {
	t.Parallel()

	const tick = 2 * time.Millisecond

	transport := &busyTransport{}

	bi, err := NewDistMemory(
		context.Background(),
		WithDistNode("stopping", "stopping:7946"),
		WithDistSeeds([]string{"peer-1@peer-1:7946", "peer-2@peer-2:7946", "peer-3:7946"}),
		WithDistTransport(transport),
		WithDistReplication(3),
		WithDistHeartbeat(tick, time.Hour, 2*time.Hour),
		WithDistIndirectProbes(2, tick),
		WithDistGossipInterval(tick),
		WithDistMerkleAutoSync(tick),
		WithDistRebalanceInterval(tick),
		WithDistHintTTL(time.Minute),
		WithDistHintReplayInterval(tick),
		WithDistTombstoneSweep(tick),
	)
	if err != nil {
		t.Fatalf("new node: %v", err)
	}

	dm, ok := bi.(*DistMemory)
	if !ok {
		t.Fatalf("expected *DistMemory, got %T", bi)
	}

	// Give every loop something to do: writes that leave hints behind.
	for i := range 50 {
		_ = dm.Set(context.Background(), &cache.Item{Key: "k" + string(rune('a'+i%26)), Value: []byte("v")})
	}

	deadline := time.Now().Add(5 * time.Second)
	for transport.calls.Load() < 200 && time.Now().Before(deadline) {
		time.Sleep(tick)
	}

	if transport.calls.Load() < 200 {
		t.Fatalf("setup: the background loops made only %d calls", transport.calls.Load())
	}

	stopCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err = dm.Stop(stopCtx)
	if err != nil {
		t.Fatalf("stop: %v", err)
	}

	atStop := transport.calls.Load()

	time.Sleep(25 * tick)

	if after := transport.calls.Load(); after != atStop {
		t.Fatalf("%d calls to peers were made after Stop returned", after-atStop)
	}
}

// The deprecated constructor used to lower the write consistency to ONE
// as a side effect of failing to read its configuration.
func TestNewDistMemoryWithConfig_KeepsTheDefaults(t *testing.T) {
	t.Parallel()

	bi, err := NewDistMemoryWithConfig(context.Background(), struct{ Replication int }{Replication: 3})
	if err != nil {
		t.Fatalf("new node: %v", err)
	}

	dm, ok := bi.(*DistMemory)
	if !ok {
		t.Fatalf("expected *DistMemory, got %T", bi)
	}

	t.Cleanup(func() { _ = dm.Stop(context.Background()) })

	if dm.writeConsistency != ConsistencyQuorum {
		t.Fatalf("write consistency: got %s, want the default QUORUM", dm.writeConsistency)
	}

	if dm.readConsistency != ConsistencyOne {
		t.Fatalf("read consistency: got %s, want the default ONE", dm.readConsistency)
	}
}
