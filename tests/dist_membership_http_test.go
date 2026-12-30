package tests

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// stateAlive is the wire name of the alive state.
const stateAlive = "alive"

// newHTTPMember starts a node that talks to its peers over real HTTP
// listeners on loopback.
func newHTTPMember(t *testing.T, id, addr string, seeds []string, opts ...backend.DistMemoryOption) *backend.DistMemory {
	t.Helper()

	all := append([]backend.DistMemoryOption{
		backend.WithDistNode(id, addr),
		backend.WithDistSeeds(seeds),
	}, opts...)

	bi, err := backend.NewDistMemory(context.Background(), all...)
	if err != nil {
		t.Fatalf("node %s: %v", id, err)
	}

	dm, ok := bi.(*backend.DistMemory)
	if !ok {
		t.Fatalf("node %s: expected *backend.DistMemory, got %T", id, bi)
	}

	StopOnCleanup(t, dm)

	return dm
}

func postJSON(t *testing.T, url string, body any) (int, []byte) {
	t.Helper()

	payload, err := json.Marshal(body)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		t.Fatalf("build request: %v", err)
	}

	req.Header.Set("Content-Type", "application/json")

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post %s: %v", url, err)
	}

	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}

	return resp.StatusCode, raw
}

// Nodes with explicit IDs seeded with bare addresses - the format the
// server documentation shows - must form one cluster: the same members
// everywhere, the same owners for every key, and every acknowledged write
// stored on the owners the ring names.
func TestDistMembershipHTTP_BareSeedsFormOneCluster(t *testing.T) {
	t.Parallel()

	ids := []string{"node-a", "node-b", "node-c"}
	nodes := startHTTPCluster(t, ids, func(id string, addrs map[string]string) []backend.DistMemoryOption {
		seeds := make([]string, 0, len(ids))

		for _, other := range ids {
			if other != id {
				seeds = append(seeds, addrs[other]) // a bare address, no `id@`
			}
		}

		return []backend.DistMemoryOption{
			backend.WithDistSeeds(seeds),
			backend.WithDistReplication(2),
			backend.WithDistHeartbeat(50*time.Millisecond, 150*time.Millisecond, 300*time.Millisecond),
			backend.WithDistGossipInterval(50 * time.Millisecond),
		}
	})

	requireAllSeeAllAlive(t, nodes, ids, "with bare seeds over HTTP")

	for id, dm := range nodes {
		if got := len(dm.Membership().List()); got != len(ids) {
			t.Fatalf("node %s lists %d members, want exactly %d: %s", id, got, len(ids), describeMembers(dm))
		}
	}

	ctx := context.Background()

	const writes = 150

	for i := range writes {
		key := fmt.Sprintf("bare-seed-key-%d", i)
		writer := nodes[ids[i%len(ids)]]

		err := writer.Set(ctx, &cache.Item{Key: key, Value: []byte("v")})
		if err != nil {
			t.Fatalf("write %q: %v", key, err)
		}

		requireHeldByOwners(t, nodes, writer, key)
	}
}

// startHTTPCluster allocates an address per ID and starts the nodes in
// order; optsFor receives the full address map so a node can be seeded
// with nodes that start after it.
func startHTTPCluster(
	t *testing.T,
	ids []string,
	optsFor func(id string, addrs map[string]string) []backend.DistMemoryOption,
) map[string]*backend.DistMemory {
	t.Helper()

	addrs := make(map[string]string, len(ids))
	for _, id := range ids {
		addrs[id] = AllocatePort(t)
	}

	nodes := make(map[string]*backend.DistMemory, len(ids))
	for _, id := range ids {
		nodes[id] = newHTTPMember(t, id, addrs[id], nil, optsFor(id, addrs)...)
	}

	return nodes
}

// requireHeldByOwners fails unless every owner the ring names for key
// holds it locally.
func requireHeldByOwners(t *testing.T, nodes map[string]*backend.DistMemory, writer *backend.DistMemory, key string) {
	t.Helper()

	for _, owner := range writer.Ring().Lookup(key) {
		if _, held := nodes[string(owner)].LocalItem(key); !held {
			t.Fatalf("acknowledged write %q is not stored on owner %s", key, owner)
		}
	}
}

// When a process comes back at the same address under another ID, the
// address still answers probes. The old ID must not live on because of
// that: the node that answers is not the one being asked for.
func TestDistMembershipHTTP_AnotherNodeAtTheAddressIsNotTheMember(t *testing.T) {
	t.Parallel()

	watcherAddr := AllocatePort(t)
	reusedAddr := AllocatePort(t)

	fast := []backend.DistMemoryOption{
		backend.WithDistHeartbeat(40*time.Millisecond, 120*time.Millisecond, 240*time.Millisecond),
		backend.WithDistGossipInterval(40 * time.Millisecond),
	}

	watcher := newHTTPMember(t, "watcher", watcherAddr, []string{"first@" + reusedAddr}, fast...)
	first := newHTTPMember(t, "first", reusedAddr, []string{"watcher@" + watcherAddr}, fast...)

	if !Eventually(settleTimeout, func() bool { return SeesAlive(watcher, "first") && SeesAlive(first, "watcher") }) {
		t.Fatalf("setup: the two nodes did not meet")
	}

	err := first.Stop(context.Background())
	if err != nil {
		t.Fatalf("stop the first process: %v", err)
	}

	second := newHTTPMember(t, "second", reusedAddr, []string{"watcher@" + watcherAddr}, fast...)

	settled := Eventually(settleTimeout, func() bool {
		oldState, oldKnown := MemberState(watcher, "first")

		return SeesAlive(watcher, "second") && SeesAlive(second, "watcher") && (!oldKnown || oldState == cluster.NodeDead)
	})
	if !settled {
		t.Fatalf("the node that left is still treated as a member: %s", describeMembers(watcher))
	}

	if got := watcher.Ring().Nodes(); got != 2 {
		t.Fatalf("ring: got %d nodes, want the watcher and the new process", got)
	}
}

// A draining node answers its peers: draining tells load balancers to
// stop sending traffic, it does not make the node dead.
func TestDistMembershipHTTP_DrainingNodeIsNotSuspected(t *testing.T) {
	t.Parallel()

	addrA := AllocatePort(t)
	addrB := AllocatePort(t)

	// A probe over a socket gets 50 ms here. At the speed of the other
	// tests it would get 15 ms, which a busy machine does not always
	// leave it, and a probe that runs out of time is a reason to suspect.
	steady := steadyDetectorOpts()

	a := newHTTPMember(t, "stays", addrA, []string{"drains@" + addrB}, steady...)
	b := newHTTPMember(t, "drains", addrB, []string{"stays@" + addrA}, steady...)

	if !Eventually(settleTimeout, func() bool { return SeesAlive(a, "drains") && SeesAlive(b, "stays") }) {
		t.Fatalf("setup: the two nodes did not meet")
	}

	err := b.Drain(context.Background())
	if err != nil {
		t.Fatalf("drain: %v", err)
	}

	if status := httpStatus(context.Background(), t, http.MethodGet, "http://"+addrB+"/health"); status != http.StatusServiceUnavailable {
		t.Fatalf("/health on a draining node: got %d, want 503 for load balancers", status)
	}

	// Several dead timeouts later the draining node is still a member in
	// good standing.
	time.Sleep(2 * steadyDeadAfter)

	const watchRounds = 30

	for range watchRounds {
		time.Sleep(steadyDeadAfter / watchRounds * 2)

		if !SeesAlive(a, "drains") {
			t.Fatalf("a draining node stopped being alive in its peer's view: %s", describeMembers(a))
		}
	}

	if m := a.Metrics(); m.NodesSuspect != 0 || m.NodesDead != 0 {
		t.Fatalf("a draining node was suspected %d times and removed %d times", m.NodesSuspect, m.NodesDead)
	}
}

// What arrives on the gossip route is not trusted to be well formed: an
// entry without an identity, without an address that can be dialed, or in a state
// the node does not know must not become a member.
func TestDistMembershipHTTP_MalformedGossipAddsNoMember(t *testing.T) {
	t.Parallel()

	addr := AllocatePort(t)
	dm := newHTTPMember(t, "careful", addr, nil)

	const somewhere = "10.0.0.9:7946"

	malformed := []backend.GossipMember{
		{},
		{ID: "", Address: somewhere, State: stateAlive, Incarnation: 1},
		{ID: "no-address", Address: "", State: stateAlive, Incarnation: 1},
		{ID: "no-port", Address: "10.0.0.9", State: stateAlive, Incarnation: 1},
		{ID: "not-a-state", Address: somewhere, State: "zombie", Incarnation: 1},
		{ID: "no-incarnation", Address: somewhere, State: stateAlive},
		{ID: "negative-age", Address: somewhere, State: "dead", Incarnation: 1, DeadForMs: -5},
		{ID: "impostor", Address: addr, State: stateAlive, Incarnation: 5},
	}

	status, body := postJSON(t, "http://"+addr+"/internal/gossip", malformed)
	if status != http.StatusOK {
		t.Fatalf("gossip status: got %d (%s)", status, body)
	}

	members := dm.Membership().List()
	if len(members) != 1 || members[0].ID != "careful" {
		t.Fatalf("malformed gossip created members: %s", describeMembers(dm))
	}

	// The answer is the node's own view: one exchange carries news both ways.
	var reply []backend.GossipMember

	err := json.Unmarshal(body, &reply)
	if err != nil {
		t.Fatalf("decode gossip reply %q: %v", body, err)
	}

	if len(reply) != 1 || reply[0].ID != "careful" || reply[0].State != stateAlive {
		t.Fatalf("gossip reply: got %+v, want the node itself", reply)
	}

	// A well-formed entry is accepted.
	status, _ = postJSON(t, "http://"+addr+"/internal/gossip", []backend.GossipMember{
		{ID: "real", Address: "127.0.0.1:1", State: stateAlive, Incarnation: 1},
	})
	if status != http.StatusOK {
		t.Fatalf("gossip status: got %d", status)
	}

	if _, known := MemberState(dm, "real"); !known {
		t.Fatalf("a well-formed member was rejected: %s", describeMembers(dm))
	}
}

// A node tells its peers where its client API is, and every member ends
// up knowing it for every other member.
func TestDistMembershipHTTP_APIAddressTravelsWithMembership(t *testing.T) {
	t.Parallel()

	ids := []string{"api-a", "api-b", "api-c"}
	apiURL := func(id string) string { return "http://" + id + ".example:8080" }

	// A chain of seeds: c only knows b, b only knows a. The API address
	// of a must still reach c.
	nodes := startHTTPCluster(t, ids, func(id string, addrs map[string]string) []backend.DistMemoryOption {
		opts := []backend.DistMemoryOption{
			backend.WithDistAPIURL(apiURL(id) + "/"), // the trailing slash is dropped
			backend.WithDistGossipInterval(40 * time.Millisecond),
		}

		if at := slices.Index(ids, id); at > 0 {
			opts = append(opts, backend.WithDistSeeds([]string{addrs[ids[at-1]]}))
		}

		return opts
	})

	everyoneKnows := func() bool {
		for _, dm := range nodes {
			for _, id := range ids {
				node, ok := dm.Membership().Get(cluster.NodeID(id))
				if !ok || node.APIURL != apiURL(id) {
					return false
				}
			}
		}

		return true
	}

	if !Eventually(settleTimeout, everyoneKnows) {
		logViews(t, nodes)
		t.Fatalf("API addresses did not reach every member")
	}
}
