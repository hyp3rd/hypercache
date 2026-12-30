package backend

import (
	"context"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hyp3rd/hypercache/internal/cluster"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// Rebalancing moves data when key ownership changes: a node joined, left
// or was declared dead, and the ring now names different owners for some
// keys.
//
// A node remembers the ring it last brought its keys in line with. When
// the ring has been rebuilt it compares the two, which yields the
// stretches of the hash space whose owners changed. Keys outside those
// stretches kept their owners and are not looked at; a rebuild that
// changed no owner costs no walk at all. Nothing is recorded per key.
//
// For a stretch this node was an owner of:
//
//   - If it is no longer one, every key it holds there is handed to the
//     key's primary, which passes it on to its replicas, and the local
//     copy is released once the primary has confirmed it.
//   - If it still is, the members that became owners need the keys. One
//     node sends them: the source, which is the first of the old owners
//     that is still on the ring. Every node works that out the same way,
//     so a key reaches a new owner once.
//   - A member that was not on the old ring at all has just joined, and
//     a joining node pulls its share itself while it starts (see
//     startHydration). Sending it the same keys would move them twice,
//     so the source sends it nothing. Once the new member reports that
//     it has caught up, the source compares notes with it in one
//     anti-entropy round, which moves only what is missing: nothing
//     after a complete start, everything when the member did not pull.
//
// The source can fail before it has delivered. The other old owners of a
// stretch therefore check the new owner themselves, in the same way,
// when the source drops off the ring or after a long wait, whichever
// comes first, and in the order they held the stretch.
//
// A pass that could not finish leaves the remembered ring where it was:
// the next pass compares against it again and finds the same work, plus
// whatever changed in between. A walk over every key remains as a safety
// net, once in a while, for the keys a node holds without owning them.

const (
	// rebalanceSafetyTicks is how many ticks may pass without a walk
	// over the local keys before one runs regardless, to catch anything
	// the comparison of rings cannot see. It is also how long an old
	// owner that is not the source gives the source to deliver, per
	// place it stands behind it.
	rebalanceSafetyTicks = 240
	// rebalanceOwnersBuffer sizes the stack buffer for owner lookups
	// during a walk.
	rebalanceOwnersBuffer = 8
	// rebalanceCheckAttempts is how often a check of a new owner that
	// fails is tried again, a tick apart, before it is left to the
	// periodic anti-entropy and to read repair.
	rebalanceCheckAttempts = 5
	// rebalanceProbeKey is read from a new member to learn whether it is
	// still catching up: a node in that state answers every read with
	// an error, sentinel.ErrNodeCatchingUp. No key of this name is stored.
	rebalanceProbeKey = "\x00hypercache/rebalance-probe"
)

// rebalanceState is what the rebalancer remembers between ticks. The
// fields in the first group are guarded by mu.
type rebalanceState struct {
	// mu lets one pass run at a time: the periodic one, or the hand-over
	// of a node that is being decommissioned.
	mu sync.Mutex
	// settled is the ring every earlier change of which has been acted
	// on: the base the current ring is compared with.
	settled cluster.RingView
	// target is the ring the work in hand was collected for. It becomes
	// settled when that work is done.
	target cluster.RingView
	// handOver holds the keys still to hand to their primary, and pushes
	// the keys still to send to members that gained them.
	handOver []string
	pushes   []replicaPush
	// checks holds the new owners this node still has to compare notes
	// with.
	checks map[cluster.NodeID]*ownerCheck
	// lastWalk is the tick of the last walk over the local keys.
	lastWalk int64

	// ticks counts the ticks of the loop.
	ticks atomic.Int64
	// ringVersion is the version of target.
	ringVersion atomic.Uint64
	// pending is set while handOver or pushes hold work.
	pending atomic.Bool
	// nextCheck is the tick at which the earliest check falls due.
	nextCheck atomic.Int64
	// sweep asks the next pass to walk every key for strays.
	sweep atomic.Bool
}

// replicaPush is one key to send to the members that gained it.
type replicaPush struct {
	key string
	// replicas are those members. The slice is shared by the keys of a
	// stretch and is never written to.
	replicas []cluster.NodeID
}

// ownerCheck is a new owner this node will compare notes with.
type ownerCheck struct {
	// source is the node expected to deliver the keys: this node itself
	// for a member that pulls them, another old owner otherwise.
	source cluster.NodeID
	// due is the tick from which the check runs.
	due int64
	// waited counts the ticks a member was found still catching up, and
	// failed the attempts that did not get through.
	waited int
	failed int
}

// stretchPlan is what this node does about one stretch of the hash space
// whose owners changed.
type stretchPlan struct {
	first, last uint64
	// lost is set when this node is no longer an owner: its keys there
	// are handed over.
	lost bool
	// gainers are the members to send the keys to: set only on the
	// source, and only for members that do not pull for themselves.
	gainers []cluster.NodeID
	// checks are the new owners to compare notes with if this node holds
	// keys of the stretch, each with the tick it falls due at.
	checks []plannedCheck
}

type plannedCheck struct {
	owner  cluster.NodeID
	source cluster.NodeID
	due    int64
}

// startRebalancerIfEnabled launches the rebalance loop.
func (dm *DistMemory) startRebalancerIfEnabled(ctx context.Context) {
	if dm.rebalanceInterval <= 0 || dm.membership == nil || dm.ring == nil {
		return
	}

	dm.loops.Go(func() { dm.rebalanceLoop(ctx) })

	dm.logger.Info(
		"rebalance loop started",
		slog.Duration("interval", dm.rebalanceInterval),
		slog.Int("batch_size", dm.rebalanceBatchSize),
		slog.Int("max_concurrent", dm.rebalanceMaxConcurrent),
		slog.Int("replica_diff_max_per_tick", dm.replicaDiffMaxPerTick),
	)
}

// settleRebalanceBase records the ring a new node starts from. The node
// holds no key yet, so every later change of the ring is one to act on.
func (dm *DistMemory) settleRebalanceBase() {
	if dm.ring == nil {
		return
	}

	dm.rebalance.settled = dm.ring.View()
	dm.rebalance.checks = make(map[cluster.NodeID]*ownerCheck)
	dm.rebalance.nextCheck.Store(math.MaxInt64)
}

func (dm *DistMemory) rebalanceLoop(ctx context.Context) {
	ticker := time.NewTicker(dm.rebalanceInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			dm.runRebalanceTick(ctx)
		case <-ctx.Done():
			return
		}
	}
}

// runRebalanceTick runs a pass when there can be something for it to do,
// and releases the keys whose removal grace has run out.
func (dm *DistMemory) runRebalanceTick(ctx context.Context) {
	if dm.ring == nil {
		return
	}

	// A tick that finds a pass running leaves the work to it.
	if dm.rebalanceDue() && dm.rebalance.mu.TryLock() {
		dm.rebalancePass(ctx)
		dm.rebalance.mu.Unlock()
	}

	dm.shedRemovedKeys()
}

// rebalanceDue counts the tick and reports whether a pass is called for:
// the ring was rebuilt, work was left over, a check has fallen due, a
// walk was asked for, or none has run for a long time.
func (dm *DistMemory) rebalanceDue() bool {
	state := &dm.rebalance
	tick := state.ticks.Add(1)

	switch {
	case dm.ring.Version() != state.ringVersion.Load():
		return true
	case state.pending.Load(), state.sweep.Load():
		return true
	case tick >= state.nextCheck.Load():
		return true
	default:
		return tick%rebalanceSafetyTicks == 0
	}
}

// rebalancePass does what the ring as it is now calls for. Passes are
// serialized through rebalance.mu by their callers.
func (dm *DistMemory) rebalancePass(ctx context.Context) {
	start := time.Now()
	state := &dm.rebalance
	tick := state.ticks.Load()
	current := dm.ring.View()

	switch {
	case current.Version() != state.target.Version():
		dm.planRebalance(current, tick)
	case state.sweep.Swap(false), tick-state.lastWalk >= rebalanceSafetyTicks:
		state.handOver = dm.strayKeys()
		state.lastWalk = tick

	default:
	}

	state.handOver = dm.migrateItems(ctx, state.handOver)
	state.pushes = dm.pushToGainers(ctx, state.pushes)

	unfinished := len(state.handOver) > 0 || len(state.pushes) > 0
	if !unfinished {
		state.settled = state.target
	}

	dm.runOwnerChecks(ctx, current, tick)

	state.pending.Store(unfinished)
	state.ringVersion.Store(current.Version())

	dm.metrics.rebalanceLastNanos.Store(time.Since(start).Nanoseconds())
}

// planRebalance compares the ring with the one last settled on and
// collects the work the difference calls for. Work left from an earlier
// comparison is dropped: it is found again, since the base is the same.
func (dm *DistMemory) planRebalance(current cluster.RingView, tick int64) {
	state := &dm.rebalance

	state.target = current
	state.handOver, state.pushes = nil, nil

	plans := dm.stretchPlans(cluster.OwnershipChanges(state.settled, current), current, tick)
	if len(plans) == 0 {
		return
	}

	dm.metrics.rebalanceScans.Add(1)

	state.lastWalk = tick

	for _, sh := range dm.shards {
		for key := range sh.items.All() {
			plan := planFor(plans, cluster.KeyHash(key))
			if plan != nil {
				dm.applyPlan(sh, key, plan)
			}
		}
	}
}

// stretchPlans turns the changes of ownership into what this node does
// about each. A change this node has no part in yields no plan.
func (dm *DistMemory) stretchPlans(changes []cluster.OwnershipChange, current cluster.RingView, tick int64) []stretchPlan {
	self := dm.localNode.ID
	plans := make([]stretchPlan, 0, len(changes))

	for i := range changes {
		change := &changes[i]

		rank := slices.Index(remaining(change.From, current), self)
		if rank < 0 {
			continue // not an owner before: nothing here was this node's to keep
		}

		plan := stretchPlan{first: change.First, last: change.Last, lost: !slices.Contains(change.To, self)}

		if !plan.lost {
			dm.planNewOwners(&plan, change, current, rank, tick)
		}

		if plan.lost || len(plan.gainers) > 0 || len(plan.checks) > 0 {
			plans = append(plans, plan)
		}
	}

	return plans
}

// planNewOwners decides, for a stretch this node keeps, what each member
// that became an owner gets from it. rank is this node's place among the
// old owners that are still on the ring; the first of them is the source.
func (dm *DistMemory) planNewOwners(plan *stretchPlan, change *cluster.OwnershipChange, current cluster.RingView, rank int, tick int64) {
	self := dm.localNode.ID
	source := remaining(change.From, current)[0]

	for _, owner := range change.To {
		if slices.Contains(change.From, owner) {
			continue
		}

		switch {
		case rank > 0:
			// Another node delivers. Give it time, more for each place
			// this node stands behind it.
			plan.checks = append(plan.checks, plannedCheck{owner: owner, source: source, due: tick + int64(rank)*rebalanceSafetyTicks})
		case !dm.rebalance.settled.Has(owner):
			// A member that has just joined pulls for itself.
			plan.checks = append(plan.checks, plannedCheck{owner: owner, source: self, due: tick})
		default:
			plan.gainers = append(plan.gainers, owner)
		}
	}
}

// remaining returns the nodes among owners that are on the ring, in
// their order.
func remaining(owners []cluster.NodeID, ring cluster.RingView) []cluster.NodeID {
	out := make([]cluster.NodeID, 0, len(owners))

	for _, owner := range owners {
		if ring.Has(owner) {
			out = append(out, owner)
		}
	}

	return out
}

// planFor returns the plan whose stretch holds hash, or nil. The plans
// are in order of hash and do not overlap.
func planFor(plans []stretchPlan, hash uint64) *stretchPlan {
	at := sort.Search(len(plans), func(i int) bool { return plans[i].last >= hash })
	if at == len(plans) || plans[at].first > hash {
		return nil
	}

	return &plans[at]
}

// applyPlan adds one key this node holds to the work its stretch calls
// for.
func (dm *DistMemory) applyPlan(sh *distShard, key string, plan *stretchPlan) {
	state := &dm.rebalance

	if plan.lost {
		if !dm.handedOver(sh, key) {
			state.handOver = append(state.handOver, key)
		}

		return
	}

	if len(plan.gainers) > 0 {
		state.pushes = append(state.pushes, replicaPush{key: key, replicas: plan.gainers})
	}

	// The first key found in the stretch is what makes its new owners
	// worth checking; the later ones change nothing.
	for _, planned := range plan.checks {
		dm.scheduleOwnerCheck(planned)
	}

	plan.checks = nil
}

// scheduleOwnerCheck notes a new owner to compare notes with. Of two
// reasons to check the same member the earlier one stands.
func (dm *DistMemory) scheduleOwnerCheck(planned plannedCheck) {
	state := &dm.rebalance

	existing, known := state.checks[planned.owner]
	if known && existing.due <= planned.due {
		return
	}

	state.checks[planned.owner] = &ownerCheck{source: planned.source, due: planned.due}

	if planned.due < state.nextCheck.Load() {
		state.nextCheck.Store(planned.due)
	}
}

// strayKeys walks every key and returns the ones this node holds without
// owning them, apart from those already handed over.
func (dm *DistMemory) strayKeys() []string {
	var (
		strays []string
		buf    [rebalanceOwnersBuffer]cluster.NodeID
	)

	self := dm.localNode.ID

	dm.metrics.rebalanceScans.Add(1)

	for _, sh := range dm.shards {
		for key := range sh.items.All() {
			owners := dm.ring.LookupInto(key, buf[:0])
			if len(owners) == 0 || slices.Contains(owners, self) {
				continue // an empty ring leaves the key where it is
			}

			if !dm.handedOver(sh, key) {
				strays = append(strays, key)
			}
		}
	}

	return strays
}

// handedOver reports whether the key was already delivered to its new
// owner and is only kept for the removal grace.
func (*DistMemory) handedOver(sh *distShard, key string) bool {
	sh.removedAtMu.Lock()
	defer sh.removedAtMu.Unlock()

	_, done := sh.removedAt[key]

	return done
}

// gainerBatches collects, per member, the items of one apply call.
type gainerBatches struct {
	dm        *DistMemory
	transport DistTransport
	budget    int64
	items     map[cluster.NodeID][]*cache.Item
	bytes     map[cluster.NodeID]int64
}

// add queues item for member, sending first when the call is full.
func (b *gainerBatches) add(ctx context.Context, member cluster.NodeID, item *cache.Item) {
	size := approxHintSize(item)

	if len(b.items[member]) >= syncItemsPerCall || (len(b.items[member]) > 0 && b.bytes[member]+size > b.budget) {
		b.send(ctx, member)
	}

	b.items[member] = append(b.items[member], item)

	b.bytes[member] += size
}

// send delivers what is queued for member. What the member did not
// confirm is queued as hints, which the replay loop delivers later: the
// member was unreachable, or does not know yet that it owns the keys.
func (b *gainerBatches) send(ctx context.Context, member cluster.NodeID) {
	items := b.items[member]
	if len(items) == 0 {
		return
	}

	delete(b.items, member)
	delete(b.bytes, member)

	resp, err := b.transport.Sync(ctx, string(member), &SyncRequest{
		Op:    SyncOpApply,
		From:  string(b.dm.localNode.ID),
		Items: items,
	})
	if err == nil && resp != nil && resp.Refused == 0 {
		return
	}

	for _, item := range items {
		b.dm.queueHint(string(member), item, hintSourceReplication)
	}
}

// flush delivers everything that is queued.
func (b *gainerBatches) flush(ctx context.Context) {
	for _, member := range slices.Sorted(maps.Keys(b.items)) {
		b.send(ctx, member)
	}
}

// pushToGainers sends each key to the members that gained it, a batch
// per member at a time and no more keys than the per-tick limit allows.
// It returns what the limit left unsent.
func (dm *DistMemory) pushToGainers(ctx context.Context, pushes []replicaPush) []replicaPush {
	transport := dm.loadTransport()
	if transport == nil || len(pushes) == 0 {
		return pushes
	}

	batches := &gainerBatches{
		dm:        dm,
		transport: transport,
		budget:    dm.syncBytesBudget(),
		items:     make(map[cluster.NodeID][]*cache.Item),
		bytes:     make(map[cluster.NodeID]int64),
	}
	defer batches.flush(ctx)

	limit := dm.replicaDiffMaxPerTick
	sent := 0

	for at, push := range pushes {
		item, held := dm.loadLocal(push.key)
		if !held {
			continue // deleted or expired since the pass collected it
		}

		for done, replica := range push.replicas {
			if limit > 0 && sent >= limit {
				dm.metrics.rebalanceReplicaDiffThrottle.Add(1)

				rest := slices.Clone(pushes[at:])

				rest[0].replicas = push.replicas[done:]

				return rest
			}

			batches.add(ctx, replica, item)

			dm.metrics.replicaFanoutSet.Add(1)
			dm.metrics.rebalancedKeys.Add(1)
			dm.metrics.rebalanceReplicaDiff.Add(1)

			sent++
		}
	}

	return nil
}

// runOwnerChecks compares notes with the new owners whose check has
// fallen due: at its time, or at once when the node that was to deliver
// is no longer on the ring.
func (dm *DistMemory) runOwnerChecks(ctx context.Context, current cluster.RingView, tick int64) {
	state := &dm.rebalance
	next := int64(math.MaxInt64)

	for _, owner := range slices.Sorted(maps.Keys(state.checks)) {
		check := state.checks[owner]

		switch {
		case !current.Has(owner):
			delete(state.checks, owner) // the member is gone again
		case tick < check.due && current.Has(check.source):
			next = min(next, check.due)
		case dm.checkNewOwner(ctx, owner, check):
			delete(state.checks, owner)
		default:
			next = min(next, tick+1)
		}
	}

	state.nextCheck.Store(next)
}

// checkNewOwner compares notes with a member that became an owner of
// keys this node holds, and sends it what it lacks. It reports whether
// the check is over. A member that is still catching up is left alone
// and looked at again on the next tick, since it is pulling the same
// keys itself; so is one that does not answer, for as long as the wait
// for a member that catches up lasts.
func (dm *DistMemory) checkNewOwner(ctx context.Context, owner cluster.NodeID, check *ownerCheck) bool {
	transport := dm.loadTransport()
	if transport == nil {
		return true
	}

	if check.waited < rebalanceSafetyTicks {
		// A node that has caught up answers a read of a key it does not
		// hold with a plain miss.
		_, _, err := transport.ForwardGet(ctx, string(owner), rebalanceProbeKey)
		if err != nil {
			check.waited++

			return false
		}
	}

	_, err := dm.syncWithStatus(ctx, string(owner))
	if err == nil {
		return true
	}

	check.failed++
	if check.failed < rebalanceCheckAttempts {
		return false
	}

	dm.logger.Warn(
		"rebalance: a new owner could not be checked; anti-entropy and read repair remain",
		slog.String("peer_id", string(owner)),
		slog.Any("err", err),
	)

	return true
}

// migrateItems hands over the given keys in batches, a few batches at a
// time. It returns the keys that could not be delivered.
func (dm *DistMemory) migrateItems(ctx context.Context, keys []string) []string {
	if len(keys) == 0 {
		return nil
	}

	var (
		wg          sync.WaitGroup
		mu          sync.Mutex
		undelivered []string
	)

	sem := make(chan struct{}, dm.rebalanceMaxConcurrent)

	for batch := range slices.Chunk(keys, dm.rebalanceBatchSize) {
		select {
		case sem <- struct{}{}:
		default:
			// saturated; record throttle and then block
			dm.metrics.rebalanceThrottle.Add(1)

			sem <- struct{}{}
		}

		wg.Go(func() {
			defer func() { <-sem }()

			failed := dm.migrateBatch(ctx, batch)
			if len(failed) == 0 {
				return
			}

			mu.Lock()

			undelivered = append(undelivered, failed...)

			mu.Unlock()
		})
	}

	wg.Wait()

	return undelivered
}

// migrateBatch hands over one batch of keys and returns the ones that
// could not be delivered.
func (dm *DistMemory) migrateBatch(ctx context.Context, batch []string) []string {
	dm.metrics.rebalanceBatches.Add(1)

	var failed []string

	for _, key := range batch {
		if !dm.migrateKey(ctx, key) {
			failed = append(failed, key)
		}
	}

	return failed
}

// migrateKey hands one key to its primary. It reports false when the
// primary did not confirm it; the key then stays here, untouched, and
// the next pass tries again.
func (dm *DistMemory) migrateKey(ctx context.Context, key string) bool {
	owners := dm.lookupOwners(key)
	if len(owners) == 0 || slices.Contains(owners, dm.localNode.ID) {
		return true // ownership came back since the pass collected the key
	}

	item, held := dm.loadLocal(key)
	if !held {
		return true
	}

	transport := dm.loadTransport()
	if transport == nil {
		return false
	}

	dm.metrics.rebalancedKeys.Add(1)
	dm.metrics.rebalancedPrimary.Add(1)

	// Hand the item to the new primary, asking it to pass the item on
	// to its replicas.
	err := transport.ForwardSet(ctx, string(owners[0]), item, true)
	if err != nil {
		dm.logger.Info(
			"rebalance migration forward failed; queued for hint replay",
			slog.Int("key_length", len(key)),
			slog.String("new_primary", string(owners[0])),
			slog.Any("err", err),
		)

		// The new owner did not confirm the item - unreachable, or its
		// ring view differs. The local copy stays as it is: a key is
		// never released before another node is known to hold it. The
		// hint queue keeps one entry per key, so retries do not pile up.
		dm.queueHint(string(owners[0]), item, hintSourceMigration)

		return false
	}

	dm.releaseAfterHandOver(key, item)

	return true
}

// releaseAfterHandOver releases the local copy of a key its new primary
// confirmed: at once, or after the removal grace when one is configured.
func (dm *DistMemory) releaseAfterHandOver(key string, item *cache.Item) {
	sh := dm.shardFor(key)

	if dm.removalGracePeriod <= 0 {
		dm.dropIfUnchanged(sh, key, stampOf(item))

		return
	}

	// The grace starts now, with the key safely delivered.
	sh.removedAtMu.Lock()

	sh.removedAt[key] = time.Now()
	sh.removedAtMu.Unlock()
}

// shedRemovedKeys releases the keys that were handed over and whose
// removal grace has run out.
func (dm *DistMemory) shedRemovedKeys() {
	if dm.removalGracePeriod <= 0 {
		return
	}

	now := time.Now()

	for _, sh := range dm.shards {
		dm.shedShard(sh, now)
	}
}

func (dm *DistMemory) shedShard(sh *distShard, now time.Time) {
	var expired []string

	sh.removedAtMu.Lock()

	for key, at := range sh.removedAt {
		if now.Sub(at) >= dm.removalGracePeriod {
			expired = append(expired, key)

			delete(sh.removedAt, key)
		}
	}

	sh.removedAtMu.Unlock()

	for _, key := range expired {
		if dm.ownsKeyInternal(key) {
			continue // ownership came back during the grace
		}

		if cur, ok := sh.items.Get(key); ok {
			dm.dropIfUnchanged(sh, key, stampOf(cur))
		}
	}
}
