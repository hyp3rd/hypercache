package v2

// Sample visits up to n items, starting at the shard picked by start and
// moving on to the next shards while fewer than n have been visited. It
// stops early when visit returns false.
//
// Within a shard items come in Go's randomized map order, so repeated
// calls with different start values see different items. It is meant for
// picking candidates among a few items without walking the map, as an
// eviction policy does; it is not a uniform random sample.
//
// visit runs under the shard's read lock: it may read the item and must
// not call back into the map.
func (cm *ConcurrentMap) Sample(n int, start uint64, visit func(key string, item *Item) bool) {
	if n <= 0 {
		return
	}

	first := start % uint64(ShardCount)

	for offset := range uint64(ShardCount) {
		shard := cm.shards[(first+offset)%uint64(ShardCount)]

		var stop bool

		n, stop = sampleShard(shard, n, visit)
		if stop || n <= 0 {
			return
		}
	}
}

// sampleShard visits up to n items of one shard. It returns how many
// visits remain and whether visit asked to stop.
func sampleShard(shard *ConcurrentMapShard, n int, visit func(key string, item *Item) bool) (int, bool) {
	if shard.count.Load() == 0 {
		return n, false
	}

	shard.RLock()
	defer shard.RUnlock()

	for key, item := range shard.items {
		if !visit(key, item) {
			return n, true
		}

		n--
		if n <= 0 {
			break
		}
	}

	return n, false
}
