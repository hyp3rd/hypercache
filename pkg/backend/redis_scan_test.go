package backend

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"

	"github.com/redis/go-redis/v9"
)

// stepBits is the part of a cursor that numbers the step within a walk.
const stepBits = 20

// steppedScan is a go-redis hook that makes a server answer a scan the way
// a busy Redis may: in several steps, some of them empty, with a name from
// the previous step repeated. The in-process double returns everything in
// one step, which would leave the cursor loop of the backends untested.
//
// Like Redis, it returns every name that exists for the whole walk: the
// names are read once, when a walk starts, and its steps are served from
// that reading even while the backend deletes behind the cursor.
type steppedScan struct {
	// perStep is how many names a step carries.
	perStep int

	mu    sync.Mutex
	last  uint64
	walks map[uint64][][]string
}

func (*steppedScan) DialHook(next redis.DialHook) redis.DialHook { return next }

func (*steppedScan) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (s *steppedScan) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		scan, isScan := cmd.(*redis.ScanCmd)
		if !isScan {
			return next(ctx, cmd)
		}

		cursor, isCursor := scan.Args()[1].(uint64)
		if !isCursor {
			return next(ctx, cmd)
		}

		if cursor == 0 {
			err := next(ctx, cmd)
			if err != nil {
				return err
			}

			names, _ := scan.Val()

			cursor = s.begin(names)
		}

		scan.SetVal(s.step(cursor))

		return nil
	}
}

// begin records the names of a new walk and returns the cursor of its
// first step.
func (s *steppedScan) begin(names []string) uint64 {
	// Every other step is empty, and each non-empty step after the first
	// starts with the last name of the one before it.
	steps := [][]string{{}}

	var previous []string

	for chunk := range slices.Chunk(names, s.perStep) {
		steps = append(steps, slices.Concat(previous, chunk), []string{})
		previous = chunk[len(chunk)-1:]
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.walks == nil {
		s.walks = map[uint64][][]string{}
	}

	s.last++

	s.walks[s.last] = steps

	return s.last << stepBits
}

// step returns the names of the step a cursor points at, and the cursor of
// the step after it: zero when the walk is over.
func (s *steppedScan) step(cursor uint64) ([]string, uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()

	walk := cursor >> stepBits
	steps := s.walks[walk]
	rest := steps[cursor&(1<<stepBits-1):]

	if len(rest) == 1 {
		delete(s.walks, walk)

		return rest[0], 0
	}

	return rest[0], cursor + 1
}

// vanishingKey is a go-redis hook that deletes one of the names a scan
// reports before the backend can read it, the way an expiry or another
// client's removal does on a live server.
type vanishingKey struct {
	// remove deletes a name behind the backend's back.
	remove func(ctx context.Context, name string)

	mu      sync.Mutex
	removed []string
}

func (*vanishingKey) DialHook(next redis.DialHook) redis.DialHook { return next }

func (*vanishingKey) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

func (v *vanishingKey) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		err := next(ctx, cmd)

		scan, isScan := cmd.(*redis.ScanCmd)
		if !isScan || err != nil {
			return err
		}

		names, _ := scan.Val()
		if len(names) == 0 {
			return nil
		}

		v.remove(ctx, names[0])

		v.mu.Lock()
		defer v.mu.Unlock()

		v.removed = append(v.removed, names[0])

		return nil
	}
}

// vanished returns the names the hook removed.
func (v *vanishingKey) vanished() []string {
	v.mu.Lock()
	defer v.mu.Unlock()

	return slices.Clone(v.removed)
}

// hookNodes makes every command the backend under test sends to a node go
// through hook. It has to run before the fixture's client is used: a
// cluster client hands its hooks to a node when it first connects to it.
func (f *redisFixture) hookNodes(hook redis.Hook) {
	if f.isCluster() {
		f.clustered.OnNewNode(func(node *redis.Client) { node.AddHook(hook) })

		return
	}

	f.single.AddHook(hook)
}

// TestRedisBackends_FollowTheScanCursor checks Count, List and Clear walk
// a scan to its end. An empty step is not the end, and a name reported
// twice is still one item.
func TestRedisBackends_FollowTheScanCursor(t *testing.T) {
	t.Parallel()

	const (
		items   = 25
		perStep = 4
	)

	for _, target := range fakeTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			fx.hookNodes(&steppedScan{perStep: perStep})

			backend := fx.open(t, redisSetup{})
			keys := numberedKeys(items)

			mustSetAll(t, backend, keys, "v", 0)

			fx.wire.reset()
			assertCount(t, backend, items)

			// Without the hook a count takes one step per master, and
			// the assertion above counted twice.
			if steps := fx.wire.count(cmdScan); steps <= 2*2*fx.masters(t) {
				t.Fatalf("two counts took %d scan steps: the scan was not split", steps)
			}

			assertKeys(t, backend, keys)

			must(t, backend.Clear(t.Context()), "Clear")
			fx.assertNothingLeft(t)
		})
	}
}

// TestRedisBackends_ListSkipsItemsThatVanish checks an item that is gone
// by the time it is read is left out of the listing, not reported as a
// failure: between finding a key and reading it, it may expire.
func TestRedisBackends_ListSkipsItemsThatVanish(t *testing.T) {
	t.Parallel()

	const items = 30

	for _, target := range fakeTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			hook := &vanishingKey{remove: func(ctx context.Context, name string) { fx.admin().Del(ctx, name) }}

			fx.hookNodes(hook)

			backend := fx.open(t, redisSetup{})

			mustSetAll(t, backend, numberedKeys(items), "v", 0)

			listed := mustList(t, backend)
			vanished := hook.vanished()

			if len(vanished) != fx.masters(t) {
				t.Fatalf("%d keys vanished during the listing, want one per master", len(vanished))
			}

			if len(listed) != items-len(vanished) {
				t.Errorf("List returned %d items, want the %d that were still there", len(listed), items-len(vanished))
			}

			assertNoneListed(t, listed, vanished, fx.name(""))
		})
	}
}

// assertNoneListed fails the test if a listing holds the key of any of the
// given names.
func assertNoneListed(t *testing.T, listed, names []string, prefix string) {
	t.Helper()

	for _, name := range names {
		if slices.Contains(listed, name[len(prefix):]) {
			t.Errorf("List returned %q, which was gone before it was read", name)
		}
	}
}

// errInjectedDelete is what failingDeletes answers a delete with.
var errInjectedDelete = errors.New("injected delete failure")

// failingDeletes is a go-redis hook that fails every delete and lets
// everything else through, so that a walk finds keys it then cannot remove.
type failingDeletes struct{}

func (failingDeletes) DialHook(next redis.DialHook) redis.DialHook { return next }

func (failingDeletes) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		if cmd.Name() != cmdDelete {
			return next(ctx, cmd)
		}

		cmd.SetErr(errInjectedDelete)

		return errInjectedDelete
	}
}

func (failingDeletes) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		if cmds[0].Name() != cmdDelete {
			return next(ctx, cmds)
		}

		for _, cmd := range cmds {
			cmd.SetErr(errInjectedDelete)
		}

		return errInjectedDelete
	}
}

// TestRedisBackends_ClearReportsAFailedDelete checks a clear that finds
// the items but cannot delete them says so, with the cause, and leaves the
// items where they are.
func TestRedisBackends_ClearReportsAFailedDelete(t *testing.T) {
	t.Parallel()

	const items = 30

	for _, target := range fakeTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			fx.hookNodes(failingDeletes{})

			backend := fx.open(t, redisSetup{})

			mustSetAll(t, backend, numberedKeys(items), "v", 0)

			assertIs(t, backend.Clear(t.Context()), errInjectedDelete, "Clear")
			assertIs(t, backend.Remove(t.Context(), "key-00000"), errInjectedDelete, "Remove")
			assertCount(t, backend, items)
		})
	}
}
