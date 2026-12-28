package hypercache

import (
	"context"
	"log/slog"
	"time"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// startExpirationRoutine launches the expiration loop and listens to manual triggers and stop signals.
func (hyperCache *HyperCache[T]) startExpirationRoutine(ctx context.Context) {
	hyperCache.logger.Info(
		"expiration loop starting",
		slog.Duration("interval", hyperCache.expirationInterval),
		slog.Duration("debounce", hyperCache.expirationDebounceInterval),
	)

	go func() {
		var tick *time.Ticker

		if hyperCache.expirationInterval > 0 {
			tick = time.NewTicker(hyperCache.expirationInterval)
		}

		for {
			if hyperCache.handleExpirationSelect(ctx, tick) { // returns true when loop should exit
				return
			}
		}
	}()
}

// handleExpirationSelect processes one select iteration; returns true if caller should exit.
func (hyperCache *HyperCache[T]) handleExpirationSelect(ctx context.Context, tick *time.Ticker) bool {
	var tickC <-chan time.Time

	if tick != nil {
		tickC = tick.C
	}

	select {
	case <-tickC:
		// scheduled expiration
		hyperCache.expirationLoop(ctx)
	case <-hyperCache.expirationTriggerCh:
		// manual/coalesced trigger
		hyperCache.expirationLoop(ctx)
		hyperCache.expirationSignalPending.Store(false)

		// drain any queued triggers quickly
		for draining := true; draining; {
			select {
			case <-hyperCache.expirationTriggerCh:
				// keep draining
			default:
				draining = false
			}
		}

	case <-hyperCache.evictCh:
		// manual eviction trigger
		hyperCache.evictionLoop(ctx)
	case <-ctx.Done():
		if tick != nil {
			tick.Stop()
		}

		hyperCache.logger.Info("expiration loop stopped", slog.String("reason", "context_canceled"))

		return true

	case <-hyperCache.stop:
		if tick != nil {
			tick.Stop()
		}

		hyperCache.logger.Info("expiration loop stopped", slog.String("reason", "stop_signal"))

		return true
	}

	return false
}

// execTriggerExpiration coalesces and optionally debounces expiration triggers to avoid flooding the channel.
func (hyperCache *HyperCache[T]) execTriggerExpiration() {
	// Optional debounce: if configured, drop triggers that arrive within the interval.
	if d := hyperCache.expirationDebounceInterval; d > 0 {
		last := time.Unix(0, hyperCache.lastExpirationTrigger.Load())
		if time.Since(last) < d {
			// record backpressure metric
			hyperCache.StatsCollector.Incr(constants.StatIncr, 1)

			return
		}
	}

	// Coalesce: if a signal is already pending, skip enqueueing another.
	if hyperCache.expirationSignalPending.Swap(true) {
		hyperCache.StatsCollector.Incr(constants.StatIncr, 1)

		return
	}

	select {
	case hyperCache.expirationTriggerCh <- true:
		hyperCache.lastExpirationTrigger.Store(time.Now().UnixNano())
	default:
		// channel full; keep pending flag set and record metric
		hyperCache.StatsCollector.Incr(constants.StatIncr, 1)
	}
}

// expirationLoop runs in a worker goroutine and removes expired items from the cache.
func (hyperCache *HyperCache[T]) expirationLoop(ctx context.Context) {
	hyperCache.workerPool.Enqueue(func() error {
		hyperCache.StatsCollector.Incr("expiration_loop_count", 1)

		start := time.Now()

		defer hyperCache.observeLoopDuration("expiration_loop_duration", start)

		expiredCount, err := hyperCache.removeExpired(ctx)
		if err != nil {
			return err
		}

		itemCount := int64(hyperCache.backend.Count(ctx))
		hyperCache.StatsCollector.Gauge("item_count", itemCount)
		hyperCache.StatsCollector.Gauge("expired_item_count", expiredCount)

		// Mirror the eviction-tick shape: Info only when there's
		// actual work, Debug for idle ticks so background noise
		// doesn't drown out the events operators care about.
		if expiredCount > 0 {
			hyperCache.logger.Info(
				"expiration tick",
				slog.Int64("expired", expiredCount),
				slog.Int64("items_remaining", itemCount),
				slog.Duration("elapsed", time.Since(start)),
			)
		} else {
			hyperCache.logger.Debug(
				"expiration tick (idle)",
				slog.Int64("items", itemCount),
				slog.Duration("elapsed", time.Since(start)),
			)
		}

		return nil
	})
}

// observeLoopDuration records how long a background pass that began at
// start took. Deferring it with the start time measures the pass;
// evaluating time.Now() in the defer statement itself would record the
// wall clock instead.
func (hyperCache *HyperCache[T]) observeLoopDuration(stat constants.Stat, start time.Time) {
	hyperCache.StatsCollector.Timing(stat, time.Since(start).Nanoseconds())
}

// expiringBackend is implemented by backends that expire their own
// entries. The distributed backend does: each replica drops an item when
// the absolute deadline it stores has passed. Expiry there must not go
// through Remove, which is a replicated delete that leaves a tombstone on
// every owner.
type expiringBackend interface {
	RemoveExpired(ctx context.Context) (int, error)
}

// removeExpired drops the items whose TTL has elapsed and returns how
// many were removed.
func (hyperCache *HyperCache[T]) removeExpired(ctx context.Context) (int64, error) {
	if expirer, ok := any(hyperCache.backend).(expiringBackend); ok {
		removed, err := expirer.RemoveExpired(ctx)

		expired := int64(removed)
		if expired > 0 {
			hyperCache.StatsCollector.Incr("item_expired_count", expired)
		}

		return expired, err
	}

	items, err := hyperCache.List(ctx, backend.WithFilterFunc(func(item *cache.Item) bool { return item.Expired() }))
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

		err := hyperCache.Remove(ctx, item.Key)
		if err != nil {
			return expiredCount, err
		}

		expiredCount++

		hyperCache.itemPoolManager.Put(item)
		hyperCache.StatsCollector.Incr("item_expired_count", 1)
	}

	return expiredCount, nil
}

// TriggerExpiration exposes a manual expiration trigger (debounced/coalesced internally).
func (hyperCache *HyperCache[T]) TriggerExpiration() { hyperCache.execTriggerExpiration() }
