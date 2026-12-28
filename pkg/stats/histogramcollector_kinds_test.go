package stats

import (
	"fmt"
	"math"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestHistogramStatsCollector_CounterMovesUpAndDown(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	c.Incr("requests", 5)
	c.Incr("requests", 7)
	c.Decr("requests", 2)

	got := statOf(t, c, "requests")

	assert.Equal(t, KindCounter, got.Kind)
	assert.Equal(t, int64(10), got.Value, "the value of a counter is what was added minus what was taken away")
	assert.Equal(t, int64(10), got.Sum)
	assert.Equal(t, 3, got.Count, "every Incr and Decr is one observation")
	assert.Equal(t, int64(-2), got.Min, "a decrement is an observation of the negated value")
	assert.Equal(t, int64(7), got.Max)
	assert.InDelta(t, 10.0/3, got.Mean, floatTolerance)

	// A counter keeps no sample window.
	assert.Nil(t, got.Values)
	assert.InDelta(t, 0, got.Median, floatTolerance)
	assert.InDelta(t, 0, got.Variance, floatTolerance)
}

func TestHistogramStatsCollector_CounterBelowZero(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	c.Decr("balance", 3)

	got := statOf(t, c, "balance")

	assert.Equal(t, int64(-3), got.Value)
	assert.Equal(t, 1, got.Count)
}

func TestHistogramStatsCollector_CounterAtTheLimits(t *testing.T) {
	t.Parallel()

	t.Run("decrement by the smallest int64", func(t *testing.T) {
		t.Parallel()

		c := NewHistogramStatsCollector()

		// The opposite of the smallest int64 does not exist as an int64; the
		// counter moves up by the largest one instead of down.
		c.Decr("edge", math.MinInt64)

		got := statOf(t, c, "edge")

		assert.Equal(t, int64(math.MaxInt64), got.Value)
		assert.Equal(t, int64(math.MaxInt64), got.Max)
	})

	t.Run("total beyond the int64 range", func(t *testing.T) {
		t.Parallel()

		c := NewHistogramStatsCollector()

		c.Incr("edge", math.MaxInt64)
		c.Incr("edge", math.MaxInt64)

		got := statOf(t, c, "edge")

		assert.Equal(t, int64(math.MaxInt64), got.Value, "the total stays at the ceiling instead of turning negative")

		// Taking the same amount away brings the total back to zero: the
		// counter kept its exact value while it was out of range.
		c.Decr("edge", math.MaxInt64)
		c.Decr("edge", math.MaxInt64)

		assert.Equal(t, int64(0), statOf(t, c, "edge").Value)
	})
}

func TestHistogramStatsCollector_GaugeHoldsTheLastValue(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	for _, level := range []int64{1000, 10, 500, 7} {
		c.Gauge("item_count", level)
	}

	got := statOf(t, c, "item_count")

	assert.Equal(t, KindGauge, got.Kind)
	assert.Equal(t, int64(7), got.Value, "the value of a gauge is the value it was last set to")
	assert.Equal(t, 4, got.Count)
	assert.Equal(t, int64(7), got.Min)
	assert.Equal(t, int64(1000), got.Max)
	assert.Equal(t, int64(1517), got.Sum)
	assert.InDelta(t, 379.25, got.Mean, floatTolerance)

	// A gauge keeps no sample window.
	assert.Nil(t, got.Values)
	assert.InDelta(t, 0, got.Median, floatTolerance)
	assert.InDelta(t, 0, got.Variance, floatTolerance)

	c.Gauge("item_count", 0)

	assert.Equal(t, int64(0), statOf(t, c, "item_count").Value, "a gauge can be set back to zero")
}

func TestHistogramStatsCollector_TimingAndHistogramKeepSamples(t *testing.T) {
	t.Parallel()

	tests := []struct {
		kind   Kind
		record func(c *HistogramStatsCollector, value int64)
	}{
		{kind: KindTiming, record: func(c *HistogramStatsCollector, value int64) { c.Timing("samples", value) }},
		{kind: KindHistogram, record: func(c *HistogramStatsCollector, value int64) { c.Histogram("samples", value) }},
	}

	for _, tc := range tests {
		t.Run(string(tc.kind), func(t *testing.T) {
			t.Parallel()

			c := NewHistogramStatsCollector()

			for _, value := range []int64{30, 10, 20} {
				tc.record(c, value)
			}

			got := statOf(t, c, "samples")

			assert.Equal(t, tc.kind, got.Kind)
			assert.Equal(t, int64(20), got.Value, "the value is the most recent sample")
			assert.Equal(t, []int64{10, 20, 30}, got.Values, "the window is reported in ascending order")
			assert.Equal(t, 3, got.Count)
			assert.Equal(t, int64(60), got.Sum)
			assert.Equal(t, int64(10), got.Min)
			assert.Equal(t, int64(30), got.Max)
			assert.InDelta(t, 20, got.Mean, floatTolerance)
			assert.InDelta(t, 20, got.Median, floatTolerance)
			assert.InDelta(t, 200.0/3, got.Variance, floatTolerance)
		})
	}
}

// TestHistogramStatsCollector_WindowHoldsTheMostRecentSamples records more
// samples than the window holds, one at a time, and expects exactly the last
// ones to be left. The capacities cover a window of sixteen stripes, of four,
// of one sample per stripe, and a capacity no power of two divides.
func TestHistogramStatsCollector_WindowHoldsTheMostRecentSamples(t *testing.T) {
	t.Parallel()

	tests := []struct {
		capacity int
		recorded int64
	}{
		{capacity: 4096, recorded: 10_000},
		{capacity: 100, recorded: 250},
		{capacity: 8, recorded: 100},
		{capacity: 7, recorded: 20},
		{capacity: 1, recorded: 5},
		{capacity: 64, recorded: 64},
		{capacity: 64, recorded: 10},
	}

	for _, tc := range tests {
		name := "capacity " + strconv.Itoa(tc.capacity) + ", " + strconv.FormatInt(tc.recorded, 10) + " samples"

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			c := NewHistogramStatsCollectorWithCapacity(tc.capacity)

			for value := int64(1); value <= tc.recorded; value++ {
				c.Timing("duration", value)
			}

			got := statOf(t, c, "duration")

			oldest := max(tc.recorded-int64(tc.capacity), 0) + 1

			assert.Equal(t, sequence(oldest, tc.recorded), got.Values)
			assert.Equal(t, tc.recorded, got.Value)
			assert.Equal(t, int64(1), got.Min, "the minimum covers every sample, not only the window")
			assert.Equal(t, tc.recorded, got.Max)
		})
	}
}

// TestHistogramStatsCollector_CapacityDefaults checks that a capacity that is
// not a number of samples selects the default one.
func TestHistogramStatsCollector_CapacityDefaults(t *testing.T) {
	t.Parallel()

	for _, capacity := range []int{0, -1, math.MinInt} {
		t.Run(strconv.Itoa(capacity), func(t *testing.T) {
			t.Parallel()

			c := NewHistogramStatsCollectorWithCapacity(capacity)

			for value := int64(1); value <= DefaultSampleCapacity+10; value++ {
				c.Histogram("samples", value)
			}

			got := statOf(t, c, "samples")

			assert.Len(t, got.Values, DefaultSampleCapacity)
			assert.Equal(t, int64(11), got.Values[0], "the window holds the most recent samples")
		})
	}
}

// TestHistogramStatsCollector_KindsDoNotShareState records one name through
// every kind. Each kind has to keep its own statistic, and each recording
// method has to do what it does for a name of its own.
func TestHistogramStatsCollector_KindsDoNotShareState(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	c.Incr("shared", 3)
	c.Incr("shared", 4)
	c.Gauge("shared", 50)
	c.Gauge("shared", 40)
	c.Timing("shared", 100)
	c.Timing("shared", 300)
	c.Histogram("shared", 9)

	all := c.GetStats()
	require.Len(t, all, 4)

	counter := statOf(t, c, "shared")
	assert.Equal(t, KindCounter, counter.Kind, "the counter keeps the plain name")
	assert.Equal(t, int64(7), counter.Value)
	assert.Equal(t, 2, counter.Count)

	gauge := statOf(t, c, "shared:gauge")
	assert.Equal(t, KindGauge, gauge.Kind)
	assert.Equal(t, int64(40), gauge.Value)
	assert.Equal(t, 2, gauge.Count)

	timing := statOf(t, c, "shared:timing")
	assert.Equal(t, KindTiming, timing.Kind)
	assert.Equal(t, []int64{100, 300}, timing.Values)

	histogram := statOf(t, c, "shared:histogram")
	assert.Equal(t, KindHistogram, histogram.Kind)
	assert.Equal(t, []int64{9}, histogram.Values)

	// The readers by name follow the same order of kinds.
	assert.InDelta(t, 3.5, c.Mean("shared"), floatTolerance, "the mean of the counter's observations")
	assert.InDelta(t, 200, c.Median("shared"), floatTolerance, "the median of the timing's window")
	assert.InDelta(t, 300, c.Percentile("shared", 1), floatTolerance)
}

func TestHistogramStatsCollector_PlainNameGoesToTheFirstKindPresent(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	c.Gauge("level", 5)
	c.Histogram("level", 11)

	assert.Equal(t, KindGauge, statOf(t, c, "level").Kind)
	assert.Equal(t, KindHistogram, statOf(t, c, "level:histogram").Kind)
	assert.InDelta(t, 5, c.Mean("level"), floatTolerance)
	assert.InDelta(t, 11, c.Median("level"), floatTolerance)
}

// TestHistogramStatsCollector_SuffixedKeyDoesNotHideAStatistic covers a
// statistic that is literally named like the key another one falls back to.
func TestHistogramStatsCollector_SuffixedKeyDoesNotHideAStatistic(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	c.Incr("x", 1)
	c.Incr("x:gauge", 2)
	c.Gauge("x", 3)

	all := c.GetStats()
	require.Len(t, all, 3, "every statistic is reported")

	assert.Equal(t, int64(1), statOf(t, c, "x").Value)
	assert.Equal(t, int64(2), statOf(t, c, "x:gauge").Value)
	assert.Equal(t, int64(3), statOf(t, c, "x:gauge:gauge").Value)
}

// TestHistogramStatsCollector_KeysDoNotDependOnOrder covers a statistic whose
// own name is the key another one falls back to. A statistic keeps its own
// name whenever no kind before it has it, and the keys are the same every
// time: a reader that looks a key up must not find another statistic there on
// the next call.
func TestHistogramStatsCollector_KeysDoNotDependOnOrder(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	c.Incr("a", 3)
	c.Gauge("a", 2)
	c.Gauge("a:gauge", 1)
	c.Gauge("b:gauge", 4)
	c.Incr("b", 5)
	c.Gauge("b", 6)
	c.Timing("b", 7)

	want := map[string]int64{
		"a":             3,
		"a:gauge":       1,
		"a:gauge:gauge": 2,
		"b":             5,
		"b:gauge":       4,
		"b:gauge:gauge": 6,
		"b:timing":      7,
	}

	// The order in which a map is walked changes from one call to the next.
	for range 64 {
		got := make(map[string]int64)
		for key, snapshot := range c.GetStats() {
			got[key] = snapshot.Value
		}

		require.Equal(t, want, got)
	}
}

// TestHistogramStatsCollector_ReadingDoesNotCreateStatistics reads names that
// were never recorded. A read must leave nothing behind: a caller that asks
// for many unknown names would otherwise make the collector grow.
func TestHistogramStatsCollector_ReadingDoesNotCreateStatistics(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()

	for i := range 1000 {
		name := Name("unknown-" + strconv.Itoa(i))

		assert.InDelta(t, 0, c.Mean(name), floatTolerance)
		assert.InDelta(t, 0, c.Median(name), floatTolerance)
		assert.InDelta(t, 0, c.Percentile(name, 0.99), floatTolerance)
	}

	assert.Empty(t, c.GetStats())
	assert.Zero(t, c.counters.size()+c.gauges.size()+c.timings.size()+c.histograms.size())
}

func TestHistogramStatsCollector_PercentileOfNotANumber(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()
	c.Histogram("samples", 1)

	assert.True(t, math.IsNaN(c.Percentile("samples", math.NaN())))
	assert.InDelta(t, 0, c.Percentile("never_recorded", math.NaN()), floatTolerance)
}

// TestHistogramStatsCollector_CounterIsExactUnderContention moves one counter
// up and down from many goroutines. The total, the number of observations and
// the extremes all have to come out exact.
func TestHistogramStatsCollector_CounterIsExactUnderContention(t *testing.T) {
	t.Parallel()

	const (
		recorders   = 16
		perRecorder = 20_000
	)

	c := NewHistogramStatsCollector()

	var recording sync.WaitGroup

	for range recorders {
		recording.Go(func() {
			for i := range perRecorder {
				// Two up, one down: the counter gains one per round.
				c.Incr("total", 2)
				c.Decr("total", 1)

				if i == 0 {
					c.Incr("total", 100)
					c.Decr("total", 100)
				}
			}
		})
	}

	recording.Wait()

	got := statOf(t, c, "total")

	assert.Equal(t, int64(recorders*perRecorder), got.Value)
	assert.Equal(t, recorders*(2*perRecorder+2), got.Count)
	assert.Equal(t, int64(-100), got.Min)
	assert.Equal(t, int64(100), got.Max)
}

// TestHistogramStatsCollector_GaugeSnapshotsAreConsistent sets one gauge from
// many goroutines while snapshots are taken. The value of a snapshot must be
// one of the values the same snapshot accounts for.
func TestHistogramStatsCollector_GaugeSnapshotsAreConsistent(t *testing.T) {
	t.Parallel()

	const (
		setters   = 8
		perSetter = 20_000
		lowest    = 1000
	)

	c := NewHistogramStatsCollector()

	watching := startWatching(func() string {
		snapshot, ok := c.GetStats()["level"]
		if !ok || gaugeSnapshotHolds(snapshot, lowest) {
			return ""
		}

		return fmt.Sprintf("value=%d count=%d min=%d max=%d", snapshot.Value, snapshot.Count, snapshot.Min, snapshot.Max)
	})

	var setting sync.WaitGroup

	for setter := range setters {
		setting.Go(func() {
			for i := range perSetter {
				// Every setter starts high and comes down, so that the
				// extremes keep moving while snapshots are taken.
				c.Gauge("level", int64(lowest+setter*perSetter+perSetter-i))
			}
		})
	}

	setting.Wait()

	require.Empty(t, watching.stop(), "inconsistent snapshot of a gauge")

	assert.Equal(t, setters*perSetter, statOf(t, c, "level").Count)
}

// gaugeSnapshotHolds reports whether the value of a gauge snapshot is one the
// snapshot itself accounts for: a value that was set, between its extremes.
func gaugeSnapshotHolds(snapshot *Stat, lowest int64) bool {
	if snapshot.Count == 0 || snapshot.Value < lowest {
		return false
	}

	return snapshot.Min <= snapshot.Value && snapshot.Value <= snapshot.Max
}
