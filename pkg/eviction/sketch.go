package eviction

import "github.com/cespare/xxhash/v2"

const (
	// sketchCounterBits is the width of one counter.
	sketchCounterBits = 4
	// sketchCounterMax is the highest value a counter reaches.
	sketchCounterMax = 1<<sketchCounterBits - 1
	// sketchCountersPerKey is the number of counters a key is counted in.
	sketchCountersPerKey = 4
	// sketchBlockWords is the number of 64-bit words of the block all
	// counters of one key lie in: one cache line.
	sketchBlockWords = 8
	// sketchPairWords is the number of words each counter of a key has
	// to itself within the block.
	sketchPairWords = sketchBlockWords / sketchCountersPerKey
	// sketchChoiceBits is the number of bits of the hash that choose one
	// counter: one for the word of the pair, the rest for the counter in
	// that word.
	sketchChoiceBits = 8
	// sketchBlockShift moves the half of the hash that chooses the block
	// down; the other half chooses the counters.
	sketchBlockShift = 32
	// sketchWordsPerKey is the number of words the table has for every
	// key it is sized for: 32 counters, of which a key uses four. The
	// more counters, the fewer keys share one. On the static trace of
	// TestHitRatio_OnSyntheticTraces, replayed the cache-aside way, 16
	// counters per key gain 4.0 points of hit ratio over evicting in
	// arrival order, 32 gain 5.3 and 64 gain 6.0.
	sketchWordsPerKey = 2
	// sketchSampleFactor sets how long the sketch remembers: all
	// counters are halved after this many counted writes for every word
	// of the table, which is twenty for every key the table is sized
	// for. A shorter memory tells fewer of the keys that come back from
	// those that do not; a longer one holds on to keys that have stopped
	// coming back.
	sketchSampleFactor = 10
	// sketchMaxWords bounds the table, at 512 MiB, whatever capacity the
	// tracker is told.
	sketchMaxWords = 1 << 26
	// sketchHalves keeps the upper three bits of every counter of a word
	// that was shifted down by one, which halves each of them.
	sketchHalves = 0x7777777777777777
	// The constants MurmurHash3 finishes a 64-bit hash with.
	sketchMixShift  = 33
	sketchMixFirst  = 0xff51afd7ed558ccd
	sketchMixSecond = 0xc4ceb9fe1a85ec53
)

// frequencySketch estimates how often each key was written lately. It
// holds no keys, only counters that many keys share, so it remembers
// keys that are no longer held, in an amount of memory that does not
// depend on how many different keys pass through.
//
// It is a count-min sketch with four-bit counters. A write adds one to
// four counters chosen by the hash of the key, and the estimate for a
// key is the lowest of its four. Counters are shared, so an estimate can
// be too high, but never too low. To describe the recent past and not
// all of it, every counter is halved once a fixed number of writes has
// been counted, the way TinyLFU ages its counters ("TinyLFU: A Highly
// Efficient Cache Admission Policy", ACM Transactions on Storage, 2017).
//
// The table has two 64-bit words, 32 counters, for every key the shard
// holds, rounded up to a power of two, and stops growing at the size for
// the shard's share of the cache's capacity. That makes 16 to 32 bytes
// per key the cache has room for, allocated as the cache fills. Without
// a share there is nothing to size the table by, and the sketch keeps
// no counters at all.
//
// The four counters of a key lie in one block of eight words, so that a
// write touches one cache line. Halving passes over the whole table;
// its cost, spread over the writes of a sample period, is a tenth of a
// word per write.
type frequencySketch struct {
	table []uint64
	// blockMask reduces a hash to the index of a block of the table.
	blockMask uint64
	// limit is the number of words the table may grow to. Zero means
	// the sketch keeps no counters.
	limit int
	// counted is the number of writes counted since the last halving.
	counted int
}

// resize sets the size the table may grow to from the number of keys
// that fall to the shard. A table that is larger than that is dropped,
// and with it what it remembers: its counters cannot be told apart
// again once they are folded into a smaller table.
func (s *frequencySketch) resize(share int) {
	limit := 0

	if share > 0 {
		limit, _ = sketchSize(share)
	}

	if len(s.table) > limit {
		*s = frequencySketch{}
	}

	s.limit = limit
}

// sketchSize returns the size of the table for the given number of
// keys, in words, and the mask that reduces a hash to one of its
// blocks. The size is a power of two, which is what lets a mask do
// that, and at least one block.
func sketchSize(keys int) (int, uint64) {
	var (
		words = sketchBlockWords
		mask  uint64
	)

	for words/sketchWordsPerKey < keys && words < sketchMaxWords {
		words *= 2

		mask = mask<<1 | 1
	}

	return words, mask
}

// fit grows the table to the size for held keys, or to its limit when
// that is smaller.
//
// A table that grows starts empty. Counters cannot be moved to a larger
// table: copied, they would count for keys that never touched them.
// Little is lost by that. The table reaches its final size before the
// shard holds its share of the capacity, which is about when the cache
// begins to evict, and it is the keys evicted from then on that the
// sketch has to recognize when they return.
func (s *frequencySketch) fit(held int) {
	if len(s.table) >= s.limit || len(s.table)/sketchWordsPerKey >= held {
		return
	}

	// The limit is a size sketchSize returned, so asking for no more
	// keys than it is good for never yields more words than the limit.
	words, mask := sketchSize(min(held, s.limit/sketchWordsPerKey))

	s.table = make([]uint64, words)
	s.blockMask = mask
	s.counted = 0
}

// clear forgets every count and gives the memory back. The limit stays.
func (s *frequencySketch) clear() {
	*s = frequencySketch{limit: s.limit}
}

// record counts one write of key and returns the estimate of how often
// the key was written lately, this write included. It returns zero when
// the sketch keeps no counters.
func (s *frequencySketch) record(key string) uint8 {
	if len(s.table) == 0 {
		return 0
	}

	estimate, changed := s.count(sketchHash(key))
	if !changed {
		// Every counter of the key is full. Such a write says nothing
		// new and does not bring the next halving closer: a few keys
		// written all the time would otherwise wipe out what is known
		// about all the others.
		return estimate
	}

	s.counted++
	if s.counted < sketchSampleFactor*len(s.table) {
		return estimate
	}

	s.halve()

	return estimate / 2
}

// count adds one to the counters of the key with the given hash that
// are not full. It returns the lowest of them and whether it changed
// any.
func (s *frequencySketch) count(hash uint64) (uint8, bool) {
	var (
		first   = ((hash >> sketchBlockShift) & s.blockMask) * sketchBlockWords
		block   = s.table[first : first+sketchBlockWords]
		lowest  = uint64(sketchCounterMax)
		changed bool
	)

	for i := range uint64(sketchCountersPerKey) {
		// Each counter of a key has a pair of words to itself. One bit
		// of the hash picks the word, four more the counter in it.
		var (
			choice = hash >> (i * sketchChoiceBits)
			word   = &block[i*sketchPairWords+(choice&(sketchPairWords-1))]
			shift  = ((choice >> 1) & sketchCounterMax) * sketchCounterBits
			value  = (*word >> shift) & sketchCounterMax
		)

		if value < sketchCounterMax {
			*word += 1 << shift
			value++

			changed = true
		}

		lowest = min(lowest, value)
	}

	return uint8(lowest & sketchCounterMax), changed
}

// halve divides every counter by two.
func (s *frequencySketch) halve() {
	for i, word := range s.table {
		s.table[i] = (word >> 1) & sketchHalves
	}

	s.counted /= 2
}

// sketchHash returns the hash the counters of key are chosen by.
//
// The tracker routes a key to its shard by a few bits of the same
// xxhash, so those bits are equal for all keys of a shard. The hash is
// scrambled once more before use; taken as it is, it would make the
// keys of a shard crowd into the same counters.
func sketchHash(key string) uint64 {
	hash := xxhash.Sum64String(key)

	hash = (hash ^ (hash >> sketchMixShift)) * sketchMixFirst
	hash = (hash ^ (hash >> sketchMixShift)) * sketchMixSecond

	return hash ^ (hash >> sketchMixShift)
}
