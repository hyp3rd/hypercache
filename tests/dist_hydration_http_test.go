package tests

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// A node that is still pulling its data after a start refuses reads from
// its peers over HTTP, so a peer serving a quorum read does not count it.
//
// "late" joins a cluster one of whose members has gone away without the
// others noticing — no failure detector runs here — so it keeps trying
// to pull from that member and stays in its start-up state.
func TestDistHydrationHTTP_NodeCatchingUpRefusesPeerReads(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	holderAddr, goneAddr, lateAddr := AllocatePort(t), AllocatePort(t), AllocatePort(t)
	opts := []backend.DistMemoryOption{
		backend.WithDistReplication(3),
		backend.WithDistReadConsistency(backend.ConsistencyQuorum),
		backend.WithDistWriteConsistency(backend.ConsistencyOne),
		backend.WithDistHydrationTimeout(time.Minute),
	}

	holder := newHTTPMember(t, "holder", holderAddr, nil, opts...)
	gone := newHTTPMember(t, "gone", goneAddr, []string{"holder@" + holderAddr}, opts...)

	if !Eventually(settleTimeout, func() bool { return SeesAlive(holder, "gone") }) {
		t.Fatalf("setup: holder never met the node that is about to go away")
	}

	const key = "held-by-one"

	err := holder.Set(ctx, &cache.Item{Key: key, Value: []byte("v")})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}

	err = gone.Stop(ctx)
	if err != nil {
		t.Fatalf("stop: %v", err)
	}

	late := newHTTPMember(t, "late", lateAddr, []string{"holder@" + holderAddr}, opts...)

	pulled := Eventually(settleTimeout, func() bool {
		_, held := late.LocalItem(key)

		return held
	})
	if !pulled || late.Ready() {
		t.Fatalf("setup: late should hold what holder has and still wait for the member that went away (pulled=%v ready=%v)",
			pulled, late.Ready())
	}

	status := peerGetStatus(t, lateAddr, key)
	if status != http.StatusServiceUnavailable {
		t.Fatalf("a node still catching up answered a peer read with %d, want %d", status, http.StatusServiceUnavailable)
	}

	// holder is the only owner that can vouch for the key: one answer of
	// three is not a quorum, whatever late has copied so far.
	if item, found := holder.Get(ctx, key); found {
		t.Fatalf("holder reached a quorum with a node that is still catching up: got %q", item.Value)
	}

	if status = peerGetStatus(t, holderAddr, key); status != http.StatusOK {
		t.Fatalf("a ready node answered a peer read with %d, want %d", status, http.StatusOK)
	}
}

// peerGetStatus asks a node's peer port for key and returns the status.
func peerGetStatus(t *testing.T, addr, key string) int {
	t.Helper()

	target := "http://" + addr + "/internal/get?key=" + url.QueryEscape(key)

	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, target, http.NoBody)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("get %s: %v", target, err)
	}

	err = resp.Body.Close()
	if err != nil {
		t.Fatalf("close body: %v", err)
	}

	return resp.StatusCode
}
