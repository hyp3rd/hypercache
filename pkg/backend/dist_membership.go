package backend

import (
	"context"
	"crypto/rand"
	"log/slog"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
)

// Bounds on what a gossip claim may carry. They are far above anything a
// real deployment uses and exist so one malformed message cannot bloat
// every node's view.
const (
	maxGossipIDLength      = 255
	maxGossipAddressLength = 255
	maxGossipAPIURLLength  = 2048
	// maxGossipDeadForMs caps the age a death notice may claim (a year),
	// which keeps the arithmetic on it far from overflow.
	maxGossipDeadForMs = int64(365 * 24 * time.Hour / time.Millisecond)
)

// Timing of the calls that maintain membership.
const (
	// initialJoinBudget caps how long construction waits for seeds to
	// answer. A seed that refuses the connection fails at once; the
	// budget only matters for one that never answers.
	initialJoinBudget = 2 * time.Second
	// membershipRPCFloor / membershipRPCCeiling bound one membership
	// exchange, whatever the configured intervals are.
	membershipRPCFloor   = 250 * time.Millisecond
	membershipRPCCeiling = 2 * time.Second
	// seedRetryBase is the first delay before a seed that did not answer
	// is tried again when no membership loop sets a faster pace.
	seedRetryBase = time.Second
	// seedRetryCeiling caps the delay between attempts on one seed.
	seedRetryCeiling = 30 * time.Second
	// seedRetryMaxDoublings stops the backoff from overflowing.
	seedRetryMaxDoublings = 16
	// deadRetentionFactor and deadRetentionFloor size the default time a
	// dead member is remembered: long enough for the news to reach every
	// node, so a stale alive claim still in circulation is rejected.
	deadRetentionFactor = 10
	deadRetentionFloor  = time.Minute
)

// seedSpec is one configured seed: where to find a node and, when the
// operator wrote `id@addr`, who it is expected to be.
type seedSpec struct {
	id   string
	addr string
}

// seedAttempt remembers when a seed that did not answer is due again.
type seedAttempt struct {
	failures int
	next     time.Time
}

// seedBook is the node's list of seeds and the retry state of each.
type seedBook struct {
	mu       sync.Mutex
	specs    []seedSpec
	attempts map[string]*seedAttempt // by address
	joining  bool                    // a background join round is running
}

// parseSeedSpec splits a seed entry into id and address. `id@addr` names
// the node expected at the address; a bare `addr` only says where to
// look, and the node found there says who it is.
func parseSeedSpec(raw string) seedSpec {
	id, addr, found := strings.Cut(raw, "@")
	if !found {
		return seedSpec{addr: strings.TrimSpace(raw)}
	}

	return seedSpec{id: strings.TrimSpace(id), addr: strings.TrimSpace(addr)}
}

// WithDistAdvertiseAddr sets the address other nodes use to reach this
// one, when it differs from the address the node listens on (a wildcard
// bind such as ":7946", a container behind a published port). Left
// unset, the listen address is advertised.
func WithDistAdvertiseAddr(address string) DistMemoryOption {
	return func(dm *DistMemory) { dm.advertiseAddr = strings.TrimSpace(address) }
}

// WithDistAPIURL sets the base URL of this node's client-facing API. It
// travels with membership so any node can tell a client where every
// other node serves clients.
func WithDistAPIURL(apiURL string) DistMemoryOption {
	return func(dm *DistMemory) { dm.apiURL = strings.TrimRight(strings.TrimSpace(apiURL), "/") }
}

// WithDistDeadMemberRetention sets how long a member declared dead is
// remembered before it is forgotten. While it is remembered, a stale
// claim that it is alive is rejected; the member itself can always come
// back. The default is ten times the dead timeout, at least one minute.
func WithDistDeadMemberRetention(d time.Duration) DistMemoryOption {
	return func(dm *DistMemory) {
		if d > 0 {
			dm.deadRetention = d
		}
	}
}

// AddPeer introduces the node listening at address. The node is asked who
// it is and which members it knows, exactly as a seed is, and the address
// is kept as a seed so the question is asked again if nobody answers yet.
func (dm *DistMemory) AddPeer(address string) {
	if dm == nil || dm.membership == nil || address == "" || address == dm.localNode.Address {
		return
	}

	dm.seeds.add(seedSpec{addr: address})

	transport := dm.loadTransport()
	if transport == nil {
		return
	}

	err := dm.joinAddress(dm.lifeCtx, transport, address)
	if err != nil {
		dm.seeds.failed(address, time.Now(), dm.seedRetryDelay)

		dm.logger.Info(
			"peer did not answer; it is kept as a seed and asked again",
			slog.String("peer_addr", address),
			slog.Any("err", err),
		)

		return
	}

	dm.seeds.answered(address)

	dm.logger.Info(
		"peer added to membership",
		slog.String("peer_addr", address),
		slog.Int("members_after", len(dm.membership.List())),
	)
}

// RemovePeer forgets the members at address and stops treating the
// address as a seed. It changes this node's view only: a node that is
// still running and reachable comes back through gossip.
func (dm *DistMemory) RemovePeer(address string) {
	if dm == nil || dm.membership == nil || address == "" {
		return
	}

	dm.seeds.remove(address)

	for _, n := range dm.membership.List() {
		if n.Address != address || n.ID == dm.localNode.ID {
			continue
		}

		dm.membership.Remove(n.ID)

		dm.logger.Info(
			"peer removed from membership",
			slog.String("peer_id", string(n.ID)),
			slog.String("peer_addr", address),
			slog.Int("members_after", len(dm.membership.List())),
		)
	}
}

// add registers a seed unless its address is already known.
func (b *seedBook) add(spec seedSpec) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if slices.ContainsFunc(b.specs, func(s seedSpec) bool { return s.addr == spec.addr }) {
		return
	}

	b.specs = append(b.specs, spec)
}

// remove forgets a seed address.
func (b *seedBook) remove(addr string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.specs = slices.DeleteFunc(b.specs, func(s seedSpec) bool { return s.addr == addr })

	delete(b.attempts, addr)
}

// due returns the seeds among unresolved whose next attempt has come.
func (b *seedBook) due(unresolved []seedSpec, now time.Time) []seedSpec {
	b.mu.Lock()
	defer b.mu.Unlock()

	out := unresolved[:0:0]

	for _, spec := range unresolved {
		if attempt, waiting := b.attempts[spec.addr]; waiting && now.Before(attempt.next) {
			continue
		}

		out = append(out, spec)
	}

	return out
}

// failed records that a seed did not answer and schedules its next
// attempt.
func (b *seedBook) failed(addr string, now time.Time, delay func(failures int) time.Duration) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.attempts == nil {
		b.attempts = make(map[string]*seedAttempt)
	}

	attempt := b.attempts[addr]
	if attempt == nil {
		attempt = &seedAttempt{}
		b.attempts[addr] = attempt
	}

	attempt.failures++

	attempt.next = now.Add(delay(attempt.failures))
}

// answered clears a seed's retry state.
func (b *seedBook) answered(addr string) {
	b.mu.Lock()
	defer b.mu.Unlock()

	delete(b.attempts, addr)
}

// list returns a copy of the configured seeds.
func (b *seedBook) list() []seedSpec {
	b.mu.Lock()
	defer b.mu.Unlock()

	return slices.Clone(b.specs)
}

// beginRound claims the right to run a background join round. Only one
// runs at a time.
func (b *seedBook) beginRound() bool {
	b.mu.Lock()
	defer b.mu.Unlock()

	if b.joining {
		return false
	}

	b.joining = true

	return true
}

func (b *seedBook) endRound() {
	b.mu.Lock()
	defer b.mu.Unlock()

	b.joining = false
}

// initMembershipIfNeeded sets up membership/ring and local node defaults.
func (dm *DistMemory) initMembershipIfNeeded() {
	if dm.membership == nil {
		dm.initStandaloneMembership()
		dm.membership.SetDeadRetention(dm.deadMemberRetention())
		dm.installEventBusObserver()

		return
	}

	dm.membership.SetDeadRetention(dm.deadMemberRetention())

	if dm.localNode == nil {
		dm.localNode = cluster.NewNode("", "local")
	}

	if dm.apiURL != "" {
		dm.localNode.APIURL = dm.apiURL
	}

	dm.membership.Upsert(dm.localNode)

	dm.ring = dm.membership.Ring()
	if dm.nodeAddr == "" {
		dm.nodeAddr = dm.localNode.Address
	}

	dm.installEventBusObserver()
}

// initStandaloneMembership creates this node's own membership and ring
// and registers its seeds.
//
// A seed written as `id@addr` is entered as a member straight away, so
// the ring is complete from the first operation on a cluster whose
// configuration lists every node. It is entered at incarnation zero,
// below anything a real node announces, which marks it as an assumption:
// the node's own first claim replaces it, and it is not passed on to
// other members. A seed written as a bare address names nobody, so no
// member is created for it; the node found there is asked who it is.
func (dm *DistMemory) initStandaloneMembership() {
	ringOpts := []cluster.RingOption{}
	if dm.replication > 0 {
		ringOpts = append(ringOpts, cluster.WithReplication(dm.replication))
	}

	if dm.virtualNodes > 0 {
		ringOpts = append(ringOpts, cluster.WithVirtualNodes(dm.virtualNodes))
	}

	ring := cluster.NewRing(ringOpts...)
	membership := cluster.NewMembership(ring)

	if dm.localNode == nil {
		dm.localNode = cluster.NewNode(dm.nodeID, dm.localAddress())
	}

	dm.localNode.APIURL = dm.apiURL

	membership.Upsert(dm.localNode)

	for _, raw := range dm.seedAddrs {
		spec := parseSeedSpec(raw)
		if spec.addr == "" || spec.addr == dm.localNode.Address || spec.id == string(dm.localNode.ID) {
			continue // this node itself
		}

		dm.seeds.add(spec)

		if spec.id == "" {
			continue
		}

		assumed := cluster.NewNode(spec.id, spec.addr)

		assumed.Incarnation = 0
		membership.Upsert(assumed)
	}

	dm.membership = membership
	dm.ring = ring
}

// localAddress is the address this node gives to its peers.
func (dm *DistMemory) localAddress() string {
	switch {
	case dm.advertiseAddr != "":
		return dm.advertiseAddr
	case dm.nodeAddr != "":
		return dm.nodeAddr
	default:
		return "local"
	}
}

// joinSeedsOnStart contacts every seed once, in parallel, before the node
// starts serving: on a running cluster the node leaves construction
// already knowing every member, and every member knowing it.
func (dm *DistMemory) joinSeedsOnStart(ctx context.Context) {
	if dm.loadTransport() == nil || len(dm.seeds.list()) == 0 {
		return
	}

	joinCtx, cancel := context.WithTimeout(ctx, initialJoinBudget)
	defer cancel()

	dm.joinSeeds(joinCtx, dm.unresolvedSeeds())
}

// retrySeeds starts a background round that contacts the seeds this node
// is not in touch with and whose retry is due. It is what brings a node
// back after it lost sight of the cluster, and what finds a seed that
// was not up yet when this node started.
func (dm *DistMemory) retrySeeds(ctx context.Context) {
	due := dm.seeds.due(dm.unresolvedSeeds(), time.Now())
	if len(due) == 0 || !dm.seeds.beginRound() {
		return
	}

	dm.loops.Go(func() {
		defer dm.seeds.endRound()

		dm.joinSeeds(ctx, due)
	})
}

// unresolvedSeeds returns the seeds whose address is not that of a member
// this node has heard from and believes alive.
func (dm *DistMemory) unresolvedSeeds() []seedSpec {
	specs := dm.seeds.list()
	if len(specs) == 0 {
		return nil
	}

	inTouch := make(map[string]struct{}, len(specs))

	for _, n := range dm.membership.List() {
		if n.State == cluster.NodeAlive && n.Incarnation > 0 {
			inTouch[n.Address] = struct{}{}
		}
	}

	out := specs[:0]

	for _, spec := range specs {
		if _, ok := inTouch[spec.addr]; !ok {
			out = append(out, spec)
		}
	}

	return out
}

// joinSeeds exchanges membership with each given seed in parallel and
// records which answered.
func (dm *DistMemory) joinSeeds(ctx context.Context, seeds []seedSpec) {
	transport := dm.loadTransport()
	if transport == nil || len(seeds) == 0 {
		return
	}

	var wg sync.WaitGroup

	for _, spec := range seeds {
		wg.Go(func() {
			err := dm.joinAddress(ctx, transport, spec.addr)
			if err != nil {
				dm.seeds.failed(spec.addr, time.Now(), dm.seedRetryDelay)

				dm.logger.Debug(
					"seed did not answer",
					slog.String("seed_addr", spec.addr),
					slog.Any("err", err),
				)

				return
			}

			dm.seeds.answered(spec.addr)
		})
	}

	wg.Wait()
}

// joinAddress exchanges membership with whoever listens at addr.
func (dm *DistMemory) joinAddress(ctx context.Context, transport DistTransport, addr string) error {
	callCtx, cancel := context.WithTimeout(ctx, dm.membershipRPCTimeout())
	defer cancel()

	remote, err := transport.Join(callCtx, addr, dm.gossipSnapshot())
	if err != nil {
		return err
	}

	if !dm.mergeGossip(remote) {
		return nil
	}

	// The reply described this node in a way it had to contradict (a
	// restart the peer has not seen, a death notice from a partition).
	// Send the correction now rather than leave the peer with the stale
	// record until the next round.
	remote, err = transport.Join(callCtx, addr, dm.gossipSnapshot())
	if err == nil {
		dm.mergeGossip(remote)
	}

	return nil
}

// seedRetryDelay is the wait before a seed that failed `failures` times
// in a row is tried again: the membership tick, doubled per failure, up
// to seedRetryCeiling.
func (dm *DistMemory) seedRetryDelay(failures int) time.Duration {
	base := dm.membershipTick()

	delay := base << min(max(failures-1, 0), seedRetryMaxDoublings)
	if delay <= 0 || delay > seedRetryCeiling {
		return seedRetryCeiling
	}

	return delay
}

// membershipTick is the pace of the loop that maintains membership: the
// gossip interval when gossip runs, otherwise the heartbeat interval.
func (dm *DistMemory) membershipTick() time.Duration {
	switch {
	case dm.gossipInterval > 0:
		return dm.gossipInterval
	case dm.hbInterval > 0:
		return dm.hbInterval
	default:
		return seedRetryBase
	}
}

// membershipRPCTimeout bounds one membership exchange.
func (dm *DistMemory) membershipRPCTimeout() time.Duration {
	return min(max(dm.membershipTick(), membershipRPCFloor), membershipRPCCeiling)
}

// deadMemberRetention is how long a dead member is remembered.
func (dm *DistMemory) deadMemberRetention() time.Duration {
	if dm.deadRetention > 0 {
		return dm.deadRetention
	}

	return max(deadRetentionFactor*dm.hbDeadAfter, deadRetentionFloor)
}

// startGossipIfEnabled launches the membership exchange loop.
func (dm *DistMemory) startGossipIfEnabled(ctx context.Context) {
	if dm.gossipInterval <= 0 {
		return
	}

	dm.loops.Go(func() { dm.gossipLoop(ctx) })

	dm.logger.Info(
		"gossip loop started",
		slog.Duration("interval", dm.gossipInterval),
	)
}

func (dm *DistMemory) gossipLoop(ctx context.Context) {
	ticker := time.NewTicker(dm.gossipInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			dm.runGossipTick(ctx)
		}
	}
}

// runGossipTick exchanges membership with one random member, and looks
// for the seeds this node is not in touch with.
func (dm *DistMemory) runGossipTick(ctx context.Context) {
	transport := dm.loadTransport()
	if transport == nil || dm.membership == nil {
		return
	}

	dm.retrySeeds(ctx)

	peers := make([]*cluster.Node, 0, gossipPeersPrealloc)

	for _, n := range dm.membership.List() {
		if n.ID != dm.localNode.ID && n.State.OnRing() {
			peers = append(peers, n)
		}
	}

	if len(peers) == 0 {
		return
	}

	dm.exchangeGossip(ctx, transport, peers[randomIndex(len(peers))].ID)
}

// gossipPeersPrealloc sizes the scratch list of gossip candidates.
const gossipPeersPrealloc = 16

// exchangeGossip sends this node's view to a member and merges the view
// it answers with.
func (dm *DistMemory) exchangeGossip(ctx context.Context, transport DistTransport, id cluster.NodeID) {
	callCtx, cancel := context.WithTimeout(ctx, dm.membershipRPCTimeout())
	defer cancel()

	remote, err := transport.Gossip(callCtx, string(id), dm.gossipSnapshot())
	if err != nil {
		dm.logger.Debug(
			"gossip exchange failed",
			slog.String("peer_id", string(id)),
			slog.Any("err", err),
		)

		return
	}

	if !dm.mergeGossip(remote) {
		return
	}

	// The peer's view made this node contradict a claim about itself;
	// hand it the correction in the same round.
	remote, err = transport.Gossip(callCtx, string(id), dm.gossipSnapshot())
	if err == nil {
		dm.mergeGossip(remote)
	}
}

// acceptGossip merges the members a peer sent and answers with this
// node's view, so one exchange carries news both ways.
func (dm *DistMemory) acceptGossip(members []GossipMember) []GossipMember {
	if dm.membership == nil {
		return nil
	}

	dm.mergeGossip(members)

	return dm.gossipSnapshot()
}

// gossipSnapshot is this node's view as sent to peers. A seed entered
// from configuration and not heard from yet is left out: it is this
// node's assumption, not something to vouch for.
func (dm *DistMemory) gossipSnapshot() []GossipMember {
	nodes := dm.membership.List()
	out := make([]GossipMember, 0, len(nodes))
	now := time.Now()

	for _, n := range nodes {
		if n.Incarnation == 0 {
			continue
		}

		out = append(out, gossipMember(n, now))
	}

	return out
}

// mergeGossip applies the claims in a peer's view. It reports whether a
// claim about this node made it raise its own incarnation, in which case
// the caller owes the peer the corrected record.
func (dm *DistMemory) mergeGossip(members []GossipMember) bool {
	if dm.membership == nil || len(members) == 0 {
		return false
	}

	claims := make([]*cluster.Node, 0, len(members))
	refuted := false
	now := time.Now()

	for i := range members {
		claim, ok := gossipClaim(&members[i], now)
		if !ok {
			continue
		}

		if claim.ID == dm.localNode.ID {
			refuted = dm.answerClaimAboutSelf(claim) || refuted

			continue
		}

		// Another identity at this node's own address is a record of a
		// process that no longer runs here.
		if claim.Address == dm.localNode.Address {
			continue
		}

		claims = append(claims, dm.temperDeathNotice(claim))
	}

	dm.membership.MergeAll(claims)

	return refuted
}

// gossipClaim turns a wire member into a claim, rejecting what cannot be
// a real one: no identity, no address, a state this build does not know,
// or the incarnation zero that marks a local assumption. The claim of a
// member that is dead or has left is dated by how long the sender has
// held it so.
func gossipClaim(m *GossipMember, now time.Time) (*cluster.Node, bool) {
	state, known := parseGossipState(m.State)

	switch {
	case !known,
		m.ID == "", len(m.ID) > maxGossipIDLength,
		m.Address == "", len(m.Address) > maxGossipAddressLength,
		len(m.APIURL) > maxGossipAPIURLLength,
		m.Incarnation == 0,
		m.DeadForMs < 0:
		return nil, false
	default:
	}

	claim := &cluster.Node{
		ID:          cluster.NodeID(m.ID),
		Address:     m.Address,
		APIURL:      m.APIURL,
		State:       state,
		Incarnation: m.Incarnation,
	}

	if state.Gone() {
		claim.StateSince = now.Add(-time.Duration(min(m.DeadForMs, maxGossipDeadForMs)) * time.Millisecond)
	}

	return claim, true
}

// temperDeathNotice turns a peer's report that a member is dead into a
// suspicion when this node runs its own failure detector and still
// believes the member alive. The peer may have been on the wrong side of
// a partition; taking its word would drop a healthy member from the ring
// and move its data. As a suspicion the report is checked: this node's
// next probe either reaches the member, which then refutes it, or keeps
// failing until this node declares the death itself.
//
// A departure is not tempered. Only the member itself announces one, so
// there is nothing to check it against.
func (dm *DistMemory) temperDeathNotice(claim *cluster.Node) *cluster.Node {
	if claim.State != cluster.NodeDead || dm.hbInterval <= 0 {
		return claim
	}

	cur, known := dm.membership.Get(claim.ID)
	if !known || cur.State == cluster.NodeDead {
		return claim
	}

	claim.State = cluster.NodeSuspect
	claim.StateSince = time.Time{} // the suspicion starts now, not when the peer saw the death

	return claim
}

// answerClaimAboutSelf handles what a peer says about this node. A claim
// older than the node's own incarnation is stale and ignored. Anything
// else that does not match the node's own record - it is suspected or
// declared dead, it is listed under another address, the peer holds a
// newer incarnation than the node does after a restart - is contradicted
// by raising the incarnation above the claim's, which every member then
// prefers.
func (dm *DistMemory) answerClaimAboutSelf(claim *cluster.Node) bool {
	// A node that announced its own departure hears it repeated by its
	// peers. That is the one claim about itself it lets stand.
	if dm.leaving.Load() {
		return false
	}

	self, ok := dm.membership.Get(dm.localNode.ID)
	if !ok || claim.Incarnation < self.Incarnation {
		return false
	}

	agrees := claim.State == cluster.NodeAlive &&
		claim.Address == self.Address &&
		(claim.APIURL == "" || claim.APIURL == self.APIURL)
	if agrees && claim.Incarnation == self.Incarnation {
		return false
	}

	dm.membership.Refute(dm.localNode.ID, claim.Incarnation)

	dm.logger.Info(
		"contradicted a peer's claim about this node",
		slog.String("claim_state", claim.State.String()),
		slog.Uint64("claim_incarnation", claim.Incarnation),
		slog.String("claim_address", claim.Address),
	)

	return true
}

// randomIndex returns a uniformly random index below n.
func randomIndex(n int) int {
	if n <= 1 {
		return 0
	}

	idx, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}

	return int(idx.Int64())
}

// ClusterTooSmall reports whether this node sees fewer ring members than
// the minimum set with WithDistMinClusterSize. While it does, the node
// coordinates no read, write or delete; see that option.
func (dm *DistMemory) ClusterTooSmall() bool {
	return dm.minClusterSize > 1 && dm.ring != nil && dm.ring.Nodes() < dm.minClusterSize
}

// refuseBelowMinimum is ClusterTooSmall for an operation this node is
// about to coordinate: it counts the refusal.
func (dm *DistMemory) refuseBelowMinimum() bool {
	if !dm.ClusterTooSmall() {
		return false
	}

	dm.metrics.refusedClusterTooSmall.Add(1)

	return true
}
