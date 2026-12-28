package client_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/hyp3rd/ewrap"

	"github.com/hyp3rd/hypercache/pkg/client"
)

// errItemRefused reports a batch item that did not go through.
var errItemRefused = ewrap.New("batch item refused")

// TestBatchSet_Success drives the happy path: every item is stored,
// results come back in input order with the stored size and owners.
func TestBatchSet_Success(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())

	results, err := c.BatchSet(context.Background(), []client.BatchSetItem{
		{Key: "k1", Value: []byte("one"), TTL: time.Minute},
		{Key: "k2", Value: []byte("binary\x00two"), TTL: time.Minute},
		{Key: "k3", Value: []byte("three")},
	})
	if err != nil {
		t.Fatalf("BatchSet: %v", err)
	}

	if len(results) != 3 {
		t.Fatalf("results length: got %d, want 3", len(results))
	}

	for i, want := range []string{"k1", "k2", "k3"} {
		got := results[i]
		if got.Key != want || !got.Stored || got.Err != nil || !slices.Equal(got.Owners, []string{nodeOne}) {
			t.Errorf("results[%d] = %+v, want %s stored on node-1 without an error", i, got, want)
		}
	}

	if results[0].Bytes != len("one") {
		t.Errorf("results[0].Bytes: got %d, want 3", results[0].Bytes)
	}

	if stored, _ := sc.value("k2"); string(stored) != "binary\x00two" {
		t.Errorf("the server stored %q for k2", stored)
	}
}

// TestBatch_SuccessfulItemHasANilError pins that a stored or deleted
// item's Err is a nil error value. Callers assign it to an error and
// compare with nil; a nil pointer of a concrete type would make that
// comparison report a failure for every successful item.
func TestBatch_SuccessfulItemHasANilError(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()

	puts, err := c.BatchSet(ctx, []client.BatchSetItem{{Key: "k", Value: []byte("v")}})
	if err != nil || len(puts) != 1 {
		t.Fatalf("BatchSet: %v, %+v", err, puts)
	}

	itemErr := asError(puts[0].Err)
	if itemErr != nil {
		t.Errorf("BatchSet: the error of a stored item is not nil: %#v", itemErr)
	}

	deletes, err := c.BatchDelete(ctx, []string{"k"})
	if err != nil || len(deletes) != 1 {
		t.Fatalf("BatchDelete: %v, %+v", err, deletes)
	}

	itemErr = asError(deletes[0].Err)
	if itemErr != nil {
		t.Errorf("BatchDelete: the error of a deleted item is not nil: %#v", itemErr)
	}
}

// asError is what callers do with a per-item Err: hand it on as an
// error.
func asError(err error) error { return err }

// TestBatch_PerItemFailure pins that an item the server refused carries
// its own error, matching the same sentinels a single-key call would,
// while the call itself succeeds and the other items go through.
func TestBatch_PerItemFailure(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()

	puts, err := c.BatchSet(ctx, []client.BatchSetItem{{Key: "ok", Value: []byte("good")}, {Key: "", Value: []byte("bad")}})
	if err != nil {
		t.Fatalf("BatchSet: %v (a refused item must not fail the call)", err)
	}

	if !puts[0].Stored || puts[0].Err != nil {
		t.Errorf("puts[0]: want stored, got %+v", puts[0])
	}

	if puts[1].Stored || !errors.Is(puts[1].Err, client.ErrBadRequest) {
		t.Errorf("puts[1]: want a bad-request failure, got %+v", puts[1])
	}

	se, ok := errors.AsType[*client.StatusError](puts[1].Err)
	if !ok || se.Code != codeBadRequest || se.Message != "missing key" {
		t.Errorf("puts[1].Err: want the server's code and message as a *StatusError, got %v", puts[1].Err)
	}

	deletes, err := c.BatchDelete(ctx, []string{"ok", ""})
	if err != nil {
		t.Fatalf("BatchDelete: %v", err)
	}

	if !deletes[0].Deleted || deletes[0].Err != nil {
		t.Errorf("deletes[0]: want deleted, got %+v", deletes[0])
	}

	if deletes[1].Deleted || !errors.Is(deletes[1].Err, client.ErrBadRequest) {
		t.Errorf("deletes[1]: want a bad-request failure, got %+v", deletes[1])
	}
}

// TestBatch_EmptyInputSendsNothing pins the no-op contract: an empty
// input returns an empty result without a request.
func TestBatch_EmptyInputSendsNothing(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()

	puts, putErr := c.BatchSet(ctx, nil)
	gets, getErr := c.BatchGet(ctx, nil)
	deletes, deleteErr := c.BatchDelete(ctx, []string{})

	if putErr != nil || getErr != nil || deleteErr != nil {
		t.Errorf("errors on empty input: %v, %v, %v", putErr, getErr, deleteErr)
	}

	if puts == nil || gets == nil || deletes == nil || len(puts)+len(gets)+len(deletes) != 0 {
		t.Errorf("results on empty input: %v, %v, %v; want empty, non-nil slices", puts, gets, deletes)
	}

	if got := len(sc.nodes[0].requests()); got != 0 {
		t.Errorf("%d requests were sent for empty batches", got)
	}
}

// TestBatchGet_MixedFoundAndMissing covers the usual shape of a bulk
// read: some keys exist, some do not, and a miss is a result, not an
// error.
func TestBatchGet_MixedFoundAndMissing(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()

	_, err := c.BatchSet(ctx, []client.BatchSetItem{
		{Key: "a", Value: []byte("value-a")},
		{Key: "b", Value: []byte("value-b")},
	})
	if err != nil {
		t.Fatalf("BatchSet: %v", err)
	}

	results, err := c.BatchGet(ctx, []string{"a", "missing", "b"})
	if err != nil {
		t.Fatalf("BatchGet: %v", err)
	}

	if len(results) != 3 {
		t.Fatalf("results length: got %d, want 3", len(results))
	}

	if !results[0].Found || results[0].Item == nil || string(results[0].Item.Value) != "value-a" {
		t.Fatalf("results[0] (a): want found with value-a, got %+v", results[0])
	}

	if results[0].Item.Version != 1 || results[0].Item.Node != nodeOne || results[0].Item.Key != "a" {
		t.Errorf("results[0].Item = %+v, want version 1 served by node-1", results[0].Item)
	}

	if results[1].Key != "missing" || results[1].Found || results[1].Item != nil {
		t.Errorf("results[1] (missing): want not found, got %+v", results[1])
	}

	if !results[2].Found || string(results[2].Item.Value) != "value-b" {
		t.Errorf("results[2] (b): want found with value-b, got %+v", results[2])
	}
}

// TestBatchDelete_Success drives the happy path; deleting a key that is
// not there is reported as deleted, like the single-key call.
func TestBatchDelete_Success(t *testing.T) {
	t.Parallel()

	sc := newStubCluster(t, nodeOne)
	c := newClient(t, sc.urls())
	ctx := context.Background()

	err := c.Set(ctx, "a", []byte("v"), 0)
	if err != nil {
		t.Fatalf("Set: %v", err)
	}

	results, err := c.BatchDelete(ctx, []string{"a", "never-existed"})
	if err != nil {
		t.Fatalf("BatchDelete: %v", err)
	}

	for i, r := range results {
		if !r.Deleted || r.Err != nil {
			t.Errorf("results[%d] (%s): not deleted: %+v", i, r.Key, r)
		}
	}

	if _, ok := sc.value("a"); ok {
		t.Error("the key is still stored after BatchDelete")
	}
}

// TestBatch_RequestLevelFailure pins what happens when the batch route
// itself fails: the call returns an error and no per-item results.
func TestBatch_RequestLevelFailure(t *testing.T) {
	t.Parallel()

	srv := handlerServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusInternalServerError, codeInternal, "the world is on fire")
	})

	c := newClient(t, []string{srv.URL})

	results, err := c.BatchSet(context.Background(), []client.BatchSetItem{{Key: "k", Value: []byte("v")}})
	if !errors.Is(err, client.ErrAllEndpointsFailed) || !errors.Is(err, client.ErrInternal) {
		t.Errorf("want ErrAllEndpointsFailed wrapping ErrInternal, got %v", err)
	}

	if results != nil {
		t.Errorf("results on a failed call: %+v", results)
	}
}

// drainingPair returns a two-node cluster whose first node is draining.
// With perItem set that node answers a batch write with 200 and
// DRAINING on every item, instead of failing the batch as a whole.
func drainingPair(t *testing.T, perItem bool) *stubCluster {
	t.Helper()

	sc := newStubCluster(t, "draining", "healthy")
	node := sc.node(t, "draining")
	node.draining.Store(true)
	node.perItemDraining.Store(perItem)

	return sc
}

// TestBatch_DrainingNodeIsRoutedAround pins that a batch write is
// served by another node when the first one is draining, for both ways
// a node can say so: failing the batch with 503 DRAINING, or answering
// 200 with DRAINING on every item.
func TestBatch_DrainingNodeIsRoutedAround(t *testing.T) {
	t.Parallel()

	for _, perItem := range []bool{false, true} {
		c := newClient(t, drainingPair(t, perItem).urls())

		// Several rounds, so the draining node is met first at least once.
		for round := range 4 {
			err := writeAndDeleteBatch(c)
			if err != nil {
				t.Errorf("per-item=%v round %d: %v", perItem, round, err)
			}
		}
	}
}

// writeAndDeleteBatch runs one batch set and one batch delete and
// reports the first item, or call, that did not go through.
func writeAndDeleteBatch(c *client.Client) error {
	ctx := context.Background()

	puts, err := c.BatchSet(ctx, []client.BatchSetItem{{Key: "a", Value: []byte("1")}, {Key: "b", Value: []byte("2")}})
	if err != nil {
		return fmt.Errorf("BatchSet: %w", err)
	}

	for _, r := range puts {
		if !r.Stored || r.Err != nil {
			return fmt.Errorf("%w: %s: %+v", errItemRefused, r.Key, r)
		}
	}

	deletes, err := c.BatchDelete(ctx, []string{"a", "b"})
	if err != nil {
		return fmt.Errorf("BatchDelete: %w", err)
	}

	for _, r := range deletes {
		if !r.Deleted || r.Err != nil {
			return fmt.Errorf("%w: %s: %+v", errItemRefused, r.Key, r)
		}
	}

	return nil
}

// TestBatch_EveryNodeDraining pins the outcome when no node takes the
// write: the call fails as draining instead of returning a slice in
// which every item failed.
func TestBatch_EveryNodeDraining(t *testing.T) {
	t.Parallel()

	for _, perItem := range []bool{false, true} {
		sc := drainingPair(t, perItem)
		healthy := sc.node(t, "healthy")
		healthy.draining.Store(true)
		healthy.perItemDraining.Store(perItem)

		c := newClient(t, sc.urls())
		ctx := context.Background()

		puts, err := c.BatchSet(ctx, []client.BatchSetItem{{Key: "a", Value: []byte("1")}})
		if !errors.Is(err, client.ErrDraining) || !errors.Is(err, client.ErrAllEndpointsFailed) || puts != nil {
			t.Errorf("per-item=%v: BatchSet = %+v, %v; want a draining failure of every endpoint", perItem, puts, err)
		}

		deletes, err := c.BatchDelete(ctx, []string{"a"})
		if !errors.Is(err, client.ErrDraining) || !errors.Is(err, client.ErrAllEndpointsFailed) || deletes != nil {
			t.Errorf("per-item=%v: BatchDelete = %+v, %v; want a draining failure of every endpoint", perItem, deletes, err)
		}

		// Reads are served by a draining node.
		_, err = c.BatchGet(ctx, []string{"a"})
		if err != nil {
			t.Errorf("per-item=%v: BatchGet on draining nodes: %v", perItem, err)
		}
	}
}

// TestBatch_PartlyDrainingAnswerIsReturned pins the boundary: when only
// some items report DRAINING the node did take part of the batch, so
// the answer is returned with its per-item errors.
func TestBatch_PartlyDrainingAnswerIsReturned(t *testing.T) {
	t.Parallel()

	srv := handlerServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]any{
			jsonResults: []stubBatchPutResult{
				{Key: "ok", Stored: true, Bytes: 4, Owners: []string{nodeOne}},
				{Key: "late", Error: msgDraining, Code: codeDraining},
			},
			jsonNode: nodeOne,
		})
	})

	c := newClient(t, []string{srv.URL})

	results, err := c.BatchSet(context.Background(), []client.BatchSetItem{
		{Key: "ok", Value: []byte("good")}, {Key: "late", Value: []byte("bad")},
	})
	if err != nil || len(results) != 2 {
		t.Fatalf("BatchSet = %+v, %v; want both results", results, err)
	}

	if !results[0].Stored || results[0].Err != nil {
		t.Errorf("results[0]: want stored, got %+v", results[0])
	}

	if results[1].Stored || !errors.Is(results[1].Err, client.ErrDraining) {
		t.Errorf("results[1]: want a draining failure, got %+v", results[1])
	}
}
