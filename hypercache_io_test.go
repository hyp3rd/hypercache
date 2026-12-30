package hypercache

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	"github.com/hyp3rd/hypercache/pkg/backend"
)

// payload returns a string value of the given size in bytes.
func payload(size int) string {
	return strings.Repeat("x", size)
}

// limit sets the maximum cache size of a test cache.
func limit(bytes int64) Option[backend.InMemory] {
	return WithMaxCacheSize[backend.InMemory](bytes)
}

// ring is a value that points back at itself.
type ring struct {
	Name string
	Next *ring
}

// TestAllocation_OverwriteCountsTheDifference replaces one value again
// and again. The cache holds a single item throughout, so its
// allocation is the size of that item and the cache never fills up.
func TestAllocation_OverwriteCountsTheDifference(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 100, limit(1000))
	ctx := t.Context()

	for i := range 500 {
		require.NoError(t, hyperCache.Set(ctx, "same-key", payload(100), 0), "overwrite %d", i)
	}

	require.Equal(t, int64(100), hyperCache.Allocation())

	require.NoError(t, hyperCache.Set(ctx, "same-key", payload(40), 0))
	require.Equal(t, int64(40), hyperCache.Allocation(), "a smaller value gives bytes back")

	require.NoError(t, hyperCache.Set(ctx, "same-key", payload(700), 0))
	require.Equal(t, int64(700), hyperCache.Allocation(), "a larger value takes the difference")

	_, err := hyperCache.GetOrSet(ctx, "same-key", payload(900), 0)
	require.NoError(t, err)
	require.Equal(t, int64(700), hyperCache.Allocation(), "GetOrSet of a stored key writes nothing")
}

// TestAllocation_RejectedWriteAddsNothing checks every way a write can
// fail. None of them may leave bytes behind or change what is stored.
func TestAllocation_RejectedWriteAddsNothing(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 100, limit(1000))
	ctx := t.Context()

	for range 20 {
		require.ErrorIs(t, hyperCache.Set(ctx, "", payload(100), 0), sentinel.ErrInvalidKey)
		require.ErrorIs(t, hyperCache.Set(ctx, "negative", payload(100), -time.Second), sentinel.ErrInvalidExpiration)
		require.ErrorIs(t, hyperCache.Set(ctx, "nil", nil, 0), sentinel.ErrNilValue)
	}

	require.Zero(t, hyperCache.Allocation(), "writes that were rejected for their arguments")
	require.Zero(t, hyperCache.Count(ctx))

	for i := range 10 {
		require.NoError(t, hyperCache.Set(ctx, numbered(i), payload(100), 0))
	}

	require.Equal(t, int64(1000), hyperCache.Allocation())

	// The cache is full to the byte.
	require.ErrorIs(t, hyperCache.Set(ctx, "one-more", payload(1), 0), sentinel.ErrCacheFull)
	require.ErrorIs(t, hyperCache.Set(ctx, numbered(0), payload(101), 0), sentinel.ErrCacheFull)

	_, err := hyperCache.GetOrSet(ctx, "one-more", payload(1), 0)
	require.ErrorIs(t, err, sentinel.ErrCacheFull)

	require.Equal(t, int64(1000), hyperCache.Allocation(), "writes that were rejected for their size")
	require.Equal(t, 10, hyperCache.Count(ctx))

	value, ok := hyperCache.Get(ctx, numbered(0))
	require.True(t, ok)
	require.Equal(t, payload(100), value, "a rejected overwrite must leave the stored value alone")

	_, ok = hyperCache.Get(ctx, "one-more")
	require.False(t, ok, "a rejected write must not be readable")

	// A write that does not make the cache grow fits into a full cache.
	require.NoError(t, hyperCache.Set(ctx, numbered(0), payload(100), 0))
	require.NoError(t, hyperCache.Set(ctx, numbered(1), payload(60), 0))
	require.NoError(t, hyperCache.Set(ctx, "one-more", payload(40), 0))
	require.Equal(t, int64(1000), hyperCache.Allocation())

	requireAllocationMatchesStore(t, hyperCache)
	requireTrackerMatchesStore(t, hyperCache)
}

// TestAllocation_FollowsEveryRemoval checks that the bytes of an item
// are given back whichever way the item leaves the cache.
func TestAllocation_FollowsEveryRemoval(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 10, inline(), oneShard(), limit(1<<20))
	ctx := t.Context()

	for i := range 10 {
		require.NoError(t, hyperCache.Set(ctx, numbered(i), payload(100), 0))
	}

	require.Equal(t, int64(1000), hyperCache.Allocation())

	require.NoError(t, hyperCache.Remove(ctx, numbered(0), numbered(0), "never-written"))
	require.Equal(t, int64(900), hyperCache.Allocation(), "removed once, counted once")

	// Two writes into nine items with room for ten: one eviction.
	require.NoError(t, hyperCache.Set(ctx, "new-1", payload(30), 0))
	require.NoError(t, hyperCache.Set(ctx, "new-2", payload(30), 0))
	require.Equal(t, int64(860), hyperCache.Allocation(), "an evicted item gives its bytes back")

	require.NoError(t, hyperCache.Set(ctx, "new-1", payload(10), time.Nanosecond))
	requireExpires(t, hyperCache, "new-1")
	require.Equal(t, int64(830), hyperCache.Allocation(), "an item that expired and was read gives its bytes back")

	require.NoError(t, hyperCache.Set(ctx, "new-2", payload(30), time.Nanosecond))
	letExpire()

	expired, err := hyperCache.removeExpired(ctx)
	require.NoError(t, err)
	require.Equal(t, int64(1), expired)
	require.Equal(t, int64(800), hyperCache.Allocation(), "an item removed by the expiration pass gives its bytes back")

	hyperCache.SetCapacity(ctx, 3)
	require.Equal(t, int64(300), hyperCache.Allocation(), "items evicted by a smaller capacity give their bytes back")

	requireAllocationMatchesStore(t, hyperCache)

	require.NoError(t, hyperCache.Clear(ctx))
	require.Zero(t, hyperCache.Allocation())
}

// resizeKeys replaces, removes and re-adds keys of a small set with
// values of changing size, clears the cache now and then, and reports
// whether it ever saw a negative allocation.
func resizeKeys(ctx context.Context, hyperCache *HyperCache[backend.InMemory], worker, rounds, universe int) bool {
	negative := false

	for round := range rounds {
		key := numbered((worker + round) % universe)

		switch round % 5 {
		case 2:
			// Several workers remove the same key at once.
			_ = hyperCache.Remove(ctx, key, numbered((worker+round+1)%universe))
		case 3:
			_, _ = hyperCache.GetOrSet(ctx, key, payload(10), time.Hour)
		case 4:
			if round%500 == 4 {
				_ = hyperCache.Clear(ctx)
			}

		default:
			_ = hyperCache.Set(ctx, key, payload(100+round%50), 0)
		}

		negative = negative || hyperCache.Allocation() < 0
	}

	return negative
}

// TestAllocation_StaysExactUnderConcurrentWriters lets writers replace,
// remove and re-add the same keys while the cache is cleared now and
// then. Whatever the interleaving, the allocation ends up equal to the
// sizes of the items that are stored, and never goes below zero.
func TestAllocation_StaysExactUnderConcurrentWriters(t *testing.T) {
	t.Parallel()

	const (
		workers  = 8
		rounds   = 5000
		universe = 64
	)

	hyperCache := newTestCache(t, 0, limit(1<<40))
	ctx := t.Context()

	var (
		wg       sync.WaitGroup
		negative atomic.Bool
	)

	for worker := range workers {
		wg.Go(func() {
			if resizeKeys(ctx, hyperCache, worker, rounds, universe) {
				negative.Store(true)
			}
		})
	}

	wg.Wait()

	require.False(t, negative.Load(), "the allocation went below zero")
	requireAllocationMatchesStore(t, hyperCache)

	require.NoError(t, hyperCache.Remove(ctx, storedKeys(t, hyperCache)...))
	require.Zero(t, hyperCache.Allocation(), "an empty cache accounts for no bytes")
}

// TestAllocation_OnlyWithAMaximum checks that values are sized when a
// maximum cache size asks for it and not otherwise: sizing a value means
// encoding it, and a value that cannot be encoded is still a perfectly
// good value to cache.
func TestAllocation_OnlyWithAMaximum(t *testing.T) {
	t.Parallel()

	looped := &ring{Name: "a"}

	looped.Next = looped

	values := map[string]any{
		"struct": struct{ Name string }{Name: "value"},
		"ring":   looped,
		"func":   func() {},
	}

	unlimited := newTestCache(t, 10)
	ctx := t.Context()

	for key, value := range values {
		require.NoError(t, unlimited.Set(ctx, key, value, 0), "a cache without a maximum size takes any value: %s", key)

		item, ok := unlimited.GetWithInfo(ctx, key)
		require.True(t, ok)
		require.Zero(t, item.Size, "no size is computed without a maximum: %s", key)
	}

	require.Zero(t, unlimited.Allocation())

	limited := newTestCache(t, 10, limit(1<<20))

	require.NoError(t, limited.Set(ctx, "struct", values["struct"], 0))
	require.Positive(t, limited.Allocation())

	item, ok := limited.GetWithInfo(ctx, "struct")
	require.True(t, ok)
	require.Equal(t, limited.Allocation(), item.Size)

	// A value that refers to itself cannot be sized: encoding it would
	// never end. The write is refused with an error.
	require.ErrorIs(t, limited.Set(ctx, "ring", looped, 0), sentinel.ErrInvalidSize)

	_, err := limited.GetOrSet(ctx, "ring", looped, 0)
	require.ErrorIs(t, err, sentinel.ErrInvalidSize)

	requireAllocationMatchesStore(t, limited)
	requireTrackerMatchesStore(t, limited)
}

// TestAllocation_MaximumCanChangeWhileInUse turns the maximum cache size
// on and off on a cache that holds items. The allocation keeps matching
// the sizes recorded on the stored items throughout.
func TestAllocation_MaximumCanChangeWhileInUse(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 0)
	ctx := t.Context()

	require.NoError(t, hyperCache.Set(ctx, "before", payload(100), 0))
	require.Zero(t, hyperCache.Allocation())

	ApplyHyperCacheOptions(hyperCache, limit(250))

	require.NoError(t, hyperCache.Set(ctx, "during", payload(100), 0))
	require.NoError(t, hyperCache.Set(ctx, "before", payload(100), 0))
	require.Equal(t, int64(200), hyperCache.Allocation())
	require.ErrorIs(t, hyperCache.Set(ctx, "too-much", payload(100), 0), sentinel.ErrCacheFull)

	ApplyHyperCacheOptions(hyperCache, limit(0))

	require.NoError(t, hyperCache.Set(ctx, "too-much", payload(100), 0), "without a maximum nothing is refused")
	require.NoError(t, hyperCache.Set(ctx, "during", payload(100), 0))
	require.Equal(t, int64(100), hyperCache.Allocation(), "replacing a sized item with an unsized one gives its bytes back")

	requireAllocationMatchesStore(t, hyperCache)
}

// TestGetOrSet_ConcurrentCallersAgree lets many goroutines call GetOrSet
// for the same missing key, each with a value of its own. Exactly one of
// them stores its value, and every caller gets that value back.
func TestGetOrSet_ConcurrentCallersAgree(t *testing.T) {
	t.Parallel()

	const (
		callers = 16
		rounds  = 200
	)

	hyperCache := newTestCache(t, 0)
	ctx := t.Context()

	for round := range rounds {
		key := numbered(round)

		var (
			wg    sync.WaitGroup
			start = make(chan struct{})
			got   [callers]any
		)

		for caller := range callers {
			wg.Go(func() {
				<-start

				value, err := hyperCache.GetOrSet(ctx, key, caller, 0)
				if err == nil {
					got[caller] = value
				}
			})
		}

		close(start)
		wg.Wait()

		stored, ok := hyperCache.Get(ctx, key)
		require.True(t, ok)

		for caller, value := range got {
			require.Equal(t, stored, value, "round %d: caller %d got a value that is not the stored one", round, caller)
		}
	}

	require.Equal(t, rounds, hyperCache.Count(ctx))
}

// TestGetOrSet_ReplacesAnExpiredItem checks that an expired item counts
// as missing: GetOrSet stores the offered value and returns it. That
// holds after Stop as well, when no background pass removes expired
// items any more.
func TestGetOrSet_ReplacesAnExpiredItem(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 10, limit(1<<20))
	ctx := t.Context()

	value, err := hyperCache.GetOrSet(ctx, "key", "first", time.Nanosecond)
	require.NoError(t, err)
	require.Equal(t, "first", value)

	require.NoError(t, hyperCache.Stop(ctx))
	letExpire()

	value, err = hyperCache.GetOrSet(ctx, "key", "second", 0)
	require.NoError(t, err, "an expired key must be replaced, not reported")
	require.Equal(t, "second", value)

	value, err = hyperCache.GetOrSet(ctx, "key", "third", 0)
	require.NoError(t, err)
	require.Equal(t, "second", value, "a live key is returned as it is")

	require.Equal(t, 1, hyperCache.Count(ctx))
	requireAllocationMatchesStore(t, hyperCache)
	requireTrackerMatchesStore(t, hyperCache)
}

// TestGet_RemovesAnExpiredItemItFinds reads an expired key. The read
// reports a miss and removes that one item on the spot; it does not set
// off a scan of the whole cache, however often the key is read.
func TestGet_RemovesAnExpiredItemItFinds(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 100, limit(1<<20))
	ctx := t.Context()

	setNumbered(t, hyperCache, 0, 50)
	require.NoError(t, hyperCache.Set(ctx, "short-lived", "value", time.Nanosecond))
	letExpire()

	for range 1000 {
		_, ok := hyperCache.Get(ctx, "short-lived")
		require.False(t, ok)
	}

	_, ok := hyperCache.GetWithInfo(ctx, "short-lived")
	require.False(t, ok)

	values, failed := hyperCache.GetMultiple(ctx, "short-lived", numbered(1))
	require.Equal(t, map[string]any{numbered(1): 1}, values)
	require.ErrorIs(t, failed["short-lived"], sentinel.ErrKeyNotFound)

	require.Equal(t, 50, hyperCache.Count(ctx), "the expired item must be gone, and only that one")
	require.Equal(t, int64(1), statSum(hyperCache, statItemExpiredCount))
	require.Zero(t, statCount(hyperCache, statExpirationLoopCount), "reading an expired key must not start an expiration pass")

	requireAllocationMatchesStore(t, hyperCache)
	requireTrackerMatchesStore(t, hyperCache)
}

// TestGet_DoesNotExtendTheTimeToLive reads an item more often than its
// time to live lasts. The time to live counts from the write, as Set
// documents and as the other backends do, so the item must be gone once
// it is up, however often it was read: reads used to push the deadline
// out, and an item in steady use never expired.
func TestGet_DoesNotExtendTheTimeToLive(t *testing.T) {
	t.Parallel()

	const ttl = 150 * time.Millisecond

	hyperCache := newTestCache(t, 10)
	ctx := t.Context()
	written := time.Now()

	require.NoError(t, hyperCache.Set(ctx, "key", "value", ttl))

	for time.Since(written) < 2*ttl {
		hyperCache.Get(ctx, "key")
		hyperCache.GetWithInfo(ctx, "key")
		hyperCache.GetMultiple(ctx, "key")

		time.Sleep(ttl / 15)
	}

	_, ok := hyperCache.Get(ctx, "key")
	require.False(t, ok, "an item that was read every %v outlived its time to live of %v", ttl/15, ttl)

	value, err := hyperCache.GetOrSet(ctx, "key", "second", 0)
	require.NoError(t, err)
	require.Equal(t, "second", value, "the expired item must have been replaced")
}

// TestGet_RecordsTheAccess checks what a hit does to the item: its
// access count goes up and its last access time moves forward. Neither
// changes when the item expires.
func TestGet_RecordsTheAccess(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 10)
	ctx := t.Context()

	require.NoError(t, hyperCache.Set(ctx, "key", "value", time.Hour))

	first, ok := hyperCache.GetWithInfo(ctx, "key")
	require.True(t, ok)
	require.Equal(t, "value", first.Value)
	require.Equal(t, uint32(1), first.AccessCount)

	value, ok := hyperCache.Get(ctx, "key")
	require.True(t, ok)
	require.Equal(t, "value", value)

	second, ok := hyperCache.GetWithInfo(ctx, "key")
	require.True(t, ok)
	require.Equal(t, uint32(3), second.AccessCount)
	require.False(t, second.LastAccess.Before(first.LastAccess))

	// The item handed out is a copy: changing it does not reach the cache.
	second.Value = "changed"

	value, ok = hyperCache.Get(ctx, "key")
	require.True(t, ok)
	require.Equal(t, "value", value)

	_, ok = hyperCache.Get(ctx, "absent")
	require.False(t, ok)
}

// TestRemove_WithCanceledContextRemovesNothing checks that a Remove
// which reports failure has left the cache as it was.
func TestRemove_WithCanceledContextRemovesNothing(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 0, limit(1<<20))

	setNumbered(t, hyperCache, 0, 200)

	before := hyperCache.Allocation()

	canceled, cancel := context.WithCancel(t.Context())
	cancel()

	for i := range 200 {
		require.ErrorIs(t, hyperCache.Remove(canceled, numbered(i)), sentinel.ErrTimeoutOrCanceled)
	}

	require.ErrorIs(t, hyperCache.Clear(canceled), sentinel.ErrTimeoutOrCanceled)

	require.Equal(t, 200, hyperCache.Count(t.Context()), "calls that reported failure must not have removed anything")
	require.Equal(t, before, hyperCache.Allocation())
}

// TestSet_ReusesItemsOfReplacedKeys checks that a cache at a steady size
// recycles the items of the keys it lets go, and that a recycled item
// carries nothing of its previous life.
func TestSet_ReusesItemsOfReplacedKeys(t *testing.T) {
	t.Parallel()

	hyperCache := newTestCache(t, 4, inline(), oneShard(), limit(1<<20))
	ctx := t.Context()

	for i := range 2000 {
		key := numbered(i)

		require.NoError(t, hyperCache.Set(ctx, key, payload(1+i%7), time.Duration(i%3)*time.Hour))

		// Reads in between raise the access count of the stored item.
		hyperCache.Get(ctx, key)
		hyperCache.Get(ctx, key)

		require.NoError(t, hyperCache.Set(ctx, key, strconv.Itoa(i), 0))

		item, ok := hyperCache.GetWithInfo(ctx, key)
		require.True(t, ok)
		require.Equal(t, key, item.Key)
		require.Equal(t, strconv.Itoa(i), item.Value)
		require.Equal(t, uint32(1), item.AccessCount, "a rewritten key starts counting accesses afresh")
		require.Zero(t, item.Expiration)
		require.Equal(t, int64(len(strconv.Itoa(i))), item.Size)
	}

	requireAllocationMatchesStore(t, hyperCache)
	requireTrackerMatchesStore(t, hyperCache)
}
