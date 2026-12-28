package stats

import "math"

// twoToThe64 is 2^64, the weight of one lap of a total.
const twoToThe64 = 1 << 64

// total is a sum of int64 values that keeps its exact value when it leaves
// the int64 range. A plain int64 sum wraps around there and comes back with
// the wrong sign, which makes both the sum and the mean derived from it
// meaningless.
//
// The value of a total is laps*2^64 + low.
type total struct {
	// low is the sum modulo 2^64, read as a signed number.
	low int64
	// laps counts the times low wrapped around: up when it passed the
	// ceiling, down when it passed the floor.
	laps int64
}

// add adds value to the total.
func (t *total) add(value int64) {
	// Signed addition wraps around in Go. The sum moved against the sign of
	// value exactly when that happened.
	sum := t.low + value

	switch {
	case value > 0 && sum < t.low:
		t.laps++
	case value < 0 && sum > t.low:
		t.laps--
	default:
	}

	t.low = sum
}

// merge adds another total to this one.
func (t *total) merge(other total) {
	t.add(other.low)

	t.laps += other.laps
}

// clamped returns the total as an int64, or the limit of the int64 range it
// lies beyond.
func (t *total) clamped() int64 {
	switch {
	case t.laps > 0:
		return math.MaxInt64
	case t.laps < 0:
		return math.MinInt64
	default:
		return t.low
	}
}

// float returns the total as a float64.
func (t *total) float() float64 {
	return float64(t.laps)*twoToThe64 + float64(t.low)
}

// aggregate describes a series of observations without keeping them: how
// many there were, their sum and their extremes. Its zero value describes no
// observation and is ready to use.
type aggregate struct {
	count    int64
	sum      total
	smallest int64
	largest  int64
}

// observe adds one observation.
func (a *aggregate) observe(value int64) {
	// The extremes mean nothing before the first observation, so that one
	// sets both instead of being compared with them.
	if a.count == 0 {
		a.smallest = value
		a.largest = value
	} else {
		a.smallest = min(a.smallest, value)
		a.largest = max(a.largest, value)
	}

	a.count++
	a.sum.add(value)
}

// merge adds the observations another aggregate describes.
func (a *aggregate) merge(other aggregate) {
	if other.count == 0 {
		return
	}

	if a.count == 0 {
		a.smallest = other.smallest
		a.largest = other.largest
	} else {
		a.smallest = min(a.smallest, other.smallest)
		a.largest = max(a.largest, other.largest)
	}

	a.count += other.count
	a.sum.merge(other.sum)
}

// mean returns the mean of the observations, or 0 when there are none.
func (a *aggregate) mean() float64 {
	if a.count == 0 {
		return 0
	}

	return a.sum.float() / float64(a.count)
}
