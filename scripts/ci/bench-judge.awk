# Judges the measurements of scripts/ci/bench-compare.sh, which runs it
# and documents the rules. It reads, in this order:
#
#   accepted-patterns.tsv   "pattern<TAB>reason", the accepted losses
#   base.txt, head.txt      what `go test -bench` printed for each tree
#
# and writes the findings to regressions.txt, and the ones an accepted
# pattern covers to accepted.txt. slow and grow are the limits in percent,
# confidence the level at which a loss counts as certain. It fails when a
# benchmark has too few samples to be judged: what was not judged must
# not pass for sound.
#
# Every rule asks the same question of the samples of one benchmark: does
# the whole confidence interval of the change lie above the limit? The
# interval is the one of Hodges and Lehmann, which goes with the rank-sum
# test: of all pairs of one base and one head sample it takes the change
# from the base sample to the head sample, sorts those changes, and cuts
# off as many at the low end as the level allows chance to produce. What
# is left starts at the least change the samples vouch for.
#
# It keeps to what every awk has: the runners' is mawk, a Mac's is the
# one true awk.

# rankOfBound returns which of the sorted changes is the lower end of the
# interval for n base and m head samples, or 0 when the samples are too
# few for the level.
#
# ways[i, j, u] counts the orders of i base and j head samples in which u
# pairs have the head sample below the base sample. All orders are
# equally likely when the two trees do not differ, so the counts give the
# chance of every u. The largest sample of an order is either a base
# sample, above all j head samples, or a head sample, above none.
function rankOfBound(n, m,    i, j, u, orders, below, rank) {
	if ((n, m) in bound) {
		return bound[n, m]
	}

	for (i = 0; i <= n; i++) {
		for (j = 0; j <= m; j++) {
			for (u = 0; u <= i * j; u++) {
				if (i == 0 || j == 0) {
					ways[i, j, u] = 1
				} else {
					ways[i, j, u] = ((u >= j) ? ways[i - 1, j, u - j] : 0) + ways[i, j - 1, u]
				}
			}
		}
	}

	orders = 0
	for (u = 0; u <= n * m; u++) {
		orders += ways[n, m, u]
	}

	below = 0
	rank = 0
	for (u = 0; u <= n * m; u++) {
		below += ways[n, m, u]
		if (below >= (1 - confidence) / 2 * orders) {
			rank = u

			break
		}
	}

	bound[n, m] = rank

	return rank
}

# smallest returns the rank-th smallest of values[1..total]. It reorders
# the values.
function smallest(values, total, rank,    i, j, least, kept) {
	for (i = 1; i <= rank; i++) {
		least = i
		for (j = i + 1; j <= total; j++) {
			if (values[j] < values[least]) {
				least = j
			}
		}

		kept = values[i]
		values[i] = values[least]
		values[least] = kept
	}

	return values[rank]
}

# median returns the median of the samples one side has.
function median(side, unit, key,    n, i, sorted) {
	n = samples[side, unit, key]
	for (i = 1; i <= n; i++) {
		sorted[i] = sample[side, unit, key, i]
	}

	if (n % 2 == 1) {
		return smallest(sorted, n, (n + 1) / 2)
	}

	return (smallest(sorted, n, n / 2) + smallest(sorted, n, n / 2 + 1)) / 2
}

# minimum returns the smallest sample one side has.
function minimum(side, unit, key,    n, i, low) {
	n = samples[side, unit, key]
	low = sample[side, unit, key, 1]
	for (i = 2; i <= n; i++) {
		if (sample[side, unit, key, i] < low) {
			low = sample[side, unit, key, i]
		}
	}

	return low
}

# certain returns the least change from base to head the samples vouch
# for: as a ratio of head to base when relative is set, as a difference
# otherwise.
function certain(unit, key, rank, relative,    n, m, i, j, total, changes) {
	n = samples["base", unit, key]
	m = samples["head", unit, key]

	total = 0
	for (i = 1; i <= n; i++) {
		for (j = 1; j <= m; j++) {
			if (relative) {
				changes[++total] = sample["head", unit, key, j] / sample["base", unit, key, i]
			} else {
				changes[++total] = sample["head", unit, key, j] - sample["base", unit, key, i]
			}
		}
	}

	return smallest(changes, total, rank)
}

# report files a finding: under the accepted ones when a pattern covers
# the benchmark, under the regressions otherwise.
function report(name, finding,    i) {
	for (i = 1; i <= accepted; i++) {
		if (name ~ patterns[i]) {
			printf "%s\n    accepted: %s\n", finding, reasons[i] > "accepted.txt"

			return
		}
	}

	print finding > "regressions.txt"
}

# judge holds one unit of one benchmark against its limit.
#
# Time and bytes are held to a limit in percent. Allocations are counted,
# not measured, so any growth the samples vouch for is a change in the
# code. Bytes are judged the same way where the base allocates nothing,
# since a share of nothing is no limit.
function judge(unit, label, limit, key,    rank, base, head, held, relative) {
	if (samples["base", unit, key] == 0 || samples["head", unit, key] == 0) {
		return
	}

	rank = rankOfBound(samples["base", unit, key], samples["head", unit, key])
	if (rank == 0) {
		unjudged[key] = 1

		return
	}

	relative = (unit != "allocs/op" && minimum("base", unit, key) > 0)
	held = certain(unit, key, rank, relative)

	if (relative) {
		held = (held - 1) * 100
		if (held <= limit) {
			return
		}
	} else if (held <= 0) {
		return
	}

	base = median("base", unit, key)
	head = median("head", unit, key)

	if (unit == "ns/op") {
		# benchstat prints times in seconds, and so does this.
		base /= 1e9
		head /= 1e9
	}

	if (relative) {
		report(names[key], sprintf("%s: %s went from %.4g to %.4g (%+.1f%% between the medians; at least +%.1f%% with %d%% confidence, limit +%s%%)", \
			names[key], label, base, head, (head - base) / base * 100, held, confidence * 100, limit))
	} else {
		report(names[key], sprintf("%s: %s went from %g to %g (at least +%g with %d%% confidence, limit +0)", \
			names[key], label, base, head, held, confidence * 100))
	}
}

FNR == 1 {
	FS = (FILENAME == "accepted-patterns.tsv") ? "\t" : " "
	$0 = $0
	pkg = ""
}

FILENAME == "accepted-patterns.tsv" {
	patterns[++accepted] = $1
	reasons[accepted] = $2

	next
}

FILENAME != "base.txt" && FILENAME != "head.txt" { next }

$1 == "pkg:" { pkg = $2; next }

# A line of a benchmark reads "BenchmarkName-8  1000  123.4 ns/op  0 B/op
# 0 allocs/op": after the name and the number of runs, values and their
# units in turn. The same name in two packages is two benchmarks.
$1 ~ /^Benchmark./ && NF >= 4 {
	side = (FILENAME == "base.txt") ? "base" : "head"
	key = pkg SUBSEP substr($1, 10)

	for (field = 3; field < NF; field += 2) {
		unit = $(field + 1)
		if (unit != "ns/op" && unit != "B/op" && unit != "allocs/op") {
			continue
		}

		if (!(key in names)) {
			names[key] = substr($1, 10)
			keys[++rows] = key
		}

		sample[side, unit, key, ++samples[side, unit, key]] = $field + 0
	}
}

END {
	# By unit, as benchstat's tables come.
	for (row = 1; row <= rows; row++) {
		judge("ns/op", "sec/op", slow, keys[row])
	}

	for (row = 1; row <= rows; row++) {
		judge("B/op", "B/op", grow, keys[row])
	}

	for (row = 1; row <= rows; row++) {
		judge("allocs/op", "allocs/op", 0, keys[row])
	}

	few = 0
	for (key in unjudged) {
		few++
	}

	if (few > 0) {
		printf "%d benchmarks have too few samples to be judged\n", few > "/dev/stderr"

		exit 3
	}
}
