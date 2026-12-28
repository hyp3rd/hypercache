package tests

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/hyp3rd/ewrap"

	"github.com/hyp3rd/hypercache/internal/cluster"
	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// errLinkCut is what a call across a cut link returns.
var errLinkCut = ewrap.New("test network: link cut")

// SplitNetwork is an in-process network whose links can be cut. Unlike
// SetupInProcessCluster, every node on it keeps its own membership and
// ring, so nodes can disagree about who is in the cluster - which is the
// only way to exercise partitions, rejoins and divergent views.
type SplitNetwork struct {
	inner *backend.InProcessTransport

	mu       sync.RWMutex
	cut      map[[2]string]struct{} // unordered pairs of node IDs
	hung     map[string]struct{}    // nodes that accept calls and never answer
	addrToID map[string]string
}

// NewSplitNetwork returns a network with every link up.
func NewSplitNetwork() *SplitNetwork {
	return &SplitNetwork{
		inner:    backend.NewInProcessTransport(),
		cut:      map[[2]string]struct{}{},
		hung:     map[string]struct{}{},
		addrToID: map[string]string{},
	}
}

// SplitNodeAddr is the address a node with the given ID uses on the
// network.
func SplitNodeAddr(id string) string { return id + ":7946" }

// AddNode builds a node with its own membership, attaches it to the
// network and schedules its Stop. seeds are written as the caller wants
// them tested: `id@addr` or a bare address.
func (n *SplitNetwork) AddNode(tb testing.TB, id string, seeds []string, opts ...backend.DistMemoryOption) *backend.DistMemory {
	tb.Helper()

	n.registerAddress(id)

	all := append([]backend.DistMemoryOption{
		backend.WithDistNode(id, SplitNodeAddr(id)),
		backend.WithDistSeeds(seeds),
		backend.WithDistTransport(&splitTransport{net: n, self: id}),
	}, opts...)

	bi, err := backend.NewDistMemory(context.Background(), all...)
	if err != nil {
		tb.Fatalf("node %s: %v", id, err)
	}

	dm, ok := bi.(*backend.DistMemory)
	if !ok {
		tb.Fatalf("node %s: expected *backend.DistMemory, got %T", id, bi)
	}

	StopOnCleanup(tb, dm)
	n.inner.Register(dm)

	return dm
}

// Crash removes a node from the network and stops it: calls to it fail
// as they would for a dead process.
func (n *SplitNetwork) Crash(dm *backend.DistMemory) {
	n.inner.Unregister(string(dm.LocalNodeID()))

	_ = dm.Stop(context.Background())
}

// Isolate cuts every link between id and the other given nodes.
func (n *SplitNetwork) Isolate(id string, others ...string) {
	n.mu.Lock()
	defer n.mu.Unlock()

	for _, other := range others {
		n.cut[linkKey(id, other)] = struct{}{}
	}
}

// Heal restores every link.
func (n *SplitNetwork) Heal() {
	n.mu.Lock()
	defer n.mu.Unlock()

	clear(n.cut)
}

// Hang makes calls to id block until the caller gives up, the way a
// black-holed address behaves.
func (n *SplitNetwork) Hang(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.hung[id] = struct{}{}
}

func (n *SplitNetwork) registerAddress(id string) {
	n.mu.Lock()
	defer n.mu.Unlock()

	n.addrToID[SplitNodeAddr(id)] = id
}

// idAt returns the ID of the node registered at address.
func (n *SplitNetwork) idAt(address string) (string, bool) {
	n.mu.RLock()
	defer n.mu.RUnlock()

	id, known := n.addrToID[address]

	return id, known
}

func linkKey(a, b string) [2]string {
	if a > b {
		a, b = b, a
	}

	return [2]string{a, b}
}

// reach decides what a call from one node to another does: fail at once
// on a cut link, block until the context ends on a hung node, or go
// through.
func (n *SplitNetwork) reach(ctx context.Context, from, to string) error {
	n.mu.RLock()

	_, cut := n.cut[linkKey(from, to)]
	_, hung := n.hung[to]

	n.mu.RUnlock()

	if cut {
		return errLinkCut
	}

	if hung {
		<-ctx.Done()

		return ewrap.Wrap(ctx.Err(), "test network: peer never answered")
	}

	return nil
}

// splitTransport is one node's view of a SplitNetwork.
type splitTransport struct {
	net  *SplitNetwork
	self string
}

func (t *splitTransport) ForwardSet(ctx context.Context, nodeID string, item *cache.Item, replicate bool) error {
	err := t.net.reach(ctx, t.self, nodeID)
	if err != nil {
		return err
	}

	return t.net.inner.ForwardSet(ctx, nodeID, item, replicate)
}

func (t *splitTransport) ForwardGet(ctx context.Context, nodeID, key string) (*cache.Item, bool, error) {
	err := t.net.reach(ctx, t.self, nodeID)
	if err != nil {
		return nil, false, err
	}

	return t.net.inner.ForwardGet(ctx, nodeID, key)
}

func (t *splitTransport) ForwardRemove(
	ctx context.Context,
	nodeID, key string,
	version uint64,
	origin string,
	replicate bool,
) error {
	err := t.net.reach(ctx, t.self, nodeID)
	if err != nil {
		return err
	}

	return t.net.inner.ForwardRemove(ctx, nodeID, key, version, origin, replicate)
}

func (t *splitTransport) Health(ctx context.Context, nodeID string) error {
	err := t.net.reach(ctx, t.self, nodeID)
	if err != nil {
		return err
	}

	return t.net.inner.Health(ctx, nodeID)
}

// IndirectHealth reaches the relay over this node's links; the relay then
// probes the target over its own.
func (t *splitTransport) IndirectHealth(ctx context.Context, relayNodeID, targetNodeID string) error {
	err := t.net.reach(ctx, t.self, relayNodeID)
	if err != nil {
		return err
	}

	return t.net.inner.IndirectHealth(ctx, relayNodeID, targetNodeID)
}

func (t *splitTransport) Gossip(ctx context.Context, targetNodeID string, members []backend.GossipMember) ([]backend.GossipMember, error) {
	err := t.net.reach(ctx, t.self, targetNodeID)
	if err != nil {
		return nil, err
	}

	return t.net.inner.Gossip(ctx, targetNodeID, members)
}

func (t *splitTransport) Join(ctx context.Context, address string, members []backend.GossipMember) ([]backend.GossipMember, error) {
	if id, known := t.net.idAt(address); known {
		err := t.net.reach(ctx, t.self, id)
		if err != nil {
			return nil, err
		}
	}

	return t.net.inner.Join(ctx, address, members)
}

func (t *splitTransport) Sync(ctx context.Context, nodeID string, req *backend.SyncRequest) (*backend.SyncResponse, error) {
	err := t.net.reach(ctx, t.self, nodeID)
	if err != nil {
		return nil, err
	}

	return t.net.inner.Sync(ctx, nodeID, req)
}

func (t *splitTransport) ListKeys(ctx context.Context, nodeID, pattern, after string, limit int) (backend.KeyPage, error) {
	err := t.net.reach(ctx, t.self, nodeID)
	if err != nil {
		return backend.KeyPage{}, err
	}

	return t.net.inner.ListKeys(ctx, nodeID, pattern, after, limit)
}

// Eventually polls check until it returns true or the timeout passes, and
// reports whether it ever did.
func Eventually(timeout time.Duration, check func() bool) bool {
	const pollEvery = 5 * time.Millisecond

	deadline := time.Now().Add(timeout)

	for {
		if check() {
			return true
		}

		if time.Now().After(deadline) {
			return false
		}

		time.Sleep(pollEvery)
	}
}

// MemberState returns the state dm holds for id, and whether it knows the
// member at all.
func MemberState(dm *backend.DistMemory, id string) (cluster.NodeState, bool) {
	node, known := dm.Membership().Get(cluster.NodeID(id))

	return node.State, known
}

// SeesAlive reports whether dm believes every given member is alive.
func SeesAlive(dm *backend.DistMemory, ids ...string) bool {
	for _, id := range ids {
		state, known := MemberState(dm, id)
		if !known || state != cluster.NodeAlive {
			return false
		}
	}

	return true
}
