package backend

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// newTestInMemory builds an in-memory backend or fails the test.
func newTestInMemory(t *testing.T, opts ...Option[InMemory]) *InMemory {
	t.Helper()

	created, err := NewInMemory(opts...)
	if err != nil {
		t.Fatalf("NewInMemory: %v", err)
	}

	inMemory, ok := created.(*InMemory)
	if !ok {
		t.Fatalf("NewInMemory returned %T", created)
	}

	return inMemory
}

// storeItems adds one item per key, each with a size equal to the
// length of its key.
func storeItems(t *testing.T, inMemory *InMemory, keys ...string) {
	t.Helper()

	for _, key := range keys {
		err := inMemory.Set(t.Context(), &cache.Item{Key: key, Value: key, Size: int64(len(key)), LastAccess: time.Now()})
		if err != nil {
			t.Fatalf("Set(%q): %v", key, err)
		}
	}
}

// listedKeys returns the keys List yields for the given filters.
func listedKeys(t *testing.T, inMemory *InMemory, filters ...IFilter) []string {
	t.Helper()

	items, err := inMemory.List(t.Context(), filters...)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	keys := make([]string, 0, len(items))
	for _, item := range items {
		keys = append(keys, item.Key)
	}

	return keys
}

// TestInMemory_RemoveWithCanceledContextRemovesNothing checks that a
// Remove which reports failure has not removed anything.
func TestInMemory_RemoveWithCanceledContextRemovesNothing(t *testing.T) {
	t.Parallel()

	inMemory := newTestInMemory(t)
	keys := make([]string, 200)

	for i := range keys {
		keys[i] = "key-" + strconv.Itoa(i)
	}

	storeItems(t, inMemory, keys...)

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	for _, key := range keys {
		err := inMemory.Remove(canceled, key)
		if !errors.Is(err, sentinel.ErrTimeoutOrCanceled) {
			t.Fatalf("Remove with a canceled context: got %v, want ErrTimeoutOrCanceled", err)
		}
	}

	if count := inMemory.Count(t.Context()); count != len(keys) {
		t.Fatalf("%d of %d items were removed by calls that reported failure", len(keys)-count, len(keys))
	}

	err := inMemory.Remove(t.Context(), keys...)
	if err != nil || inMemory.Count(t.Context()) != 0 {
		t.Fatalf("Remove with a live context: err %v, %d items left", err, inMemory.Count(t.Context()))
	}
}

// TestInMemory_ClearWithCanceledContextClearsNothing is the same check
// for Clear.
func TestInMemory_ClearWithCanceledContextClearsNothing(t *testing.T) {
	t.Parallel()

	inMemory := newTestInMemory(t)
	storeItems(t, inMemory, "a", "b", "c")

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	for range 200 {
		err := inMemory.Clear(canceled)
		if !errors.Is(err, sentinel.ErrTimeoutOrCanceled) {
			t.Fatalf("Clear with a canceled context: got %v, want ErrTimeoutOrCanceled", err)
		}

		if count := inMemory.Count(t.Context()); count != 3 {
			t.Fatalf("a Clear that reported failure left %d of 3 items", count)
		}
	}

	err := inMemory.Clear(t.Context())
	if err != nil || inMemory.Count(t.Context()) != 0 {
		t.Fatalf("Clear with a live context: err %v, %d items left", err, inMemory.Count(t.Context()))
	}
}

// TestInMemory_RejectedSetLeavesItemUntouched checks that a failed Set
// does not modify the item the caller passed in.
func TestInMemory_RejectedSetLeavesItemUntouched(t *testing.T) {
	t.Parallel()

	inMemory := newTestInMemory(t)
	item := &cache.Item{Key: " ", Value: "value", Size: 5}

	err := inMemory.Set(t.Context(), item)
	if !errors.Is(err, sentinel.ErrInvalidKey) {
		t.Fatalf("Set with a blank key: got %v, want ErrInvalidKey", err)
	}

	if item.Value != "value" || item.Size != 5 {
		t.Fatalf("a rejected Set modified the caller's item: %+v", item)
	}

	if inMemory.Count(t.Context()) != 0 {
		t.Fatal("a rejected Set stored an item")
	}
}

// TestInMemory_SwapAndTakeReturnDisplacedItems covers the operations a
// cache builds its bookkeeping on.
func TestInMemory_SwapAndTakeReturnDisplacedItems(t *testing.T) {
	t.Parallel()

	inMemory := newTestInMemory(t)
	first := &cache.Item{Key: "key", Value: "first", Size: 5}
	second := &cache.Item{Key: "key", Value: "second", Size: 6}

	previous, err := inMemory.Swap(first)
	if err != nil || previous != nil {
		t.Fatalf("first Swap: got (%v, %v), want nothing replaced", previous, err)
	}

	previous, err = inMemory.Swap(second)
	if err != nil || previous != first {
		t.Fatalf("second Swap: got (%v, %v), want the first item", previous, err)
	}

	_, err = inMemory.Swap(&cache.Item{Key: "key"})
	if !errors.Is(err, sentinel.ErrNilValue) {
		t.Fatalf("Swap of an item without a value: got %v, want ErrNilValue", err)
	}

	taken, ok := inMemory.Take("key")
	if !ok || taken != second {
		t.Fatalf("Take: got (%v, %v), want the second item", taken, ok)
	}

	if _, again := inMemory.Take("key"); again {
		t.Fatal("Take of a removed key reported an item")
	}
}

// TestInMemory_TakeExpiredSparesLiveItems checks the conditional removal
// an expiration pass relies on.
func TestInMemory_TakeExpiredSparesLiveItems(t *testing.T) {
	t.Parallel()

	inMemory := newTestInMemory(t)
	written := time.Now()
	later := written.Add(time.Minute)

	for key, ttl := range map[string]time.Duration{"stale": time.Second, "fresh": time.Hour, "forever": 0} {
		_, err := inMemory.Swap(&cache.Item{Key: key, Value: key, LastAccess: written, Expiration: ttl})
		if err != nil {
			t.Fatalf("Swap(%q): %v", key, err)
		}
	}

	var expired []string

	inMemory.Expired(later, func(keys []string) bool {
		expired = append(expired, keys...)

		return true
	})

	if !slices.Equal(expired, []string{"stale"}) {
		t.Fatalf("Expired reported %v, want only the stale key", expired)
	}

	// The stale key is read again before the pass gets to it.
	if _, status := inMemory.ReadAt("fresh", later); status != cache.ReadHit {
		t.Fatalf("ReadAt(fresh): got %v, want a hit", status)
	}

	for _, key := range []string{"fresh", "forever", "absent"} {
		if _, ok := inMemory.TakeExpired(key, later); ok {
			t.Errorf("TakeExpired(%q) removed an item that has not expired", key)
		}
	}

	taken, ok := inMemory.TakeExpired("stale", later)
	if !ok || taken.Key != "stale" {
		t.Fatalf("TakeExpired(stale): got (%v, %v), want the item", taken, ok)
	}
}

// TestInMemory_CapacityCanChangeUnderLoad reads and writes the capacity
// from several goroutines, for the race detector.
func TestInMemory_CapacityCanChangeUnderLoad(t *testing.T) {
	t.Parallel()

	inMemory := newTestInMemory(t, WithCapacity[InMemory](10))

	var wg sync.WaitGroup

	for worker := range 4 {
		wg.Go(func() {
			for i := range 2000 {
				if worker%2 == 0 {
					inMemory.SetCapacity(100 + i)
				} else if capacity := inMemory.Capacity(); capacity < 10 {
					t.Errorf("Capacity() = %d, below every value that was set", capacity)
				}
			}
		})
	}

	wg.Wait()

	inMemory.SetCapacity(-1)

	if capacity := inMemory.Capacity(); capacity < 100 {
		t.Fatalf("a negative capacity must be ignored, got %d", capacity)
	}

	_, err := NewInMemory(WithCapacity[InMemory](-1))
	if !errors.Is(err, sentinel.ErrInvalidCapacity) {
		t.Fatalf("NewInMemory with a negative capacity: got %v, want ErrInvalidCapacity", err)
	}
}

// TestInMemory_ListAppliesFiltersInFixedOrder passes the same filters in
// every order and expects the same list each time.
func TestInMemory_ListAppliesFiltersInFixedOrder(t *testing.T) {
	t.Parallel()

	inMemory := newTestInMemory(t)
	storeItems(t, inMemory, "a", "bb", "ccc", "dddd", "eeeee")

	descending := WithSortOrderAsc(false)
	byKey := WithSortBy(constants.SortByKey.String())
	shortOnly := WithFilterFunc(func(item *cache.Item) bool { return len(item.Key) <= 3 })

	want := []string{"ccc", "bb", "a"}

	orders := map[string][]IFilter{
		"direction, field, selection": {descending, byKey, shortOnly},
		"field, direction, selection": {byKey, descending, shortOnly},
		"selection, field, direction": {shortOnly, byKey, descending},
		"selection, direction, field": {shortOnly, descending, byKey},
	}

	for name, filters := range orders {
		if got := listedKeys(t, inMemory, filters...); !slices.Equal(got, want) {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}

	if got := listedKeys(t, inMemory, byKey); !slices.Equal(got, []string{"a", "bb", "ccc", "dddd", "eeeee"}) {
		t.Errorf("ascending by key: got %v", got)
	}
}

// TestInMemory_ListSortsBySize checks the sort field the package offers
// next to key, last access, access count and expiration.
func TestInMemory_ListSortsBySize(t *testing.T) {
	t.Parallel()

	inMemory := newTestInMemory(t)
	storeItems(t, inMemory, "ccc", "a", "eeeee", "bb", "dddd")

	bySize := WithSortBy(constants.SortBySize.String())

	if got := listedKeys(t, inMemory, bySize); !slices.Equal(got, []string{"a", "bb", "ccc", "dddd", "eeeee"}) {
		t.Errorf("ascending by size: got %v", got)
	}

	if got := listedKeys(t, inMemory, WithSortOrderAsc(false), bySize); !slices.Equal(got, []string{"eeeee", "dddd", "ccc", "bb", "a"}) {
		t.Errorf("descending by size: got %v", got)
	}

	_, err := inMemory.List(t.Context(), WithSortBy("NoSuchField"))
	if err == nil {
		t.Error("an unknown sort field must be reported")
	}
}

// TestEvictionOwner_MarksBackendsThatEnforceTheirOwnCapacity pins which
// backends a cache must leave alone when it makes room.
func TestEvictionOwner_MarksBackendsThatEnforceTheirOwnCapacity(t *testing.T) {
	t.Parallel()

	owners := map[string]any{
		"DistMemory":   &DistMemory{},
		"Redis":        &Redis{},
		"RedisCluster": &RedisCluster{},
	}

	for name, candidate := range owners {
		owner, ok := candidate.(EvictionOwner)
		if !ok || !owner.OwnsEviction() {
			t.Errorf("%s must report that it owns its eviction", name)
		}
	}

	if _, ok := any(&InMemory{}).(EvictionOwner); ok {
		t.Error("the in-memory backend relies on the cache for eviction and must not claim otherwise")
	}
}
