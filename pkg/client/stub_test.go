package client_test

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	"github.com/hyp3rd/hypercache/pkg/client"
)

// Wire constants of the client API, as cmd/hypercache-server emits them.
const (
	codeBadRequest = "BAD_REQUEST"
	codeNotFound   = "NOT_FOUND"
	codeDraining   = "DRAINING"
	codeInternal   = "INTERNAL"

	stateAlive   = "alive"
	stateSuspect = "suspect"
	stateDead    = "dead"

	// nodeOne is the id of the node in single-node fixtures.
	nodeOne = "node-1"

	contentTypeJSON  = "application/json; charset=utf-8"
	contentTypeBytes = "application/octet-stream"
	contentTypeText  = "text/plain; charset=utf-8"

	routeCache       = "/v1/cache/"
	routeBatchGet    = "/v1/cache/batch/get"
	routeBatchPut    = "/v1/cache/batch/put"
	routeBatchDelete = "/v1/cache/batch/delete"
	routeMe          = "/v1/me"
	routeCan         = "/v1/me/can"
	routeTopology    = "/v1/cluster/topology"
	routeMgmtMembers = "/cluster/members"

	msgDraining = "node is draining; redirect to a peer"

	// Ring parameters the stub cluster advertises; they match the
	// server's defaults for virtual nodes and a typical replication.
	stubReplication  = 2
	stubVirtualNodes = 64
)

// stubCluster stands in for a hypercache cluster behind httptest
// servers. Its nodes share one store, as replicas reached through any
// coordinator do, and every handler answers the way the handler of the
// same route in cmd/hypercache-server does.
type stubCluster struct {
	mu    sync.Mutex
	store map[string]stubEntry
	nodes []*stubNode

	// ringOnce guards shared, the ring of the members, which is built the
	// first time it is asked for: a batch of thousands of items asks for
	// the owners of every one of them.
	ringOnce sync.Once
	shared   *cluster.Ring
}

// stubEntry is one stored value.
type stubEntry struct {
	value   []byte
	ttl     time.Duration
	version uint64
}

// stubNode is one member of a stubCluster. The atomics are knobs a test
// turns and counters it reads while the node is serving.
type stubNode struct {
	id      string
	cluster *stubCluster
	server  *httptest.Server

	// draining makes writes answer 503 DRAINING, like a node between
	// SIGTERM and exit.
	draining atomic.Bool
	// perItemDraining makes a draining batch write answer 200 with
	// DRAINING on every item instead of failing as a whole.
	perItemDraining atomic.Bool
	// noTopology makes the topology route answer 404, like a server
	// that predates it.
	noTopology atomic.Bool
	// plainErrors makes the errors raised outside the handlers — an
	// unknown route, failed auth — come back as the bare status text,
	// as servers did before the error envelope covered them.
	plainErrors atomic.Bool
	// hideURL makes peers report this member without an api_url.
	hideURL atomic.Bool
	// topology, when set, replaces this node's topology answer.
	topology atomic.Pointer[topologyAnswer]
	// bearer, when set, is the only credential this node accepts.
	bearer atomic.Pointer[string]
	// poisonKey, when set, makes the node answer 500 to a batch request
	// that carries this key, for as long as poisonLeft is above zero.
	poisonKey  atomic.Pointer[string]
	poisonLeft atomic.Int64
	// shortAnswers makes a batch answer leave out its last result.
	shortAnswers atomic.Bool

	conns atomic.Int64
	// batchesInFlight counts the batch requests being served right now,
	// batchPeak the most there have been at once.
	batchesInFlight atomic.Int64
	batchPeak       atomic.Int64

	seenMu sync.Mutex
	seen   []string
	// batches holds the batch requests this node received, in order.
	batches []stubBatchCall
	// onRequest, when set, observes every request before it is served.
	onRequest func(r *http.Request)
}

// topologyAnswer is the body of GET /v1/cluster/topology.
type topologyAnswer struct {
	NodeID       string           `json:"node_id"`
	Replication  int              `json:"replication"`
	VirtualNodes int              `json:"virtual_nodes"`
	Members      []topologyMember `json:"members"`
}

// topologyMember is one row of a topologyAnswer.
type topologyMember struct {
	ID    string `json:"id"`
	URL   string `json:"api_url"`
	State string `json:"state"`
}

// errorBody is the server's error envelope.
type errorBody struct {
	Error string `json:"error"`
	Code  string `json:"code"`
}

// newStubCluster starts one node per id and stops them with the test.
func newStubCluster(t *testing.T, ids ...string) *stubCluster {
	t.Helper()

	sc := &stubCluster{store: map[string]stubEntry{}}

	for _, id := range ids {
		node := &stubNode{id: id, cluster: sc}

		node.server = httptest.NewUnstartedServer(node)
		node.server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				node.conns.Add(1)
			}
		}

		node.server.Start()
		t.Cleanup(node.server.Close)

		sc.nodes = append(sc.nodes, node)
	}

	return sc
}

// node returns the member with the given id.
func (sc *stubCluster) node(t *testing.T, id string) *stubNode {
	t.Helper()

	for _, n := range sc.nodes {
		if n.id == id {
			return n
		}
	}

	t.Fatalf("stub cluster has no node %q", id)

	return nil
}

// urls returns every node's base URL, in node order.
func (sc *stubCluster) urls() []string {
	out := make([]string, 0, len(sc.nodes))
	for _, n := range sc.nodes {
		out = append(out, n.server.URL)
	}

	return out
}

// ring returns the ring the cluster's members agree on, with the
// advertised replication and virtual nodes. The members of a stub
// cluster never change, so one ring serves every lookup.
func (sc *stubCluster) ring() *cluster.Ring {
	sc.ringOnce.Do(func() {
		nodes := make([]*cluster.Node, 0, len(sc.nodes))
		for _, n := range sc.nodes {
			nodes = append(nodes, &cluster.Node{ID: cluster.NodeID(n.id)})
		}

		sc.shared = cluster.NewRing(cluster.WithReplication(stubReplication), cluster.WithVirtualNodes(stubVirtualNodes))
		sc.shared.Build(nodes)
	})

	return sc.shared
}

// owners returns the ids of the nodes owning key, primary first.
func (sc *stubCluster) owners(key string) []string {
	ids := sc.ring().Lookup(key)

	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, string(id))
	}

	return out
}

// entry returns what the cluster stores under key.
func (sc *stubCluster) entry(key string) (stubEntry, bool) {
	sc.mu.Lock()
	defer sc.mu.Unlock()

	entry, ok := sc.store[key]

	return entry, ok
}

// value returns the bytes the cluster stores under key.
func (sc *stubCluster) value(key string) ([]byte, bool) {
	entry, ok := sc.entry(key)

	return entry.value, ok
}

// ttl returns the TTL the cluster stored key with.
func (sc *stubCluster) ttl(key string) time.Duration {
	entry, _ := sc.entry(key)

	return entry.ttl
}

// put stores value under key.
func (sc *stubCluster) put(key string, value []byte, ttl time.Duration) {
	sc.mu.Lock()
	defer sc.mu.Unlock()

	sc.store[key] = stubEntry{value: value, ttl: ttl, version: sc.store[key].version + 1}
}

// remove deletes key.
func (sc *stubCluster) remove(key string) {
	sc.mu.Lock()
	defer sc.mu.Unlock()

	delete(sc.store, key)
}

// ServeHTTP routes like the server's fiber app: known routes first, a
// plain-text 404 for anything else.
func (n *stubNode) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.EscapedPath()

	n.seenMu.Lock()

	n.seen = append(n.seen, r.Method+" "+path)

	n.seenMu.Unlock()

	if n.onRequest != nil {
		n.onRequest(r)
	}

	switch {
	case path == "/healthz":
		writeText(w, http.StatusOK, "ok")
	case !n.authorized(w, r):
	case path == routeBatchGet, path == routeBatchPut, path == routeBatchDelete:
		n.serveBatch(w, r, path)
	case strings.HasPrefix(path, routeCache) && path != routeCache:
		n.serveKey(w, r, strings.TrimPrefix(path, routeCache))
	case path == routeMe:
		serveMe(w)
	case path == routeCan:
		serveCan(w, r)
	case path == routeTopology && !n.noTopology.Load():
		writeJSON(w, http.StatusOK, n.topologyAnswer())
	default:
		n.frameworkError(w, http.StatusNotFound, "NO_ROUTE")
	}
}

// frameworkError answers an error raised outside the handlers. A
// current server sends the error envelope with a code of its own; an
// older one sent the bare status text.
func (n *stubNode) frameworkError(w http.ResponseWriter, status int, code string) {
	if n.plainErrors.Load() {
		writeText(w, status, http.StatusText(status))

		return
	}

	writeError(w, status, code, strings.ToLower(http.StatusText(status)))
}

// apiURL returns the api_url peers report for this node.
func (n *stubNode) apiURL() string {
	if n.hideURL.Load() {
		return ""
	}

	return n.server.URL
}

// requests returns the "METHOD path" of every request this node served.
func (n *stubNode) requests() []string {
	n.seenMu.Lock()
	defer n.seenMu.Unlock()

	return slices.Clone(n.seen)
}

// count returns how many served requests start with prefix, given as
// "METHOD path".
func (n *stubNode) count(prefix string) int {
	total := 0

	for _, req := range n.requests() {
		if strings.HasPrefix(req, prefix) {
			total++
		}
	}

	return total
}

// authorized applies the node's bearer requirement, answering the way
// the server's auth middleware does: a bare status text, no envelope.
func (n *stubNode) authorized(w http.ResponseWriter, r *http.Request) bool {
	want := n.bearer.Load()
	if want == nil || r.Header.Get("Authorization") == "Bearer "+*want {
		return true
	}

	n.frameworkError(w, http.StatusUnauthorized, "UNAUTHORIZED")

	return false
}

// serveKey handles the single-key routes.
func (n *stubNode) serveKey(w http.ResponseWriter, r *http.Request, escaped string) {
	key, err := url.PathUnescape(escaped)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, "invalid key in path: "+err.Error())

		return
	}

	switch r.Method {
	case http.MethodPut:
		n.servePut(w, r, key)
	case http.MethodGet:
		n.serveGet(w, r, key)
	case http.MethodDelete:
		n.serveDelete(w, key)
	default:
		w.Header().Set("Allow", "GET, HEAD, PUT, DELETE")
		writeText(w, http.StatusMethodNotAllowed, "Method Not Allowed")
	}
}

func (n *stubNode) servePut(w http.ResponseWriter, r *http.Request, key string) {
	var ttl time.Duration

	raw := r.URL.Query().Get("ttl")
	if raw != "" {
		parsed, err := time.ParseDuration(raw)
		if err != nil {
			writeError(w, http.StatusBadRequest, codeBadRequest, "invalid ttl: "+err.Error())

			return
		}

		ttl = parsed
	}

	value, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusInternalServerError, codeInternal, err.Error())

		return
	}

	if n.draining.Load() {
		writeError(w, http.StatusServiceUnavailable, codeDraining, msgDraining)

		return
	}

	n.cluster.put(key, value, ttl)

	body := map[string]any{
		jsonKey: key, jsonStored: true, "bytes": len(value), jsonNode: n.id, jsonOwners: n.cluster.owners(key),
	}
	if ttl > 0 {
		body["ttl_ms"] = ttl.Milliseconds()
	}

	writeJSON(w, http.StatusOK, body)
}

func (n *stubNode) serveGet(w http.ResponseWriter, r *http.Request, key string) {
	entry, ok := n.cluster.entry(key)

	if !ok {
		writeError(w, http.StatusNotFound, codeNotFound, "key not found")

		return
	}

	if !strings.Contains(r.Header.Get("Accept"), "application/json") {
		w.Header().Set("Content-Type", contentTypeBytes)

		_, _ = w.Write(entry.value)

		return
	}

	writeJSON(w, http.StatusOK, map[string]any{
		jsonKey:          key,
		"value":          base64.StdEncoding.EncodeToString(entry.value),
		"value_encoding": "base64",
		"version":        entry.version,
		"origin":         n.id,
		jsonNode:         n.id,
		jsonOwners:       n.cluster.owners(key),
	})
}

func (n *stubNode) serveDelete(w http.ResponseWriter, key string) {
	if n.draining.Load() {
		writeError(w, http.StatusServiceUnavailable, codeDraining, msgDraining)

		return
	}

	n.cluster.remove(key)

	writeJSON(w, http.StatusOK, map[string]any{
		jsonKey: key, "deleted": true, jsonNode: n.id, jsonOwners: n.cluster.owners(key),
	})
}

func serveMe(w http.ResponseWriter) {
	writeJSON(w, http.StatusOK, map[string]any{
		"id": "stub-identity", "scopes": []string{"read", "write"}, "capabilities": []string{"cache.read", "cache.write"},
	})
}

func serveCan(w http.ResponseWriter, r *http.Request) {
	capability := r.URL.Query().Get("capability")

	switch capability {
	case "cache.read", "cache.write":
		writeJSON(w, http.StatusOK, map[string]any{"capability": capability, "allowed": true})
	case "cache.admin":
		writeJSON(w, http.StatusOK, map[string]any{"capability": capability, "allowed": false})
	default:
		writeError(w, http.StatusBadRequest, codeBadRequest, "unknown capability '"+capability+"'")
	}
}

// topologyAnswer is this node's view of the cluster: the override a test
// installed, or every member with its state and advertised URL.
func (n *stubNode) topologyAnswer() topologyAnswer {
	override := n.topology.Load()
	if override != nil {
		return *override
	}

	answer := topologyAnswer{NodeID: n.id, Replication: stubReplication, VirtualNodes: stubVirtualNodes}

	for _, member := range n.cluster.nodes {
		answer.Members = append(answer.Members, topologyMember{ID: member.id, URL: member.apiURL(), State: stateAlive})
	}

	return answer
}

// writeJSON writes a JSON body with the server's content type and a
// known length.
func writeJSON(w http.ResponseWriter, status int, payload any) {
	body, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, "marshal: "+err.Error(), http.StatusInternalServerError)

		return
	}

	w.Header().Set("Content-Type", contentTypeJSON)
	w.WriteHeader(status)

	_, _ = w.Write(body)
}

// writeError writes the server's error envelope.
func writeError(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, errorBody{Error: msg, Code: code})
}

// writeText writes a bare text body, the way older servers answered
// errors raised outside the handlers and the way other services answer.
func writeText(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", contentTypeText)
	w.WriteHeader(status)

	_, _ = io.WriteString(w, text)
}

// roundTripFunc adapts a function to an http.RoundTripper, for tests
// whose client must not open sockets.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// cannedResponse builds a response that never touched the network.
func cannedResponse(r *http.Request, status int, body string) *http.Response {
	return &http.Response{
		Status:        http.StatusText(status),
		StatusCode:    status,
		Proto:         "HTTP/1.1",
		ProtoMajor:    1,
		ProtoMinor:    1,
		Header:        http.Header{"Content-Type": {contentTypeText}},
		Body:          io.NopCloser(strings.NewReader(body)),
		ContentLength: int64(len(body)),
		Request:       r,
	}
}

// privateTransport returns a transport that belongs to the test, so its
// idle connections can be closed when the test ends instead of lingering
// in a pool shared by the whole process.
func privateTransport(t *testing.T) *http.Transport {
	t.Helper()

	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)

	return transport
}

// newClient builds a client against seeds and closes it with the test.
func newClient(t *testing.T, seeds []string, opts ...client.Option) *client.Client {
	t.Helper()

	c, err := client.New(seeds, opts...)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	t.Cleanup(func() { _ = c.Close() })

	return c
}

// handlerServer starts an httptest server around one handler and stops
// it with the test.
func handlerServer(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()

	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	return srv
}

// refusedURL returns an address no connection can be made to. Port 0 is
// never bound, so dialing it fails at once on every platform, and no
// other test can end up listening there the way one could on a port
// that a closed server has just released.
func refusedURL() string { return "http://127.0.0.1:0" }

// eventually polls cond until it holds or the deadline passes.
func eventually(t *testing.T, within time.Duration, cond func() bool, what string) {
	t.Helper()

	deadline := time.Now().Add(within)

	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("condition not met within %v: %s", within, what)
		}

		time.Sleep(time.Millisecond)
	}
}
