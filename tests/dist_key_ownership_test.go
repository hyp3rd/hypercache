package tests

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	fiber "github.com/gofiber/fiber/v3"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// serveOnLoopback serves app on an ephemeral loopback port and returns
// its base URL. A real listener is the point: fiber's in-memory test
// transport never reuses a request context, so it cannot show what
// happens to a string that outlives the request it came from.
func serveOnLoopback(t *testing.T, app *fiber.App) string {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	go func() { _ = app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true}) }()

	t.Cleanup(func() { _ = app.Shutdown() })

	return "http://" + ln.Addr().String()
}

// sendOnOneConnection issues method against each path in turn over a
// single keep-alive connection, so the server reuses one request context
// — and one path buffer — for all of them.
func sendOnOneConnection(t *testing.T, client *http.Client, method, baseURL string, paths []string) {
	t.Helper()

	for _, path := range paths {
		req, err := http.NewRequestWithContext(context.Background(), method, baseURL+path, http.NoBody)
		if err != nil {
			t.Fatalf("new request: %v", err)
		}

		resp, err := client.Do(req)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}

		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("%s %s: status %d", method, path, resp.StatusCode)
		}
	}
}

// TestDistBackendOwnsItsKeys drives the backend from fiber handlers that
// pass the path parameter straight through, the way an HTTP front end
// naturally does. Fiber backs that string with a buffer it reuses for
// the next request, and the backend keeps keys far longer than a
// request: in the store, in queued hints, in tombstones.
//
// Before the backend took its own copy, a hint queued while a replica
// was down was replayed under whatever key a later request had written
// into the buffer — one key's value delivered under another key — and
// tombstones could no longer be found by the key they were written for.
func TestDistBackendOwnsItsKeys(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	dc := SetupInProcessClusterRF(t, 2, 2,
		backend.WithDistWriteConsistency(backend.ConsistencyOne),
		backend.WithDistHintTTL(time.Minute),
		backend.WithDistHintReplayInterval(10*time.Millisecond),
	)
	n1, n2 := dc.Nodes[0], dc.Nodes[1]

	baseURL := serveOnLoopback(t, passThroughApp(ctx, n1))
	client := &http.Client{Timeout: 5 * time.Second}

	t.Cleanup(client.CloseIdleConnections)

	const keys = 40

	names := make([]string, 0, keys)
	paths := make([]string, 0, keys)

	for i := range keys {
		name := fmt.Sprintf("tenant-%04d-session", i)

		names = append(names, name)
		paths = append(paths, "/k/"+name)
	}

	// n2 is down: every write through n1 leaves a hint for it.
	dc.Transport.Unregister(string(n2.LocalNodeID()))
	sendOnOneConnection(t, client, http.MethodPut, baseURL, paths)

	dc.Transport.Register(n2)

	// The replay loop delivers the hints; wait until it has drained them.
	deadline := time.Now().Add(5 * time.Second)
	for n1.Metrics().HintedReplayed < keys && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}

	requireOwnValues(t, dc, names)

	// Deletes: the tombstone must be findable by the key it was written
	// for, or a late delivery of an older write brings the key back.
	stale := make([]*cache.Item, 0, keys)

	for _, name := range names {
		item, _ := n1.LocalItem(name)

		stale = append(stale, item)
	}

	sendOnOneConnection(t, client, http.MethodDelete, baseURL, paths)

	for _, item := range stale {
		err := dc.Transport.ForwardSet(ctx, string(n1.LocalNodeID()), item, false)
		if err != nil {
			t.Fatalf("late delivery of %q: %v", item.Key, err)
		}

		if n1.LocalContains(item.Key) {
			t.Fatalf("a write older than the delete resurrected %q: its tombstone is not stored under its own key", item.Key)
		}
	}
}

// passThroughApp returns a fiber app whose handlers hand the path
// parameter to node without copying it first.
func passThroughApp(ctx context.Context, node *backend.DistMemory) *fiber.App {
	app := fiber.New()

	app.Put("/k/:key", func(c fiber.Ctx) error {
		key := c.Params("key") // deliberately not copied: the backend must not depend on it

		return node.Set(ctx, &cache.Item{Key: key, Value: "value-of-" + strings.Clone(key)})
	})

	app.Delete("/k/:key", func(c fiber.Ctx) error {
		return node.Remove(ctx, c.Params("key"))
	})

	return app
}

// requireOwnValues fails unless every node holds each name locally with
// the value written for that name.
func requireOwnValues(t *testing.T, dc *DistCluster, names []string) {
	t.Helper()

	for _, name := range names {
		for _, node := range dc.Nodes {
			item, ok := node.LocalItem(name)
			if !ok {
				t.Fatalf("node %s does not hold %q", node.LocalNodeID(), name)
			}

			if item.Value != "value-of-"+name {
				t.Fatalf("node %s holds %v under %q: one key's value was stored under another key",
					node.LocalNodeID(), item.Value, name)
			}
		}
	}
}
