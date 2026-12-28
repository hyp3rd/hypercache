package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-json"
	fiber "github.com/gofiber/fiber/v3"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
	"github.com/hyp3rd/hypercache/pkg/httpauth"
)

// The topology route tells a client who is in the cluster, where each
// member's API is, and how keys are placed.
func TestTopologyRoute(t *testing.T) {
	t.Parallel()

	app, _ := newTestNode(t, backend.WithDistAPIURL("http://test-node.example:8080"), backend.WithDistVirtualNodes(32))

	res := doRequest(t, app, http.MethodGet, "/v1/cluster/topology", "", nil)
	if res.status != http.StatusOK {
		t.Fatalf("status %d: %s", res.status, res.body)
	}

	var got topologyResponse

	err := json.Unmarshal([]byte(res.body), &got)
	if err != nil {
		t.Fatalf("decode %q: %v", res.body, err)
	}

	if got.NodeID != testNodeID || got.Replication != 1 || got.VirtualNodes != 32 {
		t.Fatalf("topology header: %+v", got)
	}

	want := topologyMember{ID: testNodeID, APIURL: "http://test-node.example:8080", State: "alive"}
	if len(got.Members) != 1 || got.Members[0] != want {
		t.Fatalf("members: got %+v, want [%+v]", got.Members, want)
	}
}

// Readiness follows the node's life: ready while it serves, not ready
// once it drains. Liveness is unaffected.
func TestReadyzFollowsDrain(t *testing.T) {
	t.Parallel()

	app, hc := newTestNode(t)

	if res := doRequest(t, app, http.MethodGet, "/readyz", "", nil); res.status != http.StatusOK || res.body != "ready" {
		t.Fatalf("a running node: got %d %q, want 200 ready", res.status, res.body)
	}

	err := hc.DistDrain(context.Background())
	if err != nil {
		t.Fatalf("drain: %v", err)
	}

	if res := doRequest(t, app, http.MethodGet, "/readyz", "", nil); res.status != http.StatusServiceUnavailable || res.body != "draining" {
		t.Fatalf("a draining node: got %d %q, want 503 draining", res.status, res.body)
	}

	if res := doRequest(t, app, http.MethodGet, "/healthz", "", nil); res.status != http.StatusOK {
		t.Fatalf("liveness of a draining node: got %d, want 200", res.status)
	}
}

// A draining node refuses a batch write as a whole, with the same status
// and code as a single write, so a client sends the batch elsewhere. It
// used to answer 200 around a list of per-item failures. Reads still
// work.
func TestBatchWritesOnDrainingNode(t *testing.T) {
	t.Parallel()

	app, hc := newTestNode(t)

	if res := doRequest(t, app, http.MethodPut, "/v1/cache/before-drain", "v", nil); res.status != http.StatusOK {
		t.Fatalf("seed: %d %s", res.status, res.body)
	}

	err := hc.DistDrain(context.Background())
	if err != nil {
		t.Fatalf("drain: %v", err)
	}

	writes := map[string]string{
		"/v1/cache/batch/put":    `{"items":[{"key":"a","value":"1"}]}`,
		"/v1/cache/batch/delete": `{"keys":["before-drain"]}`,
	}

	for target, body := range writes {
		res := doRequest(t, app, http.MethodPost, target, body, nil)
		if res.status != http.StatusServiceUnavailable {
			t.Fatalf("%s on a draining node: status %d, want 503 (%s)", target, res.status, res.body)
		}

		var envelope errorResponse

		decodeErr := json.Unmarshal([]byte(res.body), &envelope)
		if decodeErr != nil || envelope.Code != codeDraining {
			t.Fatalf("%s on a draining node: body %q, want code %s", target, res.body, codeDraining)
		}
	}

	res := doRequest(t, app, http.MethodPost, "/v1/cache/batch/get", `{"keys":["before-drain"]}`, nil)
	if res.status != http.StatusOK {
		t.Fatalf("batch read on a draining node: status %d, want 200", res.status)
	}
}

// The peer port carries every read and write between nodes. A node whose
// client API is protected must not start with it open unless the
// operator says so.
func TestSettlePeerAccess(t *testing.T) {
	tests := []struct {
		name      string
		env       map[string]string
		cfg       envConfig
		wantStart bool
	}{
		{name: "no auth at all: open, with a warning", wantStart: true},
		{name: "peer token", cfg: envConfig{DistToken: "peer-secret"}, wantStart: true},
		{name: "peer mutual TLS", cfg: envConfig{DistTLSCert: "c", DistTLSKey: "k", DistTLSCA: "ca"}, wantStart: true},
		{
			name: "policy file for clients, nothing for peers: refuse",
			env:  map[string]string{httpauth.EnvAuthConfig: policyFilePath},
		},
		{name: "OIDC for clients, nothing for peers: refuse", cfg: envConfig{OIDCIssuer: "https://idp.example"}},
		{
			name: "peer TLS without client verification is not authentication: refuse",
			env:  map[string]string{httpauth.EnvAuthConfig: policyFilePath},
			cfg:  envConfig{DistTLSCert: "c", DistTLSKey: "k"},
		},
		{
			name:      "policy file for clients, peers open on purpose",
			env:       map[string]string{httpauth.EnvAuthConfig: policyFilePath},
			cfg:       envConfig{DistAllowInsecure: true},
			wantStart: true,
		},
		{
			name:      "policy file for clients plus a peer token",
			env:       map[string]string{httpauth.EnvAuthConfig: policyFilePath},
			cfg:       envConfig{DistToken: "peer-secret"},
			wantStart: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(httpauth.EnvAuthConfig, "")

			for k, v := range tc.env {
				t.Setenv(k, v)
			}

			if got := settlePeerAccess(tc.cfg, slog.New(slog.DiscardHandler)); got != tc.wantStart {
				t.Fatalf("may start: got %v, want %v", got, tc.wantStart)
			}
		})
	}
}

// The peer token defaults to the single client token, so a deployment
// that sets only HYPERCACHE_AUTH_TOKEN keeps an authenticated peer port,
// and a dedicated peer token takes precedence.
func TestLoadConfig_PeerToken(t *testing.T) {
	t.Setenv(httpauth.EnvAuthConfig, "")
	t.Setenv(httpauth.EnvAuthToken, "client-token")
	t.Setenv("HYPERCACHE_DIST_TOKEN", "")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if cfg.DistToken != "client-token" {
		t.Fatalf("peer token: got %q, want the client token as fallback", cfg.DistToken)
	}

	t.Setenv("HYPERCACHE_DIST_TOKEN", "peer-token")

	cfg, err = loadConfig()
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if cfg.DistToken != "peer-token" {
		t.Fatalf("peer token: got %q, want the dedicated one", cfg.DistToken)
	}
}

// A listen address without a host cannot be dialed by another node, so
// an address that can be is announced in its place, and the client API
// URL follows the same host.
func TestResolveAdvertisedAddresses(t *testing.T) {
	t.Parallel()

	host := hostnameOrDefault()

	tests := []struct {
		name     string
		cfg      envConfig
		wantDist string
		wantAPI  string
	}{
		{
			name:     "wildcard listen addresses",
			cfg:      envConfig{DistAddr: ":7946", APIAddr: ":8080"},
			wantDist: net.JoinHostPort(host, "7946"),
			wantAPI:  "http://" + net.JoinHostPort(host, "8080"),
		},
		{
			name:     "explicit wildcard IP",
			cfg:      envConfig{DistAddr: "0.0.0.0:7946", APIAddr: "0.0.0.0:8080"},
			wantDist: net.JoinHostPort(host, "7946"),
			wantAPI:  "http://" + net.JoinHostPort(host, "8080"),
		},
		{
			name:    "a listen address peers can dial is announced as is",
			cfg:     envConfig{DistAddr: "cache-1.internal:7946", APIAddr: ":8080"},
			wantAPI: "http://cache-1.internal:8080",
		},
		{
			name:    "TLS on the client API",
			cfg:     envConfig{DistAddr: "cache-1.internal:7946", APIAddr: ":8443", APITLSCert: "cert.pem"},
			wantAPI: "https://cache-1.internal:8443",
		},
		{
			name:     "what the operator set wins",
			cfg:      envConfig{DistAddr: ":7946", APIAddr: ":8080", DistAdvertise: "10.0.0.5:7946", APIAdvertise: "https://cache.example/"},
			wantDist: "10.0.0.5:7946",
			wantAPI:  "https://cache.example",
		},
		{
			name:     "the API URL follows an explicit peer address",
			cfg:      envConfig{DistAddr: ":7946", APIAddr: ":8080", DistAdvertise: "10.0.0.5:7946"},
			wantDist: "10.0.0.5:7946",
			wantAPI:  "http://10.0.0.5:8080",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			cfg := tc.cfg
			resolveAdvertisedAddresses(&cfg)

			if cfg.DistAdvertise != tc.wantDist {
				t.Errorf("peer address: got %q, want %q", cfg.DistAdvertise, tc.wantDist)
			}

			if cfg.APIAdvertise != tc.wantAPI {
				t.Errorf("API URL: got %q, want %q", cfg.APIAdvertise, tc.wantAPI)
			}
		})
	}
}

func TestBuildDistTLSConfig(t *testing.T) {
	t.Parallel()

	cert, key := writeTestCertPair(t)

	plain, err := buildDistTLSConfig(envConfig{})
	if err != nil || plain != nil {
		t.Fatalf("no TLS settings: got %v, %v; want no config and no error", plain, err)
	}

	for _, partial := range []envConfig{{DistTLSCert: cert}, {DistTLSKey: key}, {DistTLSCA: cert}} {
		_, err = buildDistTLSConfig(partial)
		if !errors.Is(err, errDistTLSPartial) {
			t.Fatalf("partial settings %+v: got %v, want %v", partial, err, errDistTLSPartial)
		}
	}

	serverOnly, err := buildDistTLSConfig(envConfig{DistTLSCert: cert, DistTLSKey: key})
	if err != nil || len(serverOnly.Certificates) != 1 || serverOnly.ClientCAs != nil {
		t.Fatalf("cert and key: got %+v, %v", serverOnly, err)
	}

	// With a CA the port is mutually authenticated: peers must present a
	// certificate, and the peers this node dials are verified too.
	mutual, err := buildDistTLSConfig(envConfig{DistTLSCert: cert, DistTLSKey: key, DistTLSCA: cert})
	if err != nil {
		t.Fatalf("mutual TLS: %v", err)
	}

	if mutual.ClientCAs == nil || mutual.RootCAs == nil || mutual.ClientAuth.String() != "RequireAndVerifyClientCert" {
		t.Fatalf("mutual TLS config does not verify both ways: %+v", mutual)
	}

	_, err = buildDistTLSConfig(envConfig{DistTLSCert: cert, DistTLSKey: key, DistTLSCA: key})
	if !errors.Is(err, errDistTLSNoPEMInCA) {
		t.Fatalf("a CA file without certificates: got %v, want %v", err, errDistTLSNoPEMInCA)
	}
}

// The remaining lifetime of an item is counted from when it was written.
// A read moves the last-access time; it must not move the deadline the
// API reports.
func TestItemRemainingTTL_CountsFromTheWrite(t *testing.T) {
	t.Parallel()

	written := time.Now().Add(-40 * time.Second)
	item := &cache.Item{Expiration: time.Minute, LastUpdated: written, LastAccess: time.Now()}

	ttlMs, expiresAt := itemRemainingTTL(item)

	if ttlMs < 15_000 || ttlMs > 20_000 {
		t.Fatalf("remaining TTL: got %dms, want about 20s (a minute, written 40s ago)", ttlMs)
	}

	if want := written.Add(time.Minute).UTC().Format(time.RFC3339); expiresAt != want {
		t.Fatalf("expires at: got %s, want %s", expiresAt, want)
	}

	if ttl, at := itemRemainingTTL(&cache.Item{}); ttl != 0 || at != "" {
		t.Fatalf("an item without TTL: got %d, %q", ttl, at)
	}
}

// An address that cannot be bound is a startup failure, not a line in
// the log of a process that keeps running without its API.
func TestRunClientAPI_BindFailureIsAnError(t *testing.T) {
	t.Parallel()

	var listenCfg net.ListenConfig

	taken, err := listenCfg.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy a port: %v", err)
	}

	defer func() { _ = taken.Close() }()

	_, hc := newTestNode(t)

	api, err := runClientAPI(context.Background(), envConfig{APIAddr: taken.Addr().String()}, hc, slog.New(slog.DiscardHandler))
	if err == nil {
		_ = api.Shutdown(context.Background())

		t.Fatalf("binding an address already in use reported no error")
	}
}

// The same holds for the peer port: a node that cannot listen for its
// peers must not come up.
func TestDistNode_BindFailureIsAnError(t *testing.T) {
	t.Parallel()

	var listenCfg net.ListenConfig

	taken, err := listenCfg.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("occupy a port: %v", err)
	}

	defer func() { _ = taken.Close() }()

	_, err = backend.NewDistMemory(context.Background(), backend.WithDistNode("deaf", taken.Addr().String()))
	if err == nil {
		t.Fatalf("a node that could not bind its peer address was constructed anyway")
	}
}

// A listen address that is not host:port is refused at startup.
func TestLoadConfig_RejectsMalformedListenAddresses(t *testing.T) {
	t.Setenv(httpauth.EnvAuthConfig, "")
	t.Setenv(httpauth.EnvAuthToken, "")

	for _, name := range []string{"HYPERCACHE_API_ADDR", "HYPERCACHE_MGMT_ADDR", "HYPERCACHE_DIST_ADDR"} {
		t.Run(name, func(t *testing.T) {
			for _, bad := range []string{"cache-1", "10.0.0.1;7946", "host:"} {
				t.Setenv(name, bad)

				_, err := loadConfig()
				if !errors.Is(err, errBadListenAddress) {
					t.Fatalf("%s=%q: got %v, want %v", name, bad, err, errBadListenAddress)
				}
			}

			t.Setenv(name, ":7000")

			_, err := loadConfig()
			if err != nil {
				t.Fatalf("%s=:7000 was refused: %v", name, err)
			}
		})
	}
}

// HYPERCACHE_CAPACITY bounds what the node holds.
func TestDistOptions_ApplyCapacity(t *testing.T) {
	t.Parallel()

	opts, err := distOptions(envConfig{
		NodeID: "capped", DistAddr: "capped", Replication: 1, Capacity: 50, Heartbeat: time.Second,
	}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("options: %v", err)
	}

	bi, err := backend.NewDistMemory(context.Background(), opts...)
	if err != nil {
		t.Fatalf("new node: %v", err)
	}

	dm, ok := bi.(*backend.DistMemory)
	if !ok {
		t.Fatalf("expected *backend.DistMemory, got %T", bi)
	}

	t.Cleanup(func() { _ = dm.Stop(context.Background()) })

	if got := dm.Capacity(); got != 50 {
		t.Fatalf("capacity: got %d, want 50", got)
	}

	for i := range 500 {
		_ = dm.Set(context.Background(), &cache.Item{Key: "k" + strconv.Itoa(i), Value: []byte("v")})
	}

	if held := dm.Count(context.Background()); held > 50 {
		t.Fatalf("a node with capacity 50 holds %d items", held)
	}
}

// The consistency levels are configurable, and a value that is not a
// level is refused instead of being read as a weaker one.
func TestLoadConfig_ConsistencyLevels(t *testing.T) {
	t.Setenv(httpauth.EnvAuthConfig, "")
	t.Setenv(httpauth.EnvAuthToken, "")
	t.Setenv("HYPERCACHE_READ_CONSISTENCY", "")
	t.Setenv("HYPERCACHE_WRITE_CONSISTENCY", "")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if cfg.ReadConsistency != backend.ConsistencyOne || cfg.WriteConsistency != backend.ConsistencyQuorum {
		t.Fatalf("defaults: read %s write %s, want ONE and QUORUM", cfg.ReadConsistency, cfg.WriteConsistency)
	}

	t.Setenv("HYPERCACHE_READ_CONSISTENCY", " Quorum ")
	t.Setenv("HYPERCACHE_WRITE_CONSISTENCY", "ALL")

	cfg, err = loadConfig()
	if err != nil {
		t.Fatalf("load: %v", err)
	}

	if cfg.ReadConsistency != backend.ConsistencyQuorum || cfg.WriteConsistency != backend.ConsistencyAll {
		t.Fatalf("configured: read %s write %s, want QUORUM and ALL", cfg.ReadConsistency, cfg.WriteConsistency)
	}

	t.Setenv("HYPERCACHE_WRITE_CONSISTENCY", "most")

	_, err = loadConfig()
	if !errors.Is(err, errBadConsistency) {
		t.Fatalf("an unknown level: got %v, want %v", err, errBadConsistency)
	}
}

// A handler that panics answers 500 in the API's error shape and the
// server keeps serving; it used to take the whole node down. Errors the
// framework raises itself use the same shape.
func TestClientApp_SurvivesAPanickingHandler(t *testing.T) {
	t.Parallel()

	app := newClientApp(slog.New(slog.DiscardHandler))

	app.Get("/boom", func(fiber.Ctx) error { panic("handler bug") })
	app.Get("/fine", func(c fiber.Ctx) error { return c.SendString("ok") })

	decode := func(body string) errorResponse {
		t.Helper()

		var envelope errorResponse

		err := json.Unmarshal([]byte(body), &envelope)
		if err != nil {
			t.Fatalf("response %q is not the JSON error shape: %v", body, err)
		}

		return envelope
	}

	res := doRequest(t, app, http.MethodGet, "/boom", "", nil)
	if res.status != http.StatusInternalServerError {
		t.Fatalf("a panicking handler answered %d, want 500", res.status)
	}

	if got := decode(res.body); got.Code != codeInternal || got.Error != "internal error" {
		t.Fatalf("panic response: %+v, want code %s and no detail of the panic", got, codeInternal)
	}

	if res = doRequest(t, app, http.MethodGet, "/fine", "", nil); res.status != http.StatusOK {
		t.Fatalf("the server stopped serving after a panic: %d", res.status)
	}

	// A path the API does not serve is not "key not found".
	res = doRequest(t, app, http.MethodGet, "/v2/nothing-here", "", nil)
	if res.status != http.StatusNotFound || decode(res.body).Code != codeNoRoute {
		t.Fatalf("an unknown route answered %d %s, want 404 with code %s", res.status, res.body, codeNoRoute)
	}
}

// A number or duration that does not parse stops the node at startup,
// and every such mistake is reported at once. It used to be replaced by
// the default without a word.
func TestLoadConfig_RejectsUnusableSettings(t *testing.T) {
	t.Setenv(httpauth.EnvAuthConfig, "")
	t.Setenv(httpauth.EnvAuthToken, "")
	t.Setenv("HYPERCACHE_REPLICATION", "three")
	t.Setenv("HYPERCACHE_HEARTBEAT", "1 second")
	t.Setenv("HYPERCACHE_CAPACITY", "-5")

	_, err := loadConfig()
	if !errors.Is(err, errBadSetting) {
		t.Fatalf("got %v, want %v", err, errBadSetting)
	}

	for _, name := range []string{"HYPERCACHE_REPLICATION", "HYPERCACHE_HEARTBEAT", "HYPERCACHE_CAPACITY"} {
		if !strings.Contains(err.Error(), name) {
			t.Errorf("the error does not name %s: %v", name, err)
		}
	}

	t.Setenv("HYPERCACHE_REPLICATION", " 5 ")
	t.Setenv("HYPERCACHE_HEARTBEAT", "250ms")
	t.Setenv("HYPERCACHE_CAPACITY", "0")

	cfg, err := loadConfig()
	if err != nil {
		t.Fatalf("valid settings were refused: %v", err)
	}

	if cfg.Replication != 5 || cfg.Heartbeat != 250*time.Millisecond || cfg.Capacity != 0 {
		t.Fatalf("parsed settings: replication %d heartbeat %v capacity %d", cfg.Replication, cfg.Heartbeat, cfg.Capacity)
	}
}

// A client that opens a connection to the API and never sends a request
// on it must not hold the node's shutdown: there is nothing of it to
// finish. Load balancers and HTTP clients keep such connections around
// all the time, and without care the listener waits five seconds for
// each from the moment it was accepted.
func TestClientAPI_ShutdownDoesNotWaitForConnectionsThatSentNothing(t *testing.T) {
	t.Parallel()

	_, hc := newTestNode(t)
	addr := freeLoopbackAddr(t)

	api, err := runClientAPI(t.Context(), envConfig{APIAddr: addr, NodeID: testNodeID, AuthPolicy: openPolicy()}, hc, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatalf("start the client API: %v", err)
	}

	var dialer net.Dialer

	silent, err := dialer.DialContext(t.Context(), "tcp", addr)
	if err != nil {
		t.Fatalf("dial the client API: %v", err)
	}

	defer func() { _ = silent.Close() }()

	// Long enough for the listener to have accepted the connection.
	time.Sleep(50 * time.Millisecond)

	start := time.Now()

	err = api.Shutdown(context.Background())
	if err != nil {
		t.Fatalf("shutdown: %v", err)
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("the client API took %v to shut down with one connection open that never sent a request", elapsed)
	}
}
