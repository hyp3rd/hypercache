package client_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/client"
)

// blockingServer starts a server whose handler holds every request
// until the caller gives up, and counts the requests it received.
func blockingServer(t *testing.T) (string, *atomic.Int64) {
	t.Helper()

	var hits atomic.Int64

	release := make(chan struct{})

	srv := handlerServer(t, func(_ http.ResponseWriter, r *http.Request) {
		hits.Add(1)

		select {
		case <-r.Context().Done():
		case <-release:
		}
	})

	// Registered after the server's own cleanup, so it runs first and
	// lets any handler still parked return before the server closes.
	t.Cleanup(func() { close(release) })

	return srv.URL, &hits
}

// TestFailover_ServerErrorMovesToTheNextEndpoint pins that a request
// one endpoint could not serve is served by another, without the
// failure reaching the caller.
func TestFailover_ServerErrorMovesToTheNextEndpoint(t *testing.T) {
	t.Parallel()

	bad := handlerServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusInternalServerError, codeInternal, "boom")
	})

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, []string{bad.URL, sc.nodes[0].server.URL})
	ctx := context.Background()

	const calls = 8

	for i := range calls {
		err := c.Set(ctx, "k"+strconv.Itoa(i), []byte("v"), time.Minute)
		if err != nil {
			t.Fatalf("Set %d: %v", i, err)
		}
	}

	if got := sc.nodes[0].count("PUT " + routeCache); got != calls {
		t.Errorf("the healthy endpoint served %d of %d writes", got, calls)
	}
}

// TestFailover_ClientErrorsAreNotRetried pins that an answer every
// endpoint would repeat is returned from the first one: retrying it
// across the cluster only delays the caller.
func TestFailover_ClientErrorsAreNotRetried(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status int
		code   string
		want   error
	}{
		{"bad request", http.StatusBadRequest, codeBadRequest, client.ErrBadRequest},
		{"unauthorized", http.StatusUnauthorized, "", client.ErrUnauthorized},
		{"forbidden", http.StatusForbidden, "", client.ErrForbidden},
		{"miss", http.StatusNotFound, codeNotFound, client.ErrNotFound},
		{"method not allowed", http.StatusMethodNotAllowed, "", nil},
		{"payload too large", http.StatusRequestEntityTooLarge, "", nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			asked, err := askTwoEndpoints(t, tc.status, tc.code)
			if err == nil || errors.Is(err, client.ErrAllEndpointsFailed) {
				t.Fatalf("want the endpoint's own answer, got %v", err)
			}

			if tc.want != nil && !errors.Is(err, tc.want) {
				t.Errorf("want %v, got %v", tc.want, err)
			}

			if asked != 1 {
				t.Errorf("%d endpoints were asked, want 1", asked)
			}
		})
	}
}

// askTwoEndpoints sends one Get to a client of two endpoints that both
// answer with the given status, as an envelope when code is set and as
// bare text otherwise. It returns how many endpoints were asked and
// the call's error.
func askTwoEndpoints(t *testing.T, status int, code string) (int64, error) {
	t.Helper()

	var hits atomic.Int64

	answer := func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)

		if code == "" {
			writeText(w, status, http.StatusText(status))

			return
		}

		writeError(w, status, code, "rejected")
	}

	c := newClient(t, []string{handlerServer(t, answer).URL, handlerServer(t, answer).URL})

	_, err := c.Get(context.Background(), "k")

	return hits.Load(), err
}

// TestFailover_EveryEndpointErrorIsReachable pins that when no endpoint
// serves a call, the error keeps each endpoint's failure: errors.Is and
// errors.As see all of them, and the text names each endpoint.
func TestFailover_EveryEndpointErrorIsReachable(t *testing.T) {
	t.Parallel()

	draining := handlerServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusServiceUnavailable, codeDraining, msgDraining)
	})
	broken := handlerServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusInternalServerError, codeInternal, "the world is on fire")
	})
	refused := refusedURL()

	c := newClient(t, []string{draining.URL, broken.URL, refused})

	_, err := c.Get(context.Background(), "k")

	for _, sentinel := range []error{client.ErrAllEndpointsFailed, client.ErrDraining, client.ErrInternal} {
		if !errors.Is(err, sentinel) {
			t.Errorf("errors.Is(err, %v) = false; err = %v", sentinel, err)
		}
	}

	_, ok := errors.AsType[*client.StatusError](err)
	if !ok {
		t.Errorf("no *StatusError reachable in %v", err)
	}

	_, ok = errors.AsType[*net.OpError](err)
	if !ok {
		t.Errorf("the refused connection's *net.OpError is not reachable in %v", err)
	}

	for _, endpoint := range []string{draining.URL, broken.URL, refused} {
		if !strings.Contains(err.Error(), endpoint) {
			t.Errorf("the error does not name %s: %v", endpoint, err)
		}
	}

	if strings.Contains(err.Error(), "\n") {
		t.Errorf("the error spans several lines: %q", err.Error())
	}
}

// TestFailover_CancelledContextIsNotDispatched pins that a call whose
// context is already done reaches no endpoint and reports the
// context's error, not a cluster failure.
func TestFailover_CancelledContextIsNotDispatched(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne, "node-2", "node-3")
	c := newClient(t, sc.urls())

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := c.Get(ctx, "k")
	if !errors.Is(err, context.Canceled) {
		t.Errorf("want context.Canceled, got %v", err)
	}

	if errors.Is(err, client.ErrAllEndpointsFailed) {
		t.Errorf("a cancelled call is reported as a cluster failure: %v", err)
	}

	for _, node := range sc.nodes {
		if got := len(node.requests()); got != 0 {
			t.Errorf("%s received %d requests from a cancelled call", node.id, got)
		}
	}
}

// TestFailover_NilContext pins that a nil context is a caller error
// reported as such, not a panic and not a walk over every endpoint.
func TestFailover_NilContext(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne, "node-2")
	c := newClient(t, sc.urls())

	var ctx context.Context

	_, err := c.Get(ctx, "k")
	if !errors.Is(err, client.ErrBadRequest) || errors.Is(err, client.ErrAllEndpointsFailed) {
		t.Errorf("want ErrBadRequest without a cluster failure, got %v", err)
	}

	for _, node := range sc.nodes {
		if got := len(node.requests()); got != 0 {
			t.Errorf("%s received %d requests from a call without a context", node.id, got)
		}
	}
}

// TestFailover_DeadlineDuringAnAttemptStopsTheCall pins that when the
// caller's deadline passes, the call ends there: it does not go on to
// dial the remaining endpoints with a dead context, and it reports the
// deadline rather than "all endpoints failed".
func TestFailover_DeadlineDuringAnAttemptStopsTheCall(t *testing.T) {
	t.Parallel()

	urlA, hitsA := blockingServer(t)
	urlB, hitsB := blockingServer(t)
	urlC, hitsC := blockingServer(t)

	c := newClient(t, []string{urlA, urlB, urlC})

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()

	_, err := c.Get(ctx, "k")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("want context.DeadlineExceeded, got %v", err)
	}

	if errors.Is(err, client.ErrAllEndpointsFailed) {
		t.Errorf("an expired deadline is reported as a cluster failure: %v", err)
	}

	if got := hitsA.Load() + hitsB.Load() + hitsC.Load(); got != 1 {
		t.Errorf("%d endpoints were dialed before and after the deadline, want 1", got)
	}
}

// TestFailover_HungEndpointIsLearned pins the health memory end to end:
// one endpoint accepts requests and never answers. A call that meets it
// loses its deadline there. One such loss could be the deadline's
// fault; after the second in a row the endpoint is left alone and the
// calls go to the endpoints that work.
func TestFailover_HungEndpointIsLearned(t *testing.T) {
	t.Parallel()

	hung, _ := blockingServer(t)
	sc := newStubCluster(t, nodeOne, "node-2")
	c := newClient(t, append([]string{hung}, sc.urls()...))

	const (
		calls = 30
		// learnedAfter is the number of deadlines in a row an endpoint
		// may cost before the client stops trying it first.
		learnedAfter = 2
	)

	failed := 0

	for range calls {
		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		_, err := c.Identity(ctx)

		cancel()

		if err != nil {
			failed++
		}
	}

	if failed > learnedAfter {
		t.Errorf("%d of %d calls failed with one of three endpoints hung, want at most %d", failed, calls, learnedAfter)
	}
}
