package backend

import (
	"context"
	"sync"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// DistTransport defines forwarding operations needed by DistMemory.
type DistTransport interface {
	// ForwardSet delivers a versioned write to nodeID, which applies it
	// with last-write-wins. A nil error means the node now holds that
	// write or a newer one. A node that does not own the key refuses
	// with sentinel.ErrNotOwner. replicate asks the node to pass the
	// write on to the key's other owners.
	ForwardSet(ctx context.Context, nodeID string, item *cache.Item, replicate bool) error
	// ForwardGet reads key from nodeID. found reports a live item. When
	// the node holds a tombstone for the key instead, found is false and
	// the returned item is non-nil, carrying only the key and the
	// tombstone's Version and Origin. When the node holds nothing for
	// the key, the item is nil.
	ForwardGet(ctx context.Context, nodeID, key string) (item *cache.Item, found bool, err error)
	// ForwardRemove delivers a versioned delete to nodeID, identified by
	// the (version, origin) stamp its coordinator assigned. The node
	// applies it with last-write-wins and refuses keys it does not own,
	// exactly as for ForwardSet. A zero version is an unversioned delete
	// from a node running the previous protocol; the receiver orders it
	// as a delete made on arrival.
	ForwardRemove(ctx context.Context, nodeID, key string, version uint64, origin string, replicate bool) error
	// Health asks nodeID whether it is up. It answers nil only when the
	// node that replied is the one asked for: a different node listening
	// on the same address (a restart under a new ID) is a failed probe.
	// A node that is draining still answers; draining is not dying.
	Health(ctx context.Context, nodeID string) error
	// IndirectHealth asks `relayNodeID` to probe `targetNodeID` on the
	// caller's behalf. Used by the SWIM-style indirect-probe path: when
	// a direct probe to target fails, several relay nodes are asked to
	// probe target; if any of them succeeds, the target is alive and
	// the caller's local network was the issue, not the target.
	// Returns nil when the relay reports the target reachable.
	IndirectHealth(ctx context.Context, relayNodeID, targetNodeID string) error
	// Gossip exchanges membership with targetNodeID: the caller sends
	// the members it knows and receives the members the target knows
	// after merging them. One call spreads news in both directions and
	// lets a node that hears it is suspected answer at once.
	Gossip(ctx context.Context, targetNodeID string, members []GossipMember) ([]GossipMember, error)
	// Join is Gossip addressed to whoever listens at address, for when
	// the caller does not know that node's ID yet: a seed, or a peer
	// that fell out of its view. The reply names the node and everything
	// it knows.
	Join(ctx context.Context, address string, members []GossipMember) ([]GossipMember, error)
	// Sync carries one step of anti-entropy to nodeID: a request for
	// its summary of the keys shared with the caller, for what it holds
	// in part of that key space, for items, or to apply writes and
	// deletes. See SyncRequest.
	Sync(ctx context.Context, nodeID string, req *SyncRequest) (*SyncResponse, error)
	// ListKeys returns one page of the keys nodeID holds that match
	// pattern: the ones that sort after `after`, in ascending order, at
	// most limit of them. An empty pattern matches every key, one with a
	// glob character (* ? [) is a glob, anything else is a prefix. The
	// node sends one page however many keys it holds, so the cost of a
	// call is bounded by limit on the wire and in memory.
	ListKeys(ctx context.Context, nodeID, pattern, after string, limit int) (KeyPage, error)
}

// GossipMember is one member as it travels between nodes. It stays a
// separate type from cluster.Node so the wire schema does not drift when
// the cluster package grows internal fields.
type GossipMember struct {
	ID          string `json:"id"`
	Address     string `json:"address"`
	State       string `json:"state"`
	Incarnation uint64 `json:"incarnation"`
	// APIURL is the base URL of the member's client-facing API, when it
	// advertises one.
	APIURL string `json:"api_url,omitempty"`
	// DeadForMs is, for a member that is dead or has left, how long the
	// sender has held it so. The receiver keeps counting from there, so
	// every node forgets such a member at about the same moment; counting
	// from its own arrival instead, each node that had forgotten the
	// member would learn of it again from one that had not, and the
	// record would circulate forever.
	DeadForMs int64 `json:"dead_for_ms,omitempty"`
}

// gossipMember projects a node onto its wire shape.
func gossipMember(n *cluster.Node, now time.Time) GossipMember {
	member := GossipMember{
		ID:          string(n.ID),
		Address:     n.Address,
		State:       n.State.String(),
		Incarnation: n.Incarnation,
		APIURL:      n.APIURL,
	}

	if n.State.Gone() {
		member.DeadForMs = max(now.Sub(n.StateSince).Milliseconds(), 0)
	}

	return member
}

// parseGossipState maps a wire state to the internal one. A state this
// build does not know is reported as such rather than read as alive: a
// claim that cannot be understood must not be acted on.
func parseGossipState(s string) (cluster.NodeState, bool) {
	switch s {
	case "alive":
		return cluster.NodeAlive, true
	case "suspect":
		return cluster.NodeSuspect, true
	case "dead":
		return cluster.NodeDead, true
	case "left":
		return cluster.NodeLeft, true
	default:
		return cluster.NodeAlive, false
	}
}

// InProcessTransport implements DistTransport for multiple DistMemory instances in the same process.
type InProcessTransport struct {
	mu       sync.RWMutex
	backends map[string]*DistMemory
}

// NewInProcessTransport creates a new empty transport.
func NewInProcessTransport() *InProcessTransport {
	return &InProcessTransport{backends: map[string]*DistMemory{}}
}

// Register adds backends; safe to call multiple times.
func (t *InProcessTransport) Register(b *DistMemory) {
	if b != nil && b.localNode != nil {
		t.mu.Lock()

		t.backends[string(b.localNode.ID)] = b
		t.mu.Unlock()
	}
}

// Unregister removes a backend (simulate failure in tests).
func (t *InProcessTransport) Unregister(id string) {
	t.mu.Lock()
	delete(t.backends, id)
	t.mu.Unlock()
}

// ForwardSet forwards a set operation to the specified backend node.
func (t *InProcessTransport) ForwardSet(ctx context.Context, nodeID string, item *cache.Item, replicate bool) error {
	b, ok := t.lookup(nodeID)
	if !ok {
		return sentinel.ErrBackendNotFound
	}

	return b.applyForwardedSet(ctx, item, replicate)
}

// ForwardGet forwards a get operation to the specified backend node.
func (t *InProcessTransport) ForwardGet(_ context.Context, nodeID, key string) (*cache.Item, bool, error) {
	b, ok := t.lookup(nodeID)
	if !ok {
		return nil, false, sentinel.ErrBackendNotFound
	}

	if !b.hydrated.Load() {
		return nil, false, sentinel.ErrNodeCatchingUp
	}

	if item, found := b.loadLocal(key); found {
		return item, true, nil
	}

	if tomb, deleted := b.localTombstone(key); deleted {
		return tombstoneItem(key, tomb.stamp()), false, nil
	}

	return nil, false, nil
}

// ForwardRemove forwards a remove operation.
func (t *InProcessTransport) ForwardRemove(
	ctx context.Context,
	nodeID, key string,
	version uint64,
	origin string,
	replicate bool,
) error {
	b, ok := t.lookup(nodeID)
	if !ok {
		return sentinel.ErrBackendNotFound
	}

	return b.applyForwardedRemove(ctx, key, writeStamp{version: version, origin: origin}, replicate)
}

// Health probes a backend.
func (t *InProcessTransport) Health(_ context.Context, nodeID string) error {
	if _, ok := t.lookup(nodeID); !ok {
		return sentinel.ErrBackendNotFound
	}

	return nil
}

// IndirectHealth asks the relay backend to probe target. In-process the
// relay's perspective on target is the same lookup table, so this is
// equivalent to a direct probe — tests that wire two InProcessTransport
// instances per cluster will exercise the relay-failure path naturally.
func (t *InProcessTransport) IndirectHealth(ctx context.Context, relayNodeID, targetNodeID string) error {
	relay, ok := t.lookup(relayNodeID)
	if !ok {
		return sentinel.ErrBackendNotFound
	}

	rt := relay.loadTransport()
	if rt == nil {
		return errNoTransport
	}

	return rt.Health(ctx, targetNodeID)
}

// Gossip hands the members to the target backend and returns its view,
// the in-process equivalent of the HTTP `/internal/gossip` exchange.
func (t *InProcessTransport) Gossip(_ context.Context, targetNodeID string, members []GossipMember) ([]GossipMember, error) {
	target, ok := t.lookup(targetNodeID)
	if !ok {
		return nil, sentinel.ErrBackendNotFound
	}

	return target.acceptGossip(members), nil
}

// Join exchanges membership with the backend registered under address.
func (t *InProcessTransport) Join(_ context.Context, address string, members []GossipMember) ([]GossipMember, error) {
	target, ok := t.lookupAddress(address)
	if !ok {
		return nil, sentinel.ErrBackendNotFound
	}

	return target.acceptGossip(members), nil
}

// Sync hands the request to the target backend.
func (t *InProcessTransport) Sync(ctx context.Context, nodeID string, req *SyncRequest) (*SyncResponse, error) {
	b, ok := t.lookup(nodeID)
	if !ok {
		return nil, sentinel.ErrBackendNotFound
	}

	return b.serveSync(ctx, req)
}

// ListKeys asks the node for one page of its matching keys. In process
// that is a direct scan of its shards.
func (t *InProcessTransport) ListKeys(_ context.Context, nodeID, pattern, after string, limit int) (KeyPage, error) {
	b, ok := t.lookup(nodeID)
	if !ok {
		return KeyPage{}, sentinel.ErrBackendNotFound
	}

	matcher, err := buildKeyMatcher(pattern)
	if err != nil {
		return KeyPage{}, err
	}

	return b.localKeyPage(matcher, after, limit), nil
}

func (t *InProcessTransport) lookup(nodeID string) (*DistMemory, bool) {
	t.mu.RLock()

	b, ok := t.backends[nodeID]
	t.mu.RUnlock()

	return b, ok
}

// lookupAddress finds the backend that advertises address.
func (t *InProcessTransport) lookupAddress(address string) (*DistMemory, bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	for _, b := range t.backends {
		if b.localNode.Address == address {
			return b, true
		}
	}

	return nil, false
}

// inline reports that calls complete in process, so fan-out to this
// transport runs on the caller's goroutine.
func (*InProcessTransport) inline() bool { return true }
