package stats

import "github.com/hyp3rd/hypercache/internal/constants"

// Name identifies a statistic. It is an alias of the type the cache uses
// internally, so that code outside this module can name it and, with it,
// implement ICollector.
type Name = constants.Stat

// The generic statistic names the cache defines.
const (
	// StatIncr names a statistic that is incremented.
	StatIncr = constants.StatIncr
	// StatDecr names a statistic that is decremented.
	StatDecr = constants.StatDecr
	// StatTiming names a statistic that holds the duration of an event.
	StatTiming = constants.StatTiming
	// StatGauge names a statistic that holds the current value of something.
	StatGauge = constants.StatGauge
	// StatHistogram names a statistic that holds a distribution of values.
	StatHistogram = constants.StatHistogram
)

// Kind tells how a statistic is recorded, and so how its Value reads.
type Kind string

const (
	// KindCounter is a statistic recorded with Incr and Decr.
	KindCounter Kind = "counter"
	// KindGauge is a statistic recorded with Gauge.
	KindGauge Kind = "gauge"
	// KindTiming is a statistic recorded with Timing.
	KindTiming Kind = "timing"
	// KindHistogram is a statistic recorded with Histogram.
	KindHistogram Kind = "histogram"
)

// Stats is a snapshot of the statistics of a collector, keyed by name.
type Stats map[string]*Stat

// Stat is a snapshot of one statistic.
//
// Every recording is one observation of a signed value: Incr observes +value,
// Decr observes -value, and Gauge, Timing and Histogram observe value. Count,
// Sum, Min, Max and Mean describe every observation made since the collector
// was created. Median, Variance and Values describe the sample window, which
// only timings and histograms keep: their most recent observations, as many
// as the collector's sample capacity at most.
//
// The one value that has no opposite, math.MinInt64, is observed by Decr as
// math.MaxInt64.
type Stat struct {
	// Kind is the kind of the statistic.
	Kind Kind
	// Value is the current value: the running total of a counter, the value a
	// gauge was last set to, and the most recent observation of a timing or
	// of a histogram.
	Value int64
	// Mean is the sum of the observations divided by their number. It is
	// computed from the exact sum, so it stays right when Sum is clamped.
	Mean float64
	// Median is the middle sample of the window in ascending order, or the
	// mean of the two middle samples when the window holds an even number of
	// them. It is 0 for a statistic that keeps no window.
	Median float64
	// Min is the smallest observation.
	Min int64
	// Max is the largest observation.
	Max int64
	// Values holds the samples of the window in ascending order. It is nil
	// for a statistic that keeps no window. The slice belongs to the caller.
	Values []int64
	// Count is the number of observations.
	Count int
	// Sum is the sum of the observations. A sum outside the int64 range is
	// reported as the nearest limit of that range instead of wrapping around.
	Sum int64
	// Variance is the population variance of the window: the mean of the
	// squared distances between its samples and their own mean. It is 0 for a
	// window of fewer than two samples and for a statistic that keeps none.
	Variance float64
}
