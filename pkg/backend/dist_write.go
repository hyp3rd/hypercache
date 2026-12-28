package backend

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/hyp3rd/hypercache/internal/cluster"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// setImpl coordinates one client write.
//
// Any node can coordinate. It stamps the write with its version clock,
// applies it locally when it is one of the key's owners, and sends it to
// every other owner in parallel; owners that cannot be reached get a
// hint. The write succeeds when the number of owners that acknowledged
// it meets the configured write consistency.
//
// A write that misses its consistency level is not rolled back: it stays
// on the owners that took it and is still hinted to the rest. The error
// tells the caller the write is not yet as durable as requested.
func (dm *DistMemory) setImpl(ctx context.Context, item *cache.Item, span trace.Span) error {
	if dm.draining.Load() {
		return sentinel.ErrDraining
	}

	if dm.refuseBelowMinimum() {
		return sentinel.ErrClusterTooSmall
	}

	dm.metrics.writeAttempts.Add(1)

	owners := dm.lookupOwners(item.Key)
	if len(owners) == 0 {
		return sentinel.ErrNotOwner
	}

	if dm.traced {
		span.SetAttributes(attribute.Int("dist.owners.count", len(owners)))
	}

	item.Version = dm.clock.next()
	item.Origin = string(dm.localNode.ID)
	item.LastUpdated = time.Now()

	primaryIsRemote := owners[0] != dm.localNode.ID
	if primaryIsRemote {
		dm.metrics.forwardSet.Add(1)
	}

	acks, failed := dm.replicateSet(ctx, item, owners)

	dm.metrics.writeAcks.Add(int64(acks))

	if dm.traced {
		span.SetAttributes(attribute.Int("dist.acks", acks))
	}

	if primaryIsRemote && acks > 0 && slices.Contains(failed, owners[0]) {
		// The primary did not take the write; the remaining owners did.
		dm.metrics.writeForwardPromotion.Add(1)
	}

	if acks < dm.requiredAcks(len(owners), dm.writeConsistency) {
		dm.metrics.writeQuorumFailures.Add(1)

		return sentinel.ErrQuorumFailed
	}

	return nil
}

// removeImpl coordinates the deletion of each key the same way setImpl
// coordinates a write: the delete carries a version stamp, goes to every
// owner in parallel, is hinted to owners that could not be reached, and
// must meet the write consistency level.
func (dm *DistMemory) removeImpl(ctx context.Context, keys []string) error {
	if dm.draining.Load() {
		return sentinel.ErrDraining
	}

	if dm.refuseBelowMinimum() {
		return sentinel.ErrClusterTooSmall
	}

	var result error

	for _, key := range keys {
		if len(key) > MaxDistKeyBytes {
			continue // no such key can have been stored
		}

		owners := dm.lookupOwners(key)
		if len(owners) == 0 {
			continue
		}

		// Private copy: the key outlives this call in tombstones and
		// hints, and callers may pass a string their framework reuses.
		key = strings.Clone(key)

		primaryIsRemote := owners[0] != dm.localNode.ID
		if primaryIsRemote {
			dm.metrics.forwardRemove.Add(1)
		}

		stamp := writeStamp{version: dm.clock.next(), origin: string(dm.localNode.ID)}

		acks, failed := dm.replicateRemove(ctx, key, stamp, owners)

		if primaryIsRemote && acks > 0 && slices.Contains(failed, owners[0]) {
			// The primary did not take the delete; the remaining owners did.
			dm.metrics.writeForwardPromotion.Add(1)
		}

		if acks < dm.requiredAcks(len(owners), dm.writeConsistency) {
			dm.metrics.writeQuorumFailures.Add(1)

			result = sentinel.ErrQuorumFailed
		}
	}

	return result
}

// replicateSet applies item on every owner — locally when this node is
// one, through the transport otherwise — and returns how many owners
// acknowledged plus the remote owners that did not.
func (dm *DistMemory) replicateSet(ctx context.Context, item *cache.Item, owners []cluster.NodeID) (int, []cluster.NodeID) {
	acks := 0

	// A node that left between the owner lookup and the store keeps
	// nothing, and does not count as an owner that took the write.
	if slices.Contains(owners, dm.localNode.ID) && dm.storeItem(item) != applyRefused {
		acks = 1
	}

	remotes, failed := dm.sendSetToPeers(ctx, item, owners)

	return acks + remotes - len(failed), failed
}

// sendSetToPeers sends item to every owner other than this node and
// queues a hint for each one that fails. It returns the number of
// remote owners and the ones that failed.
func (dm *DistMemory) sendSetToPeers(ctx context.Context, item *cache.Item, owners []cluster.NodeID) (int, []cluster.NodeID) {
	remotes := countRemote(owners, dm.localNode.ID)
	if remotes == 0 {
		return 0, nil
	}

	dm.metrics.replicaFanoutSet.Add(int64(remotes))

	failed := dm.fanOut(ctx, owners, func(ctx context.Context, transport DistTransport, peer cluster.NodeID) error {
		return dm.replicateSetWithSpan(ctx, transport, peer, item)
	})

	for _, peer := range failed {
		dm.queueHint(string(peer), item, hintSourceReplication)
	}

	return remotes, failed
}

// replicateRemove applies the delete on every owner and returns how
// many acknowledged it plus the remote owners that did not.
func (dm *DistMemory) replicateRemove(
	ctx context.Context,
	key string,
	stamp writeStamp,
	owners []cluster.NodeID,
) (int, []cluster.NodeID) {
	acks := 0

	if slices.Contains(owners, dm.localNode.ID) {
		dm.storeTombstone(key, stamp)

		acks = 1
	}

	remotes, failed := dm.sendRemoveToPeers(ctx, key, stamp, owners)

	return acks + remotes - len(failed), failed
}

// sendRemoveToPeers sends the delete to every owner other than this node
// and queues a hint for each one that fails. It returns the number of
// remote owners and the ones that failed.
func (dm *DistMemory) sendRemoveToPeers(
	ctx context.Context,
	key string,
	stamp writeStamp,
	owners []cluster.NodeID,
) (int, []cluster.NodeID) {
	remotes := countRemote(owners, dm.localNode.ID)
	if remotes == 0 {
		return 0, nil
	}

	dm.metrics.replicaFanoutRemove.Add(int64(remotes))

	failed := dm.fanOut(ctx, owners, func(ctx context.Context, transport DistTransport, peer cluster.NodeID) error {
		return dm.replicateRemoveWithSpan(ctx, transport, peer, key, stamp)
	})

	for _, peer := range failed {
		dm.queueRemoveHint(string(peer), key, stamp)
	}

	return remotes, failed
}

// replicaCall sends one operation to one remote owner.
type replicaCall func(ctx context.Context, transport DistTransport, peer cluster.NodeID) error

// inlineTransport is implemented by transports whose calls complete in
// process, without network I/O. Fan-out to them runs on the caller's
// goroutine: such a call costs well under a microsecond, less than
// starting a goroutine to make it.
type inlineTransport interface {
	inline() bool
}

// fanOut runs call against every owner other than this node and returns
// the ones that failed.
//
// Over a network transport the calls run in parallel, so the wait is
// bounded by the slowest owner rather than by the sum of all of them;
// the last call runs on the caller's goroutine, so a key with one remote
// owner costs no goroutine. Over an in-process transport the calls run
// one after another (see inlineTransport).
func (dm *DistMemory) fanOut(ctx context.Context, owners []cluster.NodeID, call replicaCall) []cluster.NodeID {
	local := dm.localNode.ID

	remotes := countRemote(owners, local)
	if remotes == 0 {
		return nil
	}

	transport := dm.loadTransport()
	if transport == nil {
		return slices.DeleteFunc(slices.Clone(owners), func(peer cluster.NodeID) bool { return peer == local })
	}

	if inl, ok := transport.(inlineTransport); remotes == 1 || (ok && inl.inline()) {
		var failed []cluster.NodeID

		for _, peer := range owners {
			if peer == local {
				continue
			}

			err := call(ctx, transport, peer)
			if err != nil {
				failed = append(failed, peer)
			}
		}

		return failed
	}

	return fanOutParallel(ctx, transport, owners, local, remotes, call)
}

// fanOutParallel runs call against every owner other than local at once
// and returns the ones that failed.
func fanOutParallel(
	ctx context.Context,
	transport DistTransport,
	owners []cluster.NodeID,
	local cluster.NodeID,
	remotes int,
	call replicaCall,
) []cluster.NodeID {
	var (
		mu     sync.Mutex
		failed []cluster.NodeID
		wg     sync.WaitGroup
	)

	run := func(peer cluster.NodeID) {
		err := call(ctx, transport, peer)
		if err == nil {
			return
		}

		mu.Lock()

		failed = append(failed, peer)

		mu.Unlock()
	}

	launched := 0

	for _, peer := range owners {
		if peer == local {
			continue
		}

		launched++
		if launched == remotes {
			run(peer)

			break
		}

		wg.Go(func() { run(peer) })
	}

	wg.Wait()

	return failed
}

// countRemote returns how many owners are not the local node.
func countRemote(owners []cluster.NodeID, local cluster.NodeID) int {
	remotes := 0

	for _, owner := range owners {
		if owner != local {
			remotes++
		}
	}

	return remotes
}

// applyForwardedSet applies a write that arrived from a peer.
//
// A node refuses a write for a key it does not own in its own ring view
// and says so, rather than acknowledging something it did not keep: the
// sender must not count it toward its consistency level, and will retry
// through hinted handoff once the two views agree.
//
// replicate asks this node to pass the write on to the key's other
// owners. Coordinated client writes never set it (the coordinator fans
// out itself); rebalance migration does, so that the new primary brings
// its replicas up to date.
func (dm *DistMemory) applyForwardedSet(ctx context.Context, item *cache.Item, replicate bool) error {
	if dm.ring != nil && !dm.ownsKeyInternal(item.Key) {
		dm.metrics.writeApplyRefused.Add(1)

		return sentinel.ErrNotOwner
	}

	if item.Version == 0 {
		// Unversioned: sent by a node running the previous protocol, or
		// injected directly by a test. Order it as a write made now.
		stamped := *item

		stamped.Version = dm.clock.next()
		stamped.Origin = string(dm.localNode.ID)

		if stamped.LastUpdated.IsZero() {
			stamped.LastUpdated = time.Now()
		}

		item = &stamped
	}

	if dm.storeItem(item) == applyRefused {
		// The node left the cluster after the ownership check above.
		dm.metrics.writeApplyRefused.Add(1)

		return sentinel.ErrNotOwner
	}

	if replicate {
		dm.sendSetToPeers(ctx, item, dm.lookupOwners(item.Key))
	}

	return nil
}

// applyForwardedRemove applies a delete that arrived from a peer. It
// mirrors applyForwardedSet: ownership is checked, an unversioned delete
// is ordered as one made now, and replicate passes it on to the key's
// other owners.
func (dm *DistMemory) applyForwardedRemove(ctx context.Context, key string, stamp writeStamp, replicate bool) error {
	if dm.ring != nil && !dm.ownsKeyInternal(key) {
		dm.metrics.writeApplyRefused.Add(1)

		return sentinel.ErrNotOwner
	}

	if stamp.version == 0 {
		stamp = writeStamp{version: dm.clock.next(), origin: string(dm.localNode.ID)}
	}

	dm.storeTombstone(key, stamp)

	if replicate {
		dm.sendRemoveToPeers(ctx, key, stamp, dm.lookupOwners(key))
	}

	return nil
}

// replicateSetWithSpan opens a child span around a single replica
// ForwardSet so operators can attribute fan-out latency per peer, and
// returns the transport error for callers that count acks or queue
// hints.
func (dm *DistMemory) replicateSetWithSpan(ctx context.Context, transport DistTransport, oid cluster.NodeID, item *cache.Item) error {
	if !dm.traced {
		return transport.ForwardSet(ctx, string(oid), item, false)
	}

	ctx, span := dm.tracer.Start(
		ctx, "dist.replicate.set",
		trace.WithAttributes(attribute.String("peer.id", string(oid))),
	)
	defer span.End()

	err := transport.ForwardSet(ctx, string(oid), item, false)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}

	return err
}

// replicateRemoveWithSpan mirrors replicateSetWithSpan for delete
// fan-out, keeping the trace tree symmetric between writes and deletes.
func (dm *DistMemory) replicateRemoveWithSpan(
	ctx context.Context,
	transport DistTransport,
	oid cluster.NodeID,
	key string,
	stamp writeStamp,
) error {
	if !dm.traced {
		return transport.ForwardRemove(ctx, string(oid), key, stamp.version, stamp.origin, false)
	}

	ctx, span := dm.tracer.Start(
		ctx, "dist.replicate.remove",
		trace.WithAttributes(attribute.String("peer.id", string(oid))),
	)
	defer span.End()

	err := transport.ForwardRemove(ctx, string(oid), key, stamp.version, stamp.origin, false)
	if err != nil {
		span.RecordError(err)
		span.SetStatus(codes.Error, err.Error())
	}

	return err
}
