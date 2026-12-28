package tests

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/pkg/backend"
)

// TestHyperCacheDistExpirationKeepsLiveItems runs the cache's expiration
// pass on top of the distributed backend. The pass used to ask the
// backend for its expired items, receive every item (the backend ignored
// the filter) and delete them all — cluster-wide, since a delete on the
// distributed backend is replicated. One expired key was enough to empty
// the cache.
func TestHyperCacheDistExpirationKeepsLiveItems(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	cfg, err := hypercache.NewConfig[backend.DistMemory](constants.DistMemoryBackend)
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}

	cfg.DistMemoryOptions = []backend.DistMemoryOption{
		backend.WithDistReplication(1),
		backend.WithDistNode("expiry-node", "local"),
	}

	hc, err := hypercache.New(ctx, hypercache.GetDefaultManager(), cfg)
	if err != nil {
		t.Fatalf("new dist hypercache: %v", err)
	}

	t.Cleanup(func() { _ = hc.Stop(context.Background()) })

	const live = 25

	for i := range live {
		err = hc.Set(ctx, "live-"+strconv.Itoa(i), "value", 0)
		if err != nil {
			t.Fatalf("set live key: %v", err)
		}
	}

	err = hc.Set(ctx, "short-lived", "value", 20*time.Millisecond)
	if err != nil {
		t.Fatalf("set short-lived key: %v", err)
	}

	time.Sleep(60 * time.Millisecond) // let the TTL elapse

	hc.TriggerExpiration()

	// The pass runs asynchronously: wait for it to collect the expired key.
	deadline := time.Now().Add(2 * time.Second)
	for hc.Count(ctx) != live && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// Give a wrong pass time to do damage before asserting.
	time.Sleep(100 * time.Millisecond)

	if got := hc.Count(ctx); got != live {
		t.Fatalf("items after the expiration pass: got %d, want the %d that never expire", got, live)
	}

	for i := range live {
		if _, ok := hc.Get(ctx, "live-"+strconv.Itoa(i)); !ok {
			t.Fatalf("live key %d was removed by the expiration pass", i)
		}
	}

	if _, ok := hc.Get(ctx, "short-lived"); ok {
		t.Fatalf("expired key is still served")
	}
}
