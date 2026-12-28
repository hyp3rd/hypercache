package eviction

import (
	"errors"
	"strconv"
	"sync"
	"testing"

	"github.com/hyp3rd/hypercache/internal/sentinel"
)

// tieSlack is how far the order of evictions may deviate from the order
// of writes in tests that go through the wall clock. Keys of different
// shards written within one clock tick may leave in either order, so a
// test that writes in a tight loop allows a few positions either way.
const tieSlack = 16

func TestSharded_ConstructorRejectsBadShardCount(t *testing.T) {
	t.Parallel()

	cases := []int{0, -1, 3, 5, 7, 17}
	for _, n := range cases {
		_, err := NewSharded(AlgorithmLRU, 100, n)
		if err == nil {
			t.Errorf("shardCount=%d: expected error, got nil", n)
		}
	}

	// Valid power-of-two sizes succeed.
	for _, n := range []int{1, 2, 4, 8, 16, 32, 64} {
		s, err := NewSharded(AlgorithmLRU, 100, n)
		if err != nil {
			t.Errorf("shardCount=%d: unexpected error: %v", n, err)
		}

		if s == nil {
			t.Errorf("shardCount=%d: nil Sharded", n)
		}
	}
}

func TestSharded_RejectsNegativeCapacity(t *testing.T) {
	t.Parallel()

	_, err := NewSharded(AlgorithmLRU, -1, 4)
	if !errors.Is(err, sentinel.ErrInvalidCapacity) {
		t.Errorf("expected ErrInvalidCapacity, got %v", err)
	}
}

func TestSharded_RejectsUnknownAlgorithm(t *testing.T) {
	t.Parallel()

	_, err := NewSharded("nonexistent_algo", 100, 4)
	if !errors.Is(err, sentinel.ErrAlgorithmNotFound) {
		t.Errorf("expected ErrAlgorithmNotFound, got %v", err)
	}
}

// TestSharded_BasicSetGetDelete is the IAlgorithm contract.
func TestSharded_BasicSetGetDelete(t *testing.T) {
	t.Parallel()

	s, err := NewSharded(AlgorithmLRU, 256, 8)
	if err != nil {
		t.Fatalf("NewSharded: %v", err)
	}

	for i := range 200 {
		s.Set("k"+strconv.Itoa(i), i)
	}

	value, ok := s.Get("k199")
	if !ok || value != 199 {
		t.Errorf("Get(k199) = (%v, %v), want (199, true)", value, ok)
	}

	s.Delete("k199")

	if _, ok := s.Get("k199"); ok {
		t.Errorf("Delete(k199) ineffective")
	}
}

// TestSharded_HoldsItsWholeCapacity writes exactly as many keys as the
// wrapper has room for. None may be dropped: the capacity belongs to the
// whole, not to each shard in equal parts, and keys never hash evenly.
func TestSharded_HoldsItsWholeCapacity(t *testing.T) {
	t.Parallel()

	for _, capacity := range []int{10, 100, 1000} {
		s, err := NewSharded(AlgorithmLRU, capacity, 32)
		if err != nil {
			t.Fatalf("NewSharded: %v", err)
		}

		for i := range capacity {
			s.Set("key-"+strconv.Itoa(i), i)
		}

		missing := 0

		for i := range capacity {
			if _, ok := s.Get("key-" + strconv.Itoa(i)); !ok {
				missing++
			}
		}

		if missing > 0 {
			t.Errorf("capacity %d: %d of %d keys were dropped although the wrapper was never over capacity", capacity, missing, capacity)
		}
	}
}

// TestSharded_NeverExceedsCapacity writes far more keys than fit and
// counts what is left.
func TestSharded_NeverExceedsCapacity(t *testing.T) {
	t.Parallel()

	const (
		capacity = 1000
		writes   = 20 * capacity
	)

	s, err := NewSharded(AlgorithmLRU, capacity, 32)
	if err != nil {
		t.Fatalf("NewSharded: %v", err)
	}

	for i := range writes {
		s.Set("key-"+strconv.Itoa(i), i)

		if held := s.tracker.Len(); held > capacity {
			t.Fatalf("after %d writes the wrapper holds %d keys, capacity is %d", i+1, held, capacity)
		}
	}

	if held := s.tracker.Len(); held != capacity {
		t.Fatalf("after %d writes the wrapper holds %d keys, want exactly %d", writes, held, capacity)
	}

	// What survives is the most recently written keys, whichever shard
	// they landed in.
	for i := range writes - capacity - tieSlack {
		if _, ok := s.Get("key-" + strconv.Itoa(i)); ok {
			t.Fatalf("key %d of %d is still held; only the last %d writes fit", i, writes, capacity)
		}
	}
}

// TestSharded_EvictTakesTheOldestKeyOfAnyShard trims the wrapper from
// outside, the way a cache at capacity does, and measures how many
// writes old each victim is. With one ordering across all shards every
// victim is as old as the number of keys held. Picking shards in turn
// instead evicts keys a handful of writes old from small shards while
// keys many times older sit in large ones.
func TestSharded_EvictTakesTheOldestKeyOfAnyShard(t *testing.T) {
	t.Parallel()

	const (
		held   = 1000
		writes = 100 * held
	)

	// Room for four times the keys the test keeps, so Set never has to
	// make room itself.
	s, err := NewSharded(AlgorithmLRU, 4*held, 32)
	if err != nil {
		t.Fatalf("NewSharded: %v", err)
	}

	minAge, maxAge := writes, 0

	for i := range writes {
		s.Set(strconv.Itoa(i), nil)

		if i < held {
			continue
		}

		key, ok := s.Evict()
		if !ok {
			t.Fatalf("write %d: Evict found nothing with %d keys held", i, held+1)
		}

		written, convErr := strconv.Atoi(key)
		if convErr != nil {
			t.Fatalf("unexpected victim %q", key)
		}

		age := i - written

		minAge = min(minAge, age)
		maxAge = max(maxAge, age)
	}

	if minAge < held-tieSlack || maxAge > held+tieSlack {
		t.Fatalf("age of evicted keys ranges from %d to %d writes; with %d keys held every victim should be %d writes old",
			minAge, maxAge, held, held)
	}
}

// TestSharded_EvictReturnsFalseWhenAllEmpty covers the all-empty corner.
func TestSharded_EvictReturnsFalseWhenAllEmpty(t *testing.T) {
	t.Parallel()

	s, err := NewSharded(AlgorithmLRU, 32, 8)
	if err != nil {
		t.Fatalf("NewSharded: %v", err)
	}

	if _, ok := s.Evict(); ok {
		t.Errorf("Evict on empty Sharded returned ok=true")
	}
}

// TestSharded_EvictEmptiesEveryAlgorithm fills a wrapper and evicts
// until it reports empty. Every key written must come back exactly once,
// whatever the algorithm.
func TestSharded_EvictEmptiesEveryAlgorithm(t *testing.T) {
	t.Parallel()

	const keys = 64

	for _, algorithm := range []string{AlgorithmLRU, AlgorithmLFU, AlgorithmClock, AlgorithmCAWOLFU} {
		t.Run(algorithm, func(t *testing.T) {
			t.Parallel()

			s, err := NewSharded(algorithm, keys, 8)
			if err != nil {
				t.Fatalf("NewSharded: %v", err)
			}

			for i := range keys {
				s.Set("key-"+strconv.Itoa(i), i)
			}

			evicted := drain(t, s)
			if len(evicted) != keys {
				t.Fatalf("evicted %d keys before Evict reported empty, want %d", len(evicted), keys)
			}
		})
	}
}

// drain evicts until the algorithm reports empty and returns the
// victims. It fails the test when a key is evicted twice.
func drain(t *testing.T, algorithm IAlgorithm) map[string]struct{} {
	t.Helper()

	evicted := make(map[string]struct{})

	for {
		key, ok := algorithm.Evict()
		if !ok {
			return evicted
		}

		if _, twice := evicted[key]; twice {
			t.Fatalf("key %q was evicted twice", key)
		}

		evicted[key] = struct{}{}
	}
}

// TestSharded_ConcurrentSetAndEvict is the race-safety smoke test.
func TestSharded_ConcurrentSetAndEvict(t *testing.T) {
	t.Parallel()

	const capacity = 1024

	s, err := NewSharded(AlgorithmLRU, capacity, 32)
	if err != nil {
		t.Fatalf("NewSharded: %v", err)
	}

	const writers = 8

	const perWriter = 1000

	var wg sync.WaitGroup

	for w := range writers {
		wg.Go(func() {
			for i := range perWriter {
				key := "k" + strconv.Itoa(w*perWriter+i)

				s.Set(key, i)

				if i%4 == 0 {
					_, _ = s.Evict()
				}
			}
		})
	}

	wg.Wait()

	if held := s.tracker.Len(); held > capacity {
		t.Fatalf("the wrapper holds %d keys after concurrent writes, capacity is %d", held, capacity)
	}

	stored := 0
	for _, values := range s.values {
		stored += len(values)
	}

	if stored != s.tracker.Len() {
		t.Fatalf("%d values are stored for %d tracked keys", stored, s.tracker.Len())
	}
}
