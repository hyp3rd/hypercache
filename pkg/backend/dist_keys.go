package backend

import (
	"context"
	"log/slog"
	"path"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/hyp3rd/ewrap"
	"golang.org/x/sync/errgroup"

	"github.com/hyp3rd/hypercache/internal/cluster"
)

// keyGlobMetacharacters is the set of bytes that, when present in a
// pattern, switch the matcher from prefix-mode to glob-mode. Chosen
// to match path.Match's syntax: '*' (any sequence), '?' (single
// character), '[' (character class).
const keyGlobMetacharacters = "*?["

// buildKeyMatcher returns a predicate that decides whether a given
// key matches `pattern`. Three modes:
//
//   - empty pattern: matches every key (no filter).
//   - pattern contains glob metacharacters: a glob in the syntax of
//     path.Match — '*', '?', '[a-z]', '[^a-z]', and a backslash to
//     take the next character literally. A malformed pattern (e.g. an
//     unclosed '[') surfaces as path.ErrBadPattern here instead of
//     every later match failing silently.
//   - otherwise: treated as a literal prefix via strings.HasPrefix.
//
// The glob has the syntax of path.Match but not its treatment of '/'.
// There '*' and '?' stop at a slash, which is right for file paths and
// wrong for keys: a key is an opaque string, and "user*" has to find
// "user/42/profile". Here a slash is a character like any other.
func buildKeyMatcher(pattern string) (func(string) bool, error) {
	if pattern == "" {
		return func(string) bool { return true }, nil
	}

	if !strings.ContainsAny(pattern, keyGlobMetacharacters) {
		return func(k string) bool { return strings.HasPrefix(k, pattern) }, nil
	}

	// path.Match checks the whole pattern for syntax errors whatever it
	// is matched against, so one call validates it; matchKeyGlob then
	// relies on a well-formed pattern.
	_, err := path.Match(pattern, "")
	if err != nil {
		return nil, ewrap.Wrap(err, "list-keys: invalid glob pattern")
	}

	return func(k string) bool { return matchKeyGlob(pattern, k) }, nil
}

// matchKeyGlob reports whether key matches the well-formed glob pattern.
//
// It tries to match term by term and, where that fails, lets the last
// '*' take one more character and starts again from there. One point to
// go back to is enough: an earlier '*' never needs to grow once a later
// one has been reached, because the later one can absorb whatever the
// earlier would have.
func matchKeyGlob(pattern, key string) bool {
	var (
		px, kx         int
		starPx, starKx = -1, 0
	)

	for px < len(pattern) || kx < len(key) {
		if px < len(pattern) && pattern[px] == '*' {
			starPx, starKx = px, kx
			px++

			continue
		}

		if px < len(pattern) && kx < len(key) {
			char, size := utf8.DecodeRuneInString(key[kx:])

			if width, matched := matchKeyTerm(pattern[px:], char); matched {
				px += width
				kx += size

				continue
			}
		}

		if starPx < 0 || starKx >= len(key) {
			return false
		}

		_, size := utf8.DecodeRuneInString(key[starKx:])

		starKx += size

		px, kx = starPx+1, starKx
	}

	return true
}

// matchKeyTerm matches char against the term at the start of pattern,
// which is not '*': a '?', a class, an escaped character or a plain one.
// It returns the length of the term and whether char matches it.
func matchKeyTerm(pattern string, char rune) (int, bool) {
	switch pattern[0] {
	case '?':
		return 1, true

	case '[':
		return matchKeyClass(pattern, char)

	case '\\':
		literal, size := utf8.DecodeRuneInString(pattern[1:])

		return 1 + size, literal == char

	default:
		literal, size := utf8.DecodeRuneInString(pattern)

		return size, literal == char
	}
}

// matchKeyClass matches char against the class at the start of pattern,
// "[...]" or "[^...]", and returns the length of the class and whether
// char belongs to it.
func matchKeyClass(pattern string, char rune) (int, bool) {
	pos := 1
	negated := pattern[pos] == '^'

	if negated {
		pos++
	}

	inClass := false

	for first := true; pos < len(pattern); first = false {
		if pattern[pos] == ']' && !first {
			pos++

			break
		}

		low, size := classRune(pattern[pos:])
		high := low

		pos += size

		if pos < len(pattern) && pattern[pos] == '-' {
			high, size = classRune(pattern[pos+1:])

			pos += 1 + size
		}

		if low <= char && char <= high {
			inClass = true
		}
	}

	return pos, inClass != negated
}

// classRune reads one character of a class, unescaping it, and returns
// it with the bytes it took.
func classRune(pattern string) (rune, int) {
	if pattern[0] == '\\' {
		char, size := utf8.DecodeRuneInString(pattern[1:])

		return char, 1 + size
	}

	return utf8.DecodeRuneInString(pattern)
}

// KeyPage is one node's answer to a key listing.
type KeyPage struct {
	// Keys are the node's matching keys that sort after the cursor, in
	// ascending order, at most as many as were asked for.
	Keys []string
	// More reports that the node holds further matching keys past the
	// last one in Keys.
	More bool
	// Primary counts the node's matching keys, before and after the
	// cursor alike, that it is the primary owner of. Every key has one
	// primary, so the sum over the nodes is the number of distinct
	// matching keys in the cluster.
	Primary int
}

// ListKeysResult is a listing of the cluster's keys: one page of it, or
// the first maxResults keys.
type ListKeysResult struct {
	// Keys is sorted and holds each key once, however many nodes own it.
	Keys []string
	// Truncated reports that further matching keys follow the last one
	// in Keys.
	Truncated bool
	// PartialNodes lists the members that did not answer. Keys only they
	// hold are missing from Keys.
	PartialNodes []string
	// Total is the number of distinct matching keys in the cluster, as
	// counted by each key's primary owner. It covers the whole listing,
	// not the page.
	Total int
}

// Sizes of a key listing.
const (
	// maxKeyPage is the most keys a node returns in one page, whatever
	// the caller asks for.
	maxKeyPage = 1000
	// defaultListKeysMax is how many keys ListKeys returns when the
	// caller sets no cap.
	defaultListKeysMax = 10000
)

// ListKeysAfter returns one page of the cluster's keys that match
// pattern: the ones that sort after `after`, at most limit of them (and
// at most 1000), in ascending order, each key once. Pass the last key of
// a page as `after` to read the next one; Truncated says whether there
// is one. pattern follows buildKeyMatcher: empty matches every key, a
// pattern with * ? or [ is a glob, anything else is a prefix.
//
// Every member is asked for its own first page after the cursor, and
// the pages are merged: the first limit keys of the cluster are among
// the first limit keys of each node. A page therefore costs each node
// one scan of its keys and one page on the wire, however many keys
// match. Keys written or deleted between two pages show up or not as
// they fall before or after the cursor; no key that stays is skipped or
// repeated.
//
// A member that does not answer is listed in PartialNodes and the call
// still succeeds, as with the cluster's other best-effort reads.
func (dm *DistMemory) ListKeysAfter(ctx context.Context, pattern, after string, limit int) (ListKeysResult, error) {
	matcher, err := buildKeyMatcher(pattern)
	if err != nil {
		return ListKeysResult{}, err
	}

	limit = min(max(limit, 1), maxKeyPage)

	var (
		mu      sync.Mutex
		merged  []string
		more    bool
		total   int
		partial []string
	)

	transport := dm.loadTransport()

	g, gctx := errgroup.WithContext(ctx)

	for _, peer := range dm.alivePeerIDs() {
		g.Go(func() error {
			page, ok := dm.peerKeyPage(gctx, transport, peer, pattern, matcher, after, limit)

			mu.Lock()
			defer mu.Unlock()

			if !ok {
				partial = append(partial, string(peer))

				return nil
			}

			merged = append(merged, page.Keys...)
			more = more || page.More

			total += page.Primary

			return nil
		})
	}

	_ = g.Wait() // every goroutine swallows its error; Wait can't fail.

	// Each node's page is sorted; a key held by several nodes came once
	// from each.
	slices.Sort(merged)

	merged = slices.Compact(merged)
	if len(merged) > limit {
		merged = merged[:limit]
		more = true
	}

	slices.Sort(partial)

	return ListKeysResult{Keys: merged, Truncated: more, PartialNodes: partial, Total: total}, nil
}

// ListKeys returns the first maxResults keys of the cluster that match
// pattern, sorted, each key once. A maxResults of 0 means 10000.
// Truncated says whether more keys match than were returned. It reads
// the listing page by page; use ListKeysAfter to page through a large
// key space without holding it all.
func (dm *DistMemory) ListKeys(ctx context.Context, pattern string, maxResults int) (ListKeysResult, error) {
	if maxResults <= 0 {
		maxResults = defaultListKeysMax
	}

	var (
		out   ListKeysResult
		after string
	)

	for {
		page, err := dm.ListKeysAfter(ctx, pattern, after, maxResults-len(out.Keys))
		if err != nil {
			return ListKeysResult{}, err
		}

		out.Keys = append(out.Keys, page.Keys...)
		out.Total = page.Total
		out.Truncated = page.Truncated

		for _, peer := range page.PartialNodes {
			if !slices.Contains(out.PartialNodes, peer) {
				out.PartialNodes = append(out.PartialNodes, peer)
			}
		}

		if !page.Truncated || len(page.Keys) == 0 || len(out.Keys) >= maxResults {
			return out, nil
		}

		after = page.Keys[len(page.Keys)-1]
	}
}

// peerKeyPage fetches one member's page: this node's by scanning its own
// shards, another's through the transport. It reports false when the
// member did not answer.
func (dm *DistMemory) peerKeyPage(
	ctx context.Context,
	transport DistTransport,
	peer cluster.NodeID,
	pattern string,
	matcher func(string) bool,
	after string,
	limit int,
) (KeyPage, bool) {
	if peer == dm.localNode.ID {
		return dm.localKeyPage(matcher, after, limit), true
	}

	if transport == nil { // cluster torn down mid-call
		return KeyPage{}, false
	}

	page, err := transport.ListKeys(ctx, string(peer), pattern, after, limit)
	if err != nil {
		dm.logger.Debug(
			"list-keys: a member did not answer",
			slog.String("peer", string(peer)),
			slog.Any("err", err),
		)

		return KeyPage{}, false
	}

	// A member cannot make the page larger than what was asked for.
	if len(page.Keys) > limit {
		page.Keys = page.Keys[:limit]
		page.More = true
	}

	return page, true
}

// alivePeerIDs returns the members a listing asks, this node included:
// the alive ones and the suspected ones. A suspected member is still on
// the ring and still holds its keys; it is asked, and reported in
// PartialNodes when it does not answer, where leaving it out would drop
// its keys from the listing without a word. Members that are dead or
// have left are off the ring and are not asked. Falls back to a
// self-only list when membership isn't wired up (single-process / test
// scenarios).
func (dm *DistMemory) alivePeerIDs() []cluster.NodeID {
	if dm.membership == nil {
		if dm.localNode != nil {
			return []cluster.NodeID{dm.localNode.ID}
		}

		return nil
	}

	nodes := dm.membership.List()
	out := make([]cluster.NodeID, 0, len(nodes))

	for _, n := range nodes {
		if n == nil || !n.State.OnRing() {
			continue
		}

		out = append(out, n.ID)
	}

	return out
}

// localKeyPage scans this node's shards once and returns its page of a
// listing: the limit smallest matching keys after the cursor, whether
// more follow, and how many matching keys the node is primary for.
//
// The keys are in hash maps, so every one is looked at. What is kept is
// bounded: a heap of the limit smallest keys seen so far, whose largest
// is replaced whenever a smaller key turns up.
func (dm *DistMemory) localKeyPage(matcher func(string) bool, after string, limit int) KeyPage {
	limit = min(max(limit, 1), maxKeyPage)

	var (
		page KeyPage
		kept = make(keyHeap, 0, limit)
	)

	for _, sh := range dm.shards {
		if sh == nil {
			continue
		}

		for key := range sh.items.All() {
			if !matcher(key) {
				continue
			}

			if dm.isPrimaryFor(key) {
				page.Primary++
			}

			if key > after && !kept.offer(key, limit) {
				page.More = true
			}
		}
	}

	page.Keys = kept
	slices.Sort(page.Keys)

	return page
}

// isPrimaryFor reports whether this node is the first owner of key on
// its ring.
func (dm *DistMemory) isPrimaryFor(key string) bool {
	if dm.ring == nil {
		return true
	}

	var buf [rebalanceOwnersBuffer]cluster.NodeID

	owners := dm.ring.LookupInto(key, buf[:0])

	return len(owners) > 0 && owners[0] == dm.localNode.ID
}

// keyHeap is a max-heap of keys: the largest is at index 0. It holds
// the smallest keys seen so far, up to a bound.
type keyHeap []string

// offer adds key to a heap bounded at limit keys. When the heap is full
// the largest key goes: the new one if it is larger than all of them.
// It reports false when a key was left out, the new one or another.
func (h *keyHeap) offer(key string, limit int) bool {
	if len(*h) < limit {
		*h = append(*h, key)
		h.siftUp(len(*h) - 1)

		return true
	}

	if heap := *h; key < heap[0] {
		heap[0] = key

		h.siftDown(0)
	}

	return false
}

// siftUp moves the key at child towards the root until its parent is
// not smaller.
func (h *keyHeap) siftUp(child int) {
	heap := *h

	for child > 0 {
		parent := (child - 1) / heapFanout
		if heap[parent] >= heap[child] {
			return
		}

		heap[parent], heap[child] = heap[child], heap[parent]
		child = parent
	}
}

// siftDown moves the key at parent away from the root until neither of
// its children is larger.
func (h *keyHeap) siftDown(parent int) {
	heap := *h

	for {
		largest := parent

		for child := heapFanout*parent + 1; child <= heapFanout*parent+heapFanout && child < len(heap); child++ {
			if heap[child] > heap[largest] {
				largest = child
			}
		}

		if largest == parent {
			return
		}

		heap[parent], heap[largest] = heap[largest], heap[parent]
		parent = largest
	}
}

// heapFanout is the number of children per node of keyHeap.
const heapFanout = 2
