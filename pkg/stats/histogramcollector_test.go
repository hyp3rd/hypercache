package stats

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/hyp3rd/hypercache/internal/constants"
)

func TestHistogramStatsCollector_BasicAggregates(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	c.Incr(constants.StatIncr, 10)
	c.Incr(constants.StatIncr, 20)
	c.Incr(constants.StatIncr, 30)

	if got := c.Mean(constants.StatIncr); got != 20 {
		t.Errorf("Mean = %v, want 20", got)
	}

	allStats := c.GetStats()

	stat, ok := allStats[constants.StatIncr.String()]
	if !ok {
		t.Fatalf("missing stat key")
	}

	if stat.Min != 10 {
		t.Errorf("Min = %d, want 10", stat.Min)
	}

	if stat.Max != 30 {
		t.Errorf("Max = %d, want 30", stat.Max)
	}

	if stat.Sum != 60 {
		t.Errorf("Sum = %d, want 60", stat.Sum)
	}

	if stat.Count != 3 {
		t.Errorf("Count = %d, want 3", stat.Count)
	}

	if stat.Mean != 20 {
		t.Errorf("Mean = %v, want 20", stat.Mean)
	}
}

// TestHistogramStatsCollector_DecrStoresNegative checks that a decrement is an
// observation of the negated value: it lowers the sum and counts as the
// smallest observation.
func TestHistogramStatsCollector_DecrStoresNegative(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	c.Incr(constants.StatIncr, 5)
	c.Decr(constants.StatIncr, 2)

	stat := c.GetStats()[constants.StatIncr.String()]
	if stat.Sum != 3 {
		t.Errorf("Sum = %d, want 3", stat.Sum)
	}

	if stat.Min != -2 {
		t.Errorf("Min = %d, want -2", stat.Min)
	}

	if stat.Max != 5 {
		t.Errorf("Max = %d, want 5", stat.Max)
	}
}

func TestHistogramStatsCollector_Median(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	for _, v := range []int64{3, 1, 4, 1, 5, 9, 2, 6} {
		c.Histogram(constants.StatHistogram, v)
	}

	// sorted: 1,1,2,3,4,5,6,9 -> median = (3+4)/2 = 3.5
	if got := c.Median(constants.StatHistogram); got != 3.5 {
		t.Errorf("Median = %v, want 3.5", got)
	}

	c.Histogram(constants.StatHistogram, 7)

	// sorted (9 elems): 1,1,2,3,4,5,6,7,9 -> median = 4
	if got := c.Median(constants.StatHistogram); got != 4 {
		t.Errorf("Median (odd n) = %v, want 4", got)
	}
}

func TestHistogramStatsCollector_EmptyStat(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	// querying an unrecorded stat must return zero values, not panic
	if got := c.Mean(constants.StatIncr); got != 0 {
		t.Errorf("Mean(empty) = %v, want 0", got)
	}

	if got := c.Median(constants.StatIncr); got != 0 {
		t.Errorf("Median(empty) = %v, want 0", got)
	}

	if got := c.Percentile(constants.StatIncr, 0.5); got != 0 {
		t.Errorf("Percentile(empty) = %v, want 0", got)
	}

	if len(c.GetStats()) != 0 {
		t.Errorf("GetStats(empty) returned non-empty result")
	}
}

func TestHistogramStatsCollector_BoundedSamples(t *testing.T) {
	t.Parallel()

	const windowCap = 8

	c := NewHistogramStatsCollectorWithCapacity(windowCap)

	// Write more than windowCap samples; sample buffer must stay at windowCap.
	for i := range int64(100) {
		c.Histogram(constants.StatHistogram, i)
	}

	stat := c.GetStats()[constants.StatHistogram.String()]

	assert.NotNil(t, stat, "missing stat")

	if stat.Count != 100 {
		t.Errorf("lifetime Count = %d, want 100", stat.Count)
	}

	if got := len(stat.Values); got != windowCap {
		t.Errorf("len(Values) = %d, want %d (bounded)", got, windowCap)
	}

	// Min/Max must still reflect the lifetime range, not just the window.
	if stat.Min != 0 {
		t.Errorf("lifetime Min = %d, want 0", stat.Min)
	}

	if stat.Max != 99 {
		t.Errorf("lifetime Max = %d, want 99", stat.Max)
	}
}

// TestHistogramStatsCollector_ConcurrentRecord runs recorders next to a reader
// of GetStats, Mean and Percentile. It is there for the race detector, and
// checks that no recording is lost.
func TestHistogramStatsCollector_ConcurrentRecord(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	const writers = 8

	const perWriter = 5_000

	var writersWG sync.WaitGroup

	for w := range writers {
		writersWG.Go(func() {
			for i := range perWriter {
				c.Incr(constants.StatIncr, int64(w*perWriter+i))
			}
		})
	}

	// Reader runs until writers finish; signaled via stop channel.
	stop := make(chan struct{})

	var readerWG sync.WaitGroup

	readerWG.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				_ = c.GetStats()
				_ = c.Mean(constants.StatIncr)
				_ = c.Percentile(constants.StatIncr, 0.99)
			}
		}
	})

	writersWG.Wait()
	close(stop)
	readerWG.Wait()

	stat := c.GetStats()[constants.StatIncr.String()]

	assert.NotNil(t, stat, "missing stat after concurrent recording")

	wantCount := int64(writers * perWriter)
	if int64(stat.Count) != wantCount {
		t.Errorf("Count = %d, want %d", stat.Count, wantCount)
	}
}

// TestHistogramStatsCollector_GetStatsSnapshotIsolated ensures the samples
// GetStats returns are a copy: a caller that changes them must not change
// what the collector holds.
func TestHistogramStatsCollector_GetStatsSnapshotIsolated(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	for i := range int64(32) {
		c.Histogram(constants.StatHistogram, i)
	}

	first := c.GetStats()[constants.StatHistogram.String()]
	firstValues := append([]int64(nil), first.Values...)

	// mutate the returned slice; the next snapshot must be unaffected.
	for i := range first.Values {
		first.Values[i] = -999
	}

	second := c.GetStats()[constants.StatHistogram.String()]
	for i, v := range second.Values {
		if v != firstValues[i] {
			t.Errorf("GetStats returned shared slice: idx %d = %d, want %d", i, v, firstValues[i])

			break
		}
	}
}

// TestHistogramStatsCollector_NoMemoryLeak verifies the bounded sample window
// keeps memory usage flat under sustained recording.
//
//nolint:nolintlint,revive
func TestHistogramStatsCollector_NoMemoryLeak(t *testing.T) {
	t.Parallel()

	if testing.Short() {
		t.Skip("skipping memory soak in short mode")
	}

	const (
		windowCap = 1024
		extra     = 1_000_000
		// slack allows for what the runtime and the garbage collector keep
		// for themselves.
		slack = 1 << 20
		// readings is how often the heap is measured before the test gives
		// up on seeing it settle.
		readings = 20
	)

	c := NewHistogramStatsCollectorWithCapacity(windowCap)

	// Fill the window, so that what follows only overwrites it.
	for i := range windowCap {
		c.Histogram(constants.StatHistogram, int64(i))
	}

	// A collection first, so that the reading holds what is alive and not
	// what filling the window left behind.
	runtime.GC()

	var before runtime.MemStats

	runtime.ReadMemStats(&before)

	for i := range extra {
		c.Histogram(constants.StatHistogram, int64(i))
	}

	// Other tests run at the same time and allocate too, so one reading can
	// be high for reasons that have nothing to do with the collector. What
	// they hold comes and goes; a leak stays, and shows in every reading.
	var after runtime.MemStats

	settled := false

	for range readings {
		runtime.GC()
		runtime.ReadMemStats(&after)

		if after.HeapAlloc <= before.HeapAlloc+slack {
			settled = true

			break
		}
	}

	if !settled {
		t.Errorf(
			"heap went from %d to %d bytes during steady-state recording (want at most %d more)",
			before.HeapAlloc, after.HeapAlloc, slack,
		)
	}

	// And lifetime count is still exact.
	stat := c.GetStats()[constants.StatHistogram.String()]
	want := int64(windowCap + extra)

	if int64(stat.Count) != want {
		t.Errorf("Count = %d, want %d", stat.Count, want)
	}
}

// TestHistogramStatsCollector_ExtremesUnderContention records distinct values
// from many goroutines and checks that the smallest and the largest of them
// are the extremes reported.
func TestHistogramStatsCollector_ExtremesUnderContention(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	var wg sync.WaitGroup

	const goroutines = 16

	const perGoroutine = 1000

	var seen atomic.Int64

	for g := range goroutines {
		wg.Go(func() {
			for i := range perGoroutine {
				value := int64(g*perGoroutine + i)
				c.Incr(constants.StatIncr, value)
				seen.Add(1)
			}
		})
	}

	wg.Wait()

	stat := c.GetStats()[constants.StatIncr.String()]

	assert.NotNil(t, stat, "missing stat")

	if stat.Min != 0 {
		t.Errorf("Min = %d, want 0", stat.Min)
	}

	if stat.Max != int64(goroutines*perGoroutine-1) {
		t.Errorf("Max = %d, want %d", stat.Max, goroutines*perGoroutine-1)
	}

	if int64(stat.Count) != seen.Load() {
		t.Errorf("Count = %d, want %d", stat.Count, seen.Load())
	}
}
