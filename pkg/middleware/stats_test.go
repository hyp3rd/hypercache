package middleware

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache/pkg/stats"
)

// TestStatsCollector_RecordsEveryOperation checks the two statistics each
// operation leaves in the collector: how long it took and that it happened.
func TestStatsCollector_RecordsEveryOperation(t *testing.T) {
	t.Parallel()

	names := map[string]string{
		opGetName:             "hypercache_get",
		opSetName:             "hypercache_set",
		opGetOrSetName:        "hypercache_get_or_set",
		opGetWithInfoName:     "hypercache_get_with_info",
		opGetMultipleName:     "hypercache_get_multiple",
		opListName:            "hypercache_list",
		opRemoveName:          "hypercache_remove",
		opClearName:           "hypercache_clear",
		opTriggerEvictionName: "hypercache_trigger_eviction",
		opStopName:            "hypercache_stop",
	}

	for _, tc := range serviceCalls() {
		t.Run(tc.operation, func(t *testing.T) {
			t.Parallel()

			const calls = 3

			collector := stats.NewHistogramStatsCollector()
			svc := NewStatsCollectorMiddleware(&fakeService{}, collector)

			for range calls {
				require.NoError(t, tc.call(context.Background(), svc))
			}

			got := collector.GetStats()
			require.Len(t, got, 2, "statistics: %v", got)

			count := got[names[tc.operation]+"_count"]
			require.NotNil(t, count)

			assert.Equal(t, stats.KindCounter, count.Kind)
			assert.Equal(t, int64(calls), count.Value)

			duration := got[names[tc.operation]+"_duration"]
			require.NotNil(t, duration)

			assert.Equal(t, stats.KindTiming, duration.Kind)
			assert.Equal(t, calls, duration.Count)
			assert.Len(t, duration.Values, calls)
			assert.GreaterOrEqual(t, duration.Min, int64(0), "a duration in nanoseconds is not negative")
		})
	}
}

// TestStatsCollector_RecordsFailedCalls checks that a call that fails is
// recorded like one that succeeds.
func TestStatsCollector_RecordsFailedCalls(t *testing.T) {
	t.Parallel()

	collector := stats.NewHistogramStatsCollector()
	svc := NewStatsCollectorMiddleware(&fakeService{err: errBackend}, collector)

	require.ErrorIs(t, svc.Clear(context.Background()), errBackend)

	got := collector.GetStats()

	require.Contains(t, got, "hypercache_clear_count")
	assert.Equal(t, int64(1), got["hypercache_clear_count"].Value)
	require.Contains(t, got, "hypercache_clear_duration")
}

// TestStatsCollector_UnrecordedMethods covers the methods the middleware only
// forwards. GetStats is one of them: it returns the statistics of the wrapped
// service, which are those of the middleware too when both share a collector.
func TestStatsCollector_UnrecordedMethods(t *testing.T) {
	t.Parallel()

	collector := stats.NewHistogramStatsCollector()
	wrapped := answeringService()
	svc := NewStatsCollectorMiddleware(wrapped, collector)

	assert.Equal(t, wrapped.capacity, svc.Capacity())
	assert.Equal(t, wrapped.allocation, svc.Allocation())
	assert.Equal(t, wrapped.count, svc.Count(context.Background()))
	assert.Equal(t, wrapped.stats, svc.GetStats())
	assert.Empty(t, collector.GetStats())
}

func TestStatsCollector_PassesTheResultsThrough(t *testing.T) {
	t.Parallel()

	assertAnswersPassThrough(t, NewStatsCollectorMiddleware(answeringService(), stats.NewHistogramStatsCollector()))
}
