package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/goccy/go-json"

	"github.com/hyp3rd/hypercache/pkg/backend"
	"github.com/hyp3rd/hypercache/pkg/httpauth"
)

// A node that sees fewer members than its minimum cluster size does not
// serve cache data: a write there could diverge from the other side of a
// partition and a read could return what the other side has replaced.
// Every data route says so with a 503 and a code of its own, so a client
// goes to a node that still serves instead of taking a miss for an
// answer. The routes a client needs to find such a node keep working.
func TestClientAPI_NodeBelowItsMinimumClusterSizeSendsCallersElsewhere(t *testing.T) {
	t.Parallel()

	// One node, minimum two: it is below its minimum for as long as it
	// lives.
	app, _ := newTestNode(t, backend.WithDistMinClusterSize(2))

	dataRoutes := []struct{ method, target, body string }{
		{http.MethodPut, "/v1/cache/k", "v"},
		{http.MethodGet, "/v1/cache/k", ""},
		{http.MethodDelete, "/v1/cache/k", ""},
		{http.MethodGet, "/v1/cache/keys", ""},
		{http.MethodPost, "/v1/cache/batch/get", `{"keys":["k"]}`},
		{http.MethodPost, "/v1/cache/batch/put", `{"items":[{"key":"k","value":"v"}]}`},
		{http.MethodPost, "/v1/cache/batch/delete", `{"keys":["k"]}`},
	}

	for _, route := range dataRoutes {
		res := doRequest(t, app, route.method, route.target, route.body, nil)

		var envelope errorResponse

		err := json.Unmarshal([]byte(res.body), &envelope)
		if err != nil {
			t.Fatalf("%s %s below the minimum: body is not the error envelope: %d %q", route.method, route.target, res.status, res.body)
		}

		if res.status != http.StatusServiceUnavailable || envelope.Code != codeClusterTooSmall {
			t.Errorf("%s %s below the minimum: got %d %s, want %d %s",
				route.method, route.target, res.status, envelope.Code, http.StatusServiceUnavailable, codeClusterTooSmall)
		}
	}

	// HEAD has no body to carry the code; the status alone must not read
	// as "no such key".
	if res := doRequest(t, app, http.MethodHead, "/v1/cache/k", "", nil); res.status != http.StatusServiceUnavailable {
		t.Errorf("HEAD below the minimum: got %d, want %d", res.status, http.StatusServiceUnavailable)
	}

	if res := doRequest(t, app, http.MethodGet, "/readyz", "", nil); res.status != http.StatusServiceUnavailable {
		t.Errorf("readiness below the minimum: got %d, want %d so load balancers send traffic elsewhere", res.status, http.StatusServiceUnavailable)
	}

	for _, target := range []string{"/healthz", "/v1/cluster/topology", "/v1/owners/k"} {
		if res := doRequest(t, app, http.MethodGet, target, "", nil); res.status != http.StatusOK {
			t.Errorf("GET %s below the minimum: got %d, want 200: the node is alive and can still say who else is", target, res.status)
		}
	}
}

// A node that meets its minimum, or has none, serves as before.
func TestClientAPI_NodeAtItsMinimumClusterSizeServes(t *testing.T) {
	t.Parallel()

	app, _ := newTestNode(t, backend.WithDistMinClusterSize(1))

	if res := doRequest(t, app, http.MethodPut, "/v1/cache/k", "v", nil); res.status != http.StatusOK {
		t.Fatalf("write on a node that meets its minimum: %d %s", res.status, res.body)
	}

	if res := doRequest(t, app, http.MethodGet, "/v1/cache/k", "", nil); res.status != http.StatusOK || res.body != "v" {
		t.Fatalf("read on a node that meets its minimum: %d %q", res.status, res.body)
	}

	if res := doRequest(t, app, http.MethodGet, "/readyz", "", nil); res.status != http.StatusOK {
		t.Fatalf("readiness on a node that meets its minimum: %d", res.status)
	}
}

// HYPERCACHE_MIN_CLUSTER_SIZE reaches the node, defaults to off, and a
// value that is not a count stops the node instead of being read as off.
func TestLoadConfig_MinClusterSize(t *testing.T) {
	t.Setenv(httpauth.EnvAuthConfig, "")
	t.Setenv(httpauth.EnvAuthToken, "")
	t.Setenv("HYPERCACHE_MIN_CLUSTER_SIZE", "")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if cfg.MinClusterSize != 0 {
		t.Fatalf("default minimum cluster size: got %d, want 0 (off)", cfg.MinClusterSize)
	}

	t.Setenv("HYPERCACHE_MIN_CLUSTER_SIZE", "3")

	cfg, err = loadConfig()
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if cfg.MinClusterSize != 3 {
		t.Fatalf("configured minimum cluster size: got %d, want 3", cfg.MinClusterSize)
	}

	cfg.NodeID, cfg.DistAddr, cfg.Heartbeat = "alone", "alone", time.Second

	opts, err := distOptions(cfg, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("options: %v", err)
	}

	bi, err := backend.NewDistMemory(t.Context(), opts...)
	if err != nil {
		t.Fatalf("new node: %v", err)
	}

	dm, ok := bi.(*backend.DistMemory)
	if !ok {
		t.Fatalf("expected *backend.DistMemory, got %T", bi)
	}

	t.Cleanup(func() { _ = dm.Stop(context.Background()) })

	if !dm.ClusterTooSmall() {
		t.Fatal("a node on its own with a minimum cluster size of 3 does not consider its cluster too small")
	}

	t.Setenv("HYPERCACHE_MIN_CLUSTER_SIZE", "most")

	_, err = loadConfig()
	if !errors.Is(err, errBadSetting) {
		t.Fatalf("a minimum that is not a count: got %v, want %v", err, errBadSetting)
	}
}
