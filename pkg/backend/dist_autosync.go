package backend

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
)

const (
	// defaultHydrationTimeout bounds how long a starting node keeps
	// trying to pull its data from peers that should be up.
	defaultHydrationTimeout = 30 * time.Second
	// hydrationRetryPause is the wait between hydration passes over the
	// peers that did not answer.
	hydrationRetryPause = 250 * time.Millisecond
)

// startHydration decides whether the node has data to catch up on. A
// node with no peers, or told to start empty, is ready at once.
// Otherwise it pulls the data it shares with each peer in the
// background and reports ready when it is done: until then it serves
// requests, but an orchestrator watching readiness knows not to take the
// next node down yet.
func (dm *DistMemory) startHydration(ctx context.Context) {
	if dm.skipHydration || dm.loadTransport() == nil || len(dm.hydrationPeers()) == 0 {
		dm.hydrated.Store(true)

		return
	}

	dm.loops.Go(func() { dm.hydrate(ctx) })
}

// hydrationPeer is a member to pull from when starting.
type hydrationPeer struct {
	id cluster.NodeID
	// answered is true for a member this node has heard from. One that
	// never answered - a seed taken from configuration that may not be
	// running - is tried once and not waited for: at a cluster's first
	// start no node could ever become ready otherwise.
	answered bool
}

// hydrationPeers lists the members a starting node pulls from: every
// other member it believes alive.
func (dm *DistMemory) hydrationPeers() []hydrationPeer {
	if dm.membership == nil {
		return nil
	}

	var peers []hydrationPeer

	for _, n := range dm.membership.List() {
		if n.ID == dm.localNode.ID || n.State != cluster.NodeAlive {
			continue
		}

		peers = append(peers, hydrationPeer{id: n.ID, answered: n.Incarnation > 0})
	}

	return peers
}

// hydrate reconciles with every peer, retrying the ones that should be
// up until they answer or the timeout passes, then marks the node ready.
func (dm *DistMemory) hydrate(ctx context.Context) {
	start := time.Now()
	pulledBefore := dm.metrics.merkleKeysPulled.Load()

	timeout := dm.hydrationTimeout
	if timeout <= 0 {
		timeout = defaultHydrationTimeout
	}

	pending := dm.hydrationPeers()

	for len(pending) > 0 && ctx.Err() == nil {
		pending = dm.hydrateFrom(ctx, pending)
		if len(pending) == 0 || time.Since(start) >= timeout {
			break
		}

		select {
		case <-ctx.Done():
		case <-time.After(hydrationRetryPause):
		}
	}

	if ctx.Err() != nil {
		return // the node is stopping
	}

	dm.hydrated.Store(true)

	dm.logger.Info(
		"hydration finished: node is ready",
		slog.Int64("keys_pulled", dm.metrics.merkleKeysPulled.Load()-pulledBefore),
		slog.Duration("took", time.Since(start)),
		slog.Int("peers_not_reached", len(pending)),
	)
}

// hydrateFrom reconciles with each peer once and returns the ones worth
// trying again: those that have answered before and failed this time.
func (dm *DistMemory) hydrateFrom(ctx context.Context, peers []hydrationPeer) []hydrationPeer {
	var retry []hydrationPeer

	for _, peer := range peers {
		if ctx.Err() != nil {
			return nil
		}

		_, err := dm.syncWithStatus(ctx, string(peer.id))
		if err == nil {
			continue
		}

		// A peer that has been heard from, and is still believed alive,
		// is worth waiting for: it holds data this node needs.
		if node, known := dm.membership.Get(peer.id); known && node.State == cluster.NodeAlive && (peer.answered || node.Incarnation > 0) {
			retry = append(retry, hydrationPeer{id: peer.id, answered: true})
		}
	}

	return retry
}

// startAutoSyncIfEnabled launches periodic anti-entropy with every peer.
func (dm *DistMemory) startAutoSyncIfEnabled(ctx context.Context) {
	if dm.autoSyncInterval <= 0 || dm.membership == nil {
		return
	}

	dm.loops.Go(func() { dm.autoSyncLoop(ctx, dm.autoSyncInterval) })

	dm.logger.Info(
		"merkle auto-sync loop started",
		slog.Duration("interval", dm.autoSyncInterval),
		slog.Int("peer_cap_per_tick", dm.autoSyncPeersPerInterval),
	)
}

// autoSyncLoop drives anti-entropy on a timer. With adaptive backoff
// disabled (the default) it behaves like a fixed-interval ticker. With
// backoff enabled it stretches the wait after each round that found the
// peers in sync, and snaps back when one did not.
func (dm *DistMemory) autoSyncLoop(ctx context.Context, interval time.Duration) {
	if dm.autoSyncMaxBackoffFactor > 1 {
		dm.autoSyncBackoffFactor.Store(1)
	}

	timer := time.NewTimer(interval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			clean := dm.runAutoSyncTick(ctx)
			dm.updateAutoSyncBackoff(clean)
			timer.Reset(dm.nextAutoSyncDelay(interval))
		}
	}
}

// syncPeers lists the members periodic anti-entropy reconciles with:
// every other member this node has heard from and believes alive, in a
// stable order so a per-tick limit can rotate through them.
func (dm *DistMemory) syncPeers() []cluster.NodeID {
	var peers []cluster.NodeID

	for _, n := range dm.membership.List() {
		if n.ID != dm.localNode.ID && n.State == cluster.NodeAlive && n.Incarnation > 0 {
			peers = append(peers, n.ID)
		}
	}

	slices.Sort(peers)

	return peers
}

// runAutoSyncTick reconciles with the next peers in rotation. It returns
// true when at least one peer was reconciled and every one was already
// in sync; false on any difference, any error, or when there was nobody
// to reconcile with (so a single node does not back off).
func (dm *DistMemory) runAutoSyncTick(ctx context.Context) bool {
	start := time.Now()
	peers := dm.syncPeers()

	count := len(peers)
	if dm.autoSyncPeersPerInterval > 0 {
		count = min(count, dm.autoSyncPeersPerInterval)
	}

	var lastErr error

	dirty := false

	for i := range count {
		if ctx.Err() != nil {
			return false
		}

		peer := peers[(dm.autoSyncCursor+i)%len(peers)]

		clean, err := dm.syncWithStatus(ctx, string(peer))
		if err != nil { // remember the last error; an outage is not a reason to back off
			lastErr = err
			dirty = true
		} else if !clean {
			dirty = true
		}
	}

	if len(peers) > 0 {
		dm.autoSyncCursor = (dm.autoSyncCursor + count) % len(peers)
	}

	dm.lastAutoSyncDuration.Store(time.Since(start).Nanoseconds())

	if lastErr != nil {
		dm.lastAutoSyncError.Store(lastErr.Error())
	} else {
		dm.lastAutoSyncError.Store("")
	}

	dm.metrics.autoSyncLoops.Add(1)

	return count > 0 && !dirty
}

// updateAutoSyncBackoff advances the backoff factor based on tick outcome.
// Clean tick: double up to the cap. Dirty tick: snap back to 1×. No-op
// when adaptive backoff is disabled (autoSyncMaxBackoffFactor <= 1).
func (dm *DistMemory) updateAutoSyncBackoff(clean bool) {
	if dm.autoSyncMaxBackoffFactor <= 1 {
		return
	}

	prev := dm.autoSyncBackoffFactor.Load()

	var next int64

	if clean {
		dm.autoSyncCleanTicks.Add(1)

		next = min(prev*2, int64(dm.autoSyncMaxBackoffFactor))
	} else {
		next = 1
	}

	if next == prev {
		return
	}

	dm.autoSyncBackoffFactor.Store(next)
	dm.logger.Info(
		"merkle auto-sync backoff factor changed",
		slog.Int64("from", prev),
		slog.Int64("to", next),
		slog.Bool("clean", clean),
	)
}

// nextAutoSyncDelay returns the sleep duration before the next auto-sync
// tick. When adaptive backoff is disabled this is just `interval`; when
// enabled it is `interval * currentFactor`.
func (dm *DistMemory) nextAutoSyncDelay(interval time.Duration) time.Duration {
	if dm.autoSyncMaxBackoffFactor <= 1 {
		return interval
	}

	factor := max(dm.autoSyncBackoffFactor.Load(), 1)

	return interval * time.Duration(factor)
}
