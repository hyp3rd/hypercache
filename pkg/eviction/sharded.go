package eviction

import (
	"sync/atomic"
	"time"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	cachev2 "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// Sharded is an IAlgorithm that spreads its keys over several shards,
// each with its own lock, using the same hash pkg/cache/v2.ConcurrentMap
// uses. Writers of different shards do not contend.
//
// The capacity applies to the whole: Set makes room by evicting the key
// the algorithm ranks lowest among all shards, and Evict returns that
// same key. Sharded is built on a Tracker, which holds the ordering; the
// values live next to it, one map per shard.
type Sharded struct {
	tracker  *Tracker
	capacity int
	// values holds the value of every tracked key. Each map belongs to
	// the tracker shard with the same index and is guarded by its lock.
	values []map[string]any
	// turn numbers the calls that record a use of a key, and stands in
	// for the clock. The tracker orders keys by the time it is given;
	// the order of the calls is the order wanted, it is exact where two
	// readings of the clock can be equal, and it costs no call to the
	// system. Every such call writes it, so it sits on a cache line of
	// its own, away from the fields they all read.
	_    [trackerPadding]byte
	turn atomic.Int64
	_    [trackerPadding]byte
}

// NewSharded constructs a Sharded eviction wrapper. shardCount must be a
// power of two so the hash can be masked with `& (shardCount-1)`.
//
// algorithmName is one of the registered algorithms (lru, lfu, clock,
// cawolfu, arc). totalCapacity is the number of keys the wrapper holds
// across all shards; zero makes every operation a no-op.
func NewSharded(algorithmName string, totalCapacity, shardCount int) (*Sharded, error) {
	tracker, err := NewTracker(algorithmName, shardCount, max(totalCapacity, 0))
	if err != nil {
		return nil, err
	}

	if totalCapacity < 0 {
		return nil, sentinel.ErrInvalidCapacity
	}

	values := make([]map[string]any, tracker.ShardCount())
	for i := range values {
		values[i] = make(map[string]any)
	}

	return &Sharded{
		tracker:  tracker,
		capacity: totalCapacity,
		values:   values,
	}, nil
}

// Set stores value under key and records the write. When the wrapper
// then holds more keys than its capacity, the lowest-ranked keys leave.
func (s *Sharded) Set(key string, value any) {
	if s.capacity == 0 {
		return
	}

	now := s.now()
	index := s.indexOf(key)
	shard := &s.tracker.shards[index]

	shard.Lock()

	victim, dropped := shard.Track(key, now)
	if dropped {
		delete(s.values[index], victim)
	}

	s.values[index][key] = value

	shard.Unlock()

	for {
		_, ok := s.tracker.EvictAbove(s.capacity, now, s.forget)
		if !ok {
			return
		}
	}
}

// Get returns the value stored under key and records the access.
func (s *Sharded) Get(key string) (any, bool) {
	index := s.indexOf(key)
	shard := &s.tracker.shards[index]

	shard.Lock()
	defer shard.Unlock()

	value, ok := s.values[index][key]
	if !ok {
		return nil, false
	}

	shard.Track(key, s.now())

	return value, true
}

// Delete removes key.
func (s *Sharded) Delete(key string) {
	index := s.indexOf(key)
	shard := &s.tracker.shards[index]

	shard.Lock()
	defer shard.Unlock()

	shard.Untrack(key)
	delete(s.values[index], key)
}

// Evict removes the key the algorithm ranks lowest among all shards and
// returns it. It reports false only when every shard is empty.
func (s *Sharded) Evict() (string, bool) {
	return s.tracker.Evict(s.now(), s.forget)
}

// now returns the moment of this call as the tracker is to see it: the
// tracker's own starting point plus one nanosecond per call so far.
func (s *Sharded) now() time.Time {
	return s.tracker.epoch.Add(time.Duration(s.turn.Add(1)))
}

// indexOf returns the index of the shard that owns key.
func (s *Sharded) indexOf(key string) uint32 {
	return cachev2.Hash(key) & s.tracker.mask
}

// forget drops the value of an evicted key. The tracker calls it with
// the key's shard locked.
func (s *Sharded) forget(key string) {
	delete(s.values[s.indexOf(key)], key)
}
