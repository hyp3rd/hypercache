package tests

import (
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// tinyBodyLimit is small enough that any reasonable cache value will
// exceed it — used to trigger fiber's 413 / http.MaxBytesError responses
// in the limit-enforcement tests below.
const tinyBodyLimit = 1024

// TestDistHTTPServer_RejectsOversizedBody verifies the dist HTTP server
// rejects request bodies larger than the configured BodyLimit with HTTP
// 413, instead of buffering an unbounded payload into memory.
func TestDistHTTPServer_RejectsOversizedBody(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	addr := AllocatePort(t)

	bi, err := backend.NewDistMemory(
		ctx,
		backend.WithDistNode("oversized-server", addr),
		backend.WithDistReplication(1),
		backend.WithDistHTTPLimits(backend.DistHTTPLimits{BodyLimit: tinyBodyLimit}),
	)
	if err != nil {
		t.Fatalf("new dist memory: %v", err)
	}

	dm, ok := bi.(*backend.DistMemory)
	if !ok {
		t.Fatalf("expected *backend.DistMemory, got %T", bi)
	}

	StopOnCleanup(t, dm)

	if !waitForHealth(ctx, "http://"+dm.LocalNodeAddr(), 5*time.Second) {
		t.Fatal("dist HTTP server never came up")
	}

	// Build a request body that comfortably exceeds the limit. The literal
	// JSON envelope adds overhead too, so the value alone is several times
	// the cap — fiber should reject it before reading the whole stream.
	oversizedValue := strings.Repeat("x", 4*tinyBodyLimit)
	body := `{"key":"k","value":"` + oversizedValue + `","expiration":0,"version":1,"origin":"t"}`

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+dm.LocalNodeAddr()+"/internal/set", strings.NewReader(body))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")

	client := &http.Client{Timeout: 5 * time.Second}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 Payload Too Large for oversized body, got %d", resp.StatusCode)
	}
}

// gzipped returns plain compressed with gzip.
func gzipped(tb testing.TB, plain string) *bytes.Buffer {
	tb.Helper()

	var compressed bytes.Buffer

	zw := gzip.NewWriter(&compressed)

	_, err := zw.Write([]byte(plain))
	if err != nil {
		tb.Fatalf("compress: %v", err)
	}

	err = zw.Close()
	if err != nil {
		tb.Fatalf("finish compressing: %v", err)
	}

	return &compressed
}

// TestDistHTTPServer_RejectsBodyThatInflatesPastTheLimit sends a write
// that is small on the wire and large once decompressed. The limit on
// request bodies has to hold for what the node ends up holding in memory,
// not only for what crossed the network: otherwise a few kilobytes from a
// peer make a node allocate without bound.
func TestDistHTTPServer_RejectsBodyThatInflatesPastTheLimit(t *testing.T) {
	t.Parallel()

	const (
		bodyLimit    = 64 << 10
		inflatedSize = 8 << 20
		key          = "inflated"
	)

	ctx := context.Background()

	bi, err := backend.NewDistMemory(
		ctx,
		backend.WithDistNode("inflating-server", AllocatePort(t)),
		backend.WithDistReplication(1),
		backend.WithDistHTTPLimits(backend.DistHTTPLimits{BodyLimit: bodyLimit}),
	)
	if err != nil {
		t.Fatalf("new dist memory: %v", err)
	}

	dm, ok := bi.(*backend.DistMemory)
	if !ok {
		t.Fatalf("expected *backend.DistMemory, got %T", bi)
	}

	StopOnCleanup(t, dm)

	if !waitForHealth(ctx, "http://"+dm.LocalNodeAddr(), 5*time.Second) {
		t.Fatal("dist HTTP server never came up")
	}

	// A well-formed write: were it decompressed in full it would be applied.
	plain := `{"key":"` + key + `","value":"` + strings.Repeat("x", inflatedSize) + `","expiration":0,"version":1,"origin":"t"}`

	compressed := gzipped(t, plain)
	if compressed.Len() >= bodyLimit {
		t.Fatalf("the compressed body is %d bytes, not under the %d-byte limit: the test would prove nothing", compressed.Len(), bodyLimit)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+dm.LocalNodeAddr()+"/internal/set", compressed)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Content-Encoding", "gzip")

	client := &http.Client{Timeout: 5 * time.Second}

	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("do request: %v", err)
	}

	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < http.StatusBadRequest || resp.StatusCode >= http.StatusInternalServerError {
		t.Fatalf("a body that inflates to %d bytes under a %d-byte limit was answered %d, want a refusal (4xx)",
			inflatedSize, bodyLimit, resp.StatusCode)
	}

	if _, found := dm.Get(ctx, key); found {
		t.Fatal("the write was applied although its body exceeded the limit once decompressed")
	}
}

// TestDistHTTPClient_RejectsOversizedResponse verifies the dist HTTP
// transport bounds inbound response bodies — a malicious or compromised
// peer cannot OOM the requester via a giant payload.
func TestDistHTTPClient_RejectsOversizedResponse(t *testing.T) {
	t.Parallel()

	// Stub server that always returns a body well past the client cap,
	// regardless of requested path.
	const responseSize = 8 * tinyBodyLimit

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)

		// Write a JSON-shaped response so the decoder doesn't bail on
		// syntax before hitting the byte cap.
		_, _ = w.Write([]byte(`{"keys":["` + strings.Repeat("x", responseSize) + `"]}`))
	}))
	t.Cleanup(srv.Close)

	transport := backend.NewDistHTTPTransportWithLimits(
		backend.DistHTTPLimits{ResponseLimit: tinyBodyLimit},
		func(_ string) (string, bool) { return srv.URL, true },
	)

	_, err := transport.ListKeys(context.Background(), "ignored", "", "", 10)
	if err == nil {
		t.Fatalf("expected ListKeys to fail when response exceeds limit, got nil")
	}

	// http.MaxBytesReader returns *http.MaxBytesError; the transport
	// wraps the decode error so we just check the error chain.

	if _, ok := errors.AsType[*http.MaxBytesError](err); !ok {
		t.Fatalf("expected http.MaxBytesError in error chain, got: %v", err)
	}
}

// TestDistHTTPLimits_DefaultsApply verifies that an option with zero
// fields still produces sane defaults — guards against the partial-override
// contract regressing.
func TestDistHTTPLimits_DefaultsApply(t *testing.T) {
	t.Parallel()

	// Sanity check: end-to-end Set/Get works with no explicit limit option.
	ctx := context.Background()
	addr := AllocatePort(t)

	bi, err := backend.NewDistMemory(
		ctx,
		backend.WithDistNode("default-limits", addr),
		backend.WithDistReplication(1),
	)
	if err != nil {
		t.Fatalf("new dist memory: %v", err)
	}

	dm, ok := bi.(*backend.DistMemory)
	if !ok {
		t.Fatalf("expected *backend.DistMemory, got %T", bi)
	}

	StopOnCleanup(t, dm)

	if !waitForHealth(ctx, "http://"+dm.LocalNodeAddr(), 5*time.Second) {
		t.Fatal("dist HTTP server never came up")
	}

	err = dm.Set(ctx, &cache.Item{Key: "k", Value: "v", Version: 1, Origin: "t", LastUpdated: time.Now()})
	if err != nil {
		t.Fatalf("default-limits Set should succeed: %v", err)
	}
}

// TestDistHTTPServer_StopRespectsCanceledContext verifies the dist HTTP
// server's Stop() returns promptly when the supplied context is already
// canceled, without leaking the shutdown goroutine. Replaces the old
// `go func() { ch <- s.app.Shutdown() }()` wrapper that returned to the
// caller via the ctx-done branch but left the inner goroutine running
// until fiber's Shutdown finished organically.
func TestDistHTTPServer_StopRespectsCanceledContext(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	addr := AllocatePort(t)

	bi, err := backend.NewDistMemory(
		ctx,
		backend.WithDistNode("stop-test", addr),
		backend.WithDistReplication(1),
	)
	if err != nil {
		t.Fatalf("new dist memory: %v", err)
	}

	dm, ok := bi.(*backend.DistMemory)
	if !ok {
		t.Fatalf("expected *backend.DistMemory, got %T", bi)
	}

	if !waitForHealth(ctx, "http://"+dm.LocalNodeAddr(), 5*time.Second) {
		t.Fatal("dist HTTP server never came up")
	}

	// Already-canceled ctx — ShutdownWithContext should return the ctx
	// error immediately without blocking on a graceful drain.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()

	_ = dm.Stop(canceledCtx)

	elapsed := time.Since(start)

	// Allow generous slack for race-detector overhead. The bug case was
	// "Stop blocks waiting for fiber's organic shutdown" — anything under
	// a second indicates ShutdownWithContext honored the ctx.
	if elapsed > time.Second {
		t.Errorf("Stop took %v with already-canceled ctx; expected sub-second exit", elapsed)
	}
}

// TestDistHTTPServer_StopDoesNotWaitForConnectionsThatSentNothing opens a
// connection to a node's peer port and sends nothing on it, which is what
// an HTTP client does when it dials ahead of need and then finds another
// connection free. Such a connection carries no request to finish, so it
// must not hold the node's Stop: the server library alone would wait five
// seconds from the moment the connection was accepted.
func TestDistHTTPServer_StopDoesNotWaitForConnectionsThatSentNothing(t *testing.T) {
	t.Parallel()

	ctx := context.Background()

	bi, err := backend.NewDistMemory(
		ctx,
		backend.WithDistNode("idle-conn", AllocatePort(t)),
		backend.WithDistReplication(1),
	)
	if err != nil {
		t.Fatalf("new dist memory: %v", err)
	}

	dm, ok := bi.(*backend.DistMemory)
	if !ok {
		t.Fatalf("expected *backend.DistMemory, got %T", bi)
	}

	StopOnCleanup(t, dm)

	if !waitForHealth(ctx, "http://"+dm.LocalNodeAddr(), 5*time.Second) {
		t.Fatal("dist HTTP server never came up")
	}

	var dialer net.Dialer

	silent, err := dialer.DialContext(ctx, "tcp", dm.LocalNodeAddr())
	if err != nil {
		t.Fatalf("dial the peer port: %v", err)
	}

	defer func() { _ = silent.Close() }()

	// Long enough for the server to have accepted the connection.
	time.Sleep(50 * time.Millisecond)

	start := time.Now()

	err = dm.Stop(ctx)
	if err != nil {
		t.Fatalf("stop: %v", err)
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Stop took %v with one connection open that never sent a request; it has nothing to wait for", elapsed)
	}
}

// waitForHealth polls a node's /health endpoint until it returns 200 or
// the deadline elapses. Mirrors the merkle-test waitForMerkleEndpoint
// helper but is local to limits tests so they don't pull in unrelated
// dependencies.
func waitForHealth(ctx context.Context, baseURL string, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/health", nil)
		if err != nil {
			return false
		}

		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			_ = resp.Body.Close()

			if resp.StatusCode == http.StatusOK {
				return true
			}
		}

		time.Sleep(50 * time.Millisecond)
	}

	return false
}
