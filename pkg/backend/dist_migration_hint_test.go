package backend

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/ewrap"

	"github.com/hyp3rd/hypercache/internal/cluster"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// Static sentinels for the scriptedTransport — err113 forbids defining
// dynamic errors with ewrap.New inside test bodies.
var (
	errScriptedNotUsed  = ewrap.New("scriptedTransport: method not exercised by this test")
	errScriptedSimulate = ewrap.New("scriptedTransport: simulated transport error")
)

const migrationHintTestOrigin = "test-A"

// scriptedTransport is a DistTransport stub that returns whatever the
// test sets on its forwardSetErr field. Keeps the test focused on
// hint-source bookkeeping without involving the real HTTP or
// in-process transport paths.
type scriptedTransport struct {
	forwardSetErr   atomic.Value // error or nil
	forwardSetCalls atomic.Int64
}

func (s *scriptedTransport) ForwardSet(_ context.Context, _ string, _ *cache.Item, _ bool) error {
	s.forwardSetCalls.Add(1)

	if v := s.forwardSetErr.Load(); v != nil {
		if err, ok := v.(error); ok {
			return err
		}
	}

	return nil
}

func (*scriptedTransport) ForwardGet(_ context.Context, _, _ string) (*cache.Item, bool, error) {
	return nil, false, nil
}

func (*scriptedTransport) ForwardRemove(_ context.Context, _, _ string, _ uint64, _ string, _ bool) error {
	return nil
}

func (*scriptedTransport) Health(_ context.Context, _ string) error {
	return nil
}

func (*scriptedTransport) IndirectHealth(_ context.Context, _, _ string) error {
	return nil
}

func (*scriptedTransport) Gossip(_ context.Context, _ string, _ []GossipMember) ([]GossipMember, error) {
	return nil, nil
}

func (*scriptedTransport) Join(_ context.Context, _ string, _ []GossipMember) ([]GossipMember, error) {
	return nil, nil
}

func (*scriptedTransport) Sync(_ context.Context, _ string, _ *SyncRequest) (*SyncResponse, error) {
	return &SyncResponse{Tree: &MerkleTree{}}, nil
}

func (*scriptedTransport) ListKeys(_ context.Context, _, _, _ string, _ int) (KeyPage, error) {
	return KeyPage{}, errScriptedNotUsed
}

// newMigrationHintTestDM builds a DistMemory with just enough wiring to
// drive queueHint + attemptHint directly. We bypass NewDistMemory to
// avoid spinning a real cluster — the goal is to exercise the
// source-aware counters in isolation. Hint TTL is set to one minute
// (large enough that no test cares about expiry except the one that
// explicitly constructs an entry whose expire is in the past).
func newMigrationHintTestDM(t *testing.T) (*DistMemory, *scriptedTransport) {
	t.Helper()

	transport := &scriptedTransport{}
	dm := &DistMemory{
		logger:    slog.New(slog.DiscardHandler),
		hintTTL:   time.Minute,
		localNode: cluster.NewNode(migrationHintTestOrigin, "127.0.0.1:0"),
	}
	dm.storeTransport(transport)

	return dm, transport
}

// TestMigrationHint_QueueTagsSource verifies that queueHint tags each
// entry with the source it was queued from and bumps the matching
// per-source counter alongside the aggregate. Without this contract,
// every downstream replay-time accounting decision (clean / dirty /
// migration-only metrics) would fall apart.
func TestMigrationHint_QueueTagsSource(t *testing.T) {
	t.Parallel()

	dm, _ := newMigrationHintTestDM(t)
	migrated := &cache.Item{Key: "k-migrated", Value: []byte("v"), Version: 1, Origin: migrationHintTestOrigin}
	replicated := &cache.Item{Key: "k-replicated", Value: []byte("v"), Version: 1, Origin: migrationHintTestOrigin}

	dm.queueHint("peer-B", migrated, hintSourceMigration)
	dm.queueHint("peer-B", replicated, hintSourceReplication)

	if got := dm.metrics.hintedQueued.Load(); got != 2 {
		t.Errorf("aggregate hintedQueued: want 2, got %d", got)
	}

	if got := dm.metrics.migrationHintQueued.Load(); got != 1 {
		t.Errorf("migrationHintQueued: want 1, got %d", got)
	}

	dm.hintsMu.Lock()

	queue := dm.hints["peer-B"]
	migratedSource := queue[migrated.Key].source
	replicatedSource := queue[replicated.Key].source
	queued := len(queue)

	dm.hintsMu.Unlock()

	if queued != 2 {
		t.Fatalf("queue length: want 2, got %d", queued)
	}

	if migratedSource != hintSourceMigration {
		t.Errorf("%s source: want hintSourceMigration, got %d", migrated.Key, migratedSource)
	}

	if replicatedSource != hintSourceReplication {
		t.Errorf("%s source: want hintSourceReplication, got %d", replicated.Key, replicatedSource)
	}
}

// TestHintQueue_KeepsOnlyNewestWritePerKey pins the queue's coalescing
// rule: one hint per (node, key), holding the newest write. Replicas
// apply hints with last-write-wins, so older hints for a key would be
// discarded on arrival anyway — and the rebalancer re-offers the same
// item on every tick while a new owner is unreachable, which must not
// grow the queue.
func TestHintQueue_KeepsOnlyNewestWritePerKey(t *testing.T) {
	t.Parallel()

	dm, _ := newMigrationHintTestDM(t)

	older := &cache.Item{Key: "k1", Value: []byte("old"), Version: 5, Origin: migrationHintTestOrigin}
	newer := &cache.Item{Key: "k1", Value: []byte("newer-value"), Version: 9, Origin: migrationHintTestOrigin}

	dm.queueHint("peer-B", older, hintSourceReplication)
	dm.queueHint("peer-B", older, hintSourceReplication) // same write offered again: no growth
	dm.queueHint("peer-B", newer, hintSourceReplication) // newer write replaces it
	dm.queueHint("peer-B", older, hintSourceReplication) // an older write never displaces a newer one

	dm.hintsMu.Lock()

	queue := dm.hints["peer-B"]
	queued := len(queue)
	held := queue["k1"].item
	total, bytes := dm.hintTotal, dm.hintBytes

	dm.hintsMu.Unlock()

	if queued != 1 || total != 1 {
		t.Fatalf("want exactly one hint for the key, got queue=%d accounted=%d", queued, total)
	}

	if held.Version != newer.Version {
		t.Errorf("queued hint: want version %d, got %d", newer.Version, held.Version)
	}

	if want := approxHintSize(newer); bytes != want {
		t.Errorf("accounted bytes: want %d (the surviving hint), got %d", want, bytes)
	}

	if got := dm.metrics.hintedQueued.Load(); got != 2 {
		t.Errorf("hintedQueued: want 2 (first write, then its replacement), got %d", got)
	}
}

// TestMigrationHint_ReplaySuccessUpdatesPerSourceCounters drives
// attemptHint manually through its happy path and confirms migration
// hints get tallied separately, replication hints do not bump the
// migration counter, and last_age_ns moves to a non-zero value.
func TestMigrationHint_ReplaySuccessUpdatesPerSourceCounters(t *testing.T) {
	t.Parallel()

	dm, _ := newMigrationHintTestDM(t)
	queuedAt := time.Now().Add(-3 * time.Second) // 3s residency
	item := &cache.Item{Key: "k1", Value: []byte("v"), Version: 1, Origin: migrationHintTestOrigin}

	migEntry := hintedEntry{
		item:     item,
		queuedAt: queuedAt,
		expire:   queuedAt.Add(time.Minute),
		source:   hintSourceMigration,
	}

	repEntry := hintedEntry{
		item:     item,
		queuedAt: queuedAt,
		expire:   queuedAt.Add(time.Minute),
		source:   hintSourceReplication,
	}

	now := time.Now()

	if attempt := dm.attemptHint(context.Background(), "peer-B", migEntry, now); attempt != hintSettled {
		t.Errorf("migration replay: want the hint settled, got outcome %d", attempt)
	}

	if attempt := dm.attemptHint(context.Background(), "peer-B", repEntry, now); attempt != hintSettled {
		t.Errorf("replication replay: want the hint settled, got outcome %d", attempt)
	}

	if got := dm.metrics.hintedReplayed.Load(); got != 2 {
		t.Errorf("aggregate hintedReplayed: want 2, got %d", got)
	}

	if got := dm.metrics.migrationHintReplayed.Load(); got != 1 {
		t.Errorf("migrationHintReplayed: want 1 (migration only), got %d", got)
	}

	ageNs := dm.metrics.migrationHintLastAgeNanos.Load()
	if ageNs <= 0 {
		t.Errorf("migrationHintLastAgeNanos: want > 0 after migration replay, got %d", ageNs)
	}

	// The recorded age should be roughly 3 seconds (the queuedAt offset).
	// Allow generous slack to absorb test-machine scheduling jitter.
	if ageNs < int64(2*time.Second) || ageNs > int64(10*time.Second) {
		t.Errorf("migrationHintLastAgeNanos: want ~3s residency, got %v", time.Duration(ageNs))
	}
}

// TestMigrationHint_ExpiredBumpsPerSourceCounter exercises the expired
// branch of attemptHint with a hint whose expire is in the past, and
// verifies the migration-source expired counter ticks.
func TestMigrationHint_ExpiredBumpsPerSourceCounter(t *testing.T) {
	t.Parallel()

	dm, _ := newMigrationHintTestDM(t)
	now := time.Now()
	item := &cache.Item{Key: "k1", Value: []byte("v"), Version: 1, Origin: migrationHintTestOrigin}

	migEntry := hintedEntry{
		item:     item,
		queuedAt: now.Add(-2 * time.Hour),
		expire:   now.Add(-time.Hour),
		source:   hintSourceMigration,
	}

	if attempt := dm.attemptHint(context.Background(), "peer-B", migEntry, now); attempt != hintSettled {
		t.Errorf("expired migration: want the hint settled, got outcome %d", attempt)
	}

	if got := dm.metrics.hintedExpired.Load(); got != 1 {
		t.Errorf("aggregate hintedExpired: want 1, got %d", got)
	}

	if got := dm.metrics.migrationHintExpired.Load(); got != 1 {
		t.Errorf("migrationHintExpired: want 1, got %d", got)
	}
}

// TestMigrationHint_TransportErrorKeepsEntry pins the new
// retain-on-any-error contract: when a hint replay fails with any
// non-nil transport error (e.g. net.OpError, io.EOF, a scripted
// generic error like here), the hint stays queued for the next
// replay tick. Pre-fix this branch dropped the hint and bumped
// hintedDropped / migrationHintDropped, but that only matched the
// in-process ErrBackendNotFound sentinel — production HTTP/gRPC
// transports surfaced a different error class and lost the hint on
// the first replay attempt. TTL bounds total retry time, so a
// permanently-broken target still drains.
func TestMigrationHint_TransportErrorKeepsEntry(t *testing.T) {
	t.Parallel()

	dm, transport := newMigrationHintTestDM(t)
	transport.forwardSetErr.Store(errScriptedSimulate)

	now := time.Now()
	item := &cache.Item{Key: "k1", Value: []byte("v"), Version: 1, Origin: migrationHintTestOrigin}

	migEntry := hintedEntry{
		item:     item,
		queuedAt: now.Add(-time.Second),
		expire:   now.Add(time.Minute),
		source:   hintSourceMigration,
	}

	if attempt := dm.attemptHint(context.Background(), "peer-B", migEntry, now); attempt != hintUnreachable {
		t.Errorf("transport error: want the hint kept for retry, got outcome %d", attempt)
	}

	if got := dm.metrics.hintedDropped.Load(); got != 0 {
		t.Errorf("aggregate hintedDropped on retainable error: want 0 (no longer bumped on replay failures), got %d", got)
	}

	if got := dm.metrics.migrationHintDropped.Load(); got != 0 {
		t.Errorf("migrationHintDropped on retainable error: want 0, got %d", got)
	}
}

// TestMigrationHint_NotFoundKeepsEntry confirms the not-found path
// (peer still absent — typically backend restarting) keeps the entry
// in the queue rather than dropping. Migration counters must NOT
// increment on this path; the hint will be retried on a later tick.
func TestMigrationHint_NotFoundKeepsEntry(t *testing.T) {
	t.Parallel()

	dm, transport := newMigrationHintTestDM(t)
	transport.forwardSetErr.Store(sentinel.ErrBackendNotFound)

	now := time.Now()
	item := &cache.Item{Key: "k1", Value: []byte("v"), Version: 1, Origin: migrationHintTestOrigin}

	migEntry := hintedEntry{
		item:     item,
		queuedAt: now.Add(-time.Second),
		expire:   now.Add(time.Minute),
		source:   hintSourceMigration,
	}

	if attempt := dm.attemptHint(context.Background(), "peer-B", migEntry, now); attempt != hintUnreachable {
		t.Errorf("not-found: want the hint kept for retry, got outcome %d", attempt)
	}

	if got := dm.metrics.migrationHintDropped.Load(); got != 0 {
		t.Errorf("migrationHintDropped on keep: want 0, got %d", got)
	}

	if got := dm.metrics.migrationHintReplayed.Load(); got != 0 {
		t.Errorf("migrationHintReplayed on keep: want 0, got %d", got)
	}
}

// TestMigrationHint_GlobalCapDropTagsSource confirms that even the
// global-cap rejection path (queue refused because hintMaxTotal /
// hintMaxBytes was already at the cap) routes through the
// migration-aware drop counter.
func TestMigrationHint_GlobalCapDropTagsSource(t *testing.T) {
	t.Parallel()

	dm, _ := newMigrationHintTestDM(t)

	// Force the cap so the next queue attempt trips the global drop branch.
	dm.hintMaxTotal = 1
	dm.hintTotal = 1

	item := &cache.Item{Key: "k1", Value: []byte("v"), Version: 1, Origin: migrationHintTestOrigin}
	dm.queueHint("peer-B", item, hintSourceMigration)

	if got := dm.metrics.hintedGlobalDropped.Load(); got != 1 {
		t.Errorf("aggregate hintedGlobalDropped: want 1, got %d", got)
	}

	if got := dm.metrics.migrationHintDropped.Load(); got != 1 {
		t.Errorf("migrationHintDropped on global-cap drop: want 1, got %d", got)
	}

	if got := dm.metrics.hintedQueued.Load(); got != 0 {
		t.Errorf("hintedQueued must not increment on drop: got %d", got)
	}
}

// refusingTransport accepts every write except those for keys with the
// "refused-" prefix, which it turns down the way a node does for a key
// it does not own.
type refusingTransport struct {
	scriptedTransport

	delivered atomic.Int64
}

func (r *refusingTransport) ForwardSet(_ context.Context, _ string, item *cache.Item, _ bool) error {
	if strings.HasPrefix(item.Key, "refused-") {
		return sentinel.ErrNotOwner
	}

	r.delivered.Add(1)

	return nil
}

// TestHintReplay_RefusalDoesNotBlockOtherHints checks a replay pass keeps
// delivering to a node that refused some hints. A refusal means the node
// is up but does not own that key in its ring view; only a node that
// cannot be reached ends the pass early.
func TestHintReplay_RefusalDoesNotBlockOtherHints(t *testing.T) {
	t.Parallel()

	const (
		refused     = hintRefusalBudget - 1
		deliverable = 40
	)

	transport := &refusingTransport{}
	dm := &DistMemory{
		logger:    slog.New(slog.DiscardHandler),
		hintTTL:   time.Minute,
		localNode: cluster.NewNode(migrationHintTestOrigin, "127.0.0.1:0"),
	}
	dm.storeTransport(transport)

	for i := range refused {
		dm.queueHint("peer-B", &cache.Item{Key: "refused-" + strconv.Itoa(i), Value: "v", Version: 1}, hintSourceReplication)
	}

	for i := range deliverable {
		dm.queueHint("peer-B", &cache.Item{Key: "ok-" + strconv.Itoa(i), Value: "v", Version: 1}, hintSourceReplication)
	}

	dm.replayHints(context.Background())

	if got := transport.delivered.Load(); got != deliverable {
		t.Fatalf("delivered %d of %d hints the node would accept; refusals must not end the pass", got, deliverable)
	}

	dm.hintsMu.Lock()

	left, total := len(dm.hints["peer-B"]), dm.hintTotal

	dm.hintsMu.Unlock()

	if left != refused || total != refused {
		t.Fatalf("after the pass: queue=%d accounted=%d, want the %d refused hints kept for retry", left, total, refused)
	}
}
