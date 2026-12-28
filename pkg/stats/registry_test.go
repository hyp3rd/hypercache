package stats

import (
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// countingRegistry returns a registry together with the number of states it
// has built.
func countingRegistry[T any]() (*registry[T], *atomic.Int64) {
	var (
		built atomic.Int64
		names registry[T]
	)

	names.build = func() *T {
		built.Add(1)

		return new(T)
	}

	return &names, &built
}

func TestRegistry_GetCreatesOnceAndFindDoesNot(t *testing.T) {
	t.Parallel()

	names, built := countingRegistry[cells]()

	assert.Nil(t, names.find("hits"), "nothing is registered yet")
	assert.Zero(t, built.Load(), "looking a name up does not create it")
	assert.Zero(t, names.size())

	first := names.get("hits")

	require.NotNil(t, first)
	assert.Same(t, first, names.get("hits"))
	assert.Same(t, first, names.find("hits"))
	assert.Equal(t, int64(1), built.Load())
	assert.Equal(t, 1, names.size())

	other := names.get("misses")

	assert.NotSame(t, first, other)
	assert.Same(t, first, names.get("hits"), "registering another name leaves the first where it was")
	assert.Equal(t, int64(2), built.Load())
}

func TestRegistry_ConcurrentGetAgreesOnOneState(t *testing.T) {
	t.Parallel()

	const (
		callers = 16
		names   = 64
	)

	registered, built := countingRegistry[cells]()

	found := make([][]*cells, callers)

	var calling sync.WaitGroup

	for caller := range callers {
		calling.Go(func() {
			own := make([]*cells, names)
			for i := range own {
				own[i] = registered.get("stat-" + strconv.Itoa(i))
			}

			found[caller] = own
		})
	}

	calling.Wait()

	for caller := 1; caller < callers; caller++ {
		for i := range names {
			require.Same(t, found[0][i], found[caller][i], "name %d, caller %d", i, caller)
		}
	}

	assert.Equal(t, int64(names), built.Load(), "each name is built exactly once")
	assert.Equal(t, names, registered.size())
}

// TestRegistry_NamesBeyondTheLimitStayReachable registers more names than the
// lock-free map takes. The names beyond the limit must behave like the others.
// The states are single integers: what the registry holds does not matter
// here, and a thousand real statistics would be a lot of memory to keep.
func TestRegistry_NamesBeyondTheLimitStayReachable(t *testing.T) {
	t.Parallel()

	const total = knownLimit + 50

	registered, built := countingRegistry[int64]()

	states := make(map[string]*int64, total)

	for i := range total {
		name := "stat-" + strconv.Itoa(i)

		states[name] = registered.get(name)
	}

	require.True(t, registered.spilled.Load())
	require.Len(t, *registered.known.Load(), knownLimit)
	assert.Equal(t, int64(total), built.Load())
	assert.Equal(t, total, registered.size())

	for name, state := range states {
		require.Same(t, state, registered.get(name), name)
		require.Same(t, state, registered.find(name), name)
	}

	assert.Equal(t, int64(total), built.Load(), "reading the names back builds nothing")
	assert.Nil(t, registered.find("never-registered"))

	visited := make(map[string]*int64, total)

	registered.each(func(name string, state *int64) { visited[name] = state })

	assert.Equal(t, states, visited)
}
