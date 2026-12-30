#!/usr/bin/env bash
# Compares the benchmarks of two checkouts of this module on one machine,
# and fails when the second is slower or allocates more than the first.
#
#   scripts/ci/bench-compare.sh <base dir> <head dir> [output dir]
#
# Both trees run the same selection of benchmarks, the one named below, in
# alternating rounds, so that whatever else the machine is doing weighs on
# both alike. Every round is a process of its own and gives one sample per
# benchmark: what differs from one process to the next (where the memory
# lies, what the collector does) then counts as spread, and does not pass
# for a difference between the trees.
#
# A change fails the comparison when the samples vouch for a loss past a
# limit: when the whole confidence interval of the change from base to
# head lies above it. scripts/ci/bench-judge.awk has the method.
#
#   - Time per operation: more than BENCH_MAX_SLOWDOWN percent.
#   - Bytes per operation: more than BENCH_MAX_GROWTH percent, and any
#     growth where the base allocates nothing.
#   - Allocations per operation: any growth. They are counted, not
#     measured, so growth is a change in the code.
#
# A benchmark whose samples agree has a narrow interval, and a loss
# little above the limit fails. One whose samples are spread has a wide
# interval: a loss has to be larger there to be told from the spread, and
# a difference that could be the machine's doing is not held against the
# change. benchstat's table of the two sides is printed for the reader;
# the verdict does not depend on it.
#
# The selection is the single-goroutine benchmarks of the hot paths. The
# parallel ones and the ones that go through a socket are spread too far
# for a limit to say much.
#
# A change that makes something slower on purpose still has to get
# through, and says so where a reviewer sees it: a line in
# scripts/ci/bench-accepted.txt names the benchmarks, the reason and a
# date after which the line no longer counts. What such a line covers is
# reported and does not fail. For a single run, BENCH_REPORT_ONLY=1 lists
# everything past the limits and succeeds; the bench workflow sets it for
# a pull request that carries the label "bench-accepted".
#
# BENCH_REUSE=1 judges the measurements already in the output directory
# again, without running anything, for a second look with other limits.
#
# The script exits 1 for a regression and 2 when it could not compare.

set -euo pipefail

readonly BASE_DIR="${1:?usage: bench-compare.sh <base dir> <head dir> [output dir]}"
readonly HEAD_DIR="${2:?usage: bench-compare.sh <base dir> <head dir> [output dir]}"
readonly OUT_DIR="${3:-bench-compare}"

readonly BENCH_PACKAGES="${BENCH_PACKAGES:-./internal/cluster/ ./pkg/cache/v2/ ./pkg/eviction/ ./pkg/backend/ ./pkg/client/ ./tests/benchmark/}"
readonly BENCH_PATTERN="${BENCH_PATTERN:-^Benchmark(Ring_Lookup(Into)?|OwnershipChanges|ConcurrentMap_GetShard|Set|Get|Item_SetSize_.*|Algorithm_.*|Sharded_SetThenEvict|Tracker_(TrackThenEvict|Rewrite)|Sketch_Record|Core_(Set_.*|Get_.*|GetWithInfo_Hit|GetOrSet_Hit|SetRemove)|Dist(Get|Set)_[35]Nodes_(One|Quorum)|DistGet_3Nodes_One_Miss|DistSetRemove_3Nodes|DistRebalance_.*|OwnerTableLookup|BatchRoute|Plan|ClientOverhead(Get|Set|GetRouted))$}"
# What of the pattern's matches is left out: the half of a benchmark that
# runs on every processor at once.
readonly BENCH_SKIP="${BENCH_SKIP:-^BenchmarkOwnerTableLookup\$/^parallel\$}"
# Ten samples a side let the interval of a slowdown stand when two of
# them are off, which a shared machine has to be expected to produce.
readonly BENCH_ROUNDS="${BENCH_ROUNDS:-10}"
readonly BENCH_COUNT="${BENCH_COUNT:-1}"
readonly BENCH_TIME="${BENCH_TIME:-0.3s}"
# The limits and the level were set from measurements on a developer
# machine: two runs of one tree against itself, of 110 benchmarks and 20
# rounds each, with the rounds divided at random into two sides 20,000
# times. The comparison fails 0.1 to 0.3 percent of the divisions at
# these settings, and 2 to 4 percent at a limit of 5, which is what keeps
# the limit at 10. A loss of 15 percent is caught nine times in ten for
# 66 to 83 of the 110 benchmarks. The ones on a million keys, whose
# samples are spread by a quarter, need 30 to 50.
#
# A shared runner has not been measured. Going by the benchmarks that are
# spread by a quarter here, one that spreads every benchmark that far
# would fail 1 to 3 percent of the comparisons of a tree with itself. A
# level of 0.99 brings that down, and costs the interval its hold against
# the second sample that is off.
readonly BENCH_MAX_SLOWDOWN="${BENCH_MAX_SLOWDOWN:-10}"
readonly BENCH_MAX_GROWTH="${BENCH_MAX_GROWTH:-10}"
readonly BENCH_CONFIDENCE="${BENCH_CONFIDENCE:-0.95}"
readonly BENCH_REPORT_ONLY="${BENCH_REPORT_ONLY:-}"
readonly BENCH_REUSE="${BENCH_REUSE:-}"

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
readonly BENCH_ACCEPTED_FILE="${BENCH_ACCEPTED_FILE:-${SCRIPT_DIR}/bench-accepted.txt}"

command -v benchstat >/dev/null || {
	echo "benchstat is not installed: go install golang.org/x/perf/cmd/benchstat@latest" >&2
	exit 2
}

# A judge that does not work with this machine's awk would find nothing,
# and a comparison that finds nothing passes. So it first has to give the
# verdicts that are known.
bash "${SCRIPT_DIR}/bench-judge-test.sh" >/dev/null || {
	echo "the judge fails its own test on this machine: nothing was compared" >&2
	exit 2
}

# Fewer than four samples a side vouch for nothing at any level.
if [[ -z "${BENCH_REUSE}" ]] && ((BENCH_ROUNDS * BENCH_COUNT < 4)); then
	echo "BENCH_ROUNDS times BENCH_COUNT has to be at least 4: fewer samples cannot be judged" >&2
	exit 2
fi

mkdir -p "${OUT_DIR}"

OUT_ABS="$(cd "${OUT_DIR}" && pwd)"
readonly OUT_ABS

# benchstat names its columns after the files, so the files are named for
# what they hold.
readonly BASE_OUT="${OUT_ABS}/base.txt"
readonly HEAD_OUT="${OUT_ABS}/head.txt"

# run_round runs the selection once in one tree and appends the result. A
# package the tree does not have is left out: the base of a change that
# adds a package has nothing to measure there.
run_round() {
	local dir="$1" out="$2" pkg
	local -a pkgs=()

	for pkg in ${BENCH_PACKAGES}; do
		if [[ -d "${dir}/${pkg}" ]]; then
			pkgs+=("${pkg}")
		fi
	done

	if ! (
		cd "${dir}"
		go test -tags test -run '^$' -bench "${BENCH_PATTERN}" -skip "${BENCH_SKIP}" -benchmem \
			-benchtime "${BENCH_TIME}" -count "${BENCH_COUNT}" -timeout 30m "${pkgs[@]}"
	) >>"${out}"; then
		echo "the benchmarks failed in ${dir}; the end of what they printed:" >&2
		tail -n 40 "${out}" >&2
		exit 2
	fi
}

if [[ -n "${BENCH_REUSE}" && -s "${BASE_OUT}" && -s "${HEAD_OUT}" ]]; then
	echo "judging the measurements in ${OUT_ABS} again"
else
	: >"${BASE_OUT}"
	: >"${HEAD_OUT}"

	for round in $(seq 1 "${BENCH_ROUNDS}"); do
		echo "round ${round} of ${BENCH_ROUNDS}: base"
		run_round "${BASE_DIR}" "${BASE_OUT}"
		echo "round ${round} of ${BENCH_ROUNDS}: head"
		run_round "${HEAD_DIR}" "${HEAD_OUT}"
	done
fi

# The accepted slowdowns that still count, as "pattern<TAB>reason", and
# the ones whose date has passed, which are reported so that they get
# removed. A line that cannot be read stops the comparison: left out
# quietly, it would fail the change it was written for.
today="$(date +%F)"

: >"${OUT_ABS}/accepted-patterns.tsv"
: >"${OUT_ABS}/expired.txt"

if [[ -f "${BENCH_ACCEPTED_FILE}" ]]; then
	awk -v today="${today}" -v expired="${OUT_ABS}/expired.txt" '
		/^[[:space:]]*(#|$)/ { next }
		{
			expires = $1
			pattern = $2

			reason = ""
			mark = index($0, "#")
			if (mark > 0) {
				reason = substr($0, mark + 1)
				sub(/^[[:space:]]+/, "", reason)
				sub(/[[:space:]]+$/, "", reason)
			}

			if (expires !~ /^[0-9][0-9][0-9][0-9]-[0-9][0-9]-[0-9][0-9]$/ || pattern == "" || pattern ~ /^#/ || reason == "") {
				printf "%s:%d: expected \"<YYYY-MM-DD> <pattern>  # <reason>\", got: %s\n", FILENAME, FNR, $0 > "/dev/stderr"
				bad = 1

				next
			}

			if (expires < today) {
				printf "%s (until %s)\n", pattern, expires > expired
			} else {
				printf "%s\t%s\n", pattern, reason
			}
		}
		END { exit bad ? 2 : 0 }
	' "${BENCH_ACCEPTED_FILE}" >"${OUT_ABS}/accepted-patterns.tsv" || exit 2
fi

cd "${OUT_ABS}"

benchstat base.txt head.txt >benchstat.txt 2>benchstat.warnings || {
	cat benchstat.warnings >&2
	exit 2
}

cat benchstat.txt

# What an earlier judgement of the same directory wrote does not count.
: >regressions.txt
: >accepted.txt

awk -v slow="${BENCH_MAX_SLOWDOWN}" -v grow="${BENCH_MAX_GROWTH}" -v confidence="${BENCH_CONFIDENCE}" \
	-f "${SCRIPT_DIR}/bench-judge.awk" accepted-patterns.tsv base.txt head.txt || {
	echo "the measurements could not be judged" >&2
	exit 2
}

readonly LIMITS="time +${BENCH_MAX_SLOWDOWN}%, bytes +${BENCH_MAX_GROWTH}%, allocations +0, each for certain"

if [[ -n "${GITHUB_STEP_SUMMARY:-}" ]]; then
	{
		echo "### Benchmarks: base against head"
		echo
		echo '```text'
		cat benchstat.txt
		echo '```'
		echo

		if [[ -s regressions.txt ]]; then
			if [[ -n "${BENCH_REPORT_ONLY}" ]]; then
				echo "**Past the limits, and accepted for this run**"
			else
				echo "**Regressions**"
			fi

			echo
			echo '```text'
			cat regressions.txt
			echo '```'
		else
			echo "No regression past the limits (${LIMITS})."
		fi

		if [[ -s accepted.txt ]]; then
			echo
			echo "**Past the limits, and accepted in \`scripts/ci/bench-accepted.txt\`**"
			echo
			echo '```text'
			cat accepted.txt
			echo '```'
		fi

		if [[ -s expired.txt ]]; then
			echo
			echo "**Lines of \`scripts/ci/bench-accepted.txt\` whose date has passed, to be removed**"
			echo
			echo '```text'
			cat expired.txt
			echo '```'
		fi
	} >>"${GITHUB_STEP_SUMMARY}"
fi

if [[ -s accepted.txt ]]; then
	echo
	echo "past the limits, and accepted in ${BENCH_ACCEPTED_FILE}:"
	cat accepted.txt
fi

if [[ -s expired.txt ]]; then
	echo
	echo "lines of ${BENCH_ACCEPTED_FILE} whose date has passed, to be removed:"
	cat expired.txt
fi

if [[ -s regressions.txt ]]; then
	echo
	echo "regressions past the limits (${LIMITS}):"
	cat regressions.txt

	if [[ -n "${BENCH_REPORT_ONLY}" ]]; then
		echo
		echo "reported only: the run was marked as accepted"
		exit 0
	fi

	exit 1
fi

echo
echo "no regression past the limits (${LIMITS})"
