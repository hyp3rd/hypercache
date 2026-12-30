package eviction

// rank orders the eviction candidates of different shards against each
// other. The candidate with the lower class goes first; between equal
// classes the lower stamp, the one written longer ago, goes first.
type rank struct {
	class uint64
	stamp uint64
}

// before reports whether r is evicted ahead of other.
func (r rank) before(other rank) bool {
	if r.class != other.class {
		return r.class < other.class
	}

	return r.stamp < other.stamp
}

// policy keeps the keys of one tracker shard in eviction order.
//
// A policy holds keys only: the cache owns the values. It has no
// capacity of its own either, because the cache decides when a key has
// to go; a policy only answers which one. Policies are not safe for
// concurrent use: the tracker serializes every call with the shard lock.
type policy interface {
	// touch records a write to key at stamp, adding the key when the
	// policy does not hold it yet, and reports what changed.
	touch(key string, stamp uint64) touched
	// remove forgets key and reports whether the policy held it.
	remove(key string) bool
	// evict removes the policy's candidate and returns it. A policy may
	// give its candidate another chance instead: it then reports false
	// while it still holds keys, and the caller asks again.
	evict(stamp uint64) (string, bool)
	// candidate reports the rank of the key evict considers next.
	candidate() (rank, bool)
	// size returns the number of keys held.
	size() int
	// each calls visit for every key held, in no particular order.
	each(visit func(key string))
	// reset forgets every key.
	reset()
}

// touched describes the effect of recording a write.
type touched struct {
	// added is set when the key was not held before.
	added bool
	// dropped is set when the policy could not hold another key and
	// forgot victim to make room.
	dropped bool
	victim  string
}

// classRanked is implemented by policies whose candidates differ in
// class, not only in stamp. A tracker compares classes across shards
// only for those.
type classRanked interface {
	ranksByClass()
}

// bounded is implemented by policies that can hold a limited number of
// keys and need to be told when the cache's capacity changes.
type bounded interface {
	// resize makes room for capacity keys.
	resize(capacity int) error
}

// apportioned is implemented by policies that size what they remember
// by the capacity of the cache, without being limited by it in the keys
// they hold.
type apportioned interface {
	// apportion takes the number of keys of the cache's capacity that
	// fall to the policy's shard, zero when the cache has no capacity.
	apportion(share int)
}
