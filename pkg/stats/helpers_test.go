package stats

import (
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/hyp3rd/hypercache/internal/constants"
)

// floatTolerance absorbs the rounding of the few float64 operations a
// statistic takes; the expected values of the tests are otherwise exact.
const floatTolerance = 1e-9

// recordSamples records values, in order, as samples of the histogram named
// constants.StatHistogram.
func recordSamples(c *HistogramStatsCollector, values ...int64) {
	for _, value := range values {
		c.Histogram(constants.StatHistogram, value)
	}
}

// sequence returns the integers from first to last inclusive.
func sequence(first, last int64) []int64 {
	values := make([]int64, 0, last-first+1)
	for value := first; value <= last; value++ {
		values = append(values, value)
	}

	return values
}

// statOf returns the snapshot GetStats reports under key and fails the test
// when there is none.
func statOf(t *testing.T, c *HistogramStatsCollector, key string) *Stat {
	t.Helper()

	snapshot, ok := c.GetStats()[key]
	require.True(t, ok, "no statistic is reported under %q", key)
	require.NotNil(t, snapshot)

	return snapshot
}

// watcher runs a check over and over next to the code under test.
type watcher struct {
	done      chan struct{}
	complaint chan string
	running   sync.WaitGroup
}

// startWatching calls check on another goroutine until stop is called. A
// check that returns a complaint ends the watch.
func startWatching(check func() string) *watcher {
	w := &watcher{done: make(chan struct{}), complaint: make(chan string, 1)}

	w.running.Go(func() {
		for {
			select {
			case <-w.done:
				return
			default:
			}

			if complaint := check(); complaint != "" {
				w.complaint <- complaint

				return
			}
		}
	})

	return w
}

// stop ends the watch and returns the complaint of the check that ended it,
// or the empty string when every check passed.
func (w *watcher) stop() string {
	close(w.done)
	w.running.Wait()

	select {
	case complaint := <-w.complaint:
		return complaint
	default:
		return ""
	}
}
