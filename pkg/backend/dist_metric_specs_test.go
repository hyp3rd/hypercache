package backend

import (
	"math"
	"slices"
	"testing"
)

// TestDistMetricSpecs_MembershipVersionSaturates pins the uint64 ->
// int64 narrowing on the one DistMetrics field that is not already
// int64. OTel's observable instruments carry int64, so a membership
// version past math.MaxInt64 must clamp to the ceiling: a bare
// conversion wraps negative, which a dashboard reads as the cluster
// epoch running backwards.
func TestDistMetricSpecs_MembershipVersionSaturates(t *testing.T) {
	t.Parallel()

	idx := slices.IndexFunc(distMetricSpecs, func(spec distMetricSpec) bool {
		return spec.name == "dist.membership.version"
	})
	if idx < 0 {
		t.Fatal("dist.membership.version is not registered in distMetricSpecs")
	}

	spec := distMetricSpecs[idx]

	tests := []struct {
		name    string
		version uint64
		want    int64
	}{
		{name: "zero", version: 0, want: 0},
		{name: "typical", version: 4800, want: 4800},
		{name: "int64 ceiling", version: math.MaxInt64, want: math.MaxInt64},
		{name: "first value past the ceiling", version: math.MaxInt64 + 1, want: math.MaxInt64},
		{name: "uint64 ceiling", version: math.MaxUint64, want: math.MaxInt64},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got := spec.get(DistMetrics{MembershipVersion: tc.version})
			if got != tc.want {
				t.Errorf("version %d: want %d, got %d", tc.version, tc.want, got)
			}
		})
	}
}
