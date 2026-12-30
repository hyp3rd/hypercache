package eviction

import (
	"slices"
	"strconv"
	"testing"
)

// standalone is one of the exported algorithm types, together with what
// a test needs to look inside it.
type standalone struct {
	name string
	// addsFirst is set when the type records a new key before it evicts
	// for it, see policyStore.
	addsFirst bool
	build     func(t *testing.T, capacity int) (IAlgorithm, *policyStore)
}

// standaloneTypes returns the exported types that are built on a policy
// a tracker runs as well.
func standaloneTypes() []standalone {
	return []standalone{
		{
			name: AlgorithmLFU,
			build: func(t *testing.T, capacity int) (IAlgorithm, *policyStore) {
				t.Helper()

				algorithm, err := NewLFUAlgorithm(capacity)
				if err != nil {
					t.Fatalf("NewLFUAlgorithm: %v", err)
				}

				return algorithm, &algorithm.store
			},
		},
		{
			name: AlgorithmCAWOLFU,
			build: func(t *testing.T, capacity int) (IAlgorithm, *policyStore) {
				t.Helper()

				algorithm, err := NewCAWOLFU(capacity)
				if err != nil {
					t.Fatalf("NewCAWOLFU: %v", err)
				}

				return algorithm, &algorithm.store
			},
		},
		{
			name:      AlgorithmARC,
			addsFirst: true,
			build: func(t *testing.T, capacity int) (IAlgorithm, *policyStore) {
				t.Helper()

				algorithm, err := NewARCAlgorithm(capacity)
				if err != nil {
					t.Fatalf("NewARCAlgorithm: %v", err)
				}

				return algorithm, &algorithm.store
			},
		},
	}
}

// heldKeys returns the keys a store holds, sorted.
func heldKeys(store *policyStore) []string {
	keys := make([]string, 0, len(store.values))
	for key := range store.values {
		keys = append(keys, key)
	}

	slices.Sort(keys)

	return keys
}

// TestStandalone_EvictsInTheOrderOfAOneShardTracker gives an exported
// algorithm type and a tracker with one shard the same sequence of
// writes, with evictions asked for in between, and requires the same
// victim from both every time. Both are built for more keys than the
// test uses, so that a key leaves only when the test asks for it.
func TestStandalone_EvictsInTheOrderOfAOneShardTracker(t *testing.T) {
	t.Parallel()

	for _, tc := range standaloneTypes() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			evictSideBySide(t, tc)
		})
	}
}

// evictSideBySide is the body of
// TestStandalone_EvictsInTheOrderOfAOneShardTracker for one type.
func evictSideBySide(t *testing.T, tc standalone) {
	t.Helper()

	const (
		capacity = 256
		universe = 200
		steps    = 30_000
	)

	var (
		algorithm, store = tc.build(t, capacity)
		cache            = newTrackedCache(t, tc.name, 1, capacity)
		rng              = &sequence{state: 21}
	)

	for step := range steps {
		if rng.below(4) > 0 {
			key := "k" + strconv.Itoa(min(rng.below(universe), rng.below(universe)))

			algorithm.Set(key, step)
			cache.write(key)

			continue
		}

		want, wantOK := cache.tracker.Evict(cache.clock.tick(), cache.forget)

		got, gotOK := algorithm.Evict()
		if got != want || gotOK != wantOK {
			t.Fatalf("step %d: the %s type evicted (%q, %v), the tracker (%q, %v)", step, tc.name, got, gotOK, want, wantOK)
		}
	}

	if len(cache.victims) < steps/8 || len(store.values) != len(cache.held) {
		t.Fatalf("%d keys were evicted; the type holds %d keys, the tracker %d", len(cache.victims), len(store.values), len(cache.held))
	}
}

// TestStandalone_AtCapacityHoldsWhatAOneShardTrackerHolds fills an
// exported algorithm type beyond its capacity, so that it evicts on its
// own, and drives a tracker with one shard the same way: ARC records a
// new key and then evicts for it, the others make room first. After
// every write both must hold the same keys.
func TestStandalone_AtCapacityHoldsWhatAOneShardTrackerHolds(t *testing.T) {
	t.Parallel()

	for _, tc := range standaloneTypes() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			fillSideBySide(t, tc)
		})
	}
}

// fillSideBySide is the body of
// TestStandalone_AtCapacityHoldsWhatAOneShardTrackerHolds for one type.
func fillSideBySide(t *testing.T, tc standalone) {
	t.Helper()

	const (
		capacity = 32
		universe = 4 * capacity
		steps    = 30_000
	)

	var (
		algorithm, store = tc.build(t, capacity)
		cache            = newTrackedCache(t, tc.name, 1, capacity)
		rng              = &sequence{state: 22}
	)

	for step := range steps {
		key := "k" + strconv.Itoa(min(rng.below(universe), rng.below(universe)))

		algorithm.Set(key, step)

		if !tc.addsFirst && !cache.holds(key) && len(cache.held) >= capacity {
			cache.tracker.Evict(cache.clock.tick(), cache.forget)
		}

		cache.write(key)

		tracked := cache.tracker.Keys()
		slices.Sort(tracked)

		if held := heldKeys(store); !slices.Equal(held, tracked) {
			t.Fatalf("step %d, after writing %q: the %s type holds %v, the tracker %v", step, key, tc.name, held, tracked)
		}
	}

	if len(cache.victims) < steps/8 {
		t.Fatalf("only %d keys were evicted in %d writes", len(cache.victims), steps)
	}
}

// TestStandalone_SetKeepsTheKeyItStores checks that a key is held right
// after Set, also when the type is full of keys that rank far above a
// new one. The frequency types make room before they add the key; if
// they added it first, the new key would be the lowest and leave again
// at once.
func TestStandalone_SetKeepsTheKeyItStores(t *testing.T) {
	t.Parallel()

	for _, tc := range standaloneTypes() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			setAmongEstablishedKeys(t, tc)
		})
	}
}

// setAmongEstablishedKeys is the body of
// TestStandalone_SetKeepsTheKeyItStores for one type.
func setAmongEstablishedKeys(t *testing.T, tc standalone) {
	t.Helper()

	const (
		capacity = 8
		uses     = 20
	)

	algorithm, store := tc.build(t, capacity)

	for i := range capacity * uses {
		algorithm.Set("established-"+strconv.Itoa(i%capacity), i)
	}

	for i := range 10 * capacity {
		key := "new-" + strconv.Itoa(i)

		algorithm.Set(key, i)

		if value, ok := algorithm.Get(key); !ok || value != i {
			t.Fatalf("Get(%q) right after Set: got (%v, %v)", key, value, ok)
		}

		if len(store.values) != capacity || store.order.size() != capacity {
			t.Fatalf("after %d new keys the type holds %d values and %d keys, capacity is %d",
				i+1, len(store.values), store.order.size(), capacity)
		}
	}
}
