package hypercache

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/pkg/backend"
)

// passGate is a log handler that holds a background pass at its last
// step, the line it logs when it is done. A test uses it to keep a loop
// busy for as long as it likes without sleeping.
type passGate struct {
	// message is the prefix of the log line that marks the end of a pass.
	message string
	// reached receives a value every time a pass gets to that line.
	reached chan struct{}
	// release lets the pass that is being held finish.
	release chan struct{}
}

func newPassGate(message string) *passGate {
	return &passGate{
		message: message,
		reached: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (*passGate) Enabled(context.Context, slog.Level) bool { return true }

func (g *passGate) Handle(_ context.Context, record slog.Record) error {
	if strings.HasPrefix(record.Message, g.message) {
		g.reached <- struct{}{}

		<-g.release
	}

	return nil
}

func (g *passGate) WithAttrs([]slog.Attr) slog.Handler { return g }

func (g *passGate) WithGroup(string) slog.Handler { return g }

// awaitPass blocks until a pass is being held.
func (g *passGate) awaitPass(t *testing.T) {
	t.Helper()

	select {
	case <-g.reached:
	case <-time.After(waitFor):
		t.Fatal("no pass reached its end")
	}
}

// finishPass lets the held pass finish.
func (g *passGate) finishPass() {
	g.release <- struct{}{}
}

// TestExpiration_PassSparesItemsRewrittenAfterTheScan walks through an
// expiration pass step by step. The pass first finds the expired keys
// and then removes them; a key that is written in between holds a fresh
// value by the time the pass gets to it, and that value must stay.
func TestExpiration_PassSparesItemsRewrittenAfterTheScan(t *testing.T) {
	t.Parallel()

	const keys = 1000

	hyperCache := newTestCache(t, 2*keys, limit(1<<20))
	ctx := t.Context()

	for i := range keys {
		require.NoError(t, hyperCache.Set(ctx, numbered(i), "stale", time.Nanosecond))
	}

	letExpire()

	now := time.Now()

	var found []string

	hyperCache.store.Expired(now, func(batch []string) bool {
		found = append(found, batch...)

		return true
	})

	require.Len(t, found, keys, "the scan must find every expired key")

	// Every other key is written again before the pass removes anything.
	for i := 0; i < keys; i += 2 {
		require.NoError(t, hyperCache.Set(ctx, numbered(i), "fresh", 0))
	}

	removed := 0

	for _, key := range found {
		if hyperCache.expireLocal(key, now) {
			removed++
		}
	}

	require.Equal(t, keys/2, removed, "only the keys that are still expired may be removed")
	require.Equal(t, keys/2, hyperCache.Count(ctx))

	for i := 0; i < keys; i += 2 {
		value, ok := hyperCache.Get(ctx, numbered(i))
		require.True(t, ok, "key %d was rewritten after the scan and must survive the pass", i)
		require.Equal(t, "fresh", value)
	}

	requireAllocationMatchesStore(t, hyperCache)
	requireTrackerMatchesStore(t, hyperCache)
}

// expireUntil runs expiration passes back to back until done is closed.
func expireUntil(t *testing.T, hyperCache *HyperCache[backend.InMemory], done <-chan struct{}) {
	t.Helper()

	for {
		_, err := hyperCache.removeExpired(t.Context())
		if err != nil {
			t.Errorf("expiration pass: %v", err)

			return
		}

		select {
		case <-done:
			return
		default:
		}
	}
}

// TestExpiration_PassRunningAlongsideWritersLosesNothing runs expiration
// passes while another goroutine gives every key a fresh value. When
// both are done every key must hold its fresh value: a pass may remove
// an expired item, never the one written over it.
func TestExpiration_PassRunningAlongsideWritersLosesNothing(t *testing.T) {
	t.Parallel()

	const keys = 20_000

	hyperCache := newTestCache(t, 0)
	ctx := t.Context()

	for i := range keys {
		require.NoError(t, hyperCache.Set(ctx, numbered(i), "stale", time.Nanosecond))
	}

	letExpire()

	var (
		wg      sync.WaitGroup
		rewrote = make(chan struct{})
	)

	wg.Go(func() { expireUntil(t, hyperCache, rewrote) })

	wg.Go(func() {
		defer close(rewrote)

		for i := range keys {
			_ = hyperCache.Set(ctx, numbered(i), "fresh", 0)
		}
	})

	wg.Wait()

	lost := 0

	for i := range keys {
		value, ok := hyperCache.Get(ctx, numbered(i))
		if !ok || value != "fresh" {
			lost++
		}
	}

	require.Zero(t, lost, "fresh values were removed by an expiration pass")
	require.Equal(t, keys, hyperCache.Count(ctx))
}

// TestExpiration_LoopRemovesExpiredItems checks the periodic pass: items
// nobody reads are removed once their time to live has run out, and
// items that do not expire are left alone.
func TestExpiration_LoopRemovesExpiredItems(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 0, WithExpirationInterval[backend.InMemory](5*time.Millisecond), limit(1<<20))
	ctx := t.Context()

	setNumbered(t, hyperCache, 0, 100)

	for i := 100; i < 200; i++ {
		require.NoError(t, hyperCache.Set(ctx, numbered(i), i, time.Millisecond))
	}

	require.Eventually(t, func() bool { return hyperCache.Count(ctx) == 100 }, waitFor, pollEvery)
	require.Equal(t, 0, oldestStored(t, hyperCache))

	// A pass records what it removed once it is done.
	require.Eventually(t, func() bool { return statSum(hyperCache, statItemExpiredCount) == 100 }, waitFor, pollEvery)

	requireAllocationMatchesStore(t, hyperCache)
}

// TestExpiration_RequestsAreFoldedTogether floods the cache with
// requests for an expiration pass while one is running. However many
// arrive, one more pass runs afterwards and no more: one pass at a time,
// at most one waiting. The requests that were not queued are counted
// under a name that says what they are.
func TestExpiration_RequestsAreFoldedTogether(t *testing.T) {
	t.Parallel()

	const requests = 1000

	gate := newPassGate("expiration tick")
	hyperCache := newTestCache(t, 0, WithLogger[backend.InMemory](slog.New(gate)))

	hyperCache.TriggerExpiration()
	gate.awaitPass(t)

	// The first pass is being held. One of these requests is queued.
	for range requests {
		hyperCache.TriggerExpiration()
	}

	require.Equal(t, 1, statCount(hyperCache, statExpirationLoopCount), "no pass may start while one is running")
	require.Equal(t, requests-1, statCount(hyperCache, statExpirationTriggerDropped))

	gate.finishPass()
	gate.awaitPass(t)

	require.Equal(t, 2, statCount(hyperCache, statExpirationLoopCount))
	require.Empty(t, hyperCache.expirationTriggerCh, "nothing may be left to start a third pass")

	gate.finishPass()
	waitForPasses(t, hyperCache, statExpirationLoopCount, 2)

	require.Equal(t, 2, statCount(hyperCache, statExpirationLoopCount))
	require.NotContains(t, hyperCache.GetStats(), constants.StatIncr.String(), "dropped requests must not be filed under a generic name")
}

// TestExpiration_DebounceDropsRequestsThatFollowClosely checks the
// optional debounce: a request that follows an accepted one within the
// interval is dropped and counted.
func TestExpiration_DebounceDropsRequestsThatFollowClosely(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 0, WithExpirationTriggerDebounce[backend.InMemory](time.Hour))

	hyperCache.TriggerExpiration()
	waitForPasses(t, hyperCache, statExpirationLoopCount, 1)

	for range 10 {
		hyperCache.TriggerExpiration()
	}

	require.Equal(t, 10, statCount(hyperCache, statExpirationTriggerDropped))
	require.Equal(t, 1, statCount(hyperCache, statExpirationLoopCount))

	// Without the debounce the next request is accepted again.
	ApplyHyperCacheOptions(hyperCache, WithExpirationTriggerDebounce[backend.InMemory](0))

	hyperCache.TriggerExpiration()
	waitForPasses(t, hyperCache, statExpirationLoopCount, 2)
}

// TestEviction_RequestsAreFoldedTogether is the same check for requests
// for an eviction pass.
func TestEviction_RequestsAreFoldedTogether(t *testing.T) {
	t.Parallel()

	const requests = 500

	gate := newPassGate("eviction tick")
	hyperCache := newTestCache(t, 10, WithLogger[backend.InMemory](slog.New(gate)))

	hyperCache.TriggerEviction(t.Context())
	gate.awaitPass(t)

	for range requests {
		hyperCache.TriggerEviction(t.Context())
	}

	require.Equal(t, 1, statCount(hyperCache, statEvictionLoopCount))
	require.Equal(t, requests-1, statCount(hyperCache, statEvictionTriggerDropped))

	gate.finishPass()
	gate.awaitPass(t)

	require.Empty(t, hyperCache.evictCh, "nothing may be left to start a third pass")

	gate.finishPass()
	waitForPasses(t, hyperCache, statEvictionLoopCount, 2)

	require.Equal(t, 2, statCount(hyperCache, statEvictionLoopCount))
}

// TestExpiration_PassStopsWhenItsContextIsDone checks that a pass over a
// large cache gives up when the cache is being stopped.
func TestExpiration_PassStopsWhenItsContextIsDone(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 0)

	for i := range 2000 {
		require.NoError(t, hyperCache.Set(t.Context(), numbered(i), i, time.Nanosecond))
	}

	letExpire()

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	removed, err := hyperCache.removeExpired(canceled)
	require.Error(t, err)
	require.Zero(t, removed)
	require.Equal(t, 2000, hyperCache.Count(t.Context()))
}

// TestLoopDurations_AreDurations checks that the duration recorded for a
// background pass is the time the pass took.
func TestLoopDurations_AreDurations(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 10)

	hyperCache.TriggerExpiration()
	hyperCache.TriggerEviction(t.Context())

	waitForPasses(t, hyperCache, statExpirationLoopCount, 1)
	waitForPasses(t, hyperCache, statEvictionLoopCount, 1)

	for _, name := range []constants.Stat{statExpirationLoopDuration, statEvictionLoopDuration} {
		longest := time.Duration(statOf(hyperCache, name).Max)

		require.Less(t, longest, time.Minute, "%s must be the time a pass took", name)
	}
}
