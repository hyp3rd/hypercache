package eviction

// lfuNode is one key of the frequency policy.
type lfuNode struct {
	key    string
	stamp  uint64
	bucket *lfuBucket
	prev   *lfuNode
	next   *lfuNode
}

// lfuBucket holds the keys that were written the same number of times,
// newest at the front. Buckets are chained in ascending order of count.
type lfuBucket struct {
	count uint64
	front *lfuNode
	back  *lfuNode
	prev  *lfuBucket
	next  *lfuBucket
}

// lfuPolicy evicts the key that was written the fewest times; among
// keys written equally often, the one written longest ago goes first.
//
// Keys sit in one bucket per write count, so recording a write moves a
// key to the neighbouring bucket and finding the candidate reads the
// back of the first bucket: both take constant time.
type lfuPolicy struct {
	nodes  map[string]*lfuNode
	lowest *lfuBucket
	// spare chains nodes of dropped keys through next, for reuse.
	spare  *lfuNode
	spares int
}

// newLFUPolicy returns an empty least-frequently-written policy.
func newLFUPolicy() policy {
	return &lfuPolicy{nodes: make(map[string]*lfuNode)}
}

func (p *lfuPolicy) touch(key string, stamp uint64) touched {
	n, ok := p.nodes[key]
	if !ok {
		n = p.obtain(key, stamp)
		p.nodes[key] = n
		p.firstBucket().pushFront(n)

		return touched{added: true}
	}

	from := n.bucket
	to := p.bucketAfter(from)

	from.unlink(n)

	n.stamp = stamp
	to.pushFront(n)

	p.dropIfEmpty(from)

	return touched{}
}

func (p *lfuPolicy) remove(key string) bool {
	n, ok := p.nodes[key]
	if !ok {
		return false
	}

	p.discard(n)

	return true
}

func (p *lfuPolicy) evict(uint64) (string, bool) {
	if p.lowest == nil {
		return "", false
	}

	n := p.lowest.back
	key := n.key

	p.discard(n)

	return key, true
}

func (p *lfuPolicy) candidate() (rank, bool) {
	if p.lowest == nil {
		return rank{}, false
	}

	return rank{class: p.lowest.count, stamp: p.lowest.back.stamp}, true
}

// ranksByClass marks the policy as ranking by write count before age.
func (*lfuPolicy) ranksByClass() {}

func (p *lfuPolicy) size() int { return len(p.nodes) }

func (p *lfuPolicy) each(visit func(key string)) {
	for key := range p.nodes {
		visit(key)
	}
}

func (p *lfuPolicy) reset() {
	*p = lfuPolicy{nodes: make(map[string]*lfuNode)}
}

// obtain returns an unlinked node for key, reusing the node of a
// dropped key when one is at hand.
func (p *lfuPolicy) obtain(key string, stamp uint64) *lfuNode {
	n := p.spare
	if n == nil {
		return &lfuNode{key: key, stamp: stamp}
	}

	p.spare = n.next
	p.spares--

	n.key = key
	n.stamp = stamp
	n.next = nil

	return n
}

// discard removes n from its bucket and from the index, and keeps the
// node for reuse while there is room for spares.
func (p *lfuPolicy) discard(n *lfuNode) {
	bucket := n.bucket

	delete(p.nodes, n.key)
	bucket.unlink(n)
	p.dropIfEmpty(bucket)

	if p.spares >= spareNodeLimit {
		return
	}

	*n = lfuNode{next: p.spare}
	p.spare = n
	p.spares++
}

// firstBucket returns the bucket of keys written once, creating it at
// the head of the chain when it is missing.
func (p *lfuPolicy) firstBucket() *lfuBucket {
	if p.lowest != nil && p.lowest.count == 1 {
		return p.lowest
	}

	bucket := &lfuBucket{count: 1, next: p.lowest}
	if p.lowest != nil {
		p.lowest.prev = bucket
	}

	p.lowest = bucket

	return bucket
}

// bucketAfter returns the bucket for keys written once more than those
// in bucket, creating it right behind bucket when it is missing.
func (*lfuPolicy) bucketAfter(bucket *lfuBucket) *lfuBucket {
	if bucket.next != nil && bucket.next.count == bucket.count+1 {
		return bucket.next
	}

	created := &lfuBucket{count: bucket.count + 1, prev: bucket, next: bucket.next}
	if bucket.next != nil {
		bucket.next.prev = created
	}

	bucket.next = created

	return created
}

// dropIfEmpty takes bucket out of the chain once it holds no key.
func (p *lfuPolicy) dropIfEmpty(bucket *lfuBucket) {
	if bucket.front != nil {
		return
	}

	if bucket.prev != nil {
		bucket.prev.next = bucket.next
	} else {
		p.lowest = bucket.next
	}

	if bucket.next != nil {
		bucket.next.prev = bucket.prev
	}
}

// pushFront links n in as the newest key of the bucket.
func (b *lfuBucket) pushFront(n *lfuNode) {
	n.bucket = b
	n.prev = nil
	n.next = b.front

	if b.front != nil {
		b.front.prev = n
	} else {
		b.back = n
	}

	b.front = n
}

// unlink takes n out of the bucket.
func (b *lfuBucket) unlink(n *lfuNode) {
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		b.front = n.next
	}

	if n.next != nil {
		n.next.prev = n.prev
	} else {
		b.back = n.prev
	}

	n.prev = nil
	n.next = nil
	n.bucket = nil
}
