package eviction

// lruPolicy evicts the key that was written longest ago.
type lruPolicy struct {
	nodes map[string]*node
	list  keyList
}

// newLRUPolicy returns an empty least-recently-written policy.
func newLRUPolicy() policy {
	return &lruPolicy{nodes: make(map[string]*node)}
}

func (p *lruPolicy) touch(key string, stamp uint64) touched {
	if n, ok := p.nodes[key]; ok {
		n.stamp = stamp
		p.list.moveToFront(n)

		return touched{}
	}

	n := p.list.obtain(key, stamp)

	p.nodes[key] = n
	p.list.pushFront(n)

	return touched{added: true}
}

func (p *lruPolicy) remove(key string) bool {
	n, ok := p.nodes[key]
	if !ok {
		return false
	}

	delete(p.nodes, key)
	p.list.unlink(n)
	p.list.release(n)

	return true
}

func (p *lruPolicy) evict(uint64) (string, bool) {
	n := p.list.back
	if n == nil {
		return "", false
	}

	key := n.key

	delete(p.nodes, key)
	p.list.unlink(n)
	p.list.release(n)

	return key, true
}

func (p *lruPolicy) candidate() (rank, bool) {
	if p.list.back == nil {
		return rank{}, false
	}

	return rank{stamp: p.list.back.stamp}, true
}

func (p *lruPolicy) size() int { return len(p.nodes) }

func (p *lruPolicy) each(visit func(key string)) {
	for key := range p.nodes {
		visit(key)
	}
}

func (p *lruPolicy) reset() {
	p.nodes = make(map[string]*node)
	p.list.clear()
}
