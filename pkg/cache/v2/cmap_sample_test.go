package v2

import (
	"fmt"
	"testing"
)

const sampleTestItems = 1000

func newSampleMap() ConcurrentMap {
	cm := New()

	for i := range sampleTestItems {
		key := fmt.Sprintf("key-%d", i)

		cm.Set(key, &Item{Key: key})
	}

	return cm
}

func TestConcurrentMap_Sample_EmptyMap(t *testing.T) {
	t.Parallel()

	cm := New()
	visited := 0

	cm.Sample(5, 0, func(string, *Item) bool {
		visited++

		return true
	})

	if visited != 0 {
		t.Fatalf("an empty map yielded %d items", visited)
	}
}

// Asking for n items yields exactly n while the map holds that many,
// wherever the walk starts.
func TestConcurrentMap_Sample_YieldsWhatWasAskedFor(t *testing.T) {
	t.Parallel()

	cm := newSampleMap()

	for start := range uint64(2 * ShardCount) {
		got := map[string]struct{}{}

		cm.Sample(7, start, func(key string, item *Item) bool {
			if item == nil || item.Key != key {
				t.Errorf("sample yielded key %q with item %+v", key, item)
			}

			got[key] = struct{}{}

			return true
		})

		if len(got) != 7 {
			t.Fatalf("start %d: sampled %d distinct items, want 7", start, len(got))
		}
	}
}

// Different starting points reach different parts of the map.
func TestConcurrentMap_Sample_StartMovesTheWalk(t *testing.T) {
	t.Parallel()

	cm := newSampleMap()
	seen := map[string]struct{}{}

	for start := range uint64(ShardCount) {
		cm.Sample(3, start, func(key string, _ *Item) bool {
			seen[key] = struct{}{}

			return true
		})
	}

	if len(seen) < 3*ShardCount/2 {
		t.Fatalf("walking every starting shard reached only %d distinct items", len(seen))
	}
}

func TestConcurrentMap_Sample_VisitorCanStop(t *testing.T) {
	t.Parallel()

	cm := newSampleMap()
	visited := 0

	cm.Sample(50, 3, func(string, *Item) bool {
		visited++

		return visited < 2
	})

	if visited != 2 {
		t.Fatalf("the walk continued after the visitor stopped it: %d visits", visited)
	}
}

// Asking for more than the map holds yields everything once.
func TestConcurrentMap_Sample_WholeMap(t *testing.T) {
	t.Parallel()

	cm := newSampleMap()
	all := map[string]struct{}{}

	cm.Sample(10*sampleTestItems, 11, func(key string, _ *Item) bool {
		all[key] = struct{}{}

		return true
	})

	if len(all) != sampleTestItems {
		t.Fatalf("sampling the whole map yielded %d of %d items", len(all), sampleTestItems)
	}
}
