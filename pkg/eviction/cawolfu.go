package eviction

import "github.com/hyp3rd/hypercache/internal/sentinel"

// CAWOLFU is the Cache-Aware Write-Optimized LFU: LFUAlgorithm with a
// memory of how often keys were used that outlives their eviction.
//
// It exists for caches that are filled on a miss. An eviction algorithm
// in a cache sees writes, not reads, and an application that reads
// through the cache writes a key once, when the read misses, and then
// only reads it until it is evicted. Every key the algorithm holds has
// then been written exactly once, and a plain frequency count cannot
// tell a key that is asked for all the time from one that is asked for
// once: it evicts in the order the keys arrived. What such a workload
// does carry is that a popular key comes back: it is written again soon
// after every eviction.
//
// CAWOLFU counts every use in a small sketch that is kept apart from
// the keys held. A key that is added starts with the number of uses the
// sketch has seen for it lately, from 1 to 15, where LFUAlgorithm starts
// every key at 1. From there on it is ranked, aged and evicted exactly
// as in LFUAlgorithm. A key that keeps coming back after being evicted
// is therefore kept longer each time, up to fifteen times as long as a
// key seen once.
//
// The sketch is a count-min sketch with four-bit counters, which are
// halved periodically so that it describes the recent past. It takes 16
// to 32 bytes per key of the capacity, allocated as the algorithm fills
// up: 32 counters for every key, rounded up to a power of two. It holds
// no keys, so its size does not depend on how many different keys pass
// through. Counters are shared between keys, so a key can start with a
// higher count than its uses earned, and never with a lower one.
//
// It is the algorithm a cache runs under the name AlgorithmCAWOLFU,
// with one sketch per eviction shard, sized for the shard's share of
// the capacity.
type CAWOLFU struct {
	store policyStore
}

// NewCAWOLFU returns a new CAWOLFU with the given capacity.
func NewCAWOLFU(capacity int) (*CAWOLFU, error) {
	if capacity < 0 {
		return nil, sentinel.ErrInvalidCapacity
	}

	return &CAWOLFU{store: newPolicyStore(capacity, newCAWOLFUPolicy(&lfuAge{}, capacity), false)}, nil
}

// Evict removes the key the algorithm ranks lowest and returns it.
func (c *CAWOLFU) Evict() (string, bool) {
	return c.store.evict()
}

// Set stores value under key and counts one use of the key. A full
// algorithm evicts its lowest-ranked key to make room for a new one.
func (c *CAWOLFU) Set(key string, value any) {
	c.store.set(key, value)
}

// Get returns the value stored under key and counts one use of the key.
func (c *CAWOLFU) Get(key string) (any, bool) {
	return c.store.get(key)
}

// Delete removes key. What the sketch has counted for it stays, as it
// does when the key is evicted.
func (c *CAWOLFU) Delete(key string) {
	c.store.remove(key)
}
