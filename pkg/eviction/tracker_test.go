package eviction

import (
	"errors"
	"math"
	"runtime"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/sentinel"
)

// testShards is the shard count the cache uses by default.
const testShards = 32

// testClock hands out times one microsecond apart, so every write in a
// test has its own place in the order whatever the real clock's
// resolution is.
type testClock struct {
	now time.Time
}

func newTestClock() *testClock {
	return &testClock{now: time.Now()}
}

func (c *testClock) tick() time.Time {
	c.now = c.now.Add(time.Microsecond)

	return c.now
}

// newTestTracker builds a tracker or fails the test.
func newTestTracker(t *testing.T, algorithm string, shards int) *Tracker {
	t.Helper()

	tracker, err := NewTracker(algorithm, shards, 0)
	if err != nil {
		t.Fatalf("NewTracker(%q, %d): %v", algorithm, shards, err)
	}

	return tracker
}

// track records one write the way a cache does: under the key's shard.
func track(tracker *Tracker, key string, at time.Time) {
	shard := tracker.Shard(key)

	shard.Lock()
	shard.Track(key, at)
	shard.Unlock()
}

// untrack forgets one key under its shard and reports whether it was tracked.
func untrack(tracker *Tracker, key string) bool {
	shard := tracker.Shard(key)

	shard.Lock()
	defer shard.Unlock()

	return shard.Untrack(key)
}

// evictAll empties the tracker and returns the victims in order.
func evictAll(tracker *Tracker, clock *testClock) []string {
	var victims []string

	for {
		key, ok := tracker.Evict(clock.tick(), nil)
		if !ok {
			return victims
		}

		victims = append(victims, key)
	}
}

// numberedKeys returns the keys "0".."n-1".
func numberedKeys(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = strconv.Itoa(i)
	}

	return keys
}

// shippedAlgorithms returns the names of the algorithms this package
// ships: those a tracker runs as a policy of its own in every shard.
func shippedAlgorithms() []string {
	return []string{AlgorithmLRU, AlgorithmLFU, AlgorithmClock, AlgorithmCAWOLFU, AlgorithmARC}
}

// TestTracker_EvictsInWriteOrderAcrossShards writes a thousand keys, which
// spread over all shards, and requires them back in exactly the order
// they were written. Every algorithm ranks keys that were written once
// by the time of that write; the tracker was told no capacity, so
// "cawolfu" has no sketch that could rank them otherwise.
func TestTracker_EvictsInWriteOrderAcrossShards(t *testing.T) {
	t.Parallel()

	for _, algorithm := range shippedAlgorithms() {
		t.Run(algorithm, func(t *testing.T) {
			t.Parallel()

			tracker := newTestTracker(t, algorithm, testShards)
			clock := newTestClock()
			keys := numberedKeys(1000)

			for _, key := range keys {
				track(tracker, key, clock.tick())
			}

			victims := evictAll(tracker, clock)
			if !slices.Equal(victims, keys) {
				t.Fatalf("keys written once must leave in the order they were written; got %v...", victims[:min(len(victims), 8)])
			}
		})
	}
}

// TestTracker_AgeAtEvictionEqualsKeysHeld keeps a fixed number of keys
// and evicts one for every key added. Every victim is then exactly as
// many writes old as there are keys held: no key leaves early because
// its shard happens to be small.
func TestTracker_AgeAtEvictionEqualsKeysHeld(t *testing.T) {
	t.Parallel()

	const (
		held   = 1000
		writes = 50 * held
	)

	tracker := newTestTracker(t, AlgorithmLRU, testShards)
	clock := newTestClock()

	for i := range writes {
		track(tracker, strconv.Itoa(i), clock.tick())

		if i < held {
			continue
		}

		key, ok := tracker.Evict(clock.tick(), nil)
		if !ok {
			t.Fatalf("write %d: Evict found nothing", i)
		}

		if want := strconv.Itoa(i - held); key != want {
			t.Fatalf("write %d: evicted %q, want %q (the key written %d writes ago)", i, key, want, held)
		}
	}
}

// TestTracker_RewriteMovesKeyBack checks the least-recently-written
// order: writing a key again makes it the last to leave.
func TestTracker_RewriteMovesKeyBack(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(t, AlgorithmLRU, testShards)
	clock := newTestClock()

	for _, key := range []string{"a", "b", "c", "d"} {
		track(tracker, key, clock.tick())
	}

	track(tracker, "a", clock.tick())
	track(tracker, "c", clock.tick())

	want := []string{"b", "d", "a", "c"}
	if victims := evictAll(tracker, clock); !slices.Equal(victims, want) {
		t.Fatalf("eviction order: got %v, want %v", victims, want)
	}
}

// TestTracker_LFUEvictsLeastWrittenAcrossShards gives keys different
// write counts and requires the rarely written ones to leave first,
// oldest first among keys written equally often.
func TestTracker_LFUEvictsLeastWrittenAcrossShards(t *testing.T) {
	t.Parallel()

	const (
		keys   = 300
		rounds = 3
	)

	tracker := newTestTracker(t, AlgorithmLFU, testShards)
	clock := newTestClock()

	// Key i is written 1 + i%rounds times; want lists the keys in the
	// order they have to leave.
	want := make([]string, 0, keys)

	for round := range rounds {
		for i := range keys {
			if i%rounds >= round {
				track(tracker, strconv.Itoa(i), clock.tick())
			}

			if i%rounds == round {
				want = append(want, strconv.Itoa(i))
			}
		}
	}

	if victims := evictAll(tracker, clock); !slices.Equal(victims, want) {
		t.Fatalf("keys must leave by write count, then by age; got %v...", victims[:min(len(victims), 8)])
	}
}

// TestTracker_ClockSparesRewrittenKeysOnce checks the second chance
// across shards: a key written again while it waits outlives the keys
// that arrived after it, once.
func TestTracker_ClockSparesRewrittenKeysOnce(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(t, AlgorithmClock, testShards)
	clock := newTestClock()

	for _, key := range []string{"a", "b", "c", "d"} {
		track(tracker, key, clock.tick())
	}

	track(tracker, "a", clock.tick())
	track(tracker, "a", clock.tick()) // a second write earns no second reprieve
	track(tracker, "c", clock.tick())

	want := []string{"b", "d", "a", "c"}
	if victims := evictAll(tracker, clock); !slices.Equal(victims, want) {
		t.Fatalf("eviction order: got %v, want %v", victims, want)
	}
}

// TestTracker_CountsAndListsWhatItTracks follows Len and Keys through
// writes, rewrites, removals and evictions.
func TestTracker_CountsAndListsWhatItTracks(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(t, AlgorithmLRU, testShards)
	clock := newTestClock()
	keys := numberedKeys(100)

	for _, key := range keys {
		track(tracker, key, clock.tick())
		track(tracker, key, clock.tick())
	}

	if tracker.Len() != len(keys) {
		t.Fatalf("Len after writing %d keys twice: got %d", len(keys), tracker.Len())
	}

	if !untrack(tracker, "7") || untrack(tracker, "7") || untrack(tracker, "never-written") {
		t.Fatal("Untrack must report true once for a tracked key and false otherwise")
	}

	victim, ok := tracker.Evict(clock.tick(), nil)
	if !ok || victim != "0" {
		t.Fatalf("Evict: got (%q, %v), want the first key written", victim, ok)
	}

	want := slices.DeleteFunc(slices.Clone(keys), func(key string) bool { return key == "7" || key == "0" })

	got := tracker.Keys()
	slices.Sort(got)
	slices.Sort(want)

	if tracker.Len() != len(want) || !slices.Equal(got, want) {
		t.Fatalf("tracker holds %d keys (Len %d), want %d", len(got), tracker.Len(), len(want))
	}
}

// TestTracker_EvictHandsVictimToDrop checks that the callback sees the
// victim before Evict returns.
func TestTracker_EvictHandsVictimToDrop(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(t, AlgorithmLRU, testShards)
	clock := newTestClock()

	track(tracker, "only", clock.tick())

	var dropped []string

	key, ok := tracker.Evict(clock.tick(), func(victim string) { dropped = append(dropped, victim) })
	if !ok || key != "only" || !slices.Equal(dropped, []string{"only"}) {
		t.Fatalf("Evict = (%q, %v), drop saw %v; want the single tracked key in both", key, ok, dropped)
	}

	if _, again := tracker.Evict(clock.tick(), func(victim string) { dropped = append(dropped, victim) }); again || len(dropped) != 1 {
		t.Fatalf("Evict on an empty tracker reported %v and called drop %d times in total", again, len(dropped))
	}
}

// TestTracker_EvictAbove_StopsAtTheLimit covers what a cache relies on
// to make room: above the limit the lowest-ranked keys leave, one per
// call, and at the limit or below it nothing leaves.
func TestTracker_EvictAbove_StopsAtTheLimit(t *testing.T) {
	t.Parallel()

	const (
		held  = 100
		limit = 60
	)

	tracker := newTestTracker(t, AlgorithmLRU, testShards)
	clock := newTestClock()
	keys := numberedKeys(held)

	for _, key := range keys {
		track(tracker, key, clock.tick())
	}

	var victims []string

	for {
		key, ok := tracker.EvictAbove(limit, clock.tick(), func(victim string) { victims = append(victims, victim) })
		if !ok {
			break
		}

		if last := victims[len(victims)-1]; last != key {
			t.Fatalf("EvictAbove returned %q but handed %q to drop", key, last)
		}
	}

	if !slices.Equal(victims, keys[:held-limit]) {
		t.Fatalf("the keys beyond the limit must leave, oldest first; got %v", victims)
	}

	if tracker.Len() != limit || len(tracker.Keys()) != limit {
		t.Fatalf("tracker holds %d keys (Len %d) after making room, want %d", len(tracker.Keys()), tracker.Len(), limit)
	}

	for _, atOrAbove := range []int{limit, limit + 1, held} {
		if key, ok := tracker.EvictAbove(atOrAbove, clock.tick(), nil); ok {
			t.Fatalf("EvictAbove(%d) evicted %q from a tracker holding %d keys", atOrAbove, key, limit)
		}
	}

	if tracker.Len() != limit {
		t.Fatalf("Len changed to %d although nothing was evicted", tracker.Len())
	}
}

// trackGroup records a write to each of count keys named after group.
func trackGroup(tracker *Tracker, group string, count int) {
	for i := range count {
		track(tracker, group+"-"+strconv.Itoa(i), time.Now())
	}
}

// makeRoom calls EvictAbove from several goroutines at once until each
// of them is told there is nothing left to evict, and returns how many
// keys left.
func makeRoom(tracker *Tracker, limit, callers int) int64 {
	var (
		wg      sync.WaitGroup
		evicted atomic.Int64
		start   = make(chan struct{})
	)

	for range callers {
		wg.Go(func() {
			<-start

			for {
				_, ok := tracker.EvictAbove(limit, time.Now(), func(string) { evicted.Add(1) })
				if !ok {
					return
				}
			}
		})
	}

	close(start)
	wg.Wait()

	return evicted.Load()
}

// TestTracker_EvictAbove_ConcurrentCallersEvictOnlyTheExcess lets many
// goroutines make room at the same moment, the way the writers of a full
// cache do. Between them they must evict exactly the keys held beyond
// the limit. A caller that acts on a count which another caller is about
// to change evicts a key the cache had room for.
func TestTracker_EvictAbove_ConcurrentCallersEvictOnlyTheExcess(t *testing.T) {
	t.Parallel()

	const (
		limit   = 256
		excess  = 24
		callers = 16
		rounds  = 300
	)

	for _, algorithm := range shippedAlgorithms() {
		t.Run(algorithm, func(t *testing.T) {
			t.Parallel()

			tracker, err := NewTracker(algorithm, testShards, limit)
			if err != nil {
				t.Fatalf("NewTracker(%q): %v", algorithm, err)
			}

			trackGroup(tracker, "held", limit)

			for round := range rounds {
				trackGroup(tracker, strconv.Itoa(round), excess)

				evicted := makeRoom(tracker, limit, callers)

				if evicted != excess || tracker.Len() != limit || len(tracker.Keys()) != limit {
					t.Fatalf("round %d: %d callers evicted %d keys for an excess of %d and left %d (Len %d), want %d left",
						round, callers, evicted, excess, len(tracker.Keys()), tracker.Len(), limit)
				}
			}
		})
	}
}

// TestTracker_ResetForgetsEverything clears a tracker the way a cache
// does when it is cleared, and reuses it.
func TestTracker_ResetForgetsEverything(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(t, AlgorithmLFU, testShards)
	clock := newTestClock()

	for _, key := range numberedKeys(500) {
		track(tracker, key, clock.tick())
	}

	tracker.LockAll()
	tracker.Reset()
	tracker.UnlockAll()

	if tracker.Len() != 0 || len(tracker.Keys()) != 0 {
		t.Fatalf("after Reset the tracker holds %d keys (Len %d)", len(tracker.Keys()), tracker.Len())
	}

	if key, ok := tracker.Evict(clock.tick(), nil); ok {
		t.Fatalf("Evict after Reset returned %q", key)
	}

	track(tracker, "again", clock.tick())

	if key, ok := tracker.Evict(clock.tick(), nil); !ok || key != "again" {
		t.Fatalf("Evict after writing to a reset tracker: got (%q, %v)", key, ok)
	}
}

// TestTracker_WithoutClockKeepsWriteOrderWithinShard passes the zero
// time. A single shard then still orders keys by the sequence of writes.
func TestTracker_WithoutClockKeepsWriteOrderWithinShard(t *testing.T) {
	t.Parallel()

	tracker := newTestTracker(t, AlgorithmLRU, 1)
	keys := numberedKeys(200)

	for _, key := range keys {
		track(tracker, key, time.Time{})
	}

	var victims []string

	for {
		key, ok := tracker.Evict(time.Time{}, nil)
		if !ok {
			break
		}

		victims = append(victims, key)
	}

	if !slices.Equal(victims, keys) {
		t.Fatalf("eviction order without a clock does not follow the write order: %v...", victims[:min(len(victims), 8)])
	}
}

// TestTracker_BuildsWithoutReservingMemory checks that the size of a new
// tracker does not depend on the capacity it is told about. Reserving
// room for ten million keys up front takes hundreds of megabytes; the
// budget is far below that. What tests running alongside allocate while
// the tracker is built is kept out of the reading by allocatedBy.
func TestTracker_BuildsWithoutReservingMemory(t *testing.T) {
	t.Parallel()

	const (
		hugeCapacity = 10_000_000
		budget       = 32 << 20
	)

	for _, algorithm := range shippedAlgorithms() {
		allocated := allocatedBy(func() {
			tracker, err := NewTracker(algorithm, testShards, hugeCapacity)
			if err != nil {
				t.Fatalf("NewTracker: %v", err)
			}

			runtime.KeepAlive(tracker)
		})

		if allocated > budget {
			t.Fatalf("%s: building a tracker for capacity %d allocated %d bytes, want at most %d", algorithm, hugeCapacity, allocated, budget)
		}
	}
}

// TestTracker_RejectsBadArguments covers the constructor's validation.
func TestTracker_RejectsBadArguments(t *testing.T) {
	t.Parallel()

	for _, shards := range []int{0, -1, 3, 12} {
		_, err := NewTracker(AlgorithmLRU, shards, 0)
		if !errors.Is(err, sentinel.ErrInvalidCapacity) {
			t.Errorf("shardCount %d: got %v, want ErrInvalidCapacity", shards, err)
		}
	}

	_, err := NewTracker(AlgorithmLRU, 4, -1)
	if !errors.Is(err, sentinel.ErrInvalidCapacity) {
		t.Errorf("negative capacity: got %v, want ErrInvalidCapacity", err)
	}

	_, err = NewTracker(unknownName, 4, 0)
	if !errors.Is(err, sentinel.ErrAlgorithmNotFound) {
		t.Errorf("unknown algorithm: got %v, want ErrAlgorithmNotFound", err)
	}
}

// trackedStore plays the part of a cache in the concurrency test: a set
// of stored keys that changes only under the tracker's shard locks.
type trackedStore struct {
	tracker *Tracker
	mu      sync.Mutex
	stored  map[string]struct{}
}

func (s *trackedStore) set(key string) {
	shard := s.tracker.Shard(key)

	shard.Lock()
	defer shard.Unlock()

	s.mu.Lock()

	s.stored[key] = struct{}{}

	s.mu.Unlock()

	shard.Track(key, time.Now())
}

func (s *trackedStore) remove(key string) {
	shard := s.tracker.Shard(key)

	shard.Lock()
	defer shard.Unlock()

	s.mu.Lock()
	delete(s.stored, key)
	s.mu.Unlock()

	shard.Untrack(key)
}

func (s *trackedStore) evict() {
	s.tracker.Evict(time.Now(), func(key string) {
		s.mu.Lock()
		delete(s.stored, key)
		s.mu.Unlock()
	})
}

// clear empties the store and the tracker the way a cache is cleared:
// with every shard held.
func (s *trackedStore) clear() {
	s.tracker.LockAll()
	defer s.tracker.UnlockAll()

	s.mu.Lock()
	clear(s.stored)
	s.mu.Unlock()

	s.tracker.Reset()
}

// churn applies a random mix of writes, removals and evictions, and
// clears everything once in a long while.
func (s *trackedStore) churn(worker, steps, universe int) {
	rng := &sequence{state: worker + 1}

	for range steps {
		key := "key-" + strconv.Itoa(rng.below(universe))

		switch roll := rng.below(1000); {
		case roll < 600:
			s.set(key)
		case roll < 800:
			s.remove(key)
		case roll < 998:
			s.evict()
		default:
			s.clear()
		}
	}
}

// TestTracker_StaysInStepUnderConcurrentWriters lets several goroutines
// write, remove and evict overlapping keys, and clear everything now and
// then. A cache that changes its storage under the shard lock must find
// the tracker holding exactly the stored keys afterwards: none it no
// longer stores, none missing, and a count that agrees.
func TestTracker_StaysInStepUnderConcurrentWriters(t *testing.T) {
	t.Parallel()

	const (
		workers  = 8
		steps    = 20_000
		universe = 512
	)

	for _, algorithm := range shippedAlgorithms() {
		t.Run(algorithm, func(t *testing.T) {
			t.Parallel()

			// A capacity below the number of different keys, so that
			// the algorithms that size something by it are exercised
			// with shards that hold more than their share.
			tracker, err := NewTracker(algorithm, testShards, universe/4)
			if err != nil {
				t.Fatalf("NewTracker(%q): %v", algorithm, err)
			}

			store := &trackedStore{tracker: tracker, stored: make(map[string]struct{})}

			var wg sync.WaitGroup

			for worker := range workers {
				wg.Go(func() { store.churn(worker, steps, universe) })
			}

			wg.Wait()

			store.requireInStep(t)
		})
	}
}

// requireInStep fails the test unless the tracker holds exactly the
// stored keys.
func (s *trackedStore) requireInStep(t *testing.T) {
	t.Helper()

	tracked := s.tracker.Keys()
	if len(tracked) != len(s.stored) || s.tracker.Len() != len(s.stored) {
		t.Fatalf("tracker holds %d keys (Len %d), the store holds %d", len(tracked), s.tracker.Len(), len(s.stored))
	}

	for _, key := range tracked {
		if _, ok := s.stored[key]; !ok {
			t.Fatalf("tracker still holds %q, which is no longer stored", key)
		}
	}
}

// TestShardShare covers how a capacity is divided among shards: rounded
// up, so that the shares together are never less than the capacity, and
// nothing at all for a cache without a capacity.
func TestShardShare(t *testing.T) {
	t.Parallel()

	cases := []struct{ capacity, shards, want int }{
		{capacity: 0, shards: 32, want: 0},
		{capacity: -1, shards: 32, want: 0},
		{capacity: 1, shards: 32, want: 1},
		{capacity: 32, shards: 32, want: 1},
		{capacity: 33, shards: 32, want: 2},
		{capacity: 96, shards: 8, want: 12},
		{capacity: 100, shards: 8, want: 13},
		{capacity: 7, shards: 1, want: 7},
		{capacity: math.MaxInt, shards: 32, want: math.MaxInt/32 + 1},
	}

	for _, tc := range cases {
		if got := shardShare(tc.capacity, tc.shards); got != tc.want {
			t.Errorf("shardShare(%d, %d) = %d, want %d", tc.capacity, tc.shards, got, tc.want)
		}
	}
}

// requireShares fails the test unless every shard of an "arc" tracker
// works with the given share and every shard of a "cawolfu" tracker has
// a sketch limited to the given number of words.
func requireShares(t *testing.T, adaptive, counting *Tracker, share, sketchWords int) {
	t.Helper()

	for i := range adaptive.shards {
		subject, ok := adaptive.shards[i].policy.(*arcPolicy)
		if !ok || subject.capacity != share {
			t.Fatalf("arc, shard %d: %T works with a share of %d, want %d", i, adaptive.shards[i].policy, subject.capacity, share)
		}

		requireARCBounds(t, share, subject)
	}

	for i := range counting.shards {
		subject, ok := counting.shards[i].policy.(*cawolfuPolicy)
		if !ok || subject.sketch.limit != sketchWords || len(subject.sketch.table) > sketchWords {
			t.Fatalf("cawolfu, shard %d: %T has a sketch of %d words limited to %d, want a limit of %d",
				i, counting.shards[i].policy, len(subject.sketch.table), subject.sketch.limit, sketchWords)
		}
	}
}

// TestTracker_TellsEveryShardItsShareOfTheCapacity follows the capacity
// from the tracker to the algorithms that size something by it, when
// the tracker is built and whenever it is resized. A capacity of zero,
// which a cache without a limit has, leaves "arc" with the smallest
// share there is and "cawolfu" without a sketch.
func TestTracker_TellsEveryShardItsShareOfTheCapacity(t *testing.T) {
	t.Parallel()

	const shards = 8

	adaptive, err := NewTracker(AlgorithmARC, shards, 100)
	if err != nil {
		t.Fatalf("NewTracker: %v", err)
	}

	counting, err := NewTracker(AlgorithmCAWOLFU, shards, 100)
	if err != nil {
		t.Fatalf("NewTracker: %v", err)
	}

	// A hundred keys over eight shards: thirteen each, and a sketch of
	// two words per key, rounded up to a power of two.
	requireShares(t, adaptive, counting, 13, 32)

	clock := newTestClock()

	for _, key := range numberedKeys(400) {
		track(adaptive, key, clock.tick())
		track(counting, key, clock.tick())
	}

	requireShares(t, adaptive, counting, 13, 32)

	for _, step := range []struct{ capacity, share, sketchWords int }{
		{capacity: 1000, share: 125, sketchWords: 256},
		{capacity: 16, share: 2, sketchWords: 8},
		{capacity: 0, share: 1, sketchWords: 0},
		{capacity: 64, share: 8, sketchWords: 16},
	} {
		resizeKeepingKeys(t, adaptive, step.capacity)
		resizeKeepingKeys(t, counting, step.capacity)

		requireShares(t, adaptive, counting, step.share, step.sketchWords)
	}
}

// resizeKeepingKeys tells a tracker a new capacity and checks that it
// tracks the keys it tracked before: a resize evicts nothing.
func resizeKeepingKeys(t *testing.T, tracker *Tracker, capacity int) {
	t.Helper()

	tracked := tracker.Len()

	err := tracker.Resize(capacity)
	if err != nil {
		t.Fatalf("Resize(%d): %v", capacity, err)
	}

	if tracker.Len() != tracked || len(tracker.Keys()) != tracked {
		t.Fatalf("Resize(%d) left %d of %d keys tracked", capacity, tracker.Len(), tracked)
	}
}

// requirePublished fails the test unless every shard has published the
// rank of the key its algorithm gives up next. Evict chooses the shard
// to take a key from by these ranks alone.
func requirePublished(t *testing.T, step int, tracker *Tracker) {
	t.Helper()

	for i := range tracker.shards {
		shard := &tracker.shards[i]

		shard.mu.Lock()

		want, holds := shard.policy.candidate()

		shard.mu.Unlock()

		if !holds {
			want = rank{}
		}

		got := rank{stamp: tracker.stamps[i].Load()}
		if tracker.classed {
			got.class = tracker.classes[i].Load()
		} else {
			want.class = 0
		}

		if got != want {
			t.Fatalf("step %d, shard %d: published rank %+v, the algorithm's candidate has %+v", step, i, got, want)
		}
	}
}

// TestTracker_PublishesTheCandidateOfEveryShard applies a random mix of
// writes, removals, evictions and changes of capacity and checks after
// every one that the published ranks are those of the candidates.
func TestTracker_PublishesTheCandidateOfEveryShard(t *testing.T) {
	t.Parallel()

	for _, algorithm := range shippedAlgorithms() {
		t.Run(algorithm, func(t *testing.T) {
			t.Parallel()

			disturbAndCheckRanks(t, algorithm)
		})
	}
}

// disturbAndCheckRanks is the body of
// TestTracker_PublishesTheCandidateOfEveryShard for one algorithm.
func disturbAndCheckRanks(t *testing.T, algorithm string) {
	t.Helper()

	const (
		steps    = 20_000
		universe = 400
		capacity = 120
	)

	tracker, err := NewTracker(algorithm, 8, capacity)
	if err != nil {
		t.Fatalf("NewTracker(%q): %v", algorithm, err)
	}

	var (
		clock = newTestClock()
		rng   = &sequence{state: 41}
	)

	for step := range steps {
		key := "k" + strconv.Itoa(min(rng.below(universe), rng.below(universe)))

		switch roll := rng.below(100); {
		case roll < 60:
			track(tracker, key, clock.tick())
		case roll < 70:
			untrack(tracker, key)
		case roll < 97:
			tracker.EvictAbove(capacity/2, clock.tick(), nil)
		default:
			err = tracker.Resize(rng.below(2 * capacity))
			if err != nil {
				t.Fatalf("step %d: Resize: %v", step, err)
			}
		}

		requirePublished(t, step, tracker)
	}
}
