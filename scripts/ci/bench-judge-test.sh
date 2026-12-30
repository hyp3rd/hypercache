#!/usr/bin/env bash
# Checks scripts/ci/bench-judge.awk against measurements whose verdict is
# known, with the awk of the machine it runs on.
#
#   scripts/ci/bench-judge-test.sh [judge]
#
# bench-compare.sh runs it before it measures anything. A judge that
# stopped working would otherwise find nothing, and a gate that finds
# nothing passes.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
readonly SCRIPT_DIR
readonly JUDGE="${1:-${SCRIPT_DIR}/bench-judge.awk}"

WORK="$(mktemp -d)"
readonly WORK
trap 'rm -rf "${WORK}"' EXIT

# samples <file> <name> <time> <bytes> <allocs>: ten lines of a benchmark
# as `go test -bench` prints them, one per round. A value is one number
# for all rounds, or ten numbers separated by commas.
samples() {
	local file="$1" name="$2" round
	local -a time bytes allocs

	IFS=, read -r -a time <<<"$3"
	IFS=, read -r -a bytes <<<"$4"
	IFS=, read -r -a allocs <<<"$5"

	for round in 0 1 2 3 4 5 6 7 8 9; do
		printf 'Benchmark%s-8 \t 1000000\t %s ns/op\t %s B/op\t %s allocs/op\n' "${name}" \
			"${time[round]:-${time[0]}}" "${bytes[round]:-${bytes[0]}}" "${allocs[round]:-${allocs[0]}}" >>"${file}"
	done
}

# judge <slow> <grow>: runs the judge on the measurements in WORK.
judge() {
	(
		cd "${WORK}"
		: >regressions.txt
		: >accepted.txt
		awk -v slow="$1" -v grow="$2" -v confidence=0.95 -f "${JUDGE}" accepted-patterns.tsv base.txt head.txt 2>stderr.txt
	)
}

# expect <file> <what it must hold>
expect() {
	if [[ "$(cat "${WORK}/$1")" != "$2" ]]; then
		echo "the judge wrote this to $1:" >&2
		sed 's/^/    /' "${WORK}/$1" >&2
		echo "where this was expected:" >&2
		printf '%s\n' "$2" | sed 's/^/    /' >&2
		exit 1
	fi
}

readonly FLICKER_A="0,1,0,0,1,0,1,0,0,1"
readonly FLICKER_B="1,0,0,1,0,0,1,0,1,0"

for side in base head; do
	echo "pkg: example.test/first" >>"${WORK}/${side}.txt"
done

# Nothing changed.
samples "${WORK}/base.txt" Steady 100 64 2
samples "${WORK}/head.txt" Steady 100 64 2
# 30% slower in every round.
samples "${WORK}/base.txt" Slower 100 64 2
samples "${WORK}/head.txt" Slower 130 64 2
# 5% slower in every round: certain, and under the limit.
samples "${WORK}/base.txt" SlightlySlower 100 64 2
samples "${WORK}/head.txt" SlightlySlower 105 64 2
# The median is 12.5% up, three rounds were faster or the same: the
# samples do not vouch for a loss.
samples "${WORK}/base.txt" Spread 100 64 2
samples "${WORK}/head.txt" Spread 90,95,100,105,110,115,120,125,130,300 64 2
# One slow round on each side does not hide a loss of 30%.
samples "${WORK}/base.txt" SlowerWithOutliers 100,100,100,100,400,100,100,100,100,100 64 2
samples "${WORK}/head.txt" SlowerWithOutliers 130,130,60,130,130,130,130,130,130,130 64 2
# Nor do two rounds of ten that ran as fast as the base. Three do: the
# samples then no longer vouch for a loss.
samples "${WORK}/base.txt" SlowerButTwoRounds 100 64 2
samples "${WORK}/head.txt" SlowerButTwoRounds 100,130,130,130,100,130,130,130,130,130 64 2
samples "${WORK}/base.txt" SlowerButThreeRounds 100 64 2
samples "${WORK}/head.txt" SlowerButThreeRounds 100,130,130,100,100,130,130,130,130,130 64 2
# Bytes: 15% more, 5% more, from nothing, and the last byte going back
# and forth between rounds.
samples "${WORK}/base.txt" MoreBytes 100 1000 2
samples "${WORK}/head.txt" MoreBytes 100 1150 2
samples "${WORK}/base.txt" FewMoreBytes 100 1000 2
samples "${WORK}/head.txt" FewMoreBytes 100 1050 2
samples "${WORK}/base.txt" BytesFromNothing 100 0 0
samples "${WORK}/head.txt" BytesFromNothing 100 48 0
samples "${WORK}/base.txt" BytesBackAndForth 100 "${FLICKER_A}" 0
samples "${WORK}/head.txt" BytesBackAndForth 100 "${FLICKER_B}" 0
# Allocations: one more in every round, and one more in half of them on
# both sides.
samples "${WORK}/base.txt" MoreAllocations 100 64 13
samples "${WORK}/head.txt" MoreAllocations 100 64 14
samples "${WORK}/base.txt" AllocationsBackAndForth 100 64 "13,14,13,13,14,13,14,13,13,14"
samples "${WORK}/head.txt" AllocationsBackAndForth 100 64 "14,13,13,14,13,13,14,13,14,13"
# A loss a line of the accepted file covers.
samples "${WORK}/base.txt" OnPurpose/n=1024 100 64 2
samples "${WORK}/head.txt" OnPurpose/n=1024 150 64 3
# A benchmark the base does not have.
samples "${WORK}/head.txt" OnlyInHead 100 64 2

# The same name in a second package is a benchmark of its own.
for side in base head; do
	echo "pkg: example.test/second" >>"${WORK}/${side}.txt"
done

samples "${WORK}/base.txt" Steady 100 64 2
samples "${WORK}/head.txt" Steady 200 64 2

printf '^OnPurpose/\tdone on purpose\n' >"${WORK}/accepted-patterns.tsv"

judge 10 10

expect regressions.txt 'Slower-8: sec/op went from 1e-07 to 1.3e-07 (+30.0% between the medians; at least +30.0% with 95% confidence, limit +10%)
SlowerWithOutliers-8: sec/op went from 1e-07 to 1.3e-07 (+30.0% between the medians; at least +30.0% with 95% confidence, limit +10%)
SlowerButTwoRounds-8: sec/op went from 1e-07 to 1.3e-07 (+30.0% between the medians; at least +30.0% with 95% confidence, limit +10%)
Steady-8: sec/op went from 1e-07 to 2e-07 (+100.0% between the medians; at least +100.0% with 95% confidence, limit +10%)
MoreBytes-8: B/op went from 1000 to 1150 (+15.0% between the medians; at least +15.0% with 95% confidence, limit +10%)
BytesFromNothing-8: B/op went from 0 to 48 (at least +48 with 95% confidence, limit +0)
MoreAllocations-8: allocs/op went from 13 to 14 (at least +1 with 95% confidence, limit +0)'

expect accepted.txt 'OnPurpose/n=1024-8: sec/op went from 1e-07 to 1.5e-07 (+50.0% between the medians; at least +50.0% with 95% confidence, limit +10%)
    accepted: done on purpose
OnPurpose/n=1024-8: allocs/op went from 2 to 3 (at least +1 with 95% confidence, limit +0)
    accepted: done on purpose'

expect stderr.txt ''

# Other limits: 5% slower and 5% more bytes are now past them.
judge 4 4

grep -q '^SlightlySlower-8: sec/op .*at least +5.0% with 95% confidence, limit +4%' "${WORK}/regressions.txt" || {
	echo "a loss of 5% in time was not found at a limit of 4%" >&2
	exit 1
}

grep -q '^FewMoreBytes-8: B/op .*at least +5.0% with 95% confidence, limit +4%' "${WORK}/regressions.txt" || {
	echo "a growth of 5% in bytes was not found at a limit of 4%" >&2
	exit 1
}

# Three rounds a side are too few to vouch for anything. The judge says
# so and fails: it must not pass what it could not judge.
for side in base head; do
	grep -E '^(pkg:|BenchmarkSlower-8)' "${WORK}/${side}.txt" | sed -n '1,4p' >"${WORK}/${side}.short"
	mv "${WORK}/${side}.short" "${WORK}/${side}.txt"
done

if judge 10 10; then
	echo "the judge passed measurements that are too few to be judged" >&2
	exit 1
fi

expect regressions.txt ''
expect stderr.txt '1 benchmarks have too few samples to be judged'

echo "the judge gives the known verdicts"
