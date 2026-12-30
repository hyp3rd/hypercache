package eviction

import (
	"strconv"
	"sync/atomic"
	"testing"
	"time"
)

// benchAlgorithm names a constructor of one of the exported algorithms.
type benchAlgorithm struct {
	name string
	make func(capacity int) (IAlgorithm, error)
}

// benchAlgorithms lists the algorithms the benchmarks below compare.
func benchAlgorithms() []benchAlgorithm {
	return []benchAlgorithm{
		{name: AlgorithmLRU, make: func(c int) (IAlgorithm, error) { return NewLRUAlgorithm(c) }},
		{name: AlgorithmLFU, make: func(c int) (IAlgorithm, error) { return NewLFUAlgorithm(c) }},
		{name: AlgorithmCAWOLFU, make: func(c int) (IAlgorithm, error) { return NewCAWOLFU(c) }},
		{name: AlgorithmClock, make: func(c int) (IAlgorithm, error) { return NewClockAlgorithm(c) }},
		{name: AlgorithmARC, make: func(c int) (IAlgorithm, error) { return NewARCAlgorithm(c) }},
	}
}

// benchAlgorithmKeys returns n distinct keys built ahead of the timed loop.
func benchAlgorithmKeys(n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = "key-" + strconv.Itoa(i)
	}

	return keys
}

// forEachAlgorithm runs body once per algorithm and capacity, as a
// sub-benchmark named after both. body gets an algorithm holding
// prefill keys and twice the capacity in keys: by the time a key comes
// round again it has long been evicted, so every Set adds a key.
func forEachAlgorithm(b *testing.B, capacities []int, prefill func(capacity int) int, body func(b *testing.B, algo IAlgorithm, keys []string)) {
	b.Helper()

	for _, capacity := range capacities {
		for _, algorithm := range benchAlgorithms() {
			b.Run(algorithm.name+"/n="+strconv.Itoa(capacity), func(b *testing.B) {
				algo, err := algorithm.make(capacity)
				if err != nil {
					b.Fatal(err)
				}

				keys := benchAlgorithmKeys(2 * capacity)
				for _, key := range keys[:prefill(capacity)] {
					algo.Set(key, nil)
				}

				b.ReportAllocs()
				b.ResetTimer()

				body(b, algo, keys)
			})
		}
	}
}

// BenchmarkAlgorithm_SetNewWhenFull measures adding a key to an
// algorithm that already holds its capacity, which makes it choose and
// drop a victim.
func BenchmarkAlgorithm_SetNewWhenFull(b *testing.B) {
	full := func(capacity int) int { return capacity }

	forEachAlgorithm(b, []int{1 << 10, 1 << 16, 1 << 20}, full, func(b *testing.B, algo IAlgorithm, keys []string) {
		b.Helper()

		capacity := len(keys) / 2

		for i := 0; b.Loop(); i++ {
			algo.Set(keys[(capacity+i)&(len(keys)-1)], nil)
		}
	})
}

// BenchmarkAlgorithm_SetThenEvict measures adding a key and asking for
// a victim, the sequence a cache at capacity performs on every write.
func BenchmarkAlgorithm_SetThenEvict(b *testing.B) {
	oneFree := func(capacity int) int { return capacity - 1 }

	forEachAlgorithm(b, []int{1 << 10, 1 << 16, 1 << 20}, oneFree, func(b *testing.B, algo IAlgorithm, keys []string) {
		b.Helper()

		capacity := len(keys) / 2

		for i := 0; b.Loop(); i++ {
			algo.Set(keys[(capacity+i)&(len(keys)-1)], nil)
			algo.Evict()
		}
	})
}

// BenchmarkAlgorithm_DeleteThenSet measures removing a key and adding it
// back, which leaves a free slot away from where the algorithm last
// inserted.
func BenchmarkAlgorithm_DeleteThenSet(b *testing.B) {
	full := func(capacity int) int { return capacity }

	forEachAlgorithm(b, []int{1 << 10, 1 << 20}, full, func(b *testing.B, algo IAlgorithm, keys []string) {
		b.Helper()

		capacity := len(keys) / 2

		for i := 0; b.Loop(); i++ {
			key := keys[(i*7919)&(capacity-1)]

			algo.Delete(key)
			algo.Set(key, nil)
		}
	})
}

// BenchmarkSharded_SetThenEvict measures the sharded wrapper on the
// sequence a cache at capacity performs on every write.
func BenchmarkSharded_SetThenEvict(b *testing.B) {
	const capacity = 1 << 16

	for _, shards := range []int{1, 32} {
		b.Run("lru/shards="+strconv.Itoa(shards), func(b *testing.B) {
			algo, err := NewSharded(AlgorithmLRU, capacity*4, shards)
			if err != nil {
				b.Fatal(err)
			}

			keys := benchAlgorithmKeys(2 * capacity)
			for _, key := range keys[:capacity] {
				algo.Set(key, nil)
			}

			b.ReportAllocs()
			b.ResetTimer()

			for i := 0; b.Loop(); i++ {
				algo.Set(keys[(capacity+i)&(2*capacity-1)], nil)
				algo.Evict()
			}
		})
	}
}

// trackKey records one write the way a cache does: under the key's shard.
func trackKey(tracker *Tracker, key string, at time.Time) {
	shard := tracker.Shard(key)

	shard.Lock()
	shard.Track(key, at)
	shard.Unlock()
}

// newBenchTracker returns a tracker that already follows the given keys.
func newBenchTracker(b *testing.B, algorithm string, shards int, keys []string) *Tracker {
	b.Helper()

	tracker, err := NewTracker(algorithm, shards, len(keys))
	if err != nil {
		b.Fatal(err)
	}

	now := time.Now()
	for _, key := range keys {
		trackKey(tracker, key, now)
	}

	return tracker
}

// BenchmarkTracker_TrackThenEvict measures what a cache at capacity asks
// of the tracker on every write of a new key: record the key, then name
// and drop the lowest-ranked one.
func BenchmarkTracker_TrackThenEvict(b *testing.B) {
	const capacity = 1 << 16

	keys := benchAlgorithmKeys(2 * capacity)

	for _, algorithm := range benchTrackerAlgorithms() {
		for _, shards := range []int{1, 32} {
			b.Run(algorithm+"/shards="+strconv.Itoa(shards), func(b *testing.B) {
				tracker := newBenchTracker(b, algorithm, shards, keys[:capacity])
				now := time.Now()

				b.ReportAllocs()
				b.ResetTimer()

				for i := 0; b.Loop(); i++ {
					now = now.Add(time.Microsecond)

					trackKey(tracker, keys[(capacity+i)&(2*capacity-1)], now)
					tracker.Evict(now, nil)
				}
			})
		}
	}
}

// benchTrackerAlgorithms lists the algorithms the tracker benchmarks
// compare: those a tracker runs as a policy of its own.
func benchTrackerAlgorithms() []string {
	return []string{AlgorithmLRU, AlgorithmLFU, AlgorithmClock, AlgorithmCAWOLFU, AlgorithmARC}
}

// BenchmarkTracker_Rewrite measures a write to a key the tracker holds
// already, which is what most writes of a cache in use are. It must not
// allocate, whatever the algorithm.
func BenchmarkTracker_Rewrite(b *testing.B) {
	const tracked = 1 << 16

	keys := benchAlgorithmKeys(tracked)

	for _, algorithm := range benchTrackerAlgorithms() {
		for _, shards := range []int{1, 32} {
			b.Run(algorithm+"/shards="+strconv.Itoa(shards), func(b *testing.B) {
				tracker := newBenchTracker(b, algorithm, shards, keys)
				now := time.Now()

				b.ReportAllocs()
				b.ResetTimer()

				for i := 0; b.Loop(); i++ {
					now = now.Add(time.Microsecond)

					trackKey(tracker, keys[(i*7919)&(tracked-1)], now)
				}
			})
		}
	}
}

// BenchmarkTracker_TrackParallel measures concurrent writes of keys the
// tracker already holds, which is the common case of a busy cache.
func BenchmarkTracker_TrackParallel(b *testing.B) {
	const tracked = 1 << 16

	keys := benchAlgorithmKeys(tracked)

	for _, shards := range []int{1, 32} {
		b.Run("lru/shards="+strconv.Itoa(shards), func(b *testing.B) {
			tracker := newBenchTracker(b, AlgorithmLRU, shards, keys)

			var starts atomic.Int64

			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				i := int(starts.Add(1)) * 104729

				for pb.Next() {
					trackKey(tracker, keys[(i*7919)&(tracked-1)], time.Now())

					i++
				}
			})
		})
	}
}

// BenchmarkSketch_Record measures what "cawolfu" pays on every write on
// top of "lfu": counting the write in the frequency sketch. The table is
// sized for the keys, as the sketch of a full shard is, once small
// enough to stay in the processor's cache and once far too large for it.
func BenchmarkSketch_Record(b *testing.B) {
	for _, size := range []int{1 << 10, 1 << 20} {
		b.Run("keys="+strconv.Itoa(size), func(b *testing.B) {
			keys := benchAlgorithmKeys(size)
			sketch := &frequencySketch{}

			sketch.resize(size)
			sketch.fit(size)

			b.ReportAllocs()
			b.ResetTimer()

			for i := 0; b.Loop(); i++ {
				sketch.record(keys[(i*7919)&(size-1)])
			}
		})
	}
}
