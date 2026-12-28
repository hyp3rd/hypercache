package backend

// EvictionOwner is implemented by backends that decide for themselves
// which items to drop when they are full.
//
// A cache does not track the keys of such a backend in an eviction
// algorithm and never evicts from it. The distributed backend is one:
// there a removal issued by the cache is a replicated delete that leaves
// a tombstone on every owner, which is not what making room on one node
// means. The Redis backends are another: the server applies its own
// maxmemory policy, and a list of every key kept in this process would
// duplicate what the server already knows.
type EvictionOwner interface {
	// OwnsEviction reports whether the backend enforces its own capacity.
	OwnsEviction() bool
}

// OwnsEviction reports that capacity is enforced by the Redis server.
func (*Redis) OwnsEviction() bool { return true }

// OwnsEviction reports that capacity is enforced by the Redis Cluster
// nodes.
func (*RedisCluster) OwnsEviction() bool { return true }

// ExpirationOwner is implemented by backends that remove an item when
// its time to live runs out without being asked to.
//
// A cache runs no expiration pass for such a backend. There would be
// nothing for the pass to remove, and finding that out means asking the
// backend for everything it holds: with Redis, a scan of the whole
// database on every tick, and again whenever a read meets an item on the
// edge of its expiry. The distributed backend is not one of these: its
// expired items are dropped when the cache asks, through RemoveExpired.
type ExpirationOwner interface {
	// OwnsExpiration reports whether the backend drops expired items by
	// itself.
	OwnsExpiration() bool
}

// OwnsExpiration reports that the Redis server drops a key when its TTL
// runs out.
func (*Redis) OwnsExpiration() bool { return true }

// OwnsExpiration reports that the Redis Cluster nodes drop a key when
// its TTL runs out.
func (*RedisCluster) OwnsExpiration() bool { return true }
