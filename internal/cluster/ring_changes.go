package cluster

import (
	"math"
	"slices"
)

// RingView is one build of a ring. It keeps answering for that build
// after the ring has been rebuilt, which is what lets a caller compare
// the ring it last acted on with the ring as it is now. The zero value is
// a ring without nodes.
type RingView struct {
	state       *ringState
	replication int
}

// OwnershipChange is a stretch of the hash space whose owners differ
// between two rings: every key whose hash lies between First and Last,
// both included, went from the owners From to the owners To. Both lists
// name the primary first, and either can be empty.
type OwnershipChange struct {
	First, Last uint64
	From, To    []NodeID
}

// View returns the ring as it is built now.
func (r *Ring) View() RingView {
	return RingView{state: r.state.Load(), replication: r.replication}
}

// Empty reports whether the view has no nodes, and therefore no owners
// for any key.
func (v RingView) Empty() bool { return v.state == nil || len(v.state.vnodes) == 0 }

// Version tells the builds of one ring apart: it grows with every build.
// The zero view has version zero, which no build has.
func (v RingView) Version() uint64 {
	if v.state == nil {
		return 0
	}

	return v.state.version
}

// Has reports whether the node is on the ring.
func (v RingView) Has(id NodeID) bool {
	if v.state == nil {
		return false
	}

	_, found := slices.BinarySearch(v.state.ids, id)

	return found
}

// OwnersInto returns the owners of the key with the given hash (see
// KeyHash), written into dst (reset to length zero): the primary first.
func (v RingView) OwnersInto(hash uint64, dst []NodeID) []NodeID {
	dst = dst[:0]

	if v.Empty() {
		return dst
	}

	return v.state.owners(hash, dst, v.replication)
}

// OwnershipChanges returns the stretches of the hash space whose owner
// list differs between two rings, in order of hash and without overlap.
// A key whose hash lies in none of them has the same owners, in the same
// order, in both.
//
// The owners of a hash depend only on the first virtual node at or after
// it, so they are the same for every hash between two neighbouring
// positions of the two rings taken together. The comparison therefore
// looks at one hash per such stretch: its cost follows the number of
// virtual nodes, not the number of keys.
func OwnershipChanges(from, to RingView) []OwnershipChange {
	bounds := positions(from, to)
	if len(bounds) == 0 {
		return nil
	}

	var (
		changes []OwnershipChange
		first   uint64
	)

	for _, bound := range bounds {
		changes = appendChange(changes, from, to, first, bound)

		if bound == math.MaxUint64 {
			return changes
		}

		first = bound + 1
	}

	// The hashes past the last position belong to the first virtual node
	// of each ring, as the ring closes there.
	return appendChange(changes, from, to, first, math.MaxUint64)
}

// positions returns the hashes at which either ring has a virtual node,
// each once, in ascending order.
func positions(from, to RingView) []uint64 {
	var out []uint64

	for _, view := range []RingView{from, to} {
		if view.state == nil {
			continue
		}

		for _, point := range view.state.vnodes {
			out = append(out, point.hash)
		}
	}

	slices.Sort(out)

	return slices.Compact(out)
}

// appendChange adds the stretch from first to last when its owners
// differ between the two rings. A stretch that continues the previous
// change, with the same owners on both sides, extends it instead.
func appendChange(changes []OwnershipChange, from, to RingView, first, last uint64) []OwnershipChange {
	var beforeBuf, afterBuf [ownsStackOwners]NodeID

	// Every hash of the stretch has the owners of its last one.
	before := from.OwnersInto(last, beforeBuf[:0])
	after := to.OwnersInto(last, afterBuf[:0])

	if slices.Equal(before, after) {
		return changes
	}

	if n := len(changes); n > 0 {
		previous := &changes[n-1]
		if previous.Last+1 == first && slices.Equal(previous.From, before) && slices.Equal(previous.To, after) {
			previous.Last = last

			return changes
		}
	}

	return append(changes, OwnershipChange{First: first, Last: last, From: slices.Clone(before), To: slices.Clone(after)})
}
