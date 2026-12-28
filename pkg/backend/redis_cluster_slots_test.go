package backend

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"
)

// TestKeySlot_KnownValues checks the slot function against values Redis
// documents and returns, hash tags included. Every slot check in this
// suite rests on it.
func TestKeySlot_KnownValues(t *testing.T) {
	t.Parallel()

	const referenceChecksum = 0x31C3

	if got := crc16("123456789"); got != referenceChecksum {
		t.Fatalf("crc16 of the reference string = %#x, want %#x", got, referenceChecksum)
	}

	slots := map[string]int{
		"":              0,
		"foo":           12182,
		"bar":           5061,
		"hello":         866,
		"some" + "key":  11058, // the key the Redis documentation uses
		"foo{hash_tag}": 2515,
		"bar{hash_tag}": 2515,
	}

	for key, want := range slots {
		if got := keySlot(key); got != want {
			t.Errorf("keySlot(%q) = %d, want %d", key, got, want)
		}
	}

	// Each key hashes like the text next to it: its tag, or all of it
	// when the tag is empty or never closed.
	hashedAs := map[string]string{
		"{user1000}.following":  "user1000",
		"{user1000}.followers":  "user1000",
		"foo{bar}{zap}":         "bar",
		"foo{{bar}}zap":         "{bar",
		"foo{}{bar}":            "foo{}{bar}",
		"foo{bar":               "foo{bar",
		"hypercache:{tag}:one":  "tag",
		"another-ns:{tag}:more": "tag",
	}

	for key, text := range hashedAs {
		if got, want := keySlot(key), int(crc16(text)%redisSlots); got != want {
			t.Errorf("keySlot(%q) = %d, want %d, the slot of %q", key, got, want, text)
		}
	}
}

// TestKeySlot_AgreesWithTheCluster checks the slot function against a real
// cluster, which is asked for the slot of each key. The double cannot
// answer that; its placement of keys is checked in the next test instead.
func TestKeySlot_AgreesWithTheCluster(t *testing.T) {
	t.Parallel()

	addrs := os.Getenv(envRedisClusterAddrs)
	if addrs == "" {
		t.Skipf("needs a real cluster: set %s", envRedisClusterAddrs)
	}

	fx := connectCluster(t, strings.Split(addrs, ","))

	for i := range 200 {
		name := fmt.Sprintf("%s:{%d}:%d", fx.foreignKey("slot"), i%7, i)
		if i%2 == 0 {
			name = fx.foreignKey(fmt.Sprintf("plain-%d", i))
		}

		slot, err := fx.adminClustered.ClusterKeySlot(t.Context(), name).Result()
		must(t, err, "asking the cluster for a slot")

		if slot != int64(keySlot(name)) {
			t.Errorf("keySlot(%q) = %d, the cluster says %d", name, keySlot(name), slot)
		}
	}
}

// TestKeySlot_AgreesWithTheClient checks the slot function against the
// client: the double must hold each key on the server its slot belongs to,
// which is where the client's own slot function sent it.
func TestKeySlot_AgreesWithTheClient(t *testing.T) {
	t.Parallel()

	fx := startFakeCluster(t)

	for i := range 200 {
		fx.put(t, fmt.Sprintf("%s:{%d}:%d", fx.foreignKey("slot"), i%7, i), "v")
		fx.put(t, fx.foreignKey(fmt.Sprintf("plain-%d", i)), "v")
	}

	for i, server := range fx.fakes {
		for _, name := range server.Keys() {
			if owner := fakeOwner(name); owner != i {
				t.Errorf("%q is on server %d, keySlot puts slot %d on server %d", name, i, keySlot(name), owner)
			}
		}
	}
}

// slotProbe is a request sent to a server that executes anything, and how
// many violations the check must find in it. Only the sending matters: the
// check works on what was asked, not on the reply.
type slotProbe struct {
	name       string
	send       func(ctx context.Context, client *redis.Client)
	violations int
}

func transaction(keys ...string) func(context.Context, *redis.Client) {
	return func(ctx context.Context, client *redis.Client) {
		pipe := client.TxPipeline()

		for _, key := range keys {
			pipe.Set(ctx, key, "1", 0)
		}

		_, _ = pipe.Exec(ctx)
	}
}

func pipeline(keys ...string) func(context.Context, *redis.Client) {
	return func(ctx context.Context, client *redis.Client) {
		pipe := client.Pipeline()

		for _, key := range keys {
			pipe.Set(ctx, key, "1", 0)
		}

		_, _ = pipe.Exec(ctx)
	}
}

func remove(keys ...string) func(context.Context, *redis.Client) {
	return func(ctx context.Context, client *redis.Client) { client.Del(ctx, keys...) }
}

func readMany(keys ...string) func(context.Context, *redis.Client) {
	return func(ctx context.Context, client *redis.Client) { client.MGet(ctx, keys...) }
}

func slotProbes() []slotProbe {
	return []slotProbe{
		{name: "transaction over two slots", send: transaction("a", "b"), violations: 1},
		{name: "transaction within one slot", send: transaction("{t}a", "{t}b")},
		{name: "pipeline of single-key commands", send: pipeline("a", "b")},
		{name: "multi-key delete over two slots", send: remove("a", "b"), violations: 1},
		{name: "multi-key delete within one slot", send: remove("{t}a", "{t}b")},
		{name: "multi-key read over two slots", send: readMany("a", "b"), violations: 1},
		{name: "multi-key read within one slot", send: readMany("{t}a", "{t}b")},
	}
}

// TestSlotCheck_CatchesWhatAClusterRefuses tests the slot check itself, on
// a single server that executes anything. Without this the check could
// pass by seeing nothing.
func TestSlotCheck_CatchesWhatAClusterRefuses(t *testing.T) {
	t.Parallel()

	fx := startFakeRedis(t)

	// "a" and "b" hash to different slots; the tagged keys share one.
	if keySlot("a") == keySlot("b") || keySlot("{t}a") != keySlot("{t}b") {
		t.Fatal("the keys chosen for this test do not have the slots it assumes")
	}

	for _, probe := range slotProbes() {
		fx.issued.reset()

		probe.send(t.Context(), fx.single)

		if len(fx.issued.snapshot()) != 1 {
			t.Fatalf("%s: the check saw %d exchanges, want 1", probe.name, len(fx.issued.snapshot()))
		}

		if got := slotViolations(fx.issued.snapshot()); len(got) != probe.violations {
			t.Errorf("%s: the check reports %v, want %d violations", probe.name, got, probe.violations)
		}
	}

	fx.issued.reset()

	fx.single.Expire(t.Context(), "a", time.Minute)
	fx.single.Exists(t.Context(), "a")

	if got := unexpectedCommands(fx.issued.snapshot()); !slices.Equal(got, []string{"expire", "exists"}) {
		t.Errorf("commands the backends never send are reported as %v", got)
	}
}

// clusterWorkload runs every operation of the backend, through every
// branch that decides how keys are grouped into commands.
func clusterWorkload(t *testing.T, backend redisBackend) {
	t.Helper()

	ctx := t.Context()
	keys := numberedKeys(redisBatchSize + 200)
	tagged := []string{"{tag}:one", "{tag}:two"}

	mustSetAll(t, backend, keys[:len(keys)/2], "v", 0)
	mustSetAll(t, backend, keys[len(keys)/2:], "v", time.Hour)
	mustSetAll(t, backend, tagged, "v", time.Minute)
	mustSet(t, backend, keys[0], "overwritten", 0)

	assertValue(t, backend, keys[0], "overwritten")
	assertMiss(t, backend, "never-written")
	assertCount(t, backend, len(keys)+len(tagged))

	if got := mustList(t, backend); len(got) != len(keys)+len(tagged) {
		t.Fatalf("List returned %d items, want %d", len(got), len(keys)+len(tagged))
	}

	must(t, backend.Remove(ctx, keys[0]), "Remove of one key")
	must(t, backend.Remove(ctx, "never-written"), "Remove of a missing key")
	must(t, backend.Remove(ctx), "Remove of no keys")
	must(t, backend.Remove(ctx, tagged...), "Remove of tagged keys")
	must(t, backend.Remove(ctx, keys[1:redisBatchSize+100]...), "Remove of more than a batch")
	must(t, backend.Clear(ctx), "Clear of what is left")
	must(t, backend.Clear(ctx), "Clear of an empty cache")
}

// assertOneSlotPerRequest fails the test if the log holds a request a
// cluster would refuse, or a command the check cannot vouch for.
func assertOneSlotPerRequest(t *testing.T, log *commandLog, level string) {
	t.Helper()

	trips := log.snapshot()

	if got := slotViolations(trips); len(got) != 0 {
		t.Errorf("%d requests %s span slots, first: %.300s", len(got), level, got[0])
	}

	if got := unexpectedCommands(trips); len(got) != 0 {
		t.Errorf("commands %s that the check does not know: %v", level, slices.Compact(slices.Sorted(slices.Values(got))))
	}
}

// TestRedisCluster_NoCommandSpansSlots is the guard against cross-slot
// requests. It runs every operation of the backend against a cluster of
// several masters and checks each command and each transaction the backend
// issues, and each one that reaches a node, addresses the keys of one hash
// slot only. The double executes a cross-slot request without complaint;
// a real cluster rejects it, which is why the check does not rely on the
// servers.
func TestRedisCluster_NoCommandSpansSlots(t *testing.T) {
	t.Parallel()

	for _, target := range clusterTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			fx.issued.reset()
			fx.wire.reset()

			clusterWorkload(t, backend)

			assertOneSlotPerRequest(t, fx.issued, "issued by the backend")
			assertOneSlotPerRequest(t, fx.wire, "sent to a node")

			// The check only means something if it saw the traffic.
			assertSaw(t, fx.wire, "reach a node", cmdSet, cmdGet, cmdDelete, cmdScan)
			assertSaw(t, fx.issued, "issued by the backend", cmdSet, cmdGet, cmdDelete)
		})
	}
}

// assertSaw fails the test unless the log holds each of the commands.
func assertSaw(t *testing.T, log *commandLog, level string, names ...string) {
	t.Helper()

	for _, name := range names {
		if log.count(name) == 0 {
			t.Errorf("the check saw no %q %s", name, level)
		}
	}
}

// TestRedisCluster_ItemsSpreadOverTheMasters checks the cache is not
// pinned to one node: its keys land on every master, each on the master
// that owns its slot, and a hash tag in the key still collocates keys.
func TestRedisCluster_ItemsSpreadOverTheMasters(t *testing.T) {
	t.Parallel()

	const items = 300

	fx := startFakeCluster(t)
	backend := fx.open(t, redisSetup{})
	tagged := []string{"{order42}:lines", "{order42}:total", "{order42}:customer"}

	mustSetAll(t, backend, numberedKeys(items), "v", 0)
	mustSetAll(t, backend, tagged, "v", 0)

	taggedOn := map[int]struct{}{}

	for i, server := range fx.fakes {
		names := server.Keys()
		if len(names) == 0 {
			t.Errorf("master %d holds no item", i)
		}

		for _, name := range names {
			if strings.Contains(name, "{order42}") {
				taggedOn[i] = struct{}{}
			}

			if !strings.HasPrefix(name, fx.name("")) {
				t.Errorf("master %d holds %q, which is not an item of the cache", i, name)
			}
		}
	}

	if len(taggedOn) != 1 {
		t.Errorf("keys sharing a hash tag are on %d masters, want 1", len(taggedOn))
	}

	assertCount(t, backend, items+len(tagged))
	must(t, backend.Clear(t.Context()), "Clear")
	fx.assertNothingLeft(t)
}

// TestRedisCluster_SetWorksOnEveryKey writes keys that hash all over the
// slot range through a cluster client. A write that needed a second key
// beside the item, such as an entry in an index, could not pass here: the
// two keys are in different slots for almost every item.
func TestRedisCluster_SetWorksOnEveryKey(t *testing.T) {
	t.Parallel()

	const (
		items    = 100
		minSlots = 50
	)

	for _, target := range clusterTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})
			keys := numberedKeys(items)
			slots := map[int]struct{}{}

			for _, key := range keys {
				slots[keySlot(fx.name(key))] = struct{}{}

				mustSet(t, backend, key, "v", time.Minute)
				assertValue(t, backend, key, "v")
			}

			if len(slots) < minSlots {
				t.Fatalf("the keys cover only %d slots; the test needs them spread out", len(slots))
			}

			must(t, backend.Remove(t.Context(), keys...), "Remove of keys in many slots")
			assertCount(t, backend, 0)
		})
	}
}
