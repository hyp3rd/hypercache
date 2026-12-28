package backend

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	"github.com/hyp3rd/hypercache/internal/sentinel"
)

// Decommissioning takes a node out of the cluster for good, as opposed to
// stopping it for a restart. A node that is only stopped keeps its place:
// its peers notice the silence, wait out the failure detector's timeouts
// and re-create its copies from the replicas that remain, and what the
// node alone held is lost. A node that is decommissioned says that it
// leaves, so its peers take it off their rings at once, and hands every
// key it holds to the key's new owners before it reports success.
//
// The steps, in the order that keeps every acknowledged write:
//
//  1. Drain: the node refuses the writes clients send it.
//  2. Leave: the node raises its own incarnation and declares itself
//     gone (cluster.NodeLeft). Its own ring no longer names it, so it
//     refuses the writes peers still route to it.
//  3. Close: every shard stops taking new items. A write that passed the
//     ownership check a moment before step 2 either lands before its
//     shard closes, and is found by the hand-over, or is refused and not
//     acknowledged. Nothing can be stored behind the hand-over.
//  4. Announce: every member is told directly. Each one rebuilds its ring
//     without this node and starts routing to the new owners.
//  5. Hand over: every key the node holds goes to its new primary, which
//     passes it on to its replicas. A key is released here only once the
//     primary confirmed it, and the receivers keep the newer of what they
//     hold and what they are handed, so a write that reached the new
//     owners in the meantime is not overwritten.
//
// A key that had other owners is also re-created by them when the ring
// changes; the hand-over is what covers the keys only this node held and
// the writes only this node had received.

// Pace of the rounds of a hand-over that could not deliver every key.
const (
	handOverRetryBase    = 20 * time.Millisecond
	handOverRetryCeiling = time.Second
)

// DecommissionResult says what a decommission did.
type DecommissionResult struct {
	// Members is how many members there were to tell that this node
	// leaves, and Informed how many of them confirmed they heard it.
	// The others learn it from the members that did.
	Members  int
	Informed int
	// HandedOver is how many keys this node was relieved of: delivered
	// to their new owners, apart from the few that expired on the way.
	HandedOver int
}

// Decommission takes this node out of the cluster for good: it announces
// its departure and hands the keys it holds to their new owners. It
// returns once every key is delivered, or with an error when ctx ends
// first; the keys that were not delivered are then still here, and
// calling Decommission again resumes. Stop the node once it returned nil.
//
// The node stops accepting writes as soon as the call begins and does not
// rejoin by itself. A node started again under the same ID does rejoin.
//
// A node with no other member on its ring has nobody to hand its data to:
// the call returns sentinel.ErrNoOtherMember and changes nothing.
func (dm *DistMemory) Decommission(ctx context.Context) (DecommissionResult, error) {
	transport := dm.loadTransport()
	if dm.membership == nil || transport == nil {
		return DecommissionResult{}, sentinel.ErrNoOtherMember
	}

	dm.decommissionMu.Lock()
	defer dm.decommissionMu.Unlock()

	peers := dm.ringPeers()
	if len(peers) == 0 {
		return DecommissionResult{}, sentinel.ErrNoOtherMember
	}

	// A node that stops gives up its decommission with it.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	go func() {
		select {
		case <-dm.lifeCtx.Done():
			cancel()
		case <-ctx.Done():
		}
	}()

	err := dm.leave(ctx)
	if err != nil {
		return DecommissionResult{}, err
	}

	result := DecommissionResult{
		Members:  len(peers),
		Informed: dm.announceDeparture(ctx, transport, peers),
	}

	// What this node still owes its peers: writes and deletes it took
	// while one of them could not be reached.
	dm.replayHints(ctx)

	result.HandedOver, err = dm.handOverEverything(ctx, transport, peers)

	dm.logger.Info(
		"dist node decommissioned",
		slog.Int("members", result.Members),
		slog.Int("informed", result.Informed),
		slog.Int("keys_handed_over", result.HandedOver),
		slog.Any("err", err),
	)

	return result, err
}

// IsLeaving reports whether Decommission has announced this node's
// departure from the cluster.
func (dm *DistMemory) IsLeaving() bool { return dm.leaving.Load() }

// ringPeers returns the members on the ring other than this node.
func (dm *DistMemory) ringPeers() []*cluster.Node {
	members := dm.membership.List()
	peers := members[:0]

	for _, n := range members {
		if n.ID != dm.localNode.ID && n.State.OnRing() {
			peers = append(peers, n)
		}
	}

	return peers
}

// leave takes this node off its own ring and closes its shards. It does
// so once; a later call finds the node already gone.
func (dm *DistMemory) leave(ctx context.Context) error {
	err := dm.Drain(ctx)
	if err != nil {
		return err
	}

	if !dm.leaving.CompareAndSwap(false, true) {
		return nil
	}

	dm.membership.Leave(dm.localNode.ID)

	// After the ring: a write that still passed the ownership check now
	// meets either an open shard, and is seen by the hand-over, or a
	// closed one, and is refused.
	for _, sh := range dm.shards {
		sh.mu.Lock()

		sh.closed = true

		sh.mu.Unlock()
	}

	dm.logger.Info(
		"dist node leaving the cluster",
		slog.String("addr", dm.nodeAddr),
		slog.Int("keys_held", dm.itemsHeld()),
	)

	return nil
}

// announceDeparture tells every given member that this node has left and
// returns how many confirmed. Telling them directly spares the cluster
// the wait for gossip to carry the news: until a member has heard, it
// still routes to this node and refuses the keys it is handed.
func (dm *DistMemory) announceDeparture(ctx context.Context, transport DistTransport, peers []*cluster.Node) int {
	var (
		wg       sync.WaitGroup
		informed atomic.Int64
	)

	view := dm.gossipSnapshot()

	for _, peer := range peers {
		wg.Go(func() {
			callCtx, cancel := context.WithTimeout(ctx, dm.membershipRPCTimeout())
			defer cancel()

			remote, err := transport.Gossip(callCtx, string(peer.ID), view)
			if err != nil {
				dm.logger.Debug(
					"a member did not confirm this node's departure",
					slog.String("peer_id", string(peer.ID)),
					slog.Any("err", err),
				)

				return
			}

			dm.mergeGossip(remote)
			informed.Add(1)
		})
	}

	wg.Wait()

	return int(informed.Load())
}

// handOverEverything delivers every key this node holds to the key's new
// owners, round after round until none is left or ctx ends. It returns
// how many keys the node was relieved of.
//
// A round can leave keys behind when an owner is unreachable or has not
// heard yet that this node left, in which case it refuses the keys as
// not its own. Those members are told again before the next round.
func (dm *DistMemory) handOverEverything(ctx context.Context, transport DistTransport, peers []*cluster.Node) (int, error) {
	dm.rebalance.mu.Lock()
	defer dm.rebalance.mu.Unlock()

	delivered := 0
	delay := handOverRetryBase

	for {
		keys := dm.collectRebalanceWork().handOver
		if len(keys) == 0 {
			return delivered, nil
		}

		undelivered := dm.migrateItems(ctx, keys)

		delivered += len(keys) - undelivered
		if undelivered == 0 {
			continue // look once more: the round may have raced a last write
		}

		select {
		case <-ctx.Done():
			return delivered, fmt.Errorf("decommission: %d keys not handed over: %w", undelivered, ctx.Err())
		case <-time.After(delay):
		}

		delay = min(2*delay, handOverRetryCeiling)

		dm.announceDeparture(ctx, transport, peers)
	}
}
