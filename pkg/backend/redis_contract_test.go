package backend

import (
	"context"
	"errors"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/constants"
	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// TestRedisBackends_WorkWithOnlyAClient checks a backend given nothing but
// a client stores and reads: the serializer and the namespace it falls
// back to have to work.
func TestRedisBackends_WorkWithOnlyAClient(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.build(t, redisSetup{})
			key := "only-a-client-" + fx.id
			ctx := context.WithoutCancel(t.Context())

			t.Cleanup(func() { _ = backend.Remove(ctx, key) })

			mustSet(t, backend, key, "value", time.Minute)
			assertValue(t, backend, key, "value")
			fx.assertStored(t, DefaultRedisNamespace+":"+key)
		})
	}
}

// TestRedisBackends_MissIsNotAFailure checks an absent key is reported as
// absent, without an error.
func TestRedisBackends_MissIsNotAFailure(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			backend := target.start(t).open(t, redisSetup{})

			assertMiss(t, backend, "never-written")

			mustSet(t, backend, "written", "v", 0)
			must(t, backend.Remove(t.Context(), "written"), "Remove")

			assertMiss(t, backend, "written")
		})
	}
}

// assertTTLWithin fails the test unless the TTL of name is above low and
// at most high.
func assertTTLWithin(t *testing.T, fx *redisFixture, name string, low, high time.Duration) {
	t.Helper()

	got := fx.ttl(t, name)
	if got <= low || got > high {
		t.Errorf("TTL of %q = %v, want above %v and at most %v", name, got, low, high)
	}
}

// TestRedisBackends_SetReplacesTheExpiration checks a write replaces the
// TTL of the item it overwrites, in both directions. An item stored to
// stay must not vanish when the TTL of its predecessor runs out.
func TestRedisBackends_SetReplacesTheExpiration(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			mustSet(t, backend, "k", "short-lived", time.Minute)
			assertTTLWithin(t, fx, fx.name("k"), 0, time.Minute)

			mustSet(t, backend, "k", "permanent", 0)

			if got := fx.ttl(t, fx.name("k")); got != ttlNone {
				t.Errorf("TTL after a write without expiration = %v, want none", got)
			}

			// On a real server this is a no-op and the read is immediate;
			// the TTL check above already covers it there.
			fx.advance(2 * time.Minute)
			assertValue(t, backend, "k", "permanent")

			mustSet(t, backend, "k", "short-lived again", time.Hour)
			assertTTLWithin(t, fx, fx.name("k"), time.Minute, time.Hour)
		})
	}
}

// TestRedisTTL_RoundsUpToTheMillisecond checks the conversion of an
// expiration to the TTL of a key: whole milliseconds, rounded up, zero only
// for no expiration, and no overflow at the top of the range.
func TestRedisTTL_RoundsUpToTheMillisecond(t *testing.T) {
	t.Parallel()

	const longest = time.Duration(math.MaxInt64)

	tests := map[time.Duration]time.Duration{
		0:                       0,
		-time.Second:            0,
		time.Nanosecond:         time.Millisecond,
		time.Millisecond:        time.Millisecond,
		1500 * time.Microsecond: 2 * time.Millisecond,
		time.Hour:               time.Hour,
		time.Hour + 1:           time.Hour + time.Millisecond,
		// There is no whole millisecond above this one to round up to.
		longest: longest - longest%time.Millisecond,
	}

	for expiration, want := range tests {
		if got := redisTTL(expiration); got != want {
			t.Errorf("redisTTL(%d) = %d, want %d", expiration, got, want)
		}
	}
}

// TestRedisBackends_ExpirationHasMillisecondResolution checks the TTL is
// stored in milliseconds and rounded up, never down to the second and
// never down to zero.
func TestRedisBackends_ExpirationHasMillisecondResolution(t *testing.T) {
	t.Parallel()

	tests := []struct {
		key        string
		expiration time.Duration
		want       time.Duration
	}{
		{key: "200ms", expiration: 200 * time.Millisecond, want: 200 * time.Millisecond},
		{key: "1900ms", expiration: 1900 * time.Millisecond, want: 1900 * time.Millisecond},
		{key: "whole-seconds", expiration: 90 * time.Second, want: 90 * time.Second},
		{key: "fraction-of-a-millisecond", expiration: 1500 * time.Microsecond, want: 2 * time.Millisecond},
		{key: "one-nanosecond", expiration: time.Nanosecond, want: time.Millisecond},
		{key: "just-above-a-second", expiration: time.Second + time.Nanosecond, want: 1001 * time.Millisecond},
	}

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			for _, tt := range tests {
				// A real server counts the TTL down while the test looks
				// at it, so there only a TTL long enough to still be
				// there is checked, and against a window.
				window := time.Duration(0)
				if !fx.isFake() {
					window = 900 * time.Millisecond
				}

				if tt.want <= window {
					continue
				}

				mustSet(t, backend, tt.key, "v", tt.expiration)
				assertTTLWithin(t, fx, fx.name(tt.key), tt.want-window-1, tt.want)
			}
		})
	}
}

// TestRedisBackends_ExpiredItemsLeaveNothingBehind checks that once the
// items have expired the cache is empty by every measure, and nothing of
// it is left on the servers.
func TestRedisBackends_ExpiredItemsLeaveNothingBehind(t *testing.T) {
	t.Parallel()

	const (
		items      = 40
		expiration = 300 * time.Millisecond
	)

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})
			keys := numberedKeys(items)

			mustSetAll(t, backend, keys, "v", expiration)

			fx.advance(2 * expiration)
			waitFor(t, "expiry of every item", func() bool { return mustCount(t, backend) == 0 })

			assertKeys(t, backend, []string{})
			assertMiss(t, backend, keys[0])
			fx.assertNothingLeft(t)
		})
	}
}

// TestRedisBackends_RemoveDeletesTheNamedKeys checks Remove takes exactly
// the keys it is given, tolerates keys that do not exist, and does not
// talk to the server when there is nothing to remove.
func TestRedisBackends_RemoveDeletesTheNamedKeys(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			mustSetAll(t, backend, []string{"a", "b", "c", "d"}, "v", 0)
			must(t, backend.Remove(t.Context(), "a", "c", "never-written", "a"), "Remove")
			assertKeys(t, backend, []string{"b", "d"})

			fx.issued.reset()
			must(t, backend.Remove(t.Context()), "Remove of no keys")

			if sent := fx.issued.commandNames(); len(sent) != 0 {
				t.Errorf("Remove of no keys sent %v", sent)
			}
		})
	}
}

// namedCall is a call on a backend and what to call it in a message.
type namedCall struct {
	name string
	run  func() error
}

// getOrSetError runs GetOrSet and returns its error alone.
func getOrSetError(ctx context.Context, backend redisBackend, key string) error {
	conditional, ok := backend.(redisConditionalBackend)
	if !ok {
		return errNotConditional
	}

	_, _, err := conditional.GetOrSet(ctx, newItem(key, "v", 0))

	return err
}

// successfulWrites returns every kind of call that changes a cache, in an
// order in which each of them succeeds.
func successfulWrites(ctx context.Context, backend redisBackend) []namedCall {
	return []namedCall{
		{name: "Set", run: func() error { return backend.Set(ctx, newItem("k", "v", 0)) }},
		{name: "Set with expiration", run: func() error { return backend.Set(ctx, newItem("k2", "v", time.Minute)) }},
		{name: "GetOrSet of a missing key", run: func() error { return getOrSetError(ctx, backend, "k3") }},
		{name: "GetOrSet of an existing key", run: func() error { return getOrSetError(ctx, backend, "k3") }},
		{name: "Remove of an existing key", run: func() error { return backend.Remove(ctx, "k") }},
		{name: "Remove of a missing key", run: func() error { return backend.Remove(ctx, "k") }},
		{name: "Remove of no keys", run: func() error { return backend.Remove(ctx) }},
		{name: "Clear with items", run: func() error { return backend.Clear(ctx) }},
		{name: "Clear when empty", run: func() error { return backend.Clear(ctx) }},
	}
}

// TestRedisBackends_SuccessIsANilError checks every successful write,
// removal and clear returns an error that compares equal to nil. A nil
// pointer of a concrete error type would not, and callers would take the
// success for a failure.
func TestRedisBackends_SuccessIsANilError(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			backend := target.start(t).open(t, redisSetup{})

			for _, call := range successfulWrites(t.Context(), backend) {
				err := call.run()
				if err != nil {
					t.Errorf("%s succeeded but returned a non-nil error of type %T", call.name, err)
				}
			}
		})
	}
}

// TestRedisBackends_OwnOnlyTheirNamespace checks Count, List and Clear
// work on the cache's own keys and leave everything else in the database
// alone: another cache's keys, a namespace that merely starts the same,
// and keys of an unrelated application.
func TestRedisBackends_OwnOnlyTheirNamespace(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			mine := fx.open(t, redisSetup{namespace: fx.namespace("a")})
			other := fx.open(t, redisSetup{namespace: fx.namespace("b")})
			lookalike := fx.open(t, redisSetup{namespace: fx.namespace("a") + "-longer"})
			foreign := fx.foreignKey("plain")

			fx.put(t, foreign, "precious")
			mustSetAll(t, mine, []string{"k1", "k2", "k3"}, "mine", 0)
			mustSet(t, other, "k1", "other", 0)
			mustSet(t, lookalike, "k1", "lookalike", 0)

			assertCount(t, mine, 3)
			assertKeys(t, mine, []string{"k1", "k2", "k3"})
			assertValue(t, mine, "k1", "mine")

			must(t, mine.Clear(t.Context()), "Clear")

			assertCount(t, mine, 0)
			assertValue(t, other, "k1", "other")
			assertValue(t, lookalike, "k1", "lookalike")
			fx.assertStored(t, foreign)
		})
	}
}

// TestRedisBackends_NamespaceIsTakenLiterally checks characters that mean
// something in a Redis pattern are part of the namespace and nothing more.
// Read as a pattern, each of these namespaces would also match the decoy.
func TestRedisBackends_NamespaceIsTakenLiterally(t *testing.T) {
	t.Parallel()

	tests := []struct{ suffix, decoy string }{
		{suffix: "star*", decoy: "starry"},
		{suffix: "what?", decoy: "whatX"},
		{suffix: "set[ab]", decoy: "seta"},
		{suffix: `back\slash`, decoy: "backslash"},
		{suffix: "brace{tag}", decoy: "brace"},
		{suffix: "with space, café ☃ 😀", decoy: "with"},
	}

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)

			for _, tt := range tests {
				namespace := fx.namespace(tt.suffix)
				backend := fx.open(t, redisSetup{namespace: namespace})
				decoy := fx.namespace(tt.decoy) + ":k"

				mustSet(t, backend, "k", "mine", 0)
				fx.put(t, decoy, "not an item of this cache")

				fx.assertStored(t, namespace+":k")
				assertKeys(t, backend, []string{"k"})
				assertCount(t, backend, 1)

				must(t, backend.Clear(t.Context()), "Clear of "+namespace)

				fx.assertStored(t, decoy)
				fx.assertNotStored(t, namespace+":k")
			}
		})
	}
}

// TestRedisBackends_KeysSetNameOptionNamesTheNamespace checks the
// keys-set-name option separates caches like the namespace option does: it
// selects the namespace, and yields to the namespace option when both are
// given.
func TestRedisBackends_KeysSetNameOptionNamesTheNamespace(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			named := fx.open(t, redisSetup{keysSetName: fx.namespace("keys-set")})
			both := fx.open(t, redisSetup{namespace: fx.namespace("explicit"), keysSetName: fx.namespace("ignored")})

			mustSet(t, named, "k", "v", 0)
			mustSet(t, both, "k", "v", 0)

			fx.assertStored(t, fx.namespace("keys-set")+":k")
			fx.assertStored(t, fx.namespace("explicit")+":k")
			fx.assertNotStored(t, fx.namespace("ignored")+":k")
		})
	}
}

// TestRedisBackends_OtherTypesUnderTheNamespaceAreNotItems checks a key of
// a Redis type the backends never write is not counted, listed or cleared,
// even inside the namespace, and that reading it is an error and not a
// value.
func TestRedisBackends_OtherTypesUnderTheNamespaceAreNotItems(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			fx.putHash(t, fx.name("a-hash"))
			mustSet(t, backend, "item", "v", 0)

			assertCount(t, backend, 1)
			assertKeys(t, backend, []string{"item"})

			item, found, err := backend.GetE(t.Context(), "a-hash")
			if err == nil || found || item != nil {
				t.Errorf("GetE of a hash = (%v, %v, %v), want an error", item, found, err)
			}

			if _, hit := backend.Get(t.Context(), "a-hash"); hit {
				t.Error("Get of a hash reported a hit")
			}

			must(t, backend.Clear(t.Context()), "Clear")
			fx.assertStored(t, fx.name("a-hash"))
		})
	}
}

// TestRedisBackends_AnyKeyIsAnOrdinaryKey checks no key is special: not
// the name of the backend, not keys that look like the namespace, and not
// keys with characters Redis patterns use.
func TestRedisBackends_AnyKeyIsAnOrdinaryKey(t *testing.T) {
	t.Parallel()

	keys := []string{
		"redis", "hypercache", DefaultRedisNamespace + ":nested", "a:b:c", "with space", "café-☃-😀",
		"star*", "question?", "[brackets]", `back\slash`, "{tag}:one", "{tag}:two", "line\nbreak", "nul\x00byte",
		strings.Repeat("long", 500),
	}

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			backend := target.start(t).open(t, redisSetup{})

			for _, key := range keys {
				mustSet(t, backend, key, "value of "+key, 0)
			}

			for _, key := range keys {
				assertValue(t, backend, key, "value of "+key)
			}

			assertKeys(t, backend, slices.Sorted(slices.Values(keys)))

			must(t, backend.Remove(t.Context(), keys...), "Remove")
			assertCount(t, backend, 0)
		})
	}
}

// TestRedisBackends_ListFiltersAndOrder checks List returns items ordered
// by key, applies the filters in the order given, and reports the error of
// any of them instead of the result of the last.
func TestRedisBackends_ListFiltersAndOrder(t *testing.T) {
	t.Parallel()

	unknownField := WithSortBy("no-such-field")
	failing := map[string][]IFilter{
		"failing filter first": {unknownField, WithSortOrderAsc(true)},
		"failing filter last":  {WithSortOrderAsc(true), unknownField},
	}

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			backend := target.start(t).open(t, redisSetup{})

			for _, key := range []string{"c", "a", "d", "b"} {
				mustSet(t, backend, key, "value-"+key, 0)
			}

			assertKeys(t, backend, []string{"a", "b", "c", "d"})
			assertKeys(t, backend, []string{"d", "c", "b", "a"}, WithSortBy(constants.SortByKey.String()), WithSortOrderAsc(false))
			assertKeys(t, backend, []string{"a", "c", "d"}, WithFilterFunc(func(item *cache.Item) bool {
				return item.Value != "value-b"
			}))

			for name, filters := range failing {
				items, err := backend.List(t.Context(), filters...)
				if err == nil || items != nil {
					t.Errorf("%s: List = (%d items, %v), want the filter's error", name, len(items), err)
				}
			}
		})
	}
}

// invalidItems returns items a backend must refuse, each with the error it
// must refuse it with, or nil when any error will do. They are built anew
// for every caller: validation resets a negative expiration on the item it
// rejects.
func invalidItems() map[*cache.Item]error {
	return map[*cache.Item]error{
		nil:                               sentinel.ErrNilValue,
		newItem("", "v", 0):               sentinel.ErrInvalidKey,
		newItem("  \t", "v", 0):           sentinel.ErrInvalidKey,
		newItem("no-value", nil, 0):       sentinel.ErrNilValue,
		newItem("k", "v", -time.Second):   sentinel.ErrInvalidExpiration,
		newItem("k", make(chan int), 0):   nil,
		newItem("k", complex(1, 2), 0):    nil,
		newItem("k", func() {}, 0):        nil,
		newItem("k", []any{func() {}}, 0): nil,
	}
}

// TestRedisBackends_RejectInvalidItems checks an item that fails
// validation, or whose value cannot be encoded, is refused before anything
// is sent to the server.
func TestRedisBackends_RejectInvalidItems(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			fx.issued.reset()

			for item, want := range invalidItems() {
				err := backend.Set(t.Context(), item)

				assertFails(t, err, "Set of an invalid item")
				assertIs(t, err, want, "Set of an invalid item")
			}

			if sent := fx.issued.commandNames(); len(sent) != 0 {
				t.Errorf("invalid items still reached the server: %v", sent)
			}
		})
	}
}

// failures runs every operation that can return an error and returns what
// each of them returned.
func failures(t *testing.T, backend redisBackend) map[string]error {
	t.Helper()

	ctx := t.Context()

	results := map[string]error{
		"Set":    backend.Set(ctx, newItem("k2", "v", 0)),
		"Remove": backend.Remove(ctx, "k"),
		"Clear":  backend.Clear(ctx),
	}

	_, _, results["GetE"] = backend.GetE(ctx, "k")
	results["GetOrSet"] = getOrSetError(ctx, backend, "k3")
	_, results["CountE"] = backend.CountE(ctx)
	_, results["List"] = backend.List(ctx)

	return results
}

// assertDegraded checks the two operations that cannot return an error
// fall back to a miss and to zero.
func assertDegraded(t *testing.T, backend redisBackend) {
	t.Helper()

	item, found := backend.Get(t.Context(), "k")
	if found || item != nil {
		t.Errorf("Get during a failure = (%v, %v), want a miss", item, found)
	}

	if got := backend.Count(t.Context()); got != 0 {
		t.Errorf("Count during a failure = %d, want 0", got)
	}
}

// TestRedisBackends_ReportServerErrors checks an error from the server
// comes back from every operation that can return one, still carrying the
// server's message, and that Get and Count degrade to a miss and to zero.
func TestRedisBackends_ReportServerErrors(t *testing.T) {
	t.Parallel()

	const injected = "injected failure"

	for _, target := range fakeTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			mustSet(t, backend, "k", "v", 0)
			fx.failWith(t, "ERR "+injected)

			for name, err := range failures(t, backend) {
				if err == nil || !strings.Contains(err.Error(), injected) {
					t.Errorf("%s error = %v, want the server's error", name, err)
				}
			}

			assertDegraded(t, backend)
		})
	}
}

// TestRedisBackends_ReportUnreachableServers checks servers that are gone
// are an error and not an empty cache.
func TestRedisBackends_ReportUnreachableServers(t *testing.T) {
	t.Parallel()

	for _, target := range fakeTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			mustSet(t, backend, "k", "v", 0)
			fx.stop()

			for name, err := range failures(t, backend) {
				assertFails(t, err, name+" with every server down")
			}

			assertDegraded(t, backend)
		})
	}
}

// TestRedisBackends_KeepTheCauseOfAFailure checks the error a backend
// returns still has the original error in its chain, so a caller can tell
// a cancellation from a refused connection.
func TestRedisBackends_KeepTheCauseOfAFailure(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			backend := target.start(t).open(t, redisSetup{})

			canceled, cancel := context.WithCancel(t.Context())
			cancel()

			assertIs(t, backend.Set(canceled, newItem("k", "v", 0)), context.Canceled, "Set on a canceled context")
			assertIs(t, backend.Remove(canceled, "k"), context.Canceled, "Remove on a canceled context")

			_, _, err := backend.GetE(canceled, "k")
			assertIs(t, err, context.Canceled, "GetE on a canceled context")
		})
	}
}

// TestRedisBackends_ReportUnreadableRecords checks a value under one of the
// cache's keys that is not a record of this backend is an error for the
// operations that have to decode it, and an ordinary key for those that
// do not.
func TestRedisBackends_ReportUnreadableRecords(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			fx.put(t, fx.name("stray"), `{"Key":"stray","Value":"written by something else"}`)
			mustSet(t, backend, "good", "v", 0)

			item, found, err := backend.GetE(t.Context(), "stray")
			if !errors.Is(err, ErrInvalidRedisRecord) || found || item != nil {
				t.Errorf("GetE = (%v, %v, %v), want ErrInvalidRedisRecord", item, found, err)
			}

			if _, hit := backend.Get(t.Context(), "stray"); hit {
				t.Error("Get of an unreadable record reported a hit")
			}

			items, err := backend.List(t.Context())
			if !errors.Is(err, ErrInvalidRedisRecord) || !strings.Contains(err.Error(), `"stray"`) || items != nil {
				t.Errorf("List = (%d items, %v), want ErrInvalidRedisRecord naming the key", len(items), err)
			}

			assertCount(t, backend, 2)
			must(t, backend.Clear(t.Context()), "Clear")
			fx.assertNotStored(t, fx.name("stray"))
		})
	}
}

// TestRedisBackends_HandleMoreKeysThanOneBatch checks the paths that split
// their work into batches, with a cache several batches large.
func TestRedisBackends_HandleMoreKeysThanOneBatch(t *testing.T) {
	t.Parallel()

	const (
		total   = 2*redisBatchSize + 345
		removed = redisBatchSize + 123
	)

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})
			keys := numberedKeys(total)

			mustSetAll(t, backend, keys, "v", 0)
			assertCount(t, backend, total)
			assertKeys(t, backend, keys)

			must(t, backend.Remove(t.Context(), keys[:removed]...), "Remove")
			assertKeys(t, backend, keys[removed:])

			must(t, backend.Clear(t.Context()), "Clear")
			fx.assertNothingLeft(t)
		})
	}
}

// churn writes, reads, lists and removes its own keys, reporting anything
// that does not behave as it would for a single caller.
func churn(t *testing.T, backend redisBackend, keys []string) {
	t.Helper()

	ctx := t.Context()

	for round, key := range keys {
		err := backend.Set(ctx, newItem(key, round, time.Minute))
		if err != nil {
			t.Errorf("Set: %v", err)
		}

		item, found, err := backend.GetE(ctx, key)
		if err != nil || !found || item.Value != round {
			t.Errorf("GetE(%q) = (%v, %v, %v)", key, item, found, err)
		}

		_, err = backend.List(ctx)
		if err != nil {
			t.Errorf("List: %v", err)
		}

		if round%2 != 0 {
			continue
		}

		err = backend.Remove(ctx, key)
		if err != nil {
			t.Errorf("Remove: %v", err)
		}
	}
}

// TestRedisBackends_ConcurrentUse runs every operation from many
// goroutines at once. The backends hold no state of their own between
// calls, which the race detector confirms here.
func TestRedisBackends_ConcurrentUse(t *testing.T) {
	t.Parallel()

	const (
		workers = 8
		rounds  = 40
	)

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			backend := target.start(t).open(t, redisSetup{})
			keys := numberedKeys(workers * rounds)

			var group sync.WaitGroup

			for share := range slices.Chunk(keys, rounds) {
				group.Go(func() { churn(t, backend, share) })
			}

			group.Wait()

			// Each worker removed the keys of its even rounds.
			assertCount(t, backend, workers*rounds/2)
		})
	}
}

// TestRedisBackends_Construction checks what the constructors require and
// what they default.
func TestRedisBackends_Construction(t *testing.T) {
	t.Parallel()

	_, err := NewRedis()
	assertIs(t, err, sentinel.ErrNilClient, "NewRedis without a client")

	_, err = NewRedisCluster()
	assertIs(t, err, sentinel.ErrNilClient, "NewRedisCluster without a client")

	single, cluster := startFakeRedis(t), startFakeCluster(t)

	_, err = NewRedis(WithRedisClient(single.single), WithCapacity[Redis](-1))
	assertIs(t, err, sentinel.ErrInvalidCapacity, "NewRedis with a negative capacity")

	_, err = NewRedisCluster(WithRedisClusterClient(cluster.clustered), WithCapacity[RedisCluster](-1))
	assertIs(t, err, sentinel.ErrInvalidCapacity, "NewRedisCluster with a negative capacity")

	for _, fx := range []*redisFixture{single, cluster} {
		backend := fx.open(t, redisSetup{capacity: 7})

		if got := backend.Capacity(); got != 7 {
			t.Errorf("Capacity = %d, want 7", got)
		}

		backend.SetCapacity(9)
		backend.SetCapacity(-1)

		if got := backend.Capacity(); got != 9 {
			t.Errorf("Capacity after SetCapacity(9) and an ignored SetCapacity(-1) = %d", got)
		}
	}
}

// TestRedisBackends_ListAppliesFiltersInFixedOrder passes the same
// filters in every order and expects the same list each time, as the
// in-memory backend gives: a direction named before the field it sorts
// by still applies, and what a selection drops is never sorted.
func TestRedisBackends_ListAppliesFiltersInFixedOrder(t *testing.T) {
	t.Parallel()

	scenario := newFilterOrderScenario()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			backend := target.start(t).open(t, redisSetup{})

			for _, key := range scenario.keys {
				mustSet(t, backend, key, "v", 0)
			}

			for name, filters := range scenario.orders {
				got := mustList(t, backend, filters...)
				if !slices.Equal(got, scenario.want) {
					t.Errorf("%s: got %v, want %v", name, got, scenario.want)
				}
			}
		})
	}
}
