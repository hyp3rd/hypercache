package cluster

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"sort"
	"sync"
	"sync/atomic"

	"github.com/cespare/xxhash/v2"
)

// Ring is a consistent-hash ring with virtual nodes. Every lookup reads
// an immutable snapshot through an atomic pointer, so lookups never block
// each other or a rebuild, and a rebuild swaps the whole ring in at once.
type Ring struct {
	vnPerNode   int
	replication int
	state       atomic.Pointer[ringState]
	// building orders the builds, so that the ring's version only grows
	// and always names the build that is in effect.
	building sync.Mutex
	builds   uint64 // guarded by building
}

// ringState is one immutable build of the ring.
type ringState struct {
	vnodes  []vnode  // sorted by hash, then node ID
	nodes   int      // distinct nodes on the ring
	ids     []NodeID // those nodes, sorted
	version uint64   // which build of its ring this is, counted from one
}

type vnode struct {
	hash uint64
	nid  NodeID
}

// RingOption configures ring.
type RingOption func(*Ring)

const (
	defaultVirtualNodes = 64
	// ownsStackOwners sizes the stack buffer Owns uses, so the common
	// replication factors answer without allocating.
	ownsStackOwners = 8
	// vnodeIndexBytes is the width of a virtual-node index once it no
	// longer fits in one byte.
	vnodeIndexBytes = 4
)

// WithVirtualNodes sets the number of virtual nodes per physical node.
func WithVirtualNodes(n int) RingOption {
	return func(r *Ring) {
		if n > 0 {
			r.vnPerNode = n
		}
	}
}

// WithReplication sets the replication factor (number of owners per key).
func WithReplication(n int) RingOption {
	return func(r *Ring) {
		if n > 0 {
			r.replication = n
		}
	}
}

// NewRing constructs a ring with the defaults overridden by options. The
// ring is empty until Build is called.
func NewRing(opts ...RingOption) *Ring {
	r := &Ring{vnPerNode: defaultVirtualNodes, replication: 1}
	for _, o := range opts {
		o(r)
	}

	return r
}

// Build replaces the ring with one made of the given nodes. The result
// depends only on the set of node IDs, not on their order, so every node
// that knows the same members builds the same ring.
func (r *Ring) Build(nodes []*Node) {
	vnodes := make([]vnode, 0, len(nodes)*r.vnPerNode)
	distinct := make(map[NodeID]struct{}, len(nodes))

	for _, node := range nodes {
		if node == nil {
			continue
		}

		if _, dup := distinct[node.ID]; dup {
			continue
		}

		distinct[node.ID] = struct{}{}
		vnodes = appendVirtualNodes(vnodes, node.ID, r.vnPerNode)
	}

	slices.SortFunc(vnodes, func(a, b vnode) int {
		return cmp.Or(cmp.Compare(a.hash, b.hash), cmp.Compare(a.nid, b.nid))
	})

	ids := make([]NodeID, 0, len(distinct))
	for id := range distinct {
		ids = append(ids, id)
	}

	slices.Sort(ids)

	r.building.Lock()
	defer r.building.Unlock()

	r.builds++
	r.state.Store(&ringState{vnodes: vnodes, nodes: len(distinct), ids: ids, version: r.builds})
}

// Version counts how many times the ring has been rebuilt. Key ownership
// can only have changed when it has: code that reacts to ownership
// changes compares it with the value it last acted on.
func (r *Ring) Version() uint64 { return r.View().Version() }

// Lookup returns the owners of key: the primary first, then the replicas,
// up to the replication factor or the number of nodes, whichever is
// smaller. It returns nil for an empty ring.
func (r *Ring) Lookup(key string) []NodeID {
	state := r.state.Load()
	if state == nil || len(state.vnodes) == 0 {
		return nil
	}

	return state.owners(KeyHash(key), make([]NodeID, 0, min(r.replication, state.nodes)), r.replication)
}

// LookupInto is Lookup writing the owners into dst (reset to length
// zero), so a caller with a buffer on its stack looks up owners without
// allocating.
func (r *Ring) LookupInto(key string, dst []NodeID) []NodeID {
	return r.LookupHashInto(KeyHash(key), dst)
}

// LookupHashInto is LookupInto for a caller that already has the key's
// hash (see KeyHash) and wants to compute it once.
func (r *Ring) LookupHashInto(hash uint64, dst []NodeID) []NodeID {
	dst = dst[:0]

	state := r.state.Load()
	if state == nil || len(state.vnodes) == 0 {
		return dst
	}

	return state.owners(hash, dst, r.replication)
}

// KeyHash returns where key sits in the ring's hash space. Two keys with
// nearby hashes are owned by the same nodes, which makes the hash a
// natural way to cut the key space into slices.
func KeyHash(key string) uint64 { return xxhash.Sum64String(key) }

// Owns reports whether id is one of key's owners. It does not allocate
// for replication factors up to ownsStackOwners.
func (r *Ring) Owns(key string, id NodeID) bool {
	var buf [ownsStackOwners]NodeID

	return slices.Contains(r.LookupInto(key, buf[:0]), id)
}

// Nodes returns the number of distinct nodes on the ring.
func (r *Ring) Nodes() int {
	state := r.state.Load()
	if state == nil {
		return 0
	}

	return state.nodes
}

// Replication returns replication factor.
func (r *Ring) Replication() int { return r.replication }

// VirtualNodesPerNode returns configured virtual nodes per physical node.
func (r *Ring) VirtualNodesPerNode() int { return r.vnPerNode }

// VNodeHashes returns a copy of vnode hash values as hex strings (debug only).
func (r *Ring) VNodeHashes() []string {
	state := r.state.Load()
	if state == nil {
		return []string{}
	}

	out := make([]string, 0, len(state.vnodes))
	for _, v := range state.vnodes {
		out = append(out, fmt.Sprintf("%016x:%s", v.hash, v.nid))
	}

	return out
}

// owners walks the ring clockwise from the position target and appends
// the first distinct nodes it meets to dst.
func (s *ringState) owners(target uint64, dst []NodeID, replication int) []NodeID {
	want := min(replication, s.nodes)

	idx := sort.Search(len(s.vnodes), func(i int) bool { return s.vnodes[i].hash >= target })

	for i := 0; len(dst) < want && i < len(s.vnodes); i++ {
		nid := s.vnodes[(idx+i)%len(s.vnodes)].nid

		// The owner list is a handful of entries, so a scan beats a set.
		if !slices.Contains(dst, nid) {
			dst = append(dst, nid)
		}
	}

	return dst
}

// appendVirtualNodes appends count virtual nodes for id. A virtual node's
// position is the hash of the node ID followed by its index. Indexes up
// to 255 are written as one byte, the encoding every earlier ring used,
// so rings with at most 256 virtual nodes keep their placement; larger
// indexes are written as four bytes, which keeps every position distinct.
func appendVirtualNodes(vnodes []vnode, id NodeID, count int) []vnode {
	buf := make([]byte, len(id), len(id)+vnodeIndexBytes)
	copy(buf, id)

	var (
		seq   uint32
		index [vnodeIndexBytes]byte
	)

	for range count {
		binary.LittleEndian.PutUint32(index[:], seq)

		point := buf[:len(id)]
		if seq > math.MaxUint8 {
			point = append(point, index[:]...)
		} else {
			point = append(point, index[0])
		}

		vnodes = append(vnodes, vnode{hash: xxhash.Sum64(point), nid: id})
		seq++
	}

	return vnodes
}
