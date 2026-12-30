package eviction

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/hyp3rd/ewrap"
	"github.com/hyp3rd/sectools/pkg/converters"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	cachev2 "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// shardPadding fills a Shard up to 128 bytes, the largest cache line of
// the processors Go targets. Neighbouring shards then never share a
// line, so writers working on different shards do not slow each other
// down through the lock words they update.
const shardPadding = 80

// trackerPadding separates the tracker's key count from the fields next
// to it by a full cache line on either side.
const trackerPadding = 128

// Tracker follows the keys a cache holds and names the one to evict next.
//
// The cache tells the tracker about every write and every removal, and
// asks it for a victim whenever it holds more keys than its capacity.
// The tracker has no capacity of its own and never forgets a key by
// itself, so the tracked keys stay equal to the stored keys as long as
// the cache changes both under the same shard lock:
//
//	shard := tracker.Shard(key)
//	shard.Lock()
//	// store the item
//	shard.Track(key, now)
//	shard.Unlock()
//
// Keys are spread over shards with the hash the cache's map uses. Every
// shard has its own lock and its own instance of the algorithm, so
// writers of different shards do not contend. Evict still takes the best
// candidate of the whole tracker rather than of one shard: each shard
// publishes the rank of its candidate, and Evict picks the lowest.
//
// Recency is taken from the time passed to Track. Within a shard the
// order is exact; across shards it is as fine as the clock, so two keys
// of different shards written within one clock tick may leave in either
// order. A tracker with a single shard orders all keys exactly.
type Tracker struct {
	shards []Shard
	mask   uint32
	epoch  time.Time
	// stamps and classes publish the rank of every shard's candidate,
	// indexed like shards, so Evict can compare shards without taking
	// their locks. They sit side by side so that a scan reads a few
	// cache lines instead of one per shard. A zero stamp means the shard
	// holds no key.
	stamps  []atomic.Uint64
	classes []atomic.Uint64
	// classed is set when the algorithm ranks by class before stamp.
	// Evict skips the classes otherwise: they are all equal.
	classed bool
	// length is the number of tracked keys. Every write of a new key
	// changes it, while every operation reads the fields above to find
	// its shard: it has a cache line of its own, or each insert would
	// take the line of those fields away from every other processor.
	_      [trackerPadding]byte
	length atomic.Int64
	_      [trackerPadding]byte
}

// Shard is one lock domain of a Tracker: the keys that hash to it, in
// the order the algorithm gives them.
type Shard struct {
	mu      sync.Mutex
	policy  policy
	tracker *Tracker
	index   int
	// last is the highest stamp handed out in this shard. Stamps never
	// repeat or go backwards within a shard, whatever the clock does.
	last uint64
	_    [shardPadding]byte
}

// NewTracker returns a Tracker that orders keys with one of the
// algorithms this package ships. Use AlgorithmRegistry.NewTracker for an
// algorithm registered by the application.
//
// shardCount must be a positive power of two. capacity is the number of
// keys the cache intends to hold, zero when it has no limit. The tracker
// does not enforce it. It is there for the algorithms that size
// something by it: "arc" and "cawolfu" bound what they remember of
// evicted keys by each shard's share of the capacity, and an algorithm
// registered as an IAlgorithm is built for it. Without a capacity "arc"
// keeps next to no ghosts and "cawolfu" no memory of evicted keys, which
// makes it rank keys as "lfu" does. Resize tells the tracker a new one.
func NewTracker(algorithm string, shardCount, capacity int) (*Tracker, error) {
	return NewAlgorithmRegistry().NewTracker(algorithm, shardCount, capacity)
}

// buildTracker builds a tracker whose shards each run one instance of
// the algorithm described by source.
func buildTracker(source algorithmSource, shardCount, capacity int) (*Tracker, error) {
	if shardCount <= 0 || shardCount&(shardCount-1) != 0 {
		return nil, ewrap.Wrapf(sentinel.ErrInvalidCapacity, "shardCount %d must be a positive power of two", shardCount)
	}

	if capacity < 0 {
		return nil, sentinel.ErrInvalidCapacity
	}

	shardCount = source.shardCount(shardCount)

	mask, err := converters.ToUint32(shardCount - 1)
	if err != nil {
		return nil, ewrap.Wrapf(err, "shardCount %d", shardCount)
	}

	policies, err := source.newPolicies(shardCount, capacity)
	if err != nil {
		return nil, ewrap.Wrap(err, "building the eviction algorithm")
	}

	tracker := &Tracker{
		shards:  make([]Shard, shardCount),
		mask:    mask,
		epoch:   time.Now(),
		stamps:  make([]atomic.Uint64, shardCount),
		classes: make([]atomic.Uint64, shardCount),
	}

	for i, shardPolicy := range policies {
		_, tracker.classed = shardPolicy.(classRanked)

		tracker.shards[i] = Shard{policy: shardPolicy, tracker: tracker, index: i}
	}

	return tracker, nil
}

// Shard returns the shard that owns key.
func (t *Tracker) Shard(key string) *Shard {
	return &t.shards[cachev2.Hash(key)&t.mask]
}

// ShardCount returns the number of shards.
func (t *Tracker) ShardCount() int { return len(t.shards) }

// Len returns the number of tracked keys. A key that is being evicted
// is no longer counted.
func (t *Tracker) Len() int { return int(t.length.Load()) }

// Evict removes the key the algorithm ranks lowest and returns it. It
// reports false when the tracker holds no key.
//
// drop, when not nil, runs with the victim while the victim's shard is
// still locked. A cache removes the item from its storage there, which
// keeps a concurrent write to the same key from landing in between.
// drop must not call back into the tracker.
//
// Callers that evict at the same time do not queue up behind the shard
// with the lowest-ranked key: a caller that finds that shard in use
// takes the lowest-ranked key of the next shard instead. Without
// concurrent callers the victim is exactly the lowest-ranked key; with
// them it is one of the lowest.
func (t *Tracker) Evict(at time.Time, drop func(key string)) (string, bool) {
	return t.evictBeyond(0, at, drop)
}

// EvictAbove is Evict for a cache that makes room: it evicts only while
// the tracker holds more than limit keys, and reports false otherwise.
//
// The check and the eviction are one step. However many callers find
// the tracker above the limit at the same moment, together they evict
// no more keys than it takes to get back to it.
func (t *Tracker) EvictAbove(limit int, at time.Time, drop func(key string)) (string, bool) {
	return t.evictBeyond(int64(limit), at, drop)
}

// LockAll locks every shard, in a fixed order. It gives the caller the
// whole tracker for operations that concern all keys at once, such as
// clearing the cache.
func (t *Tracker) LockAll() {
	for i := range t.shards {
		t.shards[i].mu.Lock()
	}
}

// UnlockAll releases the locks taken by LockAll.
func (t *Tracker) UnlockAll() {
	for i := range t.shards {
		t.shards[i].mu.Unlock()
	}
}

// Reset forgets every key. The caller holds every shard through LockAll.
func (t *Tracker) Reset() {
	for i := range t.shards {
		shard := &t.shards[i]

		shard.policy.reset()
		shard.publish()
	}

	t.length.Store(0)
}

// Resize tells the tracker the capacity of the cache changed. The
// algorithms that size something by the capacity follow: "arc" and
// "cawolfu" adjust what they remember of evicted keys to each shard's
// share of the new capacity, and an algorithm registered as an
// IAlgorithm is rebuilt with room for it when it grew. No key is evicted
// or forgotten by a resize.
func (t *Tracker) Resize(capacity int) error {
	share := shardShare(capacity, len(t.shards))

	for i := range t.shards {
		shard := &t.shards[i]

		switch resizable := shard.policy.(type) {
		case apportioned:
			shard.mu.Lock()
			resizable.apportion(share)
			// A new share can change which key the algorithm gives up
			// next.
			shard.publish()
			shard.mu.Unlock()

		case bounded:
			shard.mu.Lock()

			err := resizable.resize(capacity)

			shard.mu.Unlock()

			if err != nil {
				return err
			}

		default:
			// The other algorithms take no notice of the capacity.
		}
	}

	return nil
}

// Keys returns the tracked keys in no particular order.
func (t *Tracker) Keys() []string {
	keys := make([]string, 0, t.Len())

	for i := range t.shards {
		shard := &t.shards[i]

		shard.mu.Lock()
		shard.policy.each(func(key string) { keys = append(keys, key) })
		shard.mu.Unlock()
	}

	return keys
}

// evictBeyond evicts the lowest-ranked key if the tracker holds more
// than limit keys.
func (t *Tracker) evictBeyond(limit int64, at time.Time, drop func(key string)) (string, bool) {
	// Most calls come from a write that left the cache within its
	// capacity; they end here, before any work is done.
	if t.length.Load() <= limit {
		return "", false
	}

	var (
		stamp = t.stampAt(at)
		busy  busyShards
	)

	for t.length.Load() > limit {
		shard := t.lockCandidate(&busy)
		if shard == nil {
			return "", false
		}

		// The key is taken off the count before it is taken out of the
		// shard. That is what keeps concurrent callers from evicting more
		// than the excess: each of them has to win one unit of it first.
		if !t.claim(limit) {
			shard.mu.Unlock()

			return "", false
		}

		// A shard may have nothing to give although it was chosen: another
		// caller emptied it in the meantime, or its algorithm gave the
		// candidate another chance. Either way the ranks have moved and
		// the count has its unit back; look again. A spared key takes the
		// stamp as its new place in line, so the next one spared in this
		// call has to get a later one.
		key, ok := shard.evictLocked(stamp, drop)
		if ok {
			return key, true
		}

		stamp++
	}

	return "", false
}

// claim takes one key off the count if the tracker holds more than limit
// keys, and reports whether it did.
func (t *Tracker) claim(limit int64) bool {
	for {
		length := t.length.Load()
		if length <= limit {
			return false
		}

		if t.length.CompareAndSwap(length, length-1) {
			return true
		}
	}
}

// lockCandidate locks and returns the shard to evict from: the one whose
// candidate ranks lowest among the shards that are not in use, or simply
// the lowest-ranked one, waited for, when too many are. It returns nil
// when no shard holds a key.
func (t *Tracker) lockCandidate(busy *busyShards) *Shard {
	for {
		shard := t.candidateShard(busy)
		if shard == nil {
			if busy.count == 0 {
				return nil
			}

			// Every shard that holds a key was in use. Start over and
			// wait for the best of them rather than spin.
			*busy = busyShards{full: true}

			continue
		}

		if busy.full {
			shard.mu.Lock()

			return shard
		}

		if shard.mu.TryLock() {
			return shard
		}

		busy.add(shard)
	}
}

// candidateShard returns the shard whose candidate ranks lowest among
// the shards not in busy, or nil when none of them holds a key. It reads
// the published ranks without locking: a rank that changes under the
// reader costs at most a choice that is slightly off, never a wrong
// result.
func (t *Tracker) candidateShard(busy *busyShards) *Shard {
	if t.classed || busy.count > 0 {
		return t.candidateShardRanked(busy)
	}

	// The common case: every candidate has the same class and no shard
	// is passed over, so the lowest stamp decides. An empty shard has
	// stamp zero; taking one off every stamp turns that into the highest
	// value there is, which never beats a real one.
	var (
		best       = -1
		bestOffset = ^uint64(0)
	)

	for i := range t.stamps {
		offset := t.stamps[i].Load() - 1
		if offset < bestOffset {
			best, bestOffset = i, offset
		}
	}

	if best < 0 {
		return nil
	}

	return &t.shards[best]
}

// candidateShardRanked is candidateShard for a tracker whose candidates
// differ in class, and for a caller that passes over shards in use.
func (t *Tracker) candidateShardRanked(busy *busyShards) *Shard {
	var (
		best     = -1
		bestRank rank
	)

	for i := range t.stamps {
		stamp := t.stamps[i].Load()
		if stamp == 0 || busy.has(&t.shards[i]) {
			continue
		}

		candidate := rank{stamp: stamp}
		if t.classed {
			candidate.class = t.classes[i].Load()
		}

		if best < 0 || candidate.before(bestRank) {
			best, bestRank = i, candidate
		}
	}

	if best < 0 {
		return nil
	}

	return &t.shards[best]
}

// busyLimit is the number of shards one Evict call passes over because
// they are in use before it settles for waiting.
const busyLimit = 8

// busyShards remembers the shards an Evict call found in use.
type busyShards struct {
	shards [busyLimit]*Shard
	count  int
	// full is set once the call has stopped passing over shards and
	// waits for the one it picks.
	full bool
}

// add remembers shard as in use. Once busyLimit shards are remembered
// the call waits for whichever shard it picks next.
func (b *busyShards) add(shard *Shard) {
	b.shards[b.count] = shard
	b.count++

	if b.count == busyLimit {
		*b = busyShards{full: true}
	}
}

// has reports whether shard was found in use.
func (b *busyShards) has(shard *Shard) bool {
	for i := range b.count {
		if b.shards[i] == shard {
			return true
		}
	}

	return false
}

// stampAt turns a time into the unit keys are ordered by: nanoseconds
// since the tracker was created. A time without a usable reading yields
// zero, which a shard replaces with the stamp after its last one.
func (t *Tracker) stampAt(at time.Time) uint64 {
	if at.IsZero() {
		return 0
	}

	stamp, err := converters.ToUint64(int64(at.Sub(t.epoch)))
	if err != nil {
		return 0
	}

	return stamp
}

// Lock locks the shard.
func (s *Shard) Lock() { s.mu.Lock() }

// Unlock unlocks the shard.
func (s *Shard) Unlock() { s.mu.Unlock() }

// Track records a write to key at the given time, adding the key when it
// is not tracked yet. The caller holds the shard.
//
// It returns a key only when the algorithm had to forget one to make
// room, which an algorithm registered as an IAlgorithm does once it is
// full. The cache removes that key from its storage before it releases
// the shard.
func (s *Shard) Track(key string, at time.Time) (string, bool) {
	result := s.policy.touch(key, s.nextStamp(s.tracker.stampAt(at)))

	switch {
	case result.added && !result.dropped:
		s.tracker.length.Add(1)
	case result.dropped && !result.added:
		s.tracker.length.Add(-1)
	default:
		// The number of tracked keys did not change.
	}

	s.publish()

	return result.victim, result.dropped
}

// Untrack forgets key and reports whether it was tracked. The caller
// holds the shard.
func (s *Shard) Untrack(key string) bool {
	tracked := s.policy.remove(key)
	if tracked {
		s.tracker.length.Add(-1)
	}

	// The candidate is published also when the key was not tracked. An
	// algorithm that remembers evicted keys may have remembered this one,
	// and choose its next victim differently now that it is forgotten.
	s.publish()

	return tracked
}

// evictLocked asks the shard's algorithm for a victim, passes it to drop
// and releases the shard, which the caller has locked. The caller has
// taken the victim off the tracker's count already; a shard that has no
// victim to give puts it back.
func (s *Shard) evictLocked(stamp uint64, drop func(key string)) (string, bool) {
	defer s.mu.Unlock()

	key, ok := s.policy.evict(s.nextStamp(stamp))

	s.publish()

	if !ok {
		// The count is corrected before the shard is released: a reset
		// of the tracker, which holds every shard, then never falls
		// between the two changes and ends up with a count that is off.
		s.tracker.length.Add(1)

		return "", false
	}

	if drop != nil {
		drop(key)
	}

	return key, true
}

// nextStamp returns stamp, or the stamp after the shard's last one when
// stamp does not move forward.
func (s *Shard) nextStamp(stamp uint64) uint64 {
	if stamp <= s.last {
		stamp = s.last + 1
	}

	s.last = stamp

	return stamp
}

// publish makes the rank of the shard's candidate visible to Evict.
// The values are written only when they change, so a shard whose
// candidate stays the same does not disturb readers of other shards.
func (s *Shard) publish() {
	candidate, ok := s.policy.candidate()
	if !ok {
		candidate = rank{}
	}

	class := &s.tracker.classes[s.index]
	if class.Load() != candidate.class {
		class.Store(candidate.class)
	}

	stamp := &s.tracker.stamps[s.index]
	if stamp.Load() != candidate.stamp {
		stamp.Store(candidate.stamp)
	}
}
