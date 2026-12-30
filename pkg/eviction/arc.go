package eviction

import "github.com/hyp3rd/hypercache/internal/sentinel"

// ARC is the Adaptive Replacement Cache of Megiddo and Modha ("ARC: A
// Self-Tuning, Low Overhead Replacement Cache", FAST 2003).
//
// ARC keeps the keys used once since they were added apart from the
// keys used again, and evicts from one group or the other depending on
// which of them has been losing keys that were soon asked for again.
// That lets it hold on to keys in steady use while a long run of keys
// that are used once passes through, and still follow a workload whose
// popular keys change. A use is a Set or a Get.
//
// To learn, ARC remembers the keys it evicted, without their values:
// up to as many as its capacity, each the size of a key and its place
// in a list.
//
// It is the algorithm a cache runs under the name AlgorithmARC, one
// instance per eviction shard, each on its share of the capacity. There
// it sees writes only: reading an item does not count as a use.
type ARC struct {
	store policyStore
}

// NewARCAlgorithm creates a new ARC with capacity.
func NewARCAlgorithm(capacity int) (*ARC, error) {
	if capacity < 0 {
		return nil, sentinel.ErrInvalidCapacity
	}

	return &ARC{store: newPolicyStore(capacity, newARCPolicy(capacity), true)}, nil
}

// Get returns the value stored under key and records the use.
func (a *ARC) Get(key string) (any, bool) {
	return a.store.get(key)
}

// Set stores value under key and records the use. A full ARC evicts
// the key its policy chooses to make room for a new one.
func (a *ARC) Set(key string, value any) {
	a.store.set(key, value)
}

// Delete removes key, also from the evicted keys ARC remembers.
func (a *ARC) Delete(key string) {
	a.store.remove(key)
}

// Evict removes the key ARC chooses and returns it.
func (a *ARC) Evict() (string, bool) {
	return a.store.evict()
}
