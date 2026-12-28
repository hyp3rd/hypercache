package middleware

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
	"github.com/hyp3rd/hypercache/pkg/stats"
)

// answeringService returns a fake service every method of which has an answer
// that cannot be mistaken for a zero value.
func answeringService() *fakeService {
	item := &cache.Item{Key: testKey, Value: "value"}

	return &fakeService{
		value:      "value",
		found:      true,
		item:       item,
		items:      []*cache.Item{item, item},
		results:    map[string]any{testKey: "value"},
		failed:     map[string]error{testOtherKey: errBackend},
		err:        errBackend,
		stats:      stats.Stats{"hits": {Count: 3}},
		capacity:   10,
		allocation: 2048,
		count:      7,
	}
}

// assertAnswersPassThrough calls every method of a service that wraps
// answeringService and checks that each answer comes back unchanged. A
// middleware observes calls; it must never alter them.
func assertAnswersPassThrough(t *testing.T, svc hypercache.Service) {
	t.Helper()

	ctx := context.Background()
	want := answeringService()

	value, found := svc.Get(ctx, testKey)
	assert.Equal(t, want.value, value)
	assert.Equal(t, want.found, found)

	item, found := svc.GetWithInfo(ctx, testKey)
	assert.Equal(t, want.item, item)
	assert.Equal(t, want.found, found)

	value, err := svc.GetOrSet(ctx, testKey, "ignored", time.Minute)
	assert.Equal(t, want.value, value)
	require.ErrorIs(t, err, errBackend)

	results, failed := svc.GetMultiple(ctx, testKey, testOtherKey)
	assert.Equal(t, want.results, results)
	assert.Equal(t, want.failed, failed)

	items, err := svc.List(ctx)
	assert.Equal(t, want.items, items)
	require.ErrorIs(t, err, errBackend)

	require.ErrorIs(t, svc.Set(ctx, testKey, "value", time.Minute), errBackend)
	require.ErrorIs(t, svc.Remove(ctx, testKey), errBackend)
	require.ErrorIs(t, svc.Clear(ctx), errBackend)
	require.ErrorIs(t, svc.Stop(ctx), errBackend)

	svc.TriggerEviction(ctx)

	assert.Equal(t, want.capacity, svc.Capacity())
	assert.Equal(t, want.allocation, svc.Allocation())
	assert.Equal(t, want.count, svc.Count(ctx))
	assert.Equal(t, want.stats, svc.GetStats())
}
