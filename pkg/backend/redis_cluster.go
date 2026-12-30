package backend

import (
	"context"
	"errors"
	"slices"

	"github.com/hyp3rd/ewrap"
	"github.com/redis/go-redis/v9"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// RedisCluster is a cache backend that keeps its items in a Redis Cluster.
//
// It stores items exactly as the Redis backend does: one Redis string per
// item, named "<namespace>:<key>", expiring through the key's TTL. The keys
// of a cache therefore spread over all hash slots, and with them over all
// masters.
//
// A cluster executes a command or a transaction only when all its keys
// hash to one slot. The backend never relies on anything else: Set and Get
// address one key, and wherever several keys are involved it sends one
// single-key command per key, pipelined per node, never a multi-key command
// and never a transaction. A key that contains a hash tag, such as
// "{user42}:profile", is placed by the tag as usual.
//
// Count, List and Clear scan every master for the namespace, after one
// round trip to learn which nodes the masters are; their cost grows with
// the number of keys in the cluster.
//
// The backend does not own the client it is given and never closes it. It
// needs Redis 6.0 or later.
type RedisCluster struct {
	rdb      *redis.ClusterClient // connection to the cluster
	capacity int                  // capacity reported to the cache; Redis itself is not limited by it
	// keysSetName holds the namespace when it is given through
	// WithClusterKeysSetName, which names the same setting as
	// WithRedisClusterNamespace.
	keysSetName string
	namespace   string         // namespace as set through WithRedisClusterNamespace
	space       redisNamespace // maps the cache's keys to their names in Redis
	// Serializer encodes the values the backend does not encode itself.
	// See the Serializer type for which those are.
	Serializer Serializer
	// conditional is how GetOrSet writes on this deployment.
	conditional redisConditional
}

// NewRedisCluster creates a Redis Cluster backend with the given options.
// A client is required; the namespace defaults to DefaultRedisNamespace and
// the serializer to JSON.
func NewRedisCluster(redisOptions ...Option[RedisCluster]) (IBackend[RedisCluster], error) {
	rc := &RedisCluster{}

	ApplyOptions(rc, redisOptions...)

	if rc.rdb == nil {
		return nil, sentinel.ErrNilClient
	}

	if rc.capacity < 0 {
		return nil, sentinel.ErrInvalidCapacity
	}

	rc.space = newRedisNamespace(rc.namespace, rc.keysSetName)

	if rc.Serializer == nil {
		rc.Serializer = NewJSONSerializer()
	}

	return rc, nil
}

// WithRedisClusterNamespace sets the namespace of a Redis Cluster backend.
// Its items are stored under "<namespace>:<key>", and Count, List and Clear
// see those keys only. Two caches that share a cluster need different
// namespaces, and one namespace must not be the start of another up to a
// colon. A namespace with a hash tag, such as "{tenant7}", confines the
// whole cache to one slot and so to one master. An empty namespace selects
// DefaultRedisNamespace.
func WithRedisClusterNamespace[T RedisCluster](namespace string) Option[RedisCluster] {
	return func(backend *RedisCluster) {
		backend.namespace = namespace
	}
}

// SetCapacity sets the capacity of the cluster backend.
func (cacheBackend *RedisCluster) SetCapacity(capacity int) {
	if capacity < 0 {
		return
	}

	cacheBackend.capacity = capacity
}

// Capacity returns the capacity of the cluster backend.
func (cacheBackend *RedisCluster) Capacity() int {
	return cacheBackend.capacity
}

// Count returns the number of items in the cache, or zero when they cannot
// be counted. CountE reports why.
func (cacheBackend *RedisCluster) Count(ctx context.Context) int {
	count, err := cacheBackend.CountE(ctx)
	if err != nil {
		return 0
	}

	return count
}

// CountE returns the number of items in the cache. It scans every master
// for the cache's namespace; keys of other namespaces and of other
// applications are not counted.
func (cacheBackend *RedisCluster) CountE(ctx context.Context) (int, error) {
	return redisCount(ctx, cacheBackend)
}

// Get retrieves the item with the given key. It reports a miss both when
// the key does not exist and when it cannot be read; GetE tells the two
// apart.
func (cacheBackend *RedisCluster) Get(ctx context.Context, key string) (*cache.Item, bool) {
	item, found, err := cacheBackend.GetE(ctx, key)
	if err != nil {
		return nil, false
	}

	return item, found
}

// GetE retrieves the item with the given key. The boolean reports whether
// the key exists. The error reports a cluster that could not be reached or
// a stored value that could not be decoded, which Get can only show as a
// miss.
func (cacheBackend *RedisCluster) GetE(ctx context.Context, key string) (*cache.Item, bool, error) {
	return redisGet(ctx, cacheBackend.rdb, cacheBackend.space, cacheBackend.Serializer, key)
}

// Set stores the item, replacing any item with the same key along with its
// expiration. The item's Expiration becomes the TTL of the key, rounded up
// to the millisecond; zero means the item does not expire.
func (cacheBackend *RedisCluster) Set(ctx context.Context, item *cache.Item) error {
	return redisSet(ctx, cacheBackend.rdb, cacheBackend.space, cacheBackend.Serializer, item)
}

// GetOrSet stores the item unless its key already holds one, as a single
// step on the cluster: of several callers that store under the same missing
// key at the same time, one writes and the others are given its item. It
// returns the item that was there, and true, when there was one, and
// leaves that item and its expiration as they are.
//
// On Redis 7.0 or later this is one command. On an older server it is one
// transaction of two commands, which the backend switches to by itself the
// first time the server refuses the command. A value under the key that is
// not an item of this cache counts as missing and is replaced.
//
// The item travels to the server with every call, whether the key is
// there or not. A caller that expects a large value to be present nearly
// always saves that by reading first.
func (cacheBackend *RedisCluster) GetOrSet(ctx context.Context, item *cache.Item) (*cache.Item, bool, error) {
	return redisGetOrSet(ctx, cacheBackend.rdb, cacheBackend.space, cacheBackend.Serializer, &cacheBackend.conditional, item)
}

// List returns the items of the cache that pass the given filters, in the
// order of their keys unless a filter sorts them otherwise.
func (cacheBackend *RedisCluster) List(ctx context.Context, filters ...IFilter) ([]*cache.Item, error) {
	return redisList(ctx, cacheBackend, cacheBackend.space, cacheBackend.Serializer, constants.RedisClusterBackend, filters)
}

// Remove removes the items with the given keys. Keys that do not exist are
// ignored.
func (cacheBackend *RedisCluster) Remove(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}

	err := cacheBackend.deleteKeys(ctx, cacheBackend.space.redisKeys(keys))

	return redisFailure(err, "removing items")
}

// Clear removes all items of the cache. Keys outside the cache's namespace
// are left alone.
func (cacheBackend *RedisCluster) Clear(ctx context.Context) error {
	return redisClear(ctx, cacheBackend)
}

// walkKeys visits the names of the cache's items on every master. The
// masters are scanned concurrently, each with its own cursor: a cursor
// means nothing to another node. The client asks the cluster for its
// masters before every walk, which costs a round trip and is what keeps a
// master that joined a moment ago from being left out.
func (cacheBackend *RedisCluster) walkKeys(ctx context.Context, visit func(names []string) error) error {
	err := cacheBackend.rdb.ForEachMaster(ctx, func(ctx context.Context, master *redis.Client) error {
		return redisScan(ctx, master, cacheBackend.space, visit)
	})

	return redisFailure(err, "scanning the masters")
}

// readKeys reads each name with its own command. The cluster client groups
// the commands by node, sends each group as one pipeline and follows a
// redirection when a slot has moved.
func (cacheBackend *RedisCluster) readKeys(ctx context.Context, names []string, visit func(name, record string) error) error {
	replies, err := cacheBackend.rdb.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for _, name := range names {
			pipe.Get(ctx, name)
		}

		return nil
	})
	// The pipeline reports the first failed command, and a name that
	// expired since it was found counts as one. Each reply is judged on
	// its own below; only a pipeline that did not produce them is fatal.
	if len(replies) != len(names) {
		return errors.Join(errRedisReplyShape, err)
	}

	for i, reply := range replies {
		read, ok := reply.(*redis.StringCmd)
		if !ok {
			return errRedisReplyShape
		}

		record, err := read.Result()
		if errors.Is(err, redis.Nil) {
			continue
		}

		if err != nil {
			return ewrap.Wrap(err, "reading records")
		}

		err = visit(names[i], record)
		if err != nil {
			return err
		}
	}

	return nil
}

// deleteKeys removes each name with its own command, pipelined per node,
// because one command for several names is only legal when they share a
// slot.
func (cacheBackend *RedisCluster) deleteKeys(ctx context.Context, names []string) error {
	for batch := range slices.Chunk(names, redisBatchSize) {
		_, err := cacheBackend.rdb.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for _, name := range batch {
				pipe.Del(ctx, name)
			}

			return nil
		})
		if err != nil {
			return ewrap.Wrap(err, "deleting keys")
		}
	}

	return nil
}
