package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/gofiber/fiber/v3"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/pkg/backend"
	"github.com/hyp3rd/hypercache/pkg/client"
	"github.com/hyp3rd/hypercache/pkg/httpauth"
)

// These tests run the Go SDK against real nodes: the production route
// table on a real listener, in front of a cache whose nodes replicate
// over the real peer transport. They pin the contract the two halves
// were written against separately — the topology answer, the ring it
// describes, key escaping, and the error envelope.

const (
	contractSettle  = 10 * time.Second
	contractTimeout = 30 * time.Second
)

// liveNode is one running node of a contract cluster.
type liveNode struct {
	id     string
	apiURL string
	hc     *hypercache.HyperCache[backend.DistMemory]
}

// loopbackListener binds a free loopback port.
func loopbackListener(tb testing.TB) net.Listener {
	tb.Helper()

	var cfg net.ListenConfig

	ln, err := cfg.Listen(tb.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("listen: %v", err)
	}

	return ln
}

// freeLoopbackAddr returns a loopback address nothing listens on yet.
func freeLoopbackAddr(tb testing.TB) string {
	tb.Helper()

	ln := loopbackListener(tb)
	addr := ln.Addr().String()

	err := ln.Close()
	if err != nil {
		tb.Fatalf("release %s: %v", addr, err)
	}

	return addr
}

// startLiveCluster starts size nodes that replicate every key to each
// other, each serving the client API under policy, and returns once
// they all see each other and have caught up.
func startLiveCluster(tb testing.TB, size int, policy httpauth.Policy) []*liveNode {
	tb.Helper()

	return startLiveClusterRF(tb, size, size, policy)
}

// startLiveClusterRF is startLiveCluster with a replication factor of
// the caller's choosing.
func startLiveClusterRF(tb testing.TB, size, replication int, policy httpauth.Policy) []*liveNode {
	tb.Helper()

	ids := make([]string, size)
	peerAddrs := make([]string, size)
	listeners := make([]net.Listener, size)

	for i := range size {
		ids[i] = fmt.Sprintf("contract-%d", i+1)
		peerAddrs[i] = freeLoopbackAddr(tb)
		listeners[i] = loopbackListener(tb)
	}

	nodes := make([]*liveNode, 0, size)

	for i := range size {
		seeds := make([]string, 0, size-1)

		for j := range size {
			if j != i {
				seeds = append(seeds, ids[j]+"@"+peerAddrs[j])
			}
		}

		node := &liveNode{id: ids[i], apiURL: "http://" + listeners[i].Addr().String()}

		node.hc = newLiveCache(tb, node, peerAddrs[i], seeds, replication)

		serveClientRoutes(tb, listeners[i], policy, node)

		nodes = append(nodes, node)
	}

	requireClusterFormed(tb, nodes)

	return nodes
}

func newLiveCache(tb testing.TB, node *liveNode, peerAddr string, seeds []string, replication int) *hypercache.HyperCache[backend.DistMemory] {
	tb.Helper()

	cfg, err := hypercache.NewConfig[backend.DistMemory](constants.DistMemoryBackend)
	if err != nil {
		tb.Fatalf("new config: %v", err)
	}

	cfg.DistMemoryOptions = []backend.DistMemoryOption{
		backend.WithDistNode(node.id, peerAddr),
		backend.WithDistSeeds(seeds),
		backend.WithDistReplication(replication),
		backend.WithDistAPIURL(node.apiURL),
	}

	hc, err := hypercache.New(tb.Context(), hypercache.GetDefaultManager(), cfg)
	if err != nil {
		tb.Fatalf("node %s: %v", node.id, err)
	}

	tb.Cleanup(func() { _ = hc.Stop(context.Background()) })

	return hc
}

// serveClientRoutes serves the production client API for node on ln.
func serveClientRoutes(tb testing.TB, ln net.Listener, policy httpauth.Policy, node *liveNode) {
	tb.Helper()

	app := newClientApp(slog.New(slog.DiscardHandler))

	registerClientRoutes(app, policy, &nodeContext{hc: node.hc, nodeID: node.id})

	go func() {
		err := app.Listener(ln, fiber.ListenConfig{DisableStartupMessage: true})
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			tb.Logf("node %s: client API stopped: %v", node.id, err)
		}
	}()

	tb.Cleanup(func() { _ = app.ShutdownWithContext(context.Background()) })
}

// requireClusterFormed waits until every node lists every member alive
// and reports ready.
func requireClusterFormed(tb testing.TB, nodes []*liveNode) {
	tb.Helper()

	deadline := time.Now().Add(contractSettle)

	for slices.ContainsFunc(nodes, func(node *liveNode) bool { return !node.settled(len(nodes)) }) {
		if time.Now().After(deadline) {
			tb.Fatalf("the %d nodes did not form a cluster within %v", len(nodes), contractSettle)
		}

		time.Sleep(10 * time.Millisecond)
	}
}

// settled reports whether the node sees members alive members and has
// caught up with them.
func (n *liveNode) settled(members int) bool {
	topology, ok := n.hc.ClusterTopology()
	if !ok || !n.hc.DistReady() {
		return false
	}

	alive := 0

	for _, member := range topology.Members {
		if member.State == "alive" {
			alive++
		}
	}

	return alive == members
}

func contractClient(tb testing.TB, seeds []string, opts ...client.Option) *client.Client {
	tb.Helper()

	c, err := client.New(seeds, opts...)
	if err != nil {
		tb.Fatalf("new client: %v", err)
	}

	tb.Cleanup(func() { _ = c.Close() })

	return c
}

func apiURLs(nodes []*liveNode) []string {
	urls := make([]string, 0, len(nodes))
	for _, node := range nodes {
		urls = append(urls, node.apiURL)
	}

	slices.Sort(urls)

	return urls
}

// Given one address, the SDK learns the others from the topology route,
// builds the same ring the nodes use and sends each single-key call to
// the key's primary owner. A ring built from other parameters, or from
// IDs other than the ones the nodes hash, would send two calls in three
// to a replica here.
func TestSDKContract_LearnsTheClusterAndRoutesToThePrimary(t *testing.T) {
	t.Parallel()

	nodes := startLiveCluster(t, 3, openPolicy())
	c := contractClient(t, []string{nodes[0].apiURL})

	ctx, cancel := context.WithTimeout(t.Context(), contractTimeout)
	defer cancel()

	err := c.RefreshTopology(ctx)
	if err != nil {
		t.Fatalf("refresh topology: %v", err)
	}

	learned := c.Endpoints()
	slices.Sort(learned)

	if want := apiURLs(nodes); !slices.Equal(learned, want) {
		t.Fatalf("the client knows %v after a refresh, want every node's API %v", learned, want)
	}

	const keys = 150

	served := map[string]int{}

	for i := range keys {
		key := fmt.Sprintf("contract/%d key", i)

		err = c.Set(ctx, key, []byte("v"), 0)
		if err != nil {
			t.Fatalf("set %q: %v", key, err)
		}

		item, getErr := c.GetItem(ctx, key)
		if getErr != nil {
			t.Fatalf("get %q: %v", key, getErr)
		}

		if len(item.Owners) != len(nodes) || item.Node != item.Owners[0] {
			t.Fatalf("the read of %q was served by %s; the cluster names %v as its owners, primary first",
				key, item.Node, item.Owners)
		}

		served[item.Node]++
	}

	if len(served) != len(nodes) {
		t.Fatalf("%d keys had only %d of %d nodes as primary: %v", keys, len(served), len(nodes), served)
	}
}

// A key is opaque bytes to the cache. Whatever characters it holds, the
// SDK's escaping and the server's decoding must name the same key, on
// the single-key routes and in batches alike.
func TestSDKContract_KeysSurviveTheWire(t *testing.T) {
	t.Parallel()

	nodes := startLiveCluster(t, 2, openPolicy())
	c := contractClient(t, apiURLs(nodes))

	ctx, cancel := context.WithTimeout(t.Context(), contractTimeout)
	defer cancel()

	keys := []string{"plain", "a/b/c", "trailing/", "café", "50% off", "with space", "q?x=1&y=2", "semi;colon", "plus+sign", "#hash", "batch"}

	for _, key := range keys {
		requireStoredAndRead(ctx, t, c, key)
	}

	results, err := c.BatchGet(ctx, keys)
	if err != nil || len(results) != len(keys) {
		t.Fatalf("batch get: %d results, %v", len(results), err)
	}

	for i, result := range results {
		if !result.Found || string(result.Item.Value) != valueOf(keys[i]) {
			t.Fatalf("the key %q written on its own route is not the key a batch reads: %+v", keys[i], result)
		}
	}

	for _, key := range keys {
		err = c.Delete(ctx, key)
		if err != nil {
			t.Fatalf("delete %q: %v", key, err)
		}

		_, err = c.Get(ctx, key)
		if !errors.Is(err, client.ErrNotFound) {
			t.Fatalf("get of deleted %q: %v, want ErrNotFound", key, err)
		}
	}
}

func valueOf(key string) string { return "value of " + key }

// requireStoredAndRead writes key through its own route and reads it
// back the same way.
func requireStoredAndRead(ctx context.Context, t *testing.T, c *client.Client, key string) {
	t.Helper()

	err := c.Set(ctx, key, []byte(valueOf(key)), time.Minute)
	if err != nil {
		t.Fatalf("set %q: %v", key, err)
	}

	got, err := c.Get(ctx, key)
	if err != nil || string(got) != valueOf(key) {
		t.Fatalf("get %q: %q, %v", key, got, err)
	}
}

// A node that is shutting down refuses writes. The SDK takes them to a
// node that accepts them, and reports ErrDraining only when none does.
func TestSDKContract_WritesMoveOffADrainingNode(t *testing.T) {
	t.Parallel()

	nodes := startLiveCluster(t, 3, openPolicy())
	c := contractClient(t, []string{nodes[0].apiURL})

	ctx, cancel := context.WithTimeout(t.Context(), contractTimeout)
	defer cancel()

	err := c.RefreshTopology(ctx)
	if err != nil {
		t.Fatalf("refresh topology: %v", err)
	}

	drainNodes(ctx, t, nodes[:1])

	const writes = 40

	items := make([]client.BatchSetItem, 0, writes)

	for i := range writes {
		key := fmt.Sprintf("during-drain-%d", i)

		err = c.Set(ctx, key, []byte("v"), 0)
		if err != nil {
			t.Fatalf("set %q with one node draining: %v", key, err)
		}

		items = append(items, client.BatchSetItem{Key: "batch-" + key, Value: []byte("v")})
	}

	stored, err := c.BatchSet(ctx, items)
	if err != nil || len(stored) != writes {
		t.Fatalf("batch set with one node draining: %d results, %v", len(stored), err)
	}

	if refused := slices.IndexFunc(stored, func(result client.BatchPutResult) bool { return !result.Stored }); refused >= 0 {
		t.Fatalf("batch item %q was not stored with one node draining: %v", stored[refused].Key, stored[refused].Err)
	}

	drainNodes(ctx, t, nodes[1:])

	err = c.Set(ctx, "after-drain", []byte("v"), 0)
	if !errors.Is(err, client.ErrDraining) {
		t.Fatalf("set with every node draining: %v, want ErrDraining", err)
	}

	_, err = c.BatchSet(ctx, items[:1])
	if !errors.Is(err, client.ErrDraining) {
		t.Fatalf("batch set with every node draining: %v, want ErrDraining", err)
	}

	// Reads are still served while the nodes drain.
	got, err := c.Get(ctx, "during-drain-0")
	if err != nil || string(got) != "v" {
		t.Fatalf("read during a drain: %q, %v", got, err)
	}
}

func drainNodes(ctx context.Context, t *testing.T, nodes []*liveNode) {
	t.Helper()

	for _, node := range nodes {
		err := node.hc.DistDrain(ctx)
		if err != nil {
			t.Fatalf("drain %s: %v", node.id, err)
		}
	}
}

// The SDK tells the answers of the auth layer apart: no credential, a
// credential that is not allowed to do this, and a route that does not
// exist are three different errors, and none of them is a missing key.
func TestSDKContract_ErrorsKeepTheirMeaning(t *testing.T) {
	t.Parallel()

	const readOnly, readWrite = "contract-read-only-token", "contract-read-write-token"

	policy := httpauth.Policy{
		Tokens: []httpauth.TokenIdentity{
			{ID: "reader", Token: readOnly, Scopes: []httpauth.Scope{httpauth.ScopeRead}},
			{ID: "writer", Token: readWrite, Scopes: []httpauth.Scope{httpauth.ScopeRead, httpauth.ScopeWrite}},
		},
	}

	nodes := startLiveCluster(t, 2, policy)
	urls := apiURLs(nodes)

	ctx, cancel := context.WithTimeout(t.Context(), contractTimeout)
	defer cancel()

	writer := contractClient(t, urls, client.WithBearerAuth(readWrite))

	err := writer.Set(ctx, "guarded", []byte("v"), 0)
	if err != nil {
		t.Fatalf("set with a write token: %v", err)
	}

	err = writer.RefreshTopology(ctx)
	if err != nil {
		t.Fatalf("refresh topology with a token: %v", err)
	}

	anonymous := contractClient(t, urls)

	_, err = anonymous.Get(ctx, "guarded")
	if !errors.Is(err, client.ErrUnauthorized) || errors.Is(err, client.ErrNotFound) {
		t.Fatalf("read without a credential: %v, want ErrUnauthorized", err)
	}

	reader := contractClient(t, urls, client.WithBearerAuth(readOnly))

	got, err := reader.Get(ctx, "guarded")
	if err != nil || string(got) != "v" {
		t.Fatalf("read with a read token: %q, %v", got, err)
	}

	err = reader.Set(ctx, "guarded", []byte("changed"), 0)
	if !errors.Is(err, client.ErrForbidden) {
		t.Fatalf("write with a read token: %v, want ErrForbidden", err)
	}

	_, err = reader.Get(ctx, "never-written")
	if !errors.Is(err, client.ErrNotFound) {
		t.Fatalf("read of a key that was never written: %v, want ErrNotFound", err)
	}

	identity, err := reader.Identity(ctx)
	if err != nil || identity.ID != "reader" || !identity.HasCapability("cache.read") || identity.HasCapability("cache.write") {
		t.Fatalf("identity of the read token: %+v, %v", identity, err)
	}
}
