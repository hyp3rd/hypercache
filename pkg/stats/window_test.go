package stats

import (
	"fmt"
	"math"
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWindowStripes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		capacity  int
		wantCount int
		wantMask  uint64
		wantShift uint64
	}{
		{capacity: 4096, wantCount: 16, wantMask: 15, wantShift: 4},
		{capacity: 48, wantCount: 16, wantMask: 15, wantShift: 4},
		{capacity: 16, wantCount: 16, wantMask: 15, wantShift: 4},
		{capacity: 24, wantCount: 8, wantMask: 7, wantShift: 3},
		{capacity: 8, wantCount: 8, wantMask: 7, wantShift: 3},
		{capacity: 100, wantCount: 4, wantMask: 3, wantShift: 2},
		{capacity: 6, wantCount: 2, wantMask: 1, wantShift: 1},
		{capacity: 7, wantCount: 1, wantMask: 0, wantShift: 0},
		{capacity: 1, wantCount: 1, wantMask: 0, wantShift: 0},
	}

	for _, tc := range tests {
		layout := windowStripes(tc.capacity)

		assert.Equal(t, tc.wantCount, layout.count, "capacity %d", tc.capacity)
		assert.Equal(t, tc.wantMask, layout.mask, "capacity %d", tc.capacity)
		assert.Equal(t, tc.wantShift, layout.shift, "capacity %d", tc.capacity)

		// The stripes share the capacity equally and leave nothing over, and
		// every slot has a mark of its own.
		window := newDistribution(tc.capacity)
		stripes := uint64(len(window.stripes))

		assert.Len(t, window.stripes, tc.wantCount, "capacity %d", tc.capacity)
		assert.Len(t, window.samples, tc.capacity, "capacity %d", tc.capacity)
		assert.Equal(t, window.capacity, window.share*stripes, "capacity %d", tc.capacity)
		assert.GreaterOrEqual(t, window.words*wordBits, window.share, "capacity %d", tc.capacity)
		assert.Equal(t, window.words*stripes, uint64(len(window.stored)), "capacity %d", tc.capacity)
	}
}

// TestDistribution_EveryTurnHasItsOwnSlot stores one full window of turns
// into windows of several shapes and checks that no two turns were given the
// same slot: the window then holds exactly those turns.
func TestDistribution_EveryTurnHasItsOwnSlot(t *testing.T) {
	t.Parallel()

	// Start well past the first round, at a turn that is no multiple of
	// anything in particular.
	const first = 1_000_003

	for _, capacity := range []int{1, 6, 7, 16, 100, 130, 4096} {
		window := newDistribution(capacity)
		turns := turnsFrom(first, capacity)
		last := turns[len(turns)-1]

		storeTurns(window, turns...)

		view := window.view(true)

		assert.Equal(t, samplesOfTurns(first, last), sortedSamples(view), "capacity %d", capacity)
		assert.Equal(t, sampleOfTurn(last), view.latest, "capacity %d", capacity)
	}
}

func TestDistribution_EmptyView(t *testing.T) {
	t.Parallel()

	window := newDistribution(64)

	for _, withSamples := range []bool{false, true} {
		view := window.view(withSamples)

		assert.Zero(t, view.seen.count)
		assert.Empty(t, view.samples)
		assert.Zero(t, view.latest)
	}
}

func TestDistribution_ViewWithoutSamples(t *testing.T) {
	t.Parallel()

	window := newDistribution(64)

	for value := int64(1); value <= 100; value++ {
		window.observe(value)
	}

	view := window.view(false)

	assert.Nil(t, view.samples, "the samples are only copied when asked for")
	assert.Equal(t, int64(100), view.seen.count)
	assert.Equal(t, int64(5050), view.seen.sum.clamped())
	assert.Equal(t, int64(1), view.seen.smallest)
	assert.Equal(t, int64(100), view.seen.largest)
	assert.Equal(t, int64(100), view.latest)
}

// TestDistribution_LatestIgnoresASampleInFlight covers a view taken while a
// recorder has been handed a stripe and has not stored its sample yet. The
// most recent sample is then the last one that was stored.
func TestDistribution_LatestIgnoresASampleInFlight(t *testing.T) {
	t.Parallel()

	t.Run("in flight to a stripe that holds samples", func(t *testing.T) {
		t.Parallel()

		window := newDistribution(64)

		for value := int64(1); value <= 40; value++ {
			window.observe(value)
		}

		// A recorder that has taken its turn but done nothing else yet.
		window.turn.Add(1)

		view := window.view(true)

		assert.Equal(t, int64(40), view.latest, "the stripe whose turn it is holds older samples; the latest is elsewhere")
		assert.Equal(t, int64(40), view.seen.count)
		assert.Len(t, view.samples, 40)
	})

	t.Run("in flight to a stripe that holds none", func(t *testing.T) {
		t.Parallel()

		window := newDistribution(64)

		window.observe(11)
		window.observe(22)
		window.turn.Add(1)

		view := window.view(true)

		assert.Equal(t, int64(22), view.latest)
		assert.Equal(t, int64(2), view.seen.count)
	})

	t.Run("first sample in flight", func(t *testing.T) {
		t.Parallel()

		window := newDistribution(64)
		window.turn.Add(1)

		view := window.view(true)

		assert.Zero(t, view.seen.count)
		assert.Zero(t, view.latest)
	})
}

// TestDistribution_ConcurrentRecordersFillTheWindowExactly records, from many
// goroutines, exactly as many samples as the window holds, while a reader
// takes views. The window must end up holding every sample, and no view may
// hold a value that was never recorded.
func TestDistribution_ConcurrentRecordersFillTheWindowExactly(t *testing.T) {
	t.Parallel()

	const (
		recorders   = 8
		perRecorder = 512
		capacity    = recorders * perRecorder
	)

	window := newDistribution(capacity)

	watching := startWatching(func() string { return strayInView(window.view(true), capacity) })

	var recording sync.WaitGroup

	for recorder := range recorders {
		recording.Go(func() {
			for i := range perRecorder {
				window.observe(int64(recorder*perRecorder + i + 1))
			}
		})
	}

	recording.Wait()

	require.Empty(t, watching.stop(), "inconsistent view of the window")

	view := window.view(true)

	require.Len(t, view.samples, capacity)

	slices.Sort(view.samples)

	if !slices.Equal(view.samples, sequence(1, capacity)) {
		t.Fatal("the window does not hold exactly the recorded samples")
	}
}

// strayInView describes what is wrong with a view of a window that only ever
// took the samples 1..largest, or returns the empty string.
func strayInView(view windowView, largest int64) string {
	if int64(len(view.samples)) != view.seen.count {
		return fmt.Sprintf("%d samples for a count of %d", len(view.samples), view.seen.count)
	}

	for _, sample := range view.samples {
		if sample < 1 || sample > largest {
			return fmt.Sprintf("sample %d was never recorded", sample)
		}
	}

	return ""
}

// storeTurns stores one sample per turn, in the order given, the way
// recorders do when they reach the window in another order than the one in
// which they took their turns. The sample of turn t is 1000+t.
func storeTurns(window *distribution, turns ...uint64) {
	for _, turn := range turns {
		window.store(turn, sampleOfTurn(turn))
	}

	// The window hands turns out itself; it has to know about these.
	for _, turn := range turns {
		for window.turn.Load() <= turn {
			window.turn.Add(1)
		}
	}
}

// sampleOfTurn is the sample the tests record for a turn.
func sampleOfTurn(turn uint64) int64 {
	const offset = 1000

	return offset + int64(turn&math.MaxInt32)
}

// samplesOfTurns returns, in ascending order, the samples of the turns from
// first to last inclusive.
func samplesOfTurns(first, last uint64) []int64 {
	samples := make([]int64, 0, last-first+1)
	for turn := first; turn <= last; turn++ {
		samples = append(samples, sampleOfTurn(turn))
	}

	return samples
}

// turnsBetween returns the turns from first to last inclusive.
func turnsBetween(first, last uint64) []uint64 {
	turns := make([]uint64, 0, last-first+1)
	for turn := first; turn <= last; turn++ {
		turns = append(turns, turn)
	}

	return turns
}

// turnsFrom returns count consecutive turns, beginning with first.
func turnsFrom(first uint64, count int) []uint64 {
	turns := make([]uint64, 0, count)

	turn := first
	for range count {
		turns = append(turns, turn)
		turn++
	}

	return turns
}

// heldUp returns the turns from 0 to last in the order in which they arrive
// when the recorder of one of them is held up until all the others have
// stored their samples.
func heldUp(last, late uint64) []uint64 {
	turns := make([]uint64, 0, last+1)

	for turn := range last + 1 {
		if turn != late {
			turns = append(turns, turn)
		}
	}

	return append(turns, late)
}

// sortedSamples returns the samples of a view in ascending order.
func sortedSamples(view windowView) []int64 {
	slices.Sort(view.samples)

	return view.samples
}

// TestDistribution_LateRecorder covers a recorder that takes its turn and is
// then held up while others record. Whenever it arrives, the window has to
// hold the samples of the most recent turns, and the latest sample has to be
// the one of the highest turn.
func TestDistribution_LateRecorder(t *testing.T) {
	t.Parallel()

	for _, tc := range lateRecorderCases() {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			window := newDistribution(tc.capacity)

			storeTurns(window, tc.arrivals...)

			view := window.view(true)

			assert.Len(t, tc.arrivals, int(view.seen.count), "every sample counts, the late one included")
			assert.Equal(t, sampleOfTurn(tc.newest), view.latest)
			assert.Equal(t, samplesOfTurns(tc.oldest, tc.newest), sortedSamples(view))
		})
	}
}

// lateRecorderCase is one order of arrival and the window it has to leave.
type lateRecorderCase struct {
	name     string
	capacity int
	// arrivals are the turns in the order their samples are stored; the
	// window is expected to hold the turns from oldest to newest.
	arrivals []uint64
	oldest   uint64
	newest   uint64
}

func lateRecorderCases() []lateRecorderCase {
	return []lateRecorderCase{
		{
			// Turn 0 is taken first and stored last, after sixteen others:
			// its place in the window has gone to turn 16 by then.
			name:     "one sample per stripe, a full window late",
			capacity: 16,
			arrivals: heldUp(16, 0),
			oldest:   1,
			newest:   16,
		},
		{
			name:     "two samples per stripe, a full window late",
			capacity: 32,
			arrivals: heldUp(32, 0),
			oldest:   1,
			newest:   32,
		},
		{
			// Seventeen turns in a window of thirty-two: all of them belong,
			// whatever the order they arrive in.
			name:     "late, but still inside the window",
			capacity: 32,
			arrivals: heldUp(16, 0),
			oldest:   0,
			newest:   16,
		},
		{
			name:     "late in a window that has turned over many times",
			capacity: 64,
			arrivals: heldUp(500, 200),
			oldest:   437,
			newest:   500,
		},
		{
			// Turn 484 shares a stripe with turn 500 and arrives after it.
			// Both belong to the window.
			name:     "a turn late by one round of the stripes",
			capacity: 64,
			arrivals: heldUp(500, 484),
			oldest:   437,
			newest:   500,
		},
		{
			name:     "a window that no power of two divides",
			capacity: 7,
			arrivals: heldUp(30, 20),
			oldest:   24,
			newest:   30,
		},
	}
}

// TestDistribution_TurnInFlightLeavesNoGap covers a view taken in the first
// round of a window while an early turn has not stored its sample yet. The
// view holds the samples that were stored and nothing in the place of the
// one that was not.
func TestDistribution_TurnInFlightLeavesNoGap(t *testing.T) {
	t.Parallel()

	window := newDistribution(64)

	// Turn 0 is still on its way; the turns after it have arrived.
	storeTurns(window, turnsBetween(1, 40)...)

	view := window.view(true)

	assert.Equal(t, int64(40), view.seen.count)
	assert.Equal(t, sampleOfTurn(40), view.latest)
	assert.Equal(t, samplesOfTurns(1, 40), sortedSamples(view))

	storeTurns(window, 0)

	view = window.view(true)

	assert.Equal(t, sampleOfTurn(40), view.latest)
	assert.Equal(t, samplesOfTurns(0, 40), sortedSamples(view))
}

// TestDistribution_ViewIsOneMoment records the numbers 1, 2, 3, ... from one
// goroutine while views are taken. A view of one moment holds every number up
// to the last one it has: a view that has a number without all the ones
// recorded before it is put together from several moments.
func TestDistribution_ViewIsOneMoment(t *testing.T) {
	t.Parallel()

	const samples = 1 << 16

	window := newDistribution(samples)

	watching := startWatching(func() string {
		view := window.view(false)

		count := view.seen.count
		if count == 0 {
			return ""
		}

		if view.seen.largest != count || view.seen.sum.clamped() != count*(count+1)/2 || view.latest != count {
			return fmt.Sprintf(
				"count=%d largest=%d latest=%d sum=%d", count, view.seen.largest, view.latest, view.seen.sum.clamped(),
			)
		}

		return ""
	})

	for value := int64(1); value <= samples; value++ {
		window.observe(value)
	}

	require.Empty(t, watching.stop(), "a view mixed several moments of the window")
}
