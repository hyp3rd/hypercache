package stats

import (
	"maps"
	"sync"
	"sync/atomic"
)

// knownLimit bounds the size of the map every lookup reads. Registering a
// name copies that map, which is cheap for the tens of names a cache records
// and would not be for an unbounded number of them.
const knownLimit = 1024

// registry maps the names of the statistics of one kind to their state.
//
// Recording looks a name up on every call, so the lookup is a plain map read
// with no lock and no shared write: the map is replaced, never modified, when
// a name is registered. Names beyond knownLimit go to a concurrent map, which
// costs more to read but nothing extra to grow.
type registry[T any] struct {
	// build makes the state of a statistic that is recorded for the first
	// time.
	build func() *T
	// known is the map lookups read. A published map is never written to.
	known atomic.Pointer[map[string]*T]
	// mu lets one registration through at a time.
	mu sync.Mutex
	// overflow holds the names registered once known is full.
	overflow sync.Map
	// spilled tells lookups that overflow is worth a look.
	spilled atomic.Bool
}

// get returns the state of a statistic, creating it when the name is new.
func (r *registry[T]) get(name string) *T {
	if known := r.known.Load(); known != nil {
		if state, ok := (*known)[name]; ok {
			return state
		}
	}

	return r.getSlow(name)
}

// find returns the state of a statistic, or nil when nothing was recorded
// under the name. Reading a statistic must not create it: a name that is
// only ever read would otherwise stay registered for good.
func (r *registry[T]) find(name string) *T {
	if known := r.known.Load(); known != nil {
		if state, ok := (*known)[name]; ok {
			return state
		}
	}

	return r.findSpilled(name)
}

// each calls visit for every registered statistic, in no particular order.
func (r *registry[T]) each(visit func(name string, state *T)) {
	if known := r.known.Load(); known != nil {
		for name, state := range *known {
			visit(name, state)
		}
	}

	if !r.spilled.Load() {
		return
	}

	r.overflow.Range(func(key, value any) bool {
		name, isName := key.(string)
		state, isState := value.(*T)

		if isName && isState {
			visit(name, state)
		}

		return true
	})
}

// size returns the number of registered statistics.
func (r *registry[T]) size() int {
	count := 0

	r.each(func(string, *T) { count++ })

	return count
}

// findSpilled returns the state of a statistic registered after known filled
// up, or nil.
func (r *registry[T]) findSpilled(name string) *T {
	if !r.spilled.Load() {
		return nil
	}

	stored, ok := r.overflow.Load(name)
	if !ok {
		return nil
	}

	state, ok := stored.(*T)
	if !ok {
		return nil
	}

	return state
}

// getSlow returns the state of a statistic that is not in known, registering
// the name unless it is registered already.
func (r *registry[T]) getSlow(name string) *T {
	if state := r.findSpilled(name); state != nil {
		return state
	}

	r.mu.Lock()
	defer r.mu.Unlock()

	// Another goroutine may have registered the name while this one waited.
	if state := r.find(name); state != nil {
		return state
	}

	state := r.build()

	known := r.known.Load()
	if known != nil && len(*known) >= knownLimit {
		r.overflow.Store(name, state)
		r.spilled.Store(true)

		return state
	}

	var grown map[string]*T

	if known == nil {
		grown = map[string]*T{name: state}
	} else {
		grown = make(map[string]*T, len(*known)+1)
		maps.Copy(grown, *known)

		grown[name] = state
	}

	r.known.Store(&grown)

	return state
}
