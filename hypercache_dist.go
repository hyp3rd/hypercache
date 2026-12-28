package hypercache

import (
	"context"

	"github.com/hyp3rd/hypercache/internal/cluster"
	"github.com/hyp3rd/hypercache/internal/eventbus"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
)

// EventBus returns the in-process broadcaster the distributed
// backend uses to publish topology changes (`members`,
// `heartbeat`). Returns nil when the backend is not DistMemory —
// the management HTTP server's SSE handler treats nil as
// "streaming unsupported" and falls back to a 503.
//
// The bus is owned by DistMemory and lives until the backend's
// lifecycle context is cancelled. SSE handlers Subscribe via the
// request context so they're reaped when either the client
// disconnects or the cache shuts down.
func (hyperCache *HyperCache[T]) EventBus() *eventbus.Bus {
	if dm, ok := any(hyperCache.backend).(*backend.DistMemory); ok {
		return dm.EventBus()
	}

	return nil
}

// DistMetrics returns distributed backend metrics if the underlying backend is DistMemory.
// Returns nil if unsupported.
func (hyperCache *HyperCache[T]) DistMetrics() any { // generic any to avoid exporting type into core interface
	if dm, ok := any(hyperCache.backend).(*backend.DistMemory); ok {
		m := dm.Metrics()

		return m
	}

	return nil
}

// ClusterOwners returns the owners for a key if the distributed backend supports it; otherwise empty slice.
func (hyperCache *HyperCache[T]) ClusterOwners(key string) []string {
	if dm, ok := any(hyperCache.backend).(*backend.DistMemory); ok {
		owners := dm.DebugOwners(key)

		out := make([]string, 0, len(owners))
		for _, o := range owners {
			out = append(out, string(o))
		}

		return out
	}

	return nil
}

// ClusterKeys enumerates keys across the whole cluster, optionally
// filtered by `pattern` (prefix when no glob metacharacters are
// present, glob via path.Match otherwise — see backend.ListKeys for
// the canonical semantics). `maxResults` caps the merged-and-deduped
// result set; 0 picks the backend default. Returns a passthrough
// pointer-typed result, or nil when the backend isn't a DistMemory
// (callers treat nil as "feature unsupported" and surface 501/404).
//
// Best-effort: peer fan-out failures populate `PartialNodes` rather
// than failing the whole call, mirroring read-repair / hint-replay
// semantics elsewhere.
func (hyperCache *HyperCache[T]) ClusterKeys(
	ctx context.Context,
	pattern string,
	maxResults int,
) (*backend.ListKeysResult, error) {
	dm, ok := any(hyperCache.backend).(*backend.DistMemory)
	if !ok {
		return nil, nil //nolint:nilnil // explicit "feature unsupported" sentinel for callers to detect
	}

	res, err := dm.ListKeys(ctx, pattern, maxResults)
	if err != nil {
		return nil, err
	}

	return &res, nil
}

// ClusterKeysPage returns one page of the cluster's keys that match
// pattern: the keys that sort after `after`, at most limit of them, in
// ascending order and each once. Pass the last key of a page as `after`
// to read the next; Truncated on the result says whether there is one.
// See backend.DistMemory.ListKeysAfter. A page costs every node one page,
// however many keys match, which makes this the call to walk a large key
// space with. Returns nil when the backend is not a DistMemory.
func (hyperCache *HyperCache[T]) ClusterKeysPage(
	ctx context.Context,
	pattern, after string,
	limit int,
) (*backend.ListKeysResult, error) {
	dm, ok := any(hyperCache.backend).(*backend.DistMemory)
	if !ok {
		return nil, nil //nolint:nilnil // explicit "feature unsupported" sentinel for callers to detect
	}

	res, err := dm.ListKeysAfter(ctx, pattern, after, limit)
	if err != nil {
		return nil, err
	}

	return &res, nil
}

// DistMembershipSnapshot returns a snapshot of membership if distributed backend; otherwise nil slice.
//
//nolint:nonamedreturns
func (hyperCache *HyperCache[T]) DistMembershipSnapshot() (members []struct {
	ID          string
	Address     string
	State       string
	Incarnation uint64
}, replication, vnodes int,
) {
	if dm, ok := any(hyperCache.backend).(*backend.DistMemory); ok {
		membership := dm.Membership()
		ring := dm.Ring()

		if membership == nil || ring == nil {
			return nil, 0, 0
		}

		nodes := membership.List()
		out := make([]struct {
			ID          string
			Address     string
			State       string
			Incarnation uint64
		}, 0, len(nodes))

		for _, node := range nodes {
			out = append(out, struct {
				ID          string
				Address     string
				State       string
				Incarnation uint64
			}{
				ID:          string(node.ID),
				Address:     node.Address,
				State:       node.State.String(),
				Incarnation: node.Incarnation,
			})
		}

		return out, ring.Replication(), ring.VirtualNodesPerNode()
	}

	return nil, 0, 0
}

// DistRingHashSpots returns vnode hashes as hex strings if available (debug).
func (hyperCache *HyperCache[T]) DistRingHashSpots() []string {
	if dm, ok := any(hyperCache.backend).(*backend.DistMemory); ok {
		if ring := dm.Ring(); ring != nil {
			return ring.VNodeHashes()
		}
	}

	return nil
}

// DistDrain marks the underlying distributed backend for graceful
// shutdown when one is configured: /health flips to 503 on the dist
// HTTP listener, Set/Remove return sentinel.ErrDraining, Get
// continues to serve. Returns nil when the backend is not a
// DistMemory (no-op for in-memory and Redis backends), so callers
// don't need to type-check before invoking it.
//
// One-way and idempotent. Operators clear it by restarting the
// process after Drain settles and the cache has been Stopped.
func (hyperCache *HyperCache[T]) DistDrain(ctx context.Context) error {
	dm, ok := any(hyperCache.backend).(*backend.DistMemory)
	if !ok {
		return nil
	}

	return dm.Drain(ctx)
}

// DistDecommission takes the node of a distributed backend out of its
// cluster for good: the node announces its departure, so its peers stop
// routing to it at once, and hands every key it holds to the key's new
// owners before the call returns. See backend.DistMemory.Decommission.
// Stop the cache once it returned nil.
//
// It returns ErrInvalidBackendType when the backend is not distributed.
func (hyperCache *HyperCache[T]) DistDecommission(ctx context.Context) (backend.DecommissionResult, error) {
	dm, ok := any(hyperCache.backend).(*backend.DistMemory)
	if !ok {
		return backend.DecommissionResult{}, sentinel.ErrInvalidBackendType
	}

	return dm.Decommission(ctx)
}

// DistHeartbeatMetrics returns distributed heartbeat metrics if supported.
func (hyperCache *HyperCache[T]) DistHeartbeatMetrics() any {
	if dm, ok := any(hyperCache.backend).(*backend.DistMemory); ok {
		m := dm.Metrics()

		return map[string]any{
			"heartbeatSuccess":   m.HeartbeatSuccess,
			"heartbeatFailure":   m.HeartbeatFailure,
			"nodesRemoved":       m.NodesRemoved,
			"readPrimaryPromote": m.ReadPrimaryPromote,
		}
	}

	return nil
}

// ClusterMember is one member of the cluster as a client sees it.
type ClusterMember struct {
	ID string
	// APIURL is the base URL of the member's client API, empty when the
	// member does not advertise one.
	APIURL string
	// State is "alive", "suspect" or "dead". A member that was
	// decommissioned is not listed at all: it is no longer part of the
	// cluster a client talks to.
	State string
}

// ClusterTopology is what a client needs to route its own requests: the
// members, and the two parameters of the hash ring that places keys on
// them.
type ClusterTopology struct {
	NodeID       string
	Replication  int
	VirtualNodes int
	Members      []ClusterMember
}

// ClusterTopology returns the cluster as this node sees it. The second
// result is false when the backend is not distributed.
func (hyperCache *HyperCache[T]) ClusterTopology() (ClusterTopology, bool) {
	dm, ok := any(hyperCache.backend).(*backend.DistMemory)
	if !ok || dm.Membership() == nil || dm.Ring() == nil {
		return ClusterTopology{}, false
	}

	nodes := dm.Membership().List()

	topology := ClusterTopology{
		NodeID:       string(dm.LocalNodeID()),
		Replication:  dm.Ring().Replication(),
		VirtualNodes: dm.Ring().VirtualNodesPerNode(),
		Members:      make([]ClusterMember, 0, len(nodes)),
	}

	for _, node := range nodes {
		if node.State == cluster.NodeLeft {
			continue
		}

		topology.Members = append(topology.Members, ClusterMember{
			ID:     string(node.ID),
			APIURL: node.APIURL,
			State:  node.State.String(),
		})
	}

	return topology, true
}

// DistReady reports whether the distributed backend has finished
// catching up with its peers after starting. Backends that are not
// distributed are always ready.
func (hyperCache *HyperCache[T]) DistReady() bool {
	dm, ok := any(hyperCache.backend).(*backend.DistMemory)
	if !ok {
		return true
	}

	return dm.Ready()
}

// DistClusterTooSmall reports whether a distributed backend sees fewer
// cluster members than its configured minimum
// (backend.WithDistMinClusterSize) and has therefore stopped serving. It
// is false for every other backend and for one without a minimum.
func (hyperCache *HyperCache[T]) DistClusterTooSmall() bool {
	dm, ok := any(hyperCache.backend).(*backend.DistMemory)

	return ok && dm.ClusterTooSmall()
}

// DistIsDraining reports whether DistDrain was called on a distributed
// backend. It is false for every other backend.
func (hyperCache *HyperCache[T]) DistIsDraining() bool {
	dm, ok := any(hyperCache.backend).(*backend.DistMemory)

	return ok && dm.IsDraining()
}
