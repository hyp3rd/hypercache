package middleware

import (
	"context"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/internal/telemetry/attrs"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
	"github.com/hyp3rd/hypercache/pkg/stats"
)

// spanNamePrefix comes before the name of the operation in the name of a
// span.
const spanNamePrefix = "hypercache."

// The names of the spans. They are constants so that starting a span does
// not have to build its name.
const (
	spanGet             = spanNamePrefix + operationGet
	spanSet             = spanNamePrefix + operationSet
	spanGetOrSet        = spanNamePrefix + operationGetOrSet
	spanGetWithInfo     = spanNamePrefix + operationGetWithInfo
	spanGetMultiple     = spanNamePrefix + operationGetMultiple
	spanList            = spanNamePrefix + operationList
	spanRemove          = spanNamePrefix + operationRemove
	spanClear           = spanNamePrefix + operationClear
	spanTriggerEviction = spanNamePrefix + operationTriggerEviction
	spanStop            = spanNamePrefix + operationStop
)

const (
	// attrHit tells whether a read found its key.
	attrHit = "hit"
	// attrItemsCount is the number of items a List returned.
	attrItemsCount = "items.count"
)

// OTelTracingMiddleware wraps hypercache.Service methods with OpenTelemetry
// spans: Get, Set, GetOrSet, GetWithInfo, GetMultiple, List, Remove, Clear,
// TriggerEviction and Stop each run inside a span of their own. Capacity,
// Allocation, Count and GetStats are forwarded as they are.
//
// The wrapped service is called with the context the tracer returns, which
// carries the span: a span the service starts from any other context is not
// a child of the span of the operation.
//
// A call that returns an error records it on the span and sets the status of
// the span to Error; a call that succeeds, a read that misses included,
// leaves the status unset.
//
// The middleware puts the length of a key on a span, never the key or the
// value. The message of an error is recorded as the wrapped service worded
// it.
type OTelTracingMiddleware struct {
	next   hypercache.Service
	tracer trace.Tracer
	// static attributes applied to all spans
	commonAttrs []attribute.KeyValue
	// startOptions are the options every span starts with. They are built
	// once, because they are the same for every call.
	startOptions []trace.SpanStartOption
}

// OTelTracingOption allows configuring the tracing middleware.
type OTelTracingOption func(*OTelTracingMiddleware)

// WithCommonAttributes sets attributes applied to all spans.
func WithCommonAttributes(attributes ...attribute.KeyValue) OTelTracingOption {
	return func(m *OTelTracingMiddleware) { m.commonAttrs = append(m.commonAttrs, attributes...) }
}

// NewOTelTracingMiddleware creates a tracing middleware.
func NewOTelTracingMiddleware(next hypercache.Service, tracer trace.Tracer, opts ...OTelTracingOption) hypercache.Service {
	mw := &OTelTracingMiddleware{next: next, tracer: tracer}
	for _, o := range opts {
		o(mw)
	}

	mw.startOptions = []trace.SpanStartOption{trace.WithSpanKind(trace.SpanKindInternal)}
	if len(mw.commonAttrs) > 0 {
		mw.startOptions = append(mw.startOptions, trace.WithAttributes(mw.commonAttrs...))
	}

	return mw
}

// Get implements Service.Get with tracing.
func (mw OTelTracingMiddleware) Get(ctx context.Context, key string) (any, bool) {
	ctx, span := mw.tracer.Start(ctx, spanGet, mw.startOptions...)
	defer span.End()

	value, found := mw.next.Get(ctx, key)

	if span.IsRecording() {
		span.SetAttributes(attribute.Int(attrs.AttrKeyLength, len(key)), attribute.Bool(attrHit, found))
	}

	return value, found
}

// Set implements Service.Set with tracing.
func (mw OTelTracingMiddleware) Set(ctx context.Context, key string, value any, expiration time.Duration) error {
	ctx, span := mw.tracer.Start(ctx, spanSet, mw.startOptions...)
	defer span.End()

	err := mw.next.Set(ctx, key, value, expiration)

	describeWrite(span, key, expiration)
	recordFailure(span, err)

	return err
}

// GetOrSet implements Service.GetOrSet with tracing.
func (mw OTelTracingMiddleware) GetOrSet(ctx context.Context, key string, value any, expiration time.Duration) (any, error) {
	ctx, span := mw.tracer.Start(ctx, spanGetOrSet, mw.startOptions...)
	defer span.End()

	stored, err := mw.next.GetOrSet(ctx, key, value, expiration)

	describeWrite(span, key, expiration)
	recordFailure(span, err)

	return stored, err
}

// GetWithInfo implements Service.GetWithInfo with tracing.
func (mw OTelTracingMiddleware) GetWithInfo(ctx context.Context, key string) (*cache.Item, bool) {
	ctx, span := mw.tracer.Start(ctx, spanGetWithInfo, mw.startOptions...)
	defer span.End()

	item, found := mw.next.GetWithInfo(ctx, key)

	if span.IsRecording() {
		span.SetAttributes(attribute.Int(attrs.AttrKeyLength, len(key)), attribute.Bool(attrHit, found))
	}

	return item, found
}

// GetMultiple implements Service.GetMultiple with tracing.
func (mw OTelTracingMiddleware) GetMultiple(ctx context.Context, keys ...string) (map[string]any, map[string]error) {
	ctx, span := mw.tracer.Start(ctx, spanGetMultiple, mw.startOptions...)
	defer span.End()

	found, failed := mw.next.GetMultiple(ctx, keys...)

	if span.IsRecording() {
		span.SetAttributes(
			attribute.Int(attrs.AttrKeysCount, len(keys)),
			attribute.Int(attrs.AttrResultCount, len(found)),
			attribute.Int(attrs.AttrFailedCount, len(failed)),
		)
	}

	return found, failed
}

// List implements Service.List with tracing.
func (mw OTelTracingMiddleware) List(ctx context.Context, filters ...backend.IFilter) ([]*cache.Item, error) {
	ctx, span := mw.tracer.Start(ctx, spanList, mw.startOptions...)
	defer span.End()

	items, err := mw.next.List(ctx, filters...)

	// A List that fails without a result has no number of items to report.
	if (err == nil || items != nil) && span.IsRecording() {
		span.SetAttributes(attribute.Int(attrItemsCount, len(items)))
	}

	recordFailure(span, err)

	return items, err
}

// Remove implements Service.Remove with tracing.
func (mw OTelTracingMiddleware) Remove(ctx context.Context, keys ...string) error {
	ctx, span := mw.tracer.Start(ctx, spanRemove, mw.startOptions...)
	defer span.End()

	err := mw.next.Remove(ctx, keys...)

	if span.IsRecording() {
		span.SetAttributes(attribute.Int(attrs.AttrKeysCount, len(keys)))
	}

	recordFailure(span, err)

	return err
}

// Clear implements Service.Clear with tracing.
func (mw OTelTracingMiddleware) Clear(ctx context.Context) error {
	ctx, span := mw.tracer.Start(ctx, spanClear, mw.startOptions...)
	defer span.End()

	err := mw.next.Clear(ctx)

	recordFailure(span, err)

	return err
}

// Capacity returns cache capacity.
func (mw OTelTracingMiddleware) Capacity() int { return mw.next.Capacity() }

// Allocation returns allocated size.
func (mw OTelTracingMiddleware) Allocation() int64 { return mw.next.Allocation() }

// Count returns items count.
func (mw OTelTracingMiddleware) Count(ctx context.Context) int { return mw.next.Count(ctx) }

// TriggerEviction triggers eviction with a span.
func (mw OTelTracingMiddleware) TriggerEviction(ctx context.Context) {
	ctx, span := mw.tracer.Start(ctx, spanTriggerEviction, mw.startOptions...)
	defer span.End()

	mw.next.TriggerEviction(ctx)
}

// Stop stops the service with a span.
func (mw OTelTracingMiddleware) Stop(ctx context.Context) error {
	ctx, span := mw.tracer.Start(ctx, spanStop, mw.startOptions...)
	defer span.End()

	err := mw.next.Stop(ctx)

	recordFailure(span, err)

	return err
}

// GetStats returns stats.
func (mw OTelTracingMiddleware) GetStats() stats.Stats { return mw.next.GetStats() }

// describeWrite sets the attributes of a span that stores a key.
func describeWrite(span trace.Span, key string, expiration time.Duration) {
	// A span that is not recorded keeps no attributes; building them would
	// be work, and an allocation, for nothing.
	if !span.IsRecording() {
		return
	}

	span.SetAttributes(
		attribute.Int(attrs.AttrKeyLength, len(key)),
		attribute.Int64(attrs.AttrExpirationMS, expiration.Milliseconds()),
	)
}

// recordFailure marks a span as failed when its operation returned an error.
// The error is recorded as an event, and the status is what makes the span
// count as a failure where traces are searched, sampled or turned into error
// rates.
func recordFailure(span trace.Span, err error) {
	if err == nil {
		return
	}

	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}
