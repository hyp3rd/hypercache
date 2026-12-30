package eviction

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// TestMain runs the allocation checks and then the tests.
//
// The checks cannot be tests: testing.AllocsPerRun counts the
// allocations of the whole process and refuses to run while parallel
// tests do, and every test of this package is parallel. Before the tests
// start nothing else allocates.
func TestMain(m *testing.M) {
	for _, check := range allocationChecks() {
		allocations := testing.AllocsPerRun(allocationRuns, check.write)
		if allocations != 0 {
			fmt.Fprintf(os.Stderr, "FAIL: %s allocates %.2f times per write, want none\n", check.name, allocations)
			os.Exit(1)
		}
	}

	m.Run()
}

// allocationRuns is the number of writes each allocation check averages
// over.
const allocationRuns = 2000

// allocationCheck names a write that must not allocate.
type allocationCheck struct {
	name  string
	write func()
}

// allocationChecks returns one check per policy for the write that
// dominates a cache in use, a write to a key that is held already, once
// on the policy alone and once through a tracker, and a check for
// recording a write in the sketch.
func allocationChecks() []allocationCheck {
	keys := numberedKeys(512)

	var checks []allocationCheck

	for _, tc := range policyCases() {
		checks = append(checks,
			allocationCheck{name: tc.name + ": a write to a held key", write: heldKeyWrites(tc.newPolicy(), keys)},
			allocationCheck{name: tc.name + ": Track of a held key", write: heldKeyTracks(tc.name, keys)},
		)
	}

	sketch := newTestSketch(len(keys))
	next := 0

	return append(checks, allocationCheck{
		name: "the frequency sketch: record",
		write: func() {
			sketch.record(keys[next%len(keys)])

			next++
		},
	})
}

// heldKeyWrites fills a policy with keys and returns a function that
// writes one of them again.
func heldKeyWrites(subject policy, keys []string) func() {
	var stamp uint64

	for _, key := range keys {
		stamp++

		subject.touch(key, stamp)
	}

	next := 0

	return func() {
		stamp++

		subject.touch(keys[next%len(keys)], stamp)

		next += 7
	}
}

// heldKeyTracks fills a tracker with keys and returns a function that
// records a write to one of them, the way a cache does.
func heldKeyTracks(algorithm string, keys []string) func() {
	tracker, err := NewTracker(algorithm, testShards, len(keys))
	if err != nil {
		panic(err)
	}

	now := time.Now()

	for _, key := range keys {
		track(tracker, key, now)
	}

	next := 0

	return func() {
		now = now.Add(time.Microsecond)

		track(tracker, keys[next%len(keys)], now)

		next += 7
	}
}
