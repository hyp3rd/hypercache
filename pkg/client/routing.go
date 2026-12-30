package client

import (
	"slices"

	"github.com/hyp3rd/hypercache/internal/cluster"
)

const (
	// ringSizeLimit caps the positions the client builds a ring from:
	// members times virtual nodes per member. Both numbers come off the
	// wire, and the ring is only a routing hint, so an answer past the
	// limit is used without one.
	ringSizeLimit = 1 << 18
	// inlineOwners is the replication factor up to which a lookup keeps
	// its owner list on the stack.
	inlineOwners = 8
)

// ownerTable is the cluster's hash ring as the request path reads it:
// the ring, built the way the nodes build theirs so that ownership has
// one implementation, and the endpoint of every member the client can
// address.
//
// Nothing in it changes after it is built. The ring's lookup takes no
// lock and writes into a buffer the caller provides, so finding the
// owners of a key allocates nothing.
type ownerTable struct {
	ring      *cluster.Ring
	endpoints map[cluster.NodeID]*endpoint
}

// newOwnerTable builds the table for the given members. byNode maps the
// members the client can address to their endpoints. It returns nil
// when there is nothing to route by: the answer does not describe the
// ring, no owner could be addressed, or the ring would be unreasonably
// large.
func newOwnerTable(replication, virtualNodes int, nodes []*cluster.Node, byNode map[string]*endpoint) *ownerTable {
	if replication <= 0 || virtualNodes <= 0 || len(nodes) == 0 || len(byNode) == 0 {
		return nil
	}

	if virtualNodes > ringSizeLimit/len(nodes) {
		return nil
	}

	ring := cluster.NewRing(cluster.WithReplication(replication), cluster.WithVirtualNodes(virtualNodes))
	ring.Build(nodes)

	endpoints := make(map[cluster.NodeID]*endpoint, len(byNode))
	for id, ep := range byNode {
		endpoints[cluster.NodeID(id)] = ep
	}

	return &ownerTable{ring: ring, endpoints: endpoints}
}

// owners appends to out the endpoints of the members that own key, the
// primary first, and returns the extended slice.
//
// A member the client cannot address is passed over but still counts as
// an owner, so the endpoints returned are owners and never a member
// further round the ring.
func (t *ownerTable) owners(key string, out []*endpoint) []*endpoint {
	var buf [inlineOwners]cluster.NodeID

	for _, id := range t.ring.LookupInto(key, buf[:0]) {
		ep := t.endpoints[id]
		if ep != nil && !slices.Contains(out, ep) {
			out = append(out, ep)
		}
	}

	return out
}

// first returns the endpoint of the first owner of key that the client
// can address, or nil when it can address none of them. It is the
// endpoint owners names first, found without looking at the ones after
// it.
func (t *ownerTable) first(key string) *endpoint {
	var buf [inlineOwners]cluster.NodeID

	for _, id := range t.ring.LookupInto(key, buf[:0]) {
		ep := t.endpoints[id]
		if ep != nil {
			return ep
		}
	}

	return nil
}
