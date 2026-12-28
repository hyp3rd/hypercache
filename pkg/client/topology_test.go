package client_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/client"
)

// TestTopology_RefreshUsesTheClientAPIRoute pins the route the refresh
// calls and what it takes from the answer: each member's advertised
// client API URL.
func TestTopology_RefreshUsesTheClientAPIRoute(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne, "node-2")
	seed := sc.nodes[0]
	c := newClient(t, []string{seed.server.URL})

	if got := c.Endpoints(); !slices.Equal(got, []string{seed.server.URL}) {
		t.Fatalf("Endpoints() before a refresh = %v, want the seed", got)
	}

	err := c.RefreshTopology(context.Background())
	if err != nil {
		t.Fatalf("RefreshTopology: %v", err)
	}

	if got := c.Endpoints(); !slices.Equal(got, sc.urls()) {
		t.Errorf("Endpoints() after a refresh = %v, want %v", got, sc.urls())
	}

	if got := seed.count("GET " + routeTopology); got != 1 {
		t.Errorf("the seed served %d topology requests, want 1", got)
	}

	if got := seed.count("GET " + routeMgmtMembers); got != 0 {
		t.Errorf("the client asked the client API for %s %d times; that route lives on the management port", routeMgmtMembers, got)
	}
}

// TestTopology_OlderServerKeepsTheSeeds pins the behavior against a
// server that predates the topology route: the refresh reports that the
// route is not served, and the client carries on with its seeds.
func TestTopology_OlderServerKeepsTheSeeds(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne, "node-2")
	for _, node := range sc.nodes {
		node.noTopology.Store(true)
		node.plainErrors.Store(true)
	}

	requireSeedsKeptWithoutTheRoute(t, sc)
}

// TestTopology_NodeWithoutTheRouteSaysSoWithACode is the same situation
// on a server that answers an unknown route in the error envelope, with
// the NO_ROUTE code: the client reads it as "this node does not serve
// the route", not as a missing key and not as a failed node.
func TestTopology_NodeWithoutTheRouteSaysSoWithACode(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne, "node-2")
	for _, node := range sc.nodes {
		node.noTopology.Store(true)
	}

	requireSeedsKeptWithoutTheRoute(t, sc)
}

// requireSeedsKeptWithoutTheRoute refreshes against a cluster that does
// not serve the topology route and checks the client reports that,
// keeps its seeds and goes on using every one of them.
func requireSeedsKeptWithoutTheRoute(t *testing.T, sc *stubCluster) {
	t.Helper()

	c := newClient(t, sc.urls())
	ctx := context.Background()

	err := c.RefreshTopology(ctx)
	if !errors.Is(err, client.ErrTopologyUnsupported) || errors.Is(err, client.ErrNotFound) {
		t.Errorf("RefreshTopology: want ErrTopologyUnsupported, got %v", err)
	}

	if got := c.Endpoints(); !slices.Equal(got, sc.urls()) {
		t.Errorf("Endpoints() = %v, want the seeds %v", got, sc.urls())
	}

	// Answering 404 on one route does not make a node unfit for the
	// others: every seed still takes its share of the calls.
	const calls = 20

	for range calls {
		err = c.Set(ctx, "k", []byte("v"), 0)
		if err != nil {
			t.Fatalf("Set after a refresh the servers do not support: %v", err)
		}
	}

	for _, node := range sc.nodes {
		if got := node.count("PUT " + routeCache); got == 0 {
			t.Errorf("%s served none of %d writes after answering 404 on the topology route", node.id, calls)
		}
	}
}

// TestTopology_SeedsStayAsTheLastResort pins that the seeds are never
// dropped: when every member a refresh reported has gone away, the
// client still reaches the cluster through the address it was given.
func TestTopology_SeedsStayAsTheLastResort(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, "seed", "member")
	seed, member := sc.node(t, "seed"), sc.node(t, "member")

	// The seed is a stable address in front of the cluster, not a member
	// itself: its answer lists only the member.
	seed.topology.Store(&topologyAnswer{
		NodeID: "member", Replication: 1, VirtualNodes: stubVirtualNodes,
		Members: []topologyMember{{ID: "member", URL: member.server.URL, State: stateAlive}},
	})

	c := newClient(t, []string{seed.server.URL})
	ctx := context.Background()

	err := c.RefreshTopology(ctx)
	if err != nil {
		t.Fatalf("RefreshTopology: %v", err)
	}

	want := []string{member.server.URL, seed.server.URL}
	if got := c.Endpoints(); !slices.Equal(got, want) {
		t.Fatalf("Endpoints() = %v, want the member first and the seed kept behind it: %v", got, want)
	}

	member.server.Close()

	_, err = c.Identity(ctx)
	if err != nil {
		t.Fatalf("Identity after the only member went away: %v (the seed is healthy)", err)
	}

	if seed.count("GET "+routeMe) != 1 {
		t.Error("the seed did not serve the call")
	}

	// The next refresh goes through the seed as well.
	err = c.RefreshTopology(ctx)
	if err != nil {
		t.Errorf("RefreshTopology through the seed: %v", err)
	}
}

// TestTopology_OneConfusedNodeCannotShrinkTheView pins that a single
// answer does not replace everything the client knows: a node that has
// lost sight of its peers reports itself as the whole cluster, and the
// client keeps the wider view its other sources give.
func TestTopology_OneConfusedNodeCannotShrinkTheView(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne, "node-2", "node-3")
	confused := sc.nodes[0]

	confused.topology.Store(&topologyAnswer{
		NodeID: confused.id, Replication: stubReplication, VirtualNodes: stubVirtualNodes,
		Members: []topologyMember{
			{ID: nodeOne, URL: confused.server.URL, State: stateAlive},
			{ID: "node-2", URL: sc.nodes[1].server.URL, State: stateDead},
			{ID: "node-3", URL: sc.nodes[2].server.URL, State: stateDead},
		},
	})

	c := newClient(t, sc.urls())
	ctx := context.Background()

	for round := range 6 {
		err := c.RefreshTopology(ctx)
		if err != nil {
			t.Fatalf("RefreshTopology %d: %v", round, err)
		}

		got := c.Endpoints()
		slices.Sort(got)

		want := sc.urls()
		slices.Sort(want)

		if !slices.Equal(got, want) {
			t.Fatalf("after refresh %d the view is %v, want all of %v", round, got, want)
		}
	}
}

// TestTopology_RefreshNeverLeavesNothingToDial pins the floor: whatever
// an answer says, the client can still dial its seeds afterwards.
func TestTopology_RefreshNeverLeavesNothingToDial(t *testing.T) {
	t.Parallel()

	answers := map[string][]topologyMember{
		"no members":           {},
		"every member dead":    {{ID: nodeOne, URL: "http://node-1.invalid:8080", State: stateDead}},
		"no member has a URL":  {{ID: nodeOne, State: stateAlive}, {ID: "node-2", State: stateSuspect}},
		"members without ids":  {{URL: "http://node-1.invalid:8080", State: stateAlive}},
		"unusable member URLs": {{ID: nodeOne, URL: "ftp://node-1.invalid", State: stateAlive}},
	}

	for name, members := range answers {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			sc := newStubCluster(t, "seed")
			seed := sc.nodes[0]
			seed.topology.Store(&topologyAnswer{
				NodeID: nodeOne, Replication: stubReplication, VirtualNodes: stubVirtualNodes, Members: members,
			})

			c := newClient(t, sc.urls())
			ctx := context.Background()

			// Whether such an answer is adopted or refused, the seed stays.
			_ = c.RefreshTopology(ctx)

			if got := c.Endpoints(); !slices.Equal(got, sc.urls()) {
				t.Fatalf("Endpoints() = %v, want the seed %v", got, sc.urls())
			}

			err := c.Set(ctx, "k", []byte("v"), 0)
			if err != nil {
				t.Errorf("Set after the refresh: %v", err)
			}
		})
	}
}

// TestTopology_PrefersAliveThenSuspectThenSeeds pins the dialing order
// a refresh establishes: members the cluster considers alive, then the
// ones it suspects, then the seeds. Dead members are not dialed.
func TestTopology_PrefersAliveThenSuspectThenSeeds(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, "seed", "alive", "suspect", "dead")
	seed, alive, suspect, dead := sc.node(t, "seed"), sc.node(t, "alive"), sc.node(t, "suspect"), sc.node(t, "dead")

	seed.topology.Store(&topologyAnswer{
		NodeID: "alive", Replication: 1, VirtualNodes: stubVirtualNodes,
		Members: []topologyMember{
			{ID: "dead", URL: dead.server.URL, State: stateDead},
			{ID: "suspect", URL: suspect.server.URL, State: stateSuspect},
			{ID: "alive", URL: alive.server.URL, State: stateAlive},
		},
	})

	c := newClient(t, []string{seed.server.URL})
	ctx := context.Background()

	err := c.RefreshTopology(ctx)
	if err != nil {
		t.Fatalf("RefreshTopology: %v", err)
	}

	want := []string{alive.server.URL, suspect.server.URL, seed.server.URL}
	if got := c.Endpoints(); !slices.Equal(got, want) {
		t.Fatalf("Endpoints() = %v, want alive, suspect, seed: %v", got, want)
	}

	// Each tier is used only once the one before it stops answering.
	for _, serving := range []*stubNode{alive, suspect, seed} {
		const calls = 5

		for range calls {
			_, err = c.Identity(ctx)
			if err != nil {
				t.Fatalf("Identity while %s should be serving: %v", serving.id, err)
			}
		}

		if got := serving.count("GET " + routeMe); got != calls {
			t.Errorf("%s served %d of %d calls", serving.id, got, calls)
		}

		serving.server.Close()
	}

	if got := len(dead.requests()); got != 0 {
		t.Errorf("the dead member received %d requests", got)
	}
}

// TestTopology_MemberURLsAreVetted pins what the client accepts as a
// member's address. It will send credentials there, so anything that is
// not a plain http(s) base URL is left out.
func TestTopology_MemberURLsAreVetted(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, "seed", "good")
	seed, good := sc.node(t, "seed"), sc.node(t, "good")

	withCredentials := url.URL{Scheme: "http", User: url.UserPassword("user", "word"), Host: "node-4.invalid:8080"}

	seed.topology.Store(&topologyAnswer{
		NodeID: "good", Replication: 1, VirtualNodes: stubVirtualNodes,
		Members: []topologyMember{
			{ID: "good", URL: good.server.URL + "/", State: stateAlive},
			{ID: "no-scheme", URL: "node-2.invalid:8080", State: stateAlive},
			{ID: "other-scheme", URL: "ftp://node-3.invalid", State: stateAlive},
			{ID: "credentials", URL: withCredentials.String(), State: stateAlive},
			{ID: "query", URL: "http://node-5.invalid:8080/?next=1", State: stateAlive},
			{ID: "garbage", URL: "http://node-6.invalid:80:80", State: stateAlive},
		},
	})

	c := newClient(t, []string{seed.server.URL})

	err := c.RefreshTopology(context.Background())
	if err != nil {
		t.Fatalf("RefreshTopology: %v", err)
	}

	want := []string{good.server.URL, seed.server.URL}
	if got := c.Endpoints(); !slices.Equal(got, want) {
		t.Errorf("Endpoints() = %v, want only the well-formed member and the seed: %v", got, want)
	}
}

// TestTopology_MemberNamedTwiceIsTakenOnce pins that an answer listing
// the same member twice does not put it on the ring, or in the dialing
// order, twice: the first row stands.
func TestTopology_MemberNamedTwiceIsTakenOnce(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, "seed", "first", "second")
	seed, first, second := sc.node(t, "seed"), sc.node(t, "first"), sc.node(t, "second")

	const twice = "listed-twice"

	seed.topology.Store(&topologyAnswer{
		NodeID: twice, Replication: 1, VirtualNodes: stubVirtualNodes,
		Members: []topologyMember{
			{ID: twice, URL: first.server.URL, State: stateAlive},
			{ID: twice, URL: second.server.URL, State: stateSuspect},
		},
	})

	c := newClient(t, []string{seed.server.URL})
	ctx := context.Background()

	err := c.RefreshTopology(ctx)
	if err != nil {
		t.Fatalf("RefreshTopology: %v", err)
	}

	want := []string{first.server.URL, seed.server.URL}
	if got := c.Endpoints(); !slices.Equal(got, want) {
		t.Fatalf("Endpoints() = %v, want the member once and the seed: %v", got, want)
	}

	err = c.Set(ctx, "k", []byte("v"), 0)
	if err != nil || first.count("PUT "+routeCache) != 1 {
		t.Errorf("Set: %v; the member's first address served %d writes, want 1", err, first.count("PUT "+routeCache))
	}
}

// TestTopology_PlaintextMembersAreRefusedWhenSeedsUseTLS pins that a
// topology answer cannot move a client off TLS: when every seed is
// https, a member advertising http is not dialed, because the request
// and its credentials would cross the network in the clear.
func TestTopology_PlaintextMembersAreRefusedWhenSeedsUseTLS(t *testing.T) {
	t.Parallel()

	plaintext := handlerServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"id": "plaintext"})
	})

	var seed *httptest.Server

	seed = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != routeTopology {
			writeJSON(w, http.StatusOK, map[string]any{"id": "tls-seed"})

			return
		}

		writeJSON(w, http.StatusOK, topologyAnswer{
			NodeID: "tls-seed", Replication: 1, VirtualNodes: stubVirtualNodes,
			Members: []topologyMember{
				{ID: "tls-seed", URL: seed.URL, State: stateAlive},
				{ID: "downgrade", URL: plaintext.URL, State: stateAlive},
			},
		})
	}))
	t.Cleanup(seed.Close)

	trusting := seed.Client()
	t.Cleanup(trusting.CloseIdleConnections)

	c := newClient(t, []string{seed.URL}, client.WithHTTPClient(trusting), client.WithBearerAuth("tok"))

	err := c.RefreshTopology(context.Background())
	if err != nil {
		t.Fatalf("RefreshTopology: %v", err)
	}

	if got := c.Endpoints(); !slices.Equal(got, []string{seed.URL}) {
		t.Errorf("Endpoints() = %v, want only the https seed %s", got, seed.URL)
	}
}

// TestTopology_BackgroundRefreshLearnsTheClusterAtStartup pins that
// enabling the refresh makes the client learn the cluster right away,
// not one interval later.
func TestTopology_BackgroundRefreshLearnsTheClusterAtStartup(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne, "node-2", "node-3")
	c := newClient(t, []string{sc.nodes[0].server.URL}, client.WithTopologyRefresh(time.Hour))

	eventually(t, 5*time.Second, func() bool { return len(c.Endpoints()) == len(sc.nodes) },
		"the client learns every member without waiting for the refresh interval")
}

// TestTopology_OnlyMembersOnTheRingAreUsed pins which members the client
// takes from a topology answer: the ones the cluster keeps on its ring,
// alive or suspected. A member in any other state, dead or one this
// client has no name for, owns no keys on the nodes; placing it on the
// client's ring would send calls to a node that is gone.
func TestTopology_OnlyMembersOnTheRingAreUsed(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne, "node-2", "node-3")

	sc.nodes[0].topology.Store(&topologyAnswer{
		NodeID: nodeOne, Replication: stubReplication, VirtualNodes: stubVirtualNodes,
		Members: []topologyMember{
			{ID: nodeOne, URL: sc.nodes[0].server.URL, State: stateAlive},
			{ID: "node-2", URL: sc.nodes[1].server.URL, State: stateAlive},
			{ID: "node-3", URL: sc.nodes[2].server.URL, State: "left"},
		},
	})

	c := newClient(t, []string{sc.nodes[0].server.URL})

	err := c.RefreshTopology(context.Background())
	if err != nil {
		t.Fatalf("RefreshTopology: %v", err)
	}

	got := c.Endpoints()
	slices.Sort(got)

	want := []string{sc.nodes[0].server.URL, sc.nodes[1].server.URL}
	slices.Sort(want)

	if !slices.Equal(got, want) {
		t.Fatalf("Endpoints() = %v, want only the two members on the ring: %v", got, want)
	}
}
