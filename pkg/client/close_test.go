package client_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/client"
)

// TestClose_ConcurrentCallsAreSafe pins that Close may be called from
// several goroutines at once, as happens when more than one shutdown
// path owns the client.
func TestClose_ConcurrentCallsAreSafe(t *testing.T) {
	t.Parallel()

	const (
		clients = 100
		closers = 8
	)

	// The refresh loop only needs something to answer it: an in-memory
	// transport keeps a hundred clients from opening a hundred sockets.
	offline := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return cannedResponse(r, http.StatusNotFound, "Not Found"), nil
	})}

	for range clients {
		c, err := client.New(
			[]string{"http://cache-0.invalid:8080"},
			client.WithHTTPClient(offline),
			client.WithTopologyRefresh(time.Hour),
		)
		if err != nil {
			t.Fatalf("New: %v", err)
		}

		start := make(chan struct{})

		var wg sync.WaitGroup

		for range closers {
			wg.Go(func() {
				<-start

				_ = c.Close()
			})
		}

		close(start)
		wg.Wait()
	}
}

// TestClose_DoesNotWaitForAnInFlightRefresh pins that Close returns
// promptly while a topology refresh is stuck on an endpoint that never
// answers: closing ends the refresh instead of waiting for it.
func TestClose_DoesNotWaitForAnInFlightRefresh(t *testing.T) {
	t.Parallel()

	hung, hits := blockingServer(t)

	// A 20 s interval gives a stuck refresh that long before it times
	// out by itself.
	c, err := client.New([]string{hung}, client.WithTopologyRefresh(20*time.Second))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	eventually(t, 30*time.Second, func() bool { return hits.Load() > 0 }, "the refresh reaches the endpoint")

	start := time.Now()

	_ = c.Close()

	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Close took %v with a refresh in flight", elapsed)
	}
}

// TestClose_RejectsLaterCalls pins what a closed client does: every
// command fails with ErrClosed and reaches no endpoint, and closing
// again is a no-op.
func TestClose_RejectsLaterCalls(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()

	err := c.Set(ctx, "k", []byte("v"), 0)
	if err != nil {
		t.Fatalf("Set before Close: %v", err)
	}

	for range 3 {
		err = c.Close()
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	}

	before := len(sc.nodes[0].requests())

	_, getErr := c.Get(ctx, "k")
	_, idErr := c.Identity(ctx)
	_, batchErr := c.BatchGet(ctx, []string{"k"})

	calls := map[string]error{
		"Get":             getErr,
		"Identity":        idErr,
		"BatchGet":        batchErr,
		"Set":             c.Set(ctx, "k", []byte("v"), 0),
		"Delete":          c.Delete(ctx, "k"),
		"RefreshTopology": c.RefreshTopology(ctx),
	}

	for name, callErr := range calls {
		if !errors.Is(callErr, client.ErrClosed) {
			t.Errorf("%s on a closed client: want ErrClosed, got %v", name, callErr)
		}
	}

	if got := len(sc.nodes[0].requests()); got != before {
		t.Errorf("a closed client sent %d requests", got-before)
	}

	if got := c.Endpoints(); len(got) != 1 {
		t.Errorf("Endpoints() on a closed client = %v, want the seed", got)
	}
}

// TestClose_IsSafeWhileCallsAreInFlight pins what Close does to calls
// already on the wire: nothing. It returns without waiting for them,
// they complete, and only calls made afterwards are refused.
func TestClose_IsSafeWhileCallsAreInFlight(t *testing.T) {
	t.Parallel()

	const callers = 8

	var parked atomic.Int64

	release := make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(release) })

	sc := newStubCluster(t, nodeOne)

	sc.nodes[0].onRequest = func(*http.Request) {
		parked.Add(1)
		<-release
	}

	t.Cleanup(releaseOnce)

	c := newClient(t, sc.urls(), client.WithTopologyRefresh(time.Hour))
	ctx := context.Background()
	errs := make([]error, callers)

	var wg sync.WaitGroup

	for i := range callers {
		wg.Go(func() { errs[i] = c.Set(ctx, "k", []byte("v"), 0) })
	}

	// The background refresh parks in the handler as well, so wait for
	// the writes specifically.
	eventually(t, 5*time.Second, func() bool { return sc.nodes[0].count("PUT "+routeCache) == callers },
		"every call is in flight")

	closed := make(chan struct{})

	go func() {
		_ = c.Close()

		close(closed)
	}()

	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited for the calls in flight")
	}

	err := c.Set(ctx, "late", []byte("v"), 0)
	if !errors.Is(err, client.ErrClosed) {
		t.Errorf("a call after Close: want ErrClosed, got %v", err)
	}

	releaseOnce()
	wg.Wait()

	for i, callErr := range errs {
		if callErr != nil {
			t.Errorf("call %d was in flight when the client closed and failed: %v", i, callErr)
		}
	}

	if parked.Load() == 0 {
		t.Error("no request reached the node")
	}
}

// connTracker counts the connections a server has open.
type connTracker struct {
	opened atomic.Int64
	closed atomic.Int64
}

func (ct *connTracker) track(_ net.Conn, state http.ConnState) {
	if state == http.StateNew {
		ct.opened.Add(1)
	}

	if state == http.StateClosed {
		ct.closed.Add(1)
	}
}

// trackedServer starts a server that answers every request and reports
// its connections to the returned tracker.
func trackedServer(t *testing.T) (*httptest.Server, *connTracker) {
	t.Helper()

	tracker := &connTracker{}

	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{"id": "tracked"})
	}))

	srv.Config.ConnState = tracker.track
	srv.Start()
	t.Cleanup(srv.Close)

	return srv, tracker
}

// TestClose_ReleasesIdleConnectionsOfItsOwnTransport pins that a client
// which created its transport also cleans it up: after Close no pooled
// connection is left open towards the cluster.
func TestClose_ReleasesIdleConnectionsOfItsOwnTransport(t *testing.T) {
	t.Parallel()

	srv, tracker := trackedServer(t)

	c, err := client.New([]string{srv.URL})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = c.Identity(context.Background())
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}

	if tracker.opened.Load() == 0 || tracker.closed.Load() != 0 {
		t.Fatalf("before Close: %d connections opened, %d closed; want one kept idle", tracker.opened.Load(), tracker.closed.Load())
	}

	_ = c.Close()

	eventually(t, 5*time.Second, func() bool { return tracker.closed.Load() == tracker.opened.Load() },
		"the client's idle connections are closed")
}

// TestClose_LeavesACallerSuppliedClientAlone pins the other side: a
// transport the caller supplied may be shared with other code, so the
// client neither reconfigures it nor closes its connections.
func TestClose_LeavesACallerSuppliedClientAlone(t *testing.T) {
	t.Parallel()

	srv, tracker := trackedServer(t)
	transport := &countingTransport{base: privateTransport(t)}
	custom := &http.Client{Transport: transport, Timeout: 5 * time.Second}

	c, err := client.New([]string{srv.URL}, client.WithHTTPClient(custom))
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	_, err = c.Identity(context.Background())
	if err != nil {
		t.Fatalf("Identity: %v", err)
	}

	_ = c.Close()

	if transport.idled.Load() != 0 {
		t.Error("Close dropped the idle connections of a transport the caller owns")
	}

	if custom.Transport != http.RoundTripper(transport) || custom.CheckRedirect != nil || custom.Timeout != 5*time.Second {
		t.Error("the caller's http.Client was modified")
	}

	if tracker.closed.Load() != 0 {
		t.Errorf("%d of the caller's connections were closed", tracker.closed.Load())
	}
}
