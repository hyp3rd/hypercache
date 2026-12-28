package stats

import (
	"reflect"
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// bitsPerByte turns a size in bytes into a size in bits.
const bitsPerByte = 8

// TestCellsAndStripesFillACacheLine pins the padding: a cell or a stripe that
// is not exactly cellSize bytes shares a cache line with the one next to it, and
// recorders on different processors start slowing each other down.
func TestCellsAndStripesFillACacheLine(t *testing.T) {
	t.Parallel()

	assert.Equal(t, uintptr(cellSize), reflect.TypeFor[cell]().Size())
	assert.Equal(t, uintptr(cellSize), reflect.TypeFor[windowStripe]().Size())

	if strconv.IntSize != wordSize*bitsPerByte {
		t.Skip("the layouts below hold pointers and slices, whose size the padding assumes to be that of a 64-bit platform")
	}

	// The base cell, the pointer to the other cells and the latest value of
	// a statistic each have a line of their own.
	assert.Equal(t, uintptr(3*cellSize), reflect.TypeFor[cells]().Size())

	// A distribution keeps the fields that never change in one line and the
	// turn, which every recorder writes, in the next.
	layout := reflect.TypeFor[distribution]()

	turn, ok := layout.FieldByName("turn")
	require.True(t, ok)
	assert.Equal(t, uintptr(cellSize), turn.Offset)
	assert.Equal(t, uintptr(2*cellSize), layout.Size())
}

func TestHintPool_SlotsFollowTheProcessors(t *testing.T) {
	t.Parallel()

	hints := newHintPool()

	require.Positive(t, hints.slots)
	require.LessOrEqual(t, hints.slots, int64(maxCells))
	assert.Zero(t, hints.slots&(hints.slots-1), "the number of slots is a power of two")

	// Hints that are not given back are handed out slot after slot: asking
	// for twice as many as there are slots uses every slot exactly twice.
	taken := make(map[int64]int)

	for range 2 * hints.slots {
		own := hints.get()

		require.GreaterOrEqual(t, own.slot, int64(0))
		require.Less(t, own.slot, hints.slots)

		taken[own.slot]++
	}

	require.Len(t, taken, int(hints.slots))

	for slot, times := range taken {
		assert.Equal(t, 2, times, "slot %d", slot)
	}
}

func TestHintPool_ReturnsAHintThatWasGivenBack(t *testing.T) {
	t.Parallel()

	hints := newHintPool()

	// A hint that comes back from the pool keeps its slot; one that does not
	// is replaced by a new hint, whose slot is valid too. Both are fine: the
	// pool may drop what it is given at any time.
	for range 100 {
		own := hints.get()

		require.Less(t, own.slot, hints.slots)

		hints.put(own)
	}
}

func TestCells_BaseCellServesASingleRecorder(t *testing.T) {
	t.Parallel()

	var (
		counter cells
		hints   = newHintPool()
	)

	for _, value := range []int64{4, -1, 9} {
		counter.add(value, hints)
	}

	seen, _ := counter.snapshot()

	assert.Equal(t, int64(3), seen.count)
	assert.Equal(t, int64(12), seen.sum.clamped())
	assert.Equal(t, int64(-1), seen.smallest)
	assert.Equal(t, int64(9), seen.largest)
	assert.Nil(t, counter.side.Load(), "a statistic that is never contended does not spread")
}

func TestCells_BusyBaseCellIsNotWaitedFor(t *testing.T) {
	t.Parallel()

	var counter cells

	counter.base.mu.Lock()

	recorded := counter.recordInBase(5, true)

	counter.base.mu.Unlock()

	require.False(t, recorded, "a recorder that finds the base cell busy must not record there")

	seen, latest := counter.snapshot()

	assert.Zero(t, seen.count)
	assert.Zero(t, latest)

	require.True(t, counter.recordInBase(5, true))

	seen, latest = counter.snapshot()

	assert.Equal(t, int64(1), seen.count)
	assert.Equal(t, int64(5), latest)
}

func TestCells_SpreadKeepsEveryObservation(t *testing.T) {
	t.Parallel()

	const (
		before      = 10
		recorders   = 12
		perRecorder = 5_000
	)

	var (
		gauge cells
		hints = newHintPool()
	)

	for range before {
		gauge.set(7, hints)
	}

	side := gauge.spread(hints.slots)

	require.NotNil(t, side)
	require.Len(t, *side, int(hints.slots))
	assert.Same(t, side, gauge.spread(hints.slots), "spreading twice keeps the cells of the first time")

	var recording sync.WaitGroup

	for range recorders {
		recording.Go(func() {
			for range perRecorder {
				gauge.set(3, hints)
			}
		})
	}

	recording.Wait()

	seen, latest := gauge.snapshot()

	assert.Equal(t, int64(before+recorders*perRecorder), seen.count)
	assert.Equal(t, int64(before*7+recorders*perRecorder*3), seen.sum.clamped())
	assert.Equal(t, int64(3), seen.smallest)
	assert.Equal(t, int64(7), seen.largest)
	assert.Equal(t, int64(3), latest)

	// Once spread, a statistic leaves its base cell alone: that cell still
	// holds what it held when the statistic spread, and nothing more.
	gauge.base.mu.Lock()

	inBase := gauge.base.seen.count

	gauge.base.mu.Unlock()

	assert.Equal(t, int64(before), inBase)
}
