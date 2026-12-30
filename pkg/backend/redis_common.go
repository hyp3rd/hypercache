package backend

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hyp3rd/ewrap"
	"github.com/redis/go-redis/v9"

	"github.com/hyp3rd/hypercache/internal/libs/serializer"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// The Redis and Redis Cluster backends share one data model, implemented
// here.
//
// Every item is one Redis string, stored under "<namespace>:<key>" with the
// item's expiration as the key's own TTL. Nothing else is written: there is
// no index of the cache's keys. Redis removes a key on its own when the TTL
// elapses or when its memory policy evicts it, and an index kept beside the
// items cannot follow either. Without one, the keys Redis holds are the
// cache's content by definition.
//
// That choice is also what makes the model valid on Redis Cluster, where
// one command or transaction may only address keys of a single hash slot.
// An item and a shared index live in different slots, so writing both
// atomically is impossible there; an item on its own is one key and one
// command. Forcing every key of a cache into one slot with a hash tag would
// restore transactions, but it would also put the whole cache on a single
// node of the cluster.
//
// The price is paid by the operations that need all of a cache's keys.
// Count, List and Clear find them by scanning the database for the
// namespace, which costs time in proportion to the number of keys in the
// database rather than in the cache.

// DefaultRedisNamespace is the namespace of a Redis backend that is not
// given one.
const DefaultRedisNamespace = "hypercache"

const (
	// redisNamespaceSeparator stands between the namespace and the key.
	redisNamespaceSeparator = ":"

	// redisBatchSize bounds the keys asked for in one scan step, read by
	// one command and removed by one command. Larger batches save round
	// trips; a batch is also the longest stretch of work the server does
	// without serving anyone else.
	redisBatchSize = 1000

	// redisRecordType is the Redis type of an item. Scans ask for it, so a
	// key of another type that sits under the namespace is never taken
	// for an item. Filtering a scan by type is what ties the backends to
	// Redis 6.0 or later.
	redisRecordType = "string"

	// redisIfAbsent is the SET mode that writes a key only when it does
	// not exist.
	redisIfAbsent = "nx"

	// redisSyntaxError starts the answer of a server to a command it
	// cannot parse. A server older than Redis 7.0 gives it to a SET that
	// carries both NX and GET.
	redisSyntaxError = "syntax error"

	// redisWrongType starts the answer to a string command sent to a key
	// that holds another type.
	redisWrongType = "WRONGTYPE"

	// redisConditionalAttempts bounds how often a conditional write that
	// runs as a transaction is repeated. It is repeated only when the key
	// was there for the write and gone for the read that followed, which
	// takes a key that expires between two commands of one transaction.
	redisConditionalAttempts = 3
)

// ErrInvalidRedisRecord reports a value stored under one of the cache's
// keys that is not an item this backend can read: written by another
// program, by a newer version, with a different serializer, or damaged.
var ErrInvalidRedisRecord = serializer.ErrInvalidRecord

// errRedisReplyShape reports a reply that does not line up with the keys
// that were asked for.
var errRedisReplyShape = ewrap.New("redis reply does not match the request")

// errRedisUnsettled reports a conditional write that found the key taken
// and then gone, every time it was tried.
var errRedisUnsettled = ewrap.New("the key kept expiring between the write and the read")

// redisNamespace maps the keys of one cache to the names Redis stores them
// under, and back.
type redisNamespace struct {
	// prefix starts every name the cache owns.
	prefix string
	// pattern is the glob that matches exactly the names starting with
	// prefix.
	pattern string
}

// newRedisNamespace returns the namespace called name, falling back to the
// first non-empty alternative and then to the default.
func newRedisNamespace(name string, alternatives ...string) redisNamespace {
	for _, alternative := range alternatives {
		if name != "" {
			break
		}

		name = alternative
	}

	if name == "" {
		name = DefaultRedisNamespace
	}

	prefix := name + redisNamespaceSeparator

	// The namespace is matched literally. Left unescaped, a namespace
	// such as "app*" would claim, and Clear would delete, the keys of
	// every namespace that merely starts with "app".
	escaped := strings.NewReplacer(`\`, `\\`, `*`, `\*`, `?`, `\?`, `[`, `\[`, `]`, `\]`).Replace(prefix)

	return redisNamespace{prefix: prefix, pattern: escaped + "*"}
}

// redisKey returns the name key is stored under.
func (n redisNamespace) redisKey(key string) string {
	return n.prefix + key
}

// redisKeys returns the names the given keys are stored under.
func (n redisNamespace) redisKeys(keys []string) []string {
	names := make([]string, len(keys))
	for i, key := range keys {
		names[i] = n.prefix + key
	}

	return names
}

// cacheKey returns the key stored under name.
func (n redisNamespace) cacheKey(name string) string {
	return strings.TrimPrefix(name, n.prefix)
}

// owned returns the names that belong to the namespace, reusing the slice.
// The server already filtered by pattern; checking the literal prefix again
// keeps a deletion from ever depending on how a server reads a glob.
func (n redisNamespace) owned(names []string) []string {
	return slices.DeleteFunc(names, func(name string) bool { return !strings.HasPrefix(name, n.prefix) })
}

// redisItemClient is the single-key part of a go-redis client. Both the
// single-node and the cluster client provide it, and both route a
// single-key command to the node that holds the key.
type redisItemClient interface {
	Get(ctx context.Context, key string) *redis.StringCmd
	Set(ctx context.Context, key string, value any, expiration time.Duration) *redis.StatusCmd
	SetArgs(ctx context.Context, key string, value any, a redis.SetArgs) *redis.StatusCmd
	TxPipelined(ctx context.Context, fn func(redis.Pipeliner) error) ([]redis.Cmder, error)
}

// redisScanner is a single Redis node whose keys can be walked.
type redisScanner interface {
	ScanType(ctx context.Context, cursor uint64, match string, count int64, keyType string) *redis.ScanCmd
}

// redisKeyStore is the part of a backend that works on many keys at once.
// It is where the two deployments differ: a single node accepts one command
// for any set of keys, a cluster only for keys of one slot, and the keys of
// a cluster are the sum of its masters'.
type redisKeyStore interface {
	// walkKeys calls visit with the names of the cache's items, a batch at
	// a time. Batches can arrive on several goroutines at once, and a name
	// can be reported more than once.
	walkKeys(ctx context.Context, visit func(names []string) error) error
	// readKeys calls visit with the record of each name that still holds
	// one.
	readKeys(ctx context.Context, names []string, visit func(name, record string) error) error
	// deleteKeys removes the given names.
	deleteKeys(ctx context.Context, names []string) error
}

// redisFailure adds what the backend was doing to a failed call. A nil
// error stays a plain nil: ewrap.Wrap answers a nil cause with a nil
// *ewrap.Error, and that pointer stored in an error interface does not
// compare equal to nil, so a success would be reported as a failure.
func redisFailure(err error, doing string) error {
	if err == nil {
		return nil
	}

	return ewrap.Wrap(err, doing)
}

// redisTTL converts an item's expiration to the TTL of its key. Redis keeps
// TTLs in milliseconds; a fraction is rounded up so that an item never
// expires before the time it was given, and a positive expiration never
// becomes zero, which would mean no expiry at all.
func redisTTL(expiration time.Duration) time.Duration {
	if expiration <= 0 {
		return 0
	}

	fraction := expiration % time.Millisecond
	if fraction == 0 {
		return expiration
	}

	whole := expiration - fraction
	if whole > math.MaxInt64-time.Millisecond {
		return whole
	}

	return whole + time.Millisecond
}

// redisSet stores item as one command. SET replaces the value and the TTL
// together, so an item written without expiration does not inherit the TTL
// of the item it overwrites.
func redisSet(ctx context.Context, client redisItemClient, space redisNamespace, values Serializer, item *cache.Item) error {
	if item == nil {
		return sentinel.ErrNilValue
	}

	err := item.Valid()
	if err != nil {
		return err
	}

	record, err := serializer.EncodeItem(item, values)
	if err != nil {
		return ewrap.Wrap(err, "encoding the item")
	}

	err = client.Set(ctx, space.redisKey(item.Key), record, redisTTL(item.Expiration)).Err()
	if err != nil {
		return ewrap.Wrap(err, "storing the item")
	}

	return nil
}

// redisGet reads the item stored under key as one command. The boolean
// tells a missing key from a failure to read or decode one.
func redisGet(
	ctx context.Context,
	client redisItemClient,
	space redisNamespace,
	values Serializer,
	key string,
) (*cache.Item, bool, error) {
	record, err := client.Get(ctx, space.redisKey(key)).Result()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, ewrap.Wrap(err, "reading the item")
	}

	item, err := serializer.DecodeItem(key, record, values)
	if err != nil {
		return nil, false, ewrap.Wrap(err, "decoding the item")
	}

	return item, true, nil
}

// redisConditional is how one backend writes a key only when it does not
// exist, and learns what the key holds when it does.
//
// Redis 7.0 does both in one command, SET with NX and GET. An older server
// answers that command with a syntax error. The backend then remembers it,
// since a server does not learn the command later, and runs the write and
// a read of the key as one transaction instead. Either way the check and
// the write are a single step on the server and a single round trip.
type redisConditional struct {
	// transaction is set once the server has refused the one-command
	// form.
	transaction atomic.Bool
}

// storeIfAbsent writes record under name unless the name is taken. It
// returns what the name holds, and true, when it is.
func (c *redisConditional) storeIfAbsent(
	ctx context.Context,
	client redisItemClient,
	name string,
	record []byte,
	ttl time.Duration,
) (string, bool, error) {
	if c.transaction.Load() {
		return redisStoreIfAbsentInTransaction(ctx, client, name, record, ttl)
	}

	held, err := client.SetArgs(ctx, name, record, redis.SetArgs{Mode: redisIfAbsent, Get: true, TTL: ttl}).Result()

	switch {
	case err == nil:
		return held, true, nil
	case errors.Is(err, redis.Nil):
		// The reply carries the old value, and there was none.
		return "", false, nil
	case redis.HasErrorPrefix(err, redisSyntaxError):
		c.transaction.Store(true)

		return redisStoreIfAbsentInTransaction(ctx, client, name, record, ttl)

	default:
		return "", false, ewrap.Wrap(err, "storing the item unless one is there")
	}
}

// redisStoreIfAbsentInTransaction is storeIfAbsent for a server without
// the one-command form: a conditional SET and a GET, queued and executed
// together. A transaction on a single key is legal on a cluster.
//
// It costs more than the one command does. The server runs four commands,
// and a caller that stored its value is sent that value back.
func redisStoreIfAbsentInTransaction(
	ctx context.Context,
	client redisItemClient,
	name string,
	record []byte,
	ttl time.Duration,
) (string, bool, error) {
	for range redisConditionalAttempts {
		var (
			write *redis.StatusCmd
			read  *redis.StringCmd
		)

		// The transaction reports the first command that failed, and a
		// conditional write that left the key alone counts as one. Each
		// command is judged on its own below, so that error is not used.
		_, err := client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
			write = pipe.SetArgs(ctx, name, record, redis.SetArgs{Mode: redisIfAbsent, TTL: ttl})
			read = pipe.Get(ctx, name)

			return nil
		})
		if write == nil || read == nil {
			return "", false, errors.Join(errRedisReplyShape, err)
		}

		err = write.Err()
		if err == nil {
			return "", false, nil
		}

		if !errors.Is(err, redis.Nil) {
			return "", false, ewrap.Wrap(err, "storing the item unless one is there")
		}

		held, err := read.Result()
		if err == nil {
			return held, true, nil
		}

		if !errors.Is(err, redis.Nil) {
			return "", false, ewrap.Wrap(err, "reading the item that is there")
		}
	}

	return "", false, errRedisUnsettled
}

// redisGetOrSet stores item unless its key already holds one. It returns
// the item that is there, and true, when one is; the caller's item was
// stored otherwise.
//
// Whatever else sits under the key counts as missing and is replaced: a
// value that is not a record of this backend, or a key of another type. A
// read reports neither as a hit, so leaving them would make the key one
// that can be neither read nor, through this call, written. Replacing
// takes a second command, and callers that meet such a key together can
// each store their item.
func redisGetOrSet(
	ctx context.Context,
	client redisItemClient,
	space redisNamespace,
	values Serializer,
	conditional *redisConditional,
	item *cache.Item,
) (*cache.Item, bool, error) {
	if item == nil {
		return nil, false, sentinel.ErrNilValue
	}

	err := item.Valid()
	if err != nil {
		return nil, false, err
	}

	record, err := serializer.EncodeItem(item, values)
	if err != nil {
		return nil, false, ewrap.Wrap(err, "encoding the item")
	}

	name := space.redisKey(item.Key)
	ttl := redisTTL(item.Expiration)

	held, found, err := conditional.storeIfAbsent(ctx, client, name, record, ttl)

	switch {
	case err == nil && !found:
		return nil, false, nil
	case err == nil:
		existing, decodeErr := serializer.DecodeItem(item.Key, held, values)
		if decodeErr == nil {
			return existing, true, nil
		}

	case !redis.HasErrorPrefix(err, redisWrongType):
		return nil, false, err
	default:
	}

	err = client.Set(ctx, name, record, ttl).Err()
	if err != nil {
		return nil, false, ewrap.Wrap(err, "replacing what is not an item")
	}

	return nil, false, nil
}

// redisScan walks the keys of one node, a batch per step, until the node
// reports the end of the iteration.
func redisScan(ctx context.Context, node redisScanner, space redisNamespace, visit func(names []string) error) error {
	var cursor uint64

	for {
		names, next, err := node.ScanType(ctx, cursor, space.pattern, redisBatchSize, redisRecordType).Result()
		if err != nil {
			return ewrap.Wrap(err, "scanning keys")
		}

		// A step can come back empty and still not be the last one: the
		// cursor decides, never the number of names.
		names = space.owned(names)
		if len(names) > 0 {
			err = visit(names)
			if err != nil {
				return err
			}
		}

		if next == 0 {
			return nil
		}

		cursor = next
	}
}

// redisNames returns the names of the cache's items, each once, in sorted
// order. A scan may report a name twice when the server resizes its table
// during the walk, or when a cluster moves a slot between two masters.
func redisNames(ctx context.Context, store redisKeyStore) ([]string, error) {
	var (
		mu    sync.Mutex
		names []string
	)

	err := store.walkKeys(ctx, func(batch []string) error {
		mu.Lock()
		defer mu.Unlock()

		names = append(names, batch...)

		return nil
	})
	if err != nil {
		return nil, err
	}

	slices.Sort(names)

	return slices.Compact(names), nil
}

// redisCount returns the number of items in the cache.
func redisCount(ctx context.Context, store redisKeyStore) (int, error) {
	names, err := redisNames(ctx, store)
	if err != nil {
		return 0, ewrap.Wrap(err, "counting items")
	}

	return len(names), nil
}

// redisList returns the cache's items that pass the filters. An item that
// expires between being found and being read is left out. A record that
// cannot be decoded fails the listing, and the error names its key: the
// caller did not ask for that key and has no other way to find it.
func redisList(
	ctx context.Context,
	store redisKeyStore,
	space redisNamespace,
	values Serializer,
	backendType string,
	filters []IFilter,
) ([]*cache.Item, error) {
	names, err := redisNames(ctx, store)
	if err != nil {
		return nil, ewrap.Wrap(err, "listing items")
	}

	items := make([]*cache.Item, 0, len(names))

	for batch := range slices.Chunk(names, redisBatchSize) {
		err = store.readKeys(ctx, batch, func(name, record string) error {
			key := space.cacheKey(name)

			item, decodeErr := serializer.DecodeItem(key, record, values)
			if decodeErr != nil {
				return ewrap.Wrapf(decodeErr, "decoding item %q", key)
			}

			items = append(items, item)

			return nil
		})
		if err != nil {
			return nil, ewrap.Wrap(err, "listing items")
		}
	}

	return applyFilters(backendType, items, filters)
}

// redisClear removes the cache's items and nothing else. It deletes while
// it walks, so memory stays flat however large the cache is. An item
// written while it runs may survive.
func redisClear(ctx context.Context, store redisKeyStore) error {
	err := store.walkKeys(ctx, func(names []string) error {
		return store.deleteKeys(ctx, names)
	})

	return redisFailure(err, "clearing items")
}
