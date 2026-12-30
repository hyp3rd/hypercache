package eviction

import "math"

// The four lists of ARC, in the names of the paper. T1 and T2 hold the
// keys the cache stores: T1 those written once since they were added,
// T2 those written again. B1 and B2 hold ghosts: keys that were evicted
// from T1 and T2 and are remembered without being stored.
const (
	arcT1 uint8 = iota
	arcT2
	arcB1
	arcB2
	arcListCount
)

// arcMaxShare bounds the share of the capacity a policy works with, so
// that twice the share, the size of its directory, is still a number.
const arcMaxShare = math.MaxInt / 2

// arcDebt says what a write left for the next evict to do. The paper
// makes room before it adds a key. The cache adds the key first and asks
// for a victim afterwards, and only when it holds too many keys, so the
// step that makes room is owed until then.
type arcDebt uint8

const (
	// arcOwesNothing: the last write added no key, or its eviction has
	// been carried out, or a removal or a resize came in between.
	arcOwesNothing arcDebt = iota
	// arcOwesReplace: the last write added a key that was new or a
	// ghost of B1, and owes the paper's REPLACE.
	arcOwesReplace
	// arcOwesReplaceForB2: the same for a key that was a ghost of B2,
	// which REPLACE treats differently when T1 is exactly on target.
	arcOwesReplaceForB2
	// arcOwesOldestOfT1: the last write added a new key while T1 alone
	// filled the share. The oldest key of T1 leaves and is not
	// remembered.
	arcOwesOldestOfT1
)

// arcList is one of the four lists: the front holds the key used most
// recently, the back the one used least recently.
type arcList struct {
	keyChain

	size int
}

// add links n in as the most recently used key.
func (l *arcList) add(n *node) {
	l.pushFront(n)

	l.size++
}

// take unlinks n.
func (l *arcList) take(n *node) {
	l.unlink(n)

	l.size--
}

// arcPolicy is the Adaptive Replacement Cache of Megiddo and Modha
// ("ARC: A Self-Tuning, Low Overhead Replacement Cache", FAST 2003). It
// follows Fig. 4 of the paper, with "used" read as "written": the
// policies of this package see writes only.
//
// ARC keeps the keys written once and the keys written more than once
// in two lists and evicts from one or the other, depending on a target
// for the size of the first, which the paper calls p. The target is
// learned: when a key comes back that was evicted from the first list
// not long ago, that list was too small and the target rises; when it
// was evicted from the second, the target falls. For that, ARC remembers
// evicted keys as ghosts: up to as many as the cache holds, each the
// size of a key and its place in a list.
//
// What differs from the figure is the moment a key is evicted, not the
// choice. The figure makes room and then adds the key. The cache adds
// the key, then evicts while it holds more than its capacity. So touch
// carries out everything the figure asks for except the steps that
// remove a key from the cache, and notes which step is owed. The evict
// that follows takes the decision the figure would have taken: it
// compares the sizes the lists had before the key was added. The two
// orders give the same victim for every request, and the same lists
// afterwards; TestARC_FollowsThePaper holds the policy to that.
//
// An evict that no write owes applies the figure's REPLACE to the lists
// as they are: another eviction right after one, an eviction that the
// tracker asks of this shard for a key written to another, or one that
// follows a removal or a change of capacity.
//
// The figure writes the amount the target moves by as a quotient of two
// list sizes and leaves the rounding open. The target counts keys here,
// so the quotient is truncated.
//
// Each shard of a tracker runs its own ARC on its share of the cache's
// capacity, c in the paper. A shard can hold more or fewer keys than its
// share, because the capacity is that of the whole cache. The ghosts
// stay bounded all the same: B1 has room for what T1 leaves of the
// share, and all four lists together hold at most twice the share, or
// no ghosts at all once the keys held take that much. While an eviction
// is owed, the key just written does not count, so the lists can be one
// key over for the time between a write and its eviction.
//
// One consequence of seeing writes only is worth knowing. A cache that
// is written on a miss writes every key once per stay, so every key
// held is in T1, and a single ARC that holds its whole share in T1
// keeps no ghost of the keys it evicts: that is the one eviction of the
// figure that leaves none. Such an ARC never learns that a key came
// back and evicts in the order the keys arrived. With several shards
// the ones that hold less than their share at the moment do keep
// ghosts, a key that returns to one of them moves to T2, and from there
// on the shard has room for more ghosts. TestHitRatio_OnSyntheticTraces
// shows both.
type arcPolicy struct {
	// nodes indexes the keys of all four lists, ghosts included.
	nodes map[string]*node
	pool  nodePool
	lists [arcListCount]arcList
	// target is p of the paper: the size T1 is steered towards.
	target int
	// capacity is c of the paper: the shard's share of the capacity of
	// the cache, at least one.
	capacity int
	// owed is what the last write left for evict to do, and fresh the
	// key that write added. fresh is nil exactly when nothing is owed.
	owed  arcDebt
	fresh *node
}

// newARCPolicy returns an empty policy for a shard that share keys of
// the cache's capacity fall to.
func newARCPolicy(share int) *arcPolicy {
	return &arcPolicy{nodes: make(map[string]*node), capacity: arcShare(share)}
}

// newARCPolicies returns the policies of one tracker.
func newARCPolicies(shards, share int) []policy {
	policies := make([]policy, shards)
	for i := range policies {
		policies[i] = newARCPolicy(share)
	}

	return policies
}

// arcShare turns the share a tracker reports into the c of the paper.
// A tracker that was told no capacity reports none; the policy then
// works with a share of one key, which leaves it no room for ghosts as
// soon as it holds two keys.
func arcShare(share int) int {
	return min(max(share, 1), arcMaxShare)
}

func (p *arcPolicy) touch(key string, stamp uint64) touched {
	n, known := p.nodes[key]

	switch {
	case !known:
		p.admit(key, stamp)
	case n.list == arcT1 || n.list == arcT2:
		// Case I: the key is held. It becomes the most recently used
		// key of T2, and nothing has to leave.
		p.move(n, arcT2)

		n.stamp = stamp
		p.owed, p.fresh = arcOwesNothing, nil

		p.settle()

		return touched{}

	default:
		p.readmit(n, stamp)
	}

	p.settle()

	return touched{added: true}
}

// remove forgets key. A ghost is forgotten too, but only a key that was
// held is reported.
func (p *arcPolicy) remove(key string) bool {
	n, known := p.nodes[key]
	if !known {
		return false
	}

	held := n.list == arcT1 || n.list == arcT2

	p.forget(n)

	// The lists are no longer what they were when the last write was
	// recorded, so its eviction is decided on what is there now.
	p.owed, p.fresh = arcOwesNothing, nil

	p.settle()

	return held
}

func (p *arcPolicy) evict(uint64) (string, bool) {
	victim, remember := p.choose()
	if victim == nil {
		return "", false
	}

	key := victim.key

	p.owed, p.fresh = arcOwesNothing, nil

	if remember {
		// T1 is remembered in B1, T2 in B2.
		p.move(victim, victim.list+arcB1)
	} else {
		p.forget(victim)
	}

	p.settle()

	return key, true
}

// candidate ranks the key evict takes next. All candidates have the
// same class: between shards, the one written longest ago goes first.
func (p *arcPolicy) candidate() (rank, bool) {
	victim, _ := p.choose()
	if victim == nil {
		return rank{}, false
	}

	return rank{stamp: victim.stamp}, true
}

func (p *arcPolicy) size() int {
	return p.lists[arcT1].size + p.lists[arcT2].size
}

func (p *arcPolicy) each(visit func(key string)) {
	for _, list := range []uint8{arcT1, arcT2} {
		for n := p.lists[list].front; n != nil; n = n.next {
			visit(n.key)
		}
	}
}

// reset forgets every key and every ghost, and what was learned about
// the target. The share stays.
func (p *arcPolicy) reset() {
	*p = arcPolicy{nodes: make(map[string]*node), capacity: p.capacity}
}

// apportion takes a new share of the cache's capacity. The target and
// the ghosts are cut down to what fits the new share.
func (p *arcPolicy) apportion(share int) {
	p.capacity = arcShare(share)
	p.target = min(p.target, p.capacity)
	p.owed, p.fresh = arcOwesNothing, nil

	p.settle()
}

// admit is case IV of the figure: the key is in none of the four lists.
// It makes room in the directory as the figure does, notes the eviction
// that is owed, and adds the key as the most recently used one of T1.
func (p *arcPolicy) admit(key string, stamp uint64) {
	var (
		t1   = p.lists[arcT1].size
		owed = arcOwesReplace
	)

	switch {
	case t1+p.lists[arcB1].size < p.capacity:
		// Case B: T1 and B1 together hold less than the share. The
		// oldest ghost of B2 goes when the directory is full.
		if p.listed() >= 2*p.capacity {
			p.forgetOldest(arcB2)
		}

	case t1 < p.capacity:
		// Case A, with ghosts in B1: the oldest of them goes.
		p.forgetOldest(arcB1)

	default:
		// Case A, with T1 alone filling the share. B1 is empty, and
		// the oldest key of T1 is to leave without becoming a ghost.
		owed = arcOwesOldestOfT1
	}

	n := p.pool.obtain(key, stamp)

	n.list = arcT1
	p.nodes[key] = n

	p.lists[arcT1].add(n)

	p.owed, p.fresh = owed, n
}

// readmit is cases II and III of the figure: the key is a ghost. The
// target moves towards the list the key was evicted from, and the key
// becomes the most recently used one of T2.
func (p *arcPolicy) readmit(n *node, stamp uint64) {
	b1, b2 := p.lists[arcB1].size, p.lists[arcB2].size

	if n.list == arcB1 {
		p.target = min(p.target+arcLearningRate(b1, b2), p.capacity)
		p.owed = arcOwesReplace
	} else {
		p.target = max(p.target-arcLearningRate(b2, b1), 0)
		p.owed = arcOwesReplaceForB2
	}

	p.move(n, arcT2)

	n.stamp = stamp
	p.fresh = n
}

// arcLearningRate returns how far the target moves on a hit in the
// ghost list of size hit, the other ghost list having size other: by
// one when the list that was hit is the larger, and by more the smaller
// it is.
func arcLearningRate(hit, other int) int {
	if hit >= other {
		return 1
	}

	return other / hit
}

// choose names the key the next evict removes, and whether that key is
// remembered as a ghost. It returns nil when no key is held.
//
// This is REPLACE of the figure. While an eviction is owed, the sizes
// are those the lists had before the key was added, as in the figure,
// where the key is added last.
func (p *arcPolicy) choose() (*node, bool) {
	t1, t2 := p.lists[arcT1].size, p.lists[arcT2].size

	if p.fresh != nil {
		if p.fresh.list == arcT1 {
			t1--
		} else {
			t2--
		}
	}

	if p.owed == arcOwesOldestOfT1 && t1 > 0 {
		return p.lists[arcT1].back, false
	}

	fromT1 := t1 > 0 && (t1 > p.target || (p.owed == arcOwesReplaceForB2 && t1 == p.target))

	switch {
	case fromT1, t1 > 0 && t2 == 0:
		// The second case is not in the figure, where REPLACE never
		// meets an empty T2. Here it can, when keys were removed or the
		// share changed, and the other list gives the victim.
		return p.lists[arcT1].back, true
	case t2 > 0:
		return p.lists[arcT2].back, true
	default:
		// The key just added is the only one held, or there is none.
		return p.fresh, true
	}
}

// settle forgets the ghosts the directory has no room for.
//
// B1 has room for what T1 leaves of the share, and all ghosts together
// for what the keys held leave of twice the share. In the states the
// figure reaches this finds nothing to do: the figure makes the same
// room itself, one ghost at a time. It matters when the shard holds
// more or fewer keys than its share, and after a resize.
func (p *arcPolicy) settle() {
	t1, held := p.lists[arcT1].size, p.size()

	if p.fresh != nil {
		held--

		if p.fresh.list == arcT1 {
			t1--
		}
	}

	for p.lists[arcB1].size > max(p.capacity-t1, 0) {
		p.forgetOldest(arcB1)
	}

	room := max(2*p.capacity-held, 0)

	for p.lists[arcB1].size+p.lists[arcB2].size > room {
		if p.lists[arcB2].size > 0 {
			p.forgetOldest(arcB2)
		} else {
			p.forgetOldest(arcB1)
		}
	}
}

// listed returns the number of keys in all four lists.
func (p *arcPolicy) listed() int {
	return len(p.nodes)
}

// move takes n out of its list and makes it the most recently used key
// of another.
func (p *arcPolicy) move(n *node, list uint8) {
	p.lists[n.list].take(n)

	n.list = list

	p.lists[list].add(n)
}

// forget drops n from its list and from the index.
func (p *arcPolicy) forget(n *node) {
	p.lists[n.list].take(n)

	delete(p.nodes, n.key)
	p.pool.release(n)
}

// forgetOldest drops the least recently used key of a ghost list, if
// the list has one.
func (p *arcPolicy) forgetOldest(list uint8) {
	oldest := p.lists[list].back
	if oldest != nil {
		p.forget(oldest)
	}
}
