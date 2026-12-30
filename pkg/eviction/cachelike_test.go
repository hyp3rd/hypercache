package eviction

import (
	"strconv"
	"testing"
)

// trackedCache drives a tracker the way the cache does: a write is
// recorded first, and then keys are evicted while more are held than the
// capacity allows. It remembers which keys are held, so that a test can
// ask without disturbing the order.
type trackedCache struct {
	tracker  *Tracker
	capacity int
	clock    *testClock
	held     map[string]struct{}
	// victims lists the evicted keys in the order they left.
	victims []string
}

// newTrackedCache builds a tracker for the given capacity and wraps it.
func newTrackedCache(t *testing.T, algorithm string, shards, capacity int) *trackedCache {
	t.Helper()

	tracker, err := NewTracker(algorithm, shards, capacity)
	if err != nil {
		t.Fatalf("NewTracker(%q, %d, %d): %v", algorithm, shards, capacity, err)
	}

	return &trackedCache{
		tracker:  tracker,
		capacity: capacity,
		clock:    newTestClock(),
		held:     make(map[string]struct{}, capacity+1),
	}
}

// write records a write to key and makes room for it. It reports
// whether the key was held before the write.
func (c *trackedCache) write(key string) bool {
	_, hit := c.held[key]

	c.held[key] = struct{}{}

	now := c.clock.tick()

	track(c.tracker, key, now)

	for {
		_, ok := c.tracker.EvictAbove(c.capacity, now, c.forget)
		if !ok {
			return hit
		}
	}
}

// writeOnce writes count keys that are written this one time only,
// numbered from first on.
func (c *trackedCache) writeOnce(first, count int) {
	for i := first; i < first+count; i++ {
		c.write("once-" + strconv.Itoa(i))
	}
}

// remove takes key out of the cache, the way an application removes an
// item. It is not an eviction.
func (c *trackedCache) remove(key string) {
	untrack(c.tracker, key)
	delete(c.held, key)
}

// holds reports whether key is held, without counting as a write.
func (c *trackedCache) holds(key string) bool {
	_, ok := c.held[key]

	return ok
}

// forget takes an evicted key out of the set of held keys.
func (c *trackedCache) forget(key string) {
	delete(c.held, key)

	c.victims = append(c.victims, key)
}

// requireInStep fails the test unless the tracker holds exactly the
// keys the wrapper believes are held.
func (c *trackedCache) requireInStep(t *testing.T) {
	t.Helper()

	tracked := c.tracker.Keys()
	if len(tracked) != len(c.held) || c.tracker.Len() != len(c.held) {
		t.Fatalf("tracker holds %d keys (Len %d), the cache holds %d", len(tracked), c.tracker.Len(), len(c.held))
	}

	for _, key := range tracked {
		if !c.holds(key) {
			t.Fatalf("tracker holds %q, which the cache dropped", key)
		}
	}
}
