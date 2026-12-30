package client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"syscall"
	"testing"
	"testing/synctest"
	"time"
)

// twoSeeds are the endpoints of the health tests: the one under test
// first, a dependable one second.
func twoSeeds() []string { return []string{"http://" + hostFirst, "http://" + hostOther} }

// mustServe runs n identity calls that are all expected to succeed.
func mustServe(t *testing.T, c *Client, n int) {
	t.Helper()

	for range n {
		_, err := c.Identity(context.Background())
		if err != nil {
			t.Fatalf("Identity: %v", err)
		}
	}
}

// timedCall runs one identity call under the given deadline and
// reports how long it took on the bubble's clock.
func timedCall(c *Client, deadline time.Duration) (time.Duration, error) {
	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()

	start := time.Now()
	_, err := c.Identity(ctx)

	return time.Since(start), err
}

// TestHealth_FailedEndpointRestsThenIsProbed pins the health memory: an
// endpoint that refused a request is not asked again until its pause is
// over, the pause doubles when the probe that follows fails as well,
// and one successful probe puts the endpoint back in rotation.
func TestHealth_FailedEndpointRestsThenIsProbed(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st := newScriptedTransport()
		st.handle(hostFirst, answerDraining)
		st.handle(hostOther, answerOK)

		c := newScriptedClient(t, st, &http.Client{}, twoSeeds())
		defer closeClient(t, c)

		// However many calls follow the failure, it is met once.
		mustServe(t, c, 20)

		if got := st.count(hostFirst); got != 1 {
			t.Fatalf("the failing endpoint was asked %d times in 20 calls, want 1", got)
		}

		steps := []struct {
			wait time.Duration
			want int
			why  string
		}{
			{healthBackoffBase - time.Millisecond, 1, "still resting just before the pause ends"},
			{time.Millisecond, 2, "probed once when the pause ends"},
			{2*healthBackoffBase - time.Millisecond, 2, "the pause after a second failure is twice as long"},
			{time.Millisecond, 3, "probed once when the doubled pause ends"},
		}

		for _, step := range steps {
			time.Sleep(step.wait)
			mustServe(t, c, 4)

			if got := st.count(hostFirst); got != step.want {
				t.Fatalf("%s: the failing endpoint was asked %d times, want %d", step.why, got, step.want)
			}
		}

		// The node comes back. The probe that finds out restores it:
		// of the four calls that follow, it takes its half again.
		st.handle(hostFirst, answerOK)
		time.Sleep(4 * healthBackoffBase)
		mustServe(t, c, 4)

		if got := st.count(hostFirst); got != 5 {
			t.Errorf("after recovering the endpoint was asked %d times in total, want 5", got)
		}
	})
}

// TestHealth_QuorumMissIsNotHeldAgainstTheEndpoint pins that a node which
// reports a write short of its consistency level stays in rotation. It
// answered, and the owners it could not reach are not its fault: resting
// it would send every call to the remaining endpoints, which coordinate
// for the same owners.
func TestHealth_QuorumMissIsNotHeldAgainstTheEndpoint(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st := newScriptedTransport()
		st.handle(hostFirst, answerError(http.StatusServiceUnavailable, codeQuorumFailed))
		st.handle(hostOther, answerOK)

		c := newScriptedClient(t, st, &http.Client{}, twoSeeds())
		defer closeClient(t, c)

		startAtFirst(c)

		const calls = 20

		// Another coordinator may reach owners this one cannot, so each
		// call still ends on the endpoint that serves it.
		mustServe(t, c, calls)

		if got := st.count(hostFirst); got != calls/2 {
			t.Fatalf("the endpoint that reported a missed quorum was asked %d times in %d calls, want its half, %d",
				got, calls, calls/2)
		}
	})
}

// TestHealth_NodeBelowItsMinimumClusterSizeRests pins what the client
// does with a node that stopped serving because it sees too few members:
// the call goes to another endpoint, and the node is left alone until its
// pause is over. It did nothing with the request, and it will refuse the
// next one the same way for as long as the partition lasts.
func TestHealth_NodeBelowItsMinimumClusterSizeRests(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st := newScriptedTransport()
		st.handle(hostFirst, answerError(http.StatusServiceUnavailable, codeClusterTooSmall))
		st.handle(hostOther, answerOK)

		c := newScriptedClient(t, st, &http.Client{}, twoSeeds())
		defer closeClient(t, c)

		startAtFirst(c)
		mustServe(t, c, 20)

		if got := st.count(hostFirst); got != 1 {
			t.Fatalf("the node below its minimum was asked %d times in 20 calls, want 1", got)
		}
	})
}

// TestClient_EveryNodeBelowItsMinimumIsReportedAsSuch pins the error a
// caller sees when no endpoint serves because each is below its minimum.
func TestClient_EveryNodeBelowItsMinimumIsReportedAsSuch(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st := newScriptedTransport()
		st.handle(hostFirst, answerError(http.StatusServiceUnavailable, codeClusterTooSmall))
		st.handle(hostOther, answerError(http.StatusServiceUnavailable, codeClusterTooSmall))

		c := newScriptedClient(t, st, &http.Client{}, twoSeeds())
		defer closeClient(t, c)

		_, err := c.Get(context.Background(), "k")
		if !errors.Is(err, ErrClusterTooSmall) || !errors.Is(err, ErrAllEndpointsFailed) {
			t.Fatalf("a read with every node below its minimum: %v, want ErrClusterTooSmall and ErrAllEndpointsFailed", err)
		}

		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrInternal) {
			t.Fatalf("a read with every node below its minimum reads as a miss or an internal error: %v", err)
		}

		item := batchItemError(false, codeClusterTooSmall, "refused")

		answer, ok := errors.AsType[*StatusError](item)
		if !ok || answer.HTTPStatus != http.StatusServiceUnavailable || !errors.Is(item, ErrClusterTooSmall) {
			t.Fatalf("a batch item with the code %s became %v, want a 503 that is ErrClusterTooSmall", codeClusterTooSmall, item)
		}
	})
}

// TestBatchItemError_QuorumMissReadsLikeTheSingleKeyRoutes pins that a
// batch item whose write missed its consistency level carries the status
// the same failure has on a single-key route, and the same sentinel.
func TestBatchItemError_QuorumMissReadsLikeTheSingleKeyRoutes(t *testing.T) {
	t.Parallel()

	err := batchItemError(false, codeQuorumFailed, "consistency quorum not achieved")

	answer, ok := errors.AsType[*StatusError](err)
	if !ok || answer.HTTPStatus != http.StatusServiceUnavailable {
		t.Fatalf("a batch item with the code %s became %v, want a *StatusError with status %d",
			codeQuorumFailed, err, http.StatusServiceUnavailable)
	}

	if !errors.Is(err, ErrQuorumFailed) || errors.Is(err, ErrInternal) {
		t.Fatalf("a batch item with the code %s is %v, want ErrQuorumFailed and not ErrInternal", codeQuorumFailed, err)
	}
}

// TestHealth_BackoffIsCapped pins the ceiling of the pause: however
// long a node has been failing, it is probed again within
// healthBackoffMax.
func TestHealth_BackoffIsCapped(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st := newScriptedTransport()
		st.handle(hostFirst, answerDraining)
		st.handle(hostOther, answerOK)

		c := newScriptedClient(t, st, &http.Client{}, twoSeeds())
		defer closeClient(t, c)

		// Fail probe after probe until the pause stops growing.
		for range 12 {
			time.Sleep(healthBackoffMax)
			mustServe(t, c, 2)
		}

		before := st.count(hostFirst)

		time.Sleep(healthBackoffMax)
		mustServe(t, c, 2)

		if got := st.count(hostFirst) - before; got != 1 {
			t.Errorf("after a long outage the endpoint was probed %d times in %v, want 1", got, healthBackoffMax)
		}
	})
}

// TestHealth_ProbeLeavesTimeForAnotherEndpoint pins the limit on a
// probe: trying a recently failed endpoint again may cost a call at
// most half of the time it has left, so that the call can still be
// served elsewhere.
func TestHealth_ProbeLeavesTimeForAnotherEndpoint(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const deadline = 200 * time.Millisecond

		st := newScriptedTransport()
		st.handle(hostFirst, answerHang)
		st.handle(hostOther, answerOK)

		c := newScriptedClient(t, st, &http.Client{}, twoSeeds())
		defer closeClient(t, c)

		// A call that meets the silent endpoint loses its whole
		// deadline there. After slowFailureThreshold of them in a row
		// the endpoint rests.
		for range slowFailureThreshold {
			startAtFirst(c)

			elapsed, err := timedCall(c, deadline)
			if !errors.Is(err, context.DeadlineExceeded) || elapsed != deadline {
				t.Fatalf("a call on the silent endpoint: got %v after %v, want the deadline after %v", err, elapsed, deadline)
			}
		}

		startAtFirst(c)

		elapsed, err := timedCall(c, deadline)
		if err != nil || elapsed != 0 {
			t.Fatalf("a call while the endpoint rests: got %v after %v, want an immediate answer", err, elapsed)
		}

		// When the pause is over the next call probes: it gives the
		// endpoint half of its time and is then served by the other.
		time.Sleep(healthBackoffBase)
		startAtFirst(c)

		elapsed, err = timedCall(c, deadline)
		if err != nil || elapsed != deadline/2 {
			t.Errorf("the probing call: got %v after %v, want success after %v", err, elapsed, deadline/2)
		}
	})
}

// TestHealth_ProbeIsBoundedWithoutACallerDeadline pins the two limits
// that apply when the caller sets no deadline: the HTTP client's
// timeout ends an attempt on a silent endpoint and the call moves on,
// and a later probe of that endpoint gets probeTimeout at most.
func TestHealth_ProbeIsBoundedWithoutACallerDeadline(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		const attemptTimeout = 10 * time.Second

		st := newScriptedTransport()
		st.handle(hostFirst, answerHang)
		st.handle(hostOther, answerOK)

		c := newScriptedClient(t, st, &http.Client{Timeout: attemptTimeout}, twoSeeds())
		defer closeClient(t, c)

		startAtFirst(c)

		start := time.Now()

		mustServe(t, c, 1)

		if elapsed := time.Since(start); elapsed != attemptTimeout {
			t.Fatalf("the first call took %v, want the attempt timeout %v and then the other endpoint", elapsed, attemptTimeout)
		}

		time.Sleep(healthBackoffBase)
		startAtFirst(c)

		start = time.Now()

		mustServe(t, c, 1)

		if elapsed := time.Since(start); elapsed != probeTimeout {
			t.Errorf("the probing call took %v, want %v", elapsed, probeTimeout)
		}
	})
}

// TestHealth_RestingEndpointsAreTheLastResort pins what happens when
// every endpoint has failed recently: they are tried all the same,
// because a pause is a reason to prefer another endpoint, not to refuse
// a call when there is none.
func TestHealth_RestingEndpointsAreTheLastResort(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st := newScriptedTransport()
		st.handle(hostFirst, answerDraining)
		st.handle(hostOther, answerDraining)

		// Without retries a call is one walk over the endpoints, which
		// is what the counts below are about.
		c := newScriptedClient(t, st, &http.Client{}, twoSeeds(), WithRetry(0, 0))
		defer closeClient(t, c)

		for round := 1; round <= 2; round++ {
			_, err := c.Identity(context.Background())
			if !errors.Is(err, ErrAllEndpointsFailed) || !errors.Is(err, ErrDraining) {
				t.Fatalf("call %d: want every endpoint draining, got %v", round, err)
			}

			if st.count(hostFirst) != round || st.count(hostOther) != round {
				t.Fatalf("call %d: endpoints were asked %d and %d times, want %d each",
					round, st.count(hostFirst), st.count(hostOther), round)
			}
		}

		// The cluster is back before any pause has run out. The next
		// call finds out, at once.
		st.handle(hostFirst, answerOK)
		st.handle(hostOther, answerOK)

		start := time.Now()

		mustServe(t, c, 1)

		if elapsed := time.Since(start); elapsed != 0 {
			t.Errorf("the call after the cluster came back took %v", elapsed)
		}
	})
}

// TestHealth_CallerCancellationIsNotHeldAgainstTheEndpoint pins the
// difference between a caller that walked away and an endpoint that
// was too slow: only the latter says something about the endpoint.
func TestHealth_CallerCancellationIsNotHeldAgainstTheEndpoint(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st := newScriptedTransport()
		st.handle(hostFirst, answerHang)
		st.handle(hostOther, answerOK)

		c := newScriptedClient(t, st, &http.Client{}, twoSeeds())
		defer closeClient(t, c)

		for range 3 {
			startAtFirst(c)

			ctx, cancel := context.WithCancel(context.Background())
			result := make(chan error, 1)

			go func() {
				_, err := c.Identity(ctx)
				result <- err
			}()

			synctest.Wait()
			cancel()

			err := <-result
			if !errors.Is(err, context.Canceled) || errors.Is(err, ErrAllEndpointsFailed) {
				t.Fatalf("a cancelled call: want context.Canceled alone, got %v", err)
			}
		}

		if got := st.count(hostOther); got != 0 {
			t.Fatalf("a cancelled call went on to the next endpoint %d times", got)
		}

		st.handle(hostFirst, answerOK)

		before := st.count(hostFirst)

		startAtFirst(c)
		mustServe(t, c, 1)

		if st.count(hostFirst) != before+1 {
			t.Error("the endpoint was skipped after calls on it were cancelled by their callers")
		}
	})
}

// TestHealth_OneMissedDeadlineIsForgiven pins the two-strikes rule for
// deadlines: a single call that ran out of time does not take the
// endpoint out of rotation, and an answer in between starts the count
// again.
func TestHealth_OneMissedDeadlineIsForgiven(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		st := newScriptedTransport()
		st.handle(hostOther, answerOK)

		c := newScriptedClient(t, st, &http.Client{}, twoSeeds())
		defer closeClient(t, c)

		for range 3 {
			st.handle(hostFirst, answerHang)
			startAtFirst(c)

			_, err := timedCall(c, 50*time.Millisecond)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("a call on the silent endpoint: want the deadline, got %v", err)
			}

			st.handle(hostFirst, answerOK)

			before := st.count(hostFirst)

			startAtFirst(c)
			mustServe(t, c, 1)

			if st.count(hostFirst) != before+1 {
				t.Fatal("the endpoint was skipped after a single missed deadline")
			}
		}
	})
}

// replayCase is one way an endpoint can fail a request. mayLand says
// whether the endpoint may have acted on the request all the same.
type replayCase struct {
	name     string
	failure  scriptedHandler
	mayLand  bool
	sentinel error
}

// TestDo_OnlyIdempotentRequestsFollowAFailureThatMayHaveLanded pins
// the two kinds of failure apart. When the endpoint cannot have acted
// on the request, any request goes on to the next endpoint. When it
// may have, only a request that is safe to deliver twice does.
func TestDo_OnlyIdempotentRequestsFollowAFailureThatMayHaveLanded(t *testing.T) {
	t.Parallel()

	refused := &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}

	tests := []replayCase{
		{"connection refused", failWith(refused), false, nil},
		{"draining", answerDraining, false, ErrDraining},
		{"redirect", answerText(http.StatusFound), false, ErrRedirect},
		{"route not served", answerText(http.StatusNotFound), false, nil},
		{"answer lost", failWith(io.ErrUnexpectedEOF), true, nil},
		{"internal error", answerError(http.StatusInternalServerError, codeInternal), true, ErrInternal},
		{"bad gateway", answerText(http.StatusBadGateway), true, ErrInternal},
	}

	for _, tc := range tests {
		for _, idempotent := range []bool{true, false} {
			t.Run(tc.name+replayName(idempotent), func(t *testing.T) {
				t.Parallel()

				checkReplay(t, tc, idempotent)
			})
		}
	}
}

// checkReplay fails a request on the first endpoint the way tc says and
// checks whether the second one was asked.
func checkReplay(t *testing.T, tc replayCase, idempotent bool) {
	t.Helper()

	st := newScriptedTransport()
	st.handle(hostFirst, tc.failure)
	st.handle(hostOther, answerOK)

	c := newScriptedClient(t, st, &http.Client{}, twoSeeds())
	defer closeClient(t, c)

	startAtFirst(c)

	_, err := c.do(context.Background(), &request{
		method: http.MethodPost, path: "/v1/anything", hasBody: true, idempotent: idempotent,
	})

	wantNext := idempotent || !tc.mayLand
	if asked := st.count(hostOther) == 1; asked != wantNext {
		t.Fatalf("the next endpoint was asked: %v, want %v (err = %v)", asked, wantNext, err)
	}

	if wantNext {
		if err != nil {
			t.Errorf("the next endpoint served the request, got %v", err)
		}

		return
	}

	if err == nil || errors.Is(err, ErrAllEndpointsFailed) {
		t.Errorf("want the first endpoint's failure alone, got %v", err)
	}

	if tc.sentinel != nil && !errors.Is(err, tc.sentinel) {
		t.Errorf("want %v, got %v", tc.sentinel, err)
	}
}

func replayName(idempotent bool) string {
	if idempotent {
		return "/idempotent"
	}

	return "/not idempotent"
}

// TestDo_IdempotentWritesAreMarkedForTheTransport pins the marker that
// lets net/http resend a write by itself when a reused connection turns
// out to be dead: present, with no value to put on the wire, on every
// command that is safe to send twice.
func TestDo_IdempotentWritesAreMarkedForTheTransport(t *testing.T) {
	t.Parallel()

	st := newScriptedTransport()
	st.handle(hostCache, func(r *http.Request) (*http.Response, error) {
		return scriptedResponse(r, http.StatusOK, contentTypeJSON, `{"results":[]}`), nil
	})

	c := newScriptedClient(t, st, &http.Client{}, []string{"http://" + hostCache})
	defer closeClient(t, c)

	ctx := context.Background()

	_ = c.Set(ctx, "k", []byte("v"), 0)
	_ = c.Delete(ctx, "k")
	_, _ = c.BatchSet(ctx, []BatchSetItem{{Key: "k"}})
	_, _ = c.BatchGet(ctx, []string{"k"})
	_, _ = c.BatchDelete(ctx, []string{"k"})

	marks := st.replayMarks(hostCache)
	if len(marks) != 5 {
		t.Fatalf("the endpoint received %d requests, want 5", len(marks))
	}

	for i, marked := range marks {
		if !marked {
			t.Errorf("request %d was not marked as safe to resend", i)
		}
	}

	_, err := c.do(ctx, &request{method: http.MethodPost, path: "/v1/anything", hasBody: true})
	if err != nil {
		t.Fatalf("do: %v", err)
	}

	if marks = st.replayMarks(hostCache); marks[len(marks)-1] {
		t.Error("a request that is not idempotent was marked as safe to resend")
	}
}
