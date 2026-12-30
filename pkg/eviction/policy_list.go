package eviction

const (
	// spareNodeLimit bounds the unlinked nodes a list keeps for reuse. A
	// cache at capacity adds and drops a key on every write, so a short
	// spare chain removes that allocation without pinning the memory of
	// a list that has shrunk for good.
	spareNodeLimit = 64
	// firstNodeBlock and largestNodeBlock bound the number of nodes a
	// list allocates at a time. Nodes come in blocks because a list that
	// grows by one key per write would otherwise allocate on every one;
	// the blocks start small so that a list of a few keys stays small.
	firstNodeBlock   = 4
	largestNodeBlock = 64
)

// node is one key in a keyChain.
//
// The fields after next belong to one policy each. They share the node
// because they fit into the room its alignment leaves over anyway: a
// node is the same size with them as without.
type node struct {
	key   string
	stamp uint64
	prev  *node
	next  *node
	// referenced is the second-chance bit of the clock policy.
	referenced bool
	// count is the number of writes the frequency policy has seen for
	// the key since it was added, and slot the place in that policy's
	// ring the key is linked at.
	count uint8
	slot  uint8
	// list names the list of the ARC policy the key is in.
	list uint8
}

// keyChain is a doubly linked list of keys ordered by stamp: the front
// holds the newest key, the back the oldest.
type keyChain struct {
	front *node
	back  *node
}

// pushFront links n in as the newest key.
func (l *keyChain) pushFront(n *node) {
	n.prev = nil
	n.next = l.front

	if l.front != nil {
		l.front.prev = n
	} else {
		l.back = n
	}

	l.front = n
}

// unlink takes n out of the list.
func (l *keyChain) unlink(n *node) {
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		l.front = n.next
	}

	if n.next != nil {
		n.next.prev = n.prev
	} else {
		l.back = n.prev
	}

	n.prev = nil
	n.next = nil
}

// moveToFront makes n the newest key.
func (l *keyChain) moveToFront(n *node) {
	if l.front == n {
		return
	}

	l.unlink(n)
	l.pushFront(n)
}

// nodePool hands out the nodes of a policy's lists and takes back those
// of keys the policy dropped.
type nodePool struct {
	spare  *node
	spares int
	// block holds nodes that were allocated together and not used yet.
	block []node
	// blockSize is the size of the block allocated last.
	blockSize int
}

// obtain returns an unlinked node for key: a spare one when there is
// one, otherwise the next of the current block.
func (l *nodePool) obtain(key string, stamp uint64) *node {
	n := l.spare
	if n != nil {
		l.spare = n.next
		l.spares--

		n.next = nil
	} else {
		n = l.allocate()
	}

	n.key = key
	n.stamp = stamp

	return n
}

// allocate takes a node from the current block, starting a new block,
// twice the size of the last, when that one is used up.
func (l *nodePool) allocate() *node {
	if len(l.block) == 0 {
		l.blockSize = min(max(2*l.blockSize, firstNodeBlock), largestNodeBlock)
		l.block = make([]node, l.blockSize)
	}

	n := &l.block[0]

	l.block = l.block[1:]

	return n
}

// release keeps an unlinked node for reuse, up to spareNodeLimit. The
// key is cleared so the pool does not keep its bytes alive.
func (l *nodePool) release(n *node) {
	if l.spares >= spareNodeLimit {
		return
	}

	*n = node{next: l.spare}
	l.spare = n
	l.spares++
}

// keyList is a keyChain that comes with the pool its nodes are taken
// from, for the policies that keep all their keys in one list.
type keyList struct {
	keyChain
	nodePool
}

// clear empties the list and drops the spare nodes.
func (l *keyList) clear() {
	*l = keyList{}
}
