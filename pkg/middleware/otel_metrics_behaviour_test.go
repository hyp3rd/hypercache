package middleware

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/hyp3rd/hypercache"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// The tests in this file state what any metrics middleware has to get right,
// without naming an instrument: they look at everything the middleware
// records. They hold for whatever the instruments are called.

// overflowAttribute is the attribute the SDK puts on the series it folds
// every further attribute set into once an instrument has too many.
const overflowAttribute = "otel.metric.overflow"

// seriesBound is the most series one instrument may produce in these tests:
// well above the number of operations times the number of outcomes, and far
// below what an attribute that carries a measurement produces.
const seriesBound = 64

// meteredService wraps a fake service in the metrics middleware and returns
// it with the reader that collects what the middleware records.
func meteredService(t *testing.T, next hypercache.Service) (hypercache.Service, *sdkmetric.ManualReader) {
	t.Helper()

	reader := sdkmetric.NewManualReader()
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))

	t.Cleanup(func() {
		// The provider has nothing to flush to; a failed shutdown would
		// only hide the result of the test.
		_ = provider.Shutdown(context.Background())
	})

	svc, err := NewOTelMetricsMiddleware(next, provider.Meter("hypercache/test"))
	require.NoError(t, err)

	return svc, reader
}

// collected returns the metrics the reader holds, keyed by instrument name.
func collected(t *testing.T, reader *sdkmetric.ManualReader) map[string]metricdata.Metrics {
	t.Helper()

	var resource metricdata.ResourceMetrics

	require.NoError(t, reader.Collect(context.Background(), &resource))

	byName := make(map[string]metricdata.Metrics)

	for _, scope := range resource.ScopeMetrics {
		for _, metrics := range scope.Metrics {
			byName[metrics.Name] = metrics
		}
	}

	return byName
}

// series is one time series of an instrument: its attributes and, where the
// instrument has them, the number of measurements and their sum.
type series struct {
	attributes attribute.Set
	count      uint64
	sum        float64
}

// seriesOf flattens the data of an instrument of any kind into its series.
func seriesOf(t *testing.T, metrics metricdata.Metrics) []series {
	t.Helper()

	var out []series

	switch data := metrics.Data.(type) {
	case metricdata.Histogram[float64]:
		for _, point := range data.DataPoints {
			out = append(out, series{attributes: point.Attributes, count: point.Count, sum: point.Sum})
		}

	case metricdata.Histogram[int64]:
		for _, point := range data.DataPoints {
			out = append(out, series{attributes: point.Attributes, count: point.Count, sum: float64(point.Sum)})
		}

	case metricdata.Sum[int64]:
		for _, point := range data.DataPoints {
			out = append(out, series{attributes: point.Attributes, sum: float64(point.Value)})
		}

	case metricdata.Sum[float64]:
		for _, point := range data.DataPoints {
			out = append(out, series{attributes: point.Attributes, sum: point.Value})
		}

	default:
		t.Fatalf("instrument %q has data of the unexpected type %T", metrics.Name, metrics.Data)
	}

	return out
}

// TestOTelMetrics_ShortCallsAreNotRecordedAsZero makes calls that each take a
// few hundred microseconds. Every histogram of a duration has to show that
// time: a middleware that rounds to whole milliseconds records nothing.
func TestOTelMetrics_ShortCallsAreNotRecordedAsZero(t *testing.T) {
	t.Parallel()

	const (
		calls   = 20
		busyFor = 300 * time.Microsecond
	)

	svc, reader := meteredService(t, &fakeService{found: true, busyFor: busyFor})

	for range calls {
		svc.Get(context.Background(), testKey)
	}

	durations := 0

	for name, metrics := range collected(t, reader) {
		data, ok := metrics.Data.(metricdata.Histogram[float64])
		if !ok {
			continue
		}

		durations++

		for _, point := range data.DataPoints {
			assert.Positive(t, point.Sum, "histogram %q recorded no time for %d calls of at least %v each", name, point.Count, busyFor)
		}
	}

	assert.Positive(t, durations, "the middleware records no duration at all")
}

// TestOTelMetrics_SeriesStayBounded varies everything a caller can vary: the
// length of the key, the number of keys, the number of items that come back.
// None of that may multiply the series: a measurement that is recorded as an
// attribute gives every distinct value a series of its own, until the SDK
// gives up and folds the rest into one overflow series.
func TestOTelMetrics_SeriesStayBounded(t *testing.T) {
	t.Parallel()

	// variations is the number of distinct values each measurement takes: far
	// more than seriesBound, so that one attribute per value cannot pass.
	const variations = 150

	fake := &fakeService{found: true}
	svc, reader := meteredService(t, fake)
	ctx := context.Background()

	for length := 1; length <= variations; length++ {
		key := strings.Repeat("k", length)

		svc.Get(ctx, key)
		svc.GetWithInfo(ctx, key)

		_ = svc.Set(ctx, key, length, time.Minute)
		_, _ = svc.GetOrSet(ctx, key, length, time.Minute)
	}

	for count := 1; count <= variations; count++ {
		keys := make([]string, count)
		for i := range keys {
			keys[i] = fmt.Sprintf("key-%d", i)
		}

		fake.items = make([]*cache.Item, count)

		svc.GetMultiple(ctx, keys...)

		_ = svc.Remove(ctx, keys...)
		_, _ = svc.List(ctx)
	}

	metrics := collected(t, reader)
	require.NotEmpty(t, metrics)

	for name, instrument := range metrics {
		all := seriesOf(t, instrument)

		assert.LessOrEqual(t, len(all), seriesBound, "instrument %q has %d series", name, len(all))

		for _, one := range all {
			_, overflowed := one.attributes.Value(overflowAttribute)

			assert.False(t, overflowed, "instrument %q ran out of series and dropped measurements into the overflow series", name)
		}
	}
}

// TestOTelMetrics_FailuresAreTellableFromSuccesses makes calls that fail and
// calls that succeed. Some instrument has to tell the two apart: without
// that, an error rate cannot be derived from the metrics.
func TestOTelMetrics_FailuresAreTellableFromSuccesses(t *testing.T) {
	t.Parallel()

	const (
		failures  = 7
		successes = 3
	)

	fake := &fakeService{err: errBackend}
	svc, reader := meteredService(t, fake)
	ctx := context.Background()

	for range failures {
		require.ErrorIs(t, svc.Set(ctx, testKey, "value", time.Minute), errBackend)
	}

	fake.err = nil

	for range successes {
		require.NoError(t, svc.Set(ctx, testKey, "value", time.Minute))
	}

	for _, instrument := range collected(t, reader) {
		counts := make(map[uint64]bool)

		for _, one := range seriesOf(t, instrument) {
			if one.count > 0 {
				counts[one.count] = true
			}
		}

		if counts[failures] && counts[successes] {
			return
		}
	}

	t.Fatal("no instrument tells failed calls from successful ones")
}

// TestOTelMetrics_NeverRecordsKeysOrValues looks for the keys and the values
// of the calls in everything the middleware records.
func TestOTelMetrics_NeverRecordsKeysOrValues(t *testing.T) {
	t.Parallel()

	const secondKey = "other:" + privateKey

	svc, reader := meteredService(t, &fakeService{
		found:   true,
		value:   secret,
		results: map[string]any{privateKey: secret},
		failed:  map[string]error{secondKey: errBackend},
	})
	ctx := context.Background()

	svc.Get(ctx, privateKey)
	svc.GetWithInfo(ctx, privateKey)
	svc.GetMultiple(ctx, privateKey, secondKey)

	_ = svc.Set(ctx, privateKey, secret, time.Minute)
	_, _ = svc.GetOrSet(ctx, privateKey, secret, time.Minute)
	_ = svc.Remove(ctx, privateKey)
	_, _ = svc.List(ctx)

	metrics := collected(t, reader)
	require.NotEmpty(t, metrics)

	for name, instrument := range metrics {
		recorded := everythingRecorded(t, instrument)

		assert.NotContains(t, recorded, privateKey, "instrument %q", name)
		assert.NotContains(t, recorded, privateUser, "instrument %q", name)
		assert.NotContains(t, recorded, secret, "instrument %q", name)
	}
}

// everythingRecorded returns, as one string, all the text an instrument
// carries: its name, description and unit and the attributes of its series.
func everythingRecorded(t *testing.T, instrument metricdata.Metrics) string {
	t.Helper()

	var recorded strings.Builder

	recorded.WriteString(instrument.Name + " " + instrument.Description + " " + instrument.Unit)

	for _, one := range seriesOf(t, instrument) {
		for _, pair := range one.attributes.ToSlice() {
			recorded.WriteString(" " + string(pair.Key) + "=" + pair.Value.String())
		}
	}

	return recorded.String()
}
