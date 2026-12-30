package backend

import (
	"math"
	"sync/atomic"
	"time"

	"github.com/hyp3rd/sectools/pkg/converters"

	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// versionClock issues the versions that order writes and deletes across
// the cluster. It is a hybrid logical clock folded into a single uint64:
// every value is max(previous+1, wall-clock microseconds).
//
// That shape gives the three properties last-write-wins needs:
//
//   - Monotonic per node: two operations coordinated by the same node
//     never share a version, and a later one always carries a higher one.
//   - Monotonic across restarts: a node that comes back with an empty
//     clock starts from wall time, which is past anything it issued
//     before the restart (a plain counter restarts at 1 and loses every
//     comparison against data it wrote in its previous life).
//   - Causal across nodes: observe folds versions seen on other nodes
//     into the clock, so a write coordinated here after seeing a remote
//     version is ordered after it even when the local wall clock lags.
//
// Microsecond resolution keeps versions below 2^53 for the next two
// centuries, so they survive a round-trip through JSON numbers decoded
// as float64 without losing precision.
type versionClock struct {
	last atomic.Uint64
}

// next returns a version strictly greater than every version this clock
// has issued or observed.
func (c *versionClock) next() uint64 {
	wall := wallMicros()

	for {
		last := c.last.Load()
		if last == math.MaxUint64 { // saturated; cannot advance further
			return last
		}

		candidate := max(last+1, wall)
		if c.last.CompareAndSwap(last, candidate) {
			return candidate
		}
	}
}

// observe folds a version carried by another node's write (or by an item
// already in the store) into the clock, so the next locally coordinated
// operation is ordered after it.
func (c *versionClock) observe(version uint64) {
	for {
		last := c.last.Load()
		if version <= last || c.last.CompareAndSwap(last, version) {
			return
		}
	}
}

// latest returns the highest version this clock has issued or observed.
// Nothing the node holds or has written carries a higher one.
func (c *versionClock) latest() uint64 {
	return c.last.Load()
}

// wallMicros returns the wall clock in microseconds since the Unix epoch.
// A clock set before 1970 yields 0, which degrades the version clock to
// a pure logical counter rather than producing a wrapped value.
func wallMicros() uint64 {
	micros, err := converters.ToUint64(time.Now().UnixMicro())
	if err != nil {
		return 0
	}

	return micros
}

// writeStamp is the (version, origin) pair that totally orders the
// writes and deletes of one key.
type writeStamp struct {
	version uint64
	origin  string
}

// stampOf returns the write stamp carried by an item.
func stampOf(item *cache.Item) writeStamp {
	return writeStamp{version: item.Version, origin: item.Origin}
}

// supersedes reports whether s must replace other under last-write-wins:
// the higher version wins, and on equal versions the lexicographically
// lower origin wins. Equal stamps do not supersede each other, which is
// what makes re-delivering the same write a no-op.
func (s writeStamp) supersedes(other writeStamp) bool {
	if s.version != other.version {
		return s.version > other.version
	}

	return s.origin < other.origin
}
