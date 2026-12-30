package backend

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goccy/go-json"
	"github.com/hyp3rd/sectools/pkg/converters"

	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// testPeer is the requesting node named in sync requests.
const testPeer = "peer"

func newSyncTestNode(t *testing.T) *DistMemory {
	t.Helper()

	bi, err := NewDistMemory(context.Background(), WithDistTransport(NewInProcessTransport()))
	if err != nil {
		t.Fatalf("new node: %v", err)
	}

	dm, ok := bi.(*DistMemory)
	if !ok {
		t.Fatalf("expected *DistMemory, got %T", bi)
	}

	t.Cleanup(func() { _ = dm.Stop(context.Background()) })

	return dm
}

func TestNormalizeLeaves(t *testing.T) {
	t.Parallel()

	tests := map[int]int{
		0:       defaultMerkleLeaves,
		-5:      defaultMerkleLeaves,
		1:       minMerkleLeaves,
		16:      16,
		17:      32,
		4096:    4096,
		5000:    8192,
		1 << 20: maxMerkleLeaves,
	}

	for in, want := range tests {
		if got := normalizeLeaves(in); got != want {
			t.Errorf("normalizeLeaves(%d): got %d, want %d", in, got, want)
		}
	}
}

// A hash's leaf is its top bits, so leaves are contiguous slices of the
// hash space and every hash lands inside the tree.
func TestLeafShiftCoversTheHashSpace(t *testing.T) {
	t.Parallel()

	for _, leaves := range []int{16, 1024, 4096, maxMerkleLeaves} {
		shift := leafShift(leaves)

		if got := uint64(0) >> shift; got != 0 {
			t.Errorf("%d leaves: lowest hash lands on leaf %d", leaves, got)
		}

		want, err := converters.ToUint64(leaves - 1)
		if err != nil {
			t.Fatalf("%d leaves: %v", leaves, err)
		}

		if last := ^uint64(0) >> shift; last != want {
			t.Errorf("%d leaves: highest hash lands on leaf %d, want %d", leaves, last, want)
		}
	}
}

// What a peer sends on the sync route is checked before it is used.
func TestServeSync_RejectsMalformedRequests(t *testing.T) {
	t.Parallel()

	dm := newSyncTestNode(t)
	ctx := context.Background()

	tooMany := make([]string, syncMaxPerCall+1)

	tests := []struct {
		name string
		req  *SyncRequest
		want error
	}{
		{"nil request", nil, errSyncNoRequester},
		{"no requester", &SyncRequest{Op: SyncOpTree}, errSyncNoRequester},
		{"unknown operation", &SyncRequest{Op: "format-disk", From: testPeer}, errSyncUnknownOp},
		{"leaf beyond the tree", &SyncRequest{Op: SyncOpDigests, From: testPeer, Leaves: 16, Want: []uint64{16}}, errSyncBadLeaf},
		{"too many keys", &SyncRequest{Op: SyncOpItems, From: testPeer, Keys: tooMany}, errSyncTooLarge},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			_, err := dm.serveSync(ctx, tc.req)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}

// An apply call counts what it stored and what it refused, and an entry
// without a key is refused rather than stored under the empty key.
func TestServeSync_ApplyCountsAndRefuses(t *testing.T) {
	t.Parallel()

	dm := newSyncTestNode(t)

	resp, err := dm.serveSync(context.Background(), &SyncRequest{
		Op:   SyncOpApply,
		From: testPeer,
		Items: []*cache.Item{
			{Key: "kept", Value: []byte("v"), Version: 5, Origin: testPeer, LastUpdated: time.Now()},
			{Key: "", Value: []byte("v"), Version: 5, Origin: testPeer},
			nil,
		},
		Deletes: []KeyDigest{{Key: "gone", Version: 9, Origin: testPeer, Deleted: true}, {Key: ""}},
	})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}

	if resp.Applied != 2 || resp.Refused != 3 {
		t.Fatalf("applied %d refused %d, want 2 and 3", resp.Applied, resp.Refused)
	}

	if _, held := dm.loadLocal("kept"); !held {
		t.Fatalf("the applied item was not stored")
	}

	if _, deleted := dm.localTombstone("gone"); !deleted {
		t.Fatalf("the applied delete left no tombstone")
	}
}

// A tree survives the trip over the wire leaf for leaf.
func TestSyncResponse_WireRoundTrip(t *testing.T) {
	t.Parallel()

	now := time.Now()
	original := &SyncResponse{
		Tree:    &MerkleTree{Leaves: []uint64{0, 1, ^uint64(0), 0xdeadbeefcafef00d}, Root: 0xfeedfacefeedface, Entries: 42},
		Digests: []KeyDigest{{Key: "k", Version: 1 << 60, Origin: "node-a", Deleted: true}},
		Items:   []*cache.Item{{Key: "item", Value: []byte{0, 1, 2}, Version: 3, Origin: "node-a", LastUpdated: now}},
		Applied: 7,
		Refused: 1,

		ClearedUpTo: 1 << 50,
		Clock:       1<<50 + 3,
	}

	raw, err := json.Marshal(wireValues{}.toWireSyncResponse(original))
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var wire httpSyncResponseIn

	err = json.Unmarshal(raw, &wire)
	if err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	got, err := wireValues{}.toSyncResponse(&wire, now)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	if diff := original.Tree.Diff(got.Tree); len(diff) != 0 || got.Tree.Root != original.Tree.Root || got.Tree.Entries != 42 {
		t.Fatalf("tree changed in transit: %+v", got.Tree)
	}

	if len(got.Digests) != 1 || got.Digests[0] != original.Digests[0] {
		t.Fatalf("digests changed in transit: %+v", got.Digests)
	}

	value, ok := got.Items[0].Value.([]byte)
	if len(got.Items) != 1 || !ok || string(value) != "\x00\x01\x02" {
		t.Fatalf("items changed in transit: %+v", got.Items)
	}

	type numbers struct {
		applied, refused int
		cleared, clock   uint64
	}

	sent := numbers{original.Applied, original.Refused, original.ClearedUpTo, original.Clock}
	if arrived := (numbers{got.Applied, got.Refused, got.ClearedUpTo, got.Clock}); arrived != sent {
		t.Fatalf("the counters, the clear mark or the clock changed in transit: %+v, want %+v", arrived, sent)
	}
}

// Leaves that are not a whole number of words are refused.
func TestSyncResponse_TruncatedLeavesAreRefused(t *testing.T) {
	t.Parallel()

	_, err := wireValues{}.toSyncResponse(&httpSyncResponseIn{HasTree: true, Leaves: []byte{1, 2, 3}}, time.Now())
	if !errors.Is(err, errWireBadLeaves) {
		t.Fatalf("truncated leaves: got %v, want %v", err, errWireBadLeaves)
	}
}

// The clear mark a request carries survives the trip over the wire, on a
// clear call and on the tree call it rides along with.
func TestSyncRequest_ClearMarkSurvivesTheWire(t *testing.T) {
	t.Parallel()

	const requester = "requester"

	for _, op := range []SyncOp{SyncOpClear, SyncOpTree} {
		original := &SyncRequest{Op: op, From: requester, Leaves: 64, ClearedUpTo: 1 << 50}

		raw, err := json.Marshal(wireValues{}.toWireSyncRequest(original))
		if err != nil {
			t.Fatalf("%s: marshal: %v", op, err)
		}

		var wire httpSyncRequestIn

		err = json.Unmarshal(raw, &wire)
		if err != nil {
			t.Fatalf("%s: unmarshal: %v", op, err)
		}

		got := wireValues{}.toSyncRequest(&wire, time.Now())
		if got.Op != op || got.From != requester || got.ClearedUpTo != original.ClearedUpTo {
			t.Fatalf("%s: the request changed in transit: %+v", op, got)
		}
	}
}

// A clear is one more version in the order writes are compared by. A
// node that knows the mark turns away whatever was written up to it,
// whichever path offers it, and keeps what was written after.
func TestClear_WritesUpToTheMarkAreStale(t *testing.T) {
	t.Parallel()

	transport := NewInProcessTransport()
	node := ownViewNode(t, transport, transport, "solo", []string{"solo"}, WithDistReplication(1))

	const mark = 1000

	if !node.adoptClear(mark) {
		t.Fatal("a first clear mark was not adopted")
	}

	if node.adoptClear(mark) || node.adoptClear(mark-1) {
		t.Fatal("a mark that is not newer was adopted again")
	}

	old := &cache.Item{Key: "old", Value: []byte("v"), Version: mark, Origin: "peer"}
	if outcome := node.storeItem(old); outcome != applyStale || node.LocalContains("old") {
		t.Fatalf("a write at the mark: outcome %d, held %v; want stale and not held", outcome, node.LocalContains("old"))
	}

	if outcome := node.storeTombstone("gone", writeStamp{version: mark - 1, origin: "peer"}); outcome != applyStale {
		t.Fatalf("a delete below the mark: outcome %d, want stale", outcome)
	}

	if _, held := node.localTombstone("gone"); held {
		t.Fatal("a delete from before the clear left a tombstone")
	}

	fresh := &cache.Item{Key: "fresh", Value: []byte("v"), Version: mark + 1, Origin: "peer"}
	if outcome := node.storeItem(fresh); outcome != applyStored || !node.LocalContains("fresh") {
		t.Fatalf("a write after the mark: outcome %d, held %v; want stored", outcome, node.LocalContains("fresh"))
	}

	if next := node.clock.next(); next <= mark {
		t.Fatalf("the node's next version is %d, not past the mark %d", next, mark)
	}
}

// A node hears of a clear from more than one side at once: the node that
// cleared tells it, and its own reconciliation may learn the same mark a
// moment earlier. Whoever tells it has to find the node cleared when the
// call returns, also when another call got there first and is still
// dropping what the node held. Otherwise Clear returns while a member it
// reached still serves the data.
func TestClear_EveryCallerFindsTheNodeClearedWhenItsCallReturns(t *testing.T) {
	t.Parallel()

	transport := NewInProcessTransport()
	node := ownViewNode(t, transport, transport, "solo", []string{"solo"}, WithDistReplication(1))

	const (
		items   = 50_000
		callers = 8
		mark    = uint64(1) << 62
	)

	for i := range items {
		node.DebugInject(&cache.Item{Key: fmt.Sprintf("k%d", i), Value: []byte("v"), Version: 1, Origin: "solo"})
	}

	var (
		wg        sync.WaitGroup
		start     = make(chan struct{})
		leftovers atomic.Int64
	)

	for range callers {
		wg.Go(func() {
			<-start

			node.adoptClear(mark)

			if held := node.itemsHeld(); held > 0 {
				leftovers.Store(int64(held))
			}
		})
	}

	close(start)
	wg.Wait()

	if left := leftovers.Load(); left > 0 {
		t.Fatalf("a call that told the node about the clear returned while it still held %d items", left)
	}
}
