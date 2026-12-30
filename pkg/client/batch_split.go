package client

import (
	"context"
	"fmt"
	"slices"
	"sync"
)

// batchRoute says how one batch goes out.
//
// A batch that goes out whole, as one request, has no groups: preferred
// names the endpoint to ask first, if there is one. Any other batch is
// described by its groups, and preferred is not used.
type batchRoute struct {
	preferred *endpoint
	// order lists the positions of the items in the caller's slice, group
	// after group, and within a group in the caller's order. It is nil
	// when the batch is a single group, whose order is the caller's.
	order []int
	// groups are the runs of order that are sent together.
	groups []batchGroup
}

// whole reports whether the batch is sent as it is, in one request.
func (r *batchRoute) whole() bool { return len(r.groups) == 0 }

// batchGroup is the items of a batch whose keys have the same first
// owner among the members the client can address.
type batchGroup struct {
	// preferred is the endpoint of that owner, which is asked first. It
	// is nil for the keys none of whose owners the client can address:
	// they go to whichever endpoint a call without a key goes to.
	preferred *endpoint
	// start and end bound the group in the order its batch is sent in.
	start, end int
}

// divide groups the count items of a batch by the first owner of their
// keys the client can address. keyAt returns the key of an item.
//
// A batch with a single owner is the common case for a small one, and it
// costs the lookups and nothing else: nothing is allocated for it.
func (t *ownerTable) divide(count int, keyAt func(i int) string) batchRoute {
	first := t.first(keyAt(0))
	other := first
	same := 1

	for ; same < count; same++ {
		other = t.first(keyAt(same))
		if other != first {
			break
		}
	}

	if same == count {
		return batchRoute{preferred: first}
	}

	owners := []*endpoint{first, other}
	sizes := []int{same, 1}
	groupOf := make([]int, count)

	groupOf[same] = 1

	for i := same + 1; i < count; i++ {
		owner := t.first(keyAt(i))

		// A cluster has a handful of nodes, so a scan beats a map.
		group := slices.Index(owners, owner)
		if group < 0 {
			group = len(owners)
			owners = append(owners, owner)
			sizes = append(sizes, 0)
		}

		groupOf[i] = group
		sizes[group]++
	}

	return arrange(owners, sizes, groupOf)
}

// arrange turns the group of every item into the order the items are
// sent in: group after group, each in the order the caller gave. Keeping
// that order is what lets a batch write one key twice and end with the
// later value, since both writes are in the same group.
func arrange(owners []*endpoint, sizes, groupOf []int) batchRoute {
	groups := make([]batchGroup, len(owners))
	next := make([]int, len(owners))
	end := 0

	for group, size := range sizes {
		groups[group] = batchGroup{preferred: owners[group], start: end, end: end + size}
		next[group] = end
		end = groups[group].end
	}

	order := make([]int, len(groupOf))

	for i, group := range groupOf {
		order[next[group]] = i
		next[group]++
	}

	return batchRoute{order: order, groups: groups}
}

// routeBatch decides how a batch of count items goes out. keyAt returns
// the key of an item.
//
// A client that knows the ring divides the batch by the owners of its
// keys. One that does not has a single group, and so has a batch all of
// whose keys have the same first owner. A single group goes out whole
// when it fits one request and in parts when it does not.
func (c *Client) routeBatch(count int, keyAt func(i int) string) batchRoute {
	var route batchRoute

	table := c.view.Load().owners
	if table != nil {
		route = table.divide(count, keyAt)
	}

	if route.whole() && count > MaxBatchItems {
		route.groups = []batchGroup{{preferred: route.preferred, end: count}}
	}

	return route
}

// anyEndpoint returns the endpoint a call without an owner would ask
// first right now: the next one the rotation points at that has not
// failed recently, or simply the next one when all of them have.
func (c *Client) anyEndpoint() *endpoint {
	var buf [inlinePlan]*endpoint

	plan := c.view.Load().plan(&request{}, c.nextRotation(), buf[:0])

	for _, ep := range plan {
		if !ep.resting(&c.clock) {
			return ep
		}
	}

	return plan[0]
}

// batchCommand is what tells the batch commands apart for the code that
// sends a divided batch and puts the answers back in order.
type batchCommand[I, R any] struct {
	// send performs one request for items, asking preferred first when
	// it is set, and returns one result for each item, in order.
	send func(ctx context.Context, c *Client, preferred *endpoint, items []I) ([]R, error)
	// failed returns the result of an item whose request failed with err.
	failed func(item *I, err error) R
}

// matchBatchAnswer holds a batch answer to what everything after it
// relies on: a result for every item of the request. With any other
// number of results there is no telling which item each of them is for.
func matchBatchAnswer(results, items int) error {
	if results == items {
		return nil
	}

	return fmt.Errorf("hypercache: %w: %d results for %d items", errBatchAnswer, results, items)
}

// batchFailure is what failed in a batch, or in one group of it.
type batchFailure struct {
	// items counts the items whose request failed.
	items int
	// first is the position in the caller's slice of the earliest of
	// those items, and err the failure of the request that carried it.
	first int
	err   error
}

// add records the failure of a request for count items, the earliest of
// which the caller gave at position first.
func (f *batchFailure) add(first, count int, err error) {
	if f.err == nil || first < f.first {
		f.first, f.err = first, err
	}

	f.items += count
}

// batchRun is one batch on its way as more than one request.
type batchRun[I, R any] struct {
	c   *Client
	cmd batchCommand[I, R]
	// items are the caller's items in the order they are sent in, and
	// order[i] is the position of items[i] in the caller's slice and in
	// results. A nil order means the two orders are the same.
	items   []I
	order   []int
	results []R
}

// runBatch sends a batch that does not go out whole and returns one
// result per item, in the order of items.
//
// Each group of route is a request of its own to the node that owns its
// keys, so that no node has to pass an item on to another. The groups
// travel side by side. A group that does not fit one request goes out in
// parts, one after the other, because the order of a group's items is
// the order its writes are applied in.
func runBatch[I, R any](ctx context.Context, c *Client, items []I, route batchRoute, cmd batchCommand[I, R]) ([]R, error) {
	run := &batchRun[I, R]{
		c:       c,
		cmd:     cmd,
		items:   inSendingOrder(items, route.order),
		order:   route.order,
		results: make([]R, len(items)),
	}

	failed := run.sendGroups(ctx, route.groups)

	switch {
	case failed.err == nil:
		return run.results, nil
	case failed.items == len(items):
		return nil, failed.err
	default:
		return run.results, fmt.Errorf("%w: %d of %d items were not answered: %w", ErrPartialBatch, failed.items, len(items), failed.err)
	}
}

// inSendingOrder returns the items in the order they are sent in: the
// one order names, or the caller's own when order is nil.
//
// It is a copy in both cases. The requests of a divided batch run on
// other goroutines, and handing them the caller's slice would make the
// slice of every caller escape to the heap, the one of a small batch
// that goes out whole included.
func inSendingOrder[I any](items []I, order []int) []I {
	if order == nil {
		return slices.Clone(items)
	}

	sent := make([]I, len(items))
	for i, given := range order {
		sent[i] = items[given]
	}

	return sent
}

// sendGroups sends every group, side by side when there are several, and
// returns what failed in all of them together.
func (b *batchRun[I, R]) sendGroups(ctx context.Context, groups []batchGroup) batchFailure {
	if len(groups) == 1 {
		return b.sendGroup(ctx, groups[0])
	}

	failures := make([]batchFailure, len(groups))

	var wg sync.WaitGroup

	for i, group := range groups {
		wg.Go(func() { failures[i] = b.sendGroup(ctx, group) })
	}

	wg.Wait()

	var failed batchFailure

	for _, failure := range failures {
		if failure.err != nil {
			failed.add(failure.first, failure.items, failure.err)
		}
	}

	return failed
}

// sendGroup sends one group in requests of at most MaxBatchItems items,
// one after the other, files the answers under the positions the caller
// gave the items, and returns what failed. A request that fails does not
// stop the ones after it: each is a call of its own.
//
// All requests of a group ask the same endpoint first. For a group with
// an owner that is the owner. A group without one that needs more than
// one request picks an endpoint for all of them: a node stamps the
// writes it coordinates by its own clock, so only one node coordinating
// every request keeps their writes in the order they were sent whatever
// the clocks of the others say.
func (b *batchRun[I, R]) sendGroup(ctx context.Context, group batchGroup) batchFailure {
	var failed batchFailure

	preferred := group.preferred
	if preferred == nil && group.end-group.start > MaxBatchItems {
		preferred = b.c.anyEndpoint()
	}

	for from := group.start; from < group.end; from += MaxBatchItems {
		to := min(from+MaxBatchItems, group.end)

		answers, err := b.cmd.send(ctx, b.c, preferred, b.items[from:to])
		if err != nil {
			failed.add(b.given(from), to-from, err)

			for sent := from; sent < to; sent++ {
				b.results[b.given(sent)] = b.cmd.failed(&b.items[sent], err)
			}

			continue
		}

		for i, answer := range answers {
			b.results[b.given(from+i)] = answer
		}
	}

	return failed
}

// given returns the position the caller gave the item that is sent at
// position sent.
func (b *batchRun[I, R]) given(sent int) int {
	if b.order == nil {
		return sent
	}

	return b.order[sent]
}
