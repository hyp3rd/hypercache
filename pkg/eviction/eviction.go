// Package eviction implements various cache eviction algorithms.
package eviction

import (
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/hyp3rd/ewrap"

	"github.com/hyp3rd/hypercache/internal/sentinel"
)

// Names of the algorithms every registry created by NewAlgorithmRegistry
// knows. Names are matched without regard to case.
const (
	// AlgorithmLRU evicts the key that was written longest ago.
	AlgorithmLRU = "lru"
	// AlgorithmLFU evicts the key that was written the fewest times.
	AlgorithmLFU = "lfu"
	// AlgorithmClock is the second-chance algorithm: first in, first out,
	// except that a key written again while it waits is spared once.
	AlgorithmClock = "clock"
	// AlgorithmCAWOLFU orders keys the way AlgorithmLRU does.
	AlgorithmCAWOLFU = "cawolfu"
)

// IAlgorithm is the interface that must be implemented by eviction algorithms.
//
// An algorithm registered with an AlgorithmRegistry and selected for a
// cache tracks keys only: the cache passes a nil value to Set and does
// not call Get. The algorithm is built for the capacity of the cache and
// is never asked to hold more keys than that.
type IAlgorithm interface {
	// Evict returns the next item to be evicted from the cache.
	Evict() (string, bool)
	// Set adds a new item to the cache with the given key.
	Set(key string, value any)
	// Get retrieves the item with the given key from the cache.
	Get(key string) (any, bool)
	// Delete removes the item with the given key from the cache.
	Delete(key string)
}

// AlgorithmRegistry manages eviction algorithm constructors.
//
// A registry is safe for concurrent use. Pass one to a cache to make the
// algorithms registered with it selectable by name.
type AlgorithmRegistry struct {
	mu         sync.RWMutex
	algorithms map[string]func(capacity int) (IAlgorithm, error)
	// policies holds, for the algorithms this package ships, the form a
	// Tracker runs: keys only, no capacity. Registering a constructor
	// under one of their names replaces the algorithm for trackers too,
	// so Register drops the entry.
	policies map[string]func() policy
}

// algorithmSource is what a Tracker needs to run one algorithm.
type algorithmSource struct {
	// policy builds the key-only form of an algorithm this package ships.
	policy func() policy
	// build is the registered constructor, used when policy is nil.
	build func(capacity int) (IAlgorithm, error)
}

// getDefaultAlgorithms returns the default set of eviction algorithms.
func getDefaultAlgorithms() map[string]func(capacity int) (IAlgorithm, error) {
	return map[string]func(capacity int) (IAlgorithm, error){
		AlgorithmLRU: func(capacity int) (IAlgorithm, error) {
			return NewLRUAlgorithm(capacity)
		},
		AlgorithmClock: func(capacity int) (IAlgorithm, error) {
			return NewClockAlgorithm(capacity)
		},
		AlgorithmLFU: func(capacity int) (IAlgorithm, error) {
			return NewLFUAlgorithm(capacity)
		},
		AlgorithmCAWOLFU: func(capacity int) (IAlgorithm, error) {
			return NewCAWOLFU(capacity)
		},
	}
}

// getDefaultPolicies returns the tracker form of the default algorithms.
// CAWOLFU moves a key to the front on every write and evicts from the
// back, which is the order of the least-recently-written policy.
func getDefaultPolicies() map[string]func() policy {
	return map[string]func() policy{
		AlgorithmLRU:     newLRUPolicy,
		AlgorithmClock:   newClockPolicy,
		AlgorithmLFU:     newLFUPolicy,
		AlgorithmCAWOLFU: newLRUPolicy,
	}
}

// NewAlgorithmRegistry creates a new algorithm registry.
func NewAlgorithmRegistry() *AlgorithmRegistry {
	return &AlgorithmRegistry{
		algorithms: getDefaultAlgorithms(),
		policies:   getDefaultPolicies(),
	}
}

// NewEmptyAlgorithmRegistry creates a new algorithm registry without default algorithms.
// This is useful for testing or when you want to register only specific algorithms.
func NewEmptyAlgorithmRegistry() *AlgorithmRegistry {
	return &AlgorithmRegistry{
		algorithms: make(map[string]func(capacity int) (IAlgorithm, error)),
		policies:   make(map[string]func() policy),
	}
}

// Register registers a new eviction algorithm with the given name. A
// name that is already taken, including the name of a default
// algorithm, is given to the new constructor.
func (r *AlgorithmRegistry) Register(name string, createFunc func(capacity int) (IAlgorithm, error)) {
	name = normalizeName(name)

	r.mu.Lock()
	defer r.mu.Unlock()

	r.algorithms[name] = createFunc
	delete(r.policies, name)
}

// RegisterMultiple registers a set of eviction algorithms.
func (r *AlgorithmRegistry) RegisterMultiple(algorithms map[string]func(capacity int) (IAlgorithm, error)) {
	for name, createFunc := range algorithms {
		r.Register(name, createFunc)
	}
}

// Names returns the registered algorithm names in alphabetical order.
func (r *AlgorithmRegistry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()

	return slices.Sorted(maps.Keys(r.algorithms))
}

// Has reports whether an algorithm is registered under name.
func (r *AlgorithmRegistry) Has(name string) bool {
	_, err := r.source(name)

	return err == nil
}

// NewAlgorithm creates a new eviction algorithm with the given capacity.
func (r *AlgorithmRegistry) NewAlgorithm(algorithmName string, capacity int) (IAlgorithm, error) {
	if normalizeName(algorithmName) == "" {
		return nil, ewrap.Wrap(sentinel.ErrParamCannotBeEmpty, "algorithmName")
	}

	if capacity < 0 {
		return nil, ewrap.Wrapf(sentinel.ErrInvalidCapacity, "capacity")
	}

	source, err := r.source(algorithmName)
	if err != nil {
		return nil, err
	}

	return source.build(capacity)
}

// NewTracker returns a Tracker that orders keys with the named algorithm
// of this registry. See the package-level NewTracker for the arguments.
func (r *AlgorithmRegistry) NewTracker(algorithm string, shardCount, capacity int) (*Tracker, error) {
	source, err := r.source(algorithm)
	if err != nil {
		return nil, err
	}

	return buildTracker(source, shardCount, capacity)
}

// source looks an algorithm up by name.
func (r *AlgorithmRegistry) source(algorithmName string) (algorithmSource, error) {
	name := normalizeName(algorithmName)
	if name == "" {
		return algorithmSource{}, ewrap.Wrap(sentinel.ErrParamCannotBeEmpty, "algorithmName")
	}

	r.mu.RLock()
	defer r.mu.RUnlock()

	build, ok := r.algorithms[name]
	if !ok {
		return algorithmSource{}, ewrap.Wrap(sentinel.ErrAlgorithmNotFound, algorithmName)
	}

	return algorithmSource{policy: r.policies[name], build: build}, nil
}

// newPolicy returns one instance of the algorithm for a tracker shard.
func (s algorithmSource) newPolicy(capacity int) (policy, error) {
	if s.policy != nil {
		return s.policy(), nil
	}

	return newAlgorithmPolicy(s.build, capacity)
}

// NewEvictionAlgorithm creates a new eviction algorithm with the given capacity.
// It uses a new registry instance with default algorithms for each call.
// If the capacity is negative, it returns an error.
// The algorithmName parameter is used to select the eviction algorithm from the default algorithms.
func NewEvictionAlgorithm(algorithmName string, capacity int) (IAlgorithm, error) {
	return NewAlgorithmRegistry().NewAlgorithm(algorithmName, capacity)
}

// normalizeName folds an algorithm name to the form names are stored in.
func normalizeName(name string) string {
	return strings.ToLower(strings.TrimSpace(name))
}
