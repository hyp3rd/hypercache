package tests

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// Timings for membership tests: fast enough to finish in well under a
// second per phase, with the same ratios the server uses (suspect after
// three heartbeats, dead after six).
const (
	testHeartbeat    = 20 * time.Millisecond
	testSuspectAfter = 3 * testHeartbeat
	testDeadAfter    = 6 * testHeartbeat
	// settleTimeout is how long a test waits for the cluster to reach a
	// state it is expected to reach.
	settleTimeout = 10 * time.Second

	// The timings of the tests that require no healthy member ever to
	// be suspected. A probe may take half a heartbeat, and a node
	// suspects a member whose probe ran out of time: at test speed that
	// is 10 ms, which a busy machine does not always grant a goroutine,
	// and the suspicion that follows is the detector doing its job. With
	// these a probe has 50 ms, and the ratios are the same.
	steadyHeartbeat    = 100 * time.Millisecond
	steadySuspectAfter = 3 * steadyHeartbeat
	steadyDeadAfter    = 6 * steadyHeartbeat
)

// steadyDetectorOpts enables the failure detector and gossip at a speed
// that leaves a probe time to finish on a busy machine.
func steadyDetectorOpts(extra ...backend.DistMemoryOption) []backend.DistMemoryOption {
	return append([]backend.DistMemoryOption{
		backend.WithDistHeartbeat(steadyHeartbeat, steadySuspectAfter, steadyDeadAfter),
		backend.WithDistGossipInterval(steadyHeartbeat),
	}, extra...)
}

// detectorOpts enables the failure detector and gossip at test speed.
func detectorOpts(extra ...backend.DistMemoryOption) []backend.DistMemoryOption {
	return append([]backend.DistMemoryOption{
		backend.WithDistHeartbeat(testHeartbeat, testSuspectAfter, testDeadAfter),
		backend.WithDistGossipInterval(testHeartbeat),
	}, extra...)
}

// seedsExcept lists every other node as an `id@addr` seed.
func seedsExcept(self string, ids ...string) []string {
	out := make([]string, 0, len(ids))

	for _, id := range ids {
		if id != self {
			out = append(out, id+"@"+SplitNodeAddr(id))
		}
	}

	return out
}

// startSplitCluster starts one node per ID on the network, each seeded
// with all the others, and returns once every node is ready: a node
// still catching up does not answer reads for its peers, and a test that
// read at once would be measuring the cluster's first milliseconds.
func startSplitCluster(t *testing.T, net *SplitNetwork, ids []string, opts ...backend.DistMemoryOption) map[string]*backend.DistMemory {
	t.Helper()

	nodes := make(map[string]*backend.DistMemory, len(ids))
	for _, id := range ids {
		nodes[id] = net.AddNode(t, id, seedsExcept(id, ids...), opts...)
	}

	for _, id := range ids {
		WaitReady(t, nodes[id])
	}

	return nodes
}

func requireAllSeeAllAlive(t *testing.T, nodes map[string]*backend.DistMemory, ids []string, when string) {
	t.Helper()

	converged := Eventually(settleTimeout, func() bool {
		for _, dm := range nodes {
			if !SeesAlive(dm, ids...) || dm.Ring().Nodes() != len(ids) {
				return false
			}
		}

		return true
	})
	if !converged {
		logViews(t, nodes)
		t.Fatalf("%s: the cluster did not converge on %d alive members", when, len(ids))
	}
}

func describeMembers(dm *backend.DistMemory) string {
	var out strings.Builder

	for _, n := range dm.Membership().List() {
		fmt.Fprintf(&out, "%s=%s@%d ", n.ID, n.State, n.Incarnation)
	}

	return out.String()
}

// logViews prints every node's view, for a failing test.
func logViews(t *testing.T, nodes map[string]*backend.DistMemory) {
	t.Helper()

	for id, dm := range nodes {
		t.Logf("view of %s: %s (ring %d)", id, describeMembers(dm), dm.Ring().Nodes())
	}
}

// deadEverywhere reports whether every node holds id dead (or has already
// forgotten it) and has a ring of ringSize nodes.
func deadEverywhere(nodes map[string]*backend.DistMemory, id string, ringSize int) bool {
	for _, dm := range nodes {
		state, known := MemberState(dm, id)
		if known && state != cluster.NodeDead {
			return false
		}

		if dm.Ring().Nodes() != ringSize {
			return false
		}
	}

	return true
}

// requireSameOwners fails unless every node places the sample keys on the
// same owners in the same order.
func requireSameOwners(t *testing.T, nodes map[string]*backend.DistMemory, reference string) {
	t.Helper()

	const sampleKeys = 200

	for i := range sampleKeys {
		key := fmt.Sprintf("key-%d", i)
		want := nodes[reference].Ring().Lookup(key)

		for id, dm := range nodes {
			if got := dm.Ring().Lookup(key); !slices.Equal(got, want) {
				t.Fatalf("node %s places %q on %v, %s on %v", id, key, got, reference, want)
			}
		}
	}
}

// bareSeedsExcept lists every other node as a bare address.
func bareSeedsExcept(self string, ids ...string) []string {
	out := make([]string, 0, len(ids))

	for _, id := range ids {
		if id != self {
			out = append(out, SplitNodeAddr(id))
		}
	}

	return out
}

// A node cut off for longer than the dead timeout is declared dead by the
// rest of the cluster and declares the rest dead itself. When the network
// heals, both sides must find each other again and end with one cluster.
func TestDistMembership_PartitionedNodeRejoinsAfterHeal(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"a", "b", "c"}
	nodes := startSplitCluster(t, net, ids, detectorOpts(backend.WithDistReplication(2))...)

	requireAllSeeAllAlive(t, nodes, ids, "before the partition")

	net.Isolate("c", "a", "b")

	split := Eventually(settleTimeout, func() bool {
		cOnA, _ := MemberState(nodes["a"], "c")
		cOnB, _ := MemberState(nodes["b"], "c")
		aOnC, _ := MemberState(nodes["c"], "a")
		bOnC, _ := MemberState(nodes["c"], "b")

		return cOnA == cluster.NodeDead && cOnB == cluster.NodeDead && aOnC == cluster.NodeDead && bOnC == cluster.NodeDead
	})
	if !split {
		t.Fatalf("the two sides never declared each other dead: a=[%s] c=[%s]", describeMembers(nodes["a"]), describeMembers(nodes["c"]))
	}

	if got := nodes["c"].Ring().Nodes(); got != 1 {
		t.Fatalf("isolated node's ring: got %d nodes, want itself only", got)
	}

	net.Heal()

	requireAllSeeAllAlive(t, nodes, ids, "after the partition healed")

	// The cluster is one again: a write accepted by the returning node is
	// visible from the others.
	ctx := context.Background()

	err := nodes["c"].Set(ctx, &cache.Item{Key: "after-heal", Value: []byte("written-on-c")})
	if err != nil {
		t.Fatalf("write on the rejoined node: %v", err)
	}

	if _, found := nodes["a"].Get(ctx, "after-heal"); !found {
		t.Fatalf("a write on the rejoined node is not visible from the rest of the cluster")
	}
}

// A crashed member must end up dead in every view and stay dead: members
// that still list it as alive must not talk the others into taking it
// back.
func TestDistMembership_DeadMemberIsNotResurrectedByGossip(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"n1", "n2", "n3", "n4", "n5", "n6"}
	nodes := startSplitCluster(t, net, ids, detectorOpts(backend.WithDistReplication(3))...)

	requireAllSeeAllAlive(t, nodes, ids, "at start")

	net.Crash(nodes["n6"])
	delete(nodes, "n6")

	survivors := len(ids) - 1

	if !Eventually(settleTimeout, func() bool { return deadEverywhere(nodes, "n6", survivors) }) {
		t.Fatalf("the crashed member was not declared dead everywhere")
	}

	// Keep watching through many gossip rounds: the verdict must hold.
	const rounds = 40

	for range rounds {
		time.Sleep(testHeartbeat)

		if !deadEverywhere(nodes, "n6", survivors) {
			logViews(t, nodes)
			t.Fatalf("the crashed member came back in some view")
		}
	}
}

// With heartbeat sampling a member may go without a probe for longer than the
// dead timeout. That alone must never get a healthy member suspected.
func TestDistMembership_SamplingDoesNotSuspectHealthyMembers(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"s1", "s2", "s3", "s4", "s5", "s6", "s7", "s8"}

	// One probe per tick: with seven peers each waits for a probe for about
	// seven ticks, longer than the six-tick dead timeout.
	nodes := startSplitCluster(t, net, ids, steadyDetectorOpts(backend.WithDistHeartbeatSample(1))...)

	requireAllSeeAllAlive(t, nodes, ids, "at start")

	// Long enough for every member to go without a probe past the dead
	// timeout several times over.
	const watchFor = 8 * steadyDeadAfter

	time.Sleep(watchFor)

	for id, dm := range nodes {
		m := dm.Metrics()
		if m.NodesSuspect != 0 || m.NodesDead != 0 {
			t.Fatalf("node %s suspected %d and removed %d healthy members: %s", id, m.NodesSuspect, m.NodesDead, describeMembers(dm))
		}

		if !SeesAlive(dm, ids...) {
			t.Fatalf("node %s no longer sees every member alive: %s", id, describeMembers(dm))
		}
	}
}

// Members that swallow probes without answering must not slow the
// detector down so much that the healthy members time out with them.
func TestDistMembership_UnresponsiveMembersDoNotTakeHealthyOnesDown(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"h1", "h2", "h3", "h4", "h5", "h6"}
	hung := []string{"h4", "h5", "h6"}
	healthy := []string{"h1", "h2", "h3"}
	nodes := startSplitCluster(t, net, ids, detectorOpts()...)

	requireAllSeeAllAlive(t, nodes, ids, "at start")

	for _, id := range hung {
		net.Hang(id)
	}

	observer := nodes["h1"]

	allHungDead := Eventually(settleTimeout, func() bool {
		for _, id := range hung {
			if state, _ := MemberState(observer, id); state != cluster.NodeDead {
				return false
			}
		}

		return true
	})
	if !allHungDead {
		t.Fatalf("unresponsive members were not declared dead: %s", describeMembers(observer))
	}

	if !SeesAlive(observer, healthy...) {
		t.Fatalf("healthy members were taken down with the unresponsive ones: %s", describeMembers(observer))
	}

	if got := observer.Ring().Nodes(); got != len(healthy) {
		t.Fatalf("ring: got %d nodes, want the %d healthy ones", got, len(healthy))
	}
}

// A node that is wrongly suspected must be able to clear the suspicion.
// It can only do so by out-bidding the claim, so its incarnation must end
// above the one the suspicion was raised at.
func TestDistMembership_SuspectedNodeRefutes(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"r1", "r2", "r3"}
	nodes := startSplitCluster(t, net, ids, detectorOpts()...)

	requireAllSeeAllAlive(t, nodes, ids, "at start")

	before, _ := nodes["r1"].Membership().Get("r2")

	// r1 comes to suspect r2 although r2 is perfectly reachable.
	nodes["r1"].Membership().Mark("r2", cluster.NodeSuspect)

	cleared := Eventually(settleTimeout, func() bool {
		for _, dm := range nodes {
			node, known := dm.Membership().Get("r2")
			if !known || node.State != cluster.NodeAlive || node.Incarnation <= before.Incarnation {
				return false
			}
		}

		return true
	})
	if !cleared {
		logViews(t, nodes)
		t.Fatalf("the suspicion about a healthy node was not refuted everywhere")
	}

	if m := nodes["r1"].Metrics(); m.NodesDead != 0 {
		t.Fatalf("a healthy node was declared dead")
	}
}

// A peer reporting a member dead may have been on the wrong side of a
// partition. A node that can reach the member itself must not drop it
// from its ring on that word alone.
func TestDistMembership_DeathNoticeAboutReachableMemberIsChecked(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"d1", "d2", "d3"}

	// A long dead timeout: if d3 leaves any ring during this test it is
	// because the death notice was taken at face value.
	nodes := startSplitCluster(t, net, ids,
		backend.WithDistHeartbeat(testHeartbeat, testSuspectAfter, time.Hour),
		backend.WithDistGossipInterval(testHeartbeat),
	)

	requireAllSeeAllAlive(t, nodes, ids, "at start")

	target, _ := nodes["d1"].Membership().Get("d3")

	// d2 tells d1 that d3 is dead.
	notice := []backend.GossipMember{{
		ID: "d3", Address: SplitNodeAddr("d3"), State: "dead", Incarnation: target.Incarnation,
	}}

	_, err := (&splitTransport{net: net, self: "d2"}).Gossip(context.Background(), "d1", notice)
	if err != nil {
		t.Fatalf("deliver the death notice: %v", err)
	}

	if state, _ := MemberState(nodes["d1"], "d3"); state == cluster.NodeDead {
		t.Fatalf("a reachable member was dropped on a peer's word")
	}

	if got := nodes["d1"].Ring().Nodes(); got != len(ids) {
		t.Fatalf("ring: got %d nodes, want %d", got, len(ids))
	}

	// d3 is reachable, so it hears of the claim and refutes it.
	requireAllSeeAllAlive(t, nodes, ids, "after the death notice")

	after, _ := nodes["d1"].Membership().Get("d3")
	if after.Incarnation <= target.Incarnation {
		t.Fatalf("the member did not out-bid the death notice: incarnation %d -> %d", target.Incarnation, after.Incarnation)
	}
}

// A seed written as a bare address names nobody. The node must learn who
// listens there instead of inventing a member, and end with the same
// members and the same ring as everybody else.
func TestDistMembership_BareSeedsResolveToRealMembers(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"alpha", "beta", "gamma"}
	nodes := make(map[string]*backend.DistMemory, len(ids))

	for _, id := range ids {
		nodes[id] = net.AddNode(t, id, bareSeedsExcept(id, ids...), detectorOpts(backend.WithDistReplication(2))...)
	}

	requireAllSeeAllAlive(t, nodes, ids, "with bare seeds")

	for id, dm := range nodes {
		if got := len(dm.Membership().List()); got != len(ids) {
			t.Fatalf("node %s lists %d members, want exactly %d: %s", id, got, len(ids), describeMembers(dm))
		}
	}

	requireSameOwners(t, nodes, "alpha")
}

// A seed that is not up when the node starts must be found once it is.
func TestDistMembership_SeedThatStartsLaterIsFound(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()

	early := net.AddNode(t, "early", []string{SplitNodeAddr("late")}, detectorOpts()...)

	if got := len(early.Membership().List()); got != 1 {
		t.Fatalf("a member was invented for a seed that is not up: %s", describeMembers(early))
	}

	// The late node knows nobody; only the early node's retries connect them.
	late := net.AddNode(t, "late", nil, detectorOpts()...)

	found := Eventually(settleTimeout, func() bool {
		return SeesAlive(early, "late") && SeesAlive(late, "early")
	})
	if !found {
		t.Fatalf("the late seed was never found: early=[%s] late=[%s]", describeMembers(early), describeMembers(late))
	}
}

// A node that restarts loses its incarnation and starts again at one,
// while its peers remember it at a higher one, possibly as dead. Its own
// claim is then older than what they hold and is ignored; it must notice
// and out-bid what they remember.
func TestDistMembership_RestartedNodeOutbidsItsOwnPast(t *testing.T) {
	t.Parallel()

	net := NewSplitNetwork()
	ids := []string{"p1", "p2", "p3"}
	nodes := startSplitCluster(t, net, ids, detectorOpts()...)

	requireAllSeeAllAlive(t, nodes, ids, "at start")

	// Give p3 a history: it refutes a suspicion a few times.
	for range 3 {
		before, _ := nodes["p1"].Membership().Get("p3")

		nodes["p1"].Membership().Mark("p3", cluster.NodeSuspect)

		refuted := Eventually(settleTimeout, func() bool {
			node, _ := nodes["p1"].Membership().Get("p3")

			return node.State == cluster.NodeAlive && node.Incarnation > before.Incarnation
		})
		if !refuted {
			t.Fatalf("setup: p3 did not refute")
		}
	}

	net.Crash(nodes["p3"])

	dead := Eventually(settleTimeout, func() bool {
		s1, _ := MemberState(nodes["p1"], "p3")
		s2, _ := MemberState(nodes["p2"], "p3")

		return s1 == cluster.NodeDead && s2 == cluster.NodeDead
	})
	if !dead {
		t.Fatalf("the crashed node was not declared dead")
	}

	remembered, _ := nodes["p1"].Membership().Get("p3")
	if remembered.Incarnation < 2 {
		t.Fatalf("setup: expected p3 to be remembered above incarnation 1, got %d", remembered.Incarnation)
	}

	// The process comes back with no memory of its past.
	nodes["p3"] = net.AddNode(t, "p3", seedsExcept("p3", ids...), detectorOpts()...)

	requireAllSeeAllAlive(t, nodes, ids, "after the restart")

	back, _ := nodes["p1"].Membership().Get("p3")
	if back.Incarnation <= remembered.Incarnation {
		t.Fatalf("the restarted node did not out-bid its past: %d -> %d", remembered.Incarnation, back.Incarnation)
	}
}

// A member declared dead is remembered for the retention time, then
// forgotten.
func TestDistMembership_DeadMemberIsForgottenAfterRetention(t *testing.T) {
	t.Parallel()

	const retention = 10 * testDeadAfter

	net := NewSplitNetwork()
	ids := []string{"k1", "k2", "k3"}
	nodes := startSplitCluster(t, net, ids, detectorOpts(backend.WithDistDeadMemberRetention(retention))...)

	requireAllSeeAllAlive(t, nodes, ids, "at start")

	net.Crash(nodes["k3"])

	observer := nodes["k1"]

	if !Eventually(settleTimeout, func() bool {
		state, known := MemberState(observer, "k3")

		return known && state == cluster.NodeDead
	}) {
		t.Fatalf("the crashed member was not declared dead")
	}

	// Declared dead is one event, forgotten is another, later one: the
	// two counters used to move together at the first.
	requireDeathCounters(t, observer, "after the death", deathCounters{listedDead: 1, declaredDead: 1})

	// Forgotten means forgotten by every node at once, and for good. A
	// node that forgot it must not learn it again from one that has not
	// yet, or the record would go round forever.
	survivors := []*backend.DistMemory{nodes["k1"], nodes["k2"]}

	forgottenEverywhere := func() bool {
		for _, dm := range survivors {
			if _, known := MemberState(dm, "k3"); known {
				return false
			}
		}

		return true
	}

	if !Eventually(settleTimeout, forgottenEverywhere) {
		t.Fatalf("the dead member was never forgotten: k1=[%s] k2=[%s]", describeMembers(nodes["k1"]), describeMembers(nodes["k2"]))
	}

	requireDeathCounters(t, observer, "after the retention", deathCounters{declaredDead: 1, forgotten: 1})

	const rounds = 30

	for range rounds {
		time.Sleep(testHeartbeat)

		if !forgottenEverywhere() {
			t.Fatalf("the forgotten member came back: k1=[%s] k2=[%s]", describeMembers(nodes["k1"]), describeMembers(nodes["k2"]))
		}
	}
}

// deathCounters is what a node reports about members that died.
type deathCounters struct {
	listedDead   int64 // members currently listed as dead
	declaredDead int64 // deaths declared so far
	forgotten    int64 // dead members forgotten so far
}

// readDeathCounters returns what a node reports about members that died.
func readDeathCounters(dm *backend.DistMemory) deathCounters {
	m := dm.Metrics()

	return deathCounters{listedDead: m.MembersDead, declaredDead: m.NodesDead, forgotten: m.NodesRemoved}
}

// requireDeathCounters fails the test unless the node comes to report
// want. A node counts a death, and a forgotten member, a moment after
// the change shows in its membership, so a test that has just seen the
// change waits for the count instead of reading it at once.
func requireDeathCounters(t *testing.T, dm *backend.DistMemory, when string, want deathCounters) {
	t.Helper()

	if !Eventually(settleTimeout, func() bool { return readDeathCounters(dm) == want }) {
		t.Fatalf("%s: got %+v, want %+v", when, readDeathCounters(dm), want)
	}
}

// A death notice carries how long ago the death was declared. A node that
// hears of it late keeps counting from the original date, and does not
// learn at all of a death old enough that it would already have forgotten
// it - otherwise two nodes that forget at slightly different moments
// teach the record back to each other without end.
func TestDistMembership_DeathNoticeKeepsItsAge(t *testing.T) {
	t.Parallel()

	const retention = time.Minute

	net := NewSplitNetwork()
	node := net.AddNode(t, "listener", nil, backend.WithDistDeadMemberRetention(retention))
	sender := &splitTransport{net: net, self: "someone"}

	deliver := func(id string, deadFor time.Duration) {
		t.Helper()

		_, err := sender.Gossip(context.Background(), "listener", []backend.GossipMember{{
			ID: id, Address: SplitNodeAddr(id), State: "dead", Incarnation: 3, DeadForMs: deadFor.Milliseconds(),
		}})
		if err != nil {
			t.Fatalf("deliver the death notice about %s: %v", id, err)
		}
	}

	deliver("died-recently", 20*time.Second)

	recent, known := node.Membership().Get("died-recently")
	if !known || recent.State != cluster.NodeDead {
		t.Fatalf("a recent death was not recorded: %s", describeMembers(node))
	}

	if age := time.Since(recent.StateSince); age < 19*time.Second || age > 25*time.Second {
		t.Fatalf("the record is dated %v ago, want about the 20s the notice claimed", age)
	}

	deliver("died-long-ago", 2*retention)

	if _, known := node.Membership().Get("died-long-ago"); known {
		t.Fatalf("a death older than the retention was learned again: %s", describeMembers(node))
	}

	// What this node tells others keeps the same date.
	reply, err := sender.Gossip(context.Background(), "listener", nil)
	if err != nil {
		t.Fatalf("read the node's view: %v", err)
	}

	for _, m := range reply {
		if m.ID == "died-recently" && m.DeadForMs < (19*time.Second).Milliseconds() {
			t.Fatalf("the death is passed on as %dms old, want about 20s", m.DeadForMs)
		}
	}
}
