package middleware

import (
	"context"
	"log/slog"
	"strconv"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache"
)

// countingWriter is where the benchmarks send their log output. It takes
// every write, so the handlers do all of their work, and keeps nothing.
type countingWriter struct{ written int }

func (w *countingWriter) Write(p []byte) (int, error) {
	w.written += len(p)

	return len(p), nil
}

// BenchmarkSlogLogging measures the logging middleware over slog, for a read,
// a write and a removal of sixteen keys, with loggers that take the records
// and with loggers that do not.
func BenchmarkSlogLogging(b *testing.B) {
	base := &fakeService{value: 1, found: true}
	debug := &slog.HandlerOptions{Level: slog.LevelDebug}
	out := &countingWriter{}

	cases := []benchCase{
		// The default level of a logger is info: the records of successful
		// calls, which are debug records, are not built. That holds with key
		// logging too, where a record would need copies of the keys.
		{name: "not-enabled", svc: NewSlogLoggingMiddleware(base, slog.New(slog.NewTextHandler(out, nil)))},
		{name: "not-enabled-with-keys", svc: NewSlogLoggingMiddleware(base, slog.New(slog.NewTextHandler(out, nil)), WithKeyLogging())},
		{name: "text", svc: NewSlogLoggingMiddleware(base, slog.New(slog.NewTextHandler(out, debug)))},
		{name: "json", svc: NewSlogLoggingMiddleware(base, slog.New(slog.NewJSONHandler(out, debug)))},
		{name: "json-with-keys", svc: NewSlogLoggingMiddleware(base, slog.New(slog.NewJSONHandler(out, debug)), WithKeyLogging())},
	}

	ctx := context.Background()

	keys := make([]string, benchBatchKeys)
	for i := range keys {
		keys[i] = benchKey + "-" + strconv.Itoa(i)
	}

	operations := []struct {
		name string
		call func(svc hypercache.Service)
	}{
		{name: "Get", call: func(svc hypercache.Service) { svc.Get(ctx, benchKey) }},
		{name: "Set", call: func(svc hypercache.Service) { _ = svc.Set(ctx, benchKey, 1, time.Minute) }},
		{name: "Remove", call: func(svc hypercache.Service) { _ = svc.Remove(ctx, keys...) }},
	}

	for _, operation := range operations {
		for _, bc := range cases {
			b.Run(operation.name+"/"+bc.name, func(b *testing.B) {
				b.ReportAllocs()

				for b.Loop() {
					operation.call(bc.svc)
				}
			})
		}
	}
}
