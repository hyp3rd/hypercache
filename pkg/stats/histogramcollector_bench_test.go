package stats

import (
	"runtime"
	"strconv"
	"testing"

	"github.com/hyp3rd/hypercache/internal/constants"
)

const (
	// benchWorkIterations sizes the arithmetic loop that stands in for the
	// cache operation a caller performs between two recordings.
	benchWorkIterations = 200
	// benchScramble is the multiplier of a walk that visits its values out
	// of order, so that a benchmark that reads a sample window includes the
	// cost of ordering it.
	benchScramble = 2654435761
)

// benchRecorder is one recording method under the name it is benchmarked
// with.
type benchRecorder struct {
	name   string
	record func(value int64)
}

// benchRecorders lists the five recording methods of a collector, each on a
// statistic of its own so that every method works on its own kind.
func benchRecorders(c *HistogramStatsCollector) []benchRecorder {
	return []benchRecorder{
		{name: "Incr", record: func(value int64) { c.Incr("bench_incr", value) }},
		{name: "Decr", record: func(value int64) { c.Decr("bench_decr", value) }},
		{name: "Gauge", record: func(value int64) { c.Gauge("bench_gauge", value) }},
		{name: "Timing", record: func(value int64) { c.Timing("bench_timing", value) }},
		{name: "Histogram", record: func(value int64) { c.Histogram("bench_histogram", value) }},
	}
}

// benchWork burns roughly the time of one in-memory cache operation. The
// caller has to use the result, or the compiler is free to drop the loop.
func benchWork(iterations int) int {
	total := 0
	for i := range iterations {
		total += i * i
	}

	return total
}

// BenchmarkHistogramIncr measures one goroutine incrementing one counter.
func BenchmarkHistogramIncr(b *testing.B) {
	c := NewHistogramStatsCollector()

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		c.Incr(constants.StatIncr, 1)
	}
}

// BenchmarkHistogramIncrParallel measures every goroutine incrementing the
// same counter with nothing else to do: the worst case for contention.
func BenchmarkHistogramIncrParallel(b *testing.B) {
	c := NewHistogramStatsCollector()

	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			c.Incr(constants.StatIncr, 1)
		}
	})
}

// BenchmarkHistogramTimingParallel is the same worst case for a timing, which
// also has to place every sample in the window.
func BenchmarkHistogramTimingParallel(b *testing.B) {
	c := NewHistogramStatsCollector()

	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			c.Timing(constants.StatTiming, 1)
		}
	})
}

// BenchmarkHistogramRealisticParallel spreads the increments over five
// counters, which is closer to a cache that records several statistics.
func BenchmarkHistogramRealisticParallel(b *testing.B) {
	keys := []constants.Stat{
		constants.StatIncr,
		constants.StatDecr,
		constants.StatTiming,
		constants.StatGauge,
		constants.StatHistogram,
	}

	c := NewHistogramStatsCollector()

	b.ReportAllocs()
	b.ResetTimer()

	b.RunParallel(func(pb *testing.PB) {
		var i int

		for pb.Next() {
			c.Incr(keys[i%len(keys)], 1)

			i++
		}
	})
}

// BenchmarkHistogramGetStats measures a snapshot of one counter, one timing
// and one gauge that were each recorded 4096 times.
func BenchmarkHistogramGetStats(b *testing.B) {
	c := NewHistogramStatsCollector()
	for range 4096 {
		c.Incr(constants.StatIncr, 1)
		c.Timing(constants.StatTiming, 5)
		c.Gauge(constants.StatGauge, 7)
	}

	b.ReportAllocs()
	b.ResetTimer()

	for b.Loop() {
		_ = c.GetStats()
	}
}

// BenchmarkRecord measures each recording method on one goroutine.
func BenchmarkRecord(b *testing.B) {
	for _, recorder := range benchRecorders(NewHistogramStatsCollector()) {
		b.Run(recorder.name, func(b *testing.B) {
			b.ReportAllocs()

			var value int64

			for b.Loop() {
				value++

				recorder.record(value & 1023)
			}
		})
	}
}

// BenchmarkRecordParallel measures each recording method with every goroutine
// recording the same statistic and doing nothing else.
func BenchmarkRecordParallel(b *testing.B) {
	for _, recorder := range benchRecorders(NewHistogramStatsCollector()) {
		b.Run(recorder.name, func(b *testing.B) {
			b.ReportAllocs()

			b.RunParallel(func(pb *testing.PB) {
				var value int64

				for pb.Next() {
					value++

					recorder.record(value & 1023)
				}
			})
		})
	}
}

// BenchmarkRecordBusyParallel puts unrelated work between two recordings, the
// way a middleware records once per cache operation. The cache lines of the
// statistic are cold when the recording happens, so this shows what sharing
// one statistic between cores costs a real caller. The "work only" case is the
// floor to subtract.
func BenchmarkRecordBusyParallel(b *testing.B) {
	recorders := append(
		[]benchRecorder{{name: "work only", record: func(int64) {}}},
		benchRecorders(NewHistogramStatsCollector())...,
	)

	for _, recorder := range recorders {
		b.Run(recorder.name, func(b *testing.B) {
			b.ReportAllocs()

			b.RunParallel(func(pb *testing.PB) {
				var (
					value int64
					work  int
				)

				for pb.Next() {
					value++

					work += benchWork(benchWorkIterations)

					recorder.record(value & 1023)
				}

				runtime.KeepAlive(work)
			})
		})
	}
}

// BenchmarkRecordMiddlewarePair records a duration and a call count per
// iteration, which is what the stats middleware does for every operation.
func BenchmarkRecordMiddlewarePair(b *testing.B) {
	b.Run("sequential", func(b *testing.B) {
		c := NewHistogramStatsCollector()

		b.ReportAllocs()

		for b.Loop() {
			c.Timing("hypercache_get_duration", 137)
			c.Incr("hypercache_get_count", 1)
		}
	})

	b.Run("parallel", func(b *testing.B) {
		c := NewHistogramStatsCollector()

		b.ReportAllocs()

		b.RunParallel(func(pb *testing.PB) {
			for pb.Next() {
				c.Timing("hypercache_get_duration", 137)
				c.Incr("hypercache_get_count", 1)
			}
		})
	})
}

// BenchmarkReadMean measures looking one statistic up and reading its mean.
func BenchmarkReadMean(b *testing.B) {
	c := NewHistogramStatsCollector()
	for i := range int64(DefaultSampleCapacity) {
		c.Timing(constants.StatTiming, i)
	}

	b.ReportAllocs()

	for b.Loop() {
		_ = c.Mean(constants.StatTiming)
	}
}

// BenchmarkReadPercentile measures one percentile of a full sample window.
func BenchmarkReadPercentile(b *testing.B) {
	c := NewHistogramStatsCollector()

	for i := range int64(DefaultSampleCapacity) {
		c.Timing(constants.StatTiming, (i*benchScramble)%DefaultSampleCapacity)
	}

	b.ReportAllocs()

	for b.Loop() {
		_ = c.Percentile(constants.StatTiming, 0.99)
	}
}

// BenchmarkReadUnknown measures reading a statistic that was never recorded.
func BenchmarkReadUnknown(b *testing.B) {
	c := NewHistogramStatsCollector()

	b.ReportAllocs()

	for b.Loop() {
		_ = c.Mean("never_recorded")
	}
}

// BenchmarkGetStatsScaling measures a snapshot as the number of statistics
// grows. A third of them are counters, a third gauges and a third timings,
// each recorded often enough to fill a sample window; the durations are
// recorded out of order.
func BenchmarkGetStatsScaling(b *testing.B) {
	const recordings = 5000

	for _, total := range []int{3, 30} {
		c := NewHistogramStatsCollector()

		for i := range total / 3 {
			suffix := strconv.Itoa(i)

			for value := range int64(recordings) {
				c.Incr(constants.Stat("count_"+suffix), 1)
				c.Gauge(constants.Stat("level_"+suffix), value)
				c.Timing(constants.Stat("duration_"+suffix), (value*benchScramble)%recordings)
			}
		}

		b.Run("stats="+strconv.Itoa(total), func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				_ = c.GetStats()
			}
		})
	}
}
