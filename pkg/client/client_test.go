package client_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/client"
)

// lockedBuffer is a log sink that background goroutines may write to
// while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// bytes.Buffer.Write always returns a nil error.
	n, _ := b.buf.Write(p)

	return n, nil
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()

	return b.buf.String()
}

// debugLogger returns a logger that records every level into buf.
func debugLogger(buf *lockedBuffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
}

// TestClient_SetGetDelete pins the round trip against handlers that
// answer like the real ones: a PUT and a DELETE both return 200 with a
// JSON body, a GET returns the raw bytes.
func TestClient_SetGetDelete(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()

	err := c.Set(ctx, "k1", []byte("hello"), time.Minute)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	got, err := c.Get(ctx, "k1")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if string(got) != "hello" {
		t.Errorf("Get: got %q, want %q", got, "hello")
	}

	err = c.Delete(ctx, "k1")
	if err != nil {
		t.Fatalf("Delete: %v", err)
	}

	_, err = c.Get(ctx, "k1")
	if !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("Get after delete: want ErrNotFound, got %v", err)
	}

	// Deleting a key that is not there is still a success: the server
	// answers 200 either way.
	err = c.Delete(ctx, "k1")
	if err != nil {
		t.Fatalf("Delete of a missing key: %v", err)
	}
}

// TestClient_EmptyValue pins that an empty value round-trips as an
// empty, present value rather than a miss.
func TestClient_EmptyValue(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()

	err := c.Set(ctx, "empty", nil, 0)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	got, err := c.Get(ctx, "empty")
	if err != nil {
		t.Fatalf("Get: %v", err)
	}

	if len(got) != 0 {
		t.Errorf("Get: got %q, want an empty value", got)
	}
}

// TestClient_GetItem verifies the JSON-envelope path returns the full
// Item, with the base64 value decoded back to raw bytes.
func TestClient_GetItem(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()

	err := c.Set(ctx, "k1", []byte("binary\x00data"), 0)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	item, err := c.GetItem(ctx, "k1")
	if err != nil {
		t.Fatalf("GetItem: %v", err)
	}

	if string(item.Value) != "binary\x00data" {
		t.Errorf("Value: got %q, want %q", item.Value, "binary\x00data")
	}

	if item.Key != "k1" || item.Node != nodeOne || item.Version != 1 {
		t.Errorf("envelope: got key=%q node=%q version=%d", item.Key, item.Node, item.Version)
	}

	if !slices.Equal(item.Owners, []string{nodeOne}) {
		t.Errorf("Owners: got %v, want [node-1]", item.Owners)
	}

	_, err = c.GetItem(ctx, "absent")
	if !errors.Is(err, client.ErrNotFound) {
		t.Errorf("GetItem of a missing key: want ErrNotFound, got %v", err)
	}
}

// TestClient_KeysAreEscapedInThePath pins that a key travels intact
// through the path segment: the server percent-decodes it, so a key
// with reserved characters must reach the store unchanged.
func TestClient_KeysAreEscapedInThePath(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()

	keys := []string{"a/b", "with space", "q?x=1", "100%", "user@example.com", "café/naïve", "a+b&c=d#e"}

	for _, key := range keys {
		err := c.Set(ctx, key, []byte("v:"+key), 0)
		if err != nil {
			t.Fatalf("Set(%q): %v", key, err)
		}

		stored, ok := sc.value(key)
		if !ok || string(stored) != "v:"+key {
			t.Errorf("store[%q] = %q, %v; the key did not reach the server intact", key, stored, ok)
		}

		got, err := c.Get(ctx, key)
		if err != nil || string(got) != "v:"+key {
			t.Errorf("Get(%q) = %q, %v", key, got, err)
		}

		err = c.Delete(ctx, key)
		if err != nil {
			t.Errorf("Delete(%q): %v", key, err)
		}
	}
}

// TestClient_KeysWithoutARouteAreRejectedBeforeSending pins that a call
// no endpoint could serve fails locally. An empty key names no route,
// the server resolves "." and ".." as path segments, and "keys" is the
// listing route, whose GET would hand back a key listing as if it were
// the value. The single-key routes cannot carry them; the batch routes
// can.
func TestClient_KeysWithoutARouteAreRejectedBeforeSending(t *testing.T) {
	t.Parallel()

	for _, key := range []string{"", ".", "..", "keys"} {
		sc := newStubCluster(t, nodeOne, "node-2")
		c := newClient(t, sc.urls())
		ctx := context.Background()

		_, getErr := c.Get(ctx, key)
		_, itemErr := c.GetItem(ctx, key)

		calls := map[string]error{
			"Set":     c.Set(ctx, key, []byte("v"), 0),
			"Get":     getErr,
			"GetItem": itemErr,
			"Delete":  c.Delete(ctx, key),
		}

		for name, err := range calls {
			if !errors.Is(err, client.ErrBadRequest) || errors.Is(err, client.ErrAllEndpointsFailed) {
				t.Errorf("%s(%q): want ErrBadRequest without asking the endpoints, got %v", name, key, err)
			}
		}

		for _, node := range sc.nodes {
			if got := len(node.requests()); got != 0 {
				t.Errorf("%s received %d requests for single-key calls on %q, want 0", node.id, got, key)
			}
		}
	}
}

// TestClient_DotKeysWorkInBatches pins the way around for the two keys
// the single-key routes cannot carry.
func TestClient_DotKeysWorkInBatches(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()

	puts, err := c.BatchSet(ctx, []client.BatchSetItem{{Key: ".", Value: []byte("dot")}, {Key: "..", Value: []byte("dots")}})
	if err != nil || len(puts) != 2 || !puts[0].Stored || !puts[1].Stored {
		t.Fatalf("BatchSet: %v, %+v", err, puts)
	}

	gets, err := c.BatchGet(ctx, []string{".", ".."})
	if err != nil || len(gets) != 2 || !gets[0].Found || string(gets[1].Item.Value) != "dots" {
		t.Fatalf("BatchGet: %v, %+v", err, gets)
	}
}

// TestClient_Identity pins the /v1/me round-trip including the
// capabilities field.
func TestClient_Identity(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())

	id, err := c.Identity(context.Background())
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}

	if id.ID != "stub-identity" {
		t.Errorf("ID: got %q, want stub-identity", id.ID)
	}

	if !id.HasCapability("cache.read") {
		t.Errorf("HasCapability(cache.read) = false; want true (caps=%v)", id.Capabilities)
	}

	if id.HasCapability("cache.admin") {
		t.Errorf("HasCapability(cache.admin) = true; want false (caps=%v)", id.Capabilities)
	}
}

// TestClient_Can pins the three answers of the capability probe: held,
// not held (a successful probe, not an error), and an unknown
// capability, which the server rejects as a bad request.
func TestClient_Can(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()

	allowed, err := c.Can(ctx, "cache.write")
	if err != nil || !allowed {
		t.Errorf("Can(cache.write) = %v, %v; want true, nil", allowed, err)
	}

	allowed, err = c.Can(ctx, "cache.admin")
	if err != nil || allowed {
		t.Errorf("Can(cache.admin) = %v, %v; want false, nil", allowed, err)
	}

	_, err = c.Can(ctx, "cache.reaad")
	if !errors.Is(err, client.ErrBadRequest) {
		t.Errorf("Can(unknown): want ErrBadRequest, got %v", err)
	}
}

// TestClient_New_EmptySeeds pins that a seed list with nothing in it
// fails at construction.
func TestClient_New_EmptySeeds(t *testing.T) {
	t.Parallel()

	_, err := client.New(nil)
	if !errors.Is(err, client.ErrNoEndpoints) {
		t.Errorf("New(nil): want ErrNoEndpoints, got %v", err)
	}

	_, err = client.New([]string{"", "  "})
	if !errors.Is(err, client.ErrNoEndpoints) {
		t.Errorf("New(blank seeds): want ErrNoEndpoints, got %v", err)
	}
}

// TestClient_New_OptionErrors pins each option's input validation.
func TestClient_New_OptionErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opt  client.Option
	}{
		{"bearer empty", client.WithBearerAuth("")},
		{"bearer with a line break", client.WithBearerAuth("tok\r\nX-Injected: 1")},
		{"basic empty user", client.WithBasicAuth("", "pass")},
		{"basic empty pass", client.WithBasicAuth("user", "")},
		{"refresh too fast", client.WithTopologyRefresh(time.Millisecond)},
		{"http client nil", client.WithHTTPClient(nil)},
		{"negative retries", client.WithRetry(-1, time.Second)},
		{"negative retry backoff", client.WithRetry(2, -time.Millisecond)},
		{"negative retry backoff without retries", client.WithRetry(0, -time.Millisecond)},
		{"retry backoff too short", client.WithRetry(2, time.Microsecond)},
		{"retries without a backoff", client.WithRetry(2, 0)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c, err := client.New([]string{offlineSeed}, tc.opt)
			if err == nil {
				_ = c.Close()

				t.Errorf("%s: want error, got nil", tc.name)
			}
		})
	}
}

// TestClient_New_RetryOptionsThatAreAccepted pins the other side of the
// retry option's validation: retries can be switched off without naming
// a backoff, and a backoff above the cap is taken, not refused.
func TestClient_New_RetryOptionsThatAreAccepted(t *testing.T) {
	t.Parallel()

	options := map[string]client.Option{
		"disabled":               client.WithRetry(0, 0),
		"disabled, backoff set":  client.WithRetry(0, time.Second),
		"the shortest backoff":   client.WithRetry(1, time.Millisecond),
		"a backoff past the cap": client.WithRetry(3, time.Minute),
	}

	for name, opt := range options {
		c, err := client.New([]string{offlineSeed}, opt)
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		_ = c.Close()
	}
}

// TestClient_New_RejectsMalformedSeeds pins that a seed the client
// could never dial is refused at construction instead of failing every
// later call as "all endpoints failed".
func TestClient_New_RejectsMalformedSeeds(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		seed string
	}{
		{"host and port without a scheme", "cache-0:8080"},
		{"localhost without a scheme", "localhost:8080"},
		{"bare host", "cache-0"},
		{"unsupported scheme", "ftp://cache-0:8080"},
		{"scheme without a host", "https://"},
		{"port without a host", "http://:8080"},
		{"query string", "http://cache-0:8080/?x=1"},
		{"fragment", "http://cache-0:8080/#frag"},
		{"invalid port", "http://cache-0:80:80"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c, err := client.New([]string{"http://cache-ok.invalid:8080", tc.seed})
			if err == nil {
				_ = c.Close()

				t.Fatalf("New accepted the seed %q", tc.seed)
			}

			if errors.Is(err, client.ErrNoEndpoints) {
				t.Errorf("a malformed seed must be reported as such, got %v", err)
			}
		})
	}
}

// TestClient_New_NormalizesSeeds pins what a well-formed seed becomes:
// surrounding space and trailing slashes go, a path prefix stays, and
// a repeated seed is kept once.
func TestClient_New_NormalizesSeeds(t *testing.T) {
	t.Parallel()

	c := newClient(t, []string{
		"  http://cache-0.invalid:8080/  ",
		"HTTPS://cache-1.invalid",
		"http://[::1]:8080",
		"https://gw.invalid/hypercache/",
		"http://cache-0.invalid:8080",
		"",
	})

	want := []string{
		"http://cache-0.invalid:8080",
		"https://cache-1.invalid",
		"http://[::1]:8080",
		"https://gw.invalid/hypercache",
	}

	if got := c.Endpoints(); !slices.Equal(got, want) {
		t.Errorf("Endpoints() = %v, want %v", got, want)
	}
}

// TestClient_SeedPathPrefix pins that a seed may carry a path prefix,
// as it does behind a path-routing gateway.
func TestClient_SeedPathPrefix(t *testing.T) {
	t.Parallel()

	var paths []string

	var mu sync.Mutex

	srv := handlerServer(t, func(w http.ResponseWriter, r *http.Request) {
		path := r.Method + " " + r.URL.Path

		mu.Lock()

		paths = append(paths, path)

		mu.Unlock()

		writeJSON(w, http.StatusOK, map[string]any{jsonKey: "k", jsonStored: true})
	})

	c := newClient(t, []string{srv.URL + "/gateway/cache/"})

	err := c.Set(context.Background(), "k", []byte("v"), 0)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()

	if !slices.Equal(paths, []string{"PUT /gateway/cache/v1/cache/k"}) {
		t.Errorf("request paths = %v, want the prefix kept in front of the route", paths)
	}
}

// TestClient_SeedCredentialsAuthenticateThatSeed pins that userinfo in
// a seed URL still authenticates requests to that seed.
func TestClient_SeedCredentialsAuthenticateThatSeed(t *testing.T) {
	t.Parallel()

	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("svc-user:seed-pass"))

	var seen atomic.Pointer[string]

	srv := handlerServer(t, func(w http.ResponseWriter, r *http.Request) {
		header := r.Header.Get("Authorization")
		seen.Store(&header)

		writeJSON(w, http.StatusOK, map[string]any{"id": "svc-user"})
	})

	seed := strings.Replace(srv.URL, "http://", "http://svc-user:seed-pass@", 1)
	c := newClient(t, []string{seed})

	_, err := c.Identity(context.Background())
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}

	if got := seen.Load(); got == nil || *got != want {
		t.Errorf("Authorization = %v, want the seed's credentials as Basic auth", got)
	}
}

// TestClient_SeedCredentialsStayOutOfErrorsAndLogs pins that
// credentials embedded in a seed URL never appear in anything the
// client formats: errors, log lines, or the endpoint list.
func TestClient_SeedCredentialsStayOutOfErrorsAndLogs(t *testing.T) {
	t.Parallel()

	const (
		seedUser   = "svc-user"
		seedSecret = "seed-pass-do-not-print"
	)

	logs := &lockedBuffer{}
	seed := strings.Replace(refusedURL(), "http://", "http://"+seedUser+":"+seedSecret+"@", 1)
	c := newClient(t, []string{seed}, client.WithLogger(debugLogger(logs)))

	_, err := c.Get(context.Background(), "k")
	if err == nil {
		t.Fatal("Get against a closed port succeeded")
	}

	outputs := map[string]string{
		"error":     err.Error(),
		"log":       logs.String(),
		"Endpoints": strings.Join(c.Endpoints(), " "),
	}

	for where, text := range outputs {
		if strings.Contains(text, seedSecret) {
			t.Errorf("the seed's password appears in the %s: %s", where, text)
		}

		if strings.Contains(text, seedUser) {
			t.Errorf("the seed's username appears in the %s: %s", where, text)
		}
	}

	_, err = client.New([]string{"http://" + seedUser + ":" + seedSecret + "@cache-0.invalid:80:80"})
	if err == nil || strings.Contains(err.Error(), seedSecret) || strings.Contains(err.Error(), seedUser) {
		t.Errorf("New on a malformed seed with credentials: got %v, want an error without them", err)
	}
}
