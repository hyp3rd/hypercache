package eviction

import (
	"strconv"
	"testing"
)

// TestLFU_OldHeavyHitterIsEvictedOnceNewerKeysHavePassed checks the
// aging. A key written fifty times and then never again must not stay
// for good: every eviction raises the age the newer keys start from, and
// once that has caught up with the fifty writes the key leaves. A count
// that never ages keeps it forever.
func TestLFU_OldHeavyHitterIsEvictedOnceNewerKeysHavePassed(t *testing.T) {
	t.Parallel()

	const (
		capacity = 10
		writes   = 50
		heavy    = "written-often-long-ago"
		// The key outlives about one turnover of the cache per write it
		// received; twice that many keys must have pushed it out.
		passing = 2 * writes * capacity
	)

	for _, shards := range []int{1, 4} {
		t.Run("shards="+strconv.Itoa(shards), func(t *testing.T) {
			t.Parallel()

			cache := newTrackedCache(t, AlgorithmLFU, shards, capacity)

			for range writes {
				cache.write(heavy)
			}

			// The writes still count for something: a single turnover
			// of the cache must not push the key out.
			cache.writeOnce(0, capacity)

			if !cache.holds(heavy) {
				t.Fatalf("a key written %d times was evicted by %d keys written once each", writes, capacity)
			}

			cache.writeOnce(capacity, passing)

			if cache.holds(heavy) {
				t.Fatalf("a key written %d times and then never again is still held after %d newer keys passed through a cache of %d",
					writes, capacity+passing, capacity)
			}

			cache.requireInStep(t)
		})
	}
}

// TestLFU_HeavyHitterThatIsStillWrittenStays is the other half: aging
// must not cost a key its place while it keeps being written. The key is
// written twice per turnover of the cache, so it is always written again
// before its turn to leave comes, and each of those writes adds to its
// count.
func TestLFU_HeavyHitterThatIsStillWrittenStays(t *testing.T) {
	t.Parallel()

	const (
		capacity = 10
		between  = capacity / 2
		heavy    = "still-written"
		rounds   = 1000
	)

	for _, shards := range []int{1, 4} {
		t.Run("shards="+strconv.Itoa(shards), func(t *testing.T) {
			t.Parallel()

			cache := newTrackedCache(t, AlgorithmLFU, shards, capacity)

			for round := range rounds {
				cache.write(heavy)
				cache.writeOnce(round*between, between)

				if !cache.holds(heavy) {
					t.Fatalf("round %d: a key written twice per turnover of the cache was evicted", round)
				}
			}

			cache.requireInStep(t)
		})
	}
}

// agedKey is one key of the reference model of the frequency policy.
type agedKey struct {
	priority uint64
	count    uint64
	stamp    uint64
}

// agedModel is the frequency policy with aging as its definition reads,
// for one shard: a map, and a search through all of it for the key with
// the lowest priority. The age belongs to all shards of a tracker, so
// the models of one test share it.
type agedModel struct {
	age  *uint64
	keys map[string]agedKey
}

func newAgedModel(age *uint64) *agedModel {
	return &agedModel{age: age, keys: make(map[string]agedKey)}
}

// lowest returns the key that is evicted next: the one with the lowest
// priority, and among those the one written longest ago.
func (m *agedModel) lowest() (string, agedKey, bool) {
	var (
		lowestKey string
		lowest    agedKey
		found     bool
	)

	for key, entry := range m.keys {
		if !found || entry.priority < lowest.priority || (entry.priority == lowest.priority && entry.stamp < lowest.stamp) {
			lowestKey, lowest, found = key, entry, true
		}
	}

	return lowestKey, lowest, found
}

// anchor is where the window of priorities this shard can hold starts:
// at the lowest priority it holds, and never above the age.
func (m *agedModel) anchor() uint64 {
	_, lowest, found := m.lowest()
	if !found || *m.age < lowest.priority {
		return *m.age
	}

	return lowest.priority
}

// touch records a write. A key that is not held starts with the given
// count. It reports whether the key was added.
func (m *agedModel) touch(key string, stamp, initial uint64) bool {
	entry, held := m.keys[key]
	if held {
		// The key takes a new place, so the window is that of the
		// other keys.
		delete(m.keys, key)

		entry.count = min(entry.count+1, lfuMaxCount)
	} else {
		entry.count = initial
	}

	entry.priority = min(*m.age+entry.count, m.anchor()+lfuMaxCount)
	entry.stamp = stamp
	m.keys[key] = entry

	return !held
}

func (m *agedModel) remove(key string) bool {
	_, held := m.keys[key]

	delete(m.keys, key)

	return held
}

// evict removes the lowest key and raises the age to its priority.
func (m *agedModel) evict() (string, bool) {
	key, entry, found := m.lowest()
	if !found {
		return "", false
	}

	delete(m.keys, key)

	*m.age = max(*m.age, entry.priority)

	return key, true
}

// requireSoundRing fails the test unless the policy's ring is in order
// and holds every key of the model at the model's priority and count.
// These are the invariants the policy states for itself: the keys of a
// slot share one priority and are linked newest first, the occupancy
// map marks exactly the slots that hold a key, and every priority lies
// in a window of lfuSlots values that starts no higher than the lowest
// priority held and no higher than the age.
func requireSoundRing(t *testing.T, step int, subject *lfuPolicy, model *agedModel) {
	t.Helper()

	if subject.size() != len(model.keys) {
		t.Fatalf("step %d: the policy holds %d keys, the model %d", step, subject.size(), len(model.keys))
	}

	linked := 0

	for slot := range uint64(lfuSlots) {
		chain := &subject.ring[slot]
		marked := subject.occupied[slot/slotWordBits]&(1<<(slot%slotWordBits)) != 0

		if marked != (chain.front != nil) {
			t.Fatalf("step %d: slot %d is marked %v but its chain is empty: %v", step, slot, marked, chain.front == nil)
		}

		linked += requireSoundChain(t, step, subject, model, slot)
	}

	if linked != len(subject.nodes) {
		t.Fatalf("step %d: %d keys are linked into the ring, %d are indexed", step, linked, len(subject.nodes))
	}

	requireCandidate(t, step, subject, model)
}

// requireSoundChain checks the keys of one slot and returns their number.
func requireSoundChain(t *testing.T, step int, subject *lfuPolicy, model *agedModel, slot uint64) int {
	t.Helper()

	var (
		linked = 0
		age    = subject.age.value.Load()
		anchor = min(subject.lowest, age)
	)

	for n := subject.ring[slot].front; n != nil; n = n.next {
		linked++

		entry, held := model.keys[n.key]
		if !held || subject.nodes[n.key] != n || uint64(n.slot) != slot {
			t.Fatalf("step %d: key %q in slot %d: held by the model %v, indexed %v, records slot %d",
				step, n.key, slot, held, subject.nodes[n.key] == n, n.slot)
		}

		// A key's priority is the lowest one held plus the way round
		// the ring from the lowest slot to its own.
		priority := subject.lowest + (slot+lfuSlots-subject.lowest%lfuSlots)%lfuSlots

		if priority != entry.priority || uint64(n.count) != entry.count || n.stamp != entry.stamp {
			t.Fatalf("step %d: key %q has priority %d, count %d, stamp %d; the model has %d, %d, %d",
				step, n.key, priority, n.count, n.stamp, entry.priority, entry.count, entry.stamp)
		}

		if priority < anchor || priority > anchor+lfuMaxCount {
			t.Fatalf("step %d: key %q has priority %d outside the window [%d, %d] (age %d)",
				step, n.key, priority, anchor, anchor+lfuMaxCount, age)
		}

		if n.next != nil && n.next.stamp >= n.stamp {
			t.Fatalf("step %d: slot %d is not linked newest first: stamp %d comes before %d", step, slot, n.stamp, n.next.stamp)
		}
	}

	return linked
}

// requireCandidate checks that the policy ranks the key the model
// evicts next, with that key's priority as the class.
func requireCandidate(t *testing.T, step int, subject *lfuPolicy, model *agedModel) {
	t.Helper()

	key, want, found := model.lowest()

	got, ok := subject.candidate()
	if ok != found {
		t.Fatalf("step %d: candidate reported %v with %d keys held", step, ok, len(model.keys))
	}

	if found && (got.class != want.priority || got.stamp != want.stamp) {
		t.Fatalf("step %d: candidate is (priority %d, stamp %d), the model expects (%d, %d) for key %q",
			step, got.class, got.stamp, want.priority, want.stamp, key)
	}
}

// agedShard pairs the policy of one shard with its model.
type agedShard struct {
	subject *lfuPolicy
	model   *agedModel
}

// agedShards builds count policies that share one age, and their
// models, which share another.
func agedShards(count int) []agedShard {
	var (
		age      = &lfuAge{}
		modelAge = new(uint64)
		shards   = make([]agedShard, count)
	)

	for i := range shards {
		shards[i] = agedShard{subject: newLFUPolicy(age), model: newAgedModel(modelAge)}
	}

	return shards
}

// agedStep applies one random operation to one of the shards and to its
// model, and reports whether it was a write whose priority was cut off
// at the end of the shard's window.
//
// The shards are not treated alike. The second one has three keys, all
// written all the time, so that every key it gives up takes the age up
// by a large count. The first one is left alone for long stretches and
// hardly ever evicted from. Together they produce what concurrent
// callers leave behind in a tracker: the age runs far ahead of the keys
// of a shard, which then has to keep new keys from going round the ring
// onto the old ones.
func agedStep(t *testing.T, step int, rng *sequence, shards []agedShard, stamp uint64) bool {
	t.Helper()

	const (
		quietSteps = 3000
		universe   = 24
		hotKeys    = 3
	)

	index := rng.below(len(shards))
	if index == 0 && (step/quietSteps)%2 == 1 {
		index = 1
	}

	keys := universe
	if index == 1 {
		keys = hotKeys
	}

	var (
		shard = shards[index]
		key   = "s" + strconv.Itoa(index) + "-" + strconv.Itoa(min(rng.below(keys), rng.below(keys)))
	)

	switch roll := rng.below(100); {
	case roll < 70:
		// Once in a while a key is written many times in a row: more
		// often than a count can tell, which is where counts stop
		// growing, and enough to spread the priorities of a shard over
		// the whole ring.
		writes := 1
		if rng.below(200) == 0 {
			writes = lfuSlots + rng.below(lfuSlots)
		}

		return agedWrites(t, step, shard, key, stamp, writes)

	case roll < 78:
		if shard.subject.remove(key) != shard.model.remove(key) {
			t.Fatalf("step %d: remove(%q) disagrees with the model", step, key)
		}

	case index > 0 || roll > 98:
		want, wantOK := shard.model.evict()

		got, gotOK := shard.subject.evict(stamp)
		if got != want || gotOK != wantOK {
			t.Fatalf("step %d: evict = (%q, %v), the model expects (%q, %v)", step, got, gotOK, want, wantOK)
		}

	default:
		// The first shard keeps its keys this time.
	}

	return false
}

// agedWrites writes key to a shard and to its model the given number of
// times, and reports whether the priority the key ends up with was cut
// off at the end of the shard's window.
func agedWrites(t *testing.T, step int, shard agedShard, key string, stamp uint64, writes int) bool {
	t.Helper()

	for range writes {
		if shard.model.touch(key, stamp, 1) != shard.subject.touch(key, stamp).added {
			t.Fatalf("step %d: touch(%q) disagrees with the model on whether the key is new", step, key)
		}
	}

	entry := shard.model.keys[key]

	return entry.priority < *shard.model.age+entry.count
}

// TestLFUPolicy_MatchesTheModelAcrossShards drives several policies that
// share one age, as the shards of a tracker do, with a random sequence
// of writes, removals and evictions, and checks every one of them
// against its model after every step.
//
// The evictions do not take the lowest key of all shards, the way a
// tracker without concurrent callers does, but that of a shard picked
// at random; see agedStep for what that is meant to bring about.
func TestLFUPolicy_MatchesTheModelAcrossShards(t *testing.T) {
	t.Parallel()

	const steps = 20_000

	var (
		shards  = agedShards(3)
		rng     = &sequence{state: 11}
		stamp   uint64
		clamped int
	)

	for step := range steps {
		stamp++

		if agedStep(t, step, rng, shards, stamp) {
			clamped++
		}

		if age, want := shards[0].subject.age.value.Load(), *shards[0].model.age; age != want {
			t.Fatalf("step %d: the age is %d, the model has %d", step, age, want)
		}

		// A step changes one shard and, through the age, what the next
		// write to any other shard does. The candidate of every shard
		// is checked after every step; the rings are walked in full
		// every few steps, which is often enough to catch a ring that
		// went wrong before the evidence is gone.
		for index, each := range shards {
			if (step+index)%len(shards) == 0 {
				requireSoundRing(t, step, each.subject, each.model)
			} else {
				requireCandidate(t, step, each.subject, each.model)
			}
		}
	}

	// The test is about the window; a sequence that never ran into its
	// end would say nothing about it.
	if clamped < steps/100 {
		t.Fatalf("only %d of %d writes met the end of the window; the sequence does not exercise it", clamped, steps)
	}

	t.Logf("%d of %d steps were writes cut off at the end of the window; the age reached %d",
		clamped, steps, shards[0].subject.age.value.Load())
}

// TestLFUPolicy_NewKeyDoesNotWrapOntoOlderKeys builds the situation the
// window exists for, step by step. One shard holds two keys with low
// priorities while another shard's evictions take the age far beyond
// them. A key written to the first shard now has a priority more than a
// ring away from the lowest one held; taken round the ring unchecked it
// would land between the two older keys and leave before the second.
func TestLFUPolicy_NewKeyDoesNotWrapOntoOlderKeys(t *testing.T) {
	t.Parallel()

	var (
		age   = &lfuAge{}
		quiet = newLFUPolicy(age)
		busy  = newLFUPolicy(age)
		stamp uint64
	)

	write := func(subject *lfuPolicy, key string, times int) {
		for range times {
			stamp++

			subject.touch(key, stamp)
		}
	}

	write(quiet, "old", 1)
	write(quiet, "middle", 100)

	// Each round takes the age up by the count of the key it evicts.
	for range 3 {
		write(busy, "hot", 150)

		stamp++

		if key, ok := busy.evict(stamp); !ok || key != "hot" {
			t.Fatalf("evict from the busy shard: got (%q, %v)", key, ok)
		}
	}

	if reached := age.value.Load(); reached < 300 {
		t.Fatalf("three evictions of a key written 150 times took the age to %d, want at least 300", reached)
	}

	write(quiet, "new", 1)

	for _, want := range []string{"old", "middle", "new"} {
		stamp++

		if key, ok := quiet.evict(stamp); !ok || key != want {
			t.Fatalf("evict: got (%q, %v), want %q: a key must not overtake the keys that rank below it", key, ok, want)
		}
	}
}
