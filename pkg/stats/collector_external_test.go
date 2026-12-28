// The tests in this file live outside the package on purpose, and import
// nothing else from this module: they use the collector API the way code in
// another module has to.
package stats_test

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache/pkg/stats"
)

// tallyCollector is a collector written against the exported API only. It
// keeps the last value of gauges and the running total of everything else.
type tallyCollector struct {
	mu     sync.Mutex
	totals map[stats.Name]int64
	kinds  map[stats.Name]stats.Kind
}

// The assertion fails to compile when ICollector needs a type that code
// outside this module cannot name.
var _ stats.ICollector = (*tallyCollector)(nil)

func newTallyCollector() *tallyCollector {
	return &tallyCollector{
		totals: make(map[stats.Name]int64),
		kinds:  make(map[stats.Name]stats.Kind),
	}
}

func (c *tallyCollector) Incr(stat stats.Name, value int64) {
	c.move(stat, stats.KindCounter, value)
}

func (c *tallyCollector) Decr(stat stats.Name, value int64) {
	c.move(stat, stats.KindCounter, -value)
}

func (c *tallyCollector) Timing(stat stats.Name, value int64) {
	c.move(stat, stats.KindTiming, value)
}

func (c *tallyCollector) Gauge(stat stats.Name, value int64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.totals[stat] = value
	c.kinds[stat] = stats.KindGauge
}

func (c *tallyCollector) Histogram(stat stats.Name, value int64) {
	c.move(stat, stats.KindHistogram, value)
}

func (c *tallyCollector) GetStats() stats.Stats {
	c.mu.Lock()
	defer c.mu.Unlock()

	out := make(stats.Stats, len(c.totals))
	for name, value := range c.totals {
		out[name.String()] = &stats.Stat{Kind: c.kinds[name], Value: value}
	}

	return out
}

func (c *tallyCollector) move(stat stats.Name, kind stats.Kind, delta int64) {
	c.mu.Lock()
	defer c.mu.Unlock()

	c.totals[stat] += delta

	c.kinds[stat] = kind
}

// recordThroughInterface records one statistic of each kind the way the cache
// does: through the interface, with constant and computed names.
func recordThroughInterface(collector stats.ICollector) {
	computed := stats.Name("computed" + "_name")

	collector.Incr("requests", 5)
	collector.Decr("requests", 2)
	collector.Incr(stats.StatIncr, 1)
	collector.Gauge(stats.StatGauge, 10)
	collector.Gauge(stats.StatGauge, 4)
	collector.Timing(stats.StatTiming, 250)
	collector.Histogram(stats.StatHistogram, 9)
	collector.Histogram(computed, 3)
}

func TestICollector_CanBeImplementedWithExportedNamesOnly(t *testing.T) {
	t.Parallel()

	custom := newTallyCollector()

	registry := stats.NewEmptyCollectorRegistry()
	registry.Register("tally", func() (stats.ICollector, error) { return custom, nil })

	collector, err := registry.NewCollector("tally")
	require.NoError(t, err)

	recordThroughInterface(collector)

	got := collector.GetStats()

	assert.Equal(t, int64(3), got["requests"].Value)
	assert.Equal(t, stats.KindCounter, got["requests"].Kind)
	assert.Equal(t, int64(1), got[stats.StatIncr.String()].Value)
	assert.Equal(t, int64(4), got[stats.StatGauge.String()].Value)
	assert.Equal(t, stats.KindGauge, got[stats.StatGauge.String()].Kind)
	assert.Equal(t, int64(250), got[stats.StatTiming.String()].Value)
	assert.Equal(t, int64(9), got[stats.StatHistogram.String()].Value)
	assert.Equal(t, int64(3), got["computed_name"].Value)
}

// TestICollector_DefaultCollectorThroughExportedNames records through the
// default collector with nothing but the exported API, and reads every kind
// back.
func TestICollector_DefaultCollectorThroughExportedNames(t *testing.T) {
	t.Parallel()

	collector, err := stats.NewCollector("default")
	require.NoError(t, err)

	recordThroughInterface(collector)

	got := collector.GetStats()

	require.Contains(t, got, "requests")
	assert.Equal(t, stats.KindCounter, got["requests"].Kind)
	assert.Equal(t, int64(3), got["requests"].Value)

	require.Contains(t, got, stats.StatGauge.String())
	assert.Equal(t, stats.KindGauge, got[stats.StatGauge.String()].Kind)
	assert.Equal(t, int64(4), got[stats.StatGauge.String()].Value)

	require.Contains(t, got, stats.StatTiming.String())
	assert.Equal(t, stats.KindTiming, got[stats.StatTiming.String()].Kind)
	assert.Equal(t, []int64{250}, got[stats.StatTiming.String()].Values)

	require.Contains(t, got, stats.StatHistogram.String())
	assert.Equal(t, stats.KindHistogram, got[stats.StatHistogram.String()].Kind)

	require.Contains(t, got, "computed_name")
}

func TestExportedNamesMatchTheKindsTheyName(t *testing.T) {
	t.Parallel()

	// The names are part of the contract: the cache records under them and
	// callers read them back from GetStats.
	assert.Equal(t, "incr", stats.StatIncr.String())
	assert.Equal(t, "decr", stats.StatDecr.String())
	assert.Equal(t, "timing", stats.StatTiming.String())
	assert.Equal(t, "gauge", stats.StatGauge.String())
	assert.Equal(t, "histogram", stats.StatHistogram.String())
}

func TestCollectorRegistry(t *testing.T) {
	t.Parallel()

	t.Run("default registry knows the default collector", func(t *testing.T) {
		t.Parallel()

		collector, err := stats.NewCollectorRegistry().NewCollector("default")

		require.NoError(t, err)
		assert.IsType(t, &stats.HistogramStatsCollector{}, collector)
	})

	t.Run("empty registry knows none", func(t *testing.T) {
		t.Parallel()

		collector, err := stats.NewEmptyCollectorRegistry().NewCollector("default")

		require.Error(t, err)
		assert.Nil(t, collector)
	})

	t.Run("empty name is rejected", func(t *testing.T) {
		t.Parallel()

		collector, err := stats.NewCollector("")

		require.Error(t, err)
		assert.Nil(t, collector)
	})

	t.Run("unknown name is rejected", func(t *testing.T) {
		t.Parallel()

		collector, err := stats.NewCollector("no-such-collector")

		require.Error(t, err)
		assert.Nil(t, collector)
	})
}
