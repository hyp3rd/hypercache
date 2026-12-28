package client_test

import (
	"context"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/hyp3rd/hypercache/pkg/client"
)

// routedCluster returns a three-node cluster and a client that has
// learned its topology.
func routedCluster(t *testing.T) (*stubCluster, *client.Client) {
	t.Helper()

	sc := newStubCluster(t, nodeOne, "node-2", "node-3")
	c := newClient(t, sc.urls())

	err := c.RefreshTopology(context.Background())
	if err != nil {
		t.Fatalf("RefreshTopology: %v", err)
	}

	return sc, c
}

// keyRequests returns, per node id, the keys of the single-key requests
// that node served.
func keyRequests(t *testing.T, sc *stubCluster) map[string][]string {
	t.Helper()

	out := map[string][]string{}

	for _, node := range sc.nodes {
		for _, req := range node.requests() {
			_, path, _ := strings.Cut(req, " ")
			if !strings.HasPrefix(path, routeCache) || strings.HasPrefix(path, routeCache+"batch/") {
				continue
			}

			key, err := url.PathUnescape(strings.TrimPrefix(path, routeCache))
			if err != nil {
				t.Fatalf("unescape %q: %v", path, err)
			}

			out[node.id] = append(out[node.id], key)
		}
	}

	return out
}

// keyOwnedBy returns a key whose primary owner is the given node.
func keyOwnedBy(t *testing.T, sc *stubCluster, id string) string {
	t.Helper()

	for i := range 10_000 {
		key := "routed-" + strconv.Itoa(i)
		if sc.owners(key)[0] == id {
			return key
		}
	}

	t.Fatalf("no key found whose primary owner is %s", id)

	return ""
}

// TestRouting_SingleKeyCallsReachThePrimaryOwner pins topology-aware
// routing: once the client knows the ring, every single-key request
// goes straight to the key's primary owner instead of a node that has
// to forward it.
func TestRouting_SingleKeyCallsReachThePrimaryOwner(t *testing.T) {
	t.Parallel()

	sc, c := routedCluster(t)

	const keys = 60

	for i := range keys {
		key := "user:" + strconv.Itoa(i) + "/profile"

		err := everySingleKeyCall(c, key)
		if err != nil {
			t.Fatalf("%q: %v", key, err)
		}
	}

	served := 0

	for node, nodeKeys := range keyRequests(t, sc) {
		for _, key := range nodeKeys {
			served++

			if primary := sc.owners(key)[0]; primary != node {
				t.Fatalf("a request for %q was served by %s, its primary owner is %s", key, node, primary)
			}
		}
	}

	if want := 4 * keys; served != want {
		t.Errorf("the cluster served %d single-key requests, want %d", served, want)
	}

	// With this many keys every node is the primary of some.
	for _, node := range sc.nodes {
		if node.count("PUT "+routeCache) == 0 {
			t.Errorf("%s served no write: the keys were not spread by ownership", node.id)
		}
	}
}

// everySingleKeyCall runs each of the four single-key commands on key.
func everySingleKeyCall(c *client.Client, key string) error {
	ctx := context.Background()

	err := c.Set(ctx, key, []byte("v"), 0)
	if err != nil {
		return fmt.Errorf("Set: %w", err)
	}

	_, err = c.Get(ctx, key)
	if err != nil {
		return fmt.Errorf("Get: %w", err)
	}

	_, err = c.GetItem(ctx, key)
	if err != nil {
		return fmt.Errorf("GetItem: %w", err)
	}

	err = c.Delete(ctx, key)
	if err != nil {
		return fmt.Errorf("Delete: %w", err)
	}

	return nil
}

// TestRouting_NextOwnerServesWhenThePrimaryIsDown pins the fallback
// order: the key's other owner is asked before a node that holds no
// copy.
func TestRouting_NextOwnerServesWhenThePrimaryIsDown(t *testing.T) {
	t.Parallel()

	sc, c := routedCluster(t)
	ctx := context.Background()

	key := keyOwnedBy(t, sc, "node-2")
	owners := sc.owners(key)

	sc.node(t, "node-2").server.Close()

	err := c.Set(ctx, key, []byte("v"), 0)
	if err != nil {
		t.Fatalf("Set with the primary down: %v", err)
	}

	_, err = c.Get(ctx, key)
	if err != nil {
		t.Fatalf("Get with the primary down: %v", err)
	}

	served := keyRequests(t, sc)
	if got := len(served[owners[1]]); got != 2 {
		t.Errorf("the second owner %s served %d of 2 requests; served = %v", owners[1], got, served)
	}
}

// TestRouting_OwnerWithoutAnAddressIsRoutedAround pins that a member
// the client cannot address is skipped for routing, not dialed blind:
// its keys go to their next owner.
func TestRouting_OwnerWithoutAnAddressIsRoutedAround(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne, "node-2", "node-3")
	hidden := sc.node(t, "node-2")
	hidden.hideURL.Store(true)

	c := newClient(t, []string{sc.nodes[0].server.URL})
	ctx := context.Background()

	err := c.RefreshTopology(ctx)
	if err != nil {
		t.Fatalf("RefreshTopology: %v", err)
	}

	const keys = 60

	for i := range keys {
		key := "hidden-" + strconv.Itoa(i)

		err = c.Set(ctx, key, []byte("v"), 0)
		if err != nil {
			t.Fatalf("Set(%q): %v", key, err)
		}
	}

	for node, nodeKeys := range keyRequests(t, sc) {
		for _, key := range nodeKeys {
			owners := sc.owners(key)

			want := owners[0]
			if want == hidden.id {
				want = owners[1]
			}

			if node != want {
				t.Fatalf("%q (owners %v) was served by %s, want %s", key, owners, node, want)
			}
		}
	}

	if got := len(hidden.requests()); got != 0 {
		t.Errorf("the member without an api_url received %d requests", got)
	}
}

// TestRouting_WithoutTopologyEverySeedIsUsed pins the behavior when
// the ring is unknown: calls are spread over the seeds.
func TestRouting_WithoutTopologyEverySeedIsUsed(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne, "node-2", "node-3")
	c := newClient(t, sc.urls())
	ctx := context.Background()

	const calls = 60

	for i := range calls {
		err := c.Set(ctx, "spread-"+strconv.Itoa(i), []byte("v"), 0)
		if err != nil {
			t.Fatalf("Set: %v", err)
		}
	}

	for _, node := range sc.nodes {
		if got := node.count("PUT " + routeCache); got < calls/4 {
			t.Errorf("%s served %d of %d calls, want about a third", node.id, got, calls)
		}
	}
}
