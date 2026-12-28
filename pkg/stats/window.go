package stats

import (
	"sync"
	"sync/atomic"
)

const (
	// maxWindowStripes bounds the stripes a sample window is split into, and
	// maxWindowShift is the same bound as a power of two.
	maxWindowStripes = 16
	maxWindowShift   = 4
	// stripePayload is the size of the fields of a stripe before the padding.
	// It is less than half of cellSize, so that everything a recorder touches
	// in a stripe sits in one cache line even where those are 64 bytes long.
	stripePayload = 56
	// layoutPayload is the size of the fields of a distribution that are set
	// once, and turnPayload the size of the one that every recorder writes.
	layoutPayload = 120
	turnPayload   = 8
	// wordBits is the number of slots one word of the stored marks covers.
	wordBits = 64
)

// windowStripe holds the state of one stripe of a sample window. The samples
// themselves live in the distribution, which gives every stripe an equal
// share of one array.
type windowStripe struct {
	mu   sync.Mutex
	seen aggregate
	// newestTurn is the highest turn the stripe has stored the sample of. It
	// means something once seen counts an observation.
	newestTurn uint64
	_          [cellSize - stripePayload]byte
}

// admit tells whether the sample of a turn still has its place in the window,
// and notes the turn when it is the highest the stripe has seen. It is called
// before the sample is counted.
//
// The place of a turn is taken over, one whole window later, by the turn that
// follows it in the same slot. A recorder that was held up for that long must
// not put its sample there: it would replace a newer sample with an older one.
func (s *windowStripe) admit(turn, capacity uint64) bool {
	if s.seen.count == 0 || turn > s.newestTurn {
		s.newestTurn = turn

		return true
	}

	return s.newestTurn-turn < capacity
}

// distribution holds a statistic that keeps a sample window: a timing or a
// histogram.
//
// Every recording takes a turn, a number one higher than the last, and the
// turn decides where the sample goes: which stripe, and which slot of that
// stripe. A slot is reused once per window, by the turn one window later, so
// the window holds the samples of the most recent turns and a sample only
// leaves it when the recording that began one window after it stores its own.
// That holds whatever the order in which recorders arrive.
//
// The stripes exist for the recorders: each has a lock of its own and
// consecutive turns go to consecutive stripes, so two recorders wait for each
// other only if they are handed the same stripe at the same moment.
type distribution struct {
	// mask turns a turn into the index of a stripe, and shift turns it into
	// the number of the round of stripes it belongs to.
	mask  uint64
	shift uint64
	// share is the number of slots each stripe holds, and capacity the
	// number of slots of all stripes together.
	share    uint64
	capacity uint64
	// shareIsPowerOfTwo lets the slot of a turn be found with a mask instead
	// of a division.
	shareIsPowerOfTwo bool
	stripes           []windowStripe
	// samples backs every stripe: stripe i owns samples[i*share:(i+1)*share].
	samples []int64
	// stored marks the slots that hold a sample, one bit each. A slot stays
	// unmarked until a recording stores into it, which is how a view tells a
	// sample from a slot whose first recording has not arrived yet. Stripe i
	// owns stored[i*words:(i+1)*words].
	stored []uint64
	words  uint64
	// The fields above never change once the distribution exists, and every
	// recorder reads them. The padding keeps them off the cache line of
	// turn, which every recorder writes: sharing it would make each of those
	// reads wait for the line to come back from another processor.
	_ [cellSize - layoutPayload]byte
	// turn counts the turns handed out so far.
	turn atomic.Uint64
	_    [cellSize - turnPayload]byte
}

// windowView is what a distribution holds at one moment.
type windowView struct {
	seen aggregate
	// samples are the samples of the window, in no particular order. It is
	// nil when the view was taken without them.
	samples []int64
	// latest is the sample of the most recent turn that has been stored. It
	// is meaningful when seen counts at least one observation.
	latest int64
}

// newDistribution returns a distribution whose window holds capacity samples.
// The capacity must be positive.
func newDistribution(capacity int) *distribution {
	samples := make([]int64, capacity)
	layout := windowStripes(capacity)

	slots := uint64(len(samples))
	share := slots >> layout.shift
	words := (share + wordBits - 1) / wordBits

	return &distribution{
		mask:              layout.mask,
		shift:             layout.shift,
		share:             share,
		capacity:          slots,
		shareIsPowerOfTwo: share&(share-1) == 0,
		stripes:           make([]windowStripe, layout.count),
		samples:           samples,
		stored:            make([]uint64, words<<layout.shift),
		words:             words,
	}
}

// stripeLayout tells how a window is split into stripes.
type stripeLayout struct {
	// count is the number of stripes: a power of two.
	count int
	// mask turns a turn into the index of a stripe.
	mask uint64
	// shift is the number of bits of mask.
	shift uint64
}

// windowStripes returns the split of a window of the given capacity: as many
// stripes as the largest power of two, up to maxWindowStripes, that divides
// the capacity. Stripes of equal size are what lets a turn find its slot.
func windowStripes(capacity int) stripeLayout {
	layout := stripeLayout{count: maxWindowStripes, mask: maxWindowStripes - 1, shift: maxWindowShift}

	for capacity%layout.count != 0 {
		layout.count /= 2

		layout.mask >>= 1
		layout.shift--
	}

	return layout
}

// observe records one sample.
func (d *distribution) observe(value int64) {
	d.store(d.turn.Add(1)-1, value)
}

// store puts the sample of one turn in the window. Turns are handed out in
// order, but the recorders that hold them reach store in any order.
func (d *distribution) store(turn uint64, value int64) {
	index := turn & d.mask
	slot := d.slotOf(turn)
	stripe := &d.stripes[index]

	stripe.mu.Lock()

	inWindow := stripe.admit(turn, d.capacity)

	// A sample that arrives after its place is gone still counts: the
	// figures that cover every observation include it.
	stripe.seen.observe(value)

	if inWindow {
		d.samples[index*d.share+slot] = value

		// The mark only changes the first time a slot is stored into. Not
		// writing it afterwards keeps its cache line readable by every
		// recorder without waiting.
		word := index*d.words + slot/wordBits
		if mark := uint64(1) << (slot % wordBits); d.stored[word]&mark == 0 {
			d.stored[word] |= mark
		}
	}

	stripe.mu.Unlock()
}

// view returns what the distribution holds at one moment. It holds every
// stripe for the time of the copy, so that the result is the window as it
// was at one point in time and not one stripe now and another later. The
// samples are only copied when asked for, because a reader that wants the
// mean has no use for them.
func (d *distribution) view(withSamples bool) windowView {
	var (
		out        windowView
		latestTurn uint64
	)

	if withSamples {
		out.samples = make([]int64, 0, len(d.samples))
	}

	for index := range d.stripes {
		d.stripes[index].mu.Lock()
	}

	for index := range d.mask + 1 {
		stripe := &d.stripes[index]
		if stripe.seen.count == 0 {
			continue
		}

		ring := d.samples[index*d.share : (index+1)*d.share]

		// The first stripe that holds a sample sets the latest one; a later
		// stripe replaces it only with the sample of a higher turn.
		if out.seen.count == 0 || stripe.newestTurn > latestTurn {
			latestTurn = stripe.newestTurn
			out.latest = ring[d.slotOf(latestTurn)]
		}

		out.seen.merge(stripe.seen)

		if withSamples {
			out.samples = appendStored(out.samples, ring, d.stored[index*d.words:(index+1)*d.words])
		}
	}

	for index := range d.stripes {
		d.stripes[index].mu.Unlock()
	}

	return out
}

// slotOf returns the slot, within its stripe, of the sample of a turn.
func (d *distribution) slotOf(turn uint64) uint64 {
	round := turn >> d.shift

	if d.shareIsPowerOfTwo {
		return round & (d.share - 1)
	}

	return round % d.share
}

// appendStored appends the samples of the slots of a stripe that hold one,
// given the slots and their marks.
func appendStored(out, ring []int64, marks []uint64) []int64 {
	for word, mark := range marks {
		block := ring[word*wordBits : min((word+1)*wordBits, len(ring))]

		// Once a window has filled, every slot holds a sample, and the
		// whole block goes over at once.
		if mark == allMarks(len(block)) {
			out = append(out, block...)

			continue
		}

		for slot, sample := range block {
			if mark&(uint64(1)<<slot) != 0 {
				out = append(out, sample)
			}
		}
	}

	return out
}

// allMarks returns the marks of a block of slots that all hold a sample.
func allMarks(slots int) uint64 {
	if slots == wordBits {
		return ^uint64(0)
	}

	return uint64(1)<<slots - 1
}
