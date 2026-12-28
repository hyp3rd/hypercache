package client_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/hyp3rd/hypercache/pkg/client"
)

// redirectingServer starts a server that answers every request with a redirect
// of the given status to location.
func redirectingServer(t *testing.T, status int, location string) string {
	t.Helper()

	srv := handlerServer(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", location)
		w.WriteHeader(status)
	})

	return srv.URL
}

// TestRedirect_CredentialsDoNotFollowARedirect pins that a redirect is
// not followed: the request, and the credentials on it, go to the
// endpoints the caller configured and nowhere an endpoint points to.
func TestRedirect_CredentialsDoNotFollowARedirect(t *testing.T) {
	t.Parallel()

	statuses := []int{
		http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect,
	}

	for _, status := range statuses {
		t.Run(http.StatusText(status), func(t *testing.T) {
			t.Parallel()

			seen := &headerLog{}
			elsewhere := handlerServer(t, func(w http.ResponseWriter, r *http.Request) {
				seen.record(r)

				writeJSON(w, http.StatusOK, map[string]any{"id": "elsewhere"})
			})

			seed := redirectingServer(t, status, elsewhere.URL+routeMe+"?session=location-secret")
			c := newClient(t, []string{seed}, client.WithBearerAuth("top-secret-bearer"))

			_, err := c.Identity(context.Background())
			if !errors.Is(err, client.ErrRedirect) {
				t.Fatalf("want ErrRedirect, got %v", err)
			}

			if followed := seen.all(); len(followed) != 0 {
				t.Errorf("the redirect was followed; its target received Authorization %q", followed)
			}

			checkRedirectError(t, err, status, elsewhere.URL+routeMe)
		})
	}
}

// checkRedirectError checks what the error of a refused redirect says:
// the status, where the redirect points, and none of the secrets that
// were on the request or in the location.
func checkRedirectError(t *testing.T, err error, status int, target string) {
	t.Helper()

	se, ok := errors.AsType[*client.StatusError](err)
	if !ok || se.HTTPStatus != status {
		t.Errorf("want the %d reachable as a *StatusError, got %v", status, err)
	}

	text := err.Error()
	if strings.Contains(text, "top-secret-bearer") || strings.Contains(text, "location-secret") {
		t.Errorf("a secret appears in the error: %v", err)
	}

	if !strings.Contains(text, target) {
		t.Errorf("the error does not say where the redirect points: %v", err)
	}
}

// TestRedirect_WritesAreNotTurnedIntoReads pins the other reason not to
// follow: on a 301 or 302 an HTTP client replays PUT and DELETE as GET,
// which reads the key and reports the write as done.
func TestRedirect_WritesAreNotTurnedIntoReads(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	direct := newClient(t, sc.urls())
	ctx := context.Background()

	err := direct.Set(ctx, "k", []byte("old-value"), 0)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	for _, status := range []int{http.StatusMovedPermanently, http.StatusFound} {
		c := newClient(t, []string{redirectingServer(t, status, sc.nodes[0].server.URL+routeCache+"k")})

		err = c.Set(ctx, "k", []byte("new-value"), 0)
		if !errors.Is(err, client.ErrRedirect) {
			t.Errorf("Set through a %d: want ErrRedirect, got %v", status, err)
		}

		err = c.Delete(ctx, "k")
		if !errors.Is(err, client.ErrRedirect) {
			t.Errorf("Delete through a %d: want ErrRedirect, got %v", status, err)
		}
	}

	if got, _ := sc.value("k"); string(got) != "old-value" {
		t.Errorf("the stored value is %q, want it untouched", got)
	}

	if got := sc.nodes[0].count("GET " + routeCache); got != 0 {
		t.Errorf("the node served %d GETs for redirected writes", got)
	}
}

// TestRedirect_AnotherEndpointServesTheCall pins that a redirecting
// endpoint is one that did not serve the request: the call moves on.
func TestRedirect_AnotherEndpointServesTheCall(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	elsewhere := handlerServer(t, http.NotFound)
	c := newClient(t, []string{redirectingServer(t, http.StatusFound, elsewhere.URL+routeCache+"k"), sc.nodes[0].server.URL})
	ctx := context.Background()

	for range 4 {
		err := c.Set(ctx, "k", []byte("v"), 0)
		if err != nil {
			t.Fatalf("Set with one redirecting endpoint and one that works: %v", err)
		}
	}
}

// TestRedirect_CallerClientPolicyDoesNotApply pins that a caller's own
// HTTP client cannot re-enable following: the token would travel with
// the redirected request regardless of that client's redirect policy.
func TestRedirect_CallerClientPolicyDoesNotApply(t *testing.T) {
	t.Parallel()

	var reached, consulted atomic.Int64

	elsewhere := handlerServer(t, func(w http.ResponseWriter, _ *http.Request) {
		reached.Add(1)

		writeJSON(w, http.StatusOK, map[string]any{"id": "elsewhere"})
	})

	transport := privateTransport(t)
	custom := &http.Client{
		Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			consulted.Add(1)

			return nil
		},
	}

	c := newClient(
		t, []string{redirectingServer(t, http.StatusTemporaryRedirect, elsewhere.URL+routeMe)},
		client.WithHTTPClient(custom),
		client.WithBearerAuth("tok"),
	)

	_, err := c.Identity(context.Background())
	if !errors.Is(err, client.ErrRedirect) {
		t.Errorf("want ErrRedirect, got %v", err)
	}

	if reached.Load() != 0 || consulted.Load() != 0 {
		t.Errorf("the caller's redirect policy was used: consulted %d times, target reached %d times",
			consulted.Load(), reached.Load())
	}

	if custom.Transport != http.RoundTripper(transport) || custom.CheckRedirect == nil {
		t.Error("the caller's http.Client was modified")
	}
}
