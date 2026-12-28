package backend

import (
	"github.com/redis/go-redis/v9"
)

// iConfigurableBackend is an interface that defines the methods that a backend should implement to be configurable.
type iConfigurableBackend interface {
	// setBackendCapacity sets the capacity of the cache.
	setBackendCapacity(capacity int)
}

// setCapacity sets the `Capacity` field of the `InMemory` backend. A
// negative value is stored as given so that NewInMemory can reject it.
func (inm *InMemory) setBackendCapacity(capacity int) {
	inm.capacity.Store(int64(capacity))
}

// setCapacity sets the `Capacity` field of the `Redis` backend.
func (rb *Redis) setBackendCapacity(capacity int) {
	rb.capacity = capacity
}

// setCapacity sets the `Capacity` field of the `RedisCluster` backend.
func (rc *RedisCluster) setBackendCapacity(capacity int) {
	rc.capacity = capacity
}

// Option is a function type that can be used to configure the `HyperCache` struct.
type Option[T IBackendConstrain] func(*T)

// ApplyOptions applies the given options to the given backend.
func ApplyOptions[T IBackendConstrain](backend *T, options ...Option[T]) {
	for _, option := range options {
		option(backend)
	}
}

// WithCapacity is an option that sets the capacity of the cache.
func WithCapacity[T IBackendConstrain](capacity int) Option[T] {
	return func(a *T) {
		if configurable, ok := any(a).(iConfigurableBackend); ok {
			configurable.setBackendCapacity(capacity)
		}
	}
}

// WithRedisClient is an option that sets the redis client to use.
func WithRedisClient[T Redis](client *redis.Client) Option[Redis] {
	return func(backend *Redis) {
		backend.rdb = client
	}
}

// WithKeysSetName names the cache's namespace: its items are stored under
// "<name>:<key>". The option dates from when the backend kept a set of the
// cache's keys under this name; it no longer does. WithRedisNamespace wins
// when both are given.
//
// Deprecated: use WithRedisNamespace.
func WithKeysSetName[T Redis](keysSetName string) Option[Redis] {
	return func(backend *Redis) {
		backend.keysSetName = keysSetName
	}
}

// WithSerializer sets the serializer for the values the backend does not
// encode itself; see Serializer for which those are.
//   - The default is NewJSONSerializer.
//   - NewTypedJSONSerializer returns structs as the type they were stored as.
//   - Any implementation of Serializer can be used.
func WithSerializer[T Redis](backendSerializer Serializer) Option[Redis] {
	return func(backend *Redis) {
		backend.Serializer = backendSerializer
	}
}

// WithRedisClusterClient sets the redis cluster client to use.
func WithRedisClusterClient[T RedisCluster](client *redis.ClusterClient) Option[RedisCluster] {
	return func(backend *RedisCluster) {
		backend.rdb = client
	}
}

// WithClusterKeysSetName names the cache's namespace, as WithKeysSetName
// does for the single-node backend. WithRedisClusterNamespace wins when
// both are given.
//
// Deprecated: use WithRedisClusterNamespace.
func WithClusterKeysSetName[T RedisCluster](keysSetName string) Option[RedisCluster] {
	return func(backend *RedisCluster) {
		backend.keysSetName = keysSetName
	}
}

// WithClusterSerializer sets the serializer of the cluster backend, as
// WithSerializer does for the single-node one.
func WithClusterSerializer[T RedisCluster](ser Serializer) Option[RedisCluster] {
	return func(backend *RedisCluster) {
		backend.Serializer = ser
	}
}
