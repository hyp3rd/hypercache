package eviction

import "github.com/hyp3rd/hypercache/internal/sentinel"

// LFUAlgorithm evicts the key that was used the fewest times since it
// was added, and among keys used equally often the one used longest ago.
// A use is a Set or a Get.
//
// The count ages. Every eviction raises the age to the rank of the key
// that left, and a key is ranked by the age at its last use plus its
// count, which stops growing at 255. A key that was used often and then
// no more keeps its rank while newer keys start from an ever higher age,
// so it is evicted in the end; a count that never aged would keep it for
// good. This is LFU with dynamic aging, LFUDA. All operations take
// constant time.
//
// It is the algorithm a cache runs under the name AlgorithmLFU. There
// it sees writes only: reading an item does not count as a use.
type LFUAlgorithm struct {
	store policyStore
}

// NewLFUAlgorithm creates a new LFUAlgorithm with the given capacity.
func NewLFUAlgorithm(capacity int) (*LFUAlgorithm, error) {
	if capacity < 0 {
		return nil, sentinel.ErrInvalidCapacity
	}

	return &LFUAlgorithm{store: newPolicyStore(capacity, newLFUPolicy(&lfuAge{}), false)}, nil
}

// Evict removes the key the algorithm ranks lowest and returns it.
func (l *LFUAlgorithm) Evict() (string, bool) {
	return l.store.evict()
}

// Set stores value under key and counts one use of the key. A full
// algorithm evicts its lowest-ranked key to make room for a new one.
func (l *LFUAlgorithm) Set(key string, value any) {
	l.store.set(key, value)
}

// Get returns the value stored under key and counts one use of the key.
func (l *LFUAlgorithm) Get(key string) (any, bool) {
	return l.store.get(key)
}

// Delete removes key.
func (l *LFUAlgorithm) Delete(key string) {
	l.store.remove(key)
}
