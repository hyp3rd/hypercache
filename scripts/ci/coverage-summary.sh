#!/usr/bin/env bash
# Prints the coverage of each package and of the module from a Go cover
# profile, as a Markdown table.
#
#   scripts/ci/coverage-summary.sh [profile]
#
# The profile is the one `make cover` writes. It is taken with -coverpkg,
# so every test binary reports on every package and a statement appears
# once per binary: it counts as covered when any of them ran it. That is
# what makes a line of one package that only a test of another reaches
# count, and it is why the numbers of `go test -cover` alone, which looks
# at each package through its own tests only, come out lower.
#
# With COVERAGE_MIN set, the script fails when the module's coverage is
# below that many percent.

set -euo pipefail

readonly PROFILE="${1:-coverage.out}"
readonly MODULE="${COVERAGE_MODULE:-$(go list -m)}"

[[ -s "${PROFILE}" ]] || {
	echo "coverage profile ${PROFILE} is missing or empty" >&2
	exit 2
}

# A profile line reads "file:start,end statements count".
awk -v module="${MODULE}" -v min="${COVERAGE_MIN:-}" '
	NR == 1 && $1 == "mode:" { next }
	{
		block = $1
		statements[block] = $2
		if ($3 > 0) { covered[block] = 1 }
	}
	END {
		for (block in statements) {
			file = block
			sub(/:[^:]*$/, "", file)

			pkg = file
			sub(/\/[^\/]*$/, "", pkg)
			sub("^" module "/?", "", pkg)
			if (pkg == "") { pkg = "." }

			total[pkg] += statements[block]
			all += statements[block]

			if (block in covered) {
				hit[pkg] += statements[block]
				allHit += statements[block]
			}
		}

		if (all == 0) {
			print "the profile holds no statements" > "/dev/stderr"
			exit 2
		}

		print "| Package | Statements | Covered |"
		print "| --- | ---: | ---: |"

		count = 0
		for (pkg in total) { names[++count] = pkg }

		# A plain insertion sort: awk has no portable sort, and there
		# are a few dozen packages.
		for (i = 2; i <= count; i++) {
			name = names[i]
			for (j = i - 1; j >= 1 && names[j] > name; j--) { names[j + 1] = names[j] }
			names[j + 1] = name
		}

		for (i = 1; i <= count; i++) {
			pkg = names[i]
			printf "| `%s` | %d | %.1f%% |\n", pkg, total[pkg], hit[pkg] / total[pkg] * 100
		}

		percent = allHit / all * 100
		printf "| **module** | %d | **%.1f%%** |\n", all, percent

		if (min != "" && percent < min + 0) {
			printf "coverage %.1f%% is below the minimum of %s%%\n", percent, min > "/dev/stderr"
			exit 1
		}
	}
' "${PROFILE}"
