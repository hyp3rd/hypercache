package eviction

import "sync"

// policyStore is what the exported algorithm types are made of: a
// policy, which keeps the keys in the order they are to leave, and the
// values stored under those keys. The policy is the one a Tracker runs
// for the same algorithm, so an algorithm behaves the same in both
// forms.
//
// A policyStore is safe for concurrent use.
type policyStore struct {
	mutex    sync.Mutex
	capacity int
	order    policy
	values   map[string]any
	// stamp numbers the uses that were recorded. It stands in for the
	// time a tracker takes from the clock: the order of the calls is the
	// order wanted.
	stamp uint64
	// addsFirst is set for a policy that has to see a new key before it
	// names the key to give up for it, as ARC does. The others make room
	// first, which keeps a key that was just set from being the one
	// that leaves.
	addsFirst bool
}

// newPolicyStore returns a store for capacity keys ordered by order.
func newPolicyStore(capacity int, order policy, addsFirst bool) policyStore {
	return policyStore{
		capacity:  capacity,
		order:     order,
		values:    make(map[string]any),
		addsFirst: addsFirst,
	}
}

// set stores value under key and records the use. A store without
// capacity holds nothing. A full store evicts one key for a new one.
func (s *policyStore) set(key string, value any) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	if s.capacity == 0 {
		return
	}

	_, held := s.values[key]
	if !held && !s.addsFirst && len(s.values) >= s.capacity {
		s.evictOne()
	}

	s.values[key] = value
	s.order.touch(key, s.next())

	if len(s.values) > s.capacity {
		s.evictOne()
	}
}

// get returns the value stored under key and records the use.
func (s *policyStore) get(key string) (any, bool) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	value, held := s.values[key]
	if !held {
		return nil, false
	}

	s.order.touch(key, s.next())

	return value, true
}

// remove forgets key, and whatever the policy remembers about it.
func (s *policyStore) remove(key string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.order.remove(key)
	delete(s.values, key)
}

// evict removes the key the policy ranks lowest and returns it. It
// reports false only when the store is empty.
func (s *policyStore) evict() (string, bool) {
	s.mutex.Lock()
	defer s.mutex.Unlock()

	return s.evictOne()
}

// evictOne asks the policy for a victim until it names one: a policy
// may spare its candidate instead of giving it up.
func (s *policyStore) evictOne() (string, bool) {
	for s.order.size() > 0 {
		key, ok := s.order.evict(s.next())
		if ok {
			delete(s.values, key)

			return key, true
		}
	}

	return "", false
}

// next returns the stamp of the next use.
func (s *policyStore) next() uint64 {
	s.stamp++

	return s.stamp
}
