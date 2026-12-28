package eviction

// clockPolicy is the second-chance algorithm, usually drawn as a clock
// hand sweeping a ring of pages.
//
// The ring is kept as a queue: the key at the back is the one under the
// hand. A key written again while it waits gets its reference bit set,
// which costs nothing but the bit. When the hand reaches a key whose bit
// is set, it clears the bit and sends the key to the front of the queue
// instead of evicting it; a key whose bit is clear is evicted. New keys
// join at the front with the bit clear, so a key written once is the
// first to go when its turn comes, and adding a key never moves the hand.
type clockPolicy struct {
	nodes map[string]*node
	list  keyList
}

// newClockPolicy returns an empty second-chance policy.
func newClockPolicy() policy {
	return &clockPolicy{nodes: make(map[string]*node)}
}

func (p *clockPolicy) touch(key string, stamp uint64) touched {
	if n, ok := p.nodes[key]; ok {
		n.referenced = true

		return touched{}
	}

	n := p.list.obtain(key, stamp)

	p.nodes[key] = n
	p.list.pushFront(n)

	return touched{added: true}
}

func (p *clockPolicy) remove(key string) bool {
	n, ok := p.nodes[key]
	if !ok {
		return false
	}

	delete(p.nodes, key)
	p.list.unlink(n)
	p.list.release(n)

	return true
}

// evict looks at the key under the hand. A referenced key loses its bit
// and moves to the front of the queue, taking stamp as its new place in
// line, and the call reports false: the caller asks again, and with
// several shards the next candidate may well be in another one.
func (p *clockPolicy) evict(stamp uint64) (string, bool) {
	n := p.list.back
	if n == nil {
		return "", false
	}

	if n.referenced {
		n.referenced = false
		n.stamp = stamp
		p.list.moveToFront(n)

		return "", false
	}

	key := n.key

	delete(p.nodes, key)
	p.list.unlink(n)
	p.list.release(n)

	return key, true
}

func (p *clockPolicy) candidate() (rank, bool) {
	if p.list.back == nil {
		return rank{}, false
	}

	return rank{stamp: p.list.back.stamp}, true
}

func (p *clockPolicy) size() int { return len(p.nodes) }

func (p *clockPolicy) each(visit func(key string)) {
	for key := range p.nodes {
		visit(key)
	}
}

func (p *clockPolicy) reset() {
	p.nodes = make(map[string]*node)
	p.list.clear()
}
