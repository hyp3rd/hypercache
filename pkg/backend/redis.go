package backend

import (
	"context"
	"slices"

	"github.com/hyp3rd/ewrap"
	"github.com/redis/go-redis/v9"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// Redis is a cache backend that keeps its items in a single Redis server.
//
// Each item is one Redis string named "<namespace>:<key>", and its
// expiration is the TTL of that key, so Redis expires and evicts items by
// itself. The backend writes nothing but its items, and it only ever reads,
// counts or deletes keys inside its namespace: a database can be shared
// with other applications and with other caches that use another namespace.
//
// Set, Get and Remove are one command and one round trip each. Count, List
// and Clear scan the whole database for the namespace; their cost grows
// with the number of keys in the database, so they do not belong on a hot
// path.
//
// The backend does not own the client it is given and never closes it. It
// needs Redis 6.0 or later.
type Redis struct {
	rdb      *redis.Client // connection to the server
	capacity int           // capacity reported to the cache; Redis itself is not limited by it
	// keysSetName holds the namespace when it is given through
	// WithKeysSetName, which names the same setting as WithRedisNamespace.
	keysSetName string
	namespace   string         // namespace as set through WithRedisNamespace
	space       redisNamespace // maps the cache's keys to their names in Redis
	// Serializer encodes the values the backend does not encode itself.
	// See the Serializer type for which those are.
	Serializer Serializer
	// conditional is how GetOrSet writes on this deployment.
	conditional redisConditional
}

// NewRedis creates a Redis backend with the given options. A client is
// required; the namespace defaults to DefaultRedisNamespace and the
// serializer to JSON.
func NewRedis(redisOptions ...Option[Redis]) (IBackend[Redis], error) {
	rb := &Redis{}

	ApplyOptions(rb, redisOptions...)

	if rb.rdb == nil {
		return nil, sentinel.ErrNilClient
	}

	if rb.capacity < 0 {
		return nil, sentinel.ErrInvalidCapacity
	}

	rb.space = newRedisNamespace(rb.namespace, rb.keysSetName)

	if rb.Serializer == nil {
		rb.Serializer = NewJSONSerializer()
	}

	return rb, nil
}

// WithRedisNamespace sets the namespace of a Redis backend. Its items are
// stored under "<namespace>:<key>", and Count, List and Clear see those
// keys only. Two caches that share a database need different namespaces,
// and one namespace must not be the start of another up to a colon: the
// cache named "app" also owns every key of a cache named "app:sessions".
// An empty namespace selects DefaultRedisNamespace.
func WithRedisNamespace[T Redis](namespace string) Option[Redis] {
	return func(backend *Redis) {
		backend.namespace = namespace
	}
}

// SetCapacity sets the capacity of the cache.
func (cacheBackend *Redis) SetCapacity(capacity int) {
	if capacity < 0 {
		return
	}

	cacheBackend.capacity = capacity
}

// Capacity returns the maximum number of items that can be stored in the cache.
func (cacheBackend *Redis) Capacity() int {
	return cacheBackend.capacity
}

// Count returns the number of items in the cache, or zero when they cannot
// be counted. CountE reports why.
func (cacheBackend *Redis) Count(ctx context.Context) int {
	count, err := cacheBackend.CountE(ctx)
	if err != nil {
		return 0
	}

	return count
}

// CountE returns the number of items in the cache. It scans the database
// for the cache's namespace; keys of other namespaces and of other
// applications are not counted.
func (cacheBackend *Redis) CountE(ctx context.Context) (int, error) {
	return redisCount(ctx, cacheBackend)
}

// Get retrieves the item with the given key. It reports a miss both when
// the key does not exist and when it cannot be read; GetE tells the two
// apart.
func (cacheBackend *Redis) Get(ctx context.Context, key string) (*cache.Item, bool) {
	item, found, err := cacheBackend.GetE(ctx, key)
	if err != nil {
		return nil, false
	}

	return item, found
}

// GetE retrieves the item with the given key. The boolean reports whether
// the key exists. The error reports a server that could not be reached or
// a stored value that could not be decoded, which Get can only show as a
// miss.
func (cacheBackend *Redis) GetE(ctx context.Context, key string) (*cache.Item, bool, error) {
	return redisGet(ctx, cacheBackend.rdb, cacheBackend.space, cacheBackend.Serializer, key)
}

// Set stores the item, replacing any item with the same key along with its
// expiration. The item's Expiration becomes the TTL of the key, rounded up
// to the millisecond; zero means the item does not expire.
func (cacheBackend *Redis) Set(ctx context.Context, item *cache.Item) error {
	return redisSet(ctx, cacheBackend.rdb, cacheBackend.space, cacheBackend.Serializer, item)
}

// GetOrSet stores the item unless its key already holds one, as a single
// step on the server: of several callers that store under the same missing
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
func (cacheBackend *Redis) GetOrSet(ctx context.Context, item *cache.Item) (*cache.Item, bool, error) {
	return redisGetOrSet(ctx, cacheBackend.rdb, cacheBackend.space, cacheBackend.Serializer, &cacheBackend.conditional, item)
}

// List returns the items of the cache that pass the given filters, in the
// order of their keys unless a filter sorts them otherwise.
func (cacheBackend *Redis) List(ctx context.Context, filters ...IFilter) ([]*cache.Item, error) {
	return redisList(ctx, cacheBackend, cacheBackend.space, cacheBackend.Serializer, constants.RedisBackend, filters)
}

// Remove removes the items with the given keys. Keys that do not exist are
// ignored.
func (cacheBackend *Redis) Remove(ctx context.Context, keys ...string) error {
	if len(keys) == 0 {
		return nil
	}

	err := cacheBackend.deleteKeys(ctx, cacheBackend.space.redisKeys(keys))

	return redisFailure(err, "removing items")
}

// Clear removes all items of the cache. Keys outside the cache's namespace
// are left alone.
func (cacheBackend *Redis) Clear(ctx context.Context) error {
	return redisClear(ctx, cacheBackend)
}

// walkKeys visits the names of the cache's items.
func (cacheBackend *Redis) walkKeys(ctx context.Context, visit func(names []string) error) error {
	return redisScan(ctx, cacheBackend.rdb, cacheBackend.space, visit)
}

// readKeys reads all names with one command, which a single node allows
// for any set of keys.
func (cacheBackend *Redis) readKeys(ctx context.Context, names []string, visit func(name, record string) error) error {
	records, err := cacheBackend.rdb.MGet(ctx, names...).Result()
	if err != nil {
		return ewrap.Wrap(err, "reading records")
	}

	if len(records) != len(names) {
		return errRedisReplyShape
	}

	for i, value := range records {
		// The reply has no record for a name that expired or was removed
		// since it was found.
		record, ok := value.(string)
		if !ok {
			continue
		}

		err = visit(names[i], record)
		if err != nil {
			return err
		}
	}

	return nil
}

// deleteKeys removes names with as few commands as the batch size allows,
// all in one round trip.
func (cacheBackend *Redis) deleteKeys(ctx context.Context, names []string) error {
	if len(names) <= redisBatchSize {
		return redisFailure(cacheBackend.rdb.Del(ctx, names...).Err(), "deleting keys")
	}

	_, err := cacheBackend.rdb.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		for batch := range slices.Chunk(names, redisBatchSize) {
			pipe.Del(ctx, batch...)
		}

		return nil
	})

	return redisFailure(err, "deleting keys")
}
