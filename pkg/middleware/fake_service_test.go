package middleware

import (
	"context"
	"runtime"
	"time"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
	"github.com/hyp3rd/hypercache/pkg/stats"
)

// The operation names the fake service reports to its observer. They match the
// names of the hypercache.Service methods.
const (
	opGetName             = "Get"
	opSetName             = "Set"
	opGetOrSetName        = "GetOrSet"
	opGetWithInfoName     = "GetWithInfo"
	opGetMultipleName     = "GetMultiple"
	opListName            = "List"
	opRemoveName          = "Remove"
	opClearName           = "Clear"
	opTriggerEvictionName = "TriggerEviction"
	opStopName            = "Stop"
)

// fakeService is a hypercache.Service whose answers the test dictates. A test
// that sets observe is told about every call together with the context the
// middleware handed down, which is how the tests check what reaches the
// wrapped service.
//
// The fields are only read while calls are in flight, so one fake can serve
// parallel benchmarks as long as observe is nil or safe for concurrent use.
type fakeService struct {
	value      any
	found      bool
	item       *cache.Item
	items      []*cache.Item
	results    map[string]any
	failed     map[string]error
	err        error
	stats      stats.Stats
	capacity   int
	allocation int64
	count      int
	// busyFor is the least time every call takes. The fake spins instead of
	// sleeping so that the lower bound holds exactly.
	busyFor time.Duration
	observe func(ctx context.Context, operation string)
}

var _ hypercache.Service = (*fakeService)(nil)

func (f *fakeService) Get(ctx context.Context, _ string) (any, bool) {
	f.called(ctx, opGetName)

	return f.value, f.found
}

func (f *fakeService) Set(ctx context.Context, _ string, _ any, _ time.Duration) error {
	f.called(ctx, opSetName)

	return f.err
}

func (f *fakeService) GetOrSet(ctx context.Context, _ string, _ any, _ time.Duration) (any, error) {
	f.called(ctx, opGetOrSetName)

	return f.value, f.err
}

func (f *fakeService) GetWithInfo(ctx context.Context, _ string) (*cache.Item, bool) {
	f.called(ctx, opGetWithInfoName)

	return f.item, f.found
}

func (f *fakeService) GetMultiple(ctx context.Context, _ ...string) (map[string]any, map[string]error) {
	f.called(ctx, opGetMultipleName)

	return f.results, f.failed
}

func (f *fakeService) List(ctx context.Context, _ ...backend.IFilter) ([]*cache.Item, error) {
	f.called(ctx, opListName)

	return f.items, f.err
}

func (f *fakeService) Remove(ctx context.Context, _ ...string) error {
	f.called(ctx, opRemoveName)

	return f.err
}

func (f *fakeService) Clear(ctx context.Context) error {
	f.called(ctx, opClearName)

	return f.err
}

func (f *fakeService) Capacity() int { return f.capacity }

func (f *fakeService) Allocation() int64 { return f.allocation }

func (f *fakeService) Count(context.Context) int { return f.count }

func (f *fakeService) TriggerEviction(ctx context.Context) {
	f.called(ctx, opTriggerEvictionName)
}

func (f *fakeService) Stop(ctx context.Context) error {
	f.called(ctx, opStopName)

	return f.err
}

func (f *fakeService) GetStats() stats.Stats { return f.stats }

// called reports the call to the observer and then keeps the caller busy for
// as long as the test asked.
func (f *fakeService) called(ctx context.Context, operation string) {
	if f.observe != nil {
		f.observe(ctx, operation)
	}

	if f.busyFor <= 0 {
		return
	}

	for start := time.Now(); time.Since(start) < f.busyFor; {
		runtime.Gosched()
	}
}
