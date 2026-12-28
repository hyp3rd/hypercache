package backend

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"sync"
	"testing"

	"github.com/hyp3rd/hypercache/internal/constants"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

const firstPrefix = "first-"

// TestBuildKeyMatcher_Modes covers the three classifier branches —
// empty (match-all), prefix (no metacharacters), and glob (any of
// `*?[`). Anchors the prefix-vs-glob switch so adding a new metachar
// here later requires an intentional test update.
func TestBuildKeyMatcher_Modes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		pattern string
		key     string
		want    bool
	}{
		// Empty: every key matches.
		{"empty matches anything", "", "anything", true},
		{"empty matches empty key", "", "", true},

		// Prefix: HasPrefix semantics.
		{"prefix hit", firstPrefix, "first-1", true},
		{"prefix miss", firstPrefix, "second-1", false},
		{"prefix exact", firstPrefix, firstPrefix, true},
		{"prefix too short", firstPrefix, "first", false},

		// Glob via path.Match.
		{"glob star matches sequence", "first-*", "first-123", true},
		{"glob star matches empty tail", "first-*", firstPrefix, true},
		{"glob star miss different prefix", "first-*", "second-123", false},
		{"glob question matches single", "first-?", "first-1", true},
		{"glob question miss two chars", "first-?", "first-12", false},
		{"glob class match", "[abc]*", "alpha", true},
		{"glob class miss", "[abc]*", "delta", false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			matcher, err := buildKeyMatcher(tt.pattern)
			if err != nil {
				t.Fatalf("buildKeyMatcher(%q): unexpected error %v", tt.pattern, err)
			}

			got := matcher(tt.key)
			if got != tt.want {
				t.Fatalf("buildKeyMatcher(%q)(%q) = %v, want %v", tt.pattern, tt.key, got, tt.want)
			}
		})
	}
}

// TestBuildKeyMatcher_InvalidGlob pins that a malformed glob (e.g.
// unclosed `[`) surfaces an error at construction rather than every
// match failing silently at runtime.
func TestBuildKeyMatcher_InvalidGlob(t *testing.T) {
	t.Parallel()

	_, err := buildKeyMatcher("[unclosed")
	if err == nil {
		t.Fatalf("expected error for unclosed character class, got nil")
	}

	if !errors.Is(err, path.ErrBadPattern) {
		t.Fatalf("expected wrapped path.ErrBadPattern, got %v", err)
	}
}

// A key is an opaque string: a slash in it is a character like any
// other. The matcher used to be path.Match, whose '*' and '?' stop at a
// slash, so "user*" did not find "user/42" and "*session*" found nothing
// under "app/session/".
func TestBuildKeyMatcher_GlobTreatsSlashAsAnyCharacter(t *testing.T) {
	t.Parallel()

	tests := []struct {
		pattern string
		key     string
		want    bool
	}{
		{"user*", "user/42/profile", true},
		{"*session*", "app/session/9f8a", true},
		{"app/*/9f8a", "app/session/9f8a", true},
		{"app/*/9f8a", "app/a/b/9f8a", true},
		{"a?b", "a/b", true},
		{"a[/x]b", "a/b", true},
		{"a[^/]b", "a/b", false},
		{"*", "", true},
		{"*", "any/thing/at/all", true},
		{"**", "x", true},
		{"a*b*c", "a/b/c", true},
		{"a*b*c", "a/c", false},
		{"*.json", "config/app.json", true},
		{"*.json", "config/app.yaml", false},
		{"caf?", "café", true},
		{"[a-c]*", "beta/1", true},
		{"[^a-c]*", "beta/1", false},
		{"[^a-c]*", "delta/1", true},
		{`a\*b`, "a*b", true},
		{`a\*b`, "a/b", false},
		{"exact", "exact", true},
	}

	for _, tt := range tests {
		matcher, err := buildKeyMatcher(tt.pattern)
		if err != nil {
			t.Fatalf("buildKeyMatcher(%q): %v", tt.pattern, err)
		}

		if got := matcher(tt.key); got != tt.want {
			t.Errorf("pattern %q, key %q: got %v, want %v", tt.pattern, tt.key, got, tt.want)
		}
	}
}

// For keys without a slash the matcher agrees with path.Match, the
// definition it replaces, on every pattern here including malformed
// ones.
func TestBuildKeyMatcher_AgreesWithPathMatchWithoutSlashes(t *testing.T) {
	t.Parallel()

	patterns := []string{
		"*", "?", "a*", "*a", "*a*", "a?c", "[abc]", "[a-c]x", "[^a-c]x", "[!a]", "a[b-d]*z", `\*`, `a\?`, "ab*cd*ef",
		"[", "[a", "[a-", "a[]", `a\`, "[]a]", "[a-]", "*[", "é*", "?é", "[é-ü]",
	}
	keys := []string{
		"", "a", "b", "ab", "abc", "ac", "abcdef", "ab--cd--ef", "*", "?", "x", "ax", "bx", "dx", "azz",
		"é", "éa", "aé", "ü", "]a", "a]",
	}

	for _, pattern := range patterns {
		matcher, buildErr := buildKeyMatcher(pattern)

		for _, key := range keys {
			want, wantErr := path.Match(pattern, key)

			if buildErr != nil {
				if wantErr == nil && !isBadPattern(pattern) {
					t.Errorf("pattern %q was refused; path.Match accepts it for %q", pattern, key)
				}

				continue
			}

			if got := matcher(key); wantErr == nil && got != want {
				t.Errorf("pattern %q, key %q: got %v, path.Match says %v", pattern, key, got, want)
			}
		}
	}
}

// isBadPattern reports whether path.Match refuses pattern for some input.
func isBadPattern(pattern string) bool {
	for _, probe := range []string{"", "a", "ab", "abc", "]", "a]"} {
		_, err := path.Match(pattern, probe)
		if err != nil {
			return true
		}
	}

	return false
}

// pagingTransport passes every call to an in-process transport and
// records the pages the nodes answered a listing with.
type pagingTransport struct {
	*InProcessTransport

	mu    sync.Mutex
	pages []KeyPage
	asked []int
}

func (t *pagingTransport) ListKeys(ctx context.Context, nodeID, pattern, after string, limit int) (KeyPage, error) {
	page, err := t.InProcessTransport.ListKeys(ctx, nodeID, pattern, after, limit)

	t.mu.Lock()
	defer t.mu.Unlock()

	t.asked = append(t.asked, limit)
	t.pages = append(t.pages, page)

	return page, err
}

// keyPageCluster starts three nodes that each own every key, listing
// through a transport that records what the nodes send, and writes count
// keys.
func keyPageCluster(t *testing.T, count int) (*DistMemory, *pagingTransport) {
	t.Helper()

	transport := &pagingTransport{InProcessTransport: NewInProcessTransport()}
	peers := []string{"a", "b", "c"}

	var first *DistMemory

	for _, id := range peers {
		node := ownViewNode(t, transport, transport.InProcessTransport, id, peers, WithDistReplication(len(peers)))
		if first == nil {
			first = node
		}
	}

	for i := range count {
		err := first.Set(context.Background(), &cache.Item{Key: fmt.Sprintf("k%05d", i), Value: []byte("v")})
		if err != nil {
			t.Fatalf("set %d: %v", i, err)
		}
	}

	return first, transport
}

// A page of a listing costs each node one page. However many keys a node
// holds, it is asked for the page size and sends no more than that: the
// transfer and the memory of a page are bounded by its size, not by the
// size of the cache.
func TestListKeysAfter_EachNodeSendsOnePage(t *testing.T) {
	t.Parallel()

	const (
		held  = 5000
		limit = 25
	)

	node, transport := keyPageCluster(t, held)

	page, err := node.ListKeysAfter(context.Background(), "", "k00100", limit)
	if err != nil {
		t.Fatalf("list: %v", err)
	}

	if len(page.Keys) != limit || page.Keys[0] != "k00101" || !page.Truncated || page.Total != held {
		t.Fatalf("page after k00100: %d keys from %q, truncated %v, total %d; want %d keys from k00101, truncated, total %d",
			len(page.Keys), page.Keys[0], page.Truncated, page.Total, limit, held)
	}

	transport.mu.Lock()
	defer transport.mu.Unlock()

	if len(transport.pages) != 2 {
		t.Fatalf("%d members were asked over the transport, want the 2 other nodes", len(transport.pages))
	}

	for i, sent := range transport.pages {
		if transport.asked[i] != limit || len(sent.Keys) > limit {
			t.Fatalf("a node holding %d keys was asked for %d and sent %d, want a page of %d", held, transport.asked[i], len(sent.Keys), limit)
		}
	}
}

// The page size counts distinct keys. Three nodes holding the same three
// keys fill a page of three exactly, and nothing was left out.
func TestListKeysAfter_ReplicasOfAKeyCountOnce(t *testing.T) {
	t.Parallel()

	node, _ := keyPageCluster(t, 3)
	ctx := context.Background()

	whole, err := node.ListKeysAfter(ctx, "", "", 3)
	if err != nil || len(whole.Keys) != 3 || whole.Truncated || whole.Total != 3 {
		t.Fatalf("three keys held three times, page of three: %v, truncated %v, total %d, err %v; want the three keys and no more to come",
			whole.Keys, whole.Truncated, whole.Total, err)
	}

	part, err := node.ListKeysAfter(ctx, "", "", 2)
	if err != nil || len(part.Keys) != 2 || !part.Truncated {
		t.Fatalf("three keys, page of two: %v, truncated %v, err %v; want two keys and more to come", part.Keys, part.Truncated, err)
	}
}

// The heap behind a node's page keeps the smallest keys it is offered,
// whatever order they come in.
func TestKeyHeap_KeepsTheSmallestKeys(t *testing.T) {
	t.Parallel()

	const (
		offered = 2000
		limit   = 64
	)

	keys := make([]string, 0, offered)
	for i := range offered {
		// A fixed scramble: every residue once, in no useful order.
		keys = append(keys, fmt.Sprintf("k%05d", (i*7919)%offered))
	}

	var (
		kept    = make(keyHeap, 0, limit)
		dropped int
	)

	for _, key := range keys {
		if !kept.offer(key, limit) {
			dropped++
		}
	}

	got := slices.Clone(kept)
	slices.Sort(got)

	slices.Sort(keys)

	if !slices.Equal(got, keys[:limit]) || dropped != offered-limit {
		t.Fatalf("the heap kept %d keys and dropped %d; want the %d smallest kept and %d dropped", len(got), dropped, limit, offered-limit)
	}
}

// TestDistMemory_ListAppliesFiltersInFixedOrder passes the same filters
// in every order and expects the same list each time, as the in-memory
// backend gives.
func TestDistMemory_ListAppliesFiltersInFixedOrder(t *testing.T) {
	t.Parallel()

	transport := NewInProcessTransport()
	node := ownViewNode(t, transport, transport, "solo", []string{"solo"}, WithDistReplication(1))
	ctx := context.Background()

	scenario := newFilterOrderScenario()

	for _, key := range scenario.keys {
		err := node.Set(ctx, &cache.Item{Key: key, Value: []byte("v")})
		if err != nil {
			t.Fatalf("set %q: %v", key, err)
		}
	}

	for name, filters := range scenario.orders {
		items, err := node.List(ctx, filters...)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}

		got := make([]string, 0, len(items))
		for _, item := range items {
			got = append(got, item.Key)
		}

		if !slices.Equal(got, scenario.want) {
			t.Errorf("%s: got %v, want %v", name, got, scenario.want)
		}
	}
}

// filterOrderScenario is one List call written in every order its
// filters can be passed in, with the list each of them must return.
type filterOrderScenario struct {
	keys   []string
	orders map[string][]IFilter
	want   []string
}

// newFilterOrderScenario returns the scenario every backend is held to:
// five keys of one to five letters, of which the three shortest are
// selected and listed by key, descending.
func newFilterOrderScenario() filterOrderScenario {
	// The longest key the selection keeps.
	const longestKept = "ccc"

	descending := WithSortOrderAsc(false)
	byKey := WithSortBy(constants.SortByKey.String())
	shortOnly := WithFilterFunc(func(item *cache.Item) bool { return len(item.Key) <= len(longestKept) })

	return filterOrderScenario{
		keys: []string{"dddd", "a", longestKept, "eeeee", "bb"},
		orders: map[string][]IFilter{
			"direction, field, selection": {descending, byKey, shortOnly},
			"field, direction, selection": {byKey, descending, shortOnly},
			"selection, field, direction": {shortOnly, byKey, descending},
			"selection, direction, field": {shortOnly, descending, byKey},
		},
		want: []string{longestKept, "bb", "a"},
	}
}
