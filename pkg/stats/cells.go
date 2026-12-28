package stats

import (
	"runtime"
	"sync"
	"sync/atomic"
)

const (
	// cellSize is the size a cell is padded to. It is the size of the largest
	// cache line of the processors Go commonly runs on, so that two cells
	// never share a line and recorders on different processors do not slow
	// each other down.
	cellSize = 128
	// cellPayload is the size of the fields of a cell before the padding.
	cellPayload = 48
	// wordSize is the size of the fields of cells that get a cache line of
	// their own: one pointer, one integer.
	wordSize = 8
	// maxCells bounds the cells a statistic can spread over.
	maxCells = 64
)

// hint tells a recorder which cell to use. Recorders that run on the same
// processor tend to be handed the same hint, which keeps a cell with one
// processor.
type hint struct {
	slot int64
}

// hintPool hands hints to recorders.
//
// Go does not tell a goroutine which processor it runs on. A sync.Pool keeps
// its content per processor, so a hint taken from one and put back after use
// comes back to the goroutines of the same processor.
type hintPool struct {
	pool sync.Pool
	// issued counts the hints created, to give each a slot of its own until
	// the slots run out.
	issued atomic.Int64
	// slots is the number of cells the hints spread recorders over.
	slots int64
}

// newHintPool returns a pool with one slot per processor, rounded up to a
// power of two and bounded by maxCells.
func newHintPool() *hintPool {
	processors := int64(runtime.GOMAXPROCS(0))

	slots := int64(1)
	for slots < processors && slots < maxCells {
		slots *= 2
	}

	return &hintPool{slots: slots}
}

// get returns a hint for the calling goroutine. The caller gives it back
// with put once it has recorded.
func (p *hintPool) get() *hint {
	if pooled, ok := p.pool.Get().(*hint); ok {
		return pooled
	}

	return &hint{slot: (p.issued.Add(1) - 1) % p.slots}
}

// put gives a hint back.
func (p *hintPool) put(used *hint) {
	p.pool.Put(used)
}

// cell holds a share of the observations of one statistic.
type cell struct {
	mu   sync.Mutex
	seen aggregate
	_    [cellSize - cellPayload]byte
}

// cells holds the observations of a statistic whose value does not depend on
// their order: a counter or a gauge.
//
// A statistic that one goroutine records at a time lives in the base cell and
// pays for one lock that it never waits for. The first recorder that finds
// the base cell busy spreads the statistic over one cell per processor, and
// from then on recorders on different processors do not touch the same
// memory. Reading the statistic adds the cells up.
type cells struct {
	base cell
	// side holds the per-processor cells once the statistic is spread. It is
	// only ever set while base is locked, so a reader that holds base knows
	// every cell there is.
	//
	// Every recorder reads side and it changes once at most, so it has a
	// cache line to itself: next to anything that is written, each read
	// would wait for the line to come back from another processor.
	side atomic.Pointer[[]cell]
	_    [cellSize - wordSize]byte
	// latest is the value most recently set, for a gauge. It is written
	// inside the lock of the cell that records the observation, so that a
	// reader holding every cell sees a value its aggregate accounts for.
	latest atomic.Int64
	_      [cellSize - wordSize]byte
}

// add records an observation.
func (c *cells) add(value int64, hints *hintPool) {
	c.record(value, hints, false)
}

// set records an observation and makes it the latest value.
func (c *cells) set(value int64, hints *hintPool) {
	c.record(value, hints, true)
}

// snapshot returns the aggregate of every observation recorded so far and
// the latest value set.
func (c *cells) snapshot() (aggregate, int64) {
	c.base.mu.Lock()

	all := c.base.seen

	side := c.side.Load()
	if side == nil {
		latest := c.latest.Load()

		c.base.mu.Unlock()

		return all, latest
	}

	// Holding every cell at once stops all recording for the time of the
	// copy. That is what makes the aggregate and the latest value agree.
	for i := range *side {
		own := &(*side)[i]

		own.mu.Lock()
		all.merge(own.seen)
	}

	latest := c.latest.Load()

	for i := range *side {
		(*side)[i].mu.Unlock()
	}

	c.base.mu.Unlock()

	return all, latest
}

// record adds an observation to one cell.
func (c *cells) record(value int64, hints *hintPool, isLatest bool) {
	side := c.side.Load()
	if side == nil {
		if c.recordInBase(value, isLatest) {
			return
		}

		side = c.spread(hints.slots)
	}

	own := hints.get()
	target := &(*side)[own.slot]

	target.mu.Lock()
	target.seen.observe(value)

	if isLatest {
		c.keepLatest(value)
	}

	target.mu.Unlock()
	hints.put(own)
}

// recordInBase adds an observation to the base cell unless another goroutine
// holds it, and reports whether it did. It never waits: a busy base cell is
// the sign that the statistic has more than one recorder at a time.
func (c *cells) recordInBase(value int64, isLatest bool) bool {
	if !c.base.mu.TryLock() {
		return false
	}

	c.base.seen.observe(value)

	if isLatest {
		c.keepLatest(value)
	}

	c.base.mu.Unlock()

	return true
}

// keepLatest makes value the latest value set. The caller holds the cell it
// recorded the observation in.
func (c *cells) keepLatest(value int64) {
	// A gauge is often set to the value it already has. Not writing then
	// leaves the cache line with the processors that read it, where a write
	// would take it away from all of them.
	if c.latest.Load() != value {
		c.latest.Store(value)
	}
}

// spread gives the statistic one cell per slot and returns them. It waits for
// the base cell: without that, cells could appear while a reader that holds
// the base cell is adding the statistic up.
func (c *cells) spread(slots int64) *[]cell {
	c.base.mu.Lock()
	defer c.base.mu.Unlock()

	if side := c.side.Load(); side != nil {
		return side
	}

	side := make([]cell, slots)
	c.side.Store(&side)

	return &side
}
