package backend

import (
	"math"
	"sync"
	"testing"
	"time"
)

// TestVersionClock_NextIsStrictlyIncreasing checks one clock never
// issues the same version twice, even faster than its wall-clock tick.
func TestVersionClock_NextIsStrictlyIncreasing(t *testing.T) {
	t.Parallel()

	var clock versionClock

	prev := clock.next()
	for range 10000 {
		cur := clock.next()
		if cur <= prev {
			t.Fatalf("next went from %d to %d", prev, cur)
		}

		prev = cur
	}
}

// TestVersionClock_StartsAtWallTime checks a fresh clock — a node that
// just restarted — issues versions above anything it could have issued
// before the restart, which a counter starting at 1 does not.
func TestVersionClock_StartsAtWallTime(t *testing.T) {
	t.Parallel()

	before := wallMicros()

	var clock versionClock

	first := clock.next()
	if first < before {
		t.Fatalf("fresh clock issued %d, below wall time %d", first, before)
	}

	// Well under 2^53, so versions survive JSON numbers decoded as float64.
	const jsonSafe = uint64(1) << 53

	if first >= jsonSafe {
		t.Fatalf("version %d does not fit a float64 exactly", first)
	}
}

// TestVersionClock_ObserveOrdersLocalWritesAfterRemoteOnes checks the
// Lamport property: after seeing a version from another node — even one
// ahead of the local wall clock — the next local version is above it.
func TestVersionClock_ObserveOrdersLocalWritesAfterRemoteOnes(t *testing.T) {
	t.Parallel()

	var clock versionClock

	ahead := wallMicros() + uint64(time.Hour/time.Microsecond)

	clock.observe(ahead)

	if got := clock.next(); got <= ahead {
		t.Fatalf("next after observing %d returned %d", ahead, got)
	}

	// Observing something older never moves the clock back.
	current := clock.next()

	clock.observe(1)

	if got := clock.next(); got <= current {
		t.Fatalf("observing an old version moved the clock back: %d then %d", current, got)
	}
}

// TestVersionClock_SaturatesInsteadOfWrapping checks a poisoned maximum
// version cannot wrap the clock around to small values.
func TestVersionClock_SaturatesInsteadOfWrapping(t *testing.T) {
	t.Parallel()

	var clock versionClock

	clock.observe(math.MaxUint64)

	if got := clock.next(); got != math.MaxUint64 {
		t.Fatalf("saturated clock returned %d, want it pinned at the maximum", got)
	}
}

// TestVersionClock_ConcurrentNextIsUnique checks concurrent callers
// never receive the same version.
func TestVersionClock_ConcurrentNextIsUnique(t *testing.T) {
	t.Parallel()

	const (
		workers = 8
		perWork = 5000
	)

	var (
		clock versionClock
		wg    sync.WaitGroup
		mu    sync.Mutex
	)

	seen := make(map[uint64]struct{}, workers*perWork)

	for range workers {
		wg.Go(func() {
			local := make([]uint64, 0, perWork)
			for range perWork {
				local = append(local, clock.next())
			}

			mu.Lock()

			for _, v := range local {
				seen[v] = struct{}{}
			}

			mu.Unlock()
		})
	}

	wg.Wait()

	if len(seen) != workers*perWork {
		t.Fatalf("got %d distinct versions from %d calls", len(seen), workers*perWork)
	}
}

// TestWriteStamp_Supersedes pins the total order replicas converge on.
func TestWriteStamp_Supersedes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		a, b writeStamp
		want bool
	}{
		{
			name: "higher version wins",
			a:    writeStamp{version: 2, origin: "z"}, b: writeStamp{version: 1, origin: "a"}, want: true,
		},
		{
			name: "lower version loses",
			a:    writeStamp{version: 1, origin: "a"}, b: writeStamp{version: 2, origin: "z"}, want: false,
		},
		{
			name: "equal version, lower origin wins",
			a:    writeStamp{version: 5, origin: "a"}, b: writeStamp{version: 5, origin: "b"}, want: true,
		},
		{
			name: "equal version, higher origin loses",
			a:    writeStamp{version: 5, origin: "b"}, b: writeStamp{version: 5, origin: "a"}, want: false,
		},
		{
			name: "the same write does not supersede itself",
			a:    writeStamp{version: 5, origin: "a"}, b: writeStamp{version: 5, origin: "a"}, want: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			if got := tc.a.supersedes(tc.b); got != tc.want {
				t.Errorf("%+v supersedes %+v: got %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}
