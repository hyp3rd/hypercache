// Command observability wraps a cache with the OpenTelemetry tracing and
// metrics middleware.
package main

import (
	"context"
	"fmt"
	"os"
	"time"

	"go.opentelemetry.io/otel/attribute"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace/noop"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/pkg/middleware"
)

const (
	cacheCapacity   = 16
	instrumentation = "hypercache/examples"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), hypercache.DefaultTimeout)
	defer cancel()

	cache, err := hypercache.NewInMemoryWithDefaults(ctx, cacheCapacity)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	defer func() {
		stopErr := cache.Stop(ctx)
		if stopErr != nil {
			fmt.Fprintln(os.Stderr, stopErr)
		}
	}()

	// No-op providers keep the example self-contained. Use the providers
	// of the OpenTelemetry SDK in a real program.
	meter := metricnoop.NewMeterProvider().Meter(instrumentation)
	tracer := noop.NewTracerProvider().Tracer(instrumentation)

	// The metrics middleware registers its instruments when it is built,
	// which can fail; build it before wiring anything.
	measured, err := middleware.NewOTelMetricsMiddleware(hypercache.Service(cache), meter)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	// Tracing goes around the metrics: a span then covers the measured call.
	svc := hypercache.ApplyMiddleware(
		measured,
		func(next hypercache.Service) hypercache.Service {
			return middleware.NewOTelTracingMiddleware(next, tracer, middleware.WithCommonAttributes(
				attribute.String("component", "hypercache"),
			))
		},
	)

	err = svc.Set(ctx, "key", "value", time.Minute)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)

		return
	}

	if v, ok := svc.Get(ctx, "key"); ok {
		fmt.Fprintln(os.Stdout, "got:", v)
	}
}
