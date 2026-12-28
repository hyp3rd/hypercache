package cluster

import (
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// memberAddr is the address used where a test does not care which, and
// memberAddrC the address of the member named "c".
const (
	memberAddr  = "a:1"
	memberAddrC = "c:1"
)

// TestMembership_OnStateChange_FiresAfterMutation pins the
// "observers run AFTER the lock is released and the mutation is
// committed" contract. An observer reading via List() must see
// the new state, not the pre-mutation state — verifying we don't
// invoke observers from inside the mutex.
func TestMembership_OnStateChange_FiresAfterMutation(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())
	m.Upsert(NewNode("n1", "127.0.0.1:7946"))

	var (
		seenState   NodeState
		seenVersion uint64
		seenList    []*Node
	)

	m.OnStateChange(func(_ NodeID, state NodeState, version uint64) {
		seenState = state
		seenVersion = version
		// List() takes the membership read-lock. If observers
		// were invoked from inside the write lock, this would
		// deadlock. The test passing means the lock IS released
		// before observers fire.
		seenList = m.List()
	})

	m.Mark("n1", NodeSuspect)

	if seenState != NodeSuspect {
		t.Errorf("observer state: got %v, want NodeSuspect", seenState)
	}

	if seenVersion == 0 {
		t.Errorf("observer version: got 0, want > 0")
	}

	if len(seenList) != 1 || seenList[0].State != NodeSuspect {
		t.Errorf("observer list reflects pre-mutation state; got %+v", seenList)
	}
}

// TestMembership_OnStateChange_FiresOnUpsertAndRemove covers the
// non-Mark mutation paths. Upsert is the gossip-driven
// "node-discovered" path; Remove is the "post-deadAfter prune"
// path. Both must reach observers so an SSE consumer sees the
// full lifecycle, not just suspect/alive transitions.
func TestMembership_OnStateChange_FiresOnUpsertAndRemove(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())

	type seen struct {
		id      NodeID
		state   NodeState
		version uint64
	}

	var events []seen

	m.OnStateChange(func(id NodeID, state NodeState, version uint64) {
		events = append(events, seen{id, state, version})
	})

	m.Upsert(NewNode("n1", "127.0.0.1:7946"))
	m.Mark("n1", NodeSuspect)
	m.Remove("n1")

	if len(events) != 3 {
		t.Fatalf("got %d events, want 3 (upsert+mark+remove)", len(events))
	}

	wantStates := []NodeState{NodeAlive, NodeSuspect, NodeDead}
	for i, e := range events {
		if e.id != "n1" {
			t.Errorf("event %d: id %q, want n1", i, e.id)
		}

		if e.state != wantStates[i] {
			t.Errorf("event %d: state %v, want %v", i, e.state, wantStates[i])
		}

		if i > 0 && e.version <= events[i-1].version {
			t.Errorf("event %d: version %d not > previous %d", i, e.version, events[i-1].version)
		}
	}
}

// TestMembership_OnStateChange_NoEventOnNoOpMark guards against
// emitting events for mutations that didn't actually mutate.
// Marking a non-existent node returns false and must NOT fire
// observers — an SSE consumer would otherwise see ghost
// "transitioned to suspect" events for nodes that never existed.
func TestMembership_OnStateChange_NoEventOnNoOpMark(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())

	var fired atomic.Int32

	m.OnStateChange(func(_ NodeID, _ NodeState, _ uint64) {
		fired.Add(1)
	})

	if m.Mark("ghost", NodeSuspect) {
		t.Fatal("Mark on non-existent node returned true")
	}

	if got := fired.Load(); got != 0 {
		t.Errorf("observer fired %d times for no-op Mark, want 0", got)
	}

	// Same shape for a no-op Remove.
	if m.Remove("ghost") {
		t.Fatal("Remove on non-existent node returned true")
	}

	if got := fired.Load(); got != 0 {
		t.Errorf("observer fired %d times for no-op Remove, want 0", got)
	}
}

// TestMembership_OnStateChange_MultipleObservers covers the
// fan-out path — multiple registered observers all see every
// mutation, in registration order. The cache binary registers
// (1) the SSE event-bus publisher and (2) potentially metrics
// counters; both need to fire on every event.
func TestMembership_OnStateChange_MultipleObservers(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())
	m.Upsert(NewNode("n1", "127.0.0.1:7946"))

	var firstCalls, secondCalls int32

	m.OnStateChange(func(_ NodeID, _ NodeState, _ uint64) {
		atomic.AddInt32(&firstCalls, 1)
	})
	m.OnStateChange(func(_ NodeID, _ NodeState, _ uint64) {
		atomic.AddInt32(&secondCalls, 1)
	})

	m.Mark("n1", NodeSuspect)
	m.Mark("n1", NodeAlive)

	if got := atomic.LoadInt32(&firstCalls); got != 2 {
		t.Errorf("first observer: %d calls, want 2", got)
	}

	if got := atomic.LoadInt32(&secondCalls); got != 2 {
		t.Errorf("second observer: %d calls, want 2", got)
	}
}

// TestMembership_OnStateChange_DoesNotBlockMutation pins the
// "slow observer doesn't backpressure the heartbeat loop" claim.
// Mutation must complete (and Version() must reflect the new
// value) before the observer's blocking work finishes.
//
// The Membership package itself doesn't promise the observer is
// async — but it DOES promise the lock is released before the
// observer runs. So a different goroutine acquiring the lock
// during the slow observer must succeed without waiting on the
// observer.
func TestMembership_OnStateChange_DoesNotBlockMutation(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())
	m.Upsert(NewNode("n1", "127.0.0.1:7946"))

	releaseObserver := make(chan struct{})
	observerEntered := make(chan struct{})
	// Observer fires on every mutation; only the FIRST invocation
	// should block. Subsequent invocations (e.g. the concurrent
	// Upsert below) must return promptly so the test's own
	// orchestration mutations don't deadlock.
	var fired atomic.Int32

	m.OnStateChange(func(_ NodeID, _ NodeState, _ uint64) {
		if fired.Add(1) == 1 {
			close(observerEntered)
			<-releaseObserver
		}
	})

	var wg sync.WaitGroup

	wg.Go(func() {
		m.Mark("n1", NodeSuspect)
	})

	<-observerEntered // observer is now stuck on the Mark call

	// While the observer blocks, another mutation should still
	// be able to take the lock — proving the lock isn't held
	// during observer invocation.
	m.Upsert(NewNode("n2", "127.0.0.1:7947"))

	if len(m.List()) != 2 {
		t.Errorf("expected 2 nodes after concurrent Upsert, got %d", len(m.List()))
	}

	close(releaseObserver)
	wg.Wait()
}

// TestMembership_Mark_NoBumpOnSameState pins the
// transition-only-bump contract: Mark() must NOT increment a node's
// incarnation when the requested state matches the current state.
// Without this rule, steady-state heartbeat success paths
// (evaluateLiveness → Mark(peer, Alive)) inflate the counter once
// per probe — operators saw incarnation values in the thousands
// after a few hours of normal operation. Incarnation is owned by
// the node itself in SWIM; observers should not churn it.
func TestMembership_Mark_NoBumpOnSameState(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())
	m.Upsert(NewNode("n1", "127.0.0.1:7946"))

	before := m.List()[0].Incarnation

	// Repeat the same Mark a few times — this models the
	// "successful probe every second" pattern that drove the bug.
	for range 50 {
		m.Mark("n1", NodeAlive)
	}

	after := m.List()[0].Incarnation
	if after != before {
		t.Errorf("incarnation churned on same-state Mark: before=%d after=%d (want stable)",
			before, after)
	}
}

// TestMembership_Mark_SameStateIsFullNoOp pins the rest of the
// no-op-Mark contract beyond just incarnation: when state matches
// the current value, the membership version vector must NOT
// advance and registered observers must NOT fire. Without this
// rule, every successful heartbeat probe bumps the version
// counter once per peer per interval — a 5-node cluster running
// for a few hours showed MembershipVersion past 4,800 even though
// no nodes had actually changed state. Cascading effects: gossip
// fans out spurious "version went up" deltas, SSE consumers see
// constant "members" event spam, and the metric stops being
// useful as a real-membership-change indicator.
func TestMembership_Mark_SameStateIsFullNoOp(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())
	m.Upsert(NewNode("n1", "127.0.0.1:7946"))

	var fired atomic.Int32

	m.OnStateChange(func(_ NodeID, _ NodeState, _ uint64) {
		fired.Add(1)
	})

	// Capture the version baseline after the Upsert above.
	versionBefore := m.Version()

	// Pound on Mark with the existing state. Models the steady
	// "probe succeeded again" pattern that drove the bug.
	for range 100 {
		m.Mark("n1", NodeAlive)
	}

	if got := m.Version(); got != versionBefore {
		t.Errorf("Version drifted on same-state Mark: before=%d after=%d (want stable)",
			versionBefore, got)
	}

	if got := fired.Load(); got != 0 {
		t.Errorf("observer fired %d times for same-state Mark, want 0", got)
	}

	// Sanity: LastSeen still refreshes so the suspect-timeout
	// machinery sees probes. We can't assert exact wall-clock
	// values cleanly here, but we can assert it advanced past the
	// Upsert moment by being non-zero.
	if m.List()[0].LastSeen.IsZero() {
		t.Errorf("LastSeen wasn't refreshed by same-state Mark")
	}
}

// TestMembership_Mark_KeepsIncarnation pins who owns an incarnation: the
// member it describes, and nobody else. An observer that raised it on a
// state change would publish its suspicion at an incarnation the suspected
// member has not reached, and the member's refutation (its own incarnation
// plus one) would only tie with the suspicion instead of overriding it.
func TestMembership_Mark_KeepsIncarnation(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())
	m.Upsert(NewNode("n1", "127.0.0.1:7946"))

	before := m.List()[0].Incarnation

	for _, state := range []NodeState{NodeSuspect, NodeAlive, NodeSuspect, NodeDead, NodeAlive} {
		m.Mark("n1", state)

		got := m.List()[0]
		if got.State != state {
			t.Fatalf("state after Mark(%v): got %v", state, got.State)
		}

		if got.Incarnation != before {
			t.Fatalf("Mark(%v) changed the incarnation: %d -> %d", state, before, got.Incarnation)
		}
	}
}

// TestMembership_Refute_AlwaysBumps pins the SWIM self-refute
// primitive: Refute() unconditionally increments incarnation, even
// when the local view of the node is already Alive. Without this,
// the refutation packet a node sends back to a peer that suspected
// it would carry the SAME incarnation as the suspect claim — and
// "higher incarnation wins" would refuse to overwrite, so the
// suspect claim would stick even though the node refuted it.
func TestMembership_Refute_AlwaysBumps(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())
	m.Upsert(NewNode("self", "127.0.0.1:7946"))

	v0 := m.List()[0].Incarnation

	// Local state is Alive — a transition-only rule would no-op
	// here, which would silently break refutation propagation.
	m.Refute("self", 0)

	v1 := m.List()[0].Incarnation
	if v1 != v0+1 {
		t.Errorf("first Refute: got incarnation %d, want %d", v1, v0+1)
	}

	// Each subsequent refute climbs one more — chained suspect
	// claims from different peers must each be answerable with a
	// strictly-higher incarnation.
	m.Refute("self", 0)
	m.Refute("self", 0)

	v2 := m.List()[0].Incarnation
	if v2 != v1+2 {
		t.Errorf("chained Refute: got incarnation %d, want %d", v2, v1+2)
	}

	// State must end Alive regardless of intermediate values.
	if got := m.List()[0].State; got != NodeAlive {
		t.Errorf("Refute state: got %v, want NodeAlive", got)
	}
}

// TestMembership_Refute_GhostReturnsFalse mirrors the
// non-existent-node guard already present on Mark/Remove.
func TestMembership_Refute_GhostReturnsFalse(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())

	var fired atomic.Int32

	m.OnStateChange(func(_ NodeID, _ NodeState, _ uint64) {
		fired.Add(1)
	})

	if m.Refute("ghost", 0) {
		t.Fatal("Refute on non-existent node returned true")
	}

	if got := fired.Load(); got != 0 {
		t.Errorf("observer fired %d times for ghost Refute, want 0", got)
	}
}

// TestMembership_Refute_OutbidsTheClaim: a node answering a suspicion
// raised at incarnation N must end strictly above N, whatever its own
// incarnation was, or the suspicion survives the refutation.
func TestMembership_Refute_OutbidsTheClaim(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())
	m.Upsert(NewNode("self", "127.0.0.1:7946")) // incarnation 1

	m.Refute("self", 7)

	got, _ := m.Get("self")
	if got.Incarnation != 8 {
		t.Fatalf("incarnation after refuting a claim at 7: got %d, want 8", got.Incarnation)
	}

	// A claim older than the node's own incarnation still moves it forward.
	m.Refute("self", 2)

	got, _ = m.Get("self")
	if got.Incarnation != 9 {
		t.Fatalf("incarnation after refuting a stale claim: got %d, want 9", got.Incarnation)
	}
}

// TestMembership_Merge_Precedence pins the order claims are applied in:
// incarnation first, then alive < suspect < dead.
func TestMembership_Merge_Precedence(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		curState    NodeState
		curInc      uint64
		claimState  NodeState
		claimInc    uint64
		wantApplied bool
	}{
		{"alive repeats alive", NodeAlive, 3, NodeAlive, 3, false},
		{"newer alive", NodeAlive, 3, NodeAlive, 4, true},
		{"older alive", NodeAlive, 3, NodeAlive, 2, false},
		{"suspicion at the same incarnation", NodeAlive, 3, NodeSuspect, 3, true},
		{"suspicion at an older incarnation", NodeAlive, 3, NodeSuspect, 2, false},
		{"alive does not clear a suspicion it predates", NodeSuspect, 3, NodeAlive, 3, false},
		{"refutation clears the suspicion", NodeSuspect, 3, NodeAlive, 4, true},
		{"death at the same incarnation", NodeSuspect, 3, NodeDead, 3, true},
		{"death overrides alive at the same incarnation", NodeAlive, 3, NodeDead, 3, true},
		{"stale alive does not resurrect", NodeDead, 3, NodeAlive, 3, false},
		{"stale suspicion does not resurrect", NodeDead, 3, NodeSuspect, 3, false},
		{"the member's own newer claim resurrects", NodeDead, 3, NodeAlive, 4, true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			m := NewMembership(NewRing())
			m.Upsert(&Node{ID: "n1", Address: memberAddr, State: tc.curState, Incarnation: tc.curInc})

			applied := m.Merge(&Node{ID: "n1", Address: memberAddr, State: tc.claimState, Incarnation: tc.claimInc})
			if applied != tc.wantApplied {
				t.Fatalf("applied: got %v, want %v", applied, tc.wantApplied)
			}

			got, _ := m.Get("n1")

			wantState, wantInc := tc.curState, tc.curInc
			if tc.wantApplied {
				wantState, wantInc = tc.claimState, tc.claimInc
			}

			if got.State != wantState || got.Incarnation != wantInc {
				t.Fatalf("record: got %v@%d, want %v@%d", got.State, got.Incarnation, wantState, wantInc)
			}
		})
	}
}

// TestMembership_DeadMemberLeavesTheRingAndStaysOut: a dead member owns
// no keys, a stale alive claim does not put it back, and only its own
// newer claim does.
func TestMembership_DeadMemberLeavesTheRingAndStaysOut(t *testing.T) {
	t.Parallel()

	ring := NewRing(WithReplication(3))
	m := NewMembership(ring)

	for _, id := range []string{"a", "b", "c"} {
		m.Upsert(NewNode(id, id+":1"))
	}

	m.Mark("c", NodeSuspect)

	if ring.Nodes() != 3 {
		t.Fatalf("a suspect member must stay on the ring; ring has %d nodes", ring.Nodes())
	}

	m.Mark("c", NodeDead)

	if ring.Nodes() != 2 {
		t.Fatalf("a dead member must leave the ring; ring has %d nodes", ring.Nodes())
	}

	if len(m.List()) != 3 {
		t.Fatalf("a dead member is remembered until reaped; list has %d", len(m.List()))
	}

	// Another node still repeating the old alive claim.
	if m.Merge(&Node{ID: "c", Address: memberAddrC, State: NodeAlive, Incarnation: 1}) {
		t.Fatalf("a stale alive claim resurrected a dead member")
	}

	if ring.Nodes() != 2 {
		t.Fatalf("ring changed on a rejected claim")
	}

	// The member itself comes back with a higher incarnation.
	if !m.Merge(&Node{ID: "c", Address: memberAddrC, State: NodeAlive, Incarnation: 2}) {
		t.Fatalf("the member's own newer claim was rejected")
	}

	if ring.Nodes() != 3 {
		t.Fatalf("a returning member must rejoin the ring; ring has %d nodes", ring.Nodes())
	}
}

// TestMembership_Merge_RemembersUnknownDeadMember: hearing of a death
// before ever hearing of the member must still guard against the stale
// alive claim that may arrive next.
func TestMembership_Merge_RemembersUnknownDeadMember(t *testing.T) {
	t.Parallel()

	ring := NewRing()
	m := NewMembership(ring)

	if !m.Merge(&Node{ID: "gone", Address: "g:1", State: NodeDead, Incarnation: 4}) {
		t.Fatalf("death notice about an unknown member was dropped")
	}

	if ring.Nodes() != 0 {
		t.Fatalf("a dead member was placed on the ring")
	}

	if m.Merge(&Node{ID: "gone", Address: "g:1", State: NodeAlive, Incarnation: 4}) {
		t.Fatalf("stale alive claim resurrected the member")
	}
}

// TestMembership_SuspicionDoesNotCountAsASighting: the clocks that time a
// suspicion run from the last evidence of life. Marking a member suspect
// (or hearing a suspicion about it) must not move them.
func TestMembership_SuspicionDoesNotCountAsASighting(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())
	m.Upsert(NewNode("n1", memberAddr))

	seen, _ := m.Get("n1")

	time.Sleep(5 * time.Millisecond)
	m.Mark("n1", NodeSuspect)

	got, _ := m.Get("n1")
	if !got.LastSeen.Equal(seen.LastSeen) {
		t.Fatalf("Mark(suspect) moved LastSeen")
	}

	if !got.StateSince.After(seen.StateSince) {
		t.Fatalf("Mark(suspect) did not restart StateSince")
	}

	m.Merge(&Node{ID: "n1", Address: memberAddr, State: NodeDead, Incarnation: got.Incarnation})

	dead, _ := m.Get("n1")
	if !dead.LastSeen.Equal(seen.LastSeen) {
		t.Fatalf("a death notice moved LastSeen")
	}

	time.Sleep(5 * time.Millisecond)
	m.Seen("n1")

	after, _ := m.Get("n1")
	if !after.LastSeen.After(seen.LastSeen) {
		t.Fatalf("Seen did not move LastSeen")
	}

	if after.State != NodeDead {
		t.Fatalf("Seen changed the state to %v", after.State)
	}
}

// TestMembership_OwnsItsRecords: the membership must not share memory
// with the node it was given, or a caller reading its own copy races
// with every later mutation.
func TestMembership_OwnsItsRecords(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())
	mine := NewNode("n1", memberAddr)

	m.Upsert(mine)
	m.Refute("n1", 10)

	if mine.Incarnation != 1 {
		t.Fatalf("the caller's node was mutated through the membership: incarnation %d", mine.Incarnation)
	}

	listed := m.List()[0]

	listed.State = NodeDead

	if got, _ := m.Get("n1"); got.State != NodeAlive {
		t.Fatalf("mutating a listed node changed the membership")
	}
}

// TestMembership_RingAlwaysMatchesMembers: after concurrent changes the
// ring must hold exactly the members that are not dead. Changes that
// commit at the same moment are the interesting case, so every worker
// waits on one gate and the whole thing is repeated.
func TestMembership_RingAlwaysMatchesMembers(t *testing.T) {
	t.Parallel()

	const (
		rounds  = 400
		workers = 32
	)

	for round := range rounds {
		ring := NewRing(WithVirtualNodes(8))
		m := NewMembership(ring)

		var wg sync.WaitGroup

		gate := make(chan struct{})

		for w := range workers {
			wg.Go(func() {
				<-gate

				id := NodeID(fmt.Sprintf("n-%d", w))

				m.Upsert(NewNode(string(id), string(id)+":1"))

				switch w % 4 {
				case 1:
					m.Mark(id, NodeDead)
				case 2:
					m.Remove(id)
				default:
				}
			})
		}

		close(gate)
		wg.Wait()

		requireRingMatchesMembers(t, round, m, ring)
	}
}

func requireRingMatchesMembers(t *testing.T, round int, m *Membership, ring *Ring) {
	t.Helper()

	want := map[NodeID]struct{}{}

	for _, n := range m.List() {
		if n.State != NodeDead {
			want[n.ID] = struct{}{}
		}
	}

	got := map[NodeID]struct{}{}

	for _, spot := range ring.VNodeHashes() {
		got[splitSpot(spot).node] = struct{}{}
	}

	if len(got) != len(want) || ring.Nodes() != len(want) {
		t.Fatalf("round %d: ring holds %d nodes (%d by count), membership has %d live members",
			round, len(got), ring.Nodes(), len(want))
	}

	for id := range want {
		if _, ok := got[id]; !ok {
			t.Fatalf("round %d: live member %s is missing from the ring", round, id)
		}
	}
}

func TestMembership_RemoveDeadBefore(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())
	m.Upsert(NewNode("old-dead", memberAddr))
	m.Upsert(NewNode("alive", "b:1"))
	m.Mark("old-dead", NodeDead)

	cutoff := time.Now().Add(time.Millisecond)

	time.Sleep(5 * time.Millisecond)
	m.Upsert(NewNode("new-dead", "c:1"))
	m.Mark("new-dead", NodeDead)

	removed := m.RemoveDeadBefore(cutoff)
	if len(removed) != 1 || removed[0] != "old-dead" {
		t.Fatalf("removed: got %v, want [old-dead]", removed)
	}

	counts := m.Counts()
	if counts.Alive != 1 || counts.Dead != 1 || counts.Suspect != 0 {
		t.Fatalf("counts after reaping: %+v", counts)
	}

	if _, ok := m.Address("old-dead"); ok {
		t.Fatalf("a reaped member still resolves to an address")
	}
}

// TestMembership_Merge_LearnsAPIAddress: a member first known without an
// API address picks it up from a peer repeating the same claim with one.
func TestMembership_Merge_LearnsAPIAddress(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())
	m.Upsert(NewNode("n1", memberAddr))

	if !m.Merge(&Node{ID: "n1", Address: memberAddr, State: NodeAlive, Incarnation: 1, APIURL: "http://a:8080"}) {
		t.Fatalf("the API address was not adopted")
	}

	if got, _ := m.Get("n1"); got.APIURL != "http://a:8080" {
		t.Fatalf("api url: got %q", got.APIURL)
	}

	// An equal claim without one does not erase it.
	m.Merge(&Node{ID: "n1", Address: memberAddr, State: NodeAlive, Incarnation: 1})

	if got, _ := m.Get("n1"); got.APIURL != "http://a:8080" {
		t.Fatalf("api url erased by an equal claim: got %q", got.APIURL)
	}
}

func TestMembership_MergeAllRebuildsOnce(t *testing.T) {
	t.Parallel()

	ring := NewRing()
	m := NewMembership(ring)

	claims := make([]*Node, 0, 50)
	for i := range 50 {
		id := fmt.Sprintf("n%d", i)

		claims = append(claims, &Node{ID: NodeID(id), Address: id + ":1", State: NodeAlive, Incarnation: 1})
	}

	claims = append(claims, nil, &Node{ID: "", Address: "x:1"})

	if applied := m.MergeAll(claims); applied != 50 {
		t.Fatalf("applied: got %d, want 50", applied)
	}

	if ring.Nodes() != 50 {
		t.Fatalf("ring nodes: got %d, want 50", ring.Nodes())
	}

	if got := m.Version(); got != 50 {
		t.Fatalf("version: got %d, want one step per applied claim (50)", got)
	}
}

// TestMembership_Merge_KeepsTheAgeOfADeath: a death notice says how long
// ago the death was declared, and the record keeps that date. Dated from
// the moment each node heard of it instead, a node that had already
// forgotten the member would learn it again from one that had not, and
// the two would keep the record alive between them forever.
func TestMembership_Merge_KeepsTheAgeOfADeath(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())
	diedAt := time.Now().Add(-time.Hour)

	m.Merge(&Node{ID: "gone", Address: "g:1", State: NodeDead, Incarnation: 2, StateSince: diedAt})

	got, _ := m.Get("gone")
	if !got.StateSince.Equal(diedAt) {
		t.Fatalf("StateSince: got %v, want the claimed %v", got.StateSince, diedAt)
	}

	if removed := m.RemoveDeadBefore(time.Now().Add(-time.Minute)); len(removed) != 1 {
		t.Fatalf("a death older than the retention must be reaped at once; removed %v", removed)
	}

	// A date in the future is not believed.
	m.Merge(&Node{ID: "later", Address: "l:1", State: NodeDead, Incarnation: 1, StateSince: time.Now().Add(time.Hour)})

	later, _ := m.Get("later")
	if later.StateSince.After(time.Now()) {
		t.Fatalf("a death dated in the future was accepted: %v", later.StateSince)
	}
}

// Two nodes that each noticed a member die hold two dates for one death.
// The death happened when the first of them saw it: taking the earlier
// date makes every node forget the member at the same moment. With each
// keeping its own, the node that forgets last hands the record back to
// the ones that already forgot, for as long as the dates differ.
func TestMembership_Merge_SameDeathTakesTheEarlierDate(t *testing.T) {
	t.Parallel()

	const (
		id   NodeID = "departed"
		addr string = "departed:1"
	)

	m := NewMembership(NewRing())
	now := time.Now()
	mine, theirs := now.Add(-10*time.Second), now.Add(-30*time.Second)

	m.Merge(&Node{ID: id, Address: addr, State: NodeDead, Incarnation: 2, StateSince: mine})

	version := m.Version()

	m.Merge(&Node{ID: id, Address: addr, State: NodeDead, Incarnation: 2, StateSince: theirs})

	got, _ := m.Get(id)
	if !got.StateSince.Equal(theirs) {
		t.Fatalf("StateSince: got %v, want the earlier date %v", got.StateSince, theirs)
	}

	if m.Version() != version {
		t.Fatalf("adopting a date is not a change of the view: version went from %d to %d", version, m.Version())
	}

	// A later date for the same death moves nothing back.
	m.Merge(&Node{ID: id, Address: addr, State: NodeDead, Incarnation: 2, StateSince: now.Add(-time.Second)})

	got, _ = m.Get(id)
	if !got.StateSince.Equal(theirs) {
		t.Fatalf("a later date replaced the earlier one: %v", got.StateSince)
	}

	// The rule is about deaths: a member seen alive by two nodes keeps
	// the date this node has for it.
	m.Merge(&Node{ID: "here", Address: "h:1", State: NodeAlive, Incarnation: 1, StateSince: mine})
	m.Merge(&Node{ID: "here", Address: "h:1", State: NodeAlive, Incarnation: 1, StateSince: theirs})

	alive, _ := m.Get("here")
	if !alive.StateSince.Equal(mine) {
		t.Fatalf("an alive member's date was changed by an equal claim: %v", alive.StateSince)
	}
}

// A view that has forgotten a member must not learn it again from a
// notice that is itself about to lapse. The rule sits in the merge, under
// the lock that guards the forgetting: decided by the caller beforehand,
// a forgetting that lands between the check and the merge brings the
// member back.
func TestMembership_Merge_DoesNotLearnADeathAboutToLapse(t *testing.T) {
	t.Parallel()

	const retention = 10 * time.Second

	m := NewMembership(NewRing())
	m.SetDeadRetention(retention)

	now := time.Now()
	death := func(id NodeID, age time.Duration) *Node {
		return &Node{ID: id, Address: string(id) + ":1", State: NodeDead, Incarnation: 2, StateSince: now.Add(-age)}
	}

	m.Merge(death("held", retention/2))

	// The sequence that used to bring a member back: it is forgotten,
	// and the notice that was already on its way is merged afterwards.
	if removed := m.RemoveDeadBefore(now); len(removed) != 1 {
		t.Fatalf("setup: forgot %v, want the one dead member", removed)
	}

	m.Merge(death("held", retention-10*time.Millisecond))

	if _, known := m.Get("held"); known {
		t.Fatalf("a member was learned again from a notice 10 ms short of its retention")
	}

	m.Merge(death("past", retention+time.Second))

	if _, known := m.Get("past"); known {
		t.Fatalf("a death older than the retention was learned")
	}

	m.Merge(death("fresh", time.Second))

	if _, known := m.Get("fresh"); !known {
		t.Fatalf("a recent death was not learned")
	}

	// A member the view holds takes a notice at any age.
	m.Merge(death("fresh", retention-10*time.Millisecond))

	fresh, _ := m.Get("fresh")
	if got := now.Sub(fresh.StateSince); got < retention-time.Second {
		t.Fatalf("a held death did not take the earlier date: held for %v", got)
	}

	// Alive members are not subject to the rule, and without a
	// retention nothing is.
	m.Merge(&Node{ID: "alive", Address: "a:1", State: NodeAlive, Incarnation: 1})

	if _, known := m.Get("alive"); !known {
		t.Fatalf("an alive member was not learned")
	}

	open := NewMembership(NewRing())
	open.Merge(death("any", 24*time.Hour))

	if _, known := open.Get("any"); !known {
		t.Fatalf("a membership without a retention refused a death")
	}
}

// TestMembership_LeaveIsTheMembersOwnWord: a member that leaves says so
// itself, under a new incarnation, so its departure outbids every claim
// in circulation about the incarnation it had. It owns no keys from then
// on, and nothing another node repeats can put it back.
func TestMembership_LeaveIsTheMembersOwnWord(t *testing.T) {
	t.Parallel()

	ring := NewRing(WithReplication(3))
	m := NewMembership(ring)

	for _, id := range []string{"a", "b", "c"} {
		m.Upsert(NewNode(id, id+":1"))
	}

	if !m.Leave("c") {
		t.Fatal("Leave did not know the member")
	}

	left, _ := m.Get("c")
	if left.State != NodeLeft || left.Incarnation != 2 {
		t.Fatalf("after Leave: state %s at incarnation %d, want left at 2", left.State, left.Incarnation)
	}

	if ring.Nodes() != 2 {
		t.Fatalf("a member that left must be off the ring; ring has %d nodes", ring.Nodes())
	}

	if counts := m.Counts(); counts.Left != 1 || counts.Dead != 0 || counts.Alive != 2 {
		t.Fatalf("counts after Leave: %+v, want one member left and none dead", counts)
	}

	stale := []*Node{
		{ID: "c", Address: memberAddrC, State: NodeAlive, Incarnation: 1},   // what it was before
		{ID: "c", Address: memberAddrC, State: NodeAlive, Incarnation: 2},   // made up at its last incarnation
		{ID: "c", Address: memberAddrC, State: NodeSuspect, Incarnation: 2}, // a suspicion of the same
		{ID: "c", Address: memberAddrC, State: NodeDead, Incarnation: 2},    // a death notice of the same
	}

	for _, claim := range stale {
		if m.Merge(claim) {
			t.Fatalf("a claim of %s at incarnation %d replaced the member's own departure", claim.State, claim.Incarnation)
		}
	}

	if m.Leave("ghost") {
		t.Fatal("Leave reported success for a member the view does not hold")
	}
}

// TestMembership_Merge_TakesADepartureFromAPeer: a view that held the
// member alive adopts the departure when it hears of it, and the member
// can still return under a newer incarnation, as after a death.
func TestMembership_Merge_TakesADepartureFromAPeer(t *testing.T) {
	t.Parallel()

	ring := NewRing(WithReplication(3))
	m := NewMembership(ring)

	for _, id := range []string{"a", "b", "c"} {
		m.Upsert(NewNode(id, id+":1"))
	}

	if !m.Merge(&Node{ID: "c", Address: memberAddrC, State: NodeLeft, Incarnation: 2}) {
		t.Fatal("the member's departure was not taken")
	}

	if ring.Nodes() != 2 {
		t.Fatalf("a member that left must be off the ring; ring has %d nodes", ring.Nodes())
	}

	if !m.Merge(&Node{ID: "c", Address: memberAddrC, State: NodeAlive, Incarnation: 3}) {
		t.Fatal("the member's own return was rejected")
	}

	if ring.Nodes() != 3 {
		t.Fatalf("a returning member must rejoin the ring; ring has %d nodes", ring.Nodes())
	}
}

// TestMembership_DepartedMemberIsForgottenLikeADeadOne: the record of a
// member that left is kept as long as a dead one's, for the same reason,
// and reaped by the same call.
func TestMembership_DepartedMemberIsForgottenLikeADeadOne(t *testing.T) {
	t.Parallel()

	m := NewMembership(NewRing())
	m.Upsert(NewNode("leaver", memberAddr))
	m.Upsert(NewNode("stayer", "b:1"))
	m.Leave("leaver")

	if removed := m.RemoveDeadBefore(time.Now().Add(-time.Hour)); len(removed) != 0 {
		t.Fatalf("a member that just left was forgotten at once: %v", removed)
	}

	removed := m.RemoveDeadBefore(time.Now().Add(time.Hour))
	if len(removed) != 1 || removed[0] != "leaver" {
		t.Fatalf("removed: got %v, want [leaver]", removed)
	}

	if _, known := m.Get("leaver"); known {
		t.Fatal("a reaped member is still in the view")
	}
}
