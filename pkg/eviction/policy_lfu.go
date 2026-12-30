package eviction

import (
	"math/bits"
	"sync/atomic"
)

const (
	// lfuSlots is the number of different priorities the keys of one
	// shard can have at one time, and with that the size of the ring
	// they are kept in.
	lfuSlots = 256
	// lfuSlotMask reduces a priority to its slot in the ring.
	lfuSlotMask = lfuSlots - 1
	// lfuMaxCount is where the write count of a key stops growing. It is
	// one less than the ring has slots: a key written at the current
	// age then never lands a whole turn of the ring above that age.
	lfuMaxCount = lfuSlots - 1
	// slotWordBits is the number of slots one word of a slotSet marks.
	slotWordBits = 64
	// slotWords is the number of words a slotSet takes.
	slotWords = lfuSlots / slotWordBits
	// lfuAgePadding fills an lfuAge up to a size the allocator hands out
	// on cache-line boundaries, so that nothing written often ends up
	// next to a value every write reads.
	lfuAgePadding = 120
)

// lfuAge is the age of the frequency policy: the highest priority a key
// had at the moment it was evicted. A key written now is ranked from the
// age upwards, which is what lets it overtake a key that collected many
// writes long ago.
//
// One age serves all shards of a tracker. The priorities of different
// shards are compared with each other to find the key to evict, so they
// have to be measured from the same point: with an age of its own, a
// shard that seldom evicts would fall behind and its keys, however often
// written, would be the first to go.
//
// The age never goes down, not even when the policies are reset: a
// shard may still hold keys that were ranked by it.
type lfuAge struct {
	value atomic.Uint64
	_     [lfuAgePadding]byte
}

// raise moves the age up to priority, unless it is there already.
func (a *lfuAge) raise(priority uint64) {
	for {
		current := a.value.Load()
		if current >= priority || a.value.CompareAndSwap(current, priority) {
			return
		}
	}
}

// slotSet marks the slots of the ring that hold a key.
type slotSet [slotWords]uint64

func (s *slotSet) add(slot uint8) {
	s[slot/slotWordBits] |= 1 << (slot % slotWordBits)
}

func (s *slotSet) remove(slot uint8) {
	s[slot/slotWordBits] &^= 1 << (slot % slotWordBits)
}

func (s *slotSet) empty() bool {
	return s[0]|s[1]|s[2]|s[3] == 0
}

// next returns the first marked slot at or after from, going round the
// ring. It reports false when no slot is marked.
func (s *slotSet) next(from uint8) (uint8, bool) {
	word, bit := from/slotWordBits, from%slotWordBits

	rest := s[word] >> bit
	if rest != 0 {
		return from + trailingZeros(rest), true
	}

	for step := uint8(1); step < slotWords; step++ {
		index := (word + step) % slotWords
		if s[index] != 0 {
			return index*slotWordBits + trailingZeros(s[index]), true
		}
	}

	// What is left is the part of the first word below from, which the
	// way round the ring reaches last.
	below := s[word] & (1<<bit - 1)
	if below != 0 {
		return word*slotWordBits + trailingZeros(below), true
	}

	return 0, false
}

// trailingZeros returns the position of the lowest set bit of a word
// that has one.
func trailingZeros(word uint64) uint8 {
	return uint8(bits.TrailingZeros64(word) & (slotWordBits - 1))
}

// lfuPolicy evicts the key that was written the fewest times, and lets
// that count age: it is least frequently used with dynamic aging, known
// as LFUDA.
//
// Every key has a priority, the age at its last write plus the number of
// writes it received since it was added. The key with the lowest
// priority is evicted, the one written longest ago among equals, and the
// age then rises to the priority of that key. A key that stops being
// written keeps its priority while the keys around it are ranked from an
// ever higher age, so it is overtaken in the end; a key that is still
// written is ranked anew at every write and stays ahead.
//
// The priorities of the keys of one shard lie within lfuSlots consecutive
// values, because a count is at most lfuMaxCount above the age. They are
// kept in a ring with one slot per value: the keys of a slot share a
// priority and are linked newest first, and a bit per slot tells which
// slots hold keys. Recording a write, removing a key and finding the
// next victim each take a fixed number of steps, whatever the number of
// keys, and writing a key that is held allocates nothing.
//
// What the code relies on:
//
//   - A slot stands for one priority. The priority of a key is the
//     lowest one held plus the way round the ring from the lowest slot
//     to the slot of the key.
//   - This holds as long as all priorities held lie in a window of
//     lfuSlots values. The window starts at the lowest priority held,
//     or at the age when that is lower, and a new priority is cut off
//     at its end.
//   - Cutting off is needed only when the age has run ahead of the keys
//     of this shard. A tracker without concurrent callers always evicts
//     the lowest key of all shards, and then every key is at or above
//     the age. Callers that evict at the same time take the lowest key
//     of whichever shard is free, which can leave another shard with
//     keys below the age. A key written there ranks at the end of the
//     window instead of beyond it until those keys are gone.
type lfuPolicy struct {
	nodes map[string]*node
	pool  nodePool
	age   *lfuAge
	// lowest is the lowest priority of the keys held. It says nothing
	// while no key is held.
	lowest   uint64
	occupied slotSet
	ring     [lfuSlots]keyChain
}

// newLFUPolicy returns an empty frequency policy that ranks its keys
// from age.
func newLFUPolicy(age *lfuAge) *lfuPolicy {
	return &lfuPolicy{nodes: make(map[string]*node), age: age}
}

// newLFUPolicies returns the frequency policies of one tracker. They
// share one age, see lfuAge.
func newLFUPolicies(shards, _ int) []policy {
	var (
		age      = &lfuAge{}
		policies = make([]policy, shards)
	)

	for i := range policies {
		policies[i] = newLFUPolicy(age)
	}

	return policies
}

func (p *lfuPolicy) touch(key string, stamp uint64) touched {
	n, held := p.nodes[key]
	if held {
		p.rewrite(n, stamp)

		return touched{}
	}

	p.add(key, stamp, 1)

	return touched{added: true}
}

func (p *lfuPolicy) remove(key string) bool {
	n, held := p.nodes[key]
	if !held {
		return false
	}

	p.drop(n)

	return true
}

func (p *lfuPolicy) evict(uint64) (string, bool) {
	if len(p.nodes) == 0 {
		return "", false
	}

	var (
		priority = p.lowest
		n        = p.ring[priority&lfuSlotMask].back
		key      = n.key
	)

	p.drop(n)
	p.age.raise(priority)

	return key, true
}

// candidate ranks the key evict takes next. Its class is the priority
// of that key, which is measured from the age all shards share and can
// therefore be compared with the candidates of the other shards.
func (p *lfuPolicy) candidate() (rank, bool) {
	if len(p.nodes) == 0 {
		return rank{}, false
	}

	return rank{class: p.lowest, stamp: p.ring[p.lowest&lfuSlotMask].back.stamp}, true
}

// ranksByClass marks the policy as ranking by priority before age.
func (*lfuPolicy) ranksByClass() {}

func (p *lfuPolicy) size() int { return len(p.nodes) }

func (p *lfuPolicy) each(visit func(key string)) {
	for key := range p.nodes {
		visit(key)
	}
}

// reset forgets every key. The age stays: it is shared, and the keys
// written from now on are ranked from it as before.
func (p *lfuPolicy) reset() {
	*p = lfuPolicy{nodes: make(map[string]*node), age: p.age}
}

// add starts holding key as written count times.
func (p *lfuPolicy) add(key string, stamp uint64, count uint8) {
	n := p.pool.obtain(key, stamp)

	n.count = count
	p.nodes[key] = n

	p.place(n)
}

// rewrite records one more write to a key that is held.
func (p *lfuPolicy) rewrite(n *node, stamp uint64) {
	if n.count < lfuMaxCount {
		n.count++
	}

	n.stamp = stamp

	chain := &p.ring[n.slot]
	if chain.front == chain.back {
		// The key is alone in its slot. Taking it out can change the
		// lowest priority held, so it goes the long way.
		p.take(n)
		p.place(n)

		return
	}

	// The slot keeps other keys, so the lowest priority held stays what
	// it is, and with it the window. A priority never falls on a
	// rewrite, so the key cannot become the lowest either. All that is
	// left to do is to move the key to its new slot, or to the front of
	// the one it is in when its priority did not change.
	var (
		age      = p.age.value.Load()
		priority = min(age+uint64(n.count), min(age, p.lowest)+lfuMaxCount)
		slot     = uint8(priority & lfuSlotMask)
	)

	if slot == n.slot {
		chain.moveToFront(n)

		return
	}

	chain.unlink(n)

	n.slot = slot

	p.ring[slot].pushFront(n)
	p.occupied.add(slot)
}

// drop stops holding the key of n.
func (p *lfuPolicy) drop(n *node) {
	p.take(n)
	delete(p.nodes, n.key)
	p.pool.release(n)
}

// place ranks n by its count at the current age and links it in as the
// newest key of that priority. n is not linked when place is called, so
// the window is that of the other keys.
func (p *lfuPolicy) place(n *node) {
	var (
		age    = p.age.value.Load()
		empty  = p.occupied.empty()
		anchor = age
	)

	if !empty && p.lowest < anchor {
		anchor = p.lowest
	}

	priority := min(age+uint64(n.count), anchor+lfuMaxCount)
	if empty || priority < p.lowest {
		p.lowest = priority
	}

	slot := uint8(priority & lfuSlotMask)

	n.slot = slot

	p.ring[slot].pushFront(n)
	p.occupied.add(slot)
}

// take unlinks n from the ring. When that empties the lowest slot, the
// next slot round the ring that holds a key becomes the lowest.
func (p *lfuPolicy) take(n *node) {
	var (
		slot  = n.slot
		chain = &p.ring[slot]
	)

	chain.unlink(n)

	if chain.front != nil {
		return
	}

	p.occupied.remove(slot)

	if slot != uint8(p.lowest&lfuSlotMask) {
		return
	}

	next, found := p.occupied.next(slot)
	if found {
		// Slots are numbered round the ring, so the difference of two of
		// them, taken in their own width, is the way from one to the
		// other.
		p.lowest += uint64(next - slot)
	}
}
