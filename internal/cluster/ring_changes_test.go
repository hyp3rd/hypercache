package cluster

import (
	"fmt"
	"math"
	"slices"
	"testing"
)

// viewOf builds a ring of the given nodes and returns it as a view.
func viewOf(replication, vnodes int, ids ...string) RingView {
	ring := NewRing(WithReplication(replication), WithVirtualNodes(vnodes))
	ring.Build(ringNodes(ids...))

	return ring.View()
}

// probeHashes returns hashes spread over the whole hash space, the ends
// of it included, plus both sides of every boundary a change names.
func probeHashes(changes []OwnershipChange) []uint64 {
	const spread = 4096

	hashes := []uint64{0, 1, math.MaxUint64 - 1, math.MaxUint64}

	for i := range spread {
		hashes = append(hashes, KeyHash(fmt.Sprintf("probe-%d", i)))
	}

	for _, change := range changes {
		hashes = append(hashes, change.First, change.Last)

		if change.First > 0 {
			hashes = append(hashes, change.First-1)
		}

		if change.Last < math.MaxUint64 {
			hashes = append(hashes, change.Last+1)
		}
	}

	return hashes
}

// changeAt returns the change that covers hash, if one does.
func changeAt(changes []OwnershipChange, hash uint64) (OwnershipChange, bool) {
	for _, change := range changes {
		if hash >= change.First && hash <= change.Last {
			return change, true
		}
	}

	return OwnershipChange{}, false
}

// assertChangesMatchLookups checks the changes between two rings against
// what the rings themselves answer: a hash lies in a change exactly when
// its owners differ, and the change names both owner lists.
func assertChangesMatchLookups(t *testing.T, from, to RingView) {
	t.Helper()

	changes := OwnershipChanges(from, to)

	for i := 1; i < len(changes); i++ {
		if changes[i].First <= changes[i-1].Last {
			t.Fatalf("change %d starts at %d, inside or before change %d ending at %d", i, changes[i].First, i-1, changes[i-1].Last)
		}
	}

	for _, hash := range probeHashes(changes) {
		before := from.OwnersInto(hash, nil)
		after := to.OwnersInto(hash, nil)
		change, changed := changeAt(changes, hash)

		if slices.Equal(before, after) {
			if changed {
				t.Fatalf("hash %d keeps its owners %v but lies in the change %+v", hash, before, change)
			}

			continue
		}

		if !changed {
			t.Fatalf("hash %d goes from %v to %v and no change covers it", hash, before, after)
		}

		if !slices.Equal(change.From, before) || !slices.Equal(change.To, after) {
			t.Fatalf("hash %d goes from %v to %v, the change says %v to %v", hash, before, after, change.From, change.To)
		}
	}
}

// The changes between two rings must say exactly what looking a key up in
// both would: which hashes changed owners, and from whom to whom.
func TestOwnershipChanges_AgreeWithLookups(t *testing.T) {
	t.Parallel()

	const vnodes = 32

	cases := map[string]struct {
		replication int
		from, to    []string
	}{
		"a node joins":                 {3, []string{"a", "b", "c"}, []string{"a", "b", "c", "d"}},
		"a node leaves":                {3, []string{"a", "b", "c", "d"}, []string{"a", "b", "d"}},
		"one node is replaced":         {2, []string{"a", "b", "c"}, []string{"a", "b", "x"}},
		"fewer nodes than replication": {3, []string{"a"}, []string{"a", "b"}},
		"single owner":                 {1, []string{"a", "b"}, []string{"a", "b", "c"}},
		"every node is replaced":       {2, []string{"a", "b"}, []string{"x", "y", "z"}},
		"many nodes, two join":         {3, []string{"a", "b", "c", "d", "e", "f", "g"}, []string{"a", "b", "c", "d", "e", "f", "g", "h", "i"}},
	}

	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			assertChangesMatchLookups(t, viewOf(tc.replication, vnodes, tc.from...), viewOf(tc.replication, vnodes, tc.to...))
		})
	}
}

// A ring rebuilt from the same members answers every lookup as before,
// so there is nothing to act on, however often it is rebuilt.
func TestOwnershipChanges_SameMembersIsNoChange(t *testing.T) {
	t.Parallel()

	ring := NewRing(WithReplication(3), WithVirtualNodes(64))
	ring.Build(ringNodes("a", "b", "c", "d"))

	before := ring.View()

	ring.Build(ringNodes("d", "c", "b", "a"))

	after := ring.View()

	if before.Version() == after.Version() {
		t.Fatal("a rebuild did not change the version of the view")
	}

	if changes := OwnershipChanges(before, after); len(changes) != 0 {
		t.Fatalf("a rebuild with the same members reports %d changes", len(changes))
	}
}

// An empty ring owns nothing: going from it to a ring, or back, changes
// the owners of every hash.
func TestOwnershipChanges_EmptyRings(t *testing.T) {
	t.Parallel()

	var none RingView

	full := viewOf(2, 16, "a", "b", "c")

	if !none.Empty() || full.Empty() {
		t.Fatalf("Empty: zero view %v, built view %v", none.Empty(), full.Empty())
	}

	assertChangesMatchLookups(t, none, full)
	assertChangesMatchLookups(t, full, none)

	if changes := OwnershipChanges(none, none); len(changes) != 0 {
		t.Fatalf("two empty rings differ in %d places", len(changes))
	}
}

// A view keeps answering for the ring it was taken from after the ring
// has been rebuilt: comparing the two is the whole point of taking one.
func TestRingView_IsUnaffectedByLaterBuilds(t *testing.T) {
	t.Parallel()

	ring := NewRing(WithReplication(2), WithVirtualNodes(16))
	ring.Build(ringNodes("a", "b"))

	view := ring.View()
	hash := KeyHash("some-key")
	before := view.OwnersInto(hash, nil)

	ring.Build(ringNodes("x", "y", "z"))

	if after := view.OwnersInto(hash, nil); !slices.Equal(before, after) {
		t.Fatalf("the view answered %v, then %v after the ring was rebuilt", before, after)
	}

	if !view.Has("a") || view.Has("x") {
		t.Fatalf("the view of {a, b} reports a=%v x=%v", view.Has("a"), view.Has("x"))
	}

	if now := ring.View(); !now.Has("x") || now.Has("a") {
		t.Fatalf("the view of {x, y, z} reports x=%v a=%v", now.Has("x"), now.Has("a"))
	}
}

// Comparing two rings is done once per membership change, on rings of
// any size a cluster has.
func BenchmarkOwnershipChanges(b *testing.B) {
	const nodes = 64

	ids := make([]string, 0, nodes+1)
	for i := range nodes {
		ids = append(ids, fmt.Sprintf("node-%03d", i))
	}

	from := viewOf(3, defaultVirtualNodes, ids...)
	to := viewOf(3, defaultVirtualNodes, append(ids, "joiner")...)

	b.ReportAllocs()

	for b.Loop() {
		if len(OwnershipChanges(from, to)) == 0 {
			b.Fatal("a join changed nothing")
		}
	}
}
