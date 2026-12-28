// Package stats collects the statistics of a cache.
//
// A collector implements ICollector. The cache records through it and reads
// the statistics back with GetStats. HistogramStatsCollector is the collector
// the cache uses unless told otherwise; see its documentation for what each
// recording method does and Stat for the definition of each figure.
//
// A CollectorRegistry maps names to collector constructors, so that a
// collector can be selected by name.
//
// Example usage:
//
//	collector, err := stats.NewCollector("default")
//	if err != nil {
//		log.Fatal(err)
//	}
//
//	collector.Incr("cache_hits", 1)            // a counter
//	collector.Gauge("item_count", 1024)        // a gauge
//	collector.Timing("get_duration", 150_000)  // a timing, in nanoseconds
//
//	for name, stat := range collector.GetStats() {
//		fmt.Println(name, stat.Kind, stat.Value)
//	}
//
// ICollector is expressed in exported types only, so a collector can be
// implemented outside this module:
//
//	type myCollector struct{ /* ... */ }
//
//	func (c *myCollector) Incr(stat stats.Name, value int64) { /* ... */ }
package stats

import (
	"github.com/hyp3rd/ewrap"

	"github.com/hyp3rd/hypercache/internal/sentinel"
)

// ICollector is the interface a stats collector implements.
//
// A statistic is named by a Name. Untyped string constants convert to it
// implicitly, and any string does explicitly: stats.Name("my_stat").
type ICollector interface {
	// Incr adds value to a counter.
	Incr(stat Name, value int64)
	// Decr subtracts value from a counter.
	Decr(stat Name, value int64)
	// Timing records the time an event took.
	Timing(stat Name, value int64)
	// Gauge sets the current value of a gauge.
	Gauge(stat Name, value int64)
	// Histogram records one sample of a distribution of values.
	Histogram(stat Name, value int64)
	// GetStats returns a snapshot of the statistics collected so far.
	GetStats() Stats
}

// CollectorRegistry manages stats collector constructors.
type CollectorRegistry struct {
	collectors map[string]func() (ICollector, error)
}

// NewCollectorRegistry creates a new collector registry with default collectors pre-registered.
func NewCollectorRegistry() *CollectorRegistry {
	registry := &CollectorRegistry{
		collectors: make(map[string]func() (ICollector, error)),
	}
	// Register the default collector
	registry.Register("default", func() (ICollector, error) {
		collector := NewHistogramStatsCollector()
		if collector == nil {
			return nil, ewrap.Wrap(sentinel.ErrStatsCollectorNotFound, "default")
		}

		return collector, nil
	})

	return registry
}

// NewEmptyCollectorRegistry creates a new collector registry without default collectors.
// This is useful for testing or when you want to register only specific collectors.
func NewEmptyCollectorRegistry() *CollectorRegistry {
	return &CollectorRegistry{
		collectors: make(map[string]func() (ICollector, error)),
	}
}

// Register registers a new stats collector with the given name.
func (r *CollectorRegistry) Register(name string, createFunc func() (ICollector, error)) {
	r.collectors[name] = createFunc
}

// NewCollector creates a new stats collector.
func (r *CollectorRegistry) NewCollector(statsCollectorName string) (ICollector, error) {
	// Check the parameters.
	if statsCollectorName == "" {
		return nil, ewrap.Wrap(sentinel.ErrParamCannotBeEmpty, "statsCollectorName")
	}

	createFunc, ok := r.collectors[statsCollectorName]
	if !ok {
		return nil, ewrap.Wrap(sentinel.ErrStatsCollectorNotFound, statsCollectorName)
	}

	return createFunc()
}

// NewCollector creates a new stats collector using a new registry instance with default collectors.
// The statsCollectorName parameter is used to select the stats collector from the default collectors.
func NewCollector(statsCollectorName string) (ICollector, error) {
	registry := NewCollectorRegistry()

	return registry.NewCollector(statsCollectorName)
}
