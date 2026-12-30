package client_test

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/client"
)

// framing is how one request body arrived at the server.
type framing struct {
	method           string
	contentLength    int64
	transferEncoding []string
	bodyLen          int
}

// TestWire_BodiesHaveAKnownLength pins how request bodies are framed:
// the client holds the whole body, so it announces its length instead
// of streaming it in chunks.
func TestWire_BodiesHaveAKnownLength(t *testing.T) {
	t.Parallel()

	var (
		mu   sync.Mutex
		seen []framing
	)

	sc := newStubCluster(t, nodeOne)

	sc.nodes[0].onRequest = func(r *http.Request) {
		body, _ := io.ReadAll(r.Body)

		r.Body = io.NopCloser(bytes.NewReader(body))

		mu.Lock()
		defer mu.Unlock()

		seen = append(seen, framing{r.Method, r.ContentLength, r.TransferEncoding, len(body)})
	}

	c := newClient(t, sc.urls())
	ctx := context.Background()
	value := bytes.Repeat([]byte("v"), 70_000)

	err := c.Set(ctx, "k", value, time.Minute)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	_, err = c.BatchSet(ctx, []client.BatchSetItem{{Key: "b", Value: value}})
	if err != nil {
		t.Fatalf("BatchSet: %v", err)
	}

	_, err = c.BatchGet(ctx, []string{"k", "b"})
	if err != nil {
		t.Fatalf("BatchGet: %v", err)
	}

	_, err = c.BatchDelete(ctx, []string{"k", "b"})
	if err != nil {
		t.Fatalf("BatchDelete: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	if len(seen) != 4 {
		t.Fatalf("the server saw %d requests, want 4", len(seen))
	}

	for _, f := range seen {
		if len(f.transferEncoding) != 0 || f.contentLength != int64(f.bodyLen) || f.bodyLen == 0 {
			t.Errorf("%s: Content-Length %d, Transfer-Encoding %v, body of %d bytes; want the length announced and no chunking",
				f.method, f.contentLength, f.transferEncoding, f.bodyLen)
		}
	}
}

// reusedConnectionKiller starts a server that answers the first request
// on each connection and drops the connection as soon as a second one
// begins to arrive: the race a client loses when the server closes a
// keep-alive connection the client is about to reuse.
func reusedConnectionKiller(t *testing.T) string {
	t.Helper()

	var lc net.ListenConfig

	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}

	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			conn, acceptErr := ln.Accept()
			if acceptErr != nil {
				return
			}

			go serveOnceThenDrop(conn)
		}
	}()

	return "http://" + ln.Addr().String()
}

func serveOnceThenDrop(conn net.Conn) {
	defer func() { _ = conn.Close() }()

	reader := bufio.NewReader(conn)

	req, err := http.ReadRequest(reader)
	if err != nil {
		return
	}

	_, _ = io.Copy(io.Discard, req.Body)

	// A batch is answered with a result for its one key: the client
	// refuses a batch answer that does not account for every item.
	answer := "{}"
	if req.URL.Path == routeBatchDelete {
		answer = `{"results":[{"key":"k","deleted":true}]}`
	}

	head := "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: " + strconv.Itoa(len(answer)) + "\r\n\r\n"

	_, err = io.WriteString(conn, head+answer)
	if err != nil {
		return
	}

	// Block until the first byte of a second request, then hang up.
	_, _ = reader.Peek(1)
}

// TestWire_WritesSurviveAStaleKeepAliveConnection pins that a write
// landing on a connection the server has just closed is replayed on a
// fresh one. Sets and deletes are safe to send twice, so losing that
// race must not surface as an error, even with a single endpoint.
func TestWire_WritesSurviveAStaleKeepAliveConnection(t *testing.T) {
	t.Parallel()

	c := newClient(t, []string{reusedConnectionKiller(t)})
	ctx := context.Background()

	// Every call here costs the server one connection, so the round
	// count is kept small.
	const calls = 3

	failures := map[string]int{}

	for range calls {
		if c.Set(ctx, "k", []byte("v"), 0) != nil {
			failures["Set"]++
		}

		if c.Delete(ctx, "k") != nil {
			failures["Delete"]++
		}

		_, getErr := c.Get(ctx, "k")
		if getErr != nil {
			failures["Get"]++
		}

		_, batchErr := c.BatchDelete(ctx, []string{"k"})
		if batchErr != nil {
			failures["BatchDelete"]++
		}
	}

	if len(failures) != 0 {
		t.Errorf("calls that failed on a reused connection the server had closed (of %d each): %v", calls, failures)
	}
}

// TestWire_SendsTheTTLInWholeMilliseconds pins the TTL the server is
// asked for. The wire carries milliseconds, and zero means "never
// expires", so a positive TTL below one millisecond must round up to
// one rather than down to none, the same way on the single-key route
// and in a batch.
func TestWire_SendsTheTTLInWholeMilliseconds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		ttl  time.Duration
		want time.Duration
	}{
		{"no ttl", 0, 0},
		{"negative means no ttl", -time.Second, 0},
		{"one nanosecond", time.Nanosecond, time.Millisecond},
		{"half a millisecond", 500 * time.Microsecond, time.Millisecond},
		{"exactly one millisecond", time.Millisecond, time.Millisecond},
		{"a millisecond and a half", 1500 * time.Microsecond, 2 * time.Millisecond},
		{"five minutes", 5 * time.Minute, 5 * time.Minute},
		{"the longest duration", time.Duration(math.MaxInt64), time.Duration(math.MaxInt64).Truncate(time.Millisecond)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			for command, stored := range storedTTLs(t, tc.ttl) {
				if stored != tc.want {
					t.Errorf("%s: the server stored a TTL of %v for a requested %v, want %v", command, stored, tc.ttl, tc.want)
				}
			}
		})
	}
}

// storedTTLs writes one key with Set and one with BatchSet, both with
// the given TTL, and returns the TTL the server stored for each command.
func storedTTLs(t *testing.T, ttl time.Duration) map[string]time.Duration {
	t.Helper()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()

	err := c.Set(ctx, "single", []byte("v"), ttl)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	results, err := c.BatchSet(ctx, []client.BatchSetItem{{Key: "batched", Value: []byte("v"), TTL: ttl}})
	if err != nil || len(results) != 1 || !results[0].Stored {
		t.Fatalf("BatchSet: %v, %+v", err, results)
	}

	return map[string]time.Duration{"Set": sc.ttl("single"), "BatchSet": sc.ttl("batched")}
}

// TestPool_ConcurrentCallersReuseConnections pins the connection pool
// of a client that owns its transport: callers that overlap must find
// idle connections to reuse instead of dialing for most requests.
//
// The workload is deliberately small. A pool that fails this test opens
// a connection for most requests, and each of those holds an ephemeral
// port for the length of TIME_WAIT after it closes.
func TestPool_ConcurrentCallersReuseConnections(t *testing.T) {
	t.Parallel()

	const (
		workers   = 8
		perWorker = 25
	)

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()

	err := c.Set(ctx, "k", []byte("v"), 0)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	var wg sync.WaitGroup

	for range workers {
		wg.Go(func() {
			for range perWorker {
				_, getErr := c.Get(ctx, "k")
				if getErr != nil {
					t.Errorf("Get: %v", getErr)

					return
				}
			}
		})
	}

	wg.Wait()

	// At most one connection per concurrent caller is ever needed; the
	// slack covers dials that raced a connection being returned.
	if got := sc.nodes[0].conns.Load(); got > 2*workers {
		t.Errorf("%d connections opened for %d requests from %d callers", got, workers*perWorker, workers)
	}
}
