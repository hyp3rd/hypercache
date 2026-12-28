package middleware

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// The names below are spelled out instead of taken from the constants of the
// package: dashboards and alerts are written against these strings, so a test
// that follows a renamed constant would not notice the contract changing.
const (
	wantDurationMetric   = "hypercache.operation.duration"
	wantKeysMetric       = "hypercache.operation.keys"
	wantItemsMetric      = "hypercache.operation.items"
	wantFailedKeysMetric = "hypercache.operation.failed_keys"
	wantKeySizeMetric    = "hypercache.key.size"

	wantOperationAttr = "cache.operation"
	wantOutcomeAttr   = "cache.outcome"
	wantBackendAttr   = "cache.backend"
)

// errInstrument is the failure of the meter that cannot create instruments.
var errInstrument = errors.New("instrument rejected")

// meteredWith wraps next in the metrics middleware built with opts and makes
// every call appear to take exactly took.
func meteredWith(
	t *testing.T,
	next hypercache.Service,
	took time.Duration,
	opts ...OTelMetricsOption,
) (hypercache.Service, *sdkmetric.ManualReader) {
	t.Helper()

	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	t.Cleanup(func() {
		// The provider has nothing to flush to; a failed shutdown would
		// only hide the result of the test.
		_ = provider.Shutdown(context.Background())
	})

	svc, err := NewOTelMetricsMiddleware(next, provider.Meter("hypercache/test"), opts...)
	require.NoError(t, err)

	mw, ok := svc.(*OTelMetricsMiddleware)
	require.True(t, ok, "the constructor returns a %T", svc)

	mw.elapsed = func(time.Time) time.Duration { return took }

	return svc, reader
}

// seriesFor returns the series of an instrument for one operation and
// outcome, and fails the test when there is not exactly one.
func seriesFor(t *testing.T, metrics map[string]metricdata.Metrics, instrument, operation, how string) series {
	t.Helper()

	require.Contains(t, metrics, instrument)

	var found []series

	for _, one := range seriesOf(t, metrics[instrument]) {
		gotOperation, _ := one.attributes.Value(wantOperationAttr)
		gotOutcome, _ := one.attributes.Value(wantOutcomeAttr)

		if gotOperation.AsString() == operation && gotOutcome.AsString() == how {
			found = append(found, one)
		}
	}

	require.Len(t, found, 1, "series of %s for %s/%s", instrument, operation, how)

	return found[0]
}

func TestOTelMetrics_Instruments(t *testing.T) {
	t.Parallel()

	svc, reader := meteredWith(t, &fakeService{}, time.Millisecond)

	for _, tc := range serviceCalls() {
		require.NoError(t, tc.call(context.Background(), svc))
	}

	metrics := collected(t, reader)

	want := map[string]struct {
		unit        string
		description string
		isFloat     bool
	}{
		wantDurationMetric:   {unit: "s", description: "Duration of cache operations.", isFloat: true},
		wantKeysMetric:       {unit: "{key}", description: "Number of keys passed to a multi-key cache operation."},
		wantItemsMetric:      {unit: "{item}", description: "Number of items a cache operation returned."},
		wantFailedKeysMetric: {unit: "{key}", description: "Number of keys a multi-key read did not return."},
		wantKeySizeMetric:    {unit: "By", description: "Size of the keys written to the cache."},
	}

	require.Len(t, metrics, len(want), "instruments: %v", metricNames(metrics))

	for name, instrument := range want {
		require.Contains(t, metrics, name)

		got := metrics[name]

		assert.Equal(t, instrument.unit, got.Unit, "unit of %s", name)
		assert.Equal(t, instrument.description, got.Description, "description of %s", name)

		if instrument.isFloat {
			assert.IsType(t, metricdata.Histogram[float64]{}, got.Data, "data of %s", name)
		} else {
			assert.IsType(t, metricdata.Histogram[int64]{}, got.Data, "data of %s", name)
		}
	}

	// The exported names are the ones the contract spells out.
	assert.Equal(t, wantDurationMetric, MetricOperationDuration)
	assert.Equal(t, wantKeysMetric, MetricOperationKeys)
	assert.Equal(t, wantItemsMetric, MetricOperationItems)
	assert.Equal(t, wantFailedKeysMetric, MetricOperationFailedKeys)
	assert.Equal(t, wantKeySizeMetric, MetricKeySize)
	assert.Equal(t, wantOperationAttr, AttrOperation)
	assert.Equal(t, wantOutcomeAttr, AttrOutcome)
	assert.Equal(t, wantBackendAttr, AttrBackend)
}

// metricNames returns the names of the collected instruments.
func metricNames(metrics map[string]metricdata.Metrics) []string {
	names := make([]string, 0, len(metrics))
	for name := range metrics {
		names = append(names, name)
	}

	return names
}

// TestOTelMetrics_DurationIsExactInSeconds makes a call take 250 microseconds
// on the clock of the middleware. The histogram has to hold exactly that, in
// seconds, in the bucket that ends at 250 microseconds.
func TestOTelMetrics_DurationIsExactInSeconds(t *testing.T) {
	t.Parallel()

	const took = 250 * time.Microsecond

	svc, reader := meteredWith(t, &fakeService{found: true}, took)

	svc.Get(context.Background(), testKey)

	metrics := collected(t, reader)
	require.Contains(t, metrics, wantDurationMetric)

	data, ok := metrics[wantDurationMetric].Data.(metricdata.Histogram[float64])
	require.True(t, ok)
	require.Len(t, data.DataPoints, 1)

	point := data.DataPoints[0]

	assert.Equal(t, uint64(1), point.Count)
	assert.InDelta(t, 0.00025, point.Sum, 1e-12)

	wantBounds := []float64{
		1e-7, 2.5e-7, 5e-7,
		1e-6, 2.5e-6, 5e-6,
		1e-5, 2.5e-5, 5e-5,
		1e-4, 2.5e-4, 5e-4,
		1e-3, 2.5e-3, 5e-3,
		1e-2, 2.5e-2, 5e-2,
		0.1, 0.25, 0.5,
		1, 2.5, 5,
		10,
	}

	require.Equal(t, wantBounds, point.Bounds)

	// Bucket i holds the values up to and including bound i.
	for i, count := range point.BucketCounts {
		want := uint64(0)
		if i < len(wantBounds) && wantBounds[i] == 2.5e-4 {
			want = 1
		}

		assert.Equal(t, want, count, "bucket %d", i)
	}
}

// TestOTelMetrics_OutcomeOfEveryOperation checks the outcome each operation
// reports for each way it can end.
func TestOTelMetrics_OutcomeOfEveryOperation(t *testing.T) {
	t.Parallel()

	found := map[string]any{testKey: 1, testOtherKey: 2}
	missing := map[string]error{testKey: errBackend, testOtherKey: errBackend}

	tests := []struct {
		name      string
		fake      *fakeService
		operation string
		want      string
	}{
		{name: "Get that finds", fake: &fakeService{found: true}, operation: opGetName, want: wantOutcomeHit},
		{name: "Get that misses", fake: &fakeService{}, operation: opGetName, want: wantOutcomeMiss},
		{name: "GetWithInfo that finds", fake: &fakeService{found: true}, operation: opGetWithInfoName, want: wantOutcomeHit},
		{name: "GetWithInfo that misses", fake: &fakeService{}, operation: opGetWithInfoName, want: wantOutcomeMiss},
		{name: "Set", fake: &fakeService{}, operation: opSetName, want: wantOutcomeOK},
		{name: "Set that fails", fake: &fakeService{err: errBackend}, operation: opSetName, want: wantOutcomeError},
		{name: "GetOrSet", fake: &fakeService{}, operation: opGetOrSetName, want: wantOutcomeOK},
		{name: "GetOrSet that fails", fake: &fakeService{err: errBackend}, operation: opGetOrSetName, want: wantOutcomeError},
		{name: "GetMultiple that finds all", fake: &fakeService{results: found}, operation: opGetMultipleName, want: wantOutcomeHit},
		{
			name:      "GetMultiple that finds some",
			fake:      &fakeService{results: map[string]any{testKey: 1}, failed: map[string]error{testOtherKey: errBackend}},
			operation: opGetMultipleName,
			want:      wantOutcomePartial,
		},
		{name: "GetMultiple that finds none", fake: &fakeService{failed: missing}, operation: opGetMultipleName, want: wantOutcomeMiss},
		{name: "GetMultiple that reports no failure", fake: &fakeService{}, operation: opGetMultipleName, want: wantOutcomeHit},
		{name: "List", fake: &fakeService{}, operation: opListName, want: wantOutcomeOK},
		{name: "List that fails", fake: &fakeService{err: errBackend}, operation: opListName, want: wantOutcomeError},
		{name: "Remove", fake: &fakeService{}, operation: opRemoveName, want: wantOutcomeOK},
		{name: "Remove that fails", fake: &fakeService{err: errBackend}, operation: opRemoveName, want: wantOutcomeError},
		{name: "Clear", fake: &fakeService{}, operation: opClearName, want: wantOutcomeOK},
		{name: "Clear that fails", fake: &fakeService{err: errBackend}, operation: opClearName, want: wantOutcomeError},
	}

	calls := make(map[string]serviceCall)
	for _, call := range serviceCalls() {
		calls[call.operation] = call
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc, reader := meteredWith(t, tc.fake, time.Millisecond)

			// The error, if any, is the fake's own; the outcome is what is
			// under test.
			_ = calls[tc.operation].call(context.Background(), svc)

			metrics := collected(t, reader)
			require.Contains(t, metrics, wantDurationMetric)

			all := seriesOf(t, metrics[wantDurationMetric])
			require.Len(t, all, 1, "one call makes one series")

			got := seriesFor(t, metrics, wantDurationMetric, tc.operation, tc.want)

			assert.Equal(t, uint64(1), got.count)
			assert.InDelta(t, 0.001, got.sum, 1e-12)
		})
	}
}

// TestOTelMetrics_CountsAndSizesAreMeasurements checks that what a call
// carries is measured by instruments of its own.
func TestOTelMetrics_CountsAndSizesAreMeasurements(t *testing.T) {
	t.Parallel()

	fake := &fakeService{
		found:   true,
		items:   make([]*cache.Item, 5),
		results: map[string]any{"a": 1, "b": 2},
		failed:  map[string]error{"c": errBackend},
	}
	svc, reader := meteredWith(t, fake, time.Millisecond)
	ctx := context.Background()

	svc.Get(ctx, "a-key-nobody-measures")
	svc.GetMultiple(ctx, "a", "b", "c")

	require.NoError(t, svc.Remove(ctx, "a", "b", "c", "d"))
	require.NoError(t, svc.Set(ctx, "eleven-byte", "value", time.Minute))

	_, err := svc.GetOrSet(ctx, "seven-b", "value", time.Minute)
	require.NoError(t, err)

	_, err = svc.List(ctx)
	require.NoError(t, err)

	metrics := collected(t, reader)

	tests := []struct {
		instrument string
		operation  string
		outcome    string
		wantSum    float64
	}{
		{instrument: wantKeysMetric, operation: opGetMultipleName, outcome: wantOutcomePartial, wantSum: 3},
		{instrument: wantItemsMetric, operation: opGetMultipleName, outcome: wantOutcomePartial, wantSum: 2},
		{instrument: wantFailedKeysMetric, operation: opGetMultipleName, outcome: wantOutcomePartial, wantSum: 1},
		{instrument: wantKeysMetric, operation: opRemoveName, outcome: wantOutcomeOK, wantSum: 4},
		{instrument: wantItemsMetric, operation: opListName, outcome: wantOutcomeOK, wantSum: 5},
		{instrument: wantKeySizeMetric, operation: opSetName, outcome: wantOutcomeOK, wantSum: 11},
		{instrument: wantKeySizeMetric, operation: opGetOrSetName, outcome: wantOutcomeOK, wantSum: 7},
	}

	for _, tc := range tests {
		got := seriesFor(t, metrics, tc.instrument, tc.operation, tc.outcome)

		assert.Equal(t, uint64(1), got.count, "%s of %s", tc.instrument, tc.operation)
		assert.InDelta(t, tc.wantSum, got.sum, 1e-12, "%s of %s", tc.instrument, tc.operation)
	}

	// Each instrument measures the operations listed above and no other: a
	// read of one key, for one, records nothing but its duration.
	assert.Len(t, seriesOf(t, metrics[wantKeysMetric]), 2)
	assert.Len(t, seriesOf(t, metrics[wantItemsMetric]), 2)
	assert.Len(t, seriesOf(t, metrics[wantFailedKeysMetric]), 1)
	assert.Len(t, seriesOf(t, metrics[wantKeySizeMetric]), 2)
	assert.Len(t, seriesOf(t, metrics[wantDurationMetric]), 6)
}

// TestOTelMetrics_AttributesAreFixed checks that a measurement carries the
// operation, the outcome and what the constructor was given, and nothing
// that depends on the call.
func TestOTelMetrics_AttributesAreFixed(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		opts []OTelMetricsOption
		want map[string]string
	}{
		{name: "no option", want: map[string]string{}},
		{
			name: "backend",
			opts: []OTelMetricsOption{WithMetricsBackend("in-memory")},
			want: map[string]string{wantBackendAttr: "in-memory"},
		},
		{
			name: "backend and static attributes",
			opts: []OTelMetricsOption{
				WithMetricsBackend("redis"),
				WithMetricsAttributes(attribute.String("cache.name", "sessions"), attribute.String("region", "eu")),
			},
			want: map[string]string{wantBackendAttr: "redis", "cache.name": "sessions", "region": "eu"},
		},
		{
			name: "static attribute that claims the key of the operation",
			opts: []OTelMetricsOption{WithMetricsAttributes(attribute.String(wantOperationAttr, "forged"))},
			want: map[string]string{},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc, reader := meteredWith(t, &fakeService{}, time.Millisecond, tc.opts...)

			for _, call := range serviceCalls() {
				require.NoError(t, call.call(context.Background(), svc))
			}

			for name, instrument := range collected(t, reader) {
				for _, one := range seriesOf(t, instrument) {
					assert.Equal(t, tc.want, staticAttributes(t, one), "instrument %s", name)
				}
			}
		})
	}
}

// staticAttributes returns the attributes of a series other than the
// operation and the outcome, which every series must have.
func staticAttributes(t *testing.T, one series) map[string]string {
	t.Helper()

	got := make(map[string]string)
	for _, pair := range one.attributes.ToSlice() {
		got[string(pair.Key)] = pair.Value.AsString()
	}

	require.Contains(t, got, wantOperationAttr)
	require.Contains(t, got, wantOutcomeAttr)
	require.NotEqual(t, "forged", got[wantOperationAttr], "a static attribute replaced the operation")

	delete(got, wantOperationAttr)
	delete(got, wantOutcomeAttr)

	return got
}

// TestOTelMetrics_UnmeasuredMethodsRecordNothing covers the methods the
// middleware only forwards.
func TestOTelMetrics_UnmeasuredMethodsRecordNothing(t *testing.T) {
	t.Parallel()

	svc, reader := meteredWith(t, answeringService(), time.Millisecond)
	ctx := context.Background()

	svc.TriggerEviction(ctx)
	svc.Capacity()
	svc.Allocation()
	svc.Count(ctx)
	svc.GetStats()

	require.ErrorIs(t, svc.Stop(ctx), errBackend)

	assert.Empty(t, collected(t, reader))
}

func TestOTelMetrics_PassesTheResultsThrough(t *testing.T) {
	t.Parallel()

	svc, _ := meteredWith(t, answeringService(), time.Millisecond)

	assertAnswersPassThrough(t, svc)
}

// rejectingMeter is a meter that refuses to create the instrument of one
// name.
type rejectingMeter struct {
	metricnoop.Meter

	rejected string
}

func (m rejectingMeter) Float64Histogram(name string, options ...metric.Float64HistogramOption) (metric.Float64Histogram, error) {
	if name == m.rejected {
		return nil, errInstrument
	}

	histogram, err := m.Meter.Float64Histogram(name, options...)
	if err != nil {
		return nil, fmt.Errorf("no-op histogram %s: %w", name, err)
	}

	return histogram, nil
}

func (m rejectingMeter) Int64Histogram(name string, options ...metric.Int64HistogramOption) (metric.Int64Histogram, error) {
	if name == m.rejected {
		return nil, errInstrument
	}

	histogram, err := m.Meter.Int64Histogram(name, options...)
	if err != nil {
		return nil, fmt.Errorf("no-op histogram %s: %w", name, err)
	}

	return histogram, nil
}

func TestNewOTelMetricsMiddleware_ReportsAnInstrumentItCannotCreate(t *testing.T) {
	t.Parallel()

	for _, name := range []string{wantDurationMetric, wantKeysMetric, wantItemsMetric, wantFailedKeysMetric, wantKeySizeMetric} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			svc, err := NewOTelMetricsMiddleware(&fakeService{}, rejectingMeter{rejected: name})

			require.ErrorIs(t, err, errInstrument)
			require.ErrorContains(t, err, name, "the error names the instrument")
			assert.Nil(t, svc)
		})
	}
}

func TestNewOTelMetricsMiddleware_RejectsANilMeter(t *testing.T) {
	t.Parallel()

	svc, err := NewOTelMetricsMiddleware(&fakeService{}, nil)

	require.ErrorIs(t, err, sentinel.ErrParamCannotBeEmpty)
	assert.Nil(t, svc)
}

// TestOTelMetrics_WorksWithANoopMeter covers the meter an application has
// before it configures OpenTelemetry.
func TestOTelMetrics_WorksWithANoopMeter(t *testing.T) {
	t.Parallel()

	svc, err := NewOTelMetricsMiddleware(answeringService(), metricnoop.NewMeterProvider().Meter("hypercache/test"))
	require.NoError(t, err)

	assertAnswersPassThrough(t, svc)
}
