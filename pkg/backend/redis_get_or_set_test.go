package backend

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/redis/go-redis/v9"

	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// redisConditionalBackend is the conditional write both Redis backends
// offer on top of the surface the rest of the suite uses.
type redisConditionalBackend interface {
	GetOrSet(ctx context.Context, item *cache.Item) (*cache.Item, bool, error)
}

// errNotConditional reports a backend without the conditional write.
var errNotConditional = errors.New("the backend does not provide GetOrSet")

// getOrSet runs GetOrSet on a backend of the suite.
func getOrSet(ctx context.Context, backend redisBackend, item *cache.Item) (*cache.Item, bool, error) {
	conditional, ok := backend.(redisConditionalBackend)
	if !ok {
		return nil, false, errNotConditional
	}

	return conditional.GetOrSet(ctx, item)
}

// mustGetOrSet runs GetOrSet and fails the test when it returns an error.
func mustGetOrSet(tb testing.TB, backend redisBackend, key string, value any, expiration time.Duration) (*cache.Item, bool) {
	tb.Helper()

	held, found, err := getOrSet(tb.Context(), backend, newItem(key, value, expiration))
	must(tb, err, "GetOrSet of "+key)

	return held, found
}

// assertStoredByGetOrSet fails the test unless GetOrSet reports that it
// stored the item.
func assertStoredByGetOrSet(tb testing.TB, backend redisBackend, key string, value any, expiration time.Duration) {
	tb.Helper()

	held, found := mustGetOrSet(tb, backend, key, value, expiration)
	if found || held != nil {
		tb.Errorf("GetOrSet of %s = (%v, %v), want nothing found", key, held, found)
	}
}

// assertOneValue fails the test unless every caller ended up with the
// value the server holds under key.
func assertOneValue(tb testing.TB, backend redisBackend, key string, results []any) {
	tb.Helper()

	stored := mustGet(tb, backend, key).Value

	for i, got := range results {
		if got != stored {
			tb.Errorf("caller %d ended up with %q, the server holds %q", i, got, stored)
		}
	}
}

// TestRedisBackends_GetOrSetStoresWhatIsMissing checks a key that is not
// there is written, with its expiration, and reported as not found.
func TestRedisBackends_GetOrSetStoresWhatIsMissing(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			assertStoredByGetOrSet(t, backend, "fresh", int64(7), time.Hour)

			if got := mustGet(t, backend, "fresh"); !sameTypeAndValue(got.Value, int64(7)) {
				t.Errorf("stored value = %T %v, want int64 7", got.Value, got.Value)
			}

			assertTTLWithin(t, fx, fx.name("fresh"), time.Hour-time.Minute, time.Hour)
			assertStoredByGetOrSet(t, backend, "forever", "v", 0)

			if got := fx.ttl(t, fx.name("forever")); got != ttlNone {
				t.Errorf("an item without expiration has a TTL of %v", got)
			}
		})
	}
}

// TestRedisBackends_GetOrSetLeavesWhatIsThere checks a key that holds an
// item keeps it, value and expiration, and that the caller is given that
// item in the type it was stored with.
func TestRedisBackends_GetOrSetLeavesWhatIsThere(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			mustSet(t, backend, "taken", uint16(42), time.Hour)

			held, found := mustGetOrSet(t, backend, "taken", "a later value", time.Second)
			if !found || held == nil {
				t.Fatalf("GetOrSet of an existing key = (%v, %v), want the item", held, found)
			}

			if held.Key != "taken" || !sameTypeAndValue(held.Value, uint16(42)) {
				t.Errorf("GetOrSet returned %q = %T %v, want uint16 42", held.Key, held.Value, held.Value)
			}

			if got := mustGet(t, backend, "taken"); !sameTypeAndValue(got.Value, uint16(42)) {
				t.Errorf("the stored value became %T %v", got.Value, got.Value)
			}

			// The expiration of the item that lost must not replace the
			// one of the item that is there.
			assertTTLWithin(t, fx, fx.name("taken"), time.Hour-time.Minute, time.Hour)
		})
	}
}

// TestRedisBackends_GetOrSetIsOneCommand checks the check and the write
// are a single command in a single round trip, whether the key is there or
// not, on every deployment.
func TestRedisBackends_GetOrSetIsOneCommand(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			mustSet(t, backend, "warm-up", "v", 0)

			assertCosts(t, fx, []costStep{
				{
					name: "GetOrSet of a missing item",
					run:  func() { mustGetOrSet(t, backend, "k", "v", time.Hour) },
					want: oneCommand(cmdSet),
				},
				{
					name: "GetOrSet of an existing item",
					run:  func() { mustGetOrSet(t, backend, "k", "other", time.Hour) },
					want: oneCommand(cmdSet),
				},
				{
					name: "GetOrSet without expiration",
					run:  func() { mustGetOrSet(t, backend, "k2", "v", 0) },
					want: oneCommand(cmdSet),
				},
			})
		})
	}
}

// raceBackendGetOrSet lets several callers store a value of their own
// under one key and returns, for each, the value it ends up with: its own
// when it stored, the held one otherwise.
func raceBackendGetOrSet(t *testing.T, backend redisBackend, key string, callers int) []any {
	t.Helper()

	var (
		wg      sync.WaitGroup
		results = make([]any, callers)
		errs    = make([]error, callers)
	)

	for i := range callers {
		wg.Go(func() {
			own := fmt.Sprintf("value of caller %d", i)

			held, found, err := getOrSet(t.Context(), backend, newItem(key, own, time.Hour))

			errs[i] = err
			results[i] = own

			if found {
				results[i] = held.Value
			}
		})
	}

	wg.Wait()

	for i, err := range errs {
		must(t, err, fmt.Sprintf("GetOrSet of caller %d", i))
	}

	return results
}

// TestRedisBackends_GetOrSetHasOneWinner checks callers that store under
// the same missing key at the same time end up with one value between
// them: the one the server holds.
func TestRedisBackends_GetOrSetHasOneWinner(t *testing.T) {
	t.Parallel()

	const callers = 16

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			backend := target.start(t).open(t, redisSetup{})

			assertOneValue(t, backend, "contested", raceBackendGetOrSet(t, backend, "contested", callers))
		})
	}
}

// TestRedisBackends_GetOrSetReplacesWhatItCannotRead checks a value under
// the item's name that is not an item counts as missing: a string some
// other program wrote, and a key of a type the backends never use. A read
// reports neither as a hit, so leaving it would make the key unusable.
func TestRedisBackends_GetOrSetReplacesWhatItCannotRead(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			fx.put(t, fx.name("stray"), `{"Key":"stray","Value":"written by something else"}`)
			fx.putHash(t, fx.name("other-type"))

			for _, key := range []string{"stray", "other-type"} {
				assertStoredByGetOrSet(t, backend, key, "mine", time.Hour)

				if got := mustGet(t, backend, key); !sameTypeAndValue(got.Value, "mine") {
					t.Errorf("%s holds %T %v after GetOrSet, want the new item", key, got.Value, got.Value)
				}
			}
		})
	}
}

// TestRedisBackends_GetOrSetRejectsInvalidItems checks an item that fails
// validation is refused before anything is sent to the server.
func TestRedisBackends_GetOrSetRejectsInvalidItems(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend := fx.open(t, redisSetup{})

			fx.issued.reset()

			for item, want := range invalidItems() {
				held, found, err := getOrSet(t.Context(), backend, item)
				if held != nil || found {
					t.Errorf("GetOrSet of an invalid item = (%v, %v)", held, found)
				}

				assertFails(t, err, "GetOrSet of an invalid item")
				assertIs(t, err, want, "GetOrSet of an invalid item")
			}

			if sent := fx.issued.commandNames(); len(sent) != 0 {
				t.Errorf("invalid items still reached the server: %v", sent)
			}
		})
	}
}

// oldServerError is the answer of a server to a command it cannot parse.
type oldServerError string

func (e oldServerError) Error() string { return string(e) }

// RedisError marks the error as one a server sent.
func (oldServerError) RedisError() {}

// beforeSeven is a go-redis hook that answers the way a server older than
// Redis 7.0 does: a SET that carries both NX and GET is a syntax error
// there. Everything else reaches the server.
type beforeSeven struct {
	refused atomic.Int64
}

func (*beforeSeven) DialHook(next redis.DialHook) redis.DialHook { return next }

func (h *beforeSeven) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		call := newRedisCall(cmd)
		if call.name == cmdSet && hasOption(call, "nx") && hasOption(call, "get") {
			h.refused.Add(1)
			cmd.SetErr(oldServerError("ERR syntax error"))

			return cmd.Err()
		}

		return next(ctx, cmd)
	}
}

func (*beforeSeven) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return next
}

// hasOption reports whether a command carries the given option after its
// key and value. Servers read options without regard to case.
func hasOption(call redisCall, option string) bool {
	const keyAndValue = 2

	if len(call.args) <= keyAndValue {
		return false
	}

	return slices.ContainsFunc(call.args[keyAndValue:], func(arg string) bool { return strings.EqualFold(arg, option) })
}

// openBeforeSeven builds the backend under test on a client that behaves
// like one talking to a server older than Redis 7.0.
func openBeforeSeven(t *testing.T, fx *redisFixture) (redisBackend, *beforeSeven) {
	t.Helper()

	old := &beforeSeven{}

	if fx.isCluster() {
		fx.clustered.AddHook(old)
	} else {
		fx.single.AddHook(old)
	}

	return fx.open(t, redisSetup{}), old
}

// TestRedisBackends_GetOrSetOnAServerBeforeSeven checks the backends keep
// their promise on a server that does not know the command: the check and
// the write stay one step, in one round trip, and the command the server
// refused is not tried again.
func TestRedisBackends_GetOrSetOnAServerBeforeSeven(t *testing.T) {
	t.Parallel()

	const callers = 16

	transaction := cost(1, map[string]int{cmdMulti: 1, cmdSet: 1, cmdGet: 1, cmdExec: 1})

	for _, target := range fakeTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			backend, old := openBeforeSeven(t, fx)

			assertStoredByGetOrSet(t, backend, "fresh", "v", time.Hour)
			assertTTLWithin(t, fx, fx.name("fresh"), time.Hour-time.Minute, time.Hour)

			held, found := mustGetOrSet(t, backend, "fresh", "later", time.Second)
			if !found || held == nil || !sameTypeAndValue(held.Value, "v") {
				t.Errorf("GetOrSet of an existing key = (%v, %v), want the item that was there", held, found)
			}

			assertTTLWithin(t, fx, fx.name("fresh"), time.Hour-time.Minute, time.Hour)
			assertOneValue(t, backend, "contested", raceBackendGetOrSet(t, backend, "contested", callers))

			assertSettledOnTransaction(t, fx, backend, old, transaction)
		})
	}
}

// assertSettledOnTransaction checks a backend that has met a server
// without the one-command form: it was asked once, and from then on a
// call is one transaction on one hash slot and nothing else.
func assertSettledOnTransaction(tb testing.TB, fx *redisFixture, backend redisBackend, old *beforeSeven, want redisCost) {
	tb.Helper()

	asked := old.refused.Load()
	if asked == 0 {
		tb.Fatal("the server was never asked for the one-command form")
	}

	spent := fx.measure(func() { mustGetOrSet(tb, backend, "k", "v", 0) })
	if !spent.equal(want) {
		tb.Errorf("GetOrSet on an old server: %v, want %v", spent, want)
	}

	violations := slotViolations(fx.wire.snapshot())
	if len(violations) != 0 {
		tb.Errorf("GetOrSet on an old server crossed hash slots: %v", violations)
	}

	again := old.refused.Load() - asked
	if again != 0 {
		tb.Errorf("the refused command was sent %d more times", again)
	}
}

// TestRedisBackends_GetOrSetKeepsTheCauseOfAFailure checks a failure is
// reported with its cause, and is not mistaken for a server that lacks the
// command.
func TestRedisBackends_GetOrSetKeepsTheCauseOfAFailure(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			backend := target.start(t).open(t, redisSetup{})

			canceled, cancel := context.WithCancel(t.Context())
			cancel()

			held, found, err := getOrSet(canceled, backend, newItem("k", "v", 0))
			if held != nil || found || !errors.Is(err, context.Canceled) {
				t.Errorf("GetOrSet on a canceled context = (%v, %v, %v), want context.Canceled", held, found, err)
			}
		})
	}
}
