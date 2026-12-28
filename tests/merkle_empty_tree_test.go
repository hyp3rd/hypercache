package tests

import (
	"context"
	"testing"
)

// TestMerkleEmptyTrees ensures two empty nodes reconcile without error.
func TestMerkleEmptyTrees(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	pair := newMerklePair(t)

	err := pair.A.SyncWith(ctx, string(pair.B.LocalNodeID()))
	if err != nil {
		t.Fatalf("sync empty: %v", err)
	}

	err = pair.B.SyncWith(ctx, string(pair.A.LocalNodeID()))
	if err != nil {
		t.Fatalf("sync empty reverse: %v", err)
	}

	if tree := pair.A.BuildMerkleTree(); tree.Entries != 0 {
		t.Fatalf("an empty node's tree covers %d keys", tree.Entries)
	}
}
