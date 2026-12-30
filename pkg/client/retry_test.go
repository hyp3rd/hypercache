package client

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// failingFirst returns a handler that refuses its first n requests as
// draining and serves every one after them.
func failingFirst(n int64) scriptedHandler { return drainingFirst(n, answerOK) }

// drainingFirst returns a handler that refuses its first n requests as
// draining and hands every one after them to then.
func drainingFirst(n int64, then scriptedHandler) scriptedHandler {
	var seen atomic.Int64

	return func(r *http.Request) (*http.Response, error) {
		if seen.Add(1) <= n {
			return answerDraining(r)
		}

		return then(r)
	}
}

// arrivalLog notes when the requests to one host arrived, on the clock
// of the bubble the test runs in.
type arrivalLog struct {
	mu    sync.Mutex
	times []time.Time
}

// record wraps next so that every request it answers is noted first.
func (l *arrivalLog) record(next scriptedHandler) scriptedHandler {
	return func(r *http.Request) (*http.Response, error) {
		l.mu.Lock()

		l.times = append(l.times, time.Now())

		l.mu.Unlock()

		return next(r)
	}
}

// gaps returns the time between each request and the one before it.
func (l *arrivalLog) gaps() []time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()

	out := make([]time.Duration, 0, len(l.times))
	for i := 1; i < len(l.times); i++ {
		out = append(out, l.times[i].Sub(l.times[i-1]))
	}

	return out
}

// refusingPair builds a client of two endpoints that both refuse every
// request as draining, the way the nodes of a cluster do while all of
// them restart.
func refusingPair(t *testing.T, opts ...Option) (*scriptedTransport, *Client) {
	t.Helper()

	st := newScriptedTransport()
	st.handle(hostFirst, answerDraining)
	st.handle(hostOther, answerDraining)

	return st, newScriptedClient(t, st, &http.Client{}, twoSeeds(), opts...)
}

// requireWalks checks how many times each of the two endpoints was
// asked: once per walk.
func requireWalks(t *testing.T, st *scriptedTransport, want int) {
	t.Helper()

	if st.count(hostFirst) != want || st.count(hostOther) != want {
		t.Fatalf("the endpoints were asked %d and %d times, want %d walks over both",
			st.count(hostFirst), st.count(hostOther), want)
	}
}

// requireEveryEndpointDraining checks the error of a call no walk of
// which was served: the failure of every endpoint, as before retries.
func requireEveryEndpointDraining(t *testing.T, err error) {
	t.Helper()

	if !errors.Is(err, ErrAllEndpointsFailed) || !errors.Is(err, ErrDraining) {
		t.Fatalf("want every endpoint draining, got %v", err)
	}

	_, answered := errors.AsType[*StatusError](err)
	if !answered {
		t.Fatalf("the endpoints' answers are not reachable in %v", err)
	}
}

// TestRetry_SecondWalkServesTheCall pins the reason for retrying: every
// endpoint fails when the call arrives, as during a restart of the whole
// cluster or a blip of the network, and answers a moment later. The call
// waits that moment and succeeds instead of failing.
func TestRetry_SecondWalkServesTheCall(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st := newScriptedTransport()
		st.handle(hostFirst, failingFirst(1))
		st.handle(hostOther, failingFirst(1))

		c := newScriptedClient(t, st, &http.Client{}, twoSeeds())
		defer closeClient(t, c)

		start := time.Now()

		_, err := c.Identity(context.Background())
		if err != nil {
			t.Fatalf("a call whose second walk is served: %v", err)
		}

		if got := st.count(hostFirst) + st.count(hostOther); got != 3 {
			t.Errorf("the endpoints received %d requests, want 3: both on the first walk, one on the second", got)
		}

		if elapsed := time.Since(start); elapsed < defaultRetryBackoff/2 || elapsed > defaultRetryBackoff {
			t.Errorf("the call took %v, want one wait between %v and %v", elapsed, defaultRetryBackoff/2, defaultRetryBackoff)
		}

		// The endpoints are back in good standing: the next call is served
		// at once by the first one it asks.
		start = time.Now()

		mustServe(t, c, 1)

		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("the call after the retry took %v", elapsed)
		}
	})
}

// TestRetry_WalksAreBoundedByTheOption pins how often a call goes over
// the endpoints when none ever serves it: once, plus the retries the
// option allows, and the error is still the failure of every endpoint.
func TestRetry_WalksAreBoundedByTheOption(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		opts  []Option
		walks int
	}{
		{"default", nil, 1 + defaultRetries},
		{"five retries", []Option{WithRetry(5, 10*time.Millisecond)}, 6},
		{"one retry", []Option{WithRetry(1, time.Second)}, 2},
		{"disabled", []Option{WithRetry(0, 0)}, 1},
		{"the last option stands", []Option{WithRetry(5, time.Second), WithRetry(0, 0)}, 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				st, c := refusingPair(t, tc.opts...)
				defer closeClient(t, c)

				start := time.Now()

				_, err := c.Get(context.Background(), "k")

				requireEveryEndpointDraining(t, err)
				requireWalks(t, st, tc.walks)

				if elapsed := time.Since(start); tc.walks == 1 && elapsed != 0 {
					t.Errorf("a call without retries took %v", elapsed)
				}
			})
		})
	}
}

// TestRetry_LastWalkIsTheOneReported pins what the error of a call says
// when no walk was served: what every endpoint answered the last time it
// was asked. The walks before it are history; an error that added them
// up would name each endpoint once per walk and blame the cluster for a
// state it is no longer in.
func TestRetry_LastWalkIsTheOneReported(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		// Both endpoints are draining on the first walk and broken on
		// every walk after it.
		broken := answerError(http.StatusInternalServerError, codeInternal)

		st := newScriptedTransport()
		st.handle(hostFirst, drainingFirst(1, broken))
		st.handle(hostOther, drainingFirst(1, broken))

		c := newScriptedClient(t, st, &http.Client{}, twoSeeds())
		defer closeClient(t, c)

		_, err := c.Get(context.Background(), "k")
		if !errors.Is(err, ErrAllEndpointsFailed) || !errors.Is(err, ErrInternal) {
			t.Fatalf("want the failure of every endpoint on the last walk, got %v", err)
		}

		if errors.Is(err, ErrDraining) || !strings.Contains(err.Error(), "(2 tried)") {
			t.Errorf("the error reports more than the last walk over the two endpoints: %v", err)
		}

		requireWalks(t, st, 1+defaultRetries)
	})
}

// TestRetry_WaitsDoubleUpToTheCap pins the pauses between walks: the
// configured backoff before the first retry, twice as long before each
// further one, never more than the cap, and each of them shortened by
// at most half.
func TestRetry_WaitsDoubleUpToTheCap(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const backoff = 100 * time.Millisecond

		nominal := []time.Duration{backoff, 2 * backoff, 4 * backoff, 8 * backoff, maxRetryBackoff, maxRetryBackoff}
		arrivals := &arrivalLog{}

		st := newScriptedTransport()
		st.handle(hostFirst, arrivals.record(answerDraining))
		st.handle(hostOther, answerDraining)

		c := newScriptedClient(t, st, &http.Client{}, twoSeeds(), WithRetry(len(nominal), backoff))
		defer closeClient(t, c)

		_, err := c.Get(context.Background(), "k")

		requireEveryEndpointDraining(t, err)

		gaps := arrivals.gaps()
		if len(gaps) != len(nominal) {
			t.Fatalf("the call waited %d times, want %d", len(gaps), len(nominal))
		}

		for i, gap := range gaps {
			if gap < nominal[i]/2 || gap > nominal[i] {
				t.Errorf("wait %d was %v, want between %v and %v", i+1, gap, nominal[i]/2, nominal[i])
			}
		}
	})
}

// TestRetry_WaitsAreSpread pins the jitter: callers that fail together
// do not come back together. Over many calls the waits differ from one
// another and cover the range they are drawn from.
func TestRetry_WaitsAreSpread(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const (
			backoff = 100 * time.Millisecond
			calls   = 200
		)

		_, c := refusingPair(t, WithRetry(1, backoff))
		defer closeClient(t, c)

		// A fixed starting point makes the run repeatable: inside the
		// bubble the clock is the same every time.
		c.rotation.Store(0)

		seen := map[time.Duration]struct{}{}
		shortest, longest := backoff, time.Duration(0)

		for range calls {
			start := time.Now()

			_, err := c.Get(context.Background(), "k")

			requireEveryEndpointDraining(t, err)

			wait := time.Since(start)
			if wait < backoff/2 || wait > backoff {
				t.Fatalf("a wait of %v, want between %v and %v", wait, backoff/2, backoff)
			}

			seen[wait] = struct{}{}
			shortest, longest = min(shortest, wait), max(longest, wait)
		}

		if len(seen) < calls*9/10 {
			t.Errorf("%d calls waited for only %d different lengths of time", calls, len(seen))
		}

		if shortest > backoff*6/10 || longest < backoff*9/10 {
			t.Errorf("the waits range from %v to %v, want them spread between %v and %v", shortest, longest, backoff/2, backoff)
		}
	})
}

// spreadOf asks for a spread of up to limit once per caller and returns
// how many different ones came back and how many fell into each quarter
// of the range. It fails the test on a spread outside the range.
func spreadOf(t *testing.T, c *Client, limit time.Duration, callers int) (int, [4]int) {
	t.Helper()

	seen := map[time.Duration]struct{}{}

	var quarters [4]int

	for range callers {
		spread := c.scatter(limit)
		if spread < 0 || spread > limit {
			t.Fatalf("a spread of %v, want between 0 and %v", spread, limit)
		}

		seen[spread] = struct{}{}
		quarters[min(len(quarters)-1, int(spread*time.Duration(len(quarters))/limit))]++
	}

	return len(seen), quarters
}

// TestRetry_CallersFailingInTheSameInstantAreSpread pins the case the
// jitter exists for: many callers reach their wait at the same reading
// of the clock, so only the counter tells them apart, and their waits
// still cover the whole range evenly.
func TestRetry_CallersFailingInTheSameInstantAreSpread(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const (
			limit   = 50 * time.Millisecond
			callers = 2000
		)

		_, c := refusingPair(t)
		defer closeClient(t, c)

		// Nothing sleeps here, so the bubble's clock stands still.
		c.rotation.Store(0)

		distinct, quarters := spreadOf(t, c, limit, callers)
		if distinct < callers*9/10 {
			t.Errorf("%d callers were spread over only %d different waits", callers, distinct)
		}

		even := callers / len(quarters)

		for i, share := range quarters {
			if share < even*8/10 || share > even*12/10 {
				t.Errorf("quarter %d of the range holds %d of %d callers, want about %d: %v", i+1, share, callers, even, quarters)
			}
		}

		if got := c.scatter(0); got != 0 {
			t.Errorf("a spread of %v over no range at all", got)
		}
	})
}

// TestRetry_DeadlineCloserThanTheWaitEndsTheCall pins that a call does
// not sleep into a timeout it can see coming: when its deadline falls
// before the next walk could start, it returns the failure it has, at
// once, and not a deadline error later.
func TestRetry_DeadlineCloserThanTheWaitEndsTheCall(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st, c := refusingPair(t)
		defer closeClient(t, c)

		ctx, cancel := context.WithTimeout(context.Background(), defaultRetryBackoff/4)
		defer cancel()

		start := time.Now()

		_, err := c.Get(ctx, "k")

		requireEveryEndpointDraining(t, err)
		requireWalks(t, st, 1)

		if errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("the call reports its deadline, which had not passed: %v", err)
		}

		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("the call returned after %v, want at once", elapsed)
		}
	})
}

// TestRetry_DeadlineWithRoomForTheWaitsDoesNotEndTheCall is the other
// side: a deadline far enough away leaves the retries alone.
func TestRetry_DeadlineWithRoomForTheWaitsDoesNotEndTheCall(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st, c := refusingPair(t)
		defer closeClient(t, c)

		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		_, err := c.Get(ctx, "k")

		requireEveryEndpointDraining(t, err)
		requireWalks(t, st, 1+defaultRetries)
	})
}

// TestRetry_CancellationEndsTheWaitAtOnce pins that the caller's context
// bounds the pause between walks as it bounds an attempt: cancelling it
// ends the call there, with the context's error, and no further walk.
func TestRetry_CancellationEndsTheWaitAtOnce(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st, c := refusingPair(t)
		defer closeClient(t, c)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		result := make(chan error, 1)
		start := time.Now()

		go func() {
			_, err := c.Get(ctx, "k")
			result <- err
		}()

		// Wait returns when the call can make no progress by itself: every
		// endpoint has refused it once and it is pausing before a retry.
		synctest.Wait()
		requireWalks(t, st, 1)
		cancel()

		err := <-result
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a call cancelled while it waits to retry: %v, want context.Canceled", err)
		}

		if !strings.HasPrefix(err.Error(), "hypercache: context canceled: ") || !errors.Is(err, ErrDraining) {
			t.Errorf("the error does not carry the failure the call was waiting on: %v", err)
		}

		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("the cancelled call returned after %v, want at once", elapsed)
		}

		requireWalks(t, st, 1)
	})
}

// TestRetry_FollowsTheRuleOfFailover pins which requests may be walked
// again. A walk re-sends to endpoints that failed, so it is allowed
// exactly when failover is: for any request when no endpoint can have
// acted on it, and only for a request that is safe to deliver twice
// when one may have.
func TestRetry_FollowsTheRuleOfFailover(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st, c := refusingPair(t)
		defer closeClient(t, c)

		// A draining node did nothing with the request, so even one that
		// must not be delivered twice is walked again.
		_, err := c.do(context.Background(), &request{method: http.MethodPost, path: "/v1/anything", hasBody: true})

		requireEveryEndpointDraining(t, err)
		requireWalks(t, st, 1+defaultRetries)
	})

	refused := &endpointError{endpoint: hostFirst, err: &StatusError{HTTPStatus: http.StatusServiceUnavailable, Code: codeDraining}}
	lost := &endpointError{endpoint: hostOther, err: io.ErrUnexpectedEOF}

	tests := []struct {
		name       string
		failures   []error
		idempotent bool
		want       bool
	}{
		{"nothing landed, not idempotent", []error{refused, refused}, false, true},
		{"nothing landed, idempotent", []error{refused, refused}, true, true},
		{"an answer was lost, idempotent", []error{refused, lost}, true, true},
		{"an answer was lost, not idempotent", []error{refused, lost}, false, false},
	}

	for _, tc := range tests {
		failed := &allEndpointsError{failures: tc.failures}

		if got := walkAgain(&request{idempotent: tc.idempotent}, failed); got != tc.want {
			t.Errorf("%s: another walk allowed = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestRetry_EachRetryIsLogged pins the debug line a retry leaves, next
// to the one every failover inside a walk leaves.
func TestRetry_EachRetryIsLogged(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		logs := &syncBuffer{}
		logger := slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))

		_, c := refusingPair(t, WithLogger(logger))
		defer closeClient(t, c)

		_, err := c.Get(context.Background(), "k")

		requireEveryEndpointDraining(t, err)

		if got := strings.Count(logs.String(), `msg="client retry"`); got != defaultRetries {
			t.Errorf("%d retries were logged, want %d:\n%s", got, defaultRetries, logs.String())
		}
	})
}
