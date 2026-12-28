package main

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/hyp3rd/hypercache"
	"github.com/hyp3rd/hypercache/pkg/client"
)

// setContractKeys writes count keys named prefix-N through c and returns
// their names.
func setContractKeys(ctx context.Context, t *testing.T, c *client.Client, prefix string, count int) []string {
	t.Helper()

	keys := make([]string, 0, count)

	for i := range count {
		key := fmt.Sprintf("%s-%d", prefix, i)

		err := c.Set(ctx, key, []byte(valueOf(key)), 0)
		if err != nil {
			t.Fatalf("set %q: %v", key, err)
		}

		keys = append(keys, key)
	}

	return keys
}

// requireContractKeys fails unless every key reads back through c with
// the value setContractKeys gave it.
func requireContractKeys(ctx context.Context, t *testing.T, c *client.Client, keys []string, when string) {
	t.Helper()

	for _, key := range keys {
		got, err := c.Get(ctx, key)
		if err != nil || string(got) != valueOf(key) {
			t.Fatalf("%q %s: %q, %v", key, when, got, err)
		}
	}
}

// requireNotNamedToClients fails unless each of the nodes that stay
// names exactly those nodes in its topology answer.
func requireNotNamedToClients(t *testing.T, stayers []*liveNode, leaver *liveNode) {
	t.Helper()

	for _, node := range stayers {
		topology, ok := node.hc.ClusterTopology()
		if !ok || len(topology.Members) != len(stayers) {
			t.Fatalf("%s names %d members to clients, want the %d that stay: %+v", node.id, len(topology.Members), len(stayers), topology.Members)
		}

		if slices.ContainsFunc(topology.Members, func(m hypercache.ClusterMember) bool { return m.ID == leaver.id }) {
			t.Fatalf("%s still names the decommissioned node to clients", node.id)
		}
	}
}

// A node taken out of a running cluster, over the real peer transport:
// the keys only it held are served by the others afterwards, the others
// stop naming it to clients at once, and a client that refreshes its view
// stops dialing it. One owner per key, so that nothing but the hand-over
// can have kept the keys.
func TestSDKContract_DecommissionedNodeHandsOverAndLeavesTheTopology(t *testing.T) {
	t.Parallel()

	nodes := startLiveClusterRF(t, 3, 1, openPolicy())
	c := contractClient(t, []string{nodes[0].apiURL})

	ctx, cancel := context.WithTimeout(t.Context(), contractTimeout)
	defer cancel()

	err := c.RefreshTopology(ctx)
	if err != nil {
		t.Fatalf("refresh topology: %v", err)
	}

	keys := setContractKeys(ctx, t, c, "kept", 120)
	leaver, stayers := nodes[2], nodes[:2]

	result, err := leaver.hc.DistDecommission(ctx)
	if err != nil {
		t.Fatalf("decommission: %v", err)
	}

	if result.HandedOver == 0 || result.Informed != len(stayers) {
		t.Fatalf("decommission reported %+v, want keys handed over and both other members informed", result)
	}

	requireNotNamedToClients(t, stayers, leaver)

	err = c.RefreshTopology(ctx)
	if err != nil {
		t.Fatalf("refresh topology after the decommission: %v", err)
	}

	learned := c.Endpoints()
	slices.Sort(learned)

	if want := apiURLs(stayers); !slices.Equal(learned, want) {
		t.Fatalf("the client dials %v after the decommission, want only %v", learned, want)
	}

	requireContractKeys(ctx, t, c, keys, "after the decommission")
}

// A decommissioned node is out for good, but while it still runs it
// answers: a client that knows no other address finds the cluster
// through it and is served by the nodes that stay.
func TestSDKContract_ClientFindsTheClusterThroughADecommissionedNode(t *testing.T) {
	t.Parallel()

	nodes := startLiveClusterRF(t, 3, 1, openPolicy())
	leaver := nodes[2]

	ctx, cancel := context.WithTimeout(t.Context(), contractTimeout)
	defer cancel()

	_, err := leaver.hc.DistDecommission(ctx)
	if err != nil {
		t.Fatalf("decommission: %v", err)
	}

	late := contractClient(t, []string{leaver.apiURL})

	err = late.RefreshTopology(ctx)
	if err != nil {
		t.Fatalf("refresh topology through the decommissioned node: %v", err)
	}

	keys := setContractKeys(ctx, t, late, "written-late", 20)

	requireContractKeys(ctx, t, late, keys, "written by a client that started from the decommissioned node")
}
