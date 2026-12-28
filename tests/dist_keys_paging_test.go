package tests

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/hyp3rd/hypercache/pkg/backend"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// pageThroughKeys follows a listing from its first page to its last and
// returns every key in the order received, with the total each page
// reported.
func pageThroughKeys(ctx context.Context, t *testing.T, node *backend.DistMemory, pattern string, limit int) ([]string, []int) {
	t.Helper()

	var (
		all    []string
		totals []int
		after  string
	)

	const mostPages = 10_000

	for range mostPages {
		page, err := node.ListKeysAfter(ctx, pattern, after, limit)
		if err != nil {
			t.Fatalf("list after %q: %v", after, err)
		}

		if len(page.Keys) > limit {
			t.Fatalf("a page of at most %d keys holds %d", limit, len(page.Keys))
		}

		if len(page.PartialNodes) != 0 {
			t.Fatalf("nodes missing from a listing of a healthy cluster: %v", page.PartialNodes)
		}

		all = append(all, page.Keys...)
		totals = append(totals, page.Total)

		if !page.Truncated {
			return all, totals
		}

		if len(page.Keys) == 0 {
			t.Fatalf("a page after %q is empty yet says there is more", after)
		}

		after = page.Keys[len(page.Keys)-1]
	}

	t.Fatalf("the listing did not end within %d pages", mostPages)

	return nil, nil
}

// A listing is read page by page, each page picking up after the last
// key of the one before. Read to the end it has to hold every key of the
// cluster exactly once, in key order, whichever nodes hold the copies,
// and every page has to say how many keys match in all.
func TestDistListKeys_PagesHoldEveryKeyOnceInOrder(t *testing.T) {
	t.Parallel()

	dc := SetupInProcessClusterRF(t, 4, 2)
	ctx := context.Background()

	const count = 523

	want := make([]string, 0, count)

	for i := range count {
		// Mixed shapes, so that byte order is not insertion order.
		key := fmt.Sprintf("%s/%d", []string{"user", "session", "café", "Z"}[i%4], i)

		err := dc.Nodes[i%len(dc.Nodes)].Set(ctx, &cache.Item{Key: key, Value: []byte("v")})
		if err != nil {
			t.Fatalf("set %q: %v", key, err)
		}

		want = append(want, key)
	}

	slices.Sort(want)

	for _, limit := range []int{1, 37, 100, count, count + 50} {
		got, totals := pageThroughKeys(ctx, t, dc.Nodes[1], "", limit)

		if !slices.Equal(got, want) {
			t.Fatalf("pages of %d: read %d keys, want the %d keys of the cluster once each and in order", limit, len(got), len(want))
		}

		for page, total := range totals {
			if total != count {
				t.Fatalf("pages of %d: page %d reports %d matching keys, want %d", limit, page, total, count)
			}
		}
	}
}

// A pattern narrows the listing and its total together.
func TestDistListKeys_PagesFollowThePattern(t *testing.T) {
	t.Parallel()

	dc := SetupInProcessClusterRF(t, 3, 3)
	ctx := context.Background()

	for i := range 200 {
		prefix := "kept"
		if i%4 == 0 {
			prefix = "other"
		}

		err := dc.Nodes[0].Set(ctx, &cache.Item{Key: fmt.Sprintf("%s-%03d", prefix, i), Value: []byte("v")})
		if err != nil {
			t.Fatalf("set %d: %v", i, err)
		}
	}

	for _, pattern := range []string{"kept-", "kept-*"} {
		got, totals := pageThroughKeys(ctx, t, dc.Nodes[2], pattern, 40)

		if len(got) != 150 || !slices.IsSorted(got) || slices.ContainsFunc(got, func(k string) bool { return !strings.HasPrefix(k, "kept-") }) {
			t.Fatalf("pattern %q: read %d keys, want the 150 that match, in order", pattern, len(got))
		}

		if totals[0] != 150 {
			t.Fatalf("pattern %q: the listing reports %d matching keys, want 150", pattern, totals[0])
		}
	}
}

// The whole-listing call is built on pages and keeps its meaning: the
// first keys of the listing in order, as many as asked for, and whether
// there are more.
func TestDistListKeys_WholeListingIsASortedPrefix(t *testing.T) {
	t.Parallel()

	dc := SetupInProcessClusterRF(t, 3, 2)
	ctx := context.Background()

	want := make([]string, 0, 300)

	for i := range 300 {
		key := fmt.Sprintf("k-%04d", i)

		err := dc.Nodes[0].Set(ctx, &cache.Item{Key: key, Value: []byte("v")})
		if err != nil {
			t.Fatalf("set %d: %v", i, err)
		}

		want = append(want, key)
	}

	some, err := dc.Nodes[1].ListKeys(ctx, "", 120)
	if err != nil || !slices.Equal(some.Keys, want[:120]) || !some.Truncated {
		t.Fatalf(
			"a listing capped at 120: %d keys, truncated %v, err %v; want the first 120 in order and truncated",
			len(some.Keys),
			some.Truncated,
			err,
		)
	}

	all, err := dc.Nodes[1].ListKeys(ctx, "", 0)
	if err != nil || !slices.Equal(all.Keys, want) || all.Truncated {
		t.Fatalf("a listing without a cap: %d keys, truncated %v, err %v; want all 300 and not truncated", len(all.Keys), all.Truncated, err)
	}
}
