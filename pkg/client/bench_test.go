package client_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	"github.com/hyp3rd/hypercache/pkg/client"
)

// Benchmark payload sizes: a small value, one that spans several TCP
// segments, and one large enough that a copy of the body dominates.
const (
	benchSmall  = 1 << 10
	benchMedium = 64 << 10
	benchLarge  = 1 << 20

	// benchBatchItems is the number of entries per batch call.
	benchBatchItems = 100

	// benchWorkers is the number of concurrent callers in the parallel
	// benchmarks. It is a fixed number rather than a multiple of
	// GOMAXPROCS, so the connections a run needs do not grow with the
	// machine.
	benchWorkers = 16

	// benchClusterSize is the number of nodes in the cluster the routed
	// batch benchmarks run against.
	benchClusterSize = 3

	// benchMaxConns stops a benchmark whose client has stopped reusing
	// connections. Each closed connection holds an ephemeral port for
	// the length of TIME_WAIT, so a client that dials per request would
	// otherwise use up the port range of the machine running it.
	benchMaxConns = 256
)

// benchNode is an httptest server that answers like one cache node and
// counts the TCP connections opened against it. Its handlers do no
// per-request JSON work, so the allocations the benchmarks report are
// the client's.
type benchNode struct {
	server *httptest.Server
	conns  atomic.Int64
	// topology, when set, is what the node answers on the topology
	// route. Without it the node answers 404 there, like any other
	// route it does not know.
	topology atomic.Pointer[[]byte]
}

// newBenchNode starts a node whose GET answers carry a payload of
// valueSize bytes and whose batch answers carry benchBatchItems entries
// of benchSmall bytes each.
func newBenchNode(b *testing.B, valueSize int) *benchNode {
	b.Helper()

	return newBenchNodeFor(b, valueSize, benchKeys())
}

// benchKeys returns the keys of one benchmark batch.
func benchKeys() []string {
	keys := make([]string, benchBatchItems)
	for i := range keys {
		keys[i] = "bench-" + strconv.Itoa(i)
	}

	return keys
}

// newBenchNodeFor starts a node whose batch answers hold one entry for
// each of keys: the answer to a batch of exactly those keys.
func newBenchNodeFor(b *testing.B, valueSize int, keys []string) *benchNode {
	b.Helper()

	node := &benchNode{}
	value := bytes.Repeat([]byte("v"), valueSize)
	putAnswer := []byte(`{"key":"bench-key","stored":true,"ttl_ms":60000,"bytes":1,"node":"bench-1","owners":["bench-1"]}`)
	deleteAnswer := []byte(`{"key":"bench-key","deleted":true,"node":"bench-1","owners":["bench-1"]}`)
	batchPutAnswer := benchBatchPutAnswer(keys)
	batchGetAnswer := benchBatchGetAnswer(keys)

	mux := http.NewServeMux()

	mux.HandleFunc(routeTopology, func(w http.ResponseWriter, r *http.Request) {
		topology := node.topology.Load()
		if topology == nil {
			http.NotFound(w, r)

			return
		}

		benchReply(w, r, contentTypeJSON, *topology)
	})

	mux.HandleFunc(routeBatchPut, func(w http.ResponseWriter, r *http.Request) {
		benchReply(w, r, contentTypeJSON, batchPutAnswer)
	})

	mux.HandleFunc(routeBatchGet, func(w http.ResponseWriter, r *http.Request) {
		benchReply(w, r, contentTypeJSON, batchGetAnswer)
	})

	mux.HandleFunc(routeCache, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			benchReply(w, r, contentTypeJSON, putAnswer)
		case http.MethodDelete:
			benchReply(w, r, contentTypeJSON, deleteAnswer)
		default:
			benchReply(w, r, contentTypeBytes, value)
		}
	})

	node.server = httptest.NewUnstartedServer(mux)
	node.server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			node.conns.Add(1)
		}
	}

	node.server.Start()
	b.Cleanup(node.server.Close)

	return node
}

// withinConnBudget reports whether the client under test is still
// reusing connections.
func (n *benchNode) withinConnBudget() bool { return n.conns.Load() <= benchMaxConns }

// finish reports the connections the run opened, and fails it when the
// client went over the budget.
func (n *benchNode) finish(b *testing.B) {
	b.Helper()

	conns := n.conns.Load()
	if conns > benchMaxConns {
		b.Fatalf("the client opened %d connections; stopped at the budget of %d", conns, benchMaxConns)
	}

	b.ReportMetric(float64(conns), "conns")
}

// benchReply drains the request and writes a fixed answer with a known
// length, the way the real handlers do.
func benchReply(w http.ResponseWriter, r *http.Request, contentType string, body []byte) {
	_, _ = io.Copy(io.Discard, r.Body)

	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))

	_, _ = w.Write(body)
}

// benchBatchPutAnswer is the body of a batch put that stored every one
// of keys.
func benchBatchPutAnswer(keys []string) []byte {
	var sb strings.Builder

	sb.WriteString(`{"results":[`)

	for i, key := range keys {
		if i > 0 {
			sb.WriteByte(',')
		}

		fmt.Fprintf(&sb, `{"key":%q,"stored":true,"bytes":%d,"owners":["bench-1"]}`, key, benchSmall)
	}

	sb.WriteString(`],"node":"bench-1"}`)

	return []byte(sb.String())
}

// benchBatchGetAnswer is the body of a batch get that found every one
// of keys.
func benchBatchGetAnswer(keys []string) []byte {
	encoded := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte("v"), benchSmall))

	var sb strings.Builder

	sb.WriteString(`{"results":[`)

	for i, key := range keys {
		if i > 0 {
			sb.WriteByte(',')
		}

		fmt.Fprintf(&sb, `{"key":%q,"found":true,"value":%q,"value_encoding":"base64","version":7,"owners":["bench-1"]}`, key, encoded)
	}

	sb.WriteString(`],"node":"bench-1"}`)

	return []byte(sb.String())
}

// newBenchClient builds a client with default options against node.
func newBenchClient(b *testing.B, node *benchNode) *client.Client {
	b.Helper()

	c, err := client.New([]string{node.server.URL})
	if err != nil {
		b.Fatalf("New: %v", err)
	}

	b.Cleanup(func() { _ = c.Close() })

	return c
}

// benchSizes names the payload sizes the single-key benchmarks sweep.
func benchSizes() []struct {
	name string
	size int
} {
	return []struct {
		name string
		size int
	}{
		{"1KiB", benchSmall},
		{"64KiB", benchMedium},
		{"1MiB", benchLarge},
	}
}

// benchSerial times call from one goroutine.
func benchSerial(b *testing.B, node *benchNode, call func() error) {
	b.Helper()
	b.ReportAllocs()

	for b.Loop() {
		err := call()
		if err != nil {
			b.Fatalf("call: %v", err)
		}

		if !node.withinConnBudget() {
			break
		}
	}

	node.finish(b)
}

// benchConcurrent times call from benchWorkers goroutines at once. The
// loop hands each iteration to a worker, so the benchmark body runs
// once per measurement and one set of connections serves all of it.
func benchConcurrent(b *testing.B, node *benchNode, call func() error) {
	b.Helper()
	b.ReportAllocs()

	var (
		wg     sync.WaitGroup
		failed atomic.Pointer[error]
		work   = make(chan struct{})
	)

	for range benchWorkers {
		wg.Go(func() {
			for range work {
				err := call()
				if err != nil {
					failed.CompareAndSwap(nil, &err)
				}
			}
		})
	}

	for b.Loop() {
		if failed.Load() != nil || !node.withinConnBudget() {
			break
		}

		work <- struct{}{}
	}

	close(work)
	wg.Wait()

	if err := failed.Load(); err != nil {
		b.Fatalf("call: %v", *err)
	}

	node.finish(b)
}

func BenchmarkClientSet(b *testing.B) {
	for _, tc := range benchSizes() {
		b.Run(tc.name, func(b *testing.B) {
			node := newBenchNode(b, 1)
			c := newBenchClient(b, node)
			value := bytes.Repeat([]byte("v"), tc.size)
			ctx := context.Background()

			b.SetBytes(int64(tc.size))
			benchSerial(b, node, func() error { return c.Set(ctx, "bench-key", value, time.Minute) })
		})
	}
}

func BenchmarkClientGet(b *testing.B) {
	for _, tc := range benchSizes() {
		b.Run(tc.name, func(b *testing.B) {
			node := newBenchNode(b, tc.size)
			c := newBenchClient(b, node)
			ctx := context.Background()

			b.SetBytes(int64(tc.size))
			benchSerial(b, node, func() error {
				_, err := c.Get(ctx, "bench-key")

				return err
			})
		})
	}
}

func BenchmarkClientDelete(b *testing.B) {
	node := newBenchNode(b, 1)
	c := newBenchClient(b, node)
	ctx := context.Background()

	benchSerial(b, node, func() error { return c.Delete(ctx, "bench-key") })
}

// benchItems returns one benchmark batch of writes for keys.
func benchItems(keys []string) []client.BatchSetItem {
	items := make([]client.BatchSetItem, len(keys))
	for i, key := range keys {
		items[i] = client.BatchSetItem{Key: key, Value: bytes.Repeat([]byte("v"), benchSmall), TTL: time.Minute}
	}

	return items
}

func BenchmarkClientBatchSet(b *testing.B) {
	node := newBenchNode(b, 1)
	c := newBenchClient(b, node)
	ctx := context.Background()
	items := benchItems(benchKeys())

	b.SetBytes(benchBatchItems * benchSmall)
	benchSerial(b, node, func() error {
		_, err := c.BatchSet(ctx, items)

		return err
	})
}

func BenchmarkClientBatchGet(b *testing.B) {
	node := newBenchNode(b, benchSmall)
	c := newBenchClient(b, node)
	ctx := context.Background()
	keys := benchKeys()

	b.SetBytes(benchBatchItems * benchSmall)
	benchSerial(b, node, func() error {
		_, err := c.BatchGet(ctx, keys)

		return err
	})
}

// benchCluster is a cluster of bench nodes that advertise one ring, and
// a client of it.
type benchCluster struct {
	client *client.Client
	nodes  []*benchNode
}

// benchRing returns the ring a bench cluster advertises and the ids of
// its members.
func benchRing() (*cluster.Ring, []string) {
	ids := make([]string, benchClusterSize)
	members := make([]*cluster.Node, benchClusterSize)

	for i := range ids {
		ids[i] = "bench-" + strconv.Itoa(i+1)
		members[i] = &cluster.Node{ID: cluster.NodeID(ids[i])}
	}

	ring := cluster.NewRing(cluster.WithReplication(1), cluster.WithVirtualNodes(stubVirtualNodes))
	ring.Build(members)

	return ring, ids
}

// keysOfOneOwner returns a benchmark batch all of whose keys have the
// first node of a bench cluster as their owner.
func keysOfOneOwner() []string {
	ring, ids := benchRing()
	keys := make([]string, 0, benchBatchItems)

	for i := 0; len(keys) < benchBatchItems; i++ {
		key := "bench-" + strconv.Itoa(i)
		if string(ring.Lookup(key)[0]) == ids[0] {
			keys = append(keys, key)
		}
	}

	return keys
}

// newBenchCluster starts the cluster for a batch of keys. Each node
// answers a batch with one result for every key it owns, which is the
// batch a client that divides by owner sends it. With routed set the
// client has learned the ring; without, it knows the first node only and
// sends it the whole batch, so keys must then all be that node's.
func newBenchCluster(b *testing.B, keys []string, routed bool) *benchCluster {
	b.Helper()

	ring, ids := benchRing()
	owned := make([][]string, len(ids))

	for _, key := range keys {
		owner := slices.Index(ids, string(ring.Lookup(key)[0]))

		owned[owner] = append(owned[owner], key)
	}

	bc := &benchCluster{}
	rows := make([]string, len(ids))

	for i, id := range ids {
		node := newBenchNodeFor(b, benchSmall, owned[i])

		bc.nodes = append(bc.nodes, node)
		rows[i] = `{"id":"` + id + `","api_url":"` + node.server.URL + `","state":"alive"}`
	}

	topology := []byte(`{"node_id":"` + ids[0] + `","replication":1,"virtual_nodes":` + strconv.Itoa(stubVirtualNodes) +
		`,"members":[` + strings.Join(rows, ",") + "]}")

	for _, node := range bc.nodes {
		node.topology.Store(&topology)
	}

	bc.client = newBenchClient(b, bc.nodes[0])

	if routed {
		err := bc.client.RefreshTopology(context.Background())
		if err != nil {
			b.Fatalf("RefreshTopology: %v", err)
		}
	}

	return bc
}

// run times call from one goroutine against the cluster and reports the
// connections the client opened to all of its nodes.
func (bc *benchCluster) run(b *testing.B, call func() error) {
	b.Helper()
	b.SetBytes(benchBatchItems * benchSmall)
	b.ReportAllocs()

	for b.Loop() {
		err := call()
		if err != nil {
			b.Fatalf("call: %v", err)
		}
	}

	conns := int64(0)
	for _, node := range bc.nodes {
		conns += node.conns.Load()
	}

	b.ReportMetric(float64(conns), "conns")
}

// BenchmarkClientBatchRouted measures what knowing the ring costs and
// changes for a batch, on a cluster of three nodes.
//
// "no ring" and "one owner" send the same batch, every key of which
// belongs to one node, as the same single request to that node: the
// first from a client that does not know the ring, the second from one
// that does and has to look every key up to find that out. The second
// must not allocate more than the first. "three owners" is a batch of
// the same size spread over the cluster, which goes out as three
// requests in flight together.
func BenchmarkClientBatchRouted(b *testing.B) {
	batches := []struct {
		name   string
		keys   []string
		routed bool
	}{
		{"no ring", keysOfOneOwner(), false},
		{"one owner", keysOfOneOwner(), true},
		{"three owners", benchKeys(), true},
	}

	for _, batch := range batches {
		items := benchItems(batch.keys)

		b.Run("set/"+batch.name, func(b *testing.B) {
			bc := newBenchCluster(b, batch.keys, batch.routed)
			ctx := context.Background()

			bc.run(b, func() error {
				_, err := bc.client.BatchSet(ctx, items)

				return err
			})
		})

		b.Run("get/"+batch.name, func(b *testing.B) {
			bc := newBenchCluster(b, batch.keys, batch.routed)
			ctx := context.Background()

			bc.run(b, func() error {
				_, err := bc.client.BatchGet(ctx, batch.keys)

				return err
			})
		})
	}
}

// BenchmarkClientGetConcurrent reports, besides the per-call cost, how
// many TCP connections the client opened while callers overlapped: a
// pool that is too small shows up as a connection per few requests.
func BenchmarkClientGetConcurrent(b *testing.B) {
	node := newBenchNode(b, benchSmall)
	c := newBenchClient(b, node)
	ctx := context.Background()

	benchConcurrent(b, node, func() error {
		_, err := c.Get(ctx, "bench-key")

		return err
	})
}

func BenchmarkClientSetConcurrent(b *testing.B) {
	node := newBenchNode(b, 1)
	c := newBenchClient(b, node)
	value := bytes.Repeat([]byte("v"), benchSmall)
	ctx := context.Background()

	benchConcurrent(b, node, func() error { return c.Set(ctx, "bench-key", value, time.Minute) })
}

// offlineClient builds a client whose requests are answered in memory:
// GETs with a value of benchSmall bytes, everything else with an empty
// JSON object. With no sockets involved, what a benchmark measures is
// the client's own work per call.
func offlineClient(b *testing.B, seeds []string, topology []byte) *client.Client {
	b.Helper()

	value := bytes.Repeat([]byte("v"), benchSmall)

	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body := []byte("{}")

		if r.Method == http.MethodGet {
			body = value
		}

		if r.URL.Path == routeTopology {
			body = topology
		}

		return &http.Response{
			Status:        http.StatusText(http.StatusOK),
			StatusCode:    http.StatusOK,
			Proto:         "HTTP/1.1",
			ProtoMajor:    1,
			ProtoMinor:    1,
			Header:        http.Header{},
			Body:          io.NopCloser(bytes.NewReader(body)),
			ContentLength: int64(len(body)),
			Request:       r,
		}, nil
	})

	c, err := client.New(seeds, client.WithHTTPClient(&http.Client{Transport: transport}))
	if err != nil {
		b.Fatalf("New: %v", err)
	}

	b.Cleanup(func() { _ = c.Close() })

	return c
}

// offlineSeeds are three endpoints that are never dialed.
func offlineSeeds() []string {
	return []string{"http://bench-1.invalid:8080", "http://bench-2.invalid:8080", "http://bench-3.invalid:8080"}
}

// BenchmarkClientOverheadGet measures what the client adds to a Get
// besides the network: choosing an endpoint, building the request and
// reading the answer.
func BenchmarkClientOverheadGet(b *testing.B) {
	c := offlineClient(b, offlineSeeds(), nil)
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		_, err := c.Get(ctx, "bench-key")
		if err != nil {
			b.Fatalf("Get: %v", err)
		}
	}
}

// BenchmarkClientOverheadSet is the same measurement for a Set.
func BenchmarkClientOverheadSet(b *testing.B) {
	c := offlineClient(b, offlineSeeds(), nil)
	value := bytes.Repeat([]byte("v"), benchSmall)
	ctx := context.Background()

	b.ReportAllocs()

	for b.Loop() {
		err := c.Set(ctx, "bench-key", value, time.Minute)
		if err != nil {
			b.Fatalf("Set: %v", err)
		}
	}
}

// BenchmarkClientOverheadGetRouted adds the ring: the client knows the
// topology and looks up the key's owners on every call.
func BenchmarkClientOverheadGetRouted(b *testing.B) {
	seeds := offlineSeeds()

	members := make([]string, 0, len(seeds))
	for i, seed := range seeds {
		members = append(members, `{"id":"bench-`+strconv.Itoa(i+1)+`","api_url":"`+seed+`","state":"alive"}`)
	}

	topology := `{"node_id":"bench-1","replication":3,"virtual_nodes":64,"members":[` + strings.Join(members, ",") + "]}"

	c := offlineClient(b, seeds, []byte(topology))
	ctx := context.Background()

	err := c.RefreshTopology(ctx)
	if err != nil {
		b.Fatalf("RefreshTopology: %v", err)
	}

	b.ReportAllocs()

	for b.Loop() {
		_, err = c.Get(ctx, "bench-key")
		if err != nil {
			b.Fatalf("Get: %v", err)
		}
	}
}
