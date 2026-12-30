package client_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/client"
)

const (
	// splitBatchKeys is the size of the batches the split tests send:
	// enough that every node of a three-node cluster owns a good share.
	splitBatchKeys = 300
	// poisonedForGood is a number of failures no test runs out of.
	poisonedForGood = 1 << 30

	nodeTwo   = "node-2"
	nodeThree = "node-3"
)

// splitKeys returns count distinct keys.
func splitKeys(count int) []string {
	keys := make([]string, count)
	for i := range keys {
		keys[i] = "split:" + strconv.Itoa(i)
	}

	return keys
}

// valueFor is the value the split tests store under key.
func valueFor(key string) string { return "value of " + key }

// setItems turns keys into batch items, each with the value valueFor
// gives its key.
func setItems(keys []string) []client.BatchSetItem {
	items := make([]client.BatchSetItem, len(keys))
	for i, key := range keys {
		items[i] = client.BatchSetItem{Key: key, Value: []byte(valueFor(key))}
	}

	return items
}

// primaries returns the primary owner of each key, read from the ring
// the nodes of the cluster share.
func primaries(sc *stubCluster, keys []string) []string {
	ring := sc.ring()

	out := make([]string, len(keys))
	for i, key := range keys {
		out[i] = string(ring.Lookup(key)[0])
	}

	return out
}

// keysByPrimary returns, per node id, the keys the node is the primary
// owner of, in the order of keys.
func keysByPrimary(sc *stubCluster, keys []string) map[string][]string {
	out := map[string][]string{}

	for i, primary := range primaries(sc, keys) {
		out[primary] = append(out[primary], keys[i])
	}

	return out
}

// requireOwnKeysOnly checks that every node received exactly one request
// on route, carrying the keys the node is the primary owner of and no
// others, in the order the caller gave them.
func requireOwnKeysOnly(t *testing.T, sc *stubCluster, route string, owned map[string][]string) {
	t.Helper()

	for _, node := range sc.nodes {
		calls := node.batchCalls(route)
		if len(calls) != 1 {
			t.Fatalf("%s received %d requests on %s, want one with the %d keys it owns", node.id, len(calls), route, len(owned[node.id]))
		}

		if !slices.Equal(calls[0], owned[node.id]) {
			t.Fatalf("%s received %d keys on %s, want exactly the %d it is the primary owner of, in input order",
				node.id, len(calls[0]), route, len(owned[node.id]))
		}
	}
}

// requireStored checks that results mirror keys: one result per key, in
// order, each stored without an error.
func requireStored(t *testing.T, results []client.BatchPutResult, keys []string) {
	t.Helper()

	if len(results) != len(keys) {
		t.Fatalf("BatchSet returned %d results for %d items", len(results), len(keys))
	}

	for i, key := range keys {
		got := results[i]
		if got.Key != key || !got.Stored || got.Err != nil || got.Bytes != len(valueFor(key)) {
			t.Fatalf("results[%d] = %+v, want %q stored with %d bytes", i, got, key, len(valueFor(key)))
		}
	}
}

// requireFound checks that results mirror keys: one result per key, in
// order, each found with its own value and answered by servedBy[i] when
// servedBy is given.
func requireFound(t *testing.T, results []client.BatchGetResult, keys, servedBy []string) {
	t.Helper()

	if len(results) != len(keys) {
		t.Fatalf("BatchGet returned %d results for %d keys", len(results), len(keys))
	}

	for i, key := range keys {
		got := results[i]
		if got.Key != key || !got.Found || got.Err != nil || got.Item == nil || string(got.Item.Value) != valueFor(key) {
			t.Fatalf("results[%d] = %+v, want %q found with its value", i, got, key)
		}

		if servedBy != nil && got.Item.Node != servedBy[i] {
			t.Fatalf("results[%d]: %q was answered by %s, its primary owner is %s", i, key, got.Item.Node, servedBy[i])
		}
	}
}

// requireDeleted checks that results mirror keys: one result per key, in
// order, each deleted without an error.
func requireDeleted(t *testing.T, results []client.BatchDeleteResult, keys []string) {
	t.Helper()

	if len(results) != len(keys) {
		t.Fatalf("BatchDelete returned %d results for %d keys", len(results), len(keys))
	}

	for i, key := range keys {
		got := results[i]
		if got.Key != key || !got.Deleted || got.Err != nil {
			t.Fatalf("results[%d] = %+v, want %q deleted", i, got, key)
		}
	}
}

// TestBatchSplit_EachNodeReceivesTheKeysItOwns pins what a batch costs
// the cluster once the client knows the ring: each node receives one
// request, holding exactly the keys it is the primary owner of, so no
// node has to forward an item to another. The results still mirror the
// input, one per item and in its order.
func TestBatchSplit_EachNodeReceivesTheKeysItOwns(t *testing.T) {
	t.Parallel()

	sc, c := routedCluster(t)
	ctx := context.Background()
	keys := splitKeys(splitBatchKeys)
	owned := keysByPrimary(sc, keys)

	if len(owned) != len(sc.nodes) {
		t.Fatalf("%d keys have %d of %d nodes as primary owner", len(keys), len(owned), len(sc.nodes))
	}

	puts, err := c.BatchSet(ctx, setItems(keys))
	if err != nil {
		t.Fatalf("BatchSet: %v", err)
	}

	requireOwnKeysOnly(t, sc, routeBatchPut, owned)
	requireStored(t, puts, keys)

	gets, err := c.BatchGet(ctx, keys)
	if err != nil {
		t.Fatalf("BatchGet: %v", err)
	}

	requireOwnKeysOnly(t, sc, routeBatchGet, owned)
	requireFound(t, gets, keys, primaries(sc, keys))

	deletes, err := c.BatchDelete(ctx, keys)
	if err != nil {
		t.Fatalf("BatchDelete: %v", err)
	}

	requireOwnKeysOnly(t, sc, routeBatchDelete, owned)
	requireDeleted(t, deletes, keys)
}

// TestBatchSplit_BatchOfOneOwnerGoesToThatOwner pins the batch that
// needs no split: all its keys have the same primary owner, so it stays
// one request, and that request goes to the owner instead of whichever
// node the rotation points at.
func TestBatchSplit_BatchOfOneOwnerGoesToThatOwner(t *testing.T) {
	t.Parallel()

	sc, c := routedCluster(t)
	ctx := context.Background()
	keys := keysByPrimary(sc, splitKeys(splitBatchKeys))[nodeTwo]

	const rounds = 4

	for range rounds {
		puts, err := c.BatchSet(ctx, setItems(keys))
		if err != nil {
			t.Fatalf("BatchSet: %v", err)
		}

		requireStored(t, puts, keys)

		gets, err := c.BatchGet(ctx, keys)
		if err != nil {
			t.Fatalf("BatchGet: %v", err)
		}

		requireFound(t, gets, keys, nil)

		deletes, err := c.BatchDelete(ctx, keys)
		if err != nil {
			t.Fatalf("BatchDelete: %v", err)
		}

		requireDeleted(t, deletes, keys)
	}

	for _, node := range sc.nodes {
		want := 0
		if node.id == nodeTwo {
			want = 3 * rounds
		}

		if got := node.count("POST " + routeCache + "batch/"); got != want {
			t.Errorf("%s received %d batch requests for keys %s owns, want %d", node.id, got, nodeTwo, want)
		}
	}
}

// TestBatchSplit_WithoutARingIsOneRequest pins the batch of a client
// that does not know the ring: it cannot tell the owners apart, so the
// batch goes out as one request, as it always did.
func TestBatchSplit_WithoutARingIsOneRequest(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne, nodeTwo, nodeThree)
	c := newClient(t, sc.urls())
	ctx := context.Background()
	keys := splitKeys(splitBatchKeys)

	puts, err := c.BatchSet(ctx, setItems(keys))
	if err != nil {
		t.Fatalf("BatchSet: %v", err)
	}

	requireStored(t, puts, keys)

	gets, err := c.BatchGet(ctx, keys)
	if err != nil {
		t.Fatalf("BatchGet: %v", err)
	}

	requireFound(t, gets, keys, nil)

	deletes, err := c.BatchDelete(ctx, keys)
	if err != nil {
		t.Fatalf("BatchDelete: %v", err)
	}

	requireDeleted(t, deletes, keys)

	for _, route := range []string{routeBatchPut, routeBatchGet, routeBatchDelete} {
		calls := make([][]string, 0, len(sc.nodes))

		for _, node := range sc.nodes {
			calls = append(calls, node.batchCalls(route)...)
		}

		if len(calls) != 1 || !slices.Equal(calls[0], keys) {
			t.Errorf("%s: the cluster received %d requests, want one with all %d keys in input order", route, len(calls), len(keys))
		}
	}
}

// TestBatchSplit_RepeatedKeyEndsWithTheLaterValue pins the order inside
// a split batch: a key written more than once ends with the value the
// caller put last, because the items of one owner keep their order.
func TestBatchSplit_RepeatedKeyEndsWithTheLaterValue(t *testing.T) {
	t.Parallel()

	sc, c := routedCluster(t)

	const rewrites = 5

	// One rewritten key per node, its writes spread through the batch
	// with the keys of every other node in between.
	var items []client.BatchSetItem

	filler := setItems(splitKeys(splitBatchKeys))

	for round := range rewrites {
		for _, node := range sc.nodes {
			items = append(items, client.BatchSetItem{
				Key:   keyOwnedBy(t, sc, node.id),
				Value: []byte("write " + strconv.Itoa(round)),
			})
		}

		items = append(items, filler[round*len(filler)/rewrites:(round+1)*len(filler)/rewrites]...)
	}

	results, err := c.BatchSet(context.Background(), items)
	if err != nil || len(results) != len(items) {
		t.Fatalf("BatchSet: %d results for %d items, %v", len(results), len(items), err)
	}

	for i, item := range items {
		if results[i].Key != item.Key || !results[i].Stored {
			t.Fatalf("results[%d] = %+v, want %q stored", i, results[i], item.Key)
		}
	}

	want := "write " + strconv.Itoa(rewrites-1)

	for _, node := range sc.nodes {
		key := keyOwnedBy(t, sc, node.id)
		if got, _ := sc.value(key); string(got) != want {
			t.Errorf("%q, written %d times in one batch, holds %q, want the last value %q", key, rewrites, got, want)
		}
	}
}

// TestBatchSplit_GroupOfADownNodeIsServedByAnother pins failover inside
// a split batch: the keys of a node that is down are taken by another
// node, as any call would be, and the batch succeeds as a whole.
func TestBatchSplit_GroupOfADownNodeIsServedByAnother(t *testing.T) {
	t.Parallel()

	sc, c := routedCluster(t)
	keys := splitKeys(splitBatchKeys)
	owned := keysByPrimary(sc, keys)

	sc.node(t, nodeTwo).server.Close()

	puts, err := c.BatchSet(context.Background(), setItems(keys))
	if err != nil {
		t.Fatalf("BatchSet with one node down: %v", err)
	}

	requireStored(t, puts, keys)

	for _, key := range keys {
		if got, _ := sc.value(key); string(got) != valueFor(key) {
			t.Fatalf("%q holds %q after the batch, want %q", key, got, valueFor(key))
		}
	}

	// The nodes that are up each took their own keys as one request, and
	// one of them took the keys of the node that is down as another.
	var orphans int

	for _, id := range []string{nodeOne, nodeThree} {
		calls := sc.node(t, id).batchCalls(routeBatchPut)

		if !slices.ContainsFunc(calls, func(call []string) bool { return slices.Equal(call, owned[id]) }) {
			t.Errorf("%s did not receive its own %d keys as one request; it received %d requests", id, len(owned[id]), len(calls))
		}

		for _, call := range calls {
			if slices.Equal(call, owned[nodeTwo]) {
				orphans++
			}
		}
	}

	if orphans != 1 {
		t.Errorf("the %d keys of the node that is down arrived as their own request %d times, want once", len(owned[nodeTwo]), orphans)
	}
}

// TestBatchSplit_KeysWithoutAnAddressableOwnerFormTheirOwnGroup pins what
// happens to keys none of whose owners the client can address: they are
// sent together to whichever node the client reaches, which forwards
// them, while the keys of an owner it can address go to that owner.
func TestBatchSplit_KeysWithoutAnAddressableOwnerFormTheirOwnGroup(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne, nodeTwo, nodeThree)
	sc.node(t, nodeTwo).hideURL.Store(true)
	sc.node(t, nodeThree).hideURL.Store(true)

	reachable := sc.node(t, nodeOne)
	c := newClient(t, []string{reachable.server.URL})
	ctx := context.Background()

	err := c.RefreshTopology(ctx)
	if err != nil {
		t.Fatalf("RefreshTopology: %v", err)
	}

	keys := splitKeys(splitBatchKeys)

	var owned, foreign []string

	for _, key := range keys {
		if slices.Contains(sc.owners(key), nodeOne) {
			owned = append(owned, key)
		} else {
			foreign = append(foreign, key)
		}
	}

	if len(owned) == 0 || len(foreign) == 0 {
		t.Fatalf("the fixture needs keys of both kinds: %d owned by %s, %d by the hidden nodes alone", len(owned), nodeOne, len(foreign))
	}

	puts, err := c.BatchSet(ctx, setItems(keys))
	if err != nil {
		t.Fatalf("BatchSet: %v", err)
	}

	requireStored(t, puts, keys)

	calls := reachable.batchCalls(routeBatchPut)
	sent := func(want []string) bool {
		return slices.ContainsFunc(calls, func(call []string) bool { return slices.Equal(call, want) })
	}

	if len(calls) != 2 || !sent(owned) || !sent(foreign) {
		t.Errorf("%s received %d requests, want two: its own %d keys, and the %d keys it has to forward",
			nodeOne, len(calls), len(owned), len(foreign))
	}
}

// TestBatchSplit_GroupsAreSentSideBySide pins that the requests of a
// split batch are in flight together: every node holds its request until
// all three have one, which never happens if they are sent in turn.
func TestBatchSplit_GroupsAreSentSideBySide(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne, nodeTwo, nodeThree)

	var (
		arrived  atomic.Int64
		timedOut atomic.Bool
		together = make(chan struct{})
	)

	for _, node := range sc.nodes {
		node.onRequest = func(r *http.Request) {
			if r.URL.Path != routeBatchPut {
				return
			}

			if arrived.Add(1) == int64(len(sc.nodes)) {
				close(together)
			}

			select {
			case <-together:
			case <-time.After(5 * time.Second):
				timedOut.Store(true)
			}
		}
	}

	c := newClient(t, sc.urls())
	ctx := context.Background()

	err := c.RefreshTopology(ctx)
	if err != nil {
		t.Fatalf("RefreshTopology: %v", err)
	}

	keys := splitKeys(splitBatchKeys)

	puts, err := c.BatchSet(ctx, setItems(keys))
	if err != nil {
		t.Fatalf("BatchSet: %v", err)
	}

	requireStored(t, puts, keys)

	if timedOut.Load() || arrived.Load() != int64(len(sc.nodes)) {
		t.Errorf("%d of %d requests arrived, and a node waited in vain for the others: the groups were sent in turn",
			arrived.Load(), len(sc.nodes))
	}
}

// requirePartial checks the error of a batch of which only a part
// failed: it says so, and the failure of that part is still reachable.
func requirePartial(t *testing.T, command string, err error) {
	t.Helper()

	if !errors.Is(err, client.ErrPartialBatch) {
		t.Fatalf("%s with one part failing: %v, want ErrPartialBatch", command, err)
	}

	if !errors.Is(err, client.ErrInternal) || !errors.Is(err, client.ErrAllEndpointsFailed) {
		t.Errorf("%s: the failure of the part is not reachable with errors.Is in %v", command, err)
	}

	answer, ok := errors.AsType[*client.StatusError](err)
	if !ok || answer.Code != codeInternal || answer.HTTPStatus != http.StatusInternalServerError {
		t.Errorf("%s: the node's answer is not reachable with errors.As in %v", command, err)
	}
}

// requireItemFailure checks the error of one item: the failure of its
// part of the batch when the part failed, none otherwise.
func requireItemFailure(t *testing.T, what string, itemErr error, failed bool) {
	t.Helper()

	if !failed {
		if itemErr != nil {
			t.Fatalf("%s: an item of a part that went through has the error %v", what, itemErr)
		}

		return
	}

	if !errors.Is(itemErr, client.ErrInternal) || !errors.Is(itemErr, client.ErrAllEndpointsFailed) {
		t.Fatalf("%s: an item of the failed part has the error %v, want the failure of its part", what, itemErr)
	}

	if errors.Is(itemErr, client.ErrPartialBatch) {
		t.Fatalf("%s: the error of one item reads as a partial batch: %v", what, itemErr)
	}
}

// TestBatchSplit_PartialFailure pins the outcome when one part of a
// split batch fails on every endpoint and the others go through: the
// call returns the results together with an error that matches
// ErrPartialBatch and the cause, and exactly the items of the failed
// part carry that cause.
func TestBatchSplit_PartialFailure(t *testing.T) {
	t.Parallel()

	sc, c := routedCluster(t)
	ctx := context.Background()
	keys := splitKeys(splitBatchKeys)
	owner := primaries(sc, keys)

	// Every node fails a batch that carries this key, so the part it
	// belongs to fails wherever it is sent.
	const poisoned = 17

	sc.poison(keys[poisoned], poisonedForGood)

	inFailedPart := func(i int) bool { return owner[i] == owner[poisoned] }

	puts, err := c.BatchSet(ctx, setItems(keys))
	requirePartial(t, "BatchSet", err)

	gets, getErr := c.BatchGet(ctx, keys)
	requirePartial(t, "BatchGet", getErr)

	if len(puts) != len(keys) || len(gets) != len(keys) {
		t.Fatalf("%d put and %d get results for %d items, want one each", len(puts), len(gets), len(keys))
	}

	for i, key := range keys {
		failed := inFailedPart(i)

		requireItemFailure(t, "BatchSet "+key, puts[i].Err, failed)
		requireItemFailure(t, "BatchGet "+key, gets[i].Err, failed)

		if puts[i].Key != key || puts[i].Stored == failed {
			t.Fatalf("puts[%d] = %+v, want %q with stored = %v", i, puts[i], key, !failed)
		}

		// The read mirrors the write: found with its value where the
		// write went through, no claim about the key where the read failed.
		if gets[i].Key != key || gets[i].Found == failed || (gets[i].Item == nil) != failed {
			t.Fatalf("gets[%d] = %+v, want %q with found = %v", i, gets[i], key, !failed)
		}

		if _, stored := sc.value(key); stored == failed {
			t.Fatalf("%q: stored = %v after a batch whose part for it failed = %v", key, stored, failed)
		}
	}

	requirePartialDelete(ctx, t, sc, c, keys, inFailedPart)
}

// requirePartialDelete deletes keys while one part of the batch fails
// and checks that exactly the items of the other parts are deleted.
func requirePartialDelete(
	ctx context.Context,
	t *testing.T,
	sc *stubCluster,
	c *client.Client,
	keys []string,
	inFailedPart func(i int) bool,
) {
	t.Helper()

	// Put back what the failed part of the write did not store, so that
	// a key left behind by the delete can be told from one never written.
	for i, key := range keys {
		if inFailedPart(i) {
			sc.put(key, []byte(valueFor(key)), 0)
		}
	}

	deletes, err := c.BatchDelete(ctx, keys)
	requirePartial(t, "BatchDelete", err)

	if len(deletes) != len(keys) {
		t.Fatalf("%d delete results for %d keys", len(deletes), len(keys))
	}

	for i, key := range keys {
		failed := inFailedPart(i)

		requireItemFailure(t, "BatchDelete "+key, deletes[i].Err, failed)

		if deletes[i].Key != key || deletes[i].Deleted == failed {
			t.Fatalf("deletes[%d] = %+v, want %q with deleted = %v", i, deletes[i], key, !failed)
		}

		if _, stored := sc.value(key); stored != failed {
			t.Fatalf("%q: still stored = %v after a batch whose part for it failed = %v", key, stored, failed)
		}
	}
}

// TestBatchSplit_PartialErrorWrapsTheEarliestFailure pins which failure
// the error of a batch answered in part wraps when more than one request
// failed: that of the request which carried the earliest failed item of
// the input, whichever request happened to fail first.
func TestBatchSplit_PartialErrorWrapsTheEarliestFailure(t *testing.T) {
	t.Parallel()

	// Two parts fail, each in its own way: the node that owns one of
	// them answers a result short, and the other carries a key every
	// node fails. Swapping the two ways covers both orders.
	for _, ways := range [][2]string{{nodeTwo, nodeThree}, {nodeThree, nodeTwo}} {
		short, poisoned := ways[0], ways[1]

		sc, c := routedCluster(t)
		keys := splitKeys(splitBatchKeys)
		owner := primaries(sc, keys)

		sc.node(t, short).shortAnswers.Store(true)
		sc.poison(keys[slices.Index(owner, poisoned)], poisonedForGood)

		gets, err := c.BatchGet(context.Background(), keys)
		if !errors.Is(err, client.ErrPartialBatch) || len(gets) != len(keys) {
			t.Fatalf("BatchGet with two parts failing: %d results, %v; want every result and ErrPartialBatch", len(gets), err)
		}

		// The poisoned part fails as an internal error of every node, the
		// short answer as a mismatch that is no endpoint's failure.
		poisonedFirst := slices.Index(owner, poisoned) < slices.Index(owner, short)

		if errors.Is(err, client.ErrInternal) != poisonedFirst || strings.Contains(err.Error(), "does not match the request") == poisonedFirst {
			t.Errorf("the earliest failed item is in the part that was poisoned = %v, and the error wraps another failure: %v", poisonedFirst, err)
		}

		for i, key := range keys {
			if failed := owner[i] == short || owner[i] == poisoned; (gets[i].Err != nil) != failed || gets[i].Key != key {
				t.Fatalf("gets[%d] = %+v, want %q with an error = %v", i, gets[i], key, failed)
			}
		}
	}
}

// TestBatchSplit_TotalFailureReturnsNoResults pins the outcome when no
// part of a split batch is served: no results, and the error a batch
// that was not split returns, without ErrPartialBatch.
func TestBatchSplit_TotalFailureReturnsNoResults(t *testing.T) {
	t.Parallel()

	for _, perItem := range []bool{false, true} {
		sc, c := routedCluster(t)
		ctx := context.Background()
		keys := splitKeys(splitBatchKeys)

		for _, node := range sc.nodes {
			node.draining.Store(true)
			node.perItemDraining.Store(perItem)
		}

		puts, err := c.BatchSet(ctx, setItems(keys))
		if puts != nil || !errors.Is(err, client.ErrDraining) || !errors.Is(err, client.ErrAllEndpointsFailed) {
			t.Errorf("per-item=%v: BatchSet = %d results, %v; want none and a draining failure of every endpoint", perItem, len(puts), err)
		}

		deletes, deleteErr := c.BatchDelete(ctx, keys)
		if deletes != nil || !errors.Is(deleteErr, client.ErrDraining) || !errors.Is(deleteErr, client.ErrAllEndpointsFailed) {
			t.Errorf("per-item=%v: BatchDelete = %d results, %v; want none and a draining failure of every endpoint",
				perItem, len(deletes), deleteErr)
		}

		if errors.Is(err, client.ErrPartialBatch) || errors.Is(deleteErr, client.ErrPartialBatch) {
			t.Errorf("per-item=%v: a batch no part of which was served reads as partial: %v; %v", perItem, err, deleteErr)
		}

		// Reads are served by a draining node.
		gets, err := c.BatchGet(ctx, keys)
		if err != nil || len(gets) != len(keys) {
			t.Errorf("per-item=%v: BatchGet on draining nodes: %d results, %v", perItem, len(gets), err)
		}
	}
}

// TestBatchSplit_APartIsRetriedLikeAnyCall pins that each part of a split
// batch is a call of its own: one that fails on every endpoint is walked
// again after a pause, and the batch succeeds when that walk is served.
func TestBatchSplit_APartIsRetriedLikeAnyCall(t *testing.T) {
	t.Parallel()

	sc, c := routedCluster(t)
	keys := splitKeys(splitBatchKeys)
	owner := primaries(sc, keys)
	owned := keysByPrimary(sc, keys)

	// Every node fails this part once: the first walk over the three of
	// them ends without an answer.
	const poisoned = 17

	sc.poison(keys[poisoned], 1)

	puts, err := c.BatchSet(context.Background(), setItems(keys))
	if err != nil {
		t.Fatalf("BatchSet with one part failing on its first walk: %v", err)
	}

	requireStored(t, puts, keys)

	arrivals := 0

	for _, node := range sc.nodes {
		for _, call := range node.batchCalls(routeBatchPut) {
			if slices.Equal(call, owned[owner[poisoned]]) {
				arrivals++
			}
		}
	}

	if want := len(sc.nodes) + 1; arrivals != want {
		t.Errorf("the failing part arrived %d times, want %d: once at every node, then once more", arrivals, want)
	}
}

// requireParts checks that a node received keys as consecutive requests
// of at most the server's limit, as few as that takes, one at a time.
func requireParts(t *testing.T, node *stubNode, route string, keys []string) {
	t.Helper()

	calls := node.batchCalls(route)

	if want := (len(keys) + stubMaxBatchItems - 1) / stubMaxBatchItems; len(calls) != want {
		t.Fatalf("%s: %s received %d requests for %d keys, want %d", route, node.id, len(calls), len(keys), want)
	}

	for i, call := range calls {
		if len(call) > stubMaxBatchItems || (i < len(calls)-1 && len(call) != stubMaxBatchItems) {
			t.Fatalf("%s: request %d of %d to %s carries %d keys, want %d in all but the last",
				route, i+1, len(calls), node.id, len(call), stubMaxBatchItems)
		}
	}

	if !slices.Equal(slices.Concat(calls...), keys) {
		t.Fatalf("%s: the requests to %s do not carry its %d keys in input order", route, node.id, len(keys))
	}

	if peak := node.batchPeak.Load(); peak != 1 {
		t.Fatalf("%s: %s had %d batch requests in flight at once, want the parts of a group one after another", route, node.id, peak)
	}
}

// TestBatch_MoreItemsThanOneRequestTakesGoOutInParts pins what the client
// does with a batch above the server's limit of items per request: it
// sends it in parts the server accepts, one after another and in order,
// and the results still mirror the input.
func TestBatch_MoreItemsThanOneRequestTakesGoOutInParts(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()
	keys := splitKeys(stubMaxBatchItems + 500)

	puts, err := c.BatchSet(ctx, setItems(keys))
	if err != nil {
		t.Fatalf("BatchSet of %d items: %v", len(keys), err)
	}

	requireStored(t, puts, keys)
	requireParts(t, sc.nodes[0], routeBatchPut, keys)

	gets, err := c.BatchGet(ctx, keys)
	if err != nil {
		t.Fatalf("BatchGet of %d keys: %v", len(keys), err)
	}

	requireFound(t, gets, keys, nil)
	requireParts(t, sc.nodes[0], routeBatchGet, keys)

	deletes, err := c.BatchDelete(ctx, keys)
	if err != nil {
		t.Fatalf("BatchDelete of %d keys: %v", len(keys), err)
	}

	requireDeleted(t, deletes, keys)
	requireParts(t, sc.nodes[0], routeBatchDelete, keys)
}

// TestBatch_PartsWithoutAnOwnerGoToOneNode pins where the parts of a
// large batch go when the client knows no owner for them: all to the
// same node, not to one node after another as the rotation would have
// it. Each node stamps the writes it coordinates by its own clock, so a
// key written in two parts keeps its order for certain only when one
// node coordinates both.
func TestBatch_PartsWithoutAnOwnerGoToOneNode(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne, nodeTwo, nodeThree)
	c := newClient(t, sc.urls())
	keys := splitKeys(2*stubMaxBatchItems + 500)

	deletes, err := c.BatchDelete(context.Background(), keys)
	if err != nil {
		t.Fatalf("BatchDelete of %d keys: %v", len(keys), err)
	}

	requireDeleted(t, deletes, keys)

	served := 0

	for _, node := range sc.nodes {
		if len(node.batchCalls(routeBatchDelete)) == 0 {
			continue
		}

		served++

		requireParts(t, node, routeBatchDelete, keys)
	}

	if served != 1 {
		t.Errorf("the parts of one batch went to %d nodes, want all of them to one", served)
	}
}

// TestBatchSplit_GroupAboveTheLimitGoesOutInParts is the same for a
// split batch: the keys of one owner that do not fit one request go to
// that owner in parts, in order.
func TestBatchSplit_GroupAboveTheLimitGoesOutInParts(t *testing.T) {
	t.Parallel()

	sc, c := routedCluster(t)

	// With more than three times the limit, at least one of the three
	// nodes owns more keys than one request takes.
	keys := splitKeys(3*stubMaxBatchItems + 500)
	owned := keysByPrimary(sc, keys)

	gets, err := c.BatchGet(context.Background(), keys)
	if err != nil || len(gets) != len(keys) {
		t.Fatalf("BatchGet of %d keys: %d results, %v", len(keys), len(gets), err)
	}

	for i, key := range keys {
		if gets[i].Key != key || gets[i].Found || gets[i].Err != nil {
			t.Fatalf("results[%d] = %+v, want %q reported as not in the cache", i, gets[i], key)
		}
	}

	inParts := 0

	for _, node := range sc.nodes {
		requireParts(t, node, routeBatchGet, owned[node.id])

		if len(owned[node.id]) > stubMaxBatchItems {
			inParts++
		}
	}

	if inParts == 0 {
		t.Fatal("no node owns more keys than one request takes: the fixture does not exercise parts")
	}
}

// TestBatch_MaxBatchItemsIsTheServersLimit pins the exported limit to the
// one the stub nodes enforce, which is a copy of the server's. The test
// that compares it with the server's own constant lives next to the
// server, in cmd/hypercache-server.
func TestBatch_MaxBatchItemsIsTheServersLimit(t *testing.T) {
	t.Parallel()

	if client.MaxBatchItems != stubMaxBatchItems {
		t.Fatalf("client.MaxBatchItems = %d, the server takes %d items in one batch", client.MaxBatchItems, stubMaxBatchItems)
	}
}

// TestBatch_ShortAnswerFailsTheCall pins that an answer which does not
// account for every item sent is not passed on as if it did: with fewer
// results than items there is no telling which item each result is for.
func TestBatch_ShortAnswerFailsTheCall(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	sc.nodes[0].shortAnswers.Store(true)

	c := newClient(t, sc.urls())
	ctx := context.Background()
	keys := splitKeys(5)

	puts, putErr := c.BatchSet(ctx, setItems(keys))
	gets, getErr := c.BatchGet(ctx, keys)
	deletes, deleteErr := c.BatchDelete(ctx, keys)

	if puts != nil || gets != nil || deletes != nil {
		t.Errorf("results of answers one item short: %d, %d and %d; want none", len(puts), len(gets), len(deletes))
	}

	for command, err := range map[string]error{"BatchSet": putErr, "BatchGet": getErr, "BatchDelete": deleteErr} {
		if err == nil || errors.Is(err, client.ErrPartialBatch) || errors.Is(err, client.ErrAllEndpointsFailed) {
			t.Errorf("%s with an answer one item short: %v, want the mismatch as the call's error", command, err)
		}
	}

	// The node answered: the answer is wrong, and asking again would
	// apply the batch again without making it right.
	if got := sc.nodes[0].count("POST " + routeCache + "batch/"); got != 3 {
		t.Errorf("the node received %d requests for three calls, want 3", got)
	}
}

// TestBatchSplit_ShortAnswerFailsItsPart pins the same for one part of a
// split batch: the items of the node that answered short carry the
// error, and the items of the other nodes are as those nodes answered.
func TestBatchSplit_ShortAnswerFailsItsPart(t *testing.T) {
	t.Parallel()

	sc, c := routedCluster(t)
	keys := splitKeys(splitBatchKeys)
	owner := primaries(sc, keys)

	sc.node(t, nodeTwo).shortAnswers.Store(true)

	puts, err := c.BatchSet(context.Background(), setItems(keys))
	if !errors.Is(err, client.ErrPartialBatch) || len(puts) != len(keys) {
		t.Fatalf("BatchSet with one node answering short: %d results, %v; want every result and ErrPartialBatch", len(puts), err)
	}

	for i, key := range keys {
		short := owner[i] == nodeTwo

		if puts[i].Key != key || puts[i].Stored == short || (puts[i].Err != nil) != short {
			t.Fatalf("puts[%d] = %+v, want %q with an error = %v", i, puts[i], key, short)
		}
	}

	for _, node := range sc.nodes {
		if got := len(node.batchCalls(routeBatchPut)); got != 1 {
			t.Errorf("%s received %d requests, want 1: a short answer is not a reason to ask another node", node.id, got)
		}
	}
}
