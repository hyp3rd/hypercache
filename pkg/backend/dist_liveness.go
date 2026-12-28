package backend

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
)

// maxConcurrentProbes bounds how many members are probed at once, so a
// tick costs about one probe timeout however many members stop answering.
const maxConcurrentProbes = 16

// probeTargets is what one heartbeat tick works on.
type probeTargets struct {
	live []*cluster.Node // members to probe: alive ones (all, or a sample) and every suspect
	dead *cluster.Node   // one dead member to try to reach again, if any
}

// startHeartbeatIfEnabled launches the failure detector. The loop starts
// whenever a heartbeat interval is configured, and idles until the node
// has a transport, so a transport installed after construction is used.
func (dm *DistMemory) startHeartbeatIfEnabled(ctx context.Context) {
	if dm.hbInterval > 0 {
		dm.loops.Go(func() { dm.heartbeatLoop(ctx) })

		dm.logger.Info(
			"heartbeat loop started",
			slog.Duration("interval", dm.hbInterval),
			slog.Duration("suspect_after", dm.hbSuspectAfter),
			slog.Duration("dead_after", dm.hbDeadAfter),
			slog.Int("indirect_probe_k", dm.indirectProbeK),
		)
	}

	dm.startHeartbeatEventPublisher()
}

// heartbeatLoop runs the failure detector until the node stops.
func (dm *DistMemory) heartbeatLoop(ctx context.Context) {
	ticker := time.NewTicker(dm.hbInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			dm.runHeartbeatTick(ctx)
		}
	}
}

// runHeartbeatTick probes members and acts on the answers.
//
// A member's state only ever changes on evidence gathered in this tick: a
// probe this node sent and what came back. Nothing is concluded from how
// long ago a member was last seen unless a probe to it has just failed,
// so a member that was not sampled, or a tick that ran late, cannot get a
// healthy member suspected or removed. Probes run concurrently with one
// timeout each, which keeps the length of a tick independent of how many
// members are unreachable.
func (dm *DistMemory) runHeartbeatTick(ctx context.Context) {
	transport := dm.loadTransport()
	if transport == nil || dm.membership == nil {
		return
	}

	if dm.gossipInterval <= 0 {
		dm.retrySeeds(ctx) // the gossip loop does this when it runs
	}

	targets := dm.pickProbeTargets(dm.membership.List())

	var wg sync.WaitGroup

	slots := make(chan struct{}, maxConcurrentProbes)

	for _, node := range targets.live {
		slots <- struct{}{}

		wg.Go(func() {
			defer func() { <-slots }()

			dm.probeMember(ctx, transport, node)
		})
	}

	if targets.dead != nil {
		wg.Go(func() { dm.exchangeWithinProbeTimeout(ctx, transport, targets.dead.ID) })
	}

	wg.Wait()

	forgotten := dm.membership.RemoveDeadBefore(time.Now().Add(-dm.deadMemberRetention()))

	dm.metrics.nodesRemoved.Add(int64(len(forgotten)))
}

// pickProbeTargets chooses the members this tick probes. Every suspect
// is probed every tick: its fate is decided by whether it answers, and
// leaving it to chance would stretch or cut short the time it has to
// prove itself. Alive members are all probed, or sampled when sampling
// is configured. One dead member is contacted as well: a member cut off
// by a partition is declared dead by both sides, and somebody has to
// reach out for the two sides to find each other again.
func (dm *DistMemory) pickProbeTargets(members []*cluster.Node) probeTargets {
	var (
		targets probeTargets
		alive   []*cluster.Node
		dead    []*cluster.Node
	)

	for _, n := range members {
		if n.ID == dm.localNode.ID {
			continue
		}

		switch n.State {
		case cluster.NodeAlive:
			alive = append(alive, n)
		case cluster.NodeSuspect:
			targets.live = append(targets.live, n)
		case cluster.NodeDead:
			dead = append(dead, n)
		case cluster.NodeLeft:
			// Gone on purpose: not probed, and not called back the way a
			// dead member is, since no partition hides it.
			continue
		default: // a state this build does not know is left alone
		}
	}

	targets.live = append(targets.live, sampleNodes(alive, dm.hbSampleSize)...)

	if len(dead) > 0 {
		targets.dead = dead[randomIndex(len(dead))]
	}

	return targets
}

// sampleNodes returns k random nodes out of nodes, or all of them when k
// is zero or not smaller than their number. It reorders nodes.
func sampleNodes(nodes []*cluster.Node, k int) []*cluster.Node {
	if k <= 0 || k >= len(nodes) {
		return nodes
	}

	// Partial Fisher-Yates: settle the first k positions.
	for i := range k {
		swap := i + randomIndex(len(nodes)-i)

		nodes[i], nodes[swap] = nodes[swap], nodes[i]
	}

	return nodes[:k]
}

// probeMember probes one member and records what the answer means.
func (dm *DistMemory) probeMember(ctx context.Context, transport DistTransport, node *cluster.Node) {
	probeCtx, cancel := context.WithTimeout(ctx, dm.probeTimeout())
	err := transport.Health(probeCtx, string(node.ID))

	cancel()

	if err == nil {
		dm.metrics.heartbeatSuccess.Add(1)
		dm.memberAnswered(ctx, transport, node)

		return
	}

	dm.metrics.heartbeatFailure.Add(1)

	if ctx.Err() != nil {
		return // the node is stopping: a cancelled probe says nothing about the member
	}

	if dm.indirectProbeK > 0 && dm.indirectProbeReachable(ctx, transport, node.ID) {
		dm.metrics.indirectProbeRefuted.Add(1)

		dm.logger.Info(
			"peer probe refuted by indirect probe",
			slog.String("peer_id", string(node.ID)),
			slog.Any("direct_err", err),
		)

		dm.memberAnswered(ctx, transport, node)

		return
	}

	dm.memberUnreachable(node, err)
}

// memberAnswered records a member that is reachable. If the member is
// under suspicion, answering a probe does not clear it: the suspicion may
// already be in other members' views, and a claim this node made up at
// the same incarnation would lose to it everywhere. Only the member can
// clear it, by raising its incarnation, so it is told about the
// suspicion right away and its answer is merged.
func (dm *DistMemory) memberAnswered(ctx context.Context, transport DistTransport, node *cluster.Node) {
	dm.membership.Seen(node.ID)

	if node.State == cluster.NodeSuspect {
		dm.exchangeWithinProbeTimeout(ctx, transport, node.ID)
	}
}

// exchangeWithinProbeTimeout exchanges membership with a member as part
// of a heartbeat tick, bounded like a probe so that a member that takes
// the call and never answers cannot stretch the tick.
func (dm *DistMemory) exchangeWithinProbeTimeout(ctx context.Context, transport DistTransport, id cluster.NodeID) {
	exchangeCtx, cancel := context.WithTimeout(ctx, dm.probeTimeout())
	defer cancel()

	dm.exchangeGossip(exchangeCtx, transport, id)
}

// memberUnreachable moves a member that failed its probe, and every
// indirect probe, one step down: alive to suspect once it has been
// silent for the suspect timeout, suspect to dead once the suspicion has
// stood for the rest of the dead timeout. Each step is conditional on
// the member still being in the state and at the incarnation this tick
// started from, so a refutation that arrived in the meantime wins.
func (dm *DistMemory) memberUnreachable(node *cluster.Node, probeErr error) {
	now := time.Now()

	switch node.State {
	case cluster.NodeAlive:
		if now.Sub(node.LastSeen) < dm.hbSuspectAfter {
			return
		}

		if !dm.membership.Transition(node.ID, cluster.NodeAlive, node.Incarnation, cluster.NodeSuspect) {
			return
		}

		dm.metrics.nodesSuspect.Add(1)

		dm.logger.Info(
			"peer marked suspect (probe failed)",
			slog.String("peer_id", string(node.ID)),
			slog.Duration("silent_for", now.Sub(node.LastSeen)),
			slog.Any("err", probeErr),
		)

	case cluster.NodeSuspect:
		if dm.hbDeadAfter <= 0 || now.Sub(node.StateSince) < dm.suspicionTimeout() {
			return
		}

		if !dm.membership.Transition(node.ID, cluster.NodeSuspect, node.Incarnation, cluster.NodeDead) {
			return
		}

		dm.metrics.nodesDead.Add(1)

		dm.logger.Warn(
			"peer declared dead and taken off the ring",
			slog.String("peer_id", string(node.ID)),
			slog.String("peer_addr", node.Address),
			slog.Duration("suspected_for", now.Sub(node.StateSince)),
		)

	case cluster.NodeDead, cluster.NodeLeft:
		return // nothing further to conclude about a member already gone

	default: // a state this build does not know is left alone
	}
}

// probeTimeout bounds one direct probe.
func (dm *DistMemory) probeTimeout() time.Duration {
	const probeFraction = 2

	return dm.hbInterval / probeFraction
}

// suspicionTimeout is how long a suspicion must stand, with probes still
// failing, before the member is declared dead: the part of the dead
// timeout that remains after the suspect timeout, and never less than
// one heartbeat, so a suspect always gets a tick in which to answer.
func (dm *DistMemory) suspicionTimeout() time.Duration {
	return max(dm.hbDeadAfter-dm.hbSuspectAfter, dm.hbInterval)
}

// indirectProbeReachable asks up to indirectProbeK alive members to probe
// targetID and reports whether any of them reached it. The relays are
// asked at once and the first success ends the wait, so the check costs
// one timeout whether the target is up, down, or the relays are slow.
func (dm *DistMemory) indirectProbeReachable(ctx context.Context, transport DistTransport, targetID cluster.NodeID) bool {
	relays := dm.pickIndirectRelays(targetID, dm.indirectProbeK)
	if len(relays) == 0 {
		return false
	}

	timeout := dm.indirectProbeTimeout
	if timeout <= 0 {
		timeout = dm.probeTimeout()
	}

	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	reached := make(chan bool, len(relays))

	for _, relay := range relays {
		go func() {
			reached <- transport.IndirectHealth(probeCtx, string(relay.ID), string(targetID)) == nil
		}()
	}

	for range relays {
		if <-reached {
			dm.metrics.indirectProbeSuccess.Add(1)

			return true
		}

		dm.metrics.indirectProbeFailure.Add(1)
	}

	return false
}

// pickIndirectRelays returns up to k random alive members other than
// self and target.
func (dm *DistMemory) pickIndirectRelays(targetID cluster.NodeID, k int) []*cluster.Node {
	if dm.membership == nil || k <= 0 {
		return nil
	}

	const relayPrealloc = 8

	candidates := make([]*cluster.Node, 0, relayPrealloc)

	for _, n := range dm.membership.List() {
		if n.ID == dm.localNode.ID || n.ID == targetID || n.State != cluster.NodeAlive {
			continue
		}

		candidates = append(candidates, n)
	}

	return sampleNodes(candidates, k)
}
