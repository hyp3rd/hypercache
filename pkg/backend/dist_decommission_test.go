package backend

import (
	"context"
	"errors"
	"testing"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// A write looks up the owners of its key and then stores. A node can
// leave the cluster between the two. The store then has to refuse: the
// node's keys are being handed over, and an item that slipped in behind
// the hand-over would be acknowledged and then lost when the node stops.
func TestDecommission_WriteThatRacesTheDepartureIsNotAcknowledged(t *testing.T) {
	t.Parallel()

	transport := NewInProcessTransport()
	peers := []string{"leaver", "stayer"}

	leaver := ownViewNode(t, transport, transport, "leaver", peers, WithDistReplication(1))
	ownViewNode(t, transport, transport, "stayer", peers, WithDistReplication(1))

	ctx := context.Background()

	// A key the leaving node owns, and the owners as a write that is
	// already under way has seen them.
	var key string

	for _, candidate := range seedKeys(t, leaver, 50) {
		if leaver.IsOwner(candidate) {
			key = candidate

			break
		}
	}

	if key == "" {
		t.Fatal("the node owns none of the sample keys")
	}

	ownersSeenBefore := leaver.lookupOwners(key)

	err := leaver.leave(ctx)
	if err != nil {
		t.Fatalf("leave: %v", err)
	}

	late := &cache.Item{Key: "arrived-" + key, Value: []byte("v"), Version: leaver.clock.next(), Origin: "leaver"}

	acks, _ := leaver.replicateSet(ctx, late, ownersSeenBefore)
	if acks != 0 {
		t.Fatalf("a write stored after the node left was acknowledged by %d owners", acks)
	}

	if leaver.LocalContains(late.Key) {
		t.Fatal("a node that left stored a new item behind its hand-over")
	}

	if outcome := leaver.storeItem(late); outcome != applyRefused {
		t.Fatalf("store on a node that left: outcome %d, want refused", outcome)
	}

	err = leaver.applyForwardedSet(ctx, late, false)
	if !errors.Is(err, sentinel.ErrNotOwner) {
		t.Fatalf("a peer's write to a node that left: %v, want ErrNotOwner so the peer does not count it", err)
	}
}
