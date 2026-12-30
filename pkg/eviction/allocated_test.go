package eviction

import (
	"math"
	"runtime"
	"testing"
)

// measuredRuns is how often allocatedBy runs what it measures.
const measuredRuns = 5

// allocatedBy returns the bytes build allocates, as the least the process
// allocated during one of several runs of it.
//
// The counter is the process's: the tests that run alongside add to it,
// and one of them building something large within the few microseconds
// of a run makes that run read tens of megabytes too high. What they add
// differs from run to run and is never negative; what build allocates is
// there every time. So the lowest reading is the closest to build alone.
func allocatedBy(build func()) uint64 {
	least := uint64(math.MaxUint64)

	for range measuredRuns {
		var before, after runtime.MemStats

		runtime.ReadMemStats(&before)

		build()

		runtime.ReadMemStats(&after)

		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}

	return least
}

// What a constructor allocates is read from a counter of the whole
// process, and tests that run alongside add to it. What they add comes
// and goes; what the constructor allocates is there every time. A burst
// beside some of the runs must not count against the constructor.
func TestAllocatedBy_IsNotFooledByWhatRunsAlongside(t *testing.T) {
	t.Parallel()

	const (
		burst  = 96 << 20
		budget = 32 << 20
	)

	runs := 0

	allocated := allocatedBy(func() {
		runs++
		if runs > 2 {
			return
		}

		// Another goroutine allocates while this run is measured.
		done := make(chan []byte)

		go func() { done <- make([]byte, burst) }()

		runtime.KeepAlive(<-done)
	})

	if allocated > budget {
		t.Fatalf("%d bytes allocated beside two of the runs were counted: %d bytes, want at most %d", burst, allocated, budget)
	}
}

// What the build itself allocates is there in every run, and is reported.
func TestAllocatedBy_ReportsWhatTheBuildAllocates(t *testing.T) {
	t.Parallel()

	// Small enough not to be taken for a reservation by the tests that
	// measure alongside.
	const size = 4 << 20

	var kept []byte

	allocated := allocatedBy(func() { kept = make([]byte, size) })

	runtime.KeepAlive(kept)

	if allocated < size {
		t.Fatalf("a build that allocates %d bytes was measured at %d", size, allocated)
	}
}
