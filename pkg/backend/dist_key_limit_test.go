package backend

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// A key over the limit is refused where it would enter the cluster. It
// used to be stored — a write travels in a request body — and could then
// neither be read through another node nor deleted on its replicas,
// because reads and deletes carry the key in the request line.
func TestDistMemory_RefusesKeysOverTheLimit(t *testing.T) {
	t.Parallel()

	nodes := newLocalTrio(t, WithDistReadConsistency(ConsistencyQuorum))
	ctx := context.Background()
	tooLong := strings.Repeat("k", MaxDistKeyBytes+1)

	err := nodes[0].Set(ctx, &cache.Item{Key: tooLong, Value: []byte("v")})
	if !errors.Is(err, sentinel.ErrKeyTooLong) {
		t.Fatalf("set of a %d-byte key: %v, want ErrKeyTooLong", len(tooLong), err)
	}

	for _, node := range nodes {
		if node.LocalContains(tooLong) {
			t.Fatalf("node %s stored the key that was refused", node.LocalNodeID())
		}
	}

	if _, found := nodes[1].Get(ctx, tooLong); found {
		t.Fatalf("a key that cannot be stored was found")
	}

	err = nodes[1].Remove(ctx, tooLong)
	if err != nil {
		t.Fatalf("remove of a key that cannot exist: %v", err)
	}

	metrics := nodes[1].Metrics()
	if metrics.ForwardGet != 0 || metrics.ForwardRemove != 0 || metrics.TombstonesActive != 0 {
		t.Fatalf("a key over the limit reached the peers: reads=%d removes=%d tombstones=%d",
			metrics.ForwardGet, metrics.ForwardRemove, metrics.TombstonesActive)
	}

	// A key at the limit is an ordinary key.
	atLimit := strings.Repeat("k", MaxDistKeyBytes)

	err = nodes[0].Set(ctx, &cache.Item{Key: atLimit, Value: []byte("v")})
	if err != nil {
		t.Fatalf("set of a key at the limit: %v", err)
	}

	if _, found := nodes[2].Get(ctx, atLimit); !found {
		t.Fatalf("a key at the limit was not found through another node")
	}
}

// The error of a failed peer call must not carry the key. net/http
// reports a failed request with its full URL, and reads and deletes have
// the key in theirs: a cache key is often a session or user identifier,
// and errors end up in logs and traces.
func TestDistHTTPTransport_ErrorsDoNotCarryTheKey(t *testing.T) {
	t.Parallel()

	const cacheKey = "session-9f8a7c6d-do-not-log"

	// Nothing listens on port 1.
	transport := NewDistHTTPTransport(2*time.Second, func(string) (string, bool) { return "http://127.0.0.1:1", true })
	ctx := context.Background()

	_, _, getErr := transport.ForwardGet(ctx, "peer", cacheKey)
	removeErr := transport.ForwardRemove(ctx, "peer", cacheKey, 7, "origin", false)

	for name, err := range map[string]error{"ForwardGet": getErr, "ForwardRemove": removeErr} {
		if err == nil {
			t.Fatalf("%s to a closed port succeeded", name)
		}

		if strings.Contains(err.Error(), cacheKey) {
			t.Fatalf("%s: the error carries the key: %v", name, err)
		}

		if !strings.Contains(err.Error(), "127.0.0.1:1") {
			t.Fatalf("%s: the error no longer says which peer failed: %v", name, err)
		}
	}
}
