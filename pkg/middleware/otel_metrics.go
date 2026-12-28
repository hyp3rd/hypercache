package middleware

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/hyp3rd/ewrap"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
	"github.com/hyp3rd/hypercache/pkg/stats"
)

// The instruments of the metrics middleware. All of them are histograms, so
// each also counts the calls it measured.
const (
	// MetricOperationDuration is the duration of a cache operation, in
	// seconds. Its count is the number of calls.
	MetricOperationDuration = "hypercache.operation.duration"
	// MetricOperationKeys is the number of keys passed to one GetMultiple or
	// Remove call.
	MetricOperationKeys = "hypercache.operation.keys"
	// MetricOperationItems is the number of items one GetMultiple or List
	// call returned.
	MetricOperationItems = "hypercache.operation.items"
	// MetricOperationFailedKeys is the number of keys one GetMultiple call
	// did not return, because they were missing or could not be read.
	MetricOperationFailedKeys = "hypercache.operation.failed_keys"
	// MetricKeySize is the size, in bytes, of the key of one Set or GetOrSet
	// call.
	MetricKeySize = "hypercache.key.size"
)

// The attributes of every measurement. Each takes a small, fixed set of
// values, so the number of time series does not depend on what callers pass
// to the cache.
const (
	// AttrOperation is the name of the hypercache.Service method: Get, Set,
	// GetOrSet, GetWithInfo, GetMultiple, List, Remove or Clear.
	AttrOperation = "cache.operation"
	// AttrOutcome is how the call ended: one of the Outcome values.
	AttrOutcome = "cache.outcome"
	// AttrBackend is the name of the backend, set with WithMetricsBackend.
	AttrBackend = "cache.backend"
)

// The values of AttrOutcome.
const (
	// OutcomeOK is a call that returned no error.
	OutcomeOK = "ok"
	// OutcomeError is a call that returned an error.
	OutcomeError = "error"
	// OutcomeHit is a read that found every key it asked for.
	OutcomeHit = "hit"
	// OutcomeMiss is a read that found none of the keys it asked for.
	OutcomeMiss = "miss"
	// OutcomePartial is a GetMultiple that found some of its keys.
	OutcomePartial = "partial"
)

// outcome indexes the precomputed attributes by how a call ended.
type outcome uint8

const (
	outcomeOK outcome = iota
	outcomeError
	outcomeHit
	outcomeMiss
	outcomePartial
	// outcomeCount is the number of outcomes above.
	outcomeCount
)

// OTelMetricsOption configures the metrics middleware.
type OTelMetricsOption func(*otelMetricsConfig)

// otelMetricsConfig collects what the options of the metrics middleware set.
type otelMetricsConfig struct {
	// attributes are attached to every measurement.
	attributes []attribute.KeyValue
}

// WithMetricsBackend attaches the name of the backend to every measurement,
// as the AttrBackend attribute. Use it to tell the caches of a process apart
// by what stores their data.
func WithMetricsBackend(name string) OTelMetricsOption {
	return WithMetricsAttributes(attribute.String(AttrBackend, name))
}

// WithMetricsAttributes attaches attributes to every measurement, for example
// the name of the cache when a process has several. The attributes are fixed
// when the middleware is built, so they cannot grow the number of time
// series with the traffic. An attribute that uses the key of the operation or
// of the outcome is replaced by the one the middleware sets.
func WithMetricsAttributes(attributes ...attribute.KeyValue) OTelMetricsOption {
	return func(cfg *otelMetricsConfig) {
		cfg.attributes = append(cfg.attributes, attributes...)
	}
}

// OTelMetricsMiddleware records OpenTelemetry metrics for the calls of a
// hypercache.Service.
//
// Every Get, Set, GetOrSet, GetWithInfo, GetMultiple, List, Remove and Clear
// records its duration in MetricOperationDuration. The calls that take several
// keys or return several items record how many in MetricOperationKeys,
// MetricOperationItems and MetricOperationFailedKeys, and the calls that write
// a key record its size in MetricKeySize. The other methods pass through
// unmeasured.
//
// The attributes of a measurement are the operation, its outcome and the
// ones given to the constructor, and nothing else: no key, no value and no
// number that depends on the call. A call costs two clock readings and one
// histogram recording per instrument, and allocates nothing.
type OTelMetricsMiddleware struct {
	next hypercache.Service

	duration   metric.Float64Histogram
	keys       metric.Int64Histogram
	items      metric.Int64Histogram
	failedKeys metric.Int64Histogram
	keySize    metric.Int64Histogram

	// options holds, for every operation and outcome, the attributes of a
	// measurement in the form the instruments take them. They are built once
	// so that recording does not assemble, sort and hash them on every call.
	options [operationCount][outcomeCount][]metric.RecordOption
	// elapsed returns the time since the start of a call. It is time.Since
	// outside of tests.
	elapsed func(start time.Time) time.Duration
}

// NewOTelMetricsMiddleware wraps next in a middleware that records metrics
// with the instruments of meter.
//
// The duration histogram asks for bucket boundaries from 100 nanoseconds to
// 10 seconds, which covers an in-memory backend as well as a remote one. A
// view of the OpenTelemetry SDK overrides them.
//
// It returns an error when meter is nil or cannot create an instrument.
func NewOTelMetricsMiddleware(next hypercache.Service, meter metric.Meter, opts ...OTelMetricsOption) (hypercache.Service, error) {
	if meter == nil {
		return nil, ewrap.Wrap(sentinel.ErrParamCannotBeEmpty, "meter")
	}

	var cfg otelMetricsConfig

	for _, opt := range opts {
		opt(&cfg)
	}

	duration, err := meter.Float64Histogram(
		MetricOperationDuration,
		metric.WithUnit("s"),
		metric.WithDescription("Duration of cache operations."),
		metric.WithExplicitBucketBoundaries(durationBoundaries()...),
	)
	if err != nil {
		return nil, fmt.Errorf("create histogram %s: %w", MetricOperationDuration, err)
	}

	keys, err := newCountHistogram(meter, MetricOperationKeys, "{key}", "Number of keys passed to a multi-key cache operation.")
	if err != nil {
		return nil, err
	}

	items, err := newCountHistogram(meter, MetricOperationItems, "{item}", "Number of items a cache operation returned.")
	if err != nil {
		return nil, err
	}

	failedKeys, err := newCountHistogram(meter, MetricOperationFailedKeys, "{key}", "Number of keys a multi-key read did not return.")
	if err != nil {
		return nil, err
	}

	keySize, err := newCountHistogram(meter, MetricKeySize, "By", "Size of the keys written to the cache.")
	if err != nil {
		return nil, err
	}

	return &OTelMetricsMiddleware{
		next:       next,
		duration:   duration,
		keys:       keys,
		items:      items,
		failedKeys: failedKeys,
		keySize:    keySize,
		options:    measurementOptions(cfg.attributes),
		elapsed:    time.Since,
	}, nil
}

// Get implements Service.Get with metrics.
func (mw *OTelMetricsMiddleware) Get(ctx context.Context, key string) (any, bool) {
	start := time.Now()
	value, found := mw.next.Get(ctx, key)

	mw.observe(ctx, opGet, readOutcome(found), start)

	return value, found
}

// Set implements Service.Set with metrics.
func (mw *OTelMetricsMiddleware) Set(ctx context.Context, key string, value any, expiration time.Duration) error {
	start := time.Now()
	err := mw.next.Set(ctx, key, value, expiration)

	options := mw.observe(ctx, opSet, callOutcome(err), start)
	mw.keySize.Record(ctx, int64(len(key)), options...)

	return err
}

// GetOrSet implements Service.GetOrSet with metrics.
func (mw *OTelMetricsMiddleware) GetOrSet(ctx context.Context, key string, value any, expiration time.Duration) (any, error) {
	start := time.Now()
	stored, err := mw.next.GetOrSet(ctx, key, value, expiration)

	options := mw.observe(ctx, opGetOrSet, callOutcome(err), start)
	mw.keySize.Record(ctx, int64(len(key)), options...)

	return stored, err
}

// GetWithInfo implements Service.GetWithInfo with metrics.
func (mw *OTelMetricsMiddleware) GetWithInfo(ctx context.Context, key string) (*cache.Item, bool) {
	start := time.Now()
	item, found := mw.next.GetWithInfo(ctx, key)

	mw.observe(ctx, opGetWithInfo, readOutcome(found), start)

	return item, found
}

// GetMultiple implements Service.GetMultiple with metrics.
func (mw *OTelMetricsMiddleware) GetMultiple(ctx context.Context, keys ...string) (map[string]any, map[string]error) {
	start := time.Now()
	found, failed := mw.next.GetMultiple(ctx, keys...)

	options := mw.observe(ctx, opGetMultiple, batchOutcome(len(found), len(failed)), start)
	mw.keys.Record(ctx, int64(len(keys)), options...)
	mw.items.Record(ctx, int64(len(found)), options...)
	mw.failedKeys.Record(ctx, int64(len(failed)), options...)

	return found, failed
}

// List implements Service.List with metrics.
func (mw *OTelMetricsMiddleware) List(ctx context.Context, filters ...backend.IFilter) ([]*cache.Item, error) {
	start := time.Now()
	items, err := mw.next.List(ctx, filters...)

	options := mw.observe(ctx, opList, callOutcome(err), start)
	mw.items.Record(ctx, int64(len(items)), options...)

	return items, err
}

// Remove implements Service.Remove with metrics.
func (mw *OTelMetricsMiddleware) Remove(ctx context.Context, keys ...string) error {
	start := time.Now()
	err := mw.next.Remove(ctx, keys...)

	options := mw.observe(ctx, opRemove, callOutcome(err), start)
	mw.keys.Record(ctx, int64(len(keys)), options...)

	return err
}

// Clear implements Service.Clear with metrics.
func (mw *OTelMetricsMiddleware) Clear(ctx context.Context) error {
	start := time.Now()
	err := mw.next.Clear(ctx)

	mw.observe(ctx, opClear, callOutcome(err), start)

	return err
}

// Capacity returns cache capacity.
func (mw *OTelMetricsMiddleware) Capacity() int { return mw.next.Capacity() }

// Allocation returns allocated size.
func (mw *OTelMetricsMiddleware) Allocation() int64 { return mw.next.Allocation() }

// Count returns items count.
func (mw *OTelMetricsMiddleware) Count(ctx context.Context) int { return mw.next.Count(ctx) }

// TriggerEviction triggers eviction.
func (mw *OTelMetricsMiddleware) TriggerEviction(ctx context.Context) { mw.next.TriggerEviction(ctx) }

// Stop stops the underlying service.
func (mw *OTelMetricsMiddleware) Stop(ctx context.Context) error { return mw.next.Stop(ctx) }

// GetStats returns stats.
func (mw *OTelMetricsMiddleware) GetStats() stats.Stats { return mw.next.GetStats() }

// observe records the duration of a call that began at start, and returns
// the attributes of the call for the other measurements it may record.
func (mw *OTelMetricsMiddleware) observe(ctx context.Context, op operation, result outcome, start time.Time) []metric.RecordOption {
	options := mw.options[op][result]

	mw.duration.Record(ctx, mw.elapsed(start).Seconds(), options...)

	return options
}

// newCountHistogram creates a histogram of whole numbers: counts of keys or
// items, or sizes in bytes.
func newCountHistogram(meter metric.Meter, name, unit, description string) (metric.Int64Histogram, error) {
	histogram, err := meter.Int64Histogram(name, metric.WithUnit(unit), metric.WithDescription(description))
	if err != nil {
		return nil, fmt.Errorf("create histogram %s: %w", name, err)
	}

	return histogram, nil
}

// measurementOptions builds the attributes of every combination of operation
// and outcome, each together with the static attributes.
func measurementOptions(static []attribute.KeyValue) [operationCount][outcomeCount][]metric.RecordOption {
	var options [operationCount][outcomeCount][]metric.RecordOption

	outcomes := [outcomeCount]string{
		outcomeOK:      OutcomeOK,
		outcomeError:   OutcomeError,
		outcomeHit:     OutcomeHit,
		outcomeMiss:    OutcomeMiss,
		outcomePartial: OutcomePartial,
	}

	for op, name := range operationNames() {
		for result, how := range outcomes {
			// The operation and the outcome come last: should a static
			// attribute use one of their keys, theirs is the value kept.
			attributes := slices.Concat(
				static,
				[]attribute.KeyValue{attribute.String(AttrOperation, name), attribute.String(AttrOutcome, how)},
			)

			options[op][result] = []metric.RecordOption{metric.WithAttributeSet(attribute.NewSet(attributes...))}
		}
	}

	return options
}

// durationBoundaries returns the bucket boundaries of the duration
// histogram, in seconds: 1, 2.5 and 5 times every power of ten from 100
// nanoseconds to 10 seconds. A cache operation takes anything from a fraction
// of a microsecond in memory to seconds against a remote backend that is
// timing out, and the default boundaries of OpenTelemetry, made for
// milliseconds, would put every one of them in the first bucket.
func durationBoundaries() []float64 {
	steps := []time.Duration{
		100 * time.Nanosecond, 250 * time.Nanosecond, 500 * time.Nanosecond,
		1 * time.Microsecond, 2500 * time.Nanosecond, 5 * time.Microsecond,
		10 * time.Microsecond, 25 * time.Microsecond, 50 * time.Microsecond,
		100 * time.Microsecond, 250 * time.Microsecond, 500 * time.Microsecond,
		1 * time.Millisecond, 2500 * time.Microsecond, 5 * time.Millisecond,
		10 * time.Millisecond, 25 * time.Millisecond, 50 * time.Millisecond,
		100 * time.Millisecond, 250 * time.Millisecond, 500 * time.Millisecond,
		1 * time.Second, 2500 * time.Millisecond, 5 * time.Second,
		10 * time.Second,
	}

	boundaries := make([]float64, len(steps))
	for i, step := range steps {
		boundaries[i] = step.Seconds()
	}

	return boundaries
}

// readOutcome is the outcome of a read of one key.
func readOutcome(found bool) outcome {
	if found {
		return outcomeHit
	}

	return outcomeMiss
}

// callOutcome is the outcome of a call that reports failure with an error.
func callOutcome(err error) outcome {
	if err != nil {
		return outcomeError
	}

	return outcomeOK
}

// batchOutcome is the outcome of a read of several keys, given how many were
// found and how many were not. A read that asked for nothing missed nothing.
func batchOutcome(found, failed int) outcome {
	switch {
	case failed == 0:
		return outcomeHit
	case found == 0:
		return outcomeMiss
	default:
		return outcomePartial
	}
}
