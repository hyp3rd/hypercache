package tests

import (
	"context"
	"strings"
	"testing"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// Every key the backend accepts must make the whole trip between nodes.
// A write carries its key in the request body, but a read through
// another node and a delete on a replica carry it in the request line,
// where room is short and a byte can take three once it is escaped. The
// longest keys allowed, of the bytes that grow most, with a long peer
// credential in the headers beside them, are the worst case.
func TestDistHTTP_LongestKeysTravelBetweenNodes(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	addrA, addrB := AllocatePort(t), AllocatePort(t)
	opts := []backend.DistMemoryOption{
		backend.WithDistReplication(2),
		backend.WithDistReadConsistency(backend.ConsistencyQuorum),
		backend.WithDistWriteConsistency(backend.ConsistencyAll),
		backend.WithDistHTTPAuth(backend.DistHTTPAuth{Token: strings.Repeat("t", 512)}),
	}

	a := newHTTPMember(t, "long-a", addrA, []string{"long-b@" + addrB}, opts...)
	b := newHTTPMember(t, "long-b", addrB, []string{"long-a@" + addrA}, opts...)

	met := Eventually(settleTimeout, func() bool {
		return SeesAlive(a, "long-b") && SeesAlive(b, "long-a") && a.Ready() && b.Ready()
	})
	if !met {
		t.Fatalf("the two nodes did not form a cluster")
	}

	units := map[string]string{
		"plain ASCII":       "k",
		"two-byte runes":    "é",
		"three-byte runes":  "€",
		"path separators":   "/",
		"percent signs":     "%",
		"spaces":            " k",
		"query punctuation": "&",
	}

	for name, unit := range units {
		key := strings.Repeat(unit, backend.MaxDistKeyBytes/len(unit))

		err := a.Set(ctx, &cache.Item{Key: key, Value: []byte(name)})
		if err != nil {
			t.Fatalf("%s: write of a %d-byte key: %v", name, len(key), err)
		}

		// A quorum of two is both nodes: b has to ask a for its copy.
		item, found := b.Get(ctx, key)
		if !found {
			t.Fatalf("%s: a %d-byte key could not be read through the other node", name, len(key))
		}

		if value, isBytes := item.Value.([]byte); !isBytes || string(value) != name {
			t.Fatalf("%s: read %q, want %q", name, item.Value, name)
		}

		// The delete must reach the replica, or the key stays there.
		err = a.Remove(ctx, key)
		if err != nil {
			t.Fatalf("%s: delete of a %d-byte key: %v", name, len(key), err)
		}

		if _, held := b.LocalItem(key); held {
			t.Fatalf("%s: the delete did not reach the replica", name)
		}
	}
}
