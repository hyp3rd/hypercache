package eviction

import (
	"strconv"
	"testing"
)

func TestClock_EvictsWhenHandFindsColdPage(t *testing.T) {
	t.Parallel()

	clk, err := NewClockAlgorithm(2)
	if err != nil {
		t.Fatalf("NewClockAlgorithm error: %v", err)
	}

	clk.Set("a", 1)
	clk.Set("b", 2)

	// Touch 'a' once to increment its AccessCount; leave 'b' cold
	if _, ok := clk.Get("a"); !ok {
		t.Fatalf("expected to get 'a'")
	}

	// Eviction may require multiple passes due to access count decrements.
	// Loop until 'b' is evicted (within a few attempts).
	var (
		key string
		ok  bool
	)

	for range 3 {
		key, ok = clk.Evict()
		if ok && key == "b" {
			break
		}
	}

	if !ok || key != "b" {
		t.Fatalf("expected to evict 'b' first within retries, got %q ok=%v", key, ok)
	}

	// Now evict the remaining 'a', possibly requiring one more pass.
	key, ok = clk.Evict()
	if !ok {
		key, ok = clk.Evict()
	}

	if !ok || key != "a" {
		t.Fatalf("expected to evict 'a' second, got %q ok=%v", key, ok)
	}
}

func TestClock_ZeroCapacity_NoOp(t *testing.T) {
	t.Parallel()

	clk, err := NewClockAlgorithm(0)
	if err != nil {
		t.Fatalf("NewClockAlgorithm error: %v", err)
	}

	clk.Set("a", 1)

	if _, ok := clk.Get("a"); ok {
		t.Fatalf("expected Get to miss on zero-capacity cache")
	}

	if key, ok := clk.Evict(); ok || key != "" {
		t.Fatalf("expected no eviction on zero-capacity, got %q ok=%v", key, ok)
	}
}

func TestClock_Delete_RemovesItem(t *testing.T) {
	t.Parallel()

	clk, err := NewClockAlgorithm(2)
	if err != nil {
		t.Fatalf("NewClockAlgorithm error: %v", err)
	}

	clk.Set("a", 1)
	clk.Set("b", 2)
	clk.Delete("a")

	if _, ok := clk.Get("a"); ok {
		t.Fatalf("expected 'a' to be deleted")
	}

	// Evict should not return deleted key
	// Loop a couple of times due to potential decrements
	for range 3 {
		if key, ok := clk.Evict(); ok {
			if key == "a" {
				t.Fatalf("did not expect to evict deleted key 'a'")
			}

			if key == "b" {
				return
			}
		}
	}

	t.Fatalf("expected to eventually evict 'b'")
}

// fillClock adds the given keys in order and fails the test on error.
func fillClock(t *testing.T, capacity int, keys ...string) *ClockAlgorithm {
	t.Helper()

	clk, err := NewClockAlgorithm(capacity)
	if err != nil {
		t.Fatalf("NewClockAlgorithm error: %v", err)
	}

	for _, key := range keys {
		clk.Set(key, key)
	}

	return clk
}

// TestClock_EvictFindsVictimAmongFreshKeys fills the clock with keys
// that were never read again. Evict has a victim on the first call: a
// key that is only added does not count as referenced.
func TestClock_EvictFindsVictimAmongFreshKeys(t *testing.T) {
	t.Parallel()

	clk := fillClock(t, 4, "a", "b", "c", "d")

	key, ok := clk.Evict()
	if !ok || key != "a" {
		t.Fatalf("first Evict on a full clock: got (%q, %v), want the oldest key a", key, ok)
	}
}

// TestClock_SetKeepsNewKeyWhenFull adds a key to a full clock. The new
// key is held afterwards and the oldest one made room for it.
func TestClock_SetKeepsNewKeyWhenFull(t *testing.T) {
	t.Parallel()

	clk := fillClock(t, 4, "a", "b", "c", "d")

	clk.Set("e", "e")

	if _, ok := clk.Get("e"); !ok {
		t.Fatal("Set on a full clock dropped the new key")
	}

	if _, ok := clk.Get("a"); ok {
		t.Fatal("the oldest key is still held after a key was added to a full clock")
	}

	for _, key := range []string{"b", "c", "d"} {
		if _, ok := clk.Get(key); !ok {
			t.Fatalf("key %q left although only one key had to make room", key)
		}
	}
}

// TestClock_EvictsInArrivalOrder checks that keys nobody touched again
// leave in the order they arrived, and that removing one key and adding
// another does not move the hand.
func TestClock_EvictsInArrivalOrder(t *testing.T) {
	t.Parallel()

	clk := fillClock(t, 8, "a", "b", "c", "d", "e", "f", "g", "h")

	clk.Delete("g")
	clk.Set("x", "x")

	for _, want := range []string{"a", "b", "c", "d", "e", "f", "h", "x"} {
		key, ok := clk.Evict()
		if !ok || key != want {
			t.Fatalf("Evict: got (%q, %v), want %q", key, ok, want)
		}
	}

	if key, ok := clk.Evict(); ok {
		t.Fatalf("Evict on an empty clock returned %q", key)
	}
}

// TestClock_ReadSparesKeyOnceHoweverOften checks that the reference is
// a bit, not a counter: a key read a thousand times is passed over once,
// like a key read a single time.
func TestClock_ReadSparesKeyOnceHoweverOften(t *testing.T) {
	t.Parallel()

	clk := fillClock(t, 3, "hot", "warm", "cold")

	for range 1000 {
		clk.Get("hot")
	}

	clk.Get("warm")

	for _, want := range []string{"cold", "hot", "warm"} {
		key, ok := clk.Evict()
		if !ok || key != want {
			t.Fatalf("Evict: got (%q, %v), want %q", key, ok, want)
		}
	}
}

// TestClock_StaysWithinCapacity mixes writes, reads, removals and
// evictions and checks after every step that the clock holds no more
// keys than its capacity and that a key just written is held.
func TestClock_StaysWithinCapacity(t *testing.T) {
	t.Parallel()

	const (
		capacity = 8
		steps    = 50_000
		universe = 40
	)

	clk := fillClock(t, capacity)
	rng := &sequence{state: 3}

	for step := range steps {
		key := "key-" + strconv.Itoa(rng.below(universe))

		switch roll := rng.below(100); {
		case roll < 50:
			clk.Set(key, step)

			if _, ok := clk.Get(key); !ok {
				t.Fatalf("step %d: key %q is not held right after Set", step, key)
			}

		case roll < 80:
			clk.Get(key)

		case roll < 90:
			clk.Delete(key)

		default:
			held := len(clk.values)

			if _, ok := clk.Evict(); ok != (held > 0) {
				t.Fatalf("step %d: Evict reported %v with %d keys held", step, ok, held)
			}
		}

		if len(clk.values) > capacity || len(clk.values) != clk.ring.size() {
			t.Fatalf("step %d: %d values, %d keys in the ring, capacity %d", step, len(clk.values), clk.ring.size(), capacity)
		}
	}
}
