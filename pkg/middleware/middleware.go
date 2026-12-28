// Package middleware provides middlewares that observe a hypercache.Service:
// each wraps a service, passes every call on and its results back unchanged,
// and reports on the calls its documentation lists.
//
//   - NewLoggingMiddleware and NewSlogLoggingMiddleware log one record for
//     each of those calls.
//   - NewStatsCollectorMiddleware records the duration and the number of the
//     calls in a stats collector.
//   - NewOTelMetricsMiddleware records OpenTelemetry metrics.
//   - NewOTelTracingMiddleware runs the calls inside OpenTelemetry spans, and
//     hands the wrapped service a context that carries the span.
//
// None of them records a cached value. Keys are reduced to their length or
// their number; only the logging middlewares report the keys themselves, and
// only when asked to with WithKeyLogging. The message of an error that a
// call returns is logged, and recorded on its span, as the wrapped service
// worded it.
package middleware
