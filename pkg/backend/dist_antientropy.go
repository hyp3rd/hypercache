package backend

import (
	"context"
	"encoding/binary"
	"log/slog"
	"math/bits"
	"slices"
	"time"

	"github.com/cespare/xxhash/v2"
	"github.com/hyp3rd/ewrap"
	"github.com/hyp3rd/sectools/pkg/converters"

	"github.com/hyp3rd/hypercache/internal/cluster"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// Anti-entropy is how two nodes that should hold the same data find and
// repair the places where they do not: a write one of them missed while
// it was down, a delete that never arrived, a node that came back empty.
//
// For a pair of nodes it works on the keys both own. Each side summarizes
// those keys in a MerkleTree; where the trees differ, the sides exchange
// what they hold for that part of the key space - key, version, origin,
// deleted or not - and each takes whatever the other has newer. The
// cost of a round is proportional to how much differs, not to how much
// is stored: two nodes in sync exchange one small tree and stop.

const (
	// defaultMerkleLeaves is how many slices the key space is cut into
	// unless configured otherwise.
	defaultMerkleLeaves = 4096
	minMerkleLeaves     = 16
	maxMerkleLeaves     = 1 << 16

	// syncKeysPerRound is about how many keys one round of digests
	// compares. It bounds the memory a reconciliation holds at once.
	syncKeysPerRound = 8192
	// syncMaxPerCall bounds how many keys, items or leaves one sync call
	// may carry, in either direction.
	syncMaxPerCall = 16384
	// syncItemsPerCall is how many items are moved by one call.
	syncItemsPerCall = 256
	// syncBytesBudgetCeiling caps the payload of one call that moves
	// items, whatever the transport limits allow.
	syncBytesBudgetCeiling = 4 << 20
	// syncBudgetFraction keeps a payload well inside the transport's body
	// limit: the limit also has to fit the envelope around the items.
	syncBudgetFraction = 2
	// syncOwnersBuffer sizes the stack buffer used to look up a key's
	// owners during a scan.
	syncOwnersBuffer = 8
	// digestHeadBytes is the fixed part hashed for every key: its hash,
	// its version and whether it is deleted.
	digestHeadBytes = 17
	uint64Bits      = 64
	uint64Bytes     = 8
)

var (
	errSyncNoRequester = ewrap.New("sync: request names no requesting node")
	errSyncUnknownOp   = ewrap.New("sync: unknown operation")
	errSyncTooLarge    = ewrap.New("sync: request exceeds the per-call limit")
	errSyncBadLeaf     = ewrap.New("sync: leaf index out of range")
	errSyncNoTree      = ewrap.New("sync: peer answered without a tree")
)

// MerkleTree summarizes a set of keys so two nodes can find where their
// copies differ without listing them. The key space is cut into equal
// slices by key hash. Each leaf combines, for every key in one slice,
// the key and the stamp of its latest write or delete; the combination
// does not depend on the order keys were stored in, so two nodes holding
// the same data compute the same leaf.
type MerkleTree struct {
	// Leaves holds one hash per slice of the key space.
	Leaves []uint64
	// Root is a hash of all the leaves: equal roots mean equal trees.
	Root uint64
	// Entries is how many keys, deleted ones included, the tree covers.
	Entries int
}

// Diff returns the indexes of the leaves on which the two trees
// disagree. Trees of different sizes cannot be compared leaf by leaf, so
// every leaf of the receiver is reported.
func (mt *MerkleTree) Diff(other *MerkleTree) []uint64 {
	if mt == nil || other == nil {
		return nil
	}

	if mt.Root == other.Root && len(mt.Leaves) == len(other.Leaves) {
		return nil
	}

	var (
		diffs []uint64
		idx   uint64
	)

	sameShape := len(mt.Leaves) == len(other.Leaves)

	for i := range mt.Leaves {
		if !sameShape || mt.Leaves[i] != other.Leaves[i] {
			diffs = append(diffs, idx)
		}

		idx++
	}

	return diffs
}

// KeyDigest identifies the latest write or delete a node holds for a key.
type KeyDigest struct {
	Key     string
	Version uint64
	Origin  string
	Deleted bool
}

func (d KeyDigest) stamp() writeStamp { return writeStamp{version: d.Version, origin: d.Origin} }

// SyncOp is one step of a reconciliation.
type SyncOp string

const (
	// SyncOpTree asks for the tree of the keys shared with the requester.
	SyncOpTree SyncOp = "tree"
	// SyncOpDigests asks what the node holds in some leaves of that tree.
	SyncOpDigests SyncOp = "digests"
	// SyncOpItems asks for the live items stored under some keys.
	SyncOpItems SyncOp = "items"
	// SyncOpApply hands the node writes and deletes to apply.
	SyncOpApply SyncOp = "apply"
	// SyncOpEvict tells the node which items the requester evicted to
	// stay within its capacity, so it can drop its copies too.
	SyncOpEvict SyncOp = "evict"
	// SyncOpClear tells the node the cache was cleared: everything
	// written up to ClearedUpTo is gone.
	SyncOpClear SyncOp = "clear"
)

// SyncRequest is one reconciliation call. Which fields matter depends on
// Op.
type SyncRequest struct {
	Op SyncOp
	// From is the ID of the requesting node: the tree and the digests
	// cover the keys the answering node shares with it.
	From string
	// Leaves is how many slices the key space is cut into (tree,
	// digests). The requester chooses; the answer uses the same number.
	Leaves int
	// Want lists the leaves to describe (digests).
	Want []uint64
	// Keys lists the keys to return (items).
	Keys []string
	// Items and Deletes are what to apply (apply).
	Items   []*cache.Item
	Deletes []KeyDigest
	// Evict lists the writes the requester evicted (evict).
	Evict []KeyDigest
	// ClearedUpTo is the version of the last Clear the requester knows
	// of, zero for none. It is what a clear call carries, and it rides
	// along on a tree call so that two nodes agree on what was cleared
	// before they compare what they hold.
	ClearedUpTo uint64
}

// SyncResponse answers a SyncRequest.
type SyncResponse struct {
	Tree    *MerkleTree
	Digests []KeyDigest
	// Items may hold fewer items than were asked for: keys the node no
	// longer holds are skipped, and the answer stops when it reaches the
	// size budget. The requester asks again for what is missing.
	Items []*cache.Item
	// Applied and Refused count what an apply call did; an entry is
	// refused when the node does not own its key. For an evict call
	// Applied counts the copies dropped.
	Applied int
	Refused int
	// ClearedUpTo is the version of the last Clear the answering node
	// knows of, zero for none.
	ClearedUpTo uint64
	// Clock is the highest version the answering node has issued or
	// seen, on the answer to a clear call. A clock past the mark of the
	// call says the node holds writes the mark does not cover. Zero from
	// a node that does not report it.
	Clock uint64
}

// syncEntry is one key as a scan sees it.
type syncEntry struct {
	key     string
	hash    uint64
	stamp   writeStamp
	deleted bool
}

// WithDistMerkleLeaves sets how many slices anti-entropy cuts the key
// space into (default 4096; rounded up to a power of two between 16 and
// 65536). More leaves locate a difference more precisely and cost a
// larger tree per round. The requester's setting applies to a round, so
// nodes need not agree on it.
func WithDistMerkleLeaves(n int) DistMemoryOption {
	return func(dm *DistMemory) {
		if n > 0 {
			dm.merkleLeaves = n
		}
	}
}

// WithDistMerkleChunkSize is kept for source compatibility and has no
// effect.
//
// Deprecated: the tree is no longer cut into chunks of a fixed number of
// keys; use WithDistMerkleLeaves to size it.
func WithDistMerkleChunkSize(int) DistMemoryOption {
	return func(*DistMemory) {}
}

// WithDistHydration controls whether a node starting with peers pulls the
// data it shares with them before it reports ready (default true).
// Disable it for a node that is meant to start empty.
func WithDistHydration(enable bool) DistMemoryOption {
	return func(dm *DistMemory) { dm.skipHydration = !enable }
}

// WithDistHydrationTimeout bounds how long a starting node tries to pull
// its data from peers before reporting ready regardless (default 30s).
func WithDistHydrationTimeout(d time.Duration) DistMemoryOption {
	return func(dm *DistMemory) {
		if d > 0 {
			dm.hydrationTimeout = d
		}
	}
}

// BuildMerkleTree summarizes everything this node holds, whoever else
// owns it. Reconciliation with a peer uses a tree of the keys shared
// with that peer instead; this one is for inspection.
func (dm *DistMemory) BuildMerkleTree() *MerkleTree {
	return dm.buildTree("", normalizeLeaves(dm.merkleLeaves))
}

// SyncWith reconciles this node with a peer over the keys both own: each
// side ends up with the newer of the two copies of every such key,
// deletes included. It returns once the differences found at the start
// have been exchanged; writes made meanwhile are picked up by the next
// round.
func (dm *DistMemory) SyncWith(ctx context.Context, nodeID string) error {
	_, err := dm.syncWithStatus(ctx, nodeID)

	return err
}

// Ready reports whether the node has finished pulling the data it shares
// with its peers after starting. A node that is not ready serves
// requests, but may still be missing data its peers hold.
func (dm *DistMemory) Ready() bool { return dm.hydrated.Load() }

// normalizeLeaves rounds a requested leaf count up to a power of two
// within the supported range.
func normalizeLeaves(n int) int {
	if n <= 0 {
		return defaultMerkleLeaves
	}

	leaves := minMerkleLeaves
	for leaves < n && leaves < maxMerkleLeaves {
		leaves <<= 1
	}

	return leaves
}

// leafShift is how far a key hash is shifted to obtain its leaf: the top
// bits of the hash select the leaf, so a leaf is a contiguous slice of
// the hash space. leaves is a power of two.
func leafShift(leaves int) int {
	return uint64Bits - bits.TrailingZeros(uint(leaves))
}

// entryDigest hashes one key with the stamp of its latest write or
// delete.
func entryDigest(entry syncEntry) uint64 {
	var (
		digest xxhash.Digest
		head   [digestHeadBytes]byte
	)

	binary.LittleEndian.PutUint64(head[:uint64Bytes], entry.hash)
	binary.LittleEndian.PutUint64(head[uint64Bytes:], entry.stamp.version)

	if entry.deleted {
		head[digestHeadBytes-1] = 1
	}

	digest.Reset()

	_, _ = digest.Write(head[:])
	_, _ = digest.WriteString(entry.stamp.origin)

	return digest.Sum64()
}

// sharedWith tells which keys a node shares with a peer: those both own.
// An empty peer selects every key. It is used by one scan at a time.
type sharedWith struct {
	ring   *cluster.Ring
	self   cluster.NodeID
	peer   cluster.NodeID
	owners [syncOwnersBuffer]cluster.NodeID
}

func (f *sharedWith) includes(hash uint64) bool {
	if f.peer == "" || f.ring == nil {
		return true
	}

	found := f.ring.LookupHashInto(hash, f.owners[:0])

	return slices.Contains(found, f.peer) && slices.Contains(found, f.self)
}

// scanShared visits every key this node holds - live items and
// tombstones - that it shares with peer, meaning both are owners. An
// empty peer selects everything the node holds. Expired items are left
// out, so a node that has not dropped an expired item yet does not look
// different from one that has.
func (dm *DistMemory) scanShared(peer cluster.NodeID, visit func(syncEntry)) {
	filter := &sharedWith{ring: dm.ring, self: dm.localNode.ID, peer: peer}
	now := time.Now()

	for _, shard := range dm.shards {
		scanItems(shard, filter, now, visit)
		scanTombstones(shard, filter, visit)
	}
}

func scanItems(shard *distShard, filter *sharedWith, now time.Time, visit func(syncEntry)) {
	for key, item := range shard.items.All() {
		if expiredAt(item, now) {
			continue
		}

		if hash := cluster.KeyHash(key); filter.includes(hash) {
			visit(syncEntry{key: key, hash: hash, stamp: stampOf(item)})
		}
	}
}

func scanTombstones(shard *distShard, filter *sharedWith, visit func(syncEntry)) {
	shard.mu.RLock()
	defer shard.mu.RUnlock()

	for key, tomb := range shard.tombs {
		if hash := cluster.KeyHash(key); filter.includes(hash) {
			visit(syncEntry{key: key, hash: hash, stamp: tomb.stamp(), deleted: true})
		}
	}
}

// buildTree summarizes the keys shared with peer.
func (dm *DistMemory) buildTree(peer cluster.NodeID, leaves int) *MerkleTree {
	tree := &MerkleTree{Leaves: make([]uint64, leaves)}
	shift := leafShift(leaves)

	dm.scanShared(peer, func(entry syncEntry) {
		// XOR makes the leaf independent of the order keys are visited
		// in, which differs from node to node.
		tree.Leaves[entry.hash>>shift] ^= entryDigest(entry)
		tree.Entries++
	})

	var (
		root xxhash.Digest
		word [uint64Bytes]byte
	)

	root.Reset()

	for _, leaf := range tree.Leaves {
		binary.LittleEndian.PutUint64(word[:], leaf)

		_, _ = root.Write(word[:])
	}

	tree.Root = root.Sum64()

	return tree
}

// collectDigests returns what this node holds, among the keys shared with
// peer, in the wanted leaves.
func (dm *DistMemory) collectDigests(peer cluster.NodeID, leaves int, want []uint64) []KeyDigest {
	wanted := make([]bool, leaves)
	for _, idx := range want {
		wanted[idx] = true
	}

	shift := leafShift(leaves)

	var out []KeyDigest

	dm.scanShared(peer, func(entry syncEntry) {
		if !wanted[entry.hash>>shift] {
			return
		}

		out = append(out, KeyDigest{
			Key:     entry.key,
			Version: entry.stamp.version,
			Origin:  entry.stamp.origin,
			Deleted: entry.deleted,
		})
	})

	return out
}

// serveSync answers one reconciliation call from a peer.
func (dm *DistMemory) serveSync(ctx context.Context, req *SyncRequest) (*SyncResponse, error) {
	if req == nil || req.From == "" {
		return nil, errSyncNoRequester
	}

	if max(len(req.Want), len(req.Keys), len(req.Items)+len(req.Deletes), len(req.Evict)) > syncMaxPerCall {
		return nil, errSyncTooLarge
	}

	peer := cluster.NodeID(req.From)
	leaves := normalizeLeaves(req.Leaves)

	// Whatever the call is for, the requester's clear comes first: what
	// this node answers must not include what the requester has cleared.
	dm.adoptClear(req.ClearedUpTo)

	switch req.Op {
	case SyncOpClear:
		return &SyncResponse{ClearedUpTo: dm.clearedUpTo.Load(), Clock: dm.clock.latest()}, nil

	case SyncOpTree:
		return &SyncResponse{Tree: dm.buildTree(peer, leaves), ClearedUpTo: dm.clearedUpTo.Load()}, nil

	case SyncOpDigests:
		limit, err := converters.SafeUint64FromInt(leaves)
		if err != nil || slices.ContainsFunc(req.Want, func(idx uint64) bool { return idx >= limit }) {
			return nil, errSyncBadLeaf
		}

		return &SyncResponse{Digests: dm.collectDigests(peer, leaves, req.Want)}, nil

	case SyncOpItems:
		return &SyncResponse{Items: dm.itemsWithinBudget(req.Keys)}, nil

	case SyncOpApply:
		return dm.applySync(ctx, req), nil

	case SyncOpEvict:
		return &SyncResponse{Applied: dm.applyEvictions(req.Evict)}, nil

	default:
		return nil, errSyncUnknownOp
	}
}

// itemsWithinBudget returns the live items held under keys, stopping when
// the answer reaches the size budget. At least one item is returned if
// any is held, so a single oversized item cannot stall a reconciliation.
func (dm *DistMemory) itemsWithinBudget(keys []string) []*cache.Item {
	budget := dm.syncBytesBudget()
	out := make([]*cache.Item, 0, min(len(keys), syncItemsPerCall))

	var used int64

	for _, key := range keys {
		item, ok := dm.loadLocal(key)
		if !ok {
			continue
		}

		size := approxHintSize(item)
		if len(out) > 0 && used+size > budget {
			break
		}

		out = append(out, item)

		used += size
	}

	return out
}

// applySync applies the writes and deletes a peer hands over during a
// reconciliation, exactly as it would apply them had they arrived as
// replication: last write wins, and keys this node does not own are
// refused.
func (dm *DistMemory) applySync(ctx context.Context, req *SyncRequest) *SyncResponse {
	resp := &SyncResponse{}

	for _, item := range req.Items {
		if item == nil || item.Key == "" {
			resp.Refused++

			continue
		}

		if dm.applyForwardedSet(ctx, item, false) != nil {
			resp.Refused++

			continue
		}

		resp.Applied++
	}

	for _, del := range req.Deletes {
		if del.Key == "" || dm.applyForwardedRemove(ctx, del.Key, del.stamp(), false) != nil {
			resp.Refused++

			continue
		}

		resp.Applied++
	}

	return resp
}

// syncBytesBudget is the payload one item-moving call may carry: half
// the smallest transport limit, capped.
func (dm *DistMemory) syncBytesBudget() int64 {
	limits := dm.httpLimits.withDefaults()

	return min(int64(limits.BodyLimit)/syncBudgetFraction, limits.ResponseLimit/syncBudgetFraction, syncBytesBudgetCeiling)
}

// syncWithStatus reconciles with a peer and reports whether the two were
// already in sync.
func (dm *DistMemory) syncWithStatus(ctx context.Context, nodeID string) (bool, error) {
	transport := dm.loadTransport()
	if transport == nil {
		return false, errNoTransport
	}

	peer := cluster.NodeID(nodeID)
	leaves := normalizeLeaves(dm.merkleLeaves)

	startFetch := time.Now()

	resp, err := transport.Sync(ctx, nodeID, &SyncRequest{
		Op: SyncOpTree, From: string(dm.localNode.ID), Leaves: leaves, ClearedUpTo: dm.clearedUpTo.Load(),
	})
	if err != nil {
		dm.logger.Warn("merkle sync fetch failed", slog.String("peer_id", nodeID), slog.Any("err", err))

		return false, err
	}

	if resp == nil || resp.Tree == nil {
		return false, errSyncNoTree
	}

	// The peer may know of a clear this node missed. Adopt it before
	// looking at what this node holds, so the comparison below is between
	// two nodes that agree on what is gone.
	dm.adoptClear(resp.ClearedUpTo)

	dm.metrics.merkleFetchNanos.Store(time.Since(startFetch).Nanoseconds())

	startBuild := time.Now()
	local := dm.buildTree(peer, leaves)

	dm.metrics.merkleBuildNanos.Store(time.Since(startBuild).Nanoseconds())

	startDiff := time.Now()
	diffs := local.Diff(resp.Tree)

	dm.metrics.merkleDiffNanos.Store(time.Since(startDiff).Nanoseconds())

	if len(diffs) == 0 {
		dm.metrics.merkleSyncs.Add(1)

		return true, nil
	}

	// Work through the differing leaves a few at a time, sized so that
	// one round compares about syncKeysPerRound keys.
	perLeaf := max(local.Entries, resp.Tree.Entries)/leaves + 1
	round := min(max(syncKeysPerRound/perLeaf, 1), syncMaxPerCall)

	for start := 0; start < len(diffs); start += round {
		err = dm.reconcileLeaves(ctx, transport, peer, leaves, diffs[start:min(start+round, len(diffs))])
		if err != nil {
			dm.logger.Warn("merkle sync reconcile failed", slog.String("peer_id", nodeID), slog.Any("err", err))

			return false, err
		}
	}

	dm.metrics.merkleSyncs.Add(1)

	return false, nil
}

// reconciliation is what comparing two nodes' digests for a set of leaves
// calls for.
type reconciliation struct {
	pull        []string    // keys whose item the peer holds newer
	pushItems   []string    // keys whose item this node holds newer
	pushDeletes []KeyDigest // deletes this node holds newer
}

// reconcileLeaves brings both nodes to the newer copy of every shared key
// in the given leaves.
func (dm *DistMemory) reconcileLeaves(
	ctx context.Context,
	transport DistTransport,
	peer cluster.NodeID,
	leaves int,
	want []uint64,
) error {
	resp, err := transport.Sync(ctx, string(peer), &SyncRequest{
		Op: SyncOpDigests, From: string(dm.localNode.ID), Leaves: leaves, Want: want,
	})
	if err != nil {
		return err
	}

	var remote []KeyDigest

	if resp != nil {
		remote = resp.Digests
	}

	plan := dm.compareDigests(ctx, remote, dm.collectDigests(peer, leaves, want))

	err = dm.pullItems(ctx, transport, peer, plan.pull)
	if err != nil {
		return err
	}

	return dm.pushNewer(ctx, transport, peer, plan)
}

// compareDigests decides, key by key, which side holds the newer copy. A
// delete the peer holds newer is applied on the spot: the digest carries
// all there is to a delete. Everything else is returned as work to do.
func (dm *DistMemory) compareDigests(ctx context.Context, remote, local []KeyDigest) reconciliation {
	mine := make(map[string]KeyDigest, len(local))
	for _, digest := range local {
		mine[digest.Key] = digest
	}

	var plan reconciliation

	for _, theirs := range remote {
		ours, held := mine[theirs.Key]

		delete(mine, theirs.Key)

		switch {
		case !held || theirs.stamp().supersedes(ours.stamp()):
			if theirs.Deleted {
				_ = dm.applyForwardedRemove(ctx, theirs.Key, theirs.stamp(), false)

				continue
			}

			plan.pull = append(plan.pull, theirs.Key)

		case ours.stamp().supersedes(theirs.stamp()):
			plan.add(ours)

		default: // the same write on both sides
		}
	}

	// What is left is what the peer does not hold at all.
	for _, ours := range mine {
		plan.add(ours)
	}

	return plan
}

// add records that this node's copy of a key must go to the peer.
func (r *reconciliation) add(ours KeyDigest) {
	if ours.Deleted {
		r.pushDeletes = append(r.pushDeletes, ours)

		return
	}

	r.pushItems = append(r.pushItems, ours.Key)
}

// pullItems fetches the items the peer holds newer and stores them. The
// peer may answer with fewer items than asked - it stops at a size
// budget, and skips keys it no longer holds - so the remainder is asked
// for again until an answer brings nothing new.
func (dm *DistMemory) pullItems(ctx context.Context, transport DistTransport, peer cluster.NodeID, keys []string) error {
	for len(keys) > 0 {
		batch := keys[:min(len(keys), syncItemsPerCall)]

		resp, err := transport.Sync(ctx, string(peer), &SyncRequest{Op: SyncOpItems, From: string(dm.localNode.ID), Keys: batch})
		if err != nil {
			return err
		}

		if resp == nil || len(resp.Items) == 0 {
			keys = keys[len(batch):] // the peer holds none of these any more

			continue
		}

		received := make(map[string]struct{}, len(resp.Items))

		for _, item := range resp.Items {
			if item == nil {
				continue
			}

			received[item.Key] = struct{}{}

			if dm.applyForwardedSet(ctx, item, false) == nil {
				dm.metrics.merkleKeysPulled.Add(1)
			}
		}

		// Keys of this batch that were not answered go back in the queue
		// once; if they are missing again they are gone.
		keys = append(unanswered(batch, received, len(resp.Items)), keys[len(batch):]...)
	}

	return nil
}

// unanswered returns the keys of a batch the peer skipped because its
// answer was full: those after the last key it did return. Keys before
// that point were looked up and not found.
func unanswered(batch []string, received map[string]struct{}, got int) []string {
	if got == 0 || got >= len(batch) {
		return nil
	}

	last := -1

	for i, key := range batch {
		if _, ok := received[key]; ok {
			last = i
		}
	}

	return slices.Clone(batch[last+1:])
}

// applyBatch accumulates what one apply call hands to a peer.
type applyBatch struct {
	send   func(*SyncRequest) error
	from   string
	budget int64
	req    SyncRequest
	used   int64
}

// flush sends what has accumulated, if anything.
func (b *applyBatch) flush() error {
	if len(b.req.Items) == 0 && len(b.req.Deletes) == 0 {
		return nil
	}

	b.req.Op = SyncOpApply
	b.req.From = b.from

	err := b.send(&b.req)

	b.req = SyncRequest{}
	b.used = 0

	return err
}

// addItem queues an item, sending first when the call is full.
func (b *applyBatch) addItem(item *cache.Item) error {
	size := approxHintSize(item)

	if len(b.req.Items) >= syncItemsPerCall || (len(b.req.Items) > 0 && b.used+size > b.budget) {
		err := b.flush()
		if err != nil {
			return err
		}
	}

	b.req.Items = append(b.req.Items, item)

	b.used += size

	return nil
}

// pushNewer sends the peer the copies this node holds newer.
func (dm *DistMemory) pushNewer(ctx context.Context, transport DistTransport, peer cluster.NodeID, plan reconciliation) error {
	batch := &applyBatch{
		from:   string(dm.localNode.ID),
		budget: dm.syncBytesBudget(),
		send: func(req *SyncRequest) error {
			_, err := transport.Sync(ctx, string(peer), req)

			return err
		},
	}

	for _, key := range plan.pushItems {
		item, ok := dm.loadLocal(key)
		if !ok {
			continue // deleted or expired since the digests were taken
		}

		err := batch.addItem(item)
		if err != nil {
			return err
		}
	}

	for start := 0; start < len(plan.pushDeletes); start += syncItemsPerCall {
		batch.req.Deletes = plan.pushDeletes[start:min(start+syncItemsPerCall, len(plan.pushDeletes))]

		err := batch.flush()
		if err != nil {
			return err
		}
	}

	return batch.flush()
}
