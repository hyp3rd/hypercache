package middleware

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"testing"
	"time"

	metricnoop "go.opentelemetry.io/otel/metric/noop"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/pkg/stats"
)

const (
	benchKey = "some-cache-key"
	// benchValueSize is the size of the value the Set benchmarks store. It is
	// large enough to show a middleware that touches the value.
	benchValueSize = 4096
	// benchBatchKeys is the number of keys of the multi-key benchmarks.
	benchBatchKeys = 16
)

// formattingLogger is a Logger that always renders its arguments, unlike the
// standard library logger, which skips the work when it writes to io.Discard.
// It shows what a middleware costs with a logger that really formats.
type formattingLogger struct{ out io.Writer }

func (l formattingLogger) Printf(format string, v ...any) {
	fmt.Fprintf(l.out, format, v...)
}

// benchCase is one service to measure: the bare fake or the fake behind one
// middleware.
type benchCase struct {
	name string
	svc  hypercache.Service
}

// benchCases wraps one fake service in every middleware of the package, each
// in the configurations that change its cost.
func benchCases(b *testing.B) []benchCase {
	b.Helper()

	base := &fakeService{value: 1, found: true}

	sdkMeter := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewManualReader())).Meter("bench")

	metricsSDK, err := NewOTelMetricsMiddleware(base, sdkMeter)
	if err != nil {
		b.Fatalf("metrics middleware (sdk meter): %v", err)
	}

	metricsNoop, err := NewOTelMetricsMiddleware(base, metricnoop.NewMeterProvider().Meter("bench"))
	if err != nil {
		b.Fatalf("metrics middleware (noop meter): %v", err)
	}

	neverSampled := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.NeverSample())).Tracer("bench")
	alwaysSampled := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample())).Tracer("bench")

	// The null device takes real writes, one system call each, which is
	// what a logger costs once it has somewhere to write to.
	null, err := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	if err != nil {
		b.Fatalf("open %s: %v", os.DevNull, err)
	}

	b.Cleanup(func() { _ = null.Close() })

	return []benchCase{
		{name: "baseline", svc: base},
		{name: "logging/std-discard", svc: NewLoggingMiddleware(base, log.New(io.Discard, "", 0))},
		{name: "logging/formatting", svc: NewLoggingMiddleware(base, formattingLogger{out: io.Discard})},
		{name: "logging/std-null-device", svc: NewLoggingMiddleware(base, log.New(null, "", log.LstdFlags))},
		{name: "stats", svc: NewStatsCollectorMiddleware(base, stats.NewHistogramStatsCollector())},
		{name: "otel-metrics/sdk", svc: metricsSDK},
		{name: "otel-metrics/noop", svc: metricsNoop},
		{name: "otel-tracing/noop", svc: NewOTelTracingMiddleware(base, noop.NewTracerProvider().Tracer("bench"))},
		{name: "otel-tracing/sdk-never-sampled", svc: NewOTelTracingMiddleware(base, neverSampled)},
		{name: "otel-tracing/sdk-always-sampled", svc: NewOTelTracingMiddleware(base, alwaysSampled)},
	}
}

// BenchmarkMiddlewareGet measures what each middleware adds to a Get. The
// baseline case is the cost of the fake service alone.
func BenchmarkMiddlewareGet(b *testing.B) {
	ctx := context.Background()

	for _, bc := range benchCases(b) {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				bc.svc.Get(ctx, benchKey)
			}
		})
	}
}

// BenchmarkMiddlewareSet measures what each middleware adds to a Set of a
// 4 KiB value.
func BenchmarkMiddlewareSet(b *testing.B) {
	ctx := context.Background()
	value := strings.Repeat("x", benchValueSize)

	for _, bc := range benchCases(b) {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				_ = bc.svc.Set(ctx, benchKey, value, time.Minute)
			}
		})
	}
}

// BenchmarkMiddlewareGetMultiple measures what each middleware adds to a read
// of sixteen keys.
func BenchmarkMiddlewareGetMultiple(b *testing.B) {
	ctx := context.Background()

	keys := make([]string, benchBatchKeys)
	for i := range keys {
		keys[i] = fmt.Sprintf("%s-%d", benchKey, i)
	}

	for _, bc := range benchCases(b) {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				bc.svc.GetMultiple(ctx, keys...)
			}
		})
	}
}

// BenchmarkMiddlewareGetParallel measures a Get through each middleware with
// every goroutine calling at once, which is where shared state shows.
func BenchmarkMiddlewareGetParallel(b *testing.B) {
	ctx := context.Background()

	for _, bc := range benchCases(b) {
		b.Run(bc.name, func(b *testing.B) {
			b.ReportAllocs()

			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					bc.svc.Get(ctx, benchKey)
				}
			})
		})
	}
}
