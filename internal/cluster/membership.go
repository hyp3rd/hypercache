// Package cluster contains primitives for node identity, membership tracking and
// consistent hashing used by distributed backends.
package cluster

import (
	"sync"
	"time"
)

// StateChangeObserver is invoked AFTER a membership mutation commits,
// with the membership lock already released. Observers MUST NOT assume
// they run on any particular goroutine; they SHOULD do minimal work
// (publish to a channel, increment a counter) and return promptly, since
// observers run sequentially on the goroutine that performed the
// mutation.
type StateChangeObserver func(id NodeID, state NodeState, version uint64)

// Membership is one node's view of the cluster: every member it knows,
// the state it believes each is in, and the hash ring built from the
// members that are not dead.
//
// Claims about a member are ordered by incarnation first and state
// second (alive < suspect < dead < left). A member raises its own
// incarnation to override a suspicion or a death notice about itself, or
// to announce that it leaves; everybody else only repeats the incarnation
// they last heard. That makes merging views from different nodes
// commutative: whatever the order claims arrive in, every node settles on
// the same record.
//
// A member that is dead or has left stays in the membership, outside the
// ring, until it is reaped. While it is there a stale alive claim cannot
// bring it back; only the member itself can, by announcing a higher
// incarnation.
//
// The membership owns its records: it stores copies of what it is given
// and hands out copies, so no caller shares memory with it.
type Membership struct {
	mu        sync.RWMutex
	nodes     map[NodeID]*Node
	ring      *Ring
	ver       MembershipVersion
	observers []StateChangeObserver
	// deadRetention is how long a dead member is kept before it is
	// forgotten, when the owner of the membership has said so. It lets
	// a merge turn away a death this view is about to forget.
	deadRetention time.Duration
}

// change is one committed mutation, reported to observers after the lock
// is released.
type change struct {
	id      NodeID
	state   NodeState
	version uint64
}

// NewMembership creates a new membership container bound to a ring.
func NewMembership(ring *Ring) *Membership { return &Membership{nodes: map[NodeID]*Node{}, ring: ring} }

// SetDeadRetention tells the membership how long its owner keeps a dead
// member before forgetting it with RemoveDeadBefore. With it set, a
// merge no longer learns the death of a member this view has no record
// of once that death is in the last stretch of the retention; see
// tooLateToLearn. Zero, the default, learns every death.
func (m *Membership) SetDeadRetention(retention time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()

	m.deadRetention = max(retention, 0)
}

// OnStateChange registers a callback invoked after every membership
// mutation. Registration is append-only; register observers at
// construction, before the membership starts changing.
//
// The callback runs OUTSIDE the membership lock, so an observer may read
// the membership and a slow observer does not block other mutations.
// Observers fire in registration order; a panicking observer skips the
// ones registered after it, so observers recover in their own code.
func (m *Membership) OnStateChange(fn StateChangeObserver) {
	if fn == nil {
		return
	}

	m.mu.Lock()

	m.observers = append(m.observers, fn)
	m.mu.Unlock()
}

// Upsert adds a node or replaces everything known about it, without
// comparing incarnations. It is the administrative path: construction,
// tests, an operator adding a peer. Claims heard from other nodes go
// through Merge.
func (m *Membership) Upsert(n *Node) {
	if n == nil {
		return
	}

	now := time.Now()

	m.mu.Lock()

	prev, known := m.nodes[n.ID]
	record := *n

	record.LastSeen = now
	record.StateSince = now

	if known && prev.State == record.State {
		record.StateSince = prev.StateSince
	}

	m.nodes[record.ID] = &record

	if !known || inRing(prev.State) != inRing(record.State) {
		m.rebuildRingLocked()
	}

	done := change{id: record.ID, state: record.State, version: m.ver.Next()}
	observers := m.observers
	m.mu.Unlock()

	notify(observers, done)
}

// Merge applies a claim about a node heard from another member. It
// reports whether the claim changed this view; a claim that does not
// supersede what is already known is ignored.
func (m *Membership) Merge(claim *Node) bool {
	if claim == nil {
		return false
	}

	return m.MergeAll([]*Node{claim}) > 0
}

// MergeAll applies a batch of claims under one lock and rebuilds the ring
// at most once. It returns how many claims changed this view.
func (m *Membership) MergeAll(claims []*Node) int {
	if len(claims) == 0 {
		return 0
	}

	now := time.Now()
	changes := make([]change, 0, len(claims))
	ringChanged := false

	m.mu.Lock()

	for _, claim := range claims {
		if claim == nil || claim.ID == "" {
			continue
		}

		outcome := m.mergeLocked(claim, now)
		if !outcome.applied {
			continue
		}

		ringChanged = ringChanged || outcome.ringChanged

		changes = append(changes, change{id: claim.ID, state: m.nodes[claim.ID].State, version: m.ver.Next()})
	}

	if ringChanged {
		m.rebuildRingLocked()
	}

	observers := m.observers
	m.mu.Unlock()

	for _, done := range changes {
		notify(observers, done)
	}

	return len(changes)
}

// Mark records what this node's own failure detector concluded about a
// member. The state changes; the incarnation does not, because an
// incarnation belongs to the member it describes: an observer that
// raised it would make its suspicion indistinguishable from the member's
// own refutation, and the member could never out-bid it.
//
// Marking a member with the state it already has changes nothing and
// notifies nobody. LastSeen moves only when the member is marked alive:
// a suspicion or a death notice is not evidence of life and must not
// reset the clocks that time it.
//
// Returns true if the member is known.
func (m *Membership) Mark(id NodeID, state NodeState) bool {
	now := time.Now()

	m.mu.Lock()

	n, ok := m.nodes[id]
	if !ok {
		m.mu.Unlock()

		return false
	}

	if state == NodeAlive {
		n.LastSeen = now
	}

	if n.State == state {
		m.mu.Unlock()

		return true
	}

	ringChanged := inRing(n.State) != inRing(state)

	n.State = state
	n.StateSince = now

	if ringChanged {
		m.rebuildRingLocked()
	}

	done := change{id: id, state: state, version: m.ver.Next()}
	observers := m.observers
	m.mu.Unlock()

	notify(observers, done)

	return true
}

// Transition is Mark made conditional: the member moves to the new state
// only if it is still in the state and at the incarnation the caller
// based its decision on. A failure detector uses it so that a verdict
// reached from a slightly old reading cannot overwrite a refutation that
// arrived in the meantime. It reports whether the member moved.
func (m *Membership) Transition(id NodeID, from NodeState, incarnation uint64, to NodeState) bool {
	now := time.Now()

	m.mu.Lock()

	n, ok := m.nodes[id]
	if !ok || from == to || n.State != from || n.Incarnation != incarnation {
		m.mu.Unlock()

		return false
	}

	n.State = to
	n.StateSince = now

	if to == NodeAlive {
		n.LastSeen = now
	}

	if inRing(from) != inRing(to) {
		m.rebuildRingLocked()
	}

	done := change{id: id, state: to, version: m.ver.Next()}
	observers := m.observers
	m.mu.Unlock()

	notify(observers, done)

	return true
}

// Seen records that the member just gave evidence of being alive (it
// answered a probe). It refreshes LastSeen and nothing else: the state
// and the version are untouched and nobody is notified. Returns true if
// the member is known.
func (m *Membership) Seen(id NodeID) bool {
	now := time.Now()

	m.mu.Lock()

	n, ok := m.nodes[id]
	if ok {
		n.LastSeen = now
	}

	m.mu.Unlock()

	return ok
}

// Refute is how a node answers a suspicion or a death notice about
// itself: it raises its own incarnation above the one the claim carries
// and declares itself alive. Because the new incarnation is strictly
// higher than the claim's, every member that hears it replaces the claim
// with it. Pass the claimed incarnation, or zero to simply take the next
// one. Returns true if the node is known.
func (m *Membership) Refute(id NodeID, claimed uint64) bool {
	now := time.Now()

	m.mu.Lock()

	n, ok := m.nodes[id]
	if !ok {
		m.mu.Unlock()

		return false
	}

	ringChanged := !inRing(n.State)

	n.Incarnation = max(n.Incarnation, claimed) + 1
	n.LastSeen = now

	if n.State != NodeAlive {
		n.State = NodeAlive
		n.StateSince = now
	}

	if ringChanged {
		m.rebuildRingLocked()
	}

	done := change{id: id, state: NodeAlive, version: m.ver.Next()}
	observers := m.observers
	m.mu.Unlock()

	notify(observers, done)

	return true
}

// Leave is how a node announces its own departure: it raises its own
// incarnation and declares itself gone. The new incarnation is higher
// than any claim in circulation about the node, so every member that
// hears the departure replaces what it held with it, and no repeat of an
// older claim can undo it. The node can still come back later, as after
// a death, by announcing a higher incarnation again. Returns true if the
// node is known.
func (m *Membership) Leave(id NodeID) bool {
	now := time.Now()

	m.mu.Lock()

	n, ok := m.nodes[id]
	if !ok {
		m.mu.Unlock()

		return false
	}

	ringChanged := inRing(n.State)

	n.Incarnation++

	n.State = NodeLeft
	n.StateSince = now

	if ringChanged {
		m.rebuildRingLocked()
	}

	done := change{id: id, state: NodeLeft, version: m.ver.Next()}
	observers := m.observers
	m.mu.Unlock()

	notify(observers, done)

	return true
}

// Remove forgets a member entirely and rebuilds the ring. Unlike marking
// it dead, this leaves nothing behind to reject a stale claim: a later
// alive claim about the same ID adds it again. Returns true if the
// member was known.
func (m *Membership) Remove(id NodeID) bool {
	m.mu.Lock()

	n, ok := m.nodes[id]
	if !ok {
		m.mu.Unlock()

		return false
	}

	delete(m.nodes, id)

	if inRing(n.State) {
		m.rebuildRingLocked()
	}

	// Observers are told the member is dead: it is gone from the map and
	// will not appear in any later List.
	done := change{id: id, state: NodeDead, version: m.ver.Next()}
	observers := m.observers
	m.mu.Unlock()

	notify(observers, done)

	return true
}

// RemoveDeadBefore forgets the members that have been dead, or gone of
// their own accord, since before cutoff and returns their IDs. Such
// members are kept for a while so that stale alive claims still
// circulating cannot bring them back; once every member has heard of the
// death or the departure there is nothing left to guard against.
func (m *Membership) RemoveDeadBefore(cutoff time.Time) []NodeID {
	var (
		removed []NodeID
		changes []change
	)

	m.mu.Lock()

	for id, n := range m.nodes {
		if !n.State.Gone() || !n.StateSince.Before(cutoff) {
			continue
		}

		delete(m.nodes, id)

		removed = append(removed, id)
		changes = append(changes, change{id: id, state: NodeDead, version: m.ver.Next()})
	}

	observers := m.observers
	m.mu.Unlock()

	for _, done := range changes {
		notify(observers, done)
	}

	return removed
}

// List returns a copy of every member this view holds, dead ones
// included.
func (m *Membership) List() []*Node {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]*Node, 0, len(m.nodes))
	for _, v := range m.nodes {
		cp := *v

		out = append(out, &cp)
	}

	return out
}

// Get returns a copy of what is known about a member.
func (m *Membership) Get(id NodeID) (Node, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	n, ok := m.nodes[id]
	if !ok {
		return Node{}, false
	}

	return *n, true
}

// Address returns a member's intra-cluster address without copying the
// whole record: it is looked up on every call to a peer.
func (m *Membership) Address(id NodeID) (string, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()

	n, ok := m.nodes[id]
	if !ok {
		return "", false
	}

	return n.Address, true
}

// StateCounts is the number of members in each state.
type StateCounts struct {
	Alive   int
	Suspect int
	Dead    int
	Left    int
}

// Counts returns how many members are in each state.
func (m *Membership) Counts() StateCounts {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var counts StateCounts

	for _, n := range m.nodes {
		switch n.State {
		case NodeAlive:
			counts.Alive++
		case NodeSuspect:
			counts.Suspect++
		case NodeDead:
			counts.Dead++
		case NodeLeft:
			counts.Left++
		default: // a state this build does not know is not counted
		}
	}

	return counts
}

// Ring returns the underlying ring reference.
func (m *Membership) Ring() *Ring { return m.ring }

// Version returns current membership version.
func (m *Membership) Version() uint64 { return m.ver.Get() }

// mergeOutcome is what applying one claim did to the view.
type mergeOutcome struct {
	applied     bool // the view changed
	ringChanged bool // the member moved in or out of the ring
}

// mergeLocked applies one claim.
func (m *Membership) mergeLocked(claim *Node, now time.Time) mergeOutcome {
	cur, known := m.nodes[claim.ID]
	if !known {
		if m.tooLateToLearn(claim, now) {
			return mergeOutcome{}
		}

		record := *claim

		record.LastSeen = now
		record.StateSince = claimedSince(claim, now)
		m.nodes[record.ID] = &record

		return mergeOutcome{applied: true, ringChanged: inRing(record.State)}
	}

	if !supersedes(claim, cur) {
		return mergeSameClaim(cur, claim, now)
	}

	outcome := mergeOutcome{applied: true, ringChanged: inRing(cur.State) != inRing(claim.State)}

	if cur.State != claim.State {
		cur.StateSince = claimedSince(claim, now)
	}

	// Only the member itself raises its incarnation, so a newer alive
	// claim is evidence it was alive recently. A suspicion or a death
	// notice is not, and leaves the last sighting where it was.
	if claim.State == NodeAlive {
		cur.LastSeen = now
	}

	cur.Address = claim.Address
	cur.APIURL = claim.APIURL
	cur.State = claim.State
	cur.Incarnation = claim.Incarnation

	return outcome
}

// mergeSameClaim handles a claim that does not supersede what the view
// holds. One that says the same thing — same incarnation, same state —
// can still add to it; anything else is stale and ignored.
func mergeSameClaim(cur, claim *Node, now time.Time) mergeOutcome {
	if claim.Incarnation != cur.Incarnation || claim.State != cur.State {
		return mergeOutcome{}
	}

	// The same death or departure, seen earlier by another node. It
	// happened when the first node saw it, and taking that date makes
	// every node forget the member at the same moment. A date is not part
	// of the view: no change is reported.
	if since := claimedSince(claim, now); cur.State.Gone() && since.Before(cur.StateSince) {
		cur.StateSince = since
	}

	// The same claim from a member that knows more: adopt the API
	// address this view was missing.
	if cur.APIURL == "" && claim.APIURL != "" {
		cur.APIURL = claim.APIURL

		return mergeOutcome{applied: true}
	}

	return mergeOutcome{}
}

// deathLearnMargin is the share of the retention, counted from its end,
// in which the death of an unknown member is no longer learned.
const deathLearnMargin = 10

// tooLateToLearn reports whether claim is the death or the departure of
// a member this view holds no record of, with only the last stretch of
// its retention left, or none.
//
// A death travels between nodes as an age and is dated again on arrival,
// so every hop makes it look a little younger than it is, and no two
// nodes forget a member at exactly the same instant. A node that has just
// forgotten one would learn it again from a peer whose copy is moments
// from expiring, only to forget it once more — and it is the absence of a
// record that says so, which is why the rule is applied here, under the
// lock that also guards the forgetting, and not by the caller beforehand.
// A member this view does hold keeps taking notices to the end: they can
// only move its date earlier.
func (m *Membership) tooLateToLearn(claim *Node, now time.Time) bool {
	if !claim.State.Gone() || m.deadRetention <= 0 {
		return false
	}

	age := now.Sub(claimedSince(claim, now))

	return age >= m.deadRetention-m.deadRetention/deathLearnMargin
}

// claimedSince is when the state a claim carries began: the time the
// claim states, if it states one that is not in the future, otherwise
// now. A claim dates its state so that a death is forgotten everywhere a
// fixed time after it happened, rather than a fixed time after each node
// happened to hear of it.
func claimedSince(claim *Node, now time.Time) time.Time {
	if claim.StateSince.IsZero() || claim.StateSince.After(now) {
		return now
	}

	return claim.StateSince
}

// rebuildRingLocked rebuilds the ring from the members that are not dead.
// It runs under the membership lock so the ring always reflects the
// latest committed membership: built outside the lock, two concurrent
// changes could install their rings in the wrong order and leave the
// ring disagreeing with the members for good.
func (m *Membership) rebuildRingLocked() {
	if m.ring == nil {
		return
	}

	nodes := make([]*Node, 0, len(m.nodes))
	for _, n := range m.nodes {
		if inRing(n.State) {
			nodes = append(nodes, n)
		}
	}

	m.ring.Build(nodes)
}

// supersedes reports whether claim should replace cur: a higher
// incarnation always does; at the same incarnation the worse state does
// (alive < suspect < dead < left), so a suspicion is not undone by a
// repeat of the claim it questions, and a departure not by a death
// notice about the incarnation that departed.
func supersedes(claim, cur *Node) bool {
	if claim.Incarnation != cur.Incarnation {
		return claim.Incarnation > cur.Incarnation
	}

	return claim.State > cur.State
}

// inRing reports whether a member in the given state owns keys.
func inRing(state NodeState) bool { return state.OnRing() }

// notify invokes each observer in registration order.
func notify(observers []StateChangeObserver, done change) {
	for _, fn := range observers {
		fn(done.id, done.state, done.version)
	}
}
