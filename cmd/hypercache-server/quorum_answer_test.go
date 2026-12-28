package main

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/hyp3rd/hypercache/pkg/client"
)

// stopOwners takes every node but the first away, as a crash would: the
// survivor is not told, and no failure detector runs in these clusters,
// so it keeps counting the lost nodes among each key's owners.
func stopOwners(ctx context.Context, t *testing.T, nodes []*liveNode) {
	t.Helper()

	for _, node := range nodes[1:] {
		err := node.hc.Stop(ctx)
		if err != nil {
			t.Fatalf("stop %s: %v", node.id, err)
		}
	}
}

// requireQuorumMiss asserts that err is the answer a node gives when it
// could not get a write acknowledged by enough owners.
func requireQuorumMiss(t *testing.T, operation string, err error) {
	t.Helper()

	answer, ok := errors.AsType[*client.StatusError](err)
	if !ok {
		t.Fatalf("%s with one owner of three left: %v, want the node's own answer", operation, err)
	}

	if answer.HTTPStatus != http.StatusServiceUnavailable || answer.Code != codeQuorumFailed {
		t.Fatalf("%s with one owner of three left was answered %d %s (%s), want %d %s",
			operation, answer.HTTPStatus, answer.Code, answer.Message, http.StatusServiceUnavailable, codeQuorumFailed)
	}

	if !errors.Is(err, client.ErrQuorumFailed) || errors.Is(err, client.ErrInternal) {
		t.Fatalf("%s with one owner of three left: the SDK reports %v, want ErrQuorumFailed and not ErrInternal", operation, err)
	}
}

// A write the coordinator cannot get acknowledged by enough owners is not
// a fault of the node that answers: the node is working and the cluster
// is short of owners. The answer has to say so, with a status and a code
// of its own, so that neither an alert on internal errors nor a caller
// takes it for a defect.
func TestSDKContract_WriteThatMissesItsQuorumIsNotAnInternalError(t *testing.T) {
	t.Parallel()

	nodes := startLiveCluster(t, 3, openPolicy())
	c := contractClient(t, []string{nodes[0].apiURL})

	ctx, cancel := context.WithTimeout(t.Context(), contractTimeout)
	defer cancel()

	err := c.Set(ctx, "written-before", []byte("v"), 0)
	if err != nil {
		t.Fatalf("set with every owner up: %v", err)
	}

	stopOwners(ctx, t, nodes)

	requireQuorumMiss(t, "a write", c.Set(ctx, "orphaned", []byte("v"), 0))
	requireQuorumMiss(t, "a delete", c.Delete(ctx, "written-before"))

	stored, err := c.BatchSet(ctx, []client.BatchSetItem{{Key: "orphaned-in-a-batch", Value: []byte("v")}})
	if err != nil || len(stored) != 1 {
		t.Fatalf("batch set with one owner of three left: %d results, %v", len(stored), err)
	}

	if stored[0].Stored {
		t.Fatal("a batch item was reported stored although its write missed the quorum")
	}

	requireQuorumMiss(t, "a batch item", stored[0].Err)
}
