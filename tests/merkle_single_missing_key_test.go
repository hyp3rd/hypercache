package tests

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// TestMerkleSingleMissingKey ensures a single remote-only key is detected and pulled.
func TestMerkleSingleMissingKey(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pair := newMerklePair(t)
	da, db := pair.A, pair.B

	// Inject one key only into A
	it := &cache.Item{Key: "k1", Value: []byte("v1"), Version: 1, Origin: "A", LastUpdated: time.Now()}
	da.DebugInject(it)

	err := db.SyncWith(ctx, string(da.LocalNodeID()))
	if err != nil {
		t.Fatalf("sync single: %v", err)
	}

	got, _ := db.Get(ctx, "k1")

	assert.NotNil(t, got, "expected key pulled")

	if bs, ok := got.Value.([]byte); !ok || string(bs) != "v1" {
		t.Fatalf("unexpected value %v", got.Value)
	}
}
