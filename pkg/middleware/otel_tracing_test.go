package middleware

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/hyp3rd/hypercache"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// spanPrefix is what the middleware puts before the name of the operation to
// name its spans.
const spanPrefix = "hypercache."

// tracedService wraps a fake service in the tracing middleware. Every span
// the middleware and the fake end is kept by the returned recorder.
func tracedService(
	t *testing.T,
	next hypercache.Service,
	opts ...OTelTracingOption,
) (hypercache.Service, trace.Tracer, *tracetest.SpanRecorder) {
	t.Helper()

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))

	t.Cleanup(func() {
		// Nothing is exported; a failed shutdown would only hide the
		// result of the test.
		_ = provider.Shutdown(context.Background())
	})

	tracer := provider.Tracer("hypercache/test")

	return NewOTelTracingMiddleware(next, tracer, opts...), tracer, recorder
}

// serviceCall is one call of a hypercache.Service method, under the name of
// that method.
type serviceCall struct {
	operation string
	// canFail tells whether the method returns an error.
	canFail bool
	call    func(ctx context.Context, svc hypercache.Service) error
}

// serviceCalls lists one call of every method a middleware instruments.
func serviceCalls() []serviceCall {
	return []serviceCall{
		{operation: opGetName, call: func(ctx context.Context, svc hypercache.Service) error {
			svc.Get(ctx, testKey)

			return nil
		}},
		{operation: opSetName, canFail: true, call: func(ctx context.Context, svc hypercache.Service) error {
			return svc.Set(ctx, testKey, "value", time.Minute)
		}},
		{operation: opGetOrSetName, canFail: true, call: func(ctx context.Context, svc hypercache.Service) error {
			_, err := svc.GetOrSet(ctx, testKey, "value", time.Minute)

			return err
		}},
		{operation: opGetWithInfoName, call: func(ctx context.Context, svc hypercache.Service) error {
			svc.GetWithInfo(ctx, testKey)

			return nil
		}},
		{operation: opGetMultipleName, call: func(ctx context.Context, svc hypercache.Service) error {
			svc.GetMultiple(ctx, testKey, testOtherKey)

			return nil
		}},
		{operation: opListName, canFail: true, call: func(ctx context.Context, svc hypercache.Service) error {
			_, err := svc.List(ctx)

			return err
		}},
		{operation: opRemoveName, canFail: true, call: func(ctx context.Context, svc hypercache.Service) error {
			return svc.Remove(ctx, testKey, testOtherKey)
		}},
		{operation: opClearName, canFail: true, call: func(ctx context.Context, svc hypercache.Service) error {
			return svc.Clear(ctx)
		}},
		{operation: opTriggerEvictionName, call: func(ctx context.Context, svc hypercache.Service) error {
			svc.TriggerEviction(ctx)

			return nil
		}},
		{operation: opStopName, canFail: true, call: func(ctx context.Context, svc hypercache.Service) error {
			return svc.Stop(ctx)
		}},
	}
}

// endedSpan returns the span with the given name among those the recorder
// holds, and fails the test when there is not exactly one.
func endedSpan(t *testing.T, recorder *tracetest.SpanRecorder, name string) sdktrace.ReadOnlySpan {
	t.Helper()

	var found []sdktrace.ReadOnlySpan

	for _, span := range recorder.Ended() {
		if span.Name() == name {
			found = append(found, span)
		}
	}

	require.Len(t, found, 1, "spans named %q", name)

	return found[0]
}

// spanAttributes returns the attributes of a span by key.
func spanAttributes(span sdktrace.ReadOnlySpan) map[string]attribute.Value {
	byKey := make(map[string]attribute.Value)

	for _, pair := range span.Attributes() {
		byKey[string(pair.Key)] = pair.Value
	}

	return byKey
}

// TestOTelTracing_FailedCallsEndInError makes every method that can fail do
// so. Its span has to say that: a span without an error status counts as a
// success wherever traces are searched or sampled by status.
func TestOTelTracing_FailedCallsEndInError(t *testing.T) {
	t.Parallel()

	for _, tc := range serviceCalls() {
		if !tc.canFail {
			continue
		}

		t.Run(tc.operation, func(t *testing.T) {
			t.Parallel()

			svc, _, recorder := tracedService(t, &fakeService{err: errBackend})

			require.ErrorIs(t, tc.call(context.Background(), svc), errBackend, "the middleware hands the error back")

			span := endedSpan(t, recorder, spanPrefix+tc.operation)

			assert.Equal(t, codes.Error, span.Status().Code)
			assert.Equal(t, errBackend.Error(), span.Status().Description)

			require.Len(t, span.Events(), 1, "the error is recorded as an event of the span")
			assert.Equal(t, "exception", span.Events()[0].Name)
		})
	}
}

// TestOTelTracing_SuccessfulCallsLeaveTheStatusUnset checks that a call that
// succeeds, a read that misses included, is not marked as an error.
func TestOTelTracing_SuccessfulCallsLeaveTheStatusUnset(t *testing.T) {
	t.Parallel()

	for _, tc := range serviceCalls() {
		t.Run(tc.operation, func(t *testing.T) {
			t.Parallel()

			svc, _, recorder := tracedService(t, &fakeService{})

			require.NoError(t, tc.call(context.Background(), svc))

			span := endedSpan(t, recorder, spanPrefix+tc.operation)

			assert.Equal(t, codes.Unset, span.Status().Code)
			assert.Empty(t, span.Events())
			assert.Equal(t, trace.SpanKindInternal, span.SpanKind())
		})
	}
}

// TestOTelTracing_WrappedServiceRunsInsideTheSpan checks, for every method,
// that the context the wrapped service receives carries the span of the
// middleware. A span the service starts from that context is then a child of
// it; without it the spans of a backend would float free of the operation
// that caused them.
func TestOTelTracing_WrappedServiceRunsInsideTheSpan(t *testing.T) {
	t.Parallel()

	for _, tc := range serviceCalls() {
		t.Run(tc.operation, func(t *testing.T) {
			t.Parallel()

			fake := &fakeService{}
			svc, tracer, recorder := tracedService(t, fake)

			var inside trace.SpanContext

			fake.observe = func(ctx context.Context, operation string) {
				inside = trace.SpanContextFromContext(ctx)

				// What a backend does: a span of its own for its part.
				_, child := tracer.Start(ctx, "backend."+operation)
				child.End()
			}

			ctx, caller := tracer.Start(context.Background(), "caller")

			require.NoError(t, tc.call(ctx, svc))
			caller.End()

			span := endedSpan(t, recorder, spanPrefix+tc.operation)
			child := endedSpan(t, recorder, "backend."+tc.operation)

			require.True(t, inside.IsValid(), "the wrapped service received no span")
			assert.Equal(t, span.SpanContext().SpanID(), inside.SpanID(), "the wrapped service received another span than the middleware's")
			assert.Equal(t, span.SpanContext().SpanID(), child.Parent().SpanID(), "the span of the backend is not a child of the middleware's")
			assert.Equal(t, caller.SpanContext().SpanID(), span.Parent().SpanID(), "the span of the middleware is not a child of the caller's")
			assert.Equal(t, caller.SpanContext().TraceID(), child.SpanContext().TraceID())
		})
	}
}

// TestOTelTracing_SpanAttributes pins the attributes of the spans, which
// dashboards and trace queries rely on.
func TestOTelTracing_SpanAttributes(t *testing.T) {
	t.Parallel()

	fake := &fakeService{
		found:   true,
		items:   make([]*cache.Item, 5),
		results: map[string]any{testKey: 1},
		failed:  map[string]error{testOtherKey: errBackend},
	}
	svc, _, recorder := tracedService(t, fake, WithCommonAttributes(attribute.String("component", "hypercache")))

	for _, tc := range serviceCalls() {
		require.NoError(t, tc.call(context.Background(), svc))
	}

	keyLength := int64(len(testKey))

	want := map[string]map[string]any{
		opGetName:             {spanAttrKeyLength: keyLength, spanAttrHit: true},
		opSetName:             {spanAttrKeyLength: keyLength, spanAttrExpirationMS: int64(60_000)},
		opGetOrSetName:        {spanAttrKeyLength: keyLength, spanAttrExpirationMS: int64(60_000)},
		opGetWithInfoName:     {spanAttrKeyLength: keyLength, spanAttrHit: true},
		opGetMultipleName:     {spanAttrKeysCount: int64(2), spanAttrResultCount: int64(1), spanAttrFailedCount: int64(1)},
		opListName:            {spanAttrItemsCount: int64(5)},
		opRemoveName:          {spanAttrKeysCount: int64(2)},
		opClearName:           {},
		opTriggerEvictionName: {},
		opStopName:            {},
	}

	for operation, attributes := range want {
		got := spanAttributes(endedSpan(t, recorder, spanPrefix+operation))

		require.Contains(t, got, "component", "span of %s", operation)
		assert.Equal(t, "hypercache", got["component"].AsString(), "span of %s", operation)
		assert.Len(t, got, len(attributes)+1, "span of %s has attributes %v", operation, got)

		for key, value := range attributes {
			require.Contains(t, got, key, "span of %s", operation)
			assert.Equal(t, value, got[key].AsInterface(), "attribute %s of the span of %s", key, operation)
		}
	}
}

// TestOTelTracing_ListReportsHowManyItems checks that a List that succeeds
// says how many items it returned, none included, and that a List that fails
// without a result says nothing about one.
func TestOTelTracing_ListReportsHowManyItems(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		fake      *fakeService
		wantCount any
	}{
		{name: "no result", fake: &fakeService{}, wantCount: int64(0)},
		{name: "empty result", fake: &fakeService{items: []*cache.Item{}}, wantCount: int64(0)},
		{name: "three items", fake: &fakeService{items: make([]*cache.Item, 3)}, wantCount: int64(3)},
		{name: "failure without a result", fake: &fakeService{err: errBackend}},
		{name: "failure with a partial result", fake: &fakeService{err: errBackend, items: make([]*cache.Item, 2)}, wantCount: int64(2)},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			svc, _, recorder := tracedService(t, tc.fake)

			// The error, if any, is the fake's own; the attribute is what
			// is under test.
			_, _ = svc.List(context.Background())

			got := spanAttributes(endedSpan(t, recorder, spanPrefix+opListName))

			if tc.wantCount == nil {
				assert.NotContains(t, got, spanAttrItemsCount)

				return
			}

			require.Contains(t, got, spanAttrItemsCount)
			assert.Equal(t, tc.wantCount, got[spanAttrItemsCount].AsInterface())
		})
	}
}

// TestOTelTracing_NeverRecordsKeysOrValues looks for the keys and the values
// of the calls in everything the spans carry.
func TestOTelTracing_NeverRecordsKeysOrValues(t *testing.T) {
	t.Parallel()

	svc, _, recorder := tracedService(t, &fakeService{found: true, value: secret, results: map[string]any{privateKey: secret}})
	ctx := context.Background()

	svc.Get(ctx, privateKey)
	svc.GetWithInfo(ctx, privateKey)
	svc.GetMultiple(ctx, privateKey)

	_ = svc.Set(ctx, privateKey, secret, time.Minute)
	_, _ = svc.GetOrSet(ctx, privateKey, secret, time.Minute)
	_ = svc.Remove(ctx, privateKey)

	require.NotEmpty(t, recorder.Ended())

	for _, span := range recorder.Ended() {
		var recorded strings.Builder

		recorded.WriteString(span.Name())
		recorded.WriteString(span.Status().Description)

		for _, pair := range span.Attributes() {
			recorded.WriteString(" " + string(pair.Key) + "=" + pair.Value.String())
		}

		assert.NotContains(t, recorded.String(), privateKey, "span %q", span.Name())
		assert.NotContains(t, recorded.String(), privateUser, "span %q", span.Name())
		assert.NotContains(t, recorded.String(), secret, "span %q", span.Name())
	}
}

// TestOTelTracing_PassesTheResultsThrough checks that the middleware returns
// what the wrapped service returns.
func TestOTelTracing_PassesTheResultsThrough(t *testing.T) {
	t.Parallel()

	svc, _, _ := tracedService(t, answeringService())

	assertAnswersPassThrough(t, svc)
}
