package stats

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMedianOf(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		sorted []int64
		want   float64
	}{
		{name: "no sample", sorted: nil, want: 0},
		{name: "one sample", sorted: []int64{7}, want: 7},
		{name: "two samples", sorted: []int64{1, 2}, want: 1.5},
		{name: "odd number of samples", sorted: []int64{1, 1, 2, 3, 4, 5, 6, 7, 9}, want: 4},
		{name: "even number of samples", sorted: []int64{1, 1, 2, 3, 4, 5, 6, 9}, want: 3.5},
		{name: "negative samples", sorted: []int64{-9, -4, -1}, want: -4},
		{name: "middle samples of opposite sign", sorted: []int64{-3, 0}, want: -1.5},
		{name: "equal samples", sorted: []int64{5, 5, 5, 5}, want: 5},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.InDelta(t, tc.want, medianOf(tc.sorted), floatTolerance)
		})
	}
}

func TestMidpoint(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		first  int64
		second int64
		want   float64
	}{
		{name: "both even", first: 2, second: 4, want: 3},
		{name: "both odd", first: 3, second: 5, want: 4},
		{name: "one odd", first: 2, second: 5, want: 3.5},
		{name: "both odd and negative", first: -3, second: -1, want: -2},
		{name: "one odd and negative", first: -3, second: 0, want: -1.5},
		{name: "opposite signs", first: -7, second: 7, want: 0},
		{name: "the ends of the int64 range", first: math.MinInt64, second: math.MaxInt64, want: -0.5},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.InDelta(t, tc.want, midpoint(tc.first, tc.second), floatTolerance)
			assert.InDelta(t, tc.want, midpoint(tc.second, tc.first), floatTolerance, "the order of the two does not matter")
		})
	}
}

func TestPercentileOf(t *testing.T) {
	t.Parallel()

	ten := []int64{10, 20, 30, 40, 50, 60, 70, 80, 90, 100}

	tests := []struct {
		name     string
		sorted   []int64
		fraction float64
		want     float64
	}{
		{name: "no sample", sorted: nil, fraction: 0.5, want: 0},
		{name: "one sample, low fraction", sorted: []int64{7}, fraction: 0.01, want: 7},
		{name: "one sample, high fraction", sorted: []int64{7}, fraction: 0.99, want: 7},
		{name: "fraction of zero", sorted: ten, fraction: 0, want: 10},
		{name: "negative fraction", sorted: ten, fraction: -1, want: 10},
		{name: "fraction of one", sorted: ten, fraction: 1, want: 100},
		{name: "fraction above one", sorted: ten, fraction: 2, want: 100},
		{name: "infinite fraction", sorted: ten, fraction: math.Inf(1), want: 100},
		{name: "smallest positive fraction", sorted: ten, fraction: math.SmallestNonzeroFloat64, want: 10},
		{name: "exactly one tenth", sorted: ten, fraction: 0.1, want: 10},
		{name: "just above one tenth", sorted: ten, fraction: 0.11, want: 20},
		{name: "half", sorted: ten, fraction: 0.5, want: 50},
		{name: "just above half", sorted: ten, fraction: 0.51, want: 60},
		{name: "nine tenths", sorted: ten, fraction: 0.9, want: 90},
		{name: "just below one", sorted: ten, fraction: 0.999, want: 100},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.InDelta(t, tc.want, percentileOf(tc.sorted, tc.fraction), floatTolerance)
		})
	}

	t.Run("fraction that is not a number", func(t *testing.T) {
		t.Parallel()

		assert.True(t, math.IsNaN(percentileOf(ten, math.NaN())))
		assert.InDelta(t, 0, percentileOf(nil, math.NaN()), floatTolerance, "no sample gives 0 whatever the fraction")
	})
}

// TestNearestRank_MatchesItsDefinition compares the rank with the one found
// by trying every rank in turn, for every hundredth of a few sample counts.
// That covers the products that float64 rounds to the wrong side of an
// integer.
func TestNearestRank_MatchesItsDefinition(t *testing.T) {
	t.Parallel()

	for _, count := range []int{1, 2, 3, 7, 10, 50, 99, 100, 101, 1000, 4096} {
		for hundredth := 1; hundredth < 100; hundredth++ {
			fraction := float64(hundredth) / 100

			want := count
			for rank := 1; rank <= count; rank++ {
				if float64(rank)/float64(count) >= fraction {
					want = rank

					break
				}
			}

			if got := nearestRank(fraction, count); got != want {
				t.Errorf("nearestRank(%v, %d) = %d, want %d", fraction, count, got, want)
			}
		}
	}
}

func TestVarianceOf(t *testing.T) {
	t.Parallel()

	const (
		second    = int64(1_000_000_000)
		farAway   = int64(1) << 62
		twoThirds = 2.0 / 3
	)

	tests := []struct {
		name    string
		samples []int64
		want    float64
	}{
		{name: "no sample", samples: nil, want: 0},
		{name: "one sample", samples: []int64{42}, want: 0},
		{name: "equal samples", samples: []int64{5, 5, 5, 5}, want: 0},
		{name: "two samples", samples: []int64{1, 3}, want: 1},
		{name: "textbook example", samples: []int64{2, 4, 4, 4, 5, 5, 7, 9}, want: 4},
		{name: "negative samples", samples: []int64{-9, -5, -5, -4, -4, -4, -2, -7}, want: 4},
		{name: "samples in any order", samples: []int64{9, 2, 5, 4, 7, 4, 5, 4}, want: 4},
		{
			// float64 has a resolution of 256 at this size: converted to
			// floats first, the three samples would be one and the same.
			name:    "close samples far from zero",
			samples: []int64{farAway, farAway + 1, farAway + 2},
			want:    twoThirds,
		},
		{
			name:    "durations around one second in nanoseconds",
			samples: []int64{second - 1, second, second + 1},
			want:    twoThirds,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			assert.InDelta(t, tc.want, varianceOf(tc.samples), floatTolerance)
		})
	}

	t.Run("the ends of the int64 range", func(t *testing.T) {
		t.Parallel()

		// Each end lies 2^63 from the mean, give or take a half.
		want := math.Pow(2, 126)

		assert.InEpsilon(t, want, varianceOf([]int64{math.MinInt64, math.MaxInt64}), floatTolerance)
	})
}

func TestTotal(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		values      []int64
		wantClamped int64
		wantFloat   float64
	}{
		{name: "nothing added", values: nil, wantClamped: 0, wantFloat: 0},
		{name: "small values", values: []int64{1, 2, 3, -10}, wantClamped: -4, wantFloat: -4},
		{name: "exactly the ceiling", values: []int64{math.MaxInt64 - 1, 1}, wantClamped: math.MaxInt64, wantFloat: math.MaxInt64},
		{name: "one past the ceiling", values: []int64{math.MaxInt64, 1}, wantClamped: math.MaxInt64, wantFloat: 1 << 63},
		{name: "exactly the floor", values: []int64{math.MinInt64 + 1, -1}, wantClamped: math.MinInt64, wantFloat: math.MinInt64},
		{name: "one past the floor", values: []int64{math.MinInt64, -1}, wantClamped: math.MinInt64, wantFloat: -(1 << 63) - 1},
		{
			name:        "four times the ceiling",
			values:      []int64{math.MaxInt64, math.MaxInt64, math.MaxInt64, math.MaxInt64},
			wantClamped: math.MaxInt64,
			wantFloat:   4 * math.MaxInt64,
		},
		{
			name:        "out through the ceiling and back",
			values:      []int64{math.MaxInt64, math.MaxInt64, math.MinInt64, math.MinInt64, 5},
			wantClamped: 3,
			wantFloat:   3,
		},
		{
			name:        "out through the floor and back",
			values:      []int64{math.MinInt64, math.MinInt64, math.MaxInt64, math.MaxInt64, math.MaxInt64},
			wantClamped: math.MaxInt64 - 2,
			wantFloat:   math.MaxInt64 - 2,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			var sum total

			for _, value := range tc.values {
				sum.add(value)
			}

			assert.Equal(t, tc.wantClamped, sum.clamped())
			assert.InEpsilon(t, tc.wantFloat+1, sum.float()+1, floatTolerance)

			// Adding the values in two halves and merging them has to give
			// the same total.
			var first, second total

			for i, value := range tc.values {
				if i%2 == 0 {
					first.add(value)
				} else {
					second.add(value)
				}
			}

			first.merge(second)

			assert.Equal(t, sum, first)
		})
	}
}

func TestAggregate(t *testing.T) {
	t.Parallel()

	t.Run("zero value", func(t *testing.T) {
		t.Parallel()

		var none aggregate

		assert.Zero(t, none.count)
		assert.InDelta(t, 0, none.mean(), floatTolerance)
	})

	t.Run("first observation sets both extremes", func(t *testing.T) {
		t.Parallel()

		var seen aggregate

		seen.observe(-7)

		assert.Equal(t, int64(-7), seen.smallest)
		assert.Equal(t, int64(-7), seen.largest, "the largest of one negative observation is that observation, not zero")
	})

	t.Run("observations", func(t *testing.T) {
		t.Parallel()

		var seen aggregate

		for _, value := range []int64{4, -2, 9, 1} {
			seen.observe(value)
		}

		assert.Equal(t, int64(4), seen.count)
		assert.Equal(t, int64(12), seen.sum.clamped())
		assert.Equal(t, int64(-2), seen.smallest)
		assert.Equal(t, int64(9), seen.largest)
		assert.InDelta(t, 3, seen.mean(), floatTolerance)
	})

	t.Run("merge", func(t *testing.T) {
		t.Parallel()

		var left, right, none, want aggregate

		for _, value := range []int64{5, 6} {
			left.observe(value)
			want.observe(value)
		}

		for _, value := range []int64{-1, 20} {
			right.observe(value)
			want.observe(value)
		}

		merged := left
		merged.merge(right)
		assert.Equal(t, want, merged)

		// Merging with an aggregate of no observation changes nothing, in
		// either direction: its zero extremes are not observations.
		merged = right
		merged.merge(none)
		assert.Equal(t, right, merged)

		merged = none
		merged.merge(right)
		assert.Equal(t, right, merged)
	})
}
