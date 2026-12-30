package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
)

const (
	topologyPath = "/v1/cluster/topology"

	// topologyFanout is how many endpoints one refresh asks. A single
	// answer would let one node that has lost sight of its peers
	// become the client's whole view; asking a few and keeping the
	// widest answer needs more than one such node to go wrong.
	topologyFanout = 3
	// topologyMemberSources is how many of those are current members.
	// The rest are seeds, so the addresses the operator configured keep
	// being consulted after the client has learned others.
	topologyMemberSources = 2
	// topologyAttemptTimeout bounds each of those requests, so a node
	// that does not answer cannot hold up the answers of the others.
	topologyAttemptTimeout = 5 * time.Second
	// topologyRefreshTimeout bounds one background refresh as a whole.
	topologyRefreshTimeout = 10 * time.Second
	// topologyBodyLimit caps a topology answer.
	topologyBodyLimit = 4 << 20

	// The two states of a member the cluster keeps on its ring. A member
	// in any other state, dead or departed, owns no keys.
	memberAlive   = "alive"
	memberSuspect = "suspect"
)

// onRing reports whether a member in this state owns keys on the nodes.
// A state this client has no name for reads as off the ring: sending a
// call to a node that may be gone costs more than leaving out one that
// is there, which the nodes make up for by forwarding.
func onRing(state string) bool { return state == memberAlive || state == memberSuspect }

// Dialing tiers, in order of preference.
const (
	tierAlive = iota
	tierSuspect
	tierSeed
	tierCount
)

// topologyAnswer is the body of GET /v1/cluster/topology.
type topologyAnswer struct {
	NodeID       string           `json:"node_id"`
	Replication  int              `json:"replication"`
	VirtualNodes int              `json:"virtual_nodes"`
	Members      []topologyMember `json:"members"`
}

// topologyMember is one member as the answering node sees it. URL is
// the base URL of the member's client API and is empty when the member
// does not advertise one.
type topologyMember struct {
	ID    string `json:"id"`
	URL   string `json:"api_url"`
	State string `json:"state"`
}

// alive and live count the members reported alive, and the members on
// the ring, alive or suspected. They rank answers against each other.
func (a *topologyAnswer) alive() int {
	count := 0

	for _, member := range a.Members {
		if member.ID != "" && member.State == memberAlive {
			count++
		}
	}

	return count
}

func (a *topologyAnswer) live() int {
	count := 0

	for _, member := range a.Members {
		if member.ID != "" && onRing(member.State) {
			count++
		}
	}

	return count
}

// view is what the client knows about the cluster at one moment. It is
// immutable once published, so the request path reads it without a
// lock.
type view struct {
	// tiers lists the endpoints to dial: members the cluster considers
	// alive, then the ones it suspects, then the seeds that are not
	// already among them. No endpoint appears twice.
	tiers [tierCount][]*endpoint
	// owners is the cluster's hash ring, or nil while it is unknown or
	// when no owner could be addressed anyway.
	owners *ownerTable
}

// place adds ep to a tier unless the view lists it already. It is used
// only while a view is being built.
func (v *view) place(tier int, ep *endpoint) {
	if !v.lists(ep) {
		v.tiers[tier] = append(v.tiers[tier], ep)
	}
}

// lists reports whether ep is one of the endpoints of the view.
func (v *view) lists(ep *endpoint) bool {
	for _, tier := range v.tiers {
		if slices.Contains(tier, ep) {
			return true
		}
	}

	return false
}

// endpoints returns every endpoint of the view in dialing order.
func (v *view) endpoints() []*endpoint {
	out := make([]*endpoint, 0, len(v.tiers[tierAlive])+len(v.tiers[tierSuspect])+len(v.tiers[tierSeed]))
	for _, tier := range v.tiers {
		out = append(out, tier...)
	}

	return out
}

// plan appends to out the endpoints to try for one request, best first:
// the endpoint the request prefers, or else the owners of its key in
// ring order when the ring is known, then every other endpoint tier by
// tier. Within a tier the starting point moves with rotation, which
// spreads the requests that have no owner to go to.
//
// The primary owner comes first for reads as well as writes. A replica
// may be a write behind, and asking the primary first keeps a caller
// reading what it has just written.
//
// A preferred endpoint was picked from an earlier view, and a refresh may
// have dropped it since, because the cluster no longer lists the node.
// It is asked first only while this view still holds it; otherwise the
// request has no first choice and starts where the rotation points.
func (v *view) plan(req *request, rotation int64, out []*endpoint) []*endpoint {
	switch {
	case req.preferred != nil:
		if v.lists(req.preferred) {
			out = append(out, req.preferred)
		}

	case v.owners != nil && req.key != "":
		out = v.owners.owners(req.key, out)
	default:
	}

	first := len(out)

	for _, tier := range v.tiers {
		count := int64(len(tier))
		for i := range count {
			ep := tier[(rotation+i)%count]
			if !slices.Contains(out[:first], ep) {
				out = append(out, ep)
			}
		}
	}

	return out
}

// topologyReply is what one endpoint answered a refresh.
type topologyReply struct {
	endpoint *endpoint
	answer   *topologyAnswer
	err      error
}

// RefreshTopology asks the cluster for its members now and updates the
// client's view. The background loop enabled by WithTopologyRefresh
// calls it on its own; call it directly to pick up a membership change
// without waiting for the next tick.
//
// It asks a few endpoints at once and keeps the answer that reports the
// most members alive. On failure the view is left as it was. When the
// endpoints do not serve the route the error matches
// ErrTopologyUnsupported.
func (c *Client) RefreshTopology(ctx context.Context) error {
	err := c.ready(ctx)
	if err != nil {
		return err
	}

	auth, err := c.authorization(ctx)
	if err != nil {
		return err
	}

	replies := c.askTopology(ctx, c.topologySources(), auth)

	best, err := bestTopology(replies)
	if err != nil {
		return err
	}

	c.adopt(best)

	return nil
}

// topologySources picks the endpoints a refresh asks: a couple of
// current members, then seeds, preferring the ones that have not failed
// recently.
func (c *Client) topologySources() []*endpoint {
	current := c.view.Load()
	rotation := c.nextRotation()

	members := rotated(slices.Concat(current.tiers[tierAlive], current.tiers[tierSuspect]), rotation)
	seeds := rotated(c.seeds, rotation)

	sources := make([]*endpoint, 0, topologyFanout)

	sources = c.takeSources(sources, members, topologyMemberSources, false)
	sources = c.takeSources(sources, seeds, topologyFanout, false)
	sources = c.takeSources(sources, members, topologyFanout, false)

	// With everything resting there is still no better use of a refresh
	// than to ask: it is how a client finds its way back.
	sources = c.takeSources(sources, seeds, topologyFanout, true)

	return c.takeSources(sources, members, topologyFanout, true)
}

// takeSources appends candidates to sources until it holds limit
// endpoints, skipping duplicates and, unless resting is set, endpoints
// that failed recently.
func (c *Client) takeSources(sources, candidates []*endpoint, limit int, resting bool) []*endpoint {
	for _, ep := range candidates {
		if len(sources) >= limit {
			break
		}

		if slices.Contains(sources, ep) || (!resting && ep.resting(&c.clock)) {
			continue
		}

		sources = append(sources, ep)
	}

	return sources
}

// rotated returns endpoints starting at the position rotation selects.
func rotated(endpoints []*endpoint, rotation int64) []*endpoint {
	count := int64(len(endpoints))
	if count == 0 {
		return nil
	}

	start := rotation % count

	return slices.Concat(endpoints[start:], endpoints[:start])
}

// askTopology requests the topology from every source at once and
// returns their replies in source order.
func (c *Client) askTopology(ctx context.Context, sources []*endpoint, auth string) []topologyReply {
	replies := make([]topologyReply, len(sources))

	var wg sync.WaitGroup

	for i, ep := range sources {
		wg.Go(func() {
			replies[i] = c.askOne(ctx, ep, auth)
		})
	}

	wg.Wait()

	return replies
}

// askOne requests the topology from one endpoint.
func (c *Client) askOne(ctx context.Context, ep *endpoint, auth string) topologyReply {
	attemptCtx, cancel := context.WithTimeout(ctx, topologyAttemptTimeout)
	defer cancel()

	req := &request{
		method:     http.MethodGet,
		path:       topologyPath,
		accept:     contentTypeJSON,
		idempotent: true,
		maxBody:    topologyBodyLimit,
	}

	body, err := c.roundTrip(attemptCtx, ep, req, auth)
	if err != nil {
		c.noteTopologyFailure(ctx, ep, err)

		return topologyReply{endpoint: ep, err: err}
	}

	ep.markHealthy()

	answer := &topologyAnswer{}

	err = json.Unmarshal(body, answer)
	if err != nil {
		return topologyReply{endpoint: ep, err: fmt.Errorf("decode topology: %w", err)}
	}

	if answer.live() == 0 {
		return topologyReply{endpoint: ep, err: errTopologyEmpty}
	}

	return topologyReply{endpoint: ep, answer: answer}
}

// noteTopologyFailure records what a failed topology request says about
// the endpoint. A node that simply does not serve this route is as fit
// as before for the routes it does serve, and a refresh that was
// cancelled says nothing.
func (c *Client) noteTopologyFailure(ctx context.Context, ep *endpoint, err error) {
	if ctx.Err() != nil {
		return
	}

	statusErr, ok := errors.AsType[*StatusError](err)
	if ok && statusErr.routeMissing() {
		return
	}

	_, health := classify(err)
	if health == healthBad {
		ep.markFailed(c.clock.now())
	}
}

// bestTopology picks the answer to adopt: the one reporting the most
// members alive, then the most members not dead, then the first asked.
// With no usable answer it returns an error holding every failure.
func bestTopology(replies []topologyReply) (*topologyAnswer, error) {
	var best *topologyAnswer

	for _, reply := range replies {
		if reply.answer == nil {
			continue
		}

		if best == nil || reply.answer.alive() > best.alive() ||
			(reply.answer.alive() == best.alive() && reply.answer.live() > best.live()) {
			best = reply.answer
		}
	}

	if best != nil {
		return best, nil
	}

	failures := make([]error, 0, len(replies))
	unsupported := false

	for _, reply := range replies {
		failures = append(failures, &endpointError{endpoint: reply.endpoint.url, err: reply.err})

		statusErr, ok := errors.AsType[*StatusError](reply.err)
		if ok && statusErr.routeMissing() {
			unsupported = true
		}
	}

	err := &allEndpointsError{failures: failures}
	if unsupported {
		return nil, fmt.Errorf("%w: %w", ErrTopologyUnsupported, err)
	}

	return nil, fmt.Errorf("hypercache: refresh topology: %w", err)
}

// adopt replaces the view with the one answer describes.
func (c *Client) adopt(answer *topologyAnswer) {
	c.mu.Lock()
	defer c.mu.Unlock()

	next := &view{}
	byNode := make(map[string]*endpoint, len(answer.Members))
	known := make(map[string]*endpoint, len(c.known))
	nodes := make([]*cluster.Node, 0, len(answer.Members))
	refused := 0

	for _, member := range answer.Members {
		if member.ID == "" || !onRing(member.State) || listed(nodes, member.ID) {
			continue
		}

		nodes = append(nodes, &cluster.Node{ID: cluster.NodeID(member.ID)})

		ep := c.memberEndpoint(member.URL, known)
		if ep == nil {
			if member.URL != "" {
				refused++
			}

			continue
		}

		known[ep.url] = ep
		byNode[member.ID] = ep

		tier := tierSuspect
		if member.State == memberAlive {
			tier = tierAlive
		}

		next.place(tier, ep)
	}

	// The seeds are what the operator vouched for. They close every
	// view, so that no answer can leave the client with nowhere to go.
	for _, seed := range c.seeds {
		known[seed.url] = seed
		next.place(tierSeed, seed)
	}

	next.owners = newOwnerTable(answer.Replication, answer.VirtualNodes, nodes, byNode)

	c.known = known
	c.view.Store(next)

	c.logger.Debug(
		"client topology refreshed",
		slog.String("answered_by", answer.NodeID),
		slog.Int("alive", len(next.tiers[tierAlive])),
		slog.Int("suspect", len(next.tiers[tierSuspect])),
		slog.Int("seeds", len(next.tiers[tierSeed])),
		slog.Int("refused_addresses", refused),
		slog.Bool("ring", next.owners != nil),
	)
}

// listed reports whether nodes already holds the member with this id.
// A member named twice would otherwise sit on the ring twice.
func listed(nodes []*cluster.Node, id string) bool {
	return slices.ContainsFunc(nodes, func(node *cluster.Node) bool { return string(node.ID) == id })
}

// memberEndpoint returns the endpoint for an address a member
// advertises, or nil when the client will not dial it. An address keeps
// the endpoint it already has, whether from an earlier member of the
// same answer (adopted) or from the previous view, which carries its
// health memory across refreshes. The caller holds mu.
func (c *Client) memberEndpoint(apiURL string, adopted map[string]*endpoint) *endpoint {
	if apiURL == "" {
		return nil
	}

	parsed, err := parseEndpoint(apiURL, false)
	if err != nil {
		return nil
	}

	// The client was given https addresses only. An answer naming a
	// plaintext one would send the request, and its credentials, in
	// the clear.
	if c.tlsOnly && !parsed.secure {
		return nil
	}

	existing, ok := adopted[parsed.url]
	if ok {
		return existing
	}

	existing, ok = c.known[parsed.url]
	if ok {
		return existing
	}

	return parsed
}

// refreshLoop keeps the view current until ctx ends: one refresh right
// away, so the client does not route blind for a whole interval, then
// one per tick.
func (c *Client) refreshLoop(ctx context.Context, interval time.Duration) {
	defer close(c.loopDone)

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	unsupported := false

	for {
		unsupported = c.refreshOnce(ctx, min(interval, topologyRefreshTimeout), unsupported)

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// refreshOnce runs one background refresh and logs its failure. It
// returns whether the cluster was found not to serve the topology
// route, which is worth a warning the first time and is routine after.
func (c *Client) refreshOnce(ctx context.Context, timeout time.Duration, unsupported bool) bool {
	refreshCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	err := c.RefreshTopology(refreshCtx)
	if err == nil || ctx.Err() != nil {
		return false
	}

	if !errors.Is(err, ErrTopologyUnsupported) {
		c.logger.Warn("client topology refresh failed", slog.Any("err", err))

		return false
	}

	level := slog.LevelWarn
	if unsupported {
		level = slog.LevelDebug
	}

	c.logger.Log(ctx, level, "client topology refresh not supported by the cluster; using the seeds", slog.Any("err", err))

	return true
}
