package eviction

import (
	"slices"
	"strconv"
	"strings"
	"testing"
)

// paperARC is the algorithm of Fig. 4 in Megiddo and Modha, "ARC: A
// Self-Tuning, Low Overhead Replacement Cache" (FAST 2003), written down
// case by case as the figure states it. It shares no code with the
// policy under test: every list is a slice that is searched in full,
// with the LRU page first and the MRU page last.
//
// The figure writes the learning rates as the quotients |B2|/|B1| and
// |B1|/|B2| and does not say how they are rounded. Here, as in the
// policy, p counts pages, so the quotient is truncated.
type paperARC struct {
	c int
	p int

	t1, t2, b1, b2 []string

	// reached counts how often each branch of the figure was taken,
	// when a test wants to know. It is no part of the algorithm.
	reached map[string]int
}

// The branches of Fig. 4, as TestARC_TracesReachEveryBranchOfThePaper
// counts them.
const (
	branchHit            = "I: hit in T1 or T2"
	branchB1             = "II: hit in B1"
	branchB1Fast         = "II: hit in B1 with a learning rate above one"
	branchB2             = "III: hit in B2"
	branchB2Fast         = "III: hit in B2 with a learning rate above one"
	branchL1FullGhost    = "IV A: L1 full, T1 not: drop a ghost of B1, REPLACE"
	branchL1FullKeys     = "IV A: T1 full: drop its LRU page, no ghost"
	branchRoom           = "IV B: the cache has room, nothing leaves"
	branchReplace        = "IV B: REPLACE"
	branchDirectoryFull  = "IV B: directory full: drop a ghost of B2, REPLACE"
	branchReplaceT1      = "REPLACE: T1 above target"
	branchReplaceT1OnTie = "REPLACE: T1 on target and the page comes from B2"
	branchReplaceT2      = "REPLACE: from T2"
)

// paperBranches lists every branch that is counted.
func paperBranches() []string {
	return []string{
		branchHit, branchB1, branchB1Fast, branchB2, branchB2Fast,
		branchL1FullGhost, branchL1FullKeys, branchRoom, branchReplace, branchDirectoryFull,
		branchReplaceT1, branchReplaceT1OnTie, branchReplaceT2,
	}
}

// reach counts one pass through a branch.
func (a *paperARC) reach(branch string) {
	if a.reached != nil {
		a.reached[branch]++
	}
}

// request processes one page of the request stream. It returns the page
// that was removed from the cache to make room, if one was.
func (a *paperARC) request(x string) (string, bool) {
	switch {
	case slices.Contains(a.t1, x) || slices.Contains(a.t2, x):
		// Case I: x is in T1 or T2. A cache hit has occurred.
		// Move x to MRU position in T2.
		a.reach(branchHit)

		a.t1 = without(a.t1, x)
		a.t2 = append(without(a.t2, x), x)

		return "", false

	case slices.Contains(a.b1, x):
		// Case II: x is in B1.
		// ADAPTATION: update p = min{p + d1, c}, where d1 = 1 if
		// |B1| >= |B2|, and |B2|/|B1| otherwise.
		a.reach(branchB1)

		delta := 1
		if len(a.b1) < len(a.b2) {
			delta = len(a.b2) / len(a.b1)
		}

		if delta > 1 {
			a.reach(branchB1Fast)
		}

		a.p = min(a.p+delta, a.c)

		// REPLACE(x, p). Move x from B1 to the MRU position in T2.
		victim := a.replace(x)

		a.b1 = without(a.b1, x)
		a.t2 = append(a.t2, x)

		return victim, true

	case slices.Contains(a.b2, x):
		// Case III: x is in B2.
		// ADAPTATION: update p = max{p - d2, 0}, where d2 = 1 if
		// |B2| >= |B1|, and |B1|/|B2| otherwise.
		a.reach(branchB2)

		delta := 1
		if len(a.b2) < len(a.b1) {
			delta = len(a.b1) / len(a.b2)
		}

		if delta > 1 {
			a.reach(branchB2Fast)
		}

		a.p = max(a.p-delta, 0)

		// REPLACE(x, p). Move x from B2 to the MRU position in T2.
		victim := a.replace(x)

		a.b2 = without(a.b2, x)
		a.t2 = append(a.t2, x)

		return victim, true

	default:
		return a.requestNew(x)
	}
}

// requestNew is Case IV: x is in none of T1, B1, T2 and B2.
func (a *paperARC) requestNew(x string) (string, bool) {
	var (
		victim  string
		evicted bool
	)

	if len(a.t1)+len(a.b1) == a.c {
		// Case A: L1 = T1 u B1 has exactly c pages.
		if len(a.t1) < a.c {
			// Delete LRU page in B1. REPLACE(x, p).
			a.reach(branchL1FullGhost)

			a.b1 = a.b1[1:]
			victim, evicted = a.replace(x), true
		} else {
			// Here B1 is empty. Delete LRU page in T1 (also remove
			// it from the cache).
			a.reach(branchL1FullKeys)

			victim, evicted = a.t1[0], true
			a.t1 = a.t1[1:]
		}
	} else {
		// Case B: L1 = T1 u B1 has less than c pages.
		total := len(a.t1) + len(a.t2) + len(a.b1) + len(a.b2)

		switch {
		case total < a.c:
			a.reach(branchRoom)

		case total == 2*a.c:
			// Delete LRU page in B2, if |T1|+|T2|+|B1|+|B2| = 2c.
			// REPLACE(x, p).
			a.reach(branchDirectoryFull)

			a.b2 = a.b2[1:]
			victim, evicted = a.replace(x), true

		default:
			// REPLACE(x, p).
			a.reach(branchReplace)

			victim, evicted = a.replace(x), true
		}
	}

	// Finally, fetch x to the cache and move it to MRU position in T1.
	a.t1 = append(a.t1, x)

	return victim, evicted
}

// replace is the subroutine REPLACE(x, p). It returns the page it
// removed from the cache.
func (a *paperARC) replace(x string) string {
	if len(a.t1) > 0 && (len(a.t1) > a.p || (slices.Contains(a.b2, x) && len(a.t1) == a.p)) {
		// Delete the LRU page in T1 (also remove it from the cache),
		// and move it to MRU position in B1.
		if len(a.t1) > a.p {
			a.reach(branchReplaceT1)
		} else {
			a.reach(branchReplaceT1OnTie)
		}

		page := a.t1[0]

		a.t1 = a.t1[1:]
		a.b1 = append(a.b1, page)

		return page
	}

	// Delete the LRU page in T2 (also remove it from the cache), and
	// move it to MRU position in B2.
	a.reach(branchReplaceT2)

	page := a.t2[0]

	a.t2 = a.t2[1:]
	a.b2 = append(a.b2, page)

	return page
}

// state returns the algorithm's lists and its target.
func (a *paperARC) state() arcState {
	return arcState{
		p:  a.p,
		t1: slices.Clone(a.t1),
		t2: slices.Clone(a.t2),
		b1: slices.Clone(a.b1),
		b2: slices.Clone(a.b2),
	}
}

// without returns list with page taken out. The result has a backing
// array of its own, so that the lists of the algorithm never share one.
func without(list []string, page string) []string {
	kept := make([]string, 0, len(list)+1)

	for _, held := range list {
		if held != page {
			kept = append(kept, held)
		}
	}

	return kept
}

// arcState is everything ARC remembers: the target p and the four
// lists, each with the LRU key first.
type arcState struct {
	p int

	t1, t2, b1, b2 []string
}

// String writes the target and the lists on one line, each list with
// the LRU key first.
func (s arcState) String() string {
	return "p=" + strconv.Itoa(s.p) +
		" T1=" + strconv.Quote(strings.Join(s.t1, " ")) + " T2=" + strconv.Quote(strings.Join(s.t2, " ")) +
		" B1=" + strconv.Quote(strings.Join(s.b1, " ")) + " B2=" + strconv.Quote(strings.Join(s.b2, " "))
}

func (s arcState) equal(other arcState) bool {
	return s.p == other.p &&
		slices.Equal(s.t1, other.t1) && slices.Equal(s.t2, other.t2) &&
		slices.Equal(s.b1, other.b1) && slices.Equal(s.b2, other.b2)
}

// arcStep is what one request did to the implementation under test.
type arcStep struct {
	// added is set when the key was not held before the request.
	added bool
	// victim is the key that left to make room, when evicted is set.
	victim  string
	evicted bool
}

// arcSubject is what the fidelity test asks of the implementation it
// compares with the paper.
type arcSubject interface {
	// request writes key the way the cache does: the write is recorded,
	// and one key is evicted if more than c keys are held afterwards.
	request(key string) arcStep
	// state returns what the implementation remembers.
	state() arcState
}

// arcTrace produces the requests of one fidelity run.
type arcTrace struct {
	name string
	// next returns the number of the key requested at step.
	next func(rng *sequence, step, universe int) int
}

// arcTraces returns request patterns that together reach every case of
// the algorithm: keys of equal popularity, a popular minority, and keys
// requested in rising order with a few repeats, the way a scan mixes
// with ordinary traffic.
func arcTraces() []arcTrace {
	return []arcTrace{
		{
			name: "uniform",
			next: func(rng *sequence, _, universe int) int { return rng.below(universe) },
		},
		{
			name: "skewed",
			next: func(rng *sequence, _, universe int) int { return min(rng.below(universe), rng.below(universe)) },
		},
		{
			name: "scans",
			next: func(rng *sequence, step, universe int) int {
				if rng.below(4) == 0 {
					return rng.below(universe)
				}

				return step % universe
			},
		},
	}
}

// TestARC_FollowsThePaper drives the policy and the algorithm of Fig. 4
// with the same requests and requires the same victim, or the same
// absence of one, for every single request, and the same target and
// lists at the end. The policy is driven the way the cache drives it:
// it is told about the write first and asked for a victim afterwards,
// and only when more keys are held than fit.
func TestARC_FollowsThePaper(t *testing.T) {
	t.Parallel()

	for _, trace := range arcTraces() {
		for _, capacity := range fidelityShares() {
			for _, factor := range fidelityUniverses() {
				name := trace.name + "/c=" + strconv.Itoa(capacity) + "/universe=" + strconv.Itoa(factor*capacity)

				t.Run(name, func(t *testing.T) {
					t.Parallel()

					for seed := 1; seed <= 3; seed++ {
						followThePaper(t, trace, capacity, factor*capacity, seed)
					}
				})
			}
		}
	}
}

// The dimensions of the fidelity runs: shares from the smallest there
// is up to one that takes a while to fill, each with two to four times
// as many different keys.
const fidelitySteps = 4000

func fidelityShares() []int { return []int{1, 2, 3, 5, 8, 16, 50} }

func fidelityUniverses() []int { return []int{2, 3, 4} }

// TestARC_TracesReachEveryBranchOfThePaper checks the traces, not the
// policy. Agreeing with the paper on every request means little if the
// requests never take some branch of the figure, so this runs the
// paper's algorithm alone over the traces of TestARC_FollowsThePaper
// and requires every branch to be taken.
func TestARC_TracesReachEveryBranchOfThePaper(t *testing.T) {
	t.Parallel()

	reached := make(map[string]int)

	for _, trace := range arcTraces() {
		for _, capacity := range fidelityShares() {
			for _, factor := range fidelityUniverses() {
				paper := &paperARC{c: capacity, reached: reached}
				rng := &sequence{state: 1}

				for step := range fidelitySteps {
					paper.request("k" + strconv.Itoa(trace.next(rng, step, factor*capacity)))
				}
			}
		}
	}

	for _, branch := range paperBranches() {
		if reached[branch] == 0 {
			t.Errorf("no trace reaches %q", branch)
		}

		t.Logf("%8d  %s", reached[branch], branch)
	}
}

// followThePaper runs one trace through the paper's algorithm and the
// implementation under test and compares them step by step.
func followThePaper(t *testing.T, trace arcTrace, capacity, universe, seed int) {
	t.Helper()

	const steps = fidelitySteps

	var (
		paper   = &paperARC{c: capacity}
		subject = arcSubject(newARCSubject(t, capacity))
		rng     = &sequence{state: seed}
		history = make([]string, 0, steps)
	)

	for step := range steps {
		key := "k" + strconv.Itoa(trace.next(rng, step, universe))

		wasHeld := slices.Contains(paper.t1, key) || slices.Contains(paper.t2, key)
		wantVictim, wantEvicted := paper.request(key)
		got := subject.request(key)

		history = append(history, key)

		if got.added == wasHeld || got.evicted != wantEvicted || got.victim != wantVictim {
			t.Fatalf("seed %d, request %d (%q): the policy reported added=%v and victim (%q, %v); "+
				"the paper has the key held=%v and victim (%q, %v)\nlast requests: %v\npaper:  %v\npolicy: %v",
				seed, step, key, got.added, got.victim, got.evicted,
				wasHeld, wantVictim, wantEvicted, history[max(len(history)-12, 0):], paper.state(), subject.state())
		}
	}

	if want, got := paper.state(), subject.state(); !got.equal(want) {
		t.Fatalf("seed %d: after %d requests the policy remembers\n  %v\nthe paper\n  %v", seed, steps, got, want)
	}
}

// drivenARC drives an arcPolicy the way the cache drives the policy of
// a shard, for a cache whose capacity is the policy's share.
type drivenARC struct {
	t      *testing.T
	policy *arcPolicy
	stamp  uint64
	// written holds the stamp of the last write of every key.
	written map[string]uint64
}

func newARCSubject(t *testing.T, capacity int) *drivenARC {
	t.Helper()

	return &drivenARC{t: t, policy: newARCPolicy(capacity), written: make(map[string]uint64)}
}

// write records a write of key, and asks for no victim.
func (d *drivenARC) write(key string) touched {
	d.stamp++

	d.written[key] = d.stamp

	return d.policy.touch(key, d.stamp)
}

func (d *drivenARC) request(key string) arcStep {
	d.t.Helper()

	step := arcStep{added: d.write(key).added}
	if d.policy.size() <= d.policy.capacity {
		return step
	}

	step.victim, step.evicted = d.evict()

	return step
}

// evict takes one key out of the policy. The rank the policy published
// for its candidate must be that of the key it then gives up: the
// tracker compares shards by it.
func (d *drivenARC) evict() (string, bool) {
	d.t.Helper()

	ranked, ranks := d.policy.candidate()

	d.stamp++

	victim, evicted := d.policy.evict(d.stamp)
	if ranks != evicted {
		d.t.Fatalf("candidate reported %v, evict %v", ranks, evicted)
	}

	if evicted && (ranked.class != 0 || ranked.stamp != d.written[victim]) {
		d.t.Fatalf("the candidate had rank (%d, %d); evict returned %q, written at %d",
			ranked.class, ranked.stamp, victim, d.written[victim])
	}

	return victim, evicted
}

func (d *drivenARC) state() arcState {
	return arcState{
		p:  d.policy.target,
		t1: listedKeys(&d.policy.lists[arcT1]),
		t2: listedKeys(&d.policy.lists[arcT2]),
		b1: listedKeys(&d.policy.lists[arcB1]),
		b2: listedKeys(&d.policy.lists[arcB2]),
	}
}

// listedKeys returns the keys of a list, the least recently used first.
func listedKeys(list *arcList) []string {
	var keys []string

	for n := list.back; n != nil; n = n.prev {
		keys = append(keys, n.key)
	}

	return keys
}

// requireARCState fails the test unless the policy remembers exactly
// what is expected.
func requireARCState(t *testing.T, subject *drivenARC, want arcState) {
	t.Helper()

	if got := subject.state(); !got.equal(want) {
		t.Fatalf("the policy remembers\n  %v\nwant\n  %v", got, want)
	}
}

// TestARCPolicy_GhostHitsMoveTheTarget walks through the learning by
// hand, with a share of two keys, to pin what a reader of the paper
// would expect at each step.
func TestARCPolicy_GhostHitsMoveTheTarget(t *testing.T) {
	t.Parallel()

	subject := newARCSubject(t, 2)

	for _, key := range []string{"a", "b", "a"} {
		subject.request(key)
	}

	requireARCState(t, subject, arcState{t1: []string{"b"}, t2: []string{"a"}})

	// A new key: T1 is above the target of zero, so its oldest key
	// leaves and is remembered in B1.
	if step := subject.request("c"); step.victim != "b" {
		t.Fatalf("writing c evicted %q, want b", step.victim)
	}

	requireARCState(t, subject, arcState{t1: []string{"c"}, t2: []string{"a"}, b1: []string{"b"}})

	// b comes back: T1 was too small. The target rises to one, and with
	// T1 exactly on target the oldest key of T2 has to leave.
	if step := subject.request("b"); !step.added || step.victim != "a" {
		t.Fatalf("writing b again: added=%v, evicted %q; want a ghost hit that evicts a", step.added, step.victim)
	}

	requireARCState(t, subject, arcState{p: 1, t1: []string{"c"}, t2: []string{"b"}, b2: []string{"a"}})

	// a comes back from B2: T2 was too small. The target falls back to
	// zero, and T1 gives up its key.
	if step := subject.request("a"); !step.added || step.victim != "c" {
		t.Fatalf("writing a again: added=%v, evicted %q; want a ghost hit that evicts c", step.added, step.victim)
	}

	requireARCState(t, subject, arcState{t2: []string{"b", "a"}, b1: []string{"c"}})
}

// TestARCPolicy_FullT1DropsItsOldestKeyWithoutAGhost covers the one
// eviction of the paper that leaves no ghost: a new key arrives while
// keys written once fill the whole share.
func TestARCPolicy_FullT1DropsItsOldestKeyWithoutAGhost(t *testing.T) {
	t.Parallel()

	subject := newARCSubject(t, 3)

	for _, key := range []string{"a", "b", "c"} {
		subject.request(key)
	}

	if step := subject.request("d"); step.victim != "a" {
		t.Fatalf("writing d evicted %q, want a", step.victim)
	}

	requireARCState(t, subject, arcState{t1: []string{"b", "c", "d"}})
}

// TestARCPolicy_NewKeyMakesRoomInTheDirectoryAtOnce pins the moment
// the ghosts of the paper's case IV are dropped: when the key is
// written, as the figure has it, not when a key is evicted for it. The
// eviction may come much later, or go to another shard.
func TestARCPolicy_NewKeyMakesRoomInTheDirectoryAtOnce(t *testing.T) {
	t.Parallel()

	// T1 and B1 fill the share together: the oldest ghost of B1 goes.
	subject := newARCSubject(t, 3)

	for _, key := range []string{"a", "b", "a", "c", "d", "e"} {
		subject.request(key)
	}

	requireARCState(t, subject, arcState{t1: []string{"d", "e"}, t2: []string{"a"}, b1: []string{"c"}})

	subject.write("f")

	requireARCState(t, subject, arcState{t1: []string{"d", "e", "f"}, t2: []string{"a"}})

	// The directory holds twice the share: the oldest ghost of B2 goes.
	subject = newARCSubject(t, 2)

	for _, key := range []string{"a", "b", "a", "b", "c", "d", "e"} {
		subject.request(key)
	}

	requireARCState(t, subject, arcState{t1: []string{"e"}, t2: []string{"b"}, b1: []string{"d"}, b2: []string{"a"}})

	// A hit in B1 raises the target and turns a key of T2 into a ghost.
	subject.request("d")

	requireARCState(t, subject, arcState{p: 1, t1: []string{"e"}, t2: []string{"d"}, b2: []string{"a", "b"}})

	subject.write("f")

	requireARCState(t, subject, arcState{p: 1, t1: []string{"e", "f"}, t2: []string{"d"}, b2: []string{"b"}})
}

// TestARCPolicy_FullT1GivesUpItsOldestKeyWhateverTheTarget covers the
// one eviction of the paper that does not go through REPLACE, in a
// state where REPLACE would choose otherwise. T1 alone fills the share,
// the target says T1 may be that large, and the shard also holds keys
// in T2, which it can because the cache has not asked it to evict. A
// new key then still pushes out the oldest key of T1, and that key is
// not remembered.
func TestARCPolicy_FullT1GivesUpItsOldestKeyWhateverTheTarget(t *testing.T) {
	t.Parallel()

	subject := newARCSubject(t, 2)

	for _, key := range []string{"x", "x", "a", "b", "c"} {
		subject.write(key)
	}

	subject.policy.target = 2

	requireARCState(t, subject, arcState{p: 2, t1: []string{"a", "b", "c"}, t2: []string{"x"}})

	if subject.policy.owed != arcOwesOldestOfT1 {
		t.Fatalf("the write of c owes %d, want the oldest key of T1", subject.policy.owed)
	}

	if victim, ok := subject.evict(); !ok || victim != "a" {
		t.Fatalf("evict: got (%q, %v), want a, the oldest key of T1", victim, ok)
	}

	requireARCState(t, subject, arcState{p: 2, t1: []string{"b", "c"}, t2: []string{"x"}})
}

// TestARCPolicy_RemovalCancelsWhatTheLastWriteOwes removes a key
// between a write and the eviction for it. The eviction is then decided
// on the lists as they are, the key just written included.
func TestARCPolicy_RemovalCancelsWhatTheLastWriteOwes(t *testing.T) {
	t.Parallel()

	build := func() *drivenARC {
		subject := newARCSubject(t, 4)

		for _, key := range []string{"x", "x", "y", "y", "a", "new"} {
			subject.write(key)
		}

		subject.policy.target = 1

		requireARCState(t, subject, arcState{p: 1, t1: []string{"a", "new"}, t2: []string{"x", "y"}})

		return subject
	}

	// The eviction the write of "new" owes: without that key T1 holds
	// one key, which is on target, so T2 gives up its oldest.
	owed := build()

	if victim, ok := owed.evict(); !ok || victim != "x" {
		t.Fatalf("evict right after the write: got (%q, %v), want x", victim, ok)
	}

	// After a removal nothing is owed: T1 holds two keys for a target
	// of one, and gives up its oldest.
	removed := build()

	if !removed.policy.remove("y") {
		t.Fatal("remove did not find a key that is held")
	}

	if victim, ok := removed.evict(); !ok || victim != "a" {
		t.Fatalf("evict after a removal: got (%q, %v), want a", victim, ok)
	}

	// Removing the key that owed the eviction leaves nothing behind
	// that could still point at it.
	gone := build()

	if !gone.policy.remove("new") || gone.policy.fresh != nil || gone.policy.owed != arcOwesNothing {
		t.Fatalf("after removing the key just written the policy still owes %d", gone.policy.owed)
	}

	requireARCBounds(t, 0, gone.policy)
}

// TestARCPolicy_RemoveForgetsHeldKeysAndGhosts checks what remove
// reports and what it leaves behind: a held key counts, a ghost is
// dropped without counting, and a key that was removed comes back as a
// key never seen.
func TestARCPolicy_RemoveForgetsHeldKeysAndGhosts(t *testing.T) {
	t.Parallel()

	subject := newARCSubject(t, 2)

	for _, key := range []string{"a", "b", "a", "c"} {
		subject.request(key)
	}

	requireARCState(t, subject, arcState{t1: []string{"c"}, t2: []string{"a"}, b1: []string{"b"}})

	if subject.policy.remove("b") {
		t.Fatal("removing a ghost reported a key that was held")
	}

	requireARCState(t, subject, arcState{t1: []string{"c"}, t2: []string{"a"}})

	if !subject.policy.remove("a") || subject.policy.remove("a") || subject.policy.remove("never-written") {
		t.Fatal("remove must report true once for a held key and false otherwise")
	}

	requireARCState(t, subject, arcState{t1: []string{"c"}})

	// b is no ghost any more: it is added like a new key and moves no
	// target.
	if step := subject.request("b"); !step.added || step.evicted {
		t.Fatalf("writing b after its ghost was removed: %+v, want a new key and no eviction", step)
	}

	requireARCState(t, subject, arcState{t1: []string{"c", "b"}})
}

// TestARCPolicy_EvictionsNobodyOwes asks for victims without a write in
// between, as the tracker does when a shard has to give up a key for a
// write to another shard. Each call applies the rule of the paper to
// the lists as they are: T1 gives while it is above the target, then
// T2, and whichever list still has keys when the other is empty.
func TestARCPolicy_EvictionsNobodyOwes(t *testing.T) {
	t.Parallel()

	subject := newARCSubject(t, 8)

	for _, key := range []string{"a", "b", "c", "x", "y", "x", "y"} {
		subject.request(key)
	}

	subject.policy.target = 2

	requireARCState(t, subject, arcState{p: 2, t1: []string{"a", "b", "c"}, t2: []string{"x", "y"}})

	// T1 holds three keys for a target of two: one leaves. Then T1 is
	// on target and T2 gives, until it is empty and T1 has to.
	for _, want := range []string{"a", "x", "y", "b", "c"} {
		if victim, ok := subject.evict(); !ok || victim != want {
			t.Fatalf("evict: got (%q, %v), want %q", victim, ok, want)
		}
	}

	if victim, ok := subject.evict(); ok {
		t.Fatalf("an empty policy evicted %q", victim)
	}

	requireARCState(t, subject, arcState{p: 2, b1: []string{"a", "b", "c"}, b2: []string{"x", "y"}})
}

// TestARCPolicy_OnlyKeyHeldCanBeEvicted covers the corner where the key
// just written is the only one the shard holds and the tracker asks
// this shard for a victim all the same.
func TestARCPolicy_OnlyKeyHeldCanBeEvicted(t *testing.T) {
	t.Parallel()

	subject := newARCSubject(t, 4)
	subject.write("only")

	if victim, ok := subject.evict(); !ok || victim != "only" {
		t.Fatalf("evict: got (%q, %v), want the only key held", victim, ok)
	}

	requireARCState(t, subject, arcState{b1: []string{"only"}})
}

// TestARCPolicy_ResizeCutsGhostsAndTargetToTheNewShare shrinks the
// share of a policy that has learned a target and remembers a full
// directory.
func TestARCPolicy_ResizeCutsGhostsAndTargetToTheNewShare(t *testing.T) {
	t.Parallel()

	const share = 40

	var (
		subject = newARCSubject(t, share)
		rng     = &sequence{state: 5}
	)

	for range 20_000 {
		subject.request("k" + strconv.Itoa(min(rng.below(4*share), rng.below(4*share))))
	}

	before := subject.state()
	if len(before.b1)+len(before.b2) < share/2 || before.p == 0 {
		t.Fatalf("the test needs a policy with ghosts and a target to cut down: %v", before)
	}

	subject.policy.apportion(5)

	requireARCBounds(t, 0, subject.policy)

	after := subject.state()
	if after.p > 5 || len(after.t1)+len(after.t2) != share || len(after.b1)+len(after.b2) != 0 {
		t.Fatalf("after the share fell to 5 with %d keys held: %v", share, after)
	}

	// The keys held stay, and leave in the order ARC gives them.
	for range share - 5 {
		if _, ok := subject.evict(); !ok {
			t.Fatal("evict found nothing although keys are held")
		}

		requireARCBounds(t, 0, subject.policy)
	}

	// No share at all means the smallest one: a single key.
	subject.policy.apportion(0)

	if subject.policy.capacity != 1 {
		t.Fatalf("without a share the policy works with %d keys, want one", subject.policy.capacity)
	}

	requireARCBounds(t, 0, subject.policy)
}

// requireARCBounds fails the test unless the policy's lists are sound
// and its ghosts within their bounds: B1 has room for what T1 leaves of
// the share, and the four lists together hold at most twice the share
// unless the keys held are more than that already. A key whose eviction
// is still owed is not counted.
func requireARCBounds(t *testing.T, step int, subject *arcPolicy) {
	t.Helper()

	sizes := requireSoundARCLists(t, step, subject)

	var (
		t1, held = sizes[arcT1], sizes[arcT1] + sizes[arcT2]
		c        = subject.capacity
	)

	if (subject.fresh != nil) != (subject.owed != arcOwesNothing) {
		t.Fatalf("step %d: owed is %d but the key that owes it is set: %v", step, subject.owed, subject.fresh != nil)
	}

	if fresh := subject.fresh; fresh != nil {
		// The key that owes an eviction is a key the policy holds, and
		// nothing was written after it: it is the newest of its list.
		if subject.nodes[fresh.key] != fresh || fresh.list > arcT2 || subject.lists[fresh.list].front != fresh {
			t.Fatalf("step %d: the key that owes an eviction, %q, is not the newest key held of list %d", step, fresh.key, fresh.list)
		}

		held--

		if fresh.list == arcT1 {
			t1--
		}
	}

	if subject.target < 0 || subject.target > c {
		t.Fatalf("step %d: the target is %d with a share of %d", step, subject.target, c)
	}

	if sizes[arcB1] > max(c-t1, 0) {
		t.Fatalf("step %d: B1 holds %d ghosts next to %d keys in T1, share %d", step, sizes[arcB1], t1, c)
	}

	if ghosts := sizes[arcB1] + sizes[arcB2]; ghosts > max(2*c-held, 0) {
		t.Fatalf("step %d: %d ghosts next to %d keys held, share %d", step, ghosts, held, c)
	}
}

// requireSoundARCLists checks that every key is in exactly the list it
// says it is in and that the sizes are counted right, and returns the
// sizes.
func requireSoundARCLists(t *testing.T, step int, subject *arcPolicy) [arcListCount]int {
	t.Helper()

	var (
		sizes  [arcListCount]int
		listed int
	)

	for list := range subject.lists {
		for n := subject.lists[list].front; n != nil; n = n.next {
			sizes[list]++

			if int(n.list) != list || subject.nodes[n.key] != n {
				t.Fatalf("step %d: key %q is linked into list %d, says %d, indexed: %v",
					step, n.key, list, n.list, subject.nodes[n.key] == n)
			}
		}

		if sizes[list] != subject.lists[list].size {
			t.Fatalf("step %d: list %d holds %d keys and counts %d", step, list, sizes[list], subject.lists[list].size)
		}

		listed += sizes[list]
	}

	if listed != len(subject.nodes) || sizes[arcT1]+sizes[arcT2] != subject.size() {
		t.Fatalf("step %d: %d keys are listed, %d indexed; %d are held, size reports %d",
			step, listed, len(subject.nodes), sizes[arcT1]+sizes[arcT2], subject.size())
	}

	return sizes
}

// arcDrift applies one random operation of the drift test to the policy
// and to the set of keys the test believes are held.
func arcDrift(t *testing.T, step int, rng *sequence, subject *drivenARC, held map[string]struct{}) {
	t.Helper()

	const universe = 96

	key := "k" + strconv.Itoa(min(rng.below(universe), rng.below(universe)))

	switch roll := rng.below(100); {
	case roll < 60:
		_, was := held[key]
		if subject.write(key).added == was {
			t.Fatalf("step %d: touch(%q) reported added=%v for a key that was held: %v", step, key, !was, was)
		}

		held[key] = struct{}{}

	case roll < 70:
		_, was := held[key]
		if subject.policy.remove(key) != was {
			t.Fatalf("step %d: remove(%q) must report %v", step, key, was)
		}

		delete(held, key)

	case roll < 98:
		victim, ok := subject.evict()
		if _, was := held[victim]; ok != (len(held) > 0) || (ok && !was) {
			t.Fatalf("step %d: evict = (%q, %v) with %d keys held", step, victim, ok, len(held))
		}

		delete(held, victim)

	default:
		subject.policy.apportion(rng.below(40))
	}
}

// TestARCPolicy_GhostsStayBoundedWhateverTheShardHolds leaves the path
// the paper describes. Writes come without evictions and evictions
// without writes, keys are removed, and the share changes under the
// policy, so that it holds far more and far fewer keys than its share.
// After every step the lists must be sound, the ghosts within their
// bounds, and the policy must hold exactly the keys it was given and
// has not given back.
func TestARCPolicy_GhostsStayBoundedWhateverTheShardHolds(t *testing.T) {
	t.Parallel()

	const steps = 60_000

	for seed := 1; seed <= 3; seed++ {
		var (
			subject = newARCSubject(t, 16)
			rng     = &sequence{state: seed}
			held    = make(map[string]struct{})
			ghosts  int
		)

		for step := range steps {
			arcDrift(t, step, rng, subject, held)
			requireARCBounds(t, step, subject.policy)

			if subject.policy.size() != len(held) {
				t.Fatalf("seed %d, step %d: the policy holds %d keys, %d were given and not given back",
					seed, step, subject.policy.size(), len(held))
			}

			ghosts = max(ghosts, subject.policy.lists[arcB1].size+subject.policy.lists[arcB2].size)
		}

		visited := 0

		subject.policy.each(func(key string) {
			visited++

			if _, ok := held[key]; !ok {
				t.Fatalf("seed %d: the policy lists %q, which it does not hold", seed, key)
			}
		})

		if visited != len(held) || ghosts == 0 {
			t.Fatalf("seed %d: the policy lists %d of %d keys; it remembered at most %d ghosts", seed, visited, len(held), ghosts)
		}
	}
}

// TestARCPolicy_WithoutAShareKeepsNoGhosts covers a tracker that was
// told no capacity. The policy works with a share of one key, which
// leaves no room for ghosts next to the keys it holds, and gives the
// keys back in the order they were written.
func TestARCPolicy_WithoutAShareKeepsNoGhosts(t *testing.T) {
	t.Parallel()

	var (
		subject = newARCSubject(t, 0)
		keys    = numberedKeys(500)
	)

	for _, key := range keys {
		subject.write(key)

		requireARCBounds(t, 0, subject.policy)
	}

	if len(subject.policy.nodes) != len(keys) {
		t.Fatalf("the policy remembers %d keys for %d held", len(subject.policy.nodes), len(keys))
	}

	for _, want := range keys[:len(keys)-1] {
		if victim, ok := subject.evict(); !ok || victim != want {
			t.Fatalf("evict: got (%q, %v), want %q", victim, ok, want)
		}

		requireARCBounds(t, 0, subject.policy)
	}

	if ghosts := len(subject.policy.nodes) - subject.policy.size(); ghosts != 0 {
		t.Fatalf("the policy remembers %d ghosts next to the last key", ghosts)
	}
}
