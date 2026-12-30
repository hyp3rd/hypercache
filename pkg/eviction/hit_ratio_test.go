package eviction

import (
	"container/heap"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// traceRandom generates the pseudo-random numbers of the synthetic
// traces: three shifts and a multiplication per number. A trace has to
// be the same on every run and on every machine, so that the hit ratios
// it yields can be compared between changes of the algorithms.
type traceRandom struct {
	state uint64
}

// next returns the next 64 random bits.
func (r *traceRandom) next() uint64 {
	const (
		firstShift  = 12
		secondShift = 25
		thirdShift  = 27
		scramble    = 0x2545F4914F6CDD1D
	)

	r.state ^= r.state >> firstShift
	r.state ^= r.state << secondShift
	r.state ^= r.state >> thirdShift

	return r.state * scramble
}

// unit returns a number in [0, 1).
func (r *traceRandom) unit() float64 {
	const (
		mantissaBits = 53
		wordBits     = 64
	)

	return float64(r.next()>>(wordBits-mantissaBits)) / (1 << mantissaBits)
}

// zipf draws ranks with a probability that falls off as one over the
// rank: rank 0 is drawn twice as often as rank 1, three times as often
// as rank 2, and so on. It is the usual stand-in for the popularity of
// the keys of a cache.
type zipf struct {
	// reach holds, for every rank, the probability of drawing that rank
	// or a lower one.
	reach []float64
}

func newZipf(ranks int) *zipf {
	reach := make([]float64, ranks)
	total := 0.0

	for rank := range reach {
		total += 1 / float64(rank+1)

		reach[rank] = total
	}

	for rank := range reach {
		reach[rank] /= total
	}

	return &zipf{reach: reach}
}

func (z *zipf) draw(rng *traceRandom) int {
	rank, _ := slices.BinarySearch(z.reach, rng.unit())

	return min(rank, len(z.reach)-1)
}

// The dimensions of the hit-ratio traces. They are small, so that the
// test stays quick under the race detector; the relations it asserts
// hold the same with ten times the keys and requests.
const (
	// ratioCapacity is the number of keys the simulated cache holds.
	ratioCapacity = 500
	// ratioUniverse is the number of different keys of the Zipf traces.
	ratioUniverse = 20 * ratioCapacity
	// ratioRequests is the length of a trace.
	ratioRequests = 100_000
	// ratioShift is the number of requests after which the shifting
	// trace moves the popularity to other keys.
	ratioShift = ratioRequests / 8
	// ratioHotKeys is the size of the hot set of the scan trace.
	ratioHotKeys = 2 * ratioCapacity
	// ratioScanEvery is the number of requests from one scan of the
	// scan trace to the next, and ratioScanLength the number of keys a
	// scan requests: two fifths of the trace, in runs that are two
	// fifths of the cache long.
	ratioScanEvery  = ratioCapacity
	ratioScanLength = 2 * ratioScanEvery / 5
	// ratioSeed starts the generator of every trace.
	ratioSeed = 0x9E3779B97F4A7C15
)

// ratioTrace is a sequence of requested keys.
type ratioTrace struct {
	name string
	keys []string
}

// ratioTraces builds the traces the algorithms are compared on.
//
//   - zipf: the popularity of the keys never changes.
//   - shifting: the same popularity, handed to other keys every
//     ratioShift requests. What was hot is cold afterwards.
//   - scans: a popular set of keys twice the size of the cache,
//     interrupted at regular intervals by a sequential scan: a run of
//     keys that are requested once, one after the other, and never
//     again. The scans make up two fifths of the trace.
func ratioTraces() []ratioTrace {
	popularity := newZipf(ratioUniverse)
	hot := newZipf(ratioHotKeys)

	static := &traceRandom{state: ratioSeed}
	shifting := &traceRandom{state: ratioSeed + 1}
	scans := &traceRandom{state: ratioSeed + 2}

	return []ratioTrace{
		buildTrace("zipf", func(int) string {
			return "z" + strconv.Itoa(popularity.draw(static))
		}),
		buildTrace("shifting", func(request int) string {
			// Each phase moves every rank on by a stride that shares no
			// factor with the universe, so the hot keys of one phase are
			// spread over the cold ones of the next.
			const stride = 7919

			phase := request / ratioShift

			return "s" + strconv.Itoa((popularity.draw(shifting)+phase*stride)%ratioUniverse)
		}),
		buildTrace("scans", func(request int) string {
			if request%ratioScanEvery < ratioScanLength {
				return "scan" + strconv.Itoa(request)
			}

			return "h" + strconv.Itoa(hot.draw(scans))
		}),
	}
}

func buildTrace(name string, next func(request int) string) ratioTrace {
	keys := make([]string, ratioRequests)
	for request := range keys {
		keys[request] = next(request)
	}

	return ratioTrace{name: name, keys: keys}
}

// ratioCache is a cache as far as a hit ratio is concerned: it holds
// keys up to a capacity.
type ratioCache interface {
	// holds reports whether key is held, without counting as a write.
	holds(key string) bool
	// write records a write of key and makes room for it.
	write(key string) bool
}

// plainEntry is one key of plainLFU.
type plainEntry struct {
	key   string
	count uint64
	stamp uint64
	// at is the place of the entry in the heap.
	at int
}

// plainOrder is a heap of the keys of plainLFU with the key that is
// evicted next on top: the one with the lowest count, and among those
// the one written longest ago.
type plainOrder []*plainEntry

func (o *plainOrder) Len() int { return len(*o) }

func (o *plainOrder) Less(i, j int) bool {
	first, second := (*o)[i], (*o)[j]
	if first.count != second.count {
		return first.count < second.count
	}

	return first.stamp < second.stamp
}

func (o *plainOrder) Swap(i, j int) {
	order := *o

	order[i], order[j] = order[j], order[i]
	order[i].at = i
	order[j].at = j
}

func (o *plainOrder) Push(x any) {
	entry, ok := x.(*plainEntry)
	if !ok {
		return
	}

	entry.at = len(*o)
	*o = append(*o, entry)
}

func (o *plainOrder) Pop() any {
	var (
		order = *o
		last  = len(order) - 1
		entry = order[last]
	)

	order[last] = nil
	*o = order[:last]

	return entry
}

// plainLFU evicts the key with the lowest count of writes, the oldest
// among equals, and never ages a count. It is what "lfu" was before it
// aged, kept here as the yardstick for what aging buys.
type plainLFU struct {
	capacity int
	stamp    uint64
	entries  map[string]*plainEntry
	order    plainOrder
}

func newPlainLFU(capacity int) *plainLFU {
	return &plainLFU{capacity: capacity, entries: make(map[string]*plainEntry, capacity+1)}
}

func (c *plainLFU) holds(key string) bool {
	_, ok := c.entries[key]

	return ok
}

func (c *plainLFU) write(key string) bool {
	c.stamp++

	entry, held := c.entries[key]
	if held {
		entry.count++

		entry.stamp = c.stamp

		heap.Fix(&c.order, entry.at)

		return true
	}

	entry = &plainEntry{key: key, count: 1, stamp: c.stamp}
	c.entries[key] = entry

	heap.Push(&c.order, entry)

	if len(c.entries) > c.capacity {
		victim, ok := heap.Pop(&c.order).(*plainEntry)
		if ok {
			delete(c.entries, victim.key)
		}
	}

	return false
}

// The two ways an application uses a cache.
const (
	// cacheAside: a request that finds its key reads it, and writes
	// nothing; a request that misses writes the key. The algorithm sees
	// a key once per stay in the cache.
	cacheAside = "cache-aside"
	// writeThrough: every request writes its key.
	writeThrough = "write-through"
)

// hitRatio replays a trace against a cache and returns the share of the
// requests that found their key, in percent.
func hitRatio(cache ratioCache, trace ratioTrace, form string) float64 {
	hits := 0

	for _, key := range trace.keys {
		switch {
		case form == writeThrough:
			if cache.write(key) {
				hits++
			}

		case cache.holds(key):
			hits++

		default:
			cache.write(key)
		}
	}

	const percent = 100

	return percent * float64(hits) / float64(len(trace.keys))
}

// plainName is the row of the table that is not an algorithm of the
// package: plainLFU.
const plainName = "lfu, no aging"

// ratioAlgorithms are the rows of the hit-ratio table.
func ratioAlgorithms() []string {
	return []string{AlgorithmLRU, AlgorithmClock, AlgorithmLFU, plainName, AlgorithmCAWOLFU, AlgorithmARC}
}

// ratioTable holds a hit ratio for every algorithm, trace and form.
type ratioTable map[string]float64

func ratioCell(algorithm, trace, form string) string {
	return algorithm + "/" + trace + "/" + form
}

// measureRatios replays every trace in both forms against every
// algorithm of the package, on a tracker with the given number of
// shards, and adds the ratios to the table.
func measureRatios(t *testing.T, table ratioTable, traces []ratioTrace, shards int) {
	t.Helper()

	for _, trace := range traces {
		for _, form := range ratioForms() {
			for _, algorithm := range shippedAlgorithms() {
				cache := newTrackedCache(t, algorithm, shards, ratioCapacity)

				table[ratioCell(algorithm, trace.name, form)] = hitRatio(cache, trace, form)
			}
		}
	}
}

// measurePlainRatios replays every trace in both forms against the
// count that does not age. It runs on no tracker, so its ratios are the
// same whatever the number of shards.
func measurePlainRatios(traces []ratioTrace) ratioTable {
	table := make(ratioTable)

	for _, trace := range traces {
		for _, form := range ratioForms() {
			table[ratioCell(plainName, trace.name, form)] = hitRatio(newPlainLFU(ratioCapacity), trace, form)
		}
	}

	return table
}

// String lays the table out with one row per algorithm.
func (r ratioTable) String() string {
	var out strings.Builder

	traces, forms := ratioTraceNames(), ratioForms()

	fmt.Fprintf(&out, "%-14s", "hit ratio %")

	for _, trace := range traces {
		for _, form := range forms {
			fmt.Fprintf(&out, " | %-22s", trace+", "+form)
		}
	}

	out.WriteByte('\n')

	for _, algorithm := range ratioAlgorithms() {
		fmt.Fprintf(&out, "%-14s", algorithm)

		for _, trace := range traces {
			for _, form := range forms {
				fmt.Fprintf(&out, " | %22.1f", r.of(algorithm, trace, form))
			}
		}

		out.WriteByte('\n')
	}

	return out.String()
}

func (r ratioTable) of(algorithm, trace, form string) float64 {
	return r[ratioCell(algorithm, trace, form)]
}

// TestHitRatio_OnSyntheticTraces replays three synthetic traces against
// every algorithm, in the two ways an application uses a cache, and
// logs the hit ratios. The traces are generated from fixed seeds, so
// the numbers are the same on every run.
//
// What it asserts are relations between the algorithms that are the
// reason to have them, each with a margin wide enough that a small
// change of an algorithm does not trip it. The exact numbers are in the
// log: run the test with -v to see them.
func TestHitRatio_OnSyntheticTraces(t *testing.T) {
	t.Parallel()

	var (
		traces = ratioTraces()
		plain  = measurePlainRatios(traces)
	)

	// One shard orders all keys exactly, 32 is what a cache uses unless
	// told otherwise. With 32, each shard runs its algorithm on a
	// thirty-second of the capacity.
	for _, shards := range []int{1, testShards} {
		t.Run("shards="+strconv.Itoa(shards), func(t *testing.T) {
			t.Parallel()

			table := maps.Clone(plain)

			measureRatios(t, table, traces, shards)

			t.Logf("capacity %d, %d shards, %d requests per trace\n%v", ratioCapacity, shards, ratioRequests, table)

			requireNoCollapse(t, table)
			requireArrivalOrderWhenCacheAside(t, table, shards)
			requireFrequencyMemoryPays(t, table)
			requireAgingPays(t, table)
			requireScanResistance(t, table)
		})
	}
}

// ratioTraceNames and ratioForms are the columns of the table.
func ratioTraceNames() []string { return []string{"zipf", "shifting", "scans"} }

func ratioForms() []string { return []string{cacheAside, writeThrough} }

// requireNoCollapse holds every algorithm of the package, on every
// trace and in both forms, to within two points of "lru". An algorithm
// may not pay off on a workload; it must not turn against it.
func requireNoCollapse(t *testing.T, table ratioTable) {
	t.Helper()

	const tolerated = 2.0

	for _, trace := range ratioTraceNames() {
		for _, form := range ratioForms() {
			baseline := table.of(AlgorithmLRU, trace, form)

			for _, algorithm := range shippedAlgorithms() {
				if got := table.of(algorithm, trace, form); got < baseline-tolerated {
					t.Errorf("%s on %s, %s: hit ratio %.1f%%, more than %.0f points below lru at %.1f%%",
						algorithm, trace, form, got, tolerated, baseline)
				}
			}
		}
	}
}

// requireArrivalOrderWhenCacheAside pins what follows from the
// algorithms seeing writes only. An application that reads through the
// cache writes a key once per stay, so recency of writes, a count of
// writes and a second chance for keys written again all have nothing to
// go by: "lru", "clock" and "lfu" evict in the order the keys arrived
// and score the same.
//
// So does "arc" when it runs as one instance. Every key it holds was
// written once, those keys fill its whole share, and the paper keeps no
// ghost of a key evicted in that state, so it never learns that a key
// came back. With several shards it does better than arrival order:
// the shards that hold less than their share at the moment have room
// for ghosts, and a key that returns to one of them is kept apart from
// the keys written once from then on.
func requireArrivalOrderWhenCacheAside(t *testing.T, table ratioTable, shards int) {
	t.Helper()

	inArrivalOrder := []string{AlgorithmClock, AlgorithmLFU, plainName}
	if shards == 1 {
		inArrivalOrder = append(inArrivalOrder, AlgorithmARC)
	}

	for _, trace := range ratioTraceNames() {
		baseline := table.of(AlgorithmLRU, trace, cacheAside)

		for _, algorithm := range inArrivalOrder {
			if got := table.of(algorithm, trace, cacheAside); got != baseline {
				t.Errorf("%s on %s, %s: hit ratio %.3f%%, lru has %.3f%%; both should evict in arrival order",
					algorithm, trace, cacheAside, got, baseline)
			}
		}

		if got := table.of(AlgorithmARC, trace, cacheAside); shards > 1 && got <= baseline {
			t.Errorf("arc on %s, %s, with %d shards: hit ratio %.1f%%, want more than the %.1f%% of arrival order",
				trace, cacheAside, shards, got, baseline)
		}
	}
}

// requireFrequencyMemoryPays is the reason "cawolfu" exists: where the
// others fall back to arrival order, it still tells the keys that come
// back from those that do not.
func requireFrequencyMemoryPays(t *testing.T, table ratioTable) {
	t.Helper()

	const gain = 1.0

	for _, trace := range ratioTraceNames() {
		got, baseline := table.of(AlgorithmCAWOLFU, trace, cacheAside), table.of(AlgorithmLRU, trace, cacheAside)
		if got < baseline+gain {
			t.Errorf("cawolfu on %s, %s: hit ratio %.1f%%, want at least %.0f point above the %.1f%% of arrival order",
				trace, cacheAside, got, gain, baseline)
		}
	}

	// When every request writes, counting pays for all three algorithms
	// that count.
	const counted = 2.0

	baseline := table.of(AlgorithmLRU, "zipf", writeThrough)

	for _, algorithm := range []string{AlgorithmLFU, AlgorithmCAWOLFU, AlgorithmARC} {
		if got := table.of(algorithm, "zipf", writeThrough); got < baseline+counted {
			t.Errorf("%s on zipf, %s: hit ratio %.1f%%, want at least %.0f points above lru at %.1f%%",
				algorithm, writeThrough, got, counted, baseline)
		}
	}
}

// requireAgingPays compares "lfu" with a count that never ages on the
// trace whose popular keys change. Without aging, the keys that were
// popular first keep their place and leave no room for those that are
// popular now.
func requireAgingPays(t *testing.T, table ratioTable) {
	t.Helper()

	const gain = 15.0

	aged, plain := table.of(AlgorithmLFU, "shifting", writeThrough), table.of(plainName, "shifting", writeThrough)
	if aged < plain+gain {
		t.Errorf("lfu on shifting, %s: hit ratio %.1f%%, want at least %.0f points above the %.1f%% of a count that does not age",
			writeThrough, aged, gain, plain)
	}
}

// requireScanResistance checks that keys in steady use survive runs of
// keys that are written once: "arc" and the algorithms that count must
// do clearly better than recency, which lets every such run push
// popular keys out.
func requireScanResistance(t *testing.T, table ratioTable) {
	t.Helper()

	baseline := table.of(AlgorithmLRU, "scans", writeThrough)

	for algorithm, gain := range map[string]float64{AlgorithmARC: 4, AlgorithmLFU: 2, AlgorithmCAWOLFU: 2} {
		if got := table.of(algorithm, "scans", writeThrough); got < baseline+gain {
			t.Errorf("%s on scans, %s: hit ratio %.1f%%, want at least %.0f points above lru at %.1f%%",
				algorithm, writeThrough, got, gain, baseline)
		}
	}
}
