package tests

import (
	"context"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-json"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/pkg/backend"
)

// assertEndpointHasField fetches baseURL+path as JSON and asserts the
// response contains `field`. If the response carries an error label
// (constants.ErrorLabel), the test fatals with its value — this surfaces
// 404/500 from a misconfigured backend instead of the misleading "missing
// field" assertion.
func assertEndpointHasField(t *testing.T, url, field string) {
	t.Helper()

	body := getJSON(t, url)
	if _, ok := body[field]; ok {
		return
	}

	if e, hasErr := body[constants.ErrorLabel]; hasErr {
		t.Fatalf("%s returned error: %v", url, e)
	}

	t.Errorf("%s missing %s field", url, field)
}

// TestManagementHTTPDistMemory validates management endpoints for the experimental DistMemory backend.
func TestManagementHTTPDistMemory(t *testing.T) { //nolint:paralleltest // mgmt server bound to fixed port
	cfg, err := hypercache.NewConfig[backend.DistMemory](constants.DistMemoryBackend)
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}

	cfg.HyperCacheOptions = append(
		cfg.HyperCacheOptions,
		hypercache.WithManagementHTTP[backend.DistMemory]("127.0.0.1:0"),
	)
	cfg.DistMemoryOptions = []backend.DistMemoryOption{
		backend.WithDistReplication(1),
		backend.WithDistVirtualNodes(32),
		backend.WithDistNode("test-node", "local"),
	}

	hc, err := hypercache.New(context.Background(), hypercache.GetDefaultManager(), cfg)
	if err != nil {
		t.Fatalf("new dist hypercache: %v", err)
	}

	defer func() { _ = hc.Stop(context.Background()) }()

	baseURL := waitForMgmt(t, hc)

	err = hc.Set(context.Background(), "alpha", "value", 0)
	if err != nil {
		t.Fatalf("set alpha: %v", err)
	}

	configBody := getJSON(t, baseURL+"/config")
	if _, ok := configBody["replication"]; !ok {
		t.Errorf("/config missing replication")
	}

	if vnp, ok := configBody["virtualNodesPerNode"]; !ok || vnp == nil {
		t.Errorf("/config missing virtualNodesPerNode")
	}

	assertEndpointHasField(t, baseURL+"/dist/metrics", "ForwardGet")
	assertEndpointHasField(t, baseURL+"/dist/owners?key=alpha", "owners")
	assertEndpointHasField(t, baseURL+"/cluster/members", "members")
	assertEndpointHasField(t, baseURL+"/cluster/ring", "vnodes")
}

// waitForMgmt waits until management HTTP server is bound and responsive.
func waitForMgmt(t *testing.T, hc *hypercache.HyperCache[backend.DistMemory]) string {
	t.Helper()

	deadline := time.Now().Add(2 * time.Second)

	var addr string

	for time.Now().Before(deadline) {
		addr = hc.ManagementHTTPAddress()
		if addr != "" {
			resp, err := http.Get("http://" + addr + "/health") //nolint:noctx
			if err == nil && resp.StatusCode == http.StatusOK {
				_ = resp.Body.Close()

				return "http://" + addr
			}

			if resp != nil {
				_ = resp.Body.Close()
			}
		}

		time.Sleep(50 * time.Millisecond)
	}

	if addr == "" {
		t.Fatalf("management http did not start")
	}

	return "http://" + addr
}

func getJSON(t *testing.T, url string) map[string]any {
	t.Helper()

	resp, err := http.Get(url) //nolint:noctx,gosec
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}

	defer func() { _ = resp.Body.Close() }()

	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}

	m := map[string]any{}

	_ = json.Unmarshal(b, &m)

	return m
}

// newMgmtDistNode starts a distributed cache with a management server,
// replicating over the real peer transport.
func newMgmtDistNode(t *testing.T, id, addr string, seeds []string) *hypercache.HyperCache[backend.DistMemory] {
	t.Helper()

	cfg, err := hypercache.NewConfig[backend.DistMemory](constants.DistMemoryBackend)
	if err != nil {
		t.Fatalf("NewConfig: %v", err)
	}

	cfg.HyperCacheOptions = append(
		cfg.HyperCacheOptions,
		hypercache.WithManagementHTTP[backend.DistMemory]("127.0.0.1:0"),
	)
	cfg.DistMemoryOptions = []backend.DistMemoryOption{
		backend.WithDistNode(id, addr),
		backend.WithDistSeeds(seeds),
		backend.WithDistReplication(1),
	}

	hc, err := hypercache.New(context.Background(), hypercache.GetDefaultManager(), cfg)
	if err != nil {
		t.Fatalf("node %s: %v", id, err)
	}

	t.Cleanup(func() { _ = hc.Stop(context.Background()) })

	return hc
}

// postDecommission asks the node behind a management address to leave
// the cluster and returns the status and the decoded JSON body.
func postDecommission(t *testing.T, mgmtURL string) (int, map[string]any) {
	t.Helper()

	status, raw := postJSON(t, mgmtURL+"/cluster/decommission", map[string]any{})

	body := map[string]any{}

	_ = json.Unmarshal(raw, &body)

	return status, body
}

// An operator takes a node out of the cluster through its management
// port. The call returns once the node has handed its keys over, and
// says how many; the other node holds them all afterwards.
func TestManagementHTTP_DecommissionHandsTheNodesKeysOver(t *testing.T) {
	t.Parallel()

	addrA, addrB := AllocatePort(t), AllocatePort(t)

	stayer := newMgmtDistNode(t, "mgmt-stayer", addrA, []string{"mgmt-leaver@" + addrB})
	leaver := newMgmtDistNode(t, "mgmt-leaver", addrB, []string{"mgmt-stayer@" + addrA})

	joined := Eventually(settleTimeout, func() bool {
		topology, ok := leaver.ClusterTopology()

		return ok && len(topology.Members) == 2 && leaver.DistReady() && stayer.DistReady()
	})
	if !joined {
		t.Fatal("the two nodes did not form a cluster")
	}

	ctx := context.Background()

	const keys = 200

	for i := range keys {
		err := stayer.Set(ctx, "handed-"+strconv.Itoa(i), "v", 0)
		if err != nil {
			t.Fatalf("set %d: %v", i, err)
		}
	}

	held := leaver.Count(ctx)
	if held == 0 {
		t.Fatal("the node to decommission holds no key: the test would prove nothing")
	}

	status, body := postDecommission(t, waitForMgmt(t, leaver))
	if status != http.StatusOK {
		t.Fatalf("decommission: status %d, body %v", status, body)
	}

	if handed, isNumber := body["handed_over"].(float64); !isNumber || int(handed) != held {
		t.Fatalf("decommission reported %v keys handed over, the node held %d: %v", body["handed_over"], held, body)
	}

	if got := stayer.Count(ctx); got != keys {
		t.Fatalf("the remaining node holds %d of %d keys", got, keys)
	}

	if left := leaver.Count(ctx); left != 0 {
		t.Fatalf("the decommissioned node still holds %d keys", left)
	}
}

// A node with nobody to hand its data to refuses to be decommissioned,
// and says why, with a status an operator's script can tell from success.
func TestManagementHTTP_DecommissionOfTheOnlyNodeIsRefused(t *testing.T) {
	t.Parallel()

	only := newMgmtDistNode(t, "mgmt-only", AllocatePort(t), nil)

	status, body := postDecommission(t, waitForMgmt(t, only))
	if status != http.StatusConflict {
		t.Fatalf("decommission of the only node: status %d, want %d (%v)", status, http.StatusConflict, body)
	}

	if _, hasError := body[constants.ErrorLabel]; !hasError {
		t.Fatalf("the refusal does not say why: %v", body)
	}

	err := only.Set(context.Background(), "still-serving", "v", 0)
	if err != nil {
		t.Fatalf("the node stopped serving after a refused decommission: %v", err)
	}
}

// An operator clears the cache through one node's management port. The
// cache is the cluster's: the other node has dropped its items too when
// the call answers, and they do not come back.
func TestManagementHTTP_ClearEmptiesTheCluster(t *testing.T) {
	t.Parallel()

	addrA, addrB := AllocatePort(t), AllocatePort(t)

	first := newMgmtDistNode(t, "clear-first", addrA, []string{"clear-second@" + addrB})
	second := newMgmtDistNode(t, "clear-second", addrB, []string{"clear-first@" + addrA})

	joined := Eventually(settleTimeout, func() bool {
		topology, ok := first.ClusterTopology()

		return ok && len(topology.Members) == 2 && first.DistReady() && second.DistReady()
	})
	if !joined {
		t.Fatal("the two nodes did not form a cluster")
	}

	ctx := context.Background()

	for i := range 100 {
		err := first.Set(ctx, "to-clear-"+strconv.Itoa(i), "v", 0)
		if err != nil {
			t.Fatalf("set %d: %v", i, err)
		}
	}

	if first.Count(ctx) == 0 || second.Count(ctx) == 0 {
		t.Fatalf("the nodes hold %d and %d items before the clear: the test would prove nothing", first.Count(ctx), second.Count(ctx))
	}

	status, _ := postJSON(t, waitForMgmt(t, first)+"/clear", map[string]any{})
	if status != http.StatusOK {
		t.Fatalf("clear: status %d", status)
	}

	if first.Count(ctx) != 0 || second.Count(ctx) != 0 {
		t.Fatalf("after the clear the nodes hold %d and %d items, want none on either", first.Count(ctx), second.Count(ctx))
	}

	err := second.Set(ctx, "written-after", "v", 0)
	if err != nil {
		t.Fatalf("a write after the clear: %v", err)
	}

	if _, found := first.Get(ctx, "written-after"); !found {
		t.Fatal("a write made after the clear is not readable")
	}
}

// A connection to the management port that never sends a request must
// not hold the cache's Stop: there is nothing of it to finish. Without
// care the server waits five seconds from the moment it accepted the
// connection.
func TestManagementHTTP_StopDoesNotWaitForConnectionsThatSentNothing(t *testing.T) {
	t.Parallel()

	node := newMgmtDistNode(t, "mgmt-silent", AllocatePort(t), nil)
	mgmtURL := waitForMgmt(t, node)

	var dialer net.Dialer

	silent, err := dialer.DialContext(t.Context(), "tcp", strings.TrimPrefix(mgmtURL, "http://"))
	if err != nil {
		t.Fatalf("dial the management port: %v", err)
	}

	defer func() { _ = silent.Close() }()

	// Long enough for the server to have accepted the connection.
	time.Sleep(50 * time.Millisecond)

	start := time.Now()

	err = node.Stop(context.Background())
	if err != nil {
		t.Fatalf("stop: %v", err)
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("Stop took %v with one management connection open that never sent a request", elapsed)
	}
}
