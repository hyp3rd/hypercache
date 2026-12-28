package eviction

import (
	"sync"

	"github.com/hyp3rd/hypercache/internal/sentinel"
)

// ClockAlgorithm is an in-memory cache with the Clock algorithm.
//
// Clock is the second-chance algorithm: keys leave in the order they
// arrived, except that a key read or written again while it waits is
// passed over once. See clockPolicy for how the hand and the reference
// bit are kept; every operation takes constant time, amortized over the
// reference bits Evict has to clear.
type ClockAlgorithm struct {
	mutex    sync.Mutex
	capacity int
	ring     *clockPolicy
	values   map[string]any
	// stamp counts the positions handed out in the ring.
	stamp uint64
}

// NewClockAlgorithm creates a new in-memory cache with the given capacity and the Clock algorithm.
func NewClockAlgorithm(capacity int) (*ClockAlgorithm, error) {
	if capacity < 0 {
		return nil, sentinel.ErrInvalidCapacity
	}

	return &ClockAlgorithm{
		capacity: capacity,
		ring:     &clockPolicy{nodes: make(map[string]*node)},
		values:   make(map[string]any),
	}, nil
}

// Evict evicts an item from the cache based on the Clock algorithm.
// It reports false only when the cache is empty.
func (c *ClockAlgorithm) Evict() (string, bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	return c.sweep()
}

// Set sets the item with the given key and value in the cache. When the
// cache is full, a key chosen by the Clock algorithm makes room first.
func (c *ClockAlgorithm) Set(key string, value any) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	if c.capacity == 0 { // zero-capacity is no-op
		return
	}

	if _, held := c.values[key]; !held && len(c.values) >= c.capacity {
		c.sweep()
	}

	c.values[key] = value
	c.ring.touch(key, c.nextStamp())
}

// Get retrieves the item with the given key from the cache and marks it
// as referenced.
func (c *ClockAlgorithm) Get(key string) (any, bool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	value, ok := c.values[key]
	if !ok {
		return nil, false
	}

	c.ring.touch(key, c.nextStamp())

	return value, true
}

// Delete deletes the item with the given key from the cache.
func (c *ClockAlgorithm) Delete(key string) {
	c.mutex.Lock()
	defer c.mutex.Unlock()

	if c.ring.remove(key) {
		delete(c.values, key)
	}
}

// sweep moves the hand until it finds a key whose reference bit is
// clear, and evicts that key. Every key the hand passes loses its bit,
// so the sweep ends within two rounds.
func (c *ClockAlgorithm) sweep() (string, bool) {
	for c.ring.size() > 0 {
		key, ok := c.ring.evict(c.nextStamp())
		if ok {
			delete(c.values, key)

			return key, true
		}
	}

	return "", false
}

// nextStamp returns the next position in the ring.
func (c *ClockAlgorithm) nextStamp() uint64 {
	c.stamp++

	return c.stamp
}
