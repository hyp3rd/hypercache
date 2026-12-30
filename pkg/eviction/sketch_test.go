package eviction

import (
	"strconv"
	"testing"

	cachev2 "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// newTestSketch returns a sketch for a shard that holds share keys and
// is as full as it gets.
func newTestSketch(share int) *frequencySketch {
	sketch := &frequencySketch{}

	sketch.resize(share)
	sketch.fit(share)

	return sketch
}

// TestSketch_CountsTheWritesOfAKey records one key over and over. Its
// estimate is the number of writes until the counters are full.
func TestSketch_CountsTheWritesOfAKey(t *testing.T) {
	t.Parallel()

	sketch := newTestSketch(1024)

	for write := 1; write <= 2*sketchCounterMax; write++ {
		want := min(write, sketchCounterMax)

		if got := sketch.record("the-key"); int(got) != want {
			t.Fatalf("write %d: the estimate is %d, want %d", write, got, want)
		}
	}

	if got := sketch.record("another-key"); got != 1 {
		t.Fatalf("a key written for the first time has the estimate %d, want 1", got)
	}
}

// TestSketch_NeverUnderestimatesWithinAPeriod writes as many keys as
// the sketch is sized for, each a known number of times, and reads the
// estimates back. A count-min sketch may report too much, when all the
// counters of a key are shared with others, and never too little; with
// the keys it is sized for, too much has to be the exception.
func TestSketch_NeverUnderestimatesWithinAPeriod(t *testing.T) {
	t.Parallel()

	const share = 4096

	var (
		sketch = newTestSketch(share)
		keys   = numberedKeys(share)
		// The last write of every key is made below, to read the
		// estimate; a key is written 1 to 6 times in total.
		writes = func(i int) int { return 1 + i%6 }
	)

	for i, key := range keys {
		for range writes(i) - 1 {
			sketch.record(key)
		}
	}

	overestimated := 0

	for i, key := range keys {
		got, want := int(sketch.record(key)), writes(i)

		if got < want {
			t.Fatalf("key %q was written %d times, the estimate is %d", key, want, got)
		}

		if got > want {
			overestimated++
		}
	}

	if overestimated > share/10 {
		t.Fatalf("%d of %d estimates are too high", overestimated, share)
	}

	t.Logf("%d of %d estimates are above the number of writes", overestimated, share)
}

// TestSketch_ForgetsWhatIsNoLongerWritten checks the halving. A key
// written often and then not at all loses its count as other keys are
// written, so that the sketch describes the recent past and not all of
// it.
func TestSketch_ForgetsWhatIsNoLongerWritten(t *testing.T) {
	t.Parallel()

	const share = 256

	sketch := newTestSketch(share)

	for range sketchCounterMax {
		sketch.record("once-popular")
	}

	period := sketchSampleFactor * len(sketch.table)

	// Four periods halve the count at least four times: 15, 7, 3, 1, 0.
	for i := range 4 * period {
		sketch.record("other-" + strconv.Itoa(i))
	}

	// What is left is what the other keys put into the counters they
	// share with this one, and the write that reads the estimate.
	if got := sketch.record("once-popular"); got > sketchCounterMax/2 {
		t.Fatalf("a key last written %d writes ago still has the estimate %d", 4*period, got)
	}
}

// TestSketch_KeepsWhatIsStillWritten is the other side of the halving:
// a key that is written all along keeps a high estimate.
func TestSketch_KeepsWhatIsStillWritten(t *testing.T) {
	t.Parallel()

	const share = 256

	sketch := newTestSketch(share)
	period := sketchSampleFactor * len(sketch.table)

	var estimate uint8

	for i := range 4 * period {
		sketch.record("other-" + strconv.Itoa(i))

		if i%16 == 0 {
			estimate = sketch.record("still-popular")
		}
	}

	if estimate < sketchCounterMax/2 {
		t.Fatalf("a key written once in sixteen writes has the estimate %d, want at least %d", estimate, sketchCounterMax/2)
	}
}

// TestSketch_GrowsWithTheKeysHeldUpToItsLimit follows the size of the
// table. Nothing is allocated before the first key, the table then
// keeps a word for every key held, and it stops at the size the shard's
// share of the capacity asks for, however many keys the shard holds.
func TestSketch_GrowsWithTheKeysHeldUpToItsLimit(t *testing.T) {
	t.Parallel()

	const share = 1000

	sketch := &frequencySketch{}
	sketch.resize(share)

	if sketch.table != nil {
		t.Fatalf("a sketch without keys has a table of %d words", len(sketch.table))
	}

	for _, held := range []int{1, 4, 5, 100, 600, 1000, 5000, 1 << 20} {
		sketch.fit(held)

		var (
			words = len(sketch.table)
			sized = sketchWordsPerKey * min(held, share)
		)

		// A power of two between the size asked for and twice that.
		if words < sized || words > 2*max(sized, sketchBlockWords) {
			t.Fatalf("with %d keys held and a share of %d the table has %d words", held, share, words)
		}

		if words&(words-1) != 0 || sketch.blockMask+1 != uint64(words/sketchBlockWords) {
			t.Fatalf("a table of %d words with block mask %#x", words, sketch.blockMask)
		}
	}

	if words := len(sketch.table); words != 2048 {
		t.Fatalf("the table ended with %d words, want 2048 for a share of %d", words, share)
	}
}

// TestSketch_GrowthStartsOver pins what happens to the counts when the
// table grows: they are dropped. Carried over to a larger table they
// would have to be copied into both halves, and would then count for
// keys that never touched them.
func TestSketch_GrowthStartsOver(t *testing.T) {
	t.Parallel()

	const (
		share = 4096
		early = 64
	)

	sketch := &frequencySketch{}

	sketch.resize(share)
	sketch.fit(early)

	keys := numberedKeys(early)

	for _, key := range keys {
		for range 5 {
			sketch.record(key)
		}
	}

	// As long as the table is large enough for the keys held it stays
	// as it is.
	sketch.fit(early)

	if got := sketch.record(keys[0]); got != 6 {
		t.Fatalf("the estimate is %d after six writes, want 6", got)
	}

	sketch.fit(early + 1)

	if want := sketchWordsPerKey * 2 * early; len(sketch.table) != want {
		t.Fatalf("the table has %d words after growing, want %d", len(sketch.table), want)
	}

	for _, key := range keys {
		if got := sketch.record(key); got != 1 {
			t.Fatalf("key %q has the estimate %d in a table that has just grown, want 1", key, got)
		}
	}
}

// TestSketch_WithoutAShareKeepsNothing covers a tracker that was not
// told a capacity: there is nothing to size the sketch by, so it holds
// no counters and reports no estimate.
func TestSketch_WithoutAShareKeepsNothing(t *testing.T) {
	t.Parallel()

	for _, share := range []int{0, -1} {
		sketch := &frequencySketch{}

		sketch.resize(share)
		sketch.fit(10_000)

		for range 20 {
			if got := sketch.record("key"); got != 0 {
				t.Fatalf("share %d: the estimate is %d, want none", share, got)
			}
		}

		if sketch.table != nil {
			t.Fatalf("share %d: the sketch allocated %d words", share, len(sketch.table))
		}
	}
}

// TestSketch_ResizeToASmallerShareStartsOver shrinks the share. The
// table must not stay larger than the new share allows.
func TestSketch_ResizeToASmallerShareStartsOver(t *testing.T) {
	t.Parallel()

	sketch := newTestSketch(4096)

	for range 5 {
		sketch.record("key")
	}

	sketch.resize(100)
	sketch.fit(4096)

	if words := len(sketch.table); words != 256 {
		t.Fatalf("after shrinking to a share of 100 the table has %d words, want 256", words)
	}

	if got := sketch.record("key"); got != 1 {
		t.Fatalf("the estimate after starting over is %d, want 1", got)
	}

	// A larger share keeps what is there and leaves room to grow.
	sketch.resize(1 << 16)

	if got := sketch.record("key"); got != 2 {
		t.Fatalf("the estimate after raising the share is %d, want 2", got)
	}
}

// TestSketch_FullCountersDoNotBringTheHalvingCloser writes one key far
// more often than its counters can count. Those writes say nothing new
// and must not use up the sample period: a few keys written all the
// time would otherwise halve away what is known about all the others.
func TestSketch_FullCountersDoNotBringTheHalvingCloser(t *testing.T) {
	t.Parallel()

	sketch := newTestSketch(64)
	period := sketchSampleFactor * len(sketch.table)

	for range 4 {
		sketch.record("quiet")
	}

	for range 20 * period {
		sketch.record("written-all-the-time")
	}

	if got := sketch.record("quiet"); got != 5 {
		t.Fatalf("after %d writes of another key the estimate of a key written five times is %d, want 5", 20*period, got)
	}
}

// overestimated records every key once, in a sketch sized for a share
// of them, and returns how many it takes for a key written more than
// once.
func overestimated(keys []string, share int) int {
	sketch := newTestSketch(share)
	count := 0

	for _, key := range keys {
		if sketch.record(key) > 1 {
			count++
		}
	}

	return count
}

// TestSketch_KeysOfOneShardSpreadLikeAnyOthers checks the reason the
// sketch scrambles the hash. A tracker sends a key to a shard by a few
// bits of the hash the sketch uses as well, so all keys a sketch ever
// sees agree in those bits. They must still spread over the counters
// the way arbitrary keys do: the sketch of a shard may not be worse
// than a sketch that sees all keys.
//
// The sketches are sized for a fraction of the keys, so that counters
// are shared often enough for the two numbers to be compared. Taken
// unscrambled, the hash makes all keys of a shard that fall into one
// block share one of their four counters, and two to three times as
// many of them are overestimated.
func TestSketch_KeysOfOneShardSpreadLikeAnyOthers(t *testing.T) {
	t.Parallel()

	const (
		keys   = 1 << 14
		shards = testShards
	)

	var (
		anyShard = make([]string, 0, keys)
		oneShard = make([]string, 0, keys)
	)

	for i := 0; len(oneShard) < keys; i++ {
		key := "key-" + strconv.Itoa(i)

		if len(anyShard) < keys {
			anyShard = append(anyShard, key)
		}

		if cachev2.Hash(key)%shards == 0 {
			oneShard = append(oneShard, key)
		}
	}

	for _, fraction := range []int{4, 8} {
		arbitrary, sameShard := overestimated(anyShard, keys/fraction), overestimated(oneShard, keys/fraction)

		t.Logf("%d keys written once, sketch sized for 1/%d of them: %d arbitrary keys and %d keys of one shard are overestimated",
			keys, fraction, arbitrary, sameShard)

		if arbitrary == 0 || 2*sameShard > 3*arbitrary {
			t.Errorf("sized for 1/%d of the keys, the sketch overestimates %d of %d keys of one shard, against %d of as many arbitrary keys",
				fraction, sameShard, keys, arbitrary)
		}
	}
}
