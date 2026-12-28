package backend

import (
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"

	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// waitFor polls until done reports true. It is for conditions a real
// server reaches on its own time, such as a TTL running out.
func waitFor(tb testing.TB, what string, done func() bool) {
	tb.Helper()

	const (
		limit = 10 * time.Second
		pause = 10 * time.Millisecond
	)

	deadline := time.Now().Add(limit)

	for !done() {
		if time.Now().After(deadline) {
			tb.Fatalf("%s did not happen within %v", what, limit)
		}

		time.Sleep(pause)
	}
}

// newItem builds an item the way the cache wrapper does before it hands it
// to a backend.
func newItem(key string, value any, expiration time.Duration) *cache.Item {
	return &cache.Item{Key: key, Value: value, Expiration: expiration, LastAccess: time.Now()}
}

// numberedKeys returns count distinct keys, in sorted order.
func numberedKeys(count int) []string {
	keys := make([]string, 0, count)
	for i := range count {
		keys = append(keys, fmt.Sprintf("key-%05d", i))
	}

	return keys
}

// floatBits replaces a float by its bit pattern, so that a NaN compares
// equal to a NaN of the same bits.
func floatBits(value any) any {
	switch typed := value.(type) {
	case float32:
		return math.Float32bits(typed)
	case float64:
		return math.Float64bits(typed)
	default:
		return value
	}
}

// sameTypeAndValue reports whether two values are the same Go type with
// the same content.
func sameTypeAndValue(a, b any) bool {
	return reflect.TypeOf(a) == reflect.TypeOf(b) && reflect.DeepEqual(floatBits(a), floatBits(b))
}

// must fails the test when err is not nil.
func must(tb testing.TB, err error, doing string) {
	tb.Helper()

	if err != nil {
		tb.Fatalf("%s: %v", doing, err)
	}
}

// assertFails fails the test when an operation that had to fail did not.
func assertFails(tb testing.TB, err error, operation string) {
	tb.Helper()

	if err == nil {
		tb.Errorf("%s reported no error", operation)
	}
}

// assertIs fails the test unless target is in the chain of err. A nil
// target asks for nothing.
func assertIs(tb testing.TB, err, target error, operation string) {
	tb.Helper()

	if target != nil && !errors.Is(err, target) {
		tb.Errorf("%s: error %v, want %v in its chain", operation, err, target)
	}
}

// mustSet stores an item or fails the test.
func mustSet(tb testing.TB, backend redisBackend, key string, value any, expiration time.Duration) {
	tb.Helper()

	must(tb, backend.Set(tb.Context(), newItem(key, value, expiration)), "Set of "+key)
}

// mustSetAll stores the same value under every key.
func mustSetAll(tb testing.TB, backend redisBackend, keys []string, value any, expiration time.Duration) {
	tb.Helper()

	for _, key := range keys {
		mustSet(tb, backend, key, value, expiration)
	}
}

// mustGet returns the stored item or fails the test.
func mustGet(tb testing.TB, backend redisBackend, key string) *cache.Item {
	tb.Helper()

	item, found, err := backend.GetE(tb.Context(), key)
	must(tb, err, "GetE of "+key)

	if !found {
		tb.Fatalf("GetE of %s: not found", key)
	}

	return item
}

// mustList returns the keys of the listed items.
func mustList(tb testing.TB, backend redisBackend, filters ...IFilter) []string {
	tb.Helper()

	items, err := backend.List(tb.Context(), filters...)
	must(tb, err, "List")

	keys := make([]string, 0, len(items))
	for _, item := range items {
		keys = append(keys, item.Key)
	}

	return keys
}

// mustCount returns the number of items or fails the test.
func mustCount(tb testing.TB, backend redisBackend) int {
	tb.Helper()

	count, err := backend.CountE(tb.Context())
	must(tb, err, "CountE")

	return count
}

// assertValue fails the test unless key holds exactly want.
func assertValue(tb testing.TB, backend redisBackend, key string, want any) {
	tb.Helper()

	got := mustGet(tb, backend, key).Value
	if !sameTypeAndValue(got, want) {
		tb.Errorf("%s holds %T %v, want %T %v", key, got, got, want, want)
	}
}

// assertMiss fails the test unless key is absent, and its absence is not
// an error.
func assertMiss(tb testing.TB, backend redisBackend, key string) {
	tb.Helper()

	item, found, err := backend.GetE(tb.Context(), key)
	if err != nil || found || item != nil {
		tb.Errorf("GetE of %s = (%v, %v, %v), want a clean miss", key, item, found, err)
	}

	item, found = backend.Get(tb.Context(), key)
	if found || item != nil {
		tb.Errorf("Get of %s = (%v, %v), want a miss", key, item, found)
	}
}

// assertCount fails the test unless the cache holds want items, by both
// ways of counting.
func assertCount(tb testing.TB, backend redisBackend, want int) {
	tb.Helper()

	got := mustCount(tb, backend)
	if got != want {
		tb.Errorf("CountE = %d, want %d", got, want)
	}

	got = backend.Count(tb.Context())
	if got != want {
		tb.Errorf("Count = %d, want %d", got, want)
	}
}

// assertKeys fails the test unless List returns exactly the wanted keys,
// in that order.
func assertKeys(tb testing.TB, backend redisBackend, want []string, filters ...IFilter) {
	tb.Helper()

	got := mustList(tb, backend, filters...)
	if !slices.Equal(got, want) {
		tb.Errorf("List returned %d keys %.200q, want %d keys %.200q", len(got), got, len(want), want)
	}
}
