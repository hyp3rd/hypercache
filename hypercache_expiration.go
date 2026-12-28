package hypercache

import (
	"context"
	"log/slog"
	"time"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// runExpirationLoop removes expired items at every tick of the
// expiration interval and whenever a pass is requested.
//
// The loop runs one pass at a time. A request made while a pass runs
// waits in the trigger channel, which holds a single one; further
// requests are dropped, because the waiting pass will see everything
// they would have seen. However many readers hit expired items, at most
// one pass is running and at most one is queued.
func (hyperCache *HyperCache[T]) runExpirationLoop(ctx context.Context) {
	timer := newIntervalTimer(hyperCache.ExpirationInterval())
	defer timer.stop()

	for {
		select {
		case <-timer.ticks():
			hyperCache.expirationPass(ctx)
		case <-hyperCache.expirationTriggerCh:
			hyperCache.expirationPass(ctx)
		case <-hyperCache.expirationSettingsCh:
			timer.reset(hyperCache.ExpirationInterval())
		case <-ctx.Done():
			hyperCache.log().Info("expiration loop stopped", slog.String("reason", "context_canceled"))

			return
		}
	}
}

// execTriggerExpiration requests an expiration pass unless one is
// pending already or the request falls inside the debounce interval.
// It does nothing for a backend that drops expired items by itself: no
// loop runs there to take the request.
func (hyperCache *HyperCache[T]) execTriggerExpiration() {
	if hyperCache.backendExpires {
		return
	}

	// Optional debounce: if configured, drop triggers that arrive within the interval.
	if debounce := time.Duration(hyperCache.expirationDebounce.Load()); debounce > 0 {
		last := time.Unix(0, hyperCache.lastExpirationTrigger.Load())
		if time.Since(last) < debounce {
			hyperCache.StatsCollector.Incr(statExpirationTriggerDropped, 1)

			return
		}
	}

	if !notify(hyperCache.expirationTriggerCh) {
		hyperCache.StatsCollector.Incr(statExpirationTriggerDropped, 1)

		return
	}

	hyperCache.lastExpirationTrigger.Store(time.Now().UnixNano())
}

// expirationPass removes the items whose time to live has run out and
// records what it did.
func (hyperCache *HyperCache[T]) expirationPass(ctx context.Context) {
	hyperCache.StatsCollector.Incr(statExpirationLoopCount, 1)

	start := time.Now()

	defer hyperCache.observeLoopDuration(statExpirationLoopDuration, start)

	expiredCount, err := hyperCache.removeExpired(ctx)
	if err != nil {
		hyperCache.log().Warn("expiration pass ended early", slog.Int64("expired", expiredCount), slog.Any("error", err))
	}

	itemCount := int64(hyperCache.backend.Count(ctx))
	hyperCache.StatsCollector.Gauge(statItemCount, itemCount)
	hyperCache.StatsCollector.Gauge(statExpiredItemCount, expiredCount)

	// Mirror the eviction-tick shape: Info only when there's
	// actual work, Debug for idle ticks so background noise
	// doesn't drown out the events operators care about.
	if expiredCount > 0 {
		hyperCache.log().Info(
			"expiration tick",
			slog.Int64("expired", expiredCount),
			slog.Int64("items_remaining", itemCount),
			slog.Duration("elapsed", time.Since(start)),
		)

		return
	}

	hyperCache.log().Debug(
		"expiration tick (idle)",
		slog.Int64("items", itemCount),
		slog.Duration("elapsed", time.Since(start)),
	)
}

// observeLoopDuration records how long a background pass that began at
// start took. Deferring it with the start time measures the pass;
// evaluating time.Now() in the defer statement itself would record the
// wall clock instead.
func (hyperCache *HyperCache[T]) observeLoopDuration(stat constants.Stat, start time.Time) {
	hyperCache.StatsCollector.Timing(stat, time.Since(start).Nanoseconds())
}

// expiringBackend is implemented by backends that know how to drop their
// expired entries when asked. The distributed backend does: each replica
// drops an item when the absolute deadline it stores has passed. Expiry
// there must not go through Remove, which is a replicated delete that
// leaves a tombstone on every owner.
//
// A backend that drops expired entries without being asked is a
// backend.ExpirationOwner instead, and no pass runs for it at all.
type expiringBackend interface {
	RemoveExpired(ctx context.Context) (int, error)
}

// removeExpired drops the items whose TTL has elapsed and returns how
// many were removed.
func (hyperCache *HyperCache[T]) removeExpired(ctx context.Context) (int64, error) {
	if hyperCache.store != nil {
		return hyperCache.removeExpiredLocal(ctx)
	}

	if expirer, ok := any(hyperCache.backend).(expiringBackend); ok {
		removed, err := expirer.RemoveExpired(ctx)

		expired := int64(removed)
		if expired > 0 {
			hyperCache.StatsCollector.Incr(statItemExpiredCount, expired)
		}

		return expired, err
	}

	return hyperCache.removeExpiredListed(ctx)
}

// removeExpiredLocal is the expiration pass over a store held in this
// process. The store is scanned in place, shard by shard, and only the
// keys of expired items are collected; nothing is copied. Each of them
// is then removed on one condition: that the item stored under the key
// has expired at the moment of the removal. A key that was written or
// read again after the scan saw it keeps its item.
func (hyperCache *HyperCache[T]) removeExpiredLocal(ctx context.Context) (int64, error) {
	var (
		now     = time.Now()
		expired int64
		stopped error
	)

	hyperCache.store.Expired(now, func(keys []string) bool {
		if ctx.Err() != nil {
			stopped = sentinel.ErrTimeoutOrCanceled

			return false
		}

		for _, key := range keys {
			if hyperCache.expireLocal(key, now) {
				expired++
			}
		}

		return true
	})

	if expired > 0 {
		hyperCache.StatsCollector.Incr(statItemExpiredCount, expired)
	}

	return expired, stopped
}

// expireLocal removes the item stored under key if it has expired at
// now, and reports whether it did. The removal, the key's place in the
// tracker and its bytes change together under the key's shard lock.
func (hyperCache *HyperCache[T]) expireLocal(key string, now time.Time) bool {
	shard := hyperCache.tracker.Shard(key)
	shard.Lock()

	item, removed := hyperCache.store.TakeExpired(key, now)
	if removed && hyperCache.tracking {
		shard.Untrack(key)
	}

	hyperCache.release(item, removed)
	shard.Unlock()

	return removed
}

// removeExpiredListed is the expiration pass for backends that offer
// nothing beyond the backend interface: list the expired items, then
// remove them by key.
func (hyperCache *HyperCache[T]) removeExpiredListed(ctx context.Context) (int64, error) {
	items, err := hyperCache.backend.List(ctx, backend.WithFilterFunc(func(item *cache.Item) bool { return item.Expired() }))
	if err != nil {
		return 0, err
	}

	var expiredCount int64

	for _, item := range items {
		// The filter is a request, not a guarantee: a backend may hand
		// back more than was asked for. Removal is destructive, so the
		// decision is made again here, per item.
		if !item.Expired() {
			continue
		}

		err := hyperCache.backend.Remove(ctx, item.Key)
		if err != nil {
			return expiredCount, err
		}

		expiredCount++

		hyperCache.StatsCollector.Incr(statItemExpiredCount, 1)
	}

	return expiredCount, nil
}

// TriggerExpiration requests an expiration pass. It does not wait for
// the pass; requests made while one is pending are dropped.
func (hyperCache *HyperCache[T]) TriggerExpiration() { hyperCache.execTriggerExpiration() }
