package eviction

import (
	"strconv"
	"testing"
)

// TestCAWOLFU_KeyWrittenOftenOutlivesKeysWrittenOnce separates the
// algorithm from the order of the last write. A key written ten times is
// followed by three times the capacity in keys written once: by recency
// alone it would be the first to go.
func TestCAWOLFU_KeyWrittenOftenOutlivesKeysWrittenOnce(t *testing.T) {
	t.Parallel()

	const (
		capacity = 64
		often    = "written-often"
	)

	for _, shards := range []int{1, 4} {
		t.Run("shards="+strconv.Itoa(shards), func(t *testing.T) {
			t.Parallel()

			cache := newTrackedCache(t, AlgorithmCAWOLFU, shards, capacity)

			for range 10 {
				cache.write(often)
			}

			cache.writeOnce(0, 3*capacity)

			if !cache.holds(often) {
				t.Fatalf("a key written ten times was evicted by %d keys written once each", 3*capacity)
			}

			cache.requireInStep(t)
		})
	}
}

// TestCAWOLFU_KeyThatKeepsComingBackOutlivesOneTimeKeys covers the
// memory that survives eviction. The key is never written twice while it
// is held, so its exact count is one every time, like that of the keys
// around it. What tells it apart is that it was written again after each
// eviction; once that has happened three times it must stay through
// more than a whole turnover of the cache, which the order of writes
// alone would not let it do.
func TestCAWOLFU_KeyThatKeepsComingBackOutlivesOneTimeKeys(t *testing.T) {
	t.Parallel()

	const (
		capacity  = 64
		returning = "returning"
		comebacks = 3
		// patience bounds the wait for an eviction that has to happen.
		patience = 50 * capacity
	)

	cache := newTrackedCache(t, AlgorithmCAWOLFU, 1, capacity)
	written := 0

	for range comebacks {
		cache.write(returning)

		for waited := 0; cache.holds(returning); waited++ {
			if waited > patience {
				t.Fatalf("the key was not evicted by %d keys written after it", patience)
			}

			cache.writeOnce(written, 1)

			written++
		}
	}

	cache.write(returning)
	cache.writeOnce(written, 2*capacity)

	if !cache.holds(returning) {
		t.Fatalf("a key written again after each of %d evictions was evicted by the next %d keys written once each",
			comebacks, 2*capacity)
	}

	cache.requireInStep(t)
}

// TestCAWOLFU_WritesToAHeldKeyAreRemembered checks that the memory
// counts every write, not only the one that adds a key. The key is
// written a dozen times while it is held, removed, and written once
// more. It comes back with what the sketch counted for it and outlasts
// several turnovers of the cache; counted only when it was added, it
// would be back at the count of a key seen twice and gone after two.
func TestCAWOLFU_WritesToAHeldKeyAreRemembered(t *testing.T) {
	t.Parallel()

	const (
		capacity = 64
		busy     = "written-while-held"
		writes   = 12
	)

	cache := newTrackedCache(t, AlgorithmCAWOLFU, 1, capacity)

	for range writes {
		cache.write(busy)
	}

	cache.remove(busy)
	cache.write(busy)
	cache.writeOnce(0, 6*capacity)

	if !cache.holds(busy) {
		t.Fatalf("a key written %d times before it was removed was evicted by %d keys written once each", writes, 6*capacity)
	}

	cache.requireInStep(t)
}

// TestCAWOLFU_WithoutACapacityRanksLikeLFU drives a tracker that was
// told no capacity. There is nothing to size a sketch by, so "cawolfu"
// keeps none and has to give up the same keys as "lfu", one for one.
func TestCAWOLFU_WithoutACapacityRanksLikeLFU(t *testing.T) {
	t.Parallel()

	const (
		steps    = 20_000
		universe = 300
	)

	var (
		plain  = newTestTracker(t, AlgorithmLFU, 4)
		memory = newTestTracker(t, AlgorithmCAWOLFU, 4)
		clock  = newTestClock()
		rng    = &sequence{state: 31}
	)

	for step := range steps {
		now := clock.tick()

		if rng.below(3) > 0 {
			key := "k" + strconv.Itoa(min(rng.below(universe), rng.below(universe)))

			track(plain, key, now)
			track(memory, key, now)

			continue
		}

		want, wantOK := plain.Evict(now, nil)

		got, gotOK := memory.Evict(now, nil)
		if got != want || gotOK != wantOK {
			t.Fatalf("step %d: cawolfu evicted (%q, %v), lfu (%q, %v)", step, got, gotOK, want, wantOK)
		}
	}

	for i := range memory.shards {
		subject, ok := memory.shards[i].policy.(*cawolfuPolicy)
		if !ok || subject.sketch.table != nil || subject.sketch.limit != 0 {
			t.Fatalf("shard %d runs %T with a sketch of %d words", i, memory.shards[i].policy, len(subject.sketch.table))
		}
	}
}
