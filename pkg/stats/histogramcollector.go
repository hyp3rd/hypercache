package stats

import (
	"cmp"
	"math"
	"slices"

	"github.com/hyp3rd/sectools/pkg/converters"
)

// DefaultSampleCapacity is the size of the sample window that
// NewHistogramStatsCollector gives every timing and histogram. The window is
// bounded so that memory does not grow with the number of recordings.
const DefaultSampleCapacity = 4096

// kindSeparator joins a name and a kind in the key GetStats reports a
// statistic under when another kind already uses the plain name.
const kindSeparator = ":"

// HistogramStatsCollector is the collector the cache uses by default. It
// keeps every statistic in memory and is safe for concurrent use.
//
// There are four kinds of statistic, and each recording method records one:
//
//   - Incr and Decr move a counter up and down. Its value is the running
//     total.
//   - Gauge sets a gauge. Its value is the value it was last set to.
//   - Timing and Histogram add a sample to a timing or to a histogram. These
//     keep a window of their most recent samples, as many as the sample
//     capacity of the collector, from which the median, the percentiles and
//     the variance are taken.
//
// Every recording counts: none is dropped, whatever the number of goroutines
// recording at once. For all four kinds the count, sum, minimum, maximum and
// mean cover every recording since the collector was created; see Stat for
// the exact definition of each figure.
//
// A name identifies a statistic within its kind. Recording one name through
// methods of different kinds is not an error, and makes one statistic per
// kind; GetStats then reports that name once per kind.
//
// A window holds the samples of the most recent recordings, counted in the
// order in which the recordings began. A sample leaves it only when the
// recording that began one whole window later stores its own, whatever the
// number of goroutines and the order in which they get to store. A recording
// that is held up can find its place in the window gone, which happens only
// once a recording that began a whole window or more after it has stored its
// sample; it still counts in the figures that cover every recording.
type HistogramStatsCollector struct {
	counters   registry[cells]
	gauges     registry[cells]
	timings    registry[distribution]
	histograms registry[distribution]
	// hints spreads the recorders of a contended counter or gauge over its
	// cells.
	hints *hintPool
}

// NewHistogramStatsCollector creates a collector whose timings and histograms
// keep a window of DefaultSampleCapacity samples.
func NewHistogramStatsCollector() *HistogramStatsCollector {
	return NewHistogramStatsCollectorWithCapacity(DefaultSampleCapacity)
}

// NewHistogramStatsCollectorWithCapacity creates a collector whose timings
// and histograms keep a window of capacity samples. A capacity of zero or
// less selects DefaultSampleCapacity.
//
// The window is split into as many as 16 parts that are recorded to
// independently, as far as that number divides the capacity evenly; a
// capacity that is a multiple of 16 gives concurrent recorders the most room.
func NewHistogramStatsCollectorWithCapacity(capacity int) *HistogramStatsCollector {
	if capacity <= 0 {
		capacity = DefaultSampleCapacity
	}

	newCells := func() *cells { return new(cells) }
	newWindow := func() *distribution { return newDistribution(capacity) }

	c := &HistogramStatsCollector{hints: newHintPool()}

	c.counters.build = newCells
	c.gauges.build = newCells
	c.timings.build = newWindow
	c.histograms.build = newWindow

	return c
}

// Incr adds value to the counter named stat.
func (c *HistogramStatsCollector) Incr(stat Name, value int64) {
	c.counters.get(stat.String()).add(value, c.hints)
}

// Decr subtracts value from the counter named stat. Subtracting
// math.MinInt64, whose opposite is not an int64, adds math.MaxInt64.
func (c *HistogramStatsCollector) Decr(stat Name, value int64) {
	c.counters.get(stat.String()).add(negated(value), c.hints)
}

// Timing adds a duration to the timing named stat. The collector does not
// interpret the unit; the cache records nanoseconds.
func (c *HistogramStatsCollector) Timing(stat Name, value int64) {
	c.timings.get(stat.String()).observe(value)
}

// Gauge sets the gauge named stat to value.
func (c *HistogramStatsCollector) Gauge(stat Name, value int64) {
	c.gauges.get(stat.String()).set(value, c.hints)
}

// Histogram adds a sample to the histogram named stat.
func (c *HistogramStatsCollector) Histogram(stat Name, value int64) {
	c.histograms.get(stat.String()).observe(value)
}

// Mean returns the mean of every observation of the statistic named stat, or
// 0 when nothing was recorded under that name. When several kinds share the
// name, the first that has observations answers, in the order counter, gauge,
// timing, histogram.
func (c *HistogramStatsCollector) Mean(stat Name) float64 {
	seen := c.aggregateOf(stat.String())

	return seen.mean()
}

// Median returns the median of the sample window of the timing or histogram
// named stat: the middle sample in ascending order, or the mean of the two
// middle samples when the window holds an even number of them. It returns 0
// when no sample was recorded under that name.
func (c *HistogramStatsCollector) Median(stat Name) float64 {
	return medianOf(c.windowOf(stat.String()))
}

// Percentile returns a percentile of the sample window of the timing or
// histogram named stat, by the nearest-rank definition. The percentile is
// given as a fraction: 0.99 asks for the smallest sample that at least 99% of
// the samples do not exceed. The result is always one of the samples, so for
// an even number of them Percentile(stat, 0.5) is the lower of the two middle
// samples, where Median is their mean.
//
// A fraction of 0 or less gives the smallest sample and a fraction of 1 or
// more the largest. Percentile returns 0 when no sample was recorded under
// that name, and NaN when the fraction is not a number.
func (c *HistogramStatsCollector) Percentile(stat Name, percentile float64) float64 {
	return percentileOf(c.windowOf(stat.String()), percentile)
}

// GetStats returns a snapshot of every statistic that has been recorded.
//
// The figures of one statistic belong together: they describe the statistic
// as it was at one moment, even while other goroutines keep recording.
//
// A statistic is reported under its name. When several kinds share a name,
// the first of them in the order counter, gauge, timing, histogram keeps the
// plain name and each other one is reported under "name:kind". Should another
// statistic bear that very name, the kind is appended once more.
func (c *HistogramStatsCollector) GetStats() Stats {
	result := report{out: make(Stats)}

	c.counters.each(func(name string, state *cells) {
		seen, _ := state.snapshot()

		// The value of a counter is the sum of what was added to it.
		result.add(name, describe(KindCounter, seen, seen.sum.clamped()))
	})

	c.gauges.each(func(name string, state *cells) {
		seen, latest := state.snapshot()

		result.add(name, describe(KindGauge, seen, latest))
	})

	c.timings.each(func(name string, state *distribution) {
		result.add(name, describeWindow(KindTiming, state.view(true)))
	})

	c.histograms.each(func(name string, state *distribution) {
		result.add(name, describeWindow(KindHistogram, state.view(true)))
	})

	return result.finish()
}

// aggregateOf returns the aggregate of the statistic with the given name: of
// the first kind, in the order counter, gauge, timing, histogram, that has
// observations under it.
func (c *HistogramStatsCollector) aggregateOf(name string) aggregate {
	for _, kind := range []*registry[cells]{&c.counters, &c.gauges} {
		state := kind.find(name)
		if state == nil {
			continue
		}

		if seen, _ := state.snapshot(); seen.count > 0 {
			return seen
		}
	}

	for _, kind := range []*registry[distribution]{&c.timings, &c.histograms} {
		state := kind.find(name)
		if state == nil {
			continue
		}

		if view := state.view(false); view.seen.count > 0 {
			return view.seen
		}
	}

	return aggregate{}
}

// windowOf returns, in ascending order, the samples of the window of the
// timing with the given name or, when there is none, of the histogram with
// that name.
func (c *HistogramStatsCollector) windowOf(name string) []int64 {
	for _, kind := range []*registry[distribution]{&c.timings, &c.histograms} {
		state := kind.find(name)
		if state == nil {
			continue
		}

		samples := state.view(true).samples
		if len(samples) == 0 {
			continue
		}

		slices.Sort(samples)

		return samples
	}

	return nil
}

// report builds the snapshot GetStats returns.
type report struct {
	out Stats
	// shadowed holds the statistics whose name a kind reported before them
	// uses. It stays empty unless one name is recorded through several kinds.
	shadowed []shadowedStat
}

// shadowedStat is a statistic that cannot be reported under its own name.
type shadowedStat struct {
	name     string
	snapshot *Stat
}

// add reports a statistic under its name, or sets it aside when a kind added
// before it holds that name. A nil statistic is one that has no observation
// yet and is left out.
func (r *report) add(name string, snapshot *Stat) {
	if snapshot == nil {
		return
	}

	if _, taken := r.out[name]; taken {
		r.shadowed = append(r.shadowed, shadowedStat{name: name, snapshot: snapshot})

		return
	}

	r.out[name] = snapshot
}

// finish gives the statistics that were set aside a key of their own and
// returns the snapshot.
//
// They are keyed only now, after every statistic that has its own name to
// itself, so that none of those is pushed off its name by a key made up here.
// They are taken in a fixed order, because the kinds are walked in an order
// that changes from call to call and a key must not.
func (r *report) finish() Stats {
	slices.SortFunc(r.shadowed, func(a, b shadowedStat) int {
		return cmp.Or(cmp.Compare(a.name, b.name), cmp.Compare(a.snapshot.Kind, b.snapshot.Kind))
	})

	for _, late := range r.shadowed {
		key := late.name + kindSeparator + string(late.snapshot.Kind)

		// Suffixing until the key is free keeps every statistic in the
		// snapshot, even when another one is literally named "name:kind".
		for {
			if _, taken := r.out[key]; !taken {
				break
			}

			key += kindSeparator + string(late.snapshot.Kind)
		}

		r.out[key] = late.snapshot
	}

	return r.out
}

// describe turns an aggregate into the snapshot of a statistic that keeps no
// sample window. It returns nil for an aggregate without observations.
func describe(kind Kind, seen aggregate, value int64) *Stat {
	if seen.count == 0 {
		return nil
	}

	return &Stat{
		Kind:  kind,
		Value: value,
		Mean:  seen.mean(),
		Min:   seen.smallest,
		Max:   seen.largest,
		Count: countOf(seen),
		Sum:   seen.sum.clamped(),
	}
}

// describeWindow turns the view of a distribution into the snapshot of a
// timing or of a histogram. It returns nil for a distribution without
// samples.
func describeWindow(kind Kind, view windowView) *Stat {
	snapshot := describe(kind, view.seen, view.latest)
	if snapshot == nil {
		return nil
	}

	slices.Sort(view.samples)

	snapshot.Values = view.samples
	snapshot.Median = medianOf(view.samples)
	snapshot.Variance = varianceOf(view.samples)

	return snapshot
}

// countOf returns the number of observations of an aggregate as an int. The
// count is an int64; on a platform whose int is narrower, a count that does
// not fit is reported as the largest int.
func countOf(seen aggregate) int {
	count, err := converters.ToInt(seen.count)
	if err != nil {
		return math.MaxInt
	}

	return count
}

// negated returns -value. The opposite of the smallest int64 does not fit in
// an int64, so it is taken to be the largest one.
func negated(value int64) int64 {
	if value == math.MinInt64 {
		return math.MaxInt64
	}

	return -value
}
