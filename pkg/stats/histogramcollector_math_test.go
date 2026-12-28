package stats

import (
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache/internal/constants"
)

func TestHistogramStatsCollector_VarianceDescribesTheWindow(t *testing.T) {
	t.Parallel()

	const window = 100

	t.Run("constant window after a different past", func(t *testing.T) {
		t.Parallel()

		c := NewHistogramStatsCollectorWithCapacity(window)

		for range window {
			c.Histogram(constants.StatHistogram, 0)
		}

		for range window {
			c.Histogram(constants.StatHistogram, 100)
		}

		got := statOf(t, c, constants.StatHistogram.String())

		// The window holds one hundred samples of 100: they do not vary,
		// whatever was recorded before them.
		assert.Len(t, got.Values, window)
		assert.InDelta(t, 0, got.Variance, floatTolerance)
		assert.InDelta(t, 100, got.Median, floatTolerance)
		// The mean spans the whole life of the statistic.
		assert.InDelta(t, 50, got.Mean, floatTolerance)
	})

	t.Run("steady state after a slow start", func(t *testing.T) {
		t.Parallel()

		c := NewHistogramStatsCollectorWithCapacity(window)

		for range window {
			c.Histogram(constants.StatHistogram, 1_000_000)
		}

		// The window is the last hundred samples: one of the slow start is
		// left in it, followed by 99 samples cycling through 100, 101, 102.
		samples := make([]int64, window)

		samples[0] = 1_000_000

		for i := range int64(window - 1) {
			c.Histogram(constants.StatHistogram, 100+i%3)

			samples[i+1] = 100 + i%3
		}

		got := statOf(t, c, constants.StatHistogram.String())

		assert.InEpsilon(t, populationVariance(samples), got.Variance, floatTolerance)
	})

	t.Run("known small input", func(t *testing.T) {
		t.Parallel()

		c := NewHistogramStatsCollector()
		recordSamples(c, 2, 4, 4, 4, 5, 5, 7, 9)

		got := statOf(t, c, constants.StatHistogram.String())

		// Mean 5, squared distances 9+1+1+1+0+0+4+16 = 32, over 8 samples.
		assert.InDelta(t, 4, got.Variance, floatTolerance)
		assert.InDelta(t, 5, got.Mean, floatTolerance)
	})
}

// populationVariance is the textbook definition, computed in float64. It is
// only good for the small values of these tests.
func populationVariance(samples []int64) float64 {
	var sum float64

	for _, sample := range samples {
		sum += float64(sample)
	}

	mean := sum / float64(len(samples))

	var squares float64

	for _, sample := range samples {
		distance := float64(sample) - mean

		squares += distance * distance
	}

	return squares / float64(len(samples))
}

func TestHistogramStatsCollector_PercentileIsNearestRank(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		samples    []int64
		percentile float64
		want       float64
	}{
		{name: "hundred samples, p0 is the minimum", samples: sequence(1, 100), percentile: 0, want: 1},
		{name: "hundred samples, p1", samples: sequence(1, 100), percentile: 0.01, want: 1},
		{name: "hundred samples, p50", samples: sequence(1, 100), percentile: 0.5, want: 50},
		{name: "hundred samples, p90", samples: sequence(1, 100), percentile: 0.9, want: 90},
		{name: "hundred samples, p99", samples: sequence(1, 100), percentile: 0.99, want: 99},
		{name: "hundred samples, p100 is the maximum", samples: sequence(1, 100), percentile: 1, want: 100},
		{name: "four samples, p25", samples: sequence(1, 4), percentile: 0.25, want: 1},
		{name: "four samples, p50", samples: sequence(1, 4), percentile: 0.5, want: 2},
		{name: "four samples, p75", samples: sequence(1, 4), percentile: 0.75, want: 3},
		{name: "four samples, just above p75", samples: sequence(1, 4), percentile: 0.76, want: 4},
		{name: "ten samples, p99 is the maximum", samples: sequence(1, 10), percentile: 0.99, want: 10},
		{name: "below the range clamps to the minimum", samples: sequence(1, 10), percentile: -3, want: 1},
		{name: "above the range clamps to the maximum", samples: sequence(1, 10), percentile: 7, want: 10},
		// 0.07*100 is 7.000000000000001 in float64: the rank must still be 7.
		{name: "product that rounds above an integer", samples: sequence(1, 100), percentile: 0.07, want: 7},
		{name: "unordered input", samples: []int64{9, 1, 8, 2, 7, 3, 6, 4, 5, 10}, percentile: 0.3, want: 3},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c := NewHistogramStatsCollector()
			recordSamples(c, tc.samples...)

			assert.InDelta(t, tc.want, c.Percentile(constants.StatHistogram, tc.percentile), floatTolerance)
		})
	}
}

func TestHistogramStatsCollector_MedianOfLargeValues(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		samples []int64
		want    float64
	}{
		{
			name:    "two samples next to the int64 ceiling",
			samples: []int64{math.MaxInt64 - 1, math.MaxInt64 - 3},
			want:    float64(math.MaxInt64 - 2),
		},
		{
			name:    "two samples next to the int64 floor",
			samples: []int64{math.MinInt64 + 1, math.MinInt64 + 3},
			want:    float64(math.MinInt64 + 2),
		},
		{
			name:    "the whole int64 range",
			samples: []int64{math.MinInt64, math.MaxInt64},
			want:    -0.5,
		},
		{
			name:    "four large samples",
			samples: []int64{math.MaxInt64, math.MaxInt64 - 10, math.MaxInt64 - 20, math.MaxInt64 - 30},
			want:    float64(math.MaxInt64 - 15),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			c := NewHistogramStatsCollector()
			recordSamples(c, tc.samples...)

			// float64 cannot tell neighbouring values of this size apart; the
			// tolerance is one part in 2^52 of the expected value, and at
			// least one for the case that expects a value near zero.
			tolerance := math.Max(1, math.Abs(tc.want)/(1<<52))

			assert.InDelta(t, tc.want, c.Median(constants.StatHistogram), tolerance)
		})
	}
}

func TestHistogramStatsCollector_SumDoesNotWrapAround(t *testing.T) {
	t.Parallel()

	t.Run("past the ceiling", func(t *testing.T) {
		t.Parallel()

		c := NewHistogramStatsCollector()
		recordSamples(c, math.MaxInt64, math.MaxInt64, math.MaxInt64)

		got := statOf(t, c, constants.StatHistogram.String())

		assert.Equal(t, int64(math.MaxInt64), got.Sum, "the sum stays at the ceiling instead of turning negative")
		assert.InEpsilon(t, float64(math.MaxInt64), got.Mean, floatTolerance, "the mean comes from the exact sum")
		assert.Equal(t, 3, got.Count)
	})

	t.Run("past the floor", func(t *testing.T) {
		t.Parallel()

		c := NewHistogramStatsCollector()
		recordSamples(c, math.MinInt64, math.MinInt64)

		got := statOf(t, c, constants.StatHistogram.String())

		assert.Equal(t, int64(math.MinInt64), got.Sum)
		assert.InEpsilon(t, float64(math.MinInt64), got.Mean, floatTolerance)
	})

	t.Run("back inside the range", func(t *testing.T) {
		t.Parallel()

		c := NewHistogramStatsCollector()
		recordSamples(c, math.MaxInt64, math.MaxInt64, math.MinInt64, math.MinInt64)

		got := statOf(t, c, constants.StatHistogram.String())

		// 2*(2^63-1) - 2*2^63 is -2: the sum left the range on the way and
		// has to come back exact.
		assert.Equal(t, int64(-2), got.Sum)
		assert.InDelta(t, -0.5, got.Mean, floatTolerance)
	})
}

func TestHistogramStatsCollector_SingleSample(t *testing.T) {
	t.Parallel()

	c := NewHistogramStatsCollector()
	c.Histogram(constants.StatHistogram, 42)

	got := statOf(t, c, constants.StatHistogram.String())

	assert.Equal(t, 1, got.Count)
	assert.Equal(t, int64(42), got.Sum)
	assert.Equal(t, int64(42), got.Min)
	assert.Equal(t, int64(42), got.Max)
	assert.Equal(t, []int64{42}, got.Values)
	assert.InDelta(t, 42, got.Mean, floatTolerance)
	assert.InDelta(t, 42, got.Median, floatTolerance)
	assert.InDelta(t, 0, got.Variance, floatTolerance)

	for _, percentile := range []float64{0, 0.01, 0.5, 0.99, 1} {
		assert.InDelta(t, 42, c.Percentile(constants.StatHistogram, percentile), floatTolerance)
	}

	assert.InDelta(t, 42, c.Mean(constants.StatHistogram), floatTolerance)
	assert.InDelta(t, 42, c.Median(constants.StatHistogram), floatTolerance)
}

// TestHistogramStatsCollector_KeepsEverySampleUnderContention records exactly
// as many samples as the window holds, from many goroutines released at the
// same moment. Every one of them has to be in the window afterwards. The
// rounds are short and many, so that the recorders meet again and again
// without the test holding much memory.
func TestHistogramStatsCollector_KeepsEverySampleUnderContention(t *testing.T) {
	t.Parallel()

	const (
		rounds      = 64
		recorders   = 16
		perRecorder = 256
		total       = recorders * perRecorder
	)

	// Every recorded value is distinct, so the window in ascending order has
	// to be exactly 0..total-1.
	want := sequence(0, total-1)

	for round := range rounds {
		c := NewHistogramStatsCollectorWithCapacity(total)
		start := make(chan struct{})

		var recording sync.WaitGroup

		for recorder := range recorders {
			recording.Go(func() {
				<-start

				for i := range perRecorder {
					c.Timing(constants.StatTiming, int64(recorder*perRecorder+i))
				}
			})
		}

		close(start)
		recording.Wait()

		got := statOf(t, c, constants.StatTiming.String())

		require.Equal(t, total, got.Count, "round %d", round)

		// Not require.Len or require.Equal: on failure they would print the
		// whole window.
		if len(got.Values) != total {
			t.Fatalf("round %d: the window holds %d of the %d recorded samples: the others were dropped", round, len(got.Values), total)
		}

		if !slices.Equal(got.Values, want) {
			t.Fatalf("round %d: the window does not hold exactly the recorded samples", round)
		}
	}
}

// TestHistogramStatsCollector_SnapshotsAreConsistent takes snapshots while
// samples are recorded. Every sample is 5, so every snapshot has to say so:
// a snapshot that counts a sample without its value, or the other way round,
// reports another mean.
func TestHistogramStatsCollector_SnapshotsAreConsistent(t *testing.T) {
	t.Parallel()

	const (
		recorders   = 4
		perRecorder = 100_000
		sample      = 5
	)

	c := NewHistogramStatsCollector()

	watching := startWatching(func() string {
		for _, snapshot := range c.GetStats() {
			if isAllFives(snapshot, sample) {
				continue
			}

			return fmt.Sprintf(
				"count=%d sum=%d min=%d max=%d mean=%v median=%v variance=%v",
				snapshot.Count, snapshot.Sum, snapshot.Min, snapshot.Max, snapshot.Mean, snapshot.Median, snapshot.Variance,
			)
		}

		return ""
	})

	var recording sync.WaitGroup

	for range recorders {
		recording.Go(func() {
			for range perRecorder {
				c.Histogram(constants.StatHistogram, sample)
			}
		})
	}

	recording.Wait()

	require.Empty(t, watching.stop(), "inconsistent snapshot of a statistic whose every sample is %d", sample)

	final := statOf(t, c, constants.StatHistogram.String())

	assert.Equal(t, recorders*perRecorder, final.Count)
	assert.Equal(t, int64(recorders*perRecorder*sample), final.Sum)
}

// isAllFives reports whether a snapshot is one that a statistic made only of
// the given sample can produce.
func isAllFives(snapshot *Stat, sample int64) bool {
	if snapshot.Count == 0 {
		return false
	}

	if snapshot.Min != sample || snapshot.Max != sample {
		return false
	}

	if snapshot.Sum != int64(snapshot.Count)*sample {
		return false
	}

	want := float64(sample)

	return snapshot.Mean == want && snapshot.Median == want && snapshot.Variance == 0
}
