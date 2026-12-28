package client_test

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/hyp3rd/hypercache/pkg/client"
)

// sentinels lists every family sentinel a StatusError can stand for.
func sentinels() []error {
	return []error{
		client.ErrNotFound,
		client.ErrUnauthorized,
		client.ErrForbidden,
		client.ErrDraining,
		client.ErrBadRequest,
		client.ErrInternal,
		client.ErrRedirect,
		client.ErrQuorumFailed,
		client.ErrClusterTooSmall,
	}
}

// TestStatusError_Is pins the mapping from a server answer to the
// sentinel set: the envelope's code decides when there is one, the
// status class only when there is none, and no answer stands for two
// sentinels at once. A nil want means the answer stands for none.
func TestStatusError_Is(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		err  *client.StatusError
		want error
	}{
		{"miss", &client.StatusError{HTTPStatus: 404, Code: "NOT_FOUND"}, client.ErrNotFound},
		{"404 without the envelope is not a miss", &client.StatusError{HTTPStatus: 404, Message: "Not Found"}, nil},
		{"a route the node does not serve is not a miss", &client.StatusError{HTTPStatus: 404, Code: "NO_ROUTE"}, nil},
		{"bad request", &client.StatusError{HTTPStatus: 400, Code: "BAD_REQUEST"}, client.ErrBadRequest},
		{"400 without the envelope", &client.StatusError{HTTPStatus: 400}, client.ErrBadRequest},
		{"401 has no envelope", &client.StatusError{HTTPStatus: 401, Message: "Unauthorized"}, client.ErrUnauthorized},
		{"UNAUTHORIZED code", &client.StatusError{HTTPStatus: 401, Code: "UNAUTHORIZED"}, client.ErrUnauthorized},
		{"403 has no envelope", &client.StatusError{HTTPStatus: 403, Message: "Forbidden"}, client.ErrForbidden},
		{"FORBIDDEN code without a status", &client.StatusError{Code: "FORBIDDEN"}, client.ErrForbidden},
		{"draining", &client.StatusError{HTTPStatus: 503, Code: "DRAINING"}, client.ErrDraining},
		{"DRAINING code without a status", &client.StatusError{Code: "DRAINING"}, client.ErrDraining},
		{"503 from the cache with INTERNAL", &client.StatusError{HTTPStatus: 503, Code: "INTERNAL"}, client.ErrInternal},
		{"write short of its consistency level", &client.StatusError{HTTPStatus: 503, Code: "QUORUM_FAILED"}, client.ErrQuorumFailed},
		{"QUORUM_FAILED code without a status", &client.StatusError{Code: "QUORUM_FAILED"}, client.ErrQuorumFailed},
		{"node below its minimum cluster size", &client.StatusError{HTTPStatus: 503, Code: "CLUSTER_TOO_SMALL"}, client.ErrClusterTooSmall},
		{"CLUSTER_TOO_SMALL code without a status", &client.StatusError{Code: "CLUSTER_TOO_SMALL"}, client.ErrClusterTooSmall},
		{"503 from a proxy is not draining", &client.StatusError{HTTPStatus: 503, Message: "<html>"}, client.ErrInternal},
		{"internal", &client.StatusError{HTTPStatus: 500, Code: "INTERNAL"}, client.ErrInternal},
		{"502 from a proxy", &client.StatusError{HTTPStatus: 502}, client.ErrInternal},
		{"redirect", &client.StatusError{HTTPStatus: 301}, client.ErrRedirect},
		{"405 stands for nothing", &client.StatusError{HTTPStatus: 405}, nil},
		{"unknown code on a 409", &client.StatusError{HTTPStatus: 409, Code: "CONFLICT"}, nil},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			for _, sentinel := range sentinels() {
				got := errors.Is(tc.err, sentinel)
				if got != errors.Is(sentinel, tc.want) {
					t.Errorf("errors.Is(%v, %v) = %v, want %v", tc.err, sentinel, got, !got)
				}
			}
		})
	}
}

// TestStatusError_NilIsNothing pins that a nil *StatusError matches no
// sentinel and still formats.
func TestStatusError_NilIsNothing(t *testing.T) {
	t.Parallel()

	var se *client.StatusError

	for _, sentinel := range sentinels() {
		if se.Is(sentinel) {
			t.Errorf("a nil *StatusError matches %v", sentinel)
		}
	}

	if se.Error() == "" {
		t.Error("a nil *StatusError formats as an empty string")
	}
}

// TestErrors_MissingRouteIsNotAKeyMiss pins the difference between "the
// key is not there" and "this is not a cache": only the server's own
// NOT_FOUND envelope is a miss. A 404 from a port or path that does not
// serve the client API must not read as an empty cache.
func TestErrors_MissingRouteIsNotAKeyMiss(t *testing.T) {
	t.Parallel()

	// A server with no cache routes answers every path with net/http's
	// own 404 page, as the management port or an unrelated service would.
	wrong := handlerServer(t, http.NotFound)
	c := newClient(t, []string{wrong.URL})
	ctx := context.Background()

	_, getErr := c.Get(ctx, "k")
	_, itemErr := c.GetItem(ctx, "k")
	_, idErr := c.Identity(ctx)

	calls := map[string]error{
		"Get":      getErr,
		"GetItem":  itemErr,
		"Set":      c.Set(ctx, "k", []byte("v"), 0),
		"Delete":   c.Delete(ctx, "k"),
		"Identity": idErr,
	}

	for name, err := range calls {
		if err == nil {
			t.Errorf("%s against a server without the route succeeded", name)

			continue
		}

		if errors.Is(err, client.ErrNotFound) {
			t.Errorf("%s: a missing route is reported as a key miss: %v", name, err)
		}

		se, ok := errors.AsType[*client.StatusError](err)
		if !ok || se.HTTPStatus != http.StatusNotFound || se.Code != "" {
			t.Errorf("%s: want the 404 reachable as a *StatusError without a code, got %v", name, err)
		}
	}

	sc := newStubCluster(t, nodeOne)
	cache := newClient(t, sc.urls())

	_, err := cache.Get(ctx, "absent")
	if !errors.Is(err, client.ErrNotFound) {
		t.Errorf("a real miss: want ErrNotFound, got %v", err)
	}
}

// TestErrors_AuthFailuresMapByStatus pins the two answers the server
// gives without an envelope: its auth middleware replies 401 and 403
// with the bare status text.
func TestErrors_AuthFailuresMapByStatus(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	token := "expected-token"
	sc.nodes[0].bearer.Store(&token)

	c := newClient(t, sc.urls(), client.WithBearerAuth("another-token"))

	_, err := c.Identity(context.Background())
	if !errors.Is(err, client.ErrUnauthorized) {
		t.Errorf("401: want ErrUnauthorized, got %v", err)
	}

	forbidden := handlerServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeText(w, http.StatusForbidden, "Forbidden")
	})

	c = newClient(t, []string{forbidden.URL})

	err = c.Set(context.Background(), "k", []byte("v"), 0)
	if !errors.Is(err, client.ErrForbidden) {
		t.Errorf("403: want ErrForbidden, got %v", err)
	}
}
