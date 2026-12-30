package eviction

import "testing"

func TestARC_BasicSetGetAndEvict(t *testing.T) {
	t.Parallel()

	arc, err := NewARCAlgorithm(2)
	if err != nil {
		t.Fatalf("NewARCAlgorithm error: %v", err)
	}

	arc.Set("a", 1)
	arc.Set("b", 2)

	if v, ok := arc.Get("a"); !ok {
		t.Fatalf("expected a present, got ok=%v", ok)
	} else if got, ok := v.(int); !ok || got != 1 {
		t.Fatalf("expected a=1, got %v", v)
	}

	// Insert c, causing an eviction
	arc.Set("c", 3)

	// One of a/b should be evicted; the other should remain.
	if _, ok := arc.Get("a"); !ok {
		if _, ok2 := arc.Get("b"); !ok2 {
			t.Fatalf("expected one of 'a' or 'b' to remain resident")
		}
	}
}

func TestARC_ZeroCapacity_NoOp(t *testing.T) {
	t.Parallel()

	arc, err := NewARCAlgorithm(0)
	if err != nil {
		t.Fatalf("NewARCAlgorithm error: %v", err)
	}

	arc.Set("a", 1)

	if _, ok := arc.Get("a"); ok {
		t.Fatalf("expected miss on zero-capacity")
	}

	if key, ok := arc.Evict(); ok || key != "" {
		t.Fatalf("expected no eviction on zero-capacity, got %q ok=%v", key, ok)
	}
}

func TestARC_Delete_RemovesResidentAndGhost(t *testing.T) {
	t.Parallel()

	arc, err := NewARCAlgorithm(2)
	if err != nil {
		t.Fatalf("NewARCAlgorithm error: %v", err)
	}

	arc.Set("a", 1)
	arc.Set("b", 2)
	arc.Delete("a")

	if _, ok := arc.Get("a"); ok {
		t.Fatalf("expected 'a' deleted")
	}

	// create a ghost by forcing eviction
	arc.Set("c", 3)
	arc.Delete("b") // whether resident or ghost, Delete should handle it
}

// TestARC_KeyEvictedAndWrittenAgainIsKept follows a key out of the
// cache and back in. "b" is evicted while "a", which was read, stays.
// When "b" is written again ARC remembers that it evicted it not long
// ago, takes that as a sign that it gives up new keys too early, and
// keeps "b" where it used to keep "a".
func TestARC_KeyEvictedAndWrittenAgainIsKept(t *testing.T) {
	t.Parallel()

	arc, err := NewARCAlgorithm(2)
	if err != nil {
		t.Fatalf("NewARCAlgorithm error: %v", err)
	}

	arc.Set("a", 1)
	arc.Set("b", 2)

	if _, ok := arc.Get("a"); !ok {
		t.Fatal("expected a present")
	}

	arc.Set("c", 3)

	if _, ok := arc.Get("b"); ok {
		t.Fatal("b was written once and must make room for c")
	}

	arc.Set("b", 20)

	if v, ok := arc.Get("b"); !ok || v != 20 {
		t.Fatalf("expected b=20 after it was written again, got (%v, %v)", v, ok)
	}

	if _, ok := arc.Get("a"); ok {
		t.Fatal("a must have made room for the key that came back")
	}

	if _, ok := arc.Get("c"); !ok {
		t.Fatal("c must still be held")
	}
}

// TestARC_DeleteForgetsAnEvictedKey deletes a key ARC no longer holds
// but still remembers. Written again, it is a new key like any other.
func TestARC_DeleteForgetsAnEvictedKey(t *testing.T) {
	t.Parallel()

	arc, err := NewARCAlgorithm(2)
	if err != nil {
		t.Fatalf("NewARCAlgorithm error: %v", err)
	}

	arc.Set("a", 1)
	arc.Set("b", 2)
	arc.Get("a")
	arc.Set("c", 3) // evicts b, which ARC remembers
	arc.Delete("b")
	arc.Set("b", 20)

	// Had ARC still remembered b, a would have left, as in
	// TestARC_KeyEvictedAndWrittenAgainIsKept. As a new key, b takes
	// the place of c, the other key written once.
	if _, ok := arc.Get("a"); !ok {
		t.Fatal("a must stay: b came back as a key ARC has never seen")
	}

	if _, ok := arc.Get("c"); ok {
		t.Fatal("c must have made room for b")
	}
}
