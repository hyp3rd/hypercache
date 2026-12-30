package eviction

import (
	"errors"
	"runtime"
	"slices"
	"strconv"
	"testing"

	"github.com/hyp3rd/hypercache/internal/sentinel"
)

const (
	// customName is the name the tests register their own algorithm under.
	customName = "newest-first"
	// unknownName is a name no registry of the tests knows.
	unknownName = "no-such-algorithm"
)

// newestFirst is a custom algorithm for the tests: it evicts the key
// written last. It follows the IAlgorithm contract to the letter,
// including the part that makes such algorithms awkward for a cache:
// once full, Set drops a key without telling anyone.
type newestFirst struct {
	capacity int
	keys     []string
	// silentDrops counts the keys Set dropped on its own.
	silentDrops int
}

func newNewestFirst(capacity int) (IAlgorithm, error) {
	return &newestFirst{capacity: capacity}, nil
}

func (a *newestFirst) Set(key string, _ any) {
	if index := slices.Index(a.keys, key); index >= 0 {
		a.keys = slices.Delete(a.keys, index, index+1)
	} else if len(a.keys) >= a.capacity && len(a.keys) > 0 {
		a.keys = a.keys[:len(a.keys)-1]
		a.silentDrops++
	}

	a.keys = append(a.keys, key)
}

func (a *newestFirst) Get(key string) (any, bool) {
	return nil, slices.Contains(a.keys, key)
}

func (a *newestFirst) Delete(key string) {
	if index := slices.Index(a.keys, key); index >= 0 {
		a.keys = slices.Delete(a.keys, index, index+1)
	}
}

func (a *newestFirst) Evict() (string, bool) {
	if len(a.keys) == 0 {
		return "", false
	}

	key := a.keys[len(a.keys)-1]

	a.keys = a.keys[:len(a.keys)-1]

	return key, true
}

// forgetful is an algorithm that breaks the contract: it never names a
// victim and reports keys it was never given.
type forgetful struct {
	evictCalls int
}

func (*forgetful) Set(string, any) {}

func (*forgetful) Get(string) (any, bool) { return nil, false }

func (*forgetful) Delete(string) {}

func (a *forgetful) Evict() (string, bool) {
	a.evictCalls++

	if a.evictCalls%2 == 0 {
		return "a-key-nobody-wrote", true
	}

	return "", false
}

func TestRegistry_ResolvesNamesWithoutRegardToCase(t *testing.T) {
	t.Parallel()

	registry := NewAlgorithmRegistry()

	for _, name := range []string{"lru", "LRU", " Lru ", "LFU", "Clock", "CAWOLFU", "arc", " ARC"} {
		algorithm, err := registry.NewAlgorithm(name, 4)
		if err != nil || algorithm == nil {
			t.Errorf("NewAlgorithm(%q): got (%v, %v), want an algorithm", name, algorithm, err)
		}

		if !registry.Has(name) {
			t.Errorf("Has(%q) = false", name)
		}
	}

	want := []string{AlgorithmARC, AlgorithmCAWOLFU, AlgorithmClock, AlgorithmLFU, AlgorithmLRU}
	if got := registry.Names(); !slices.Equal(got, want) {
		t.Errorf("Names() = %v, want %v", got, want)
	}
}

func TestRegistry_ReportsUnknownAndEmptyNames(t *testing.T) {
	t.Parallel()

	registry := NewAlgorithmRegistry()

	_, err := registry.NewAlgorithm(unknownName, 4)
	if !errors.Is(err, sentinel.ErrAlgorithmNotFound) {
		t.Errorf("unregistered name: got %v, want ErrAlgorithmNotFound", err)
	}

	_, err = registry.NewAlgorithm("  ", 4)
	if !errors.Is(err, sentinel.ErrParamCannotBeEmpty) {
		t.Errorf("empty name: got %v, want ErrParamCannotBeEmpty", err)
	}

	_, err = registry.NewAlgorithm(AlgorithmLRU, -1)
	if !errors.Is(err, sentinel.ErrInvalidCapacity) {
		t.Errorf("negative capacity: got %v, want ErrInvalidCapacity", err)
	}

	_, err = registry.NewTracker(unknownName, 4, 4)
	if !errors.Is(err, sentinel.ErrAlgorithmNotFound) {
		t.Errorf("tracker for an unregistered name: got %v, want ErrAlgorithmNotFound", err)
	}

	if registry.Has(unknownName) {
		t.Error("Has reports an algorithm that was never registered")
	}
}

// TestRegistry_ARCIsSelectableByName builds ARC the two ways this
// package selects an algorithm by name. As a tracker it must run in
// every shard as a policy of its own: an algorithm that is only known as
// an IAlgorithm runs as a single instance behind an adapter.
func TestRegistry_ARCIsSelectableByName(t *testing.T) {
	t.Parallel()

	algorithm, err := NewEvictionAlgorithm(AlgorithmARC, 4)
	if err != nil {
		t.Fatalf("NewEvictionAlgorithm(%q): %v", AlgorithmARC, err)
	}

	if _, ok := algorithm.(*ARC); !ok {
		t.Fatalf("NewEvictionAlgorithm(%q) returned %T, want *ARC", AlgorithmARC, algorithm)
	}

	tracker, err := NewTracker(AlgorithmARC, testShards, 64)
	if err != nil {
		t.Fatalf("NewTracker(%q): %v", AlgorithmARC, err)
	}

	if tracker.ShardCount() != testShards {
		t.Fatalf("the tracker runs ARC in %d shards, want %d", tracker.ShardCount(), testShards)
	}

	clock := newTestClock()
	keys := numberedKeys(200)

	for _, key := range keys {
		track(tracker, key, clock.tick())
	}

	if victims := evictAll(tracker, clock); !slices.Equal(victims, keys) {
		t.Fatalf("keys written once must leave in the order they were written; got %v...", victims[:min(len(victims), 8)])
	}
}

// TestRegistry_RegisteredAlgorithmIsUsed registers a custom algorithm
// and checks that both forms of construction pick it up.
func TestRegistry_RegisteredAlgorithmIsUsed(t *testing.T) {
	t.Parallel()

	registry := NewAlgorithmRegistry()
	registry.Register("Newest-First", newNewestFirst)

	algorithm, err := registry.NewAlgorithm(customName, 2)
	if err != nil {
		t.Fatalf("NewAlgorithm: %v", err)
	}

	if _, ok := algorithm.(*newestFirst); !ok {
		t.Fatalf("NewAlgorithm returned %T, want the registered algorithm", algorithm)
	}

	tracker, err := registry.NewTracker(customName, testShards, 4)
	if err != nil {
		t.Fatalf("NewTracker: %v", err)
	}

	clock := newTestClock()

	for _, key := range []string{"a", "b", "c"} {
		track(tracker, key, clock.tick())
	}

	if key, ok := tracker.Evict(clock.tick(), nil); !ok || key != "c" {
		t.Fatalf("Evict: got (%q, %v), want c: the registered algorithm evicts the newest key", key, ok)
	}
}

// TestRegistry_RegisterReplacesDefault registers a custom algorithm
// under the name of a default one. Trackers must run the replacement.
func TestRegistry_RegisterReplacesDefault(t *testing.T) {
	t.Parallel()

	registry := NewAlgorithmRegistry()
	registry.Register(AlgorithmLRU, newNewestFirst)

	tracker, err := registry.NewTracker(AlgorithmLRU, testShards, 8)
	if err != nil {
		t.Fatalf("NewTracker: %v", err)
	}

	clock := newTestClock()

	track(tracker, "old", clock.tick())
	track(tracker, "new", clock.tick())

	if key, ok := tracker.Evict(clock.tick(), nil); !ok || key != "new" {
		t.Fatalf("Evict: got (%q, %v), want the newest key: the replacement must be in effect", key, ok)
	}
}

// TestTracker_RegisteredAlgorithmNeverDropsSilently fills a registered
// algorithm past its capacity. The tracker must report every key the
// algorithm lets go of, so that a cache can remove it too; the algorithm
// must never get the chance to drop one on its own.
func TestTracker_RegisteredAlgorithmNeverDropsSilently(t *testing.T) {
	t.Parallel()

	const (
		capacity = 16
		writes   = 500
	)

	var instance *newestFirst

	registry := NewEmptyAlgorithmRegistry()
	registry.Register(customName, func(c int) (IAlgorithm, error) {
		instance = &newestFirst{capacity: c}

		return instance, nil
	})

	tracker, err := registry.NewTracker(customName, testShards, capacity)
	if err != nil {
		t.Fatalf("NewTracker: %v", err)
	}

	if tracker.ShardCount() != 1 {
		t.Fatalf("a registered algorithm runs as one instance, got %d shards", tracker.ShardCount())
	}

	stored := make(map[string]struct{})
	clock := newTestClock()

	for i := range writes {
		key := "key-" + strconv.Itoa(i)
		shard := tracker.Shard(key)

		shard.Lock()

		stored[key] = struct{}{}

		if victim, dropped := shard.Track(key, clock.tick()); dropped {
			delete(stored, victim)
		}

		shard.Unlock()

		if tracker.Len() > capacity || tracker.Len() != len(stored) {
			t.Fatalf("write %d: tracker holds %d keys, the store %d, capacity is %d", i, tracker.Len(), len(stored), capacity)
		}
	}

	if instance.silentDrops != 0 {
		t.Fatalf("the algorithm dropped %d keys on its own", instance.silentDrops)
	}

	tracked := tracker.Keys()
	for _, key := range tracked {
		if _, ok := stored[key]; !ok {
			t.Fatalf("tracker holds %q, which the store dropped", key)
		}
	}

	if len(tracked) != len(stored) {
		t.Fatalf("tracker holds %d keys, the store %d", len(tracked), len(stored))
	}
}

// TestTracker_RegisteredAlgorithmGrowsWithCapacity raises the capacity
// of a full registered algorithm. It then takes more keys without
// letting any go, and an algorithm that ranks by recency keeps the order
// it had: the keys it held before the resize still leave first.
func TestTracker_RegisteredAlgorithmGrowsWithCapacity(t *testing.T) {
	t.Parallel()

	registry := NewEmptyAlgorithmRegistry()
	registry.Register(customName, func(c int) (IAlgorithm, error) { return NewLRUAlgorithm(c) })

	tracker, err := registry.NewTracker(customName, 1, 2)
	if err != nil {
		t.Fatalf("NewTracker: %v", err)
	}

	clock := newTestClock()

	track(tracker, "a", clock.tick())
	track(tracker, "b", clock.tick())

	err = tracker.Resize(4)
	if err != nil {
		t.Fatalf("Resize: %v", err)
	}

	for _, key := range []string{"c", "d"} {
		shard := tracker.Shard(key)

		shard.Lock()

		victim, dropped := shard.Track(key, clock.tick())

		shard.Unlock()

		if dropped {
			t.Fatalf("writing %q after the resize dropped %q", key, victim)
		}
	}

	want := []string{"a", "b", "c", "d"}
	if victims := evictAll(tracker, clock); !slices.Equal(victims, want) {
		t.Fatalf("eviction order after the resize: got %v, want %v", victims, want)
	}
}

// TestTracker_SurvivesAlgorithmThatBreaksTheContract runs the tracker on
// an algorithm that names no usable victim. The tracker must still hand
// back every key it was given, exactly once.
func TestTracker_SurvivesAlgorithmThatBreaksTheContract(t *testing.T) {
	t.Parallel()

	registry := NewEmptyAlgorithmRegistry()
	registry.Register(customName, func(int) (IAlgorithm, error) { return &forgetful{}, nil })

	tracker, err := registry.NewTracker(customName, 1, 8)
	if err != nil {
		t.Fatalf("NewTracker: %v", err)
	}

	clock := newTestClock()
	keys := numberedKeys(8)

	for _, key := range keys {
		track(tracker, key, clock.tick())
	}

	victims := evictAll(tracker, clock)
	slices.Sort(victims)

	if !slices.Equal(victims, keys) {
		t.Fatalf("evicted %v, want every key written exactly once: %v", victims, keys)
	}
}

// TestAlgorithms_BuildWithoutReservingMemory builds each algorithm for a
// capacity of ten million keys. Nothing is stored yet, so nothing of
// that size may be allocated: an algorithm grows as keys arrive.
func TestAlgorithms_BuildWithoutReservingMemory(t *testing.T) {
	t.Parallel()

	const (
		hugeCapacity = 10_000_000
		budget       = 32 << 20
	)

	for _, name := range NewAlgorithmRegistry().Names() {
		allocated := allocatedBy(func() {
			algorithm, err := NewEvictionAlgorithm(name, hugeCapacity)
			if err != nil {
				t.Fatalf("NewEvictionAlgorithm(%q): %v", name, err)
			}

			runtime.KeepAlive(algorithm)
		})

		if allocated > budget {
			t.Errorf("%s: building for capacity %d allocated %d bytes, want at most %d", name, hugeCapacity, allocated, budget)
		}
	}
}
