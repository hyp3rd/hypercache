package tests

import (
	"context"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// TestHTTPFetchMerkle ensures anti-entropy works over the HTTP transport:
// a node pulls what its peer holds and it lacks.
func TestHTTPFetchMerkle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	addr1 := AllocatePort(t)
	addr2 := AllocatePort(t)

	b1 := newHTTPMember(t, "n1", addr1, []string{"n2@" + addr2}, backend.WithDistReplication(2), backend.WithDistHydration(false))
	b2 := newHTTPMember(t, "n2", addr2, []string{"n1@" + addr1}, backend.WithDistReplication(2), backend.WithDistHydration(false))

	// Direct inject on b1 to sidestep replication/forwarding complexity.
	for i := range 5 {
		item := &cache.Item{Key: httpKey(i), Value: []byte("v"), Version: uint64(i + 1), Origin: "n1", LastUpdated: time.Now()}
		b1.DebugInject(item)
	}

	if !waitForHealth(ctx, "http://"+addr1, 10*time.Second) {
		t.Fatal("peer listener did not become ready within deadline")
	}

	syncErr := b2.SyncWith(ctx, "n1")
	if syncErr != nil {
		t.Fatalf("sync: %v", syncErr)
	}

	for i := range 5 {
		item, held := b2.LocalItem(httpKey(i))
		if !held {
			t.Fatalf("missing key %d post-sync", i)
		}

		if value, ok := item.Value.([]byte); !ok || string(value) != "v" {
			t.Fatalf("key %d arrived as %T %v, want the bytes that were stored", i, item.Value, item.Value)
		}
	}

	if pulled := b2.Metrics().MerkleKeysPulled; pulled != 5 {
		t.Fatalf("keys pulled: got %d, want 5", pulled)
	}
}

func httpKey(i int) string {
	return "hkey:" + string(rune('a'+i)) //nolint:gosec // test fixture, i bounded by 5 in caller
}
