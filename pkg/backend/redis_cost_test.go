package backend

import (
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"
)

// redisCost is what one operation asked of the servers: how many commands
// of each kind, in how many exchanges.
type redisCost struct {
	commands map[string]int
	trips    int
}

// cost builds a redisCost; a nil map stands for no commands at all.
func cost(trips int, commands map[string]int) redisCost {
	if commands == nil {
		commands = map[string]int{}
	}

	return redisCost{commands: commands, trips: trips}
}

// oneCommand is the cost of a single command sent alone.
func oneCommand(name string) redisCost {
	return cost(1, map[string]int{name: 1})
}

func (c redisCost) String() string {
	names := slices.Sorted(maps.Keys(c.commands))
	parts := make([]string, 0, len(names))
	total := 0

	for _, name := range names {
		total += c.commands[name]

		parts = append(parts, fmt.Sprintf("%d %s", c.commands[name], name))
	}

	return fmt.Sprintf("%d commands %v in %d round trips", total, parts, c.trips)
}

func (c redisCost) equal(other redisCost) bool {
	return c.trips == other.trips && maps.Equal(c.commands, other.commands)
}

// measure runs op and returns what reached the servers because of it.
func (f *redisFixture) measure(op func()) redisCost {
	f.wire.reset()

	op()

	spent := cost(0, nil)

	for _, trip := range f.wire.snapshot() {
		spent.trips++

		for _, call := range trip.calls {
			spent.commands[call.name]++
		}
	}

	return spent
}

// costStep is an operation and the exact cost it is allowed.
type costStep struct {
	name string
	run  func()
	want redisCost
}

func assertCosts(t *testing.T, fx *redisFixture, steps []costStep) {
	t.Helper()

	for _, step := range steps {
		got := fx.measure(step.run)

		t.Logf("%-28s %v", step.name, got)

		if !got.equal(step.want) {
			t.Errorf("%s: %v, want %v", step.name, got, step.want)
		}

		if unexpected := unexpectedCommands(fx.wire.snapshot()); len(unexpected) != 0 {
			t.Errorf("%s: unexpected commands %v", step.name, unexpected)
		}
	}
}

// pointSteps are the operations on single keys, each with the one command
// it is allowed.
func pointSteps(t *testing.T, backend redisBackend) []costStep {
	t.Helper()

	ctx := t.Context()

	return []costStep{
		{name: "Set with an expiration", run: func() { mustSet(t, backend, "k1", "v", time.Hour) }, want: oneCommand(cmdSet)},
		{name: "Set without expiration", run: func() { mustSet(t, backend, "k2", "v", 0) }, want: oneCommand(cmdSet)},
		{name: "Set over an existing item", run: func() { mustSet(t, backend, "k1", "v2", 0) }, want: oneCommand(cmdSet)},
		{name: "Get of an existing item", run: func() { mustGet(t, backend, "k1") }, want: oneCommand(cmdGet)},
		{name: "Get of a missing item", run: func() { _, _ = backend.Get(ctx, "missing") }, want: oneCommand(cmdGet)},
		{name: "Remove of one item", run: func() { _ = backend.Remove(ctx, "k1") }, want: oneCommand(cmdDelete)},
		{name: "Remove of a missing item", run: func() { _ = backend.Remove(ctx, "k1") }, want: oneCommand(cmdDelete)},
		{name: "Remove of nothing", run: func() { _ = backend.Remove(ctx) }, want: cost(0, nil)},
	}
}

// TestRedisBackends_PointOperationsAreOneCommand checks the operations on
// the hot path of a cache cost one command and one round trip each, on
// every deployment.
func TestRedisBackends_PointOperationsAreOneCommand(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			// The first command on a connection is preceded by its
			// setup; that is not part of any operation.
			mustSet(t, backend, "warm-up", "v", 0)

			assertCosts(t, fx, pointSteps(t, backend))
		})
	}
}

// TestRedis_CommandsPerOperation pins the cost of every operation on a
// single node. A node accepts one command for many keys, so the bulk
// operations cost a scan step plus one command per batch.
func TestRedis_CommandsPerOperation(t *testing.T) {
	t.Parallel()

	const (
		small   = 100
		removed = 20
		large   = 2*redisBatchSize + 500
	)

	fx := startFakeRedis(t)
	backend := fx.open(t, redisSetup{})
	ctx := t.Context()
	keys := numberedKeys(large)

	mustSetAll(t, backend, keys[:small], "v", time.Hour)

	assertCosts(t, fx, []costStep{
		{name: "Count of 100 items", run: func() { mustCount(t, backend) }, want: oneCommand(cmdScan)},
		{name: "List of 100 items", run: func() { mustList(t, backend) }, want: cost(2, map[string]int{cmdScan: 1, cmdMultiGet: 1})},
		{name: "Remove of 20 items", run: func() { _ = backend.Remove(ctx, keys[:removed]...) }, want: oneCommand(cmdDelete)},
		{name: "Clear of 80 items", run: func() { _ = backend.Clear(ctx) }, want: cost(2, map[string]int{cmdScan: 1, cmdDelete: 1})},
		{name: "Clear of nothing", run: func() { _ = backend.Clear(ctx) }, want: oneCommand(cmdScan)},
		{name: "List of nothing", run: func() { mustList(t, backend) }, want: oneCommand(cmdScan)},
	})

	mustSetAll(t, backend, keys, "v", time.Hour)

	// More keys than one batch: one command per batch, and the batches of
	// a removal travel together.
	assertCosts(t, fx, []costStep{
		{name: "List of 2500 items", run: func() { mustList(t, backend) }, want: cost(4, map[string]int{cmdScan: 1, cmdMultiGet: 3})},
		{name: "Remove of 1500 items", run: func() { _ = backend.Remove(ctx, keys[:1500]...) }, want: cost(1, map[string]int{cmdDelete: 2})},
	})
}

// TestRedisCluster_CommandsPerOperation pins the cost of every operation
// on a cluster of three masters. A cluster needs one command per key, so
// the bulk operations cost one scan step per master plus one command per
// item, sent as one pipeline per master.
func TestRedisCluster_CommandsPerOperation(t *testing.T) {
	t.Parallel()

	const (
		items   = 100
		removed = 20
	)

	fx := startFakeCluster(t)
	backend := fx.open(t, redisSetup{})
	ctx := t.Context()
	keys := numberedKeys(items)

	mustSetAll(t, backend, keys, "v", time.Hour)

	// The masters that hold the keys of the removal decide how many
	// pipelines it takes.
	owners := map[int]struct{}{}
	for _, key := range keys[:removed] {
		owners[fakeOwner(fx.name(key))] = struct{}{}
	}

	scans := cost(fakeMasters, map[string]int{cmdScan: fakeMasters})

	assertCosts(t, fx, []costStep{
		{name: "Count of 100 items", run: func() { mustCount(t, backend) }, want: scans},
		{name: "List of 100 items", run: func() { mustList(t, backend) }, want: cost(2*fakeMasters, map[string]int{
			cmdScan: fakeMasters, cmdGet: items,
		})},
		{name: "Remove of 20 items", run: func() { _ = backend.Remove(ctx, keys[:removed]...) }, want: cost(len(owners), map[string]int{
			cmdDelete: removed,
		})},
		{name: "Clear of 80 items", run: func() { _ = backend.Clear(ctx) }, want: cost(2*fakeMasters, map[string]int{
			cmdScan: fakeMasters, cmdDelete: items - removed,
		})},
		{name: "Clear of nothing", run: func() { _ = backend.Clear(ctx) }, want: scans},
	})
}

// benchmarkPointOperations measures the operations on single keys.
func benchmarkPointOperations(b *testing.B, backend redisBackend, value []byte) {
	b.Helper()

	ctx := b.Context()

	b.Run("Set", func(b *testing.B) {
		item := newItem("hot", value, time.Hour)

		for b.Loop() {
			must(b, backend.Set(ctx, item), "Set")
		}
	})

	b.Run("Get", func(b *testing.B) {
		for b.Loop() {
			_, found := backend.Get(ctx, "hot")
			if !found {
				b.Fatal("miss")
			}
		}
	})

	b.Run("SetThenRemove", func(b *testing.B) {
		item := newItem("churn", value, time.Hour)

		for b.Loop() {
			must(b, backend.Set(ctx, item), "Set")
			must(b, backend.Remove(ctx, "churn"), "Remove")
		}
	})

	benchmarkConditionalWrites(b, backend, value)
}

// benchmarkConditionalWrites measures GetOrSet for a key that is there
// and for one that is not.
func benchmarkConditionalWrites(b *testing.B, backend redisBackend, value []byte) {
	b.Helper()

	ctx := b.Context()

	b.Run("GetOrSetOfAnExistingKey", func(b *testing.B) {
		item := newItem("hot", value, time.Hour)

		for b.Loop() {
			_, found, err := getOrSet(ctx, backend, item)
			if err != nil || !found {
				b.Fatalf("GetOrSet = (%v, %v), want the item that is there", found, err)
			}
		}
	})

	b.Run("GetOrSetThenRemove", func(b *testing.B) {
		item := newItem("churn", value, time.Hour)

		for b.Loop() {
			_, found, err := getOrSet(ctx, backend, item)
			if err != nil || found {
				b.Fatalf("GetOrSet = (%v, %v), want the item stored", found, err)
			}

			must(b, backend.Remove(ctx, "churn"), "Remove")
		}
	})
}

// benchmarkBulkOperations measures the operations on the whole cache,
// which holds the given number of items.
func benchmarkBulkOperations(b *testing.B, backend redisBackend, items int) {
	b.Helper()

	ctx := b.Context()

	b.Run(fmt.Sprintf("List%d", items), func(b *testing.B) {
		for b.Loop() {
			listed, err := backend.List(ctx)
			if err != nil || len(listed) != items {
				b.Fatalf("List = %d items, %v", len(listed), err)
			}
		}
	})

	b.Run(fmt.Sprintf("Count%d", items), func(b *testing.B) {
		for b.Loop() {
			got := backend.Count(ctx)
			if got != items {
				b.Fatalf("Count = %d", got)
			}
		}
	})
}

// BenchmarkRedisBackends measures each operation against every deployment
// the suite knows. Against the in-process doubles the numbers show the
// client side and the number of round trips; against a real server, set
// through the environment, they are end-to-end.
func BenchmarkRedisBackends(b *testing.B) {
	const (
		items     = 100
		valueSize = 256
	)

	for _, target := range redisTargets() {
		b.Run(target.name, func(b *testing.B) {
			backend := target.start(b).openUnrecorded(b)
			value := make([]byte, valueSize)

			mustSet(b, backend, "hot", value, time.Hour)
			benchmarkPointOperations(b, backend, value)

			mustSetAll(b, backend, numberedKeys(items-1), value, time.Hour)
			benchmarkBulkOperations(b, backend, items)
		})
	}
}
