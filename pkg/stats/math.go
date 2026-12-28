package stats

import "math"

// half is the fraction the midpoint of two integers ends in when their sum is
// odd.
const half = 0.5

// medianOf returns the median of samples given in ascending order: the middle
// sample, or the mean of the two middle samples when their number is even. It
// returns 0 for no sample.
func medianOf(sorted []int64) float64 {
	count := len(sorted)
	if count == 0 {
		return 0
	}

	middle := count / 2
	if count%2 == 1 {
		return float64(sorted[middle])
	}

	return midpoint(sorted[middle-1], sorted[middle])
}

// midpoint returns the mean of two integers.
//
// Adding them first overflows for large values, so each is halved on its own.
// The shift rounds both halves down, which loses one unit when both integers
// are odd and half a unit when exactly one of them is.
func midpoint(first, second int64) float64 {
	floor := first>>1 + second>>1 + first&second&1

	if (first^second)&1 == 1 {
		return float64(floor) + half
	}

	return float64(floor)
}

// percentileOf returns a percentile of samples given in ascending order,
// by the nearest-rank definition: the smallest sample that at least the given
// fraction of the samples does not exceed. That is the sample of rank
// ceil(fraction*count), where rank 1 is the smallest sample, so the result is
// always one of the samples.
//
// A fraction of 0 or less gives the smallest sample and a fraction of 1 or
// more the largest. No sample gives 0, and a fraction that is not a number
// gives NaN.
func percentileOf(sorted []int64, fraction float64) float64 {
	count := len(sorted)

	switch {
	case count == 0:
		return 0
	case math.IsNaN(fraction):
		return math.NaN()
	case fraction <= 0:
		return float64(sorted[0])
	case fraction >= 1:
		return float64(sorted[count-1])
	default:
		return float64(sorted[nearestRank(fraction, count)-1])
	}
}

// nearestRank returns the smallest rank r in 1..count for which r/count is at
// least fraction. The fraction must lie strictly between 0 and 1.
func nearestRank(fraction float64, count int) int {
	samples := float64(count)
	rank := math.Ceil(fraction * samples)

	// The product is rounded, so it can land just above or just below the
	// integer the exact product is: 0.07*100 is 7.000000000000001. The
	// definition itself, which divides instead, settles those cases.
	if (rank-1)/samples >= fraction {
		rank--
	}

	if rank/samples < fraction {
		rank++
	}

	return min(max(int(rank), 1), count)
}

// varianceOf returns the population variance of the samples: the mean of the
// squared distances between the samples and their own mean. It returns 0 for
// fewer than two samples.
//
// The distances are taken from one of the samples instead of from zero. Large
// samples that lie close together, such as durations around one second
// counted in nanoseconds, are too big for float64 to tell apart, while their
// distances from one of them are small and exact.
func varianceOf(samples []int64) float64 {
	if len(samples) < 2 {
		return 0
	}

	origin := samples[len(samples)/2]
	count := float64(len(samples))

	var offsets float64

	for _, sample := range samples {
		offsets += distance(sample, origin)
	}

	centre := offsets / count

	var squares float64

	for _, sample := range samples {
		fromCentre := distance(sample, origin) - centre

		squares += fromCentre * fromCentre
	}

	return squares / count
}

// distance returns value minus origin.
func distance(value, origin int64) float64 {
	difference := value - origin

	// The subtraction wraps around when the two lie more than half the int64
	// range apart; the sign of the result is then wrong. Values that far
	// apart are subtracted as floats, where the rounding does not matter.
	if (value >= origin) != (difference >= 0) {
		return float64(value) - float64(origin)
	}

	return float64(difference)
}
