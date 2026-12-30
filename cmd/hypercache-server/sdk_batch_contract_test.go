package main

import (
	"context"
	"fmt"
	"testing"

	"github.com/hyp3rd/hypercache/pkg/client"
)

// The SDK divides a batch the way the nodes would otherwise have to: by
// the primary owner of each key, into requests no larger than a node
// takes. Both halves were written separately. A limit in the SDK above
// the server's would have every large batch refused, and a ring built
// from other parameters would send the items to nodes that forward them.
func TestSDKContract_BatchesAreSplitTheWayTheNodesTakeThem(t *testing.T) {
	t.Parallel()

	if client.MaxBatchItems != maxBatchItems {
		t.Fatalf("the SDK sends up to %d items in one batch request, the server takes %d", client.MaxBatchItems, maxBatchItems)
	}

	nodes := startLiveCluster(t, 3, openPolicy())
	routed := contractClient(t, []string{nodes[0].apiURL})

	ctx, cancel := context.WithTimeout(t.Context(), contractTimeout)
	defer cancel()

	err := routed.RefreshTopology(ctx)
	if err != nil {
		t.Fatalf("refresh topology: %v", err)
	}

	const count = 150

	keys := make([]string, count)
	items := make([]client.BatchSetItem, count)

	for i := range keys {
		keys[i] = fmt.Sprintf("contract/batch %d", i)
		items[i] = client.BatchSetItem{Key: keys[i], Value: []byte(valueOf(keys[i]))}
	}

	stored, err := routed.BatchSet(ctx, items)
	if err != nil || len(stored) != count {
		t.Fatalf("batch set: %d results, %v", len(stored), err)
	}

	requireBatchReadByPrimaries(ctx, t, routed, keys, len(nodes))

	// One key more than a node takes in a single request. Without a ring
	// the whole batch is one group, which the SDK has to send in parts.
	plain := contractClient(t, apiURLs(nodes))
	absent := make([]string, maxBatchItems+1)

	for i := range absent {
		absent[i] = fmt.Sprintf("contract/absent %d", i)
	}

	misses, err := plain.BatchGet(ctx, absent)
	if err != nil || len(misses) != len(absent) {
		t.Fatalf("batch get of %d keys, one more than a request takes: %d results, %v", len(absent), len(misses), err)
	}

	for i, miss := range misses {
		if miss.Key != absent[i] || miss.Found || miss.Err != nil {
			t.Fatalf("result %d of the large batch is %+v, want %q reported as not in the cache", i, miss, absent[i])
		}
	}
}

// requireBatchReadByPrimaries reads keys in one batch and checks that
// each came back in its place, with its value, from the node the cluster
// names as its primary owner.
func requireBatchReadByPrimaries(ctx context.Context, t *testing.T, c *client.Client, keys []string, nodes int) {
	t.Helper()

	results, err := c.BatchGet(ctx, keys)
	if err != nil || len(results) != len(keys) {
		t.Fatalf("batch get: %d results, %v", len(results), err)
	}

	served := map[string]int{}

	for i, result := range results {
		if result.Key != keys[i] || !result.Found || string(result.Item.Value) != valueOf(keys[i]) {
			t.Fatalf("result %d of the batch is %+v, want %q with its value", i, result, keys[i])
		}

		if len(result.Item.Owners) != nodes || result.Item.Node != result.Item.Owners[0] {
			t.Fatalf("the batch read of %q was served by %s; the cluster names %v as its owners, primary first",
				keys[i], result.Item.Node, result.Item.Owners)
		}

		served[result.Item.Node]++
	}

	if len(served) != nodes {
		t.Fatalf("%d keys had only %d of %d nodes as primary: %v", len(keys), len(served), nodes, served)
	}
}
