package client

import (
	"errors"
	"slices"
	"strconv"
	"testing"
)

// routeKeys returns count distinct keys.
func routeKeys(count int) []string {
	keys := make([]string, count)
	for i := range keys {
		keys[i] = "route:" + strconv.Itoa(i) + "/" + strconv.Itoa(i*7919)
	}

	return keys
}

// divideKeys divides keys the way a batch command does.
func divideKeys(table *ownerTable, keys []string) batchRoute {
	return table.divide(len(keys), func(i int) string { return keys[i] })
}

// TestOwnerTable_FirstIsTheOwnerNamedFirst pins the lookup a batch is
// divided by to the one a single-key call is routed by: the same
// endpoint comes first in both, and a key with no owner the client can
// address has none in both.
func TestOwnerTable_FirstIsTheOwnerNamedFirst(t *testing.T) {
	t.Parallel()

	shapes := []struct {
		members, replication int
		hidden               []string
	}{
		{1, 1, nil},
		{3, 2, nil},
		{5, 3, nil},
		{5, 2, []string{"node-1"}},
		{5, 2, []string{"node-0", "node-2", "node-4"}},
		{4, 1, []string{"node-3"}},
	}

	for _, shape := range shapes {
		_, table := ringFixture(shape.members, shape.replication, 64, shape.hidden...)
		unowned := 0

		for _, key := range routeKeys(2000) {
			var want *endpoint

			if owners := table.owners(key, nil); len(owners) > 0 {
				want = owners[0]
			} else {
				unowned++
			}

			if got := table.first(key); got != want {
				t.Fatalf("%+v: first(%q) = %v, owners names %v first", shape, key, got, want)
			}
		}

		// With fewer hidden members than replicas every key has an owner
		// the client can address; otherwise some keys have none.
		if wantUnowned := len(shape.hidden) >= shape.replication; (unowned > 0) != wantUnowned {
			t.Errorf("%+v: %d keys have no addressable owner, want some = %v", shape, unowned, wantUnowned)
		}
	}
}

// requireGroupsCoverTheBatch checks the shape of a divided batch: the
// groups follow each other without a gap from the first item sent to
// the last, and every position of the caller's slice is sent once.
func requireGroupsCoverTheBatch(t *testing.T, route batchRoute, count int) {
	t.Helper()

	end := 0

	for i, group := range route.groups {
		if group.start != end || group.end <= group.start {
			t.Fatalf("group %d covers [%d, %d), want it to start at %d and hold something", i, group.start, group.end, end)
		}

		end = group.end
	}

	sent := slices.Clone(route.order)
	slices.Sort(sent)

	for i, given := range sent {
		if given != i {
			t.Fatalf("the order of a divided batch names position %d where %d belongs: an item is missing or sent twice", given, i)
		}
	}

	if end != count || len(route.order) != count {
		t.Fatalf("the groups end at %d and the order holds %d positions, want %d of each", end, len(route.order), count)
	}
}

// requireGroupsOfOneOwnerEach checks what the groups of a divided batch
// hold: each the items of one first owner and of no other, in the order
// the caller gave them, and no two groups the items of the same owner.
func requireGroupsOfOneOwnerEach(t *testing.T, table *ownerTable, keys []string, route batchRoute) {
	t.Helper()

	seen := make([]*endpoint, 0, len(route.groups))

	for i, group := range route.groups {
		if slices.Contains(seen, group.preferred) {
			t.Fatalf("group %d goes to an endpoint an earlier group goes to", i)
		}

		seen = append(seen, group.preferred)

		sent := route.order[group.start:group.end]
		if !slices.IsSorted(sent) {
			t.Fatalf("group %d does not keep the caller's order", i)
		}

		for _, given := range sent {
			if owner := table.first(keys[given]); owner != group.preferred {
				t.Fatalf("%q is in the group of %v, its first owner is %v", keys[given], group.preferred, owner)
			}
		}
	}
}

// TestDivide_GroupsItemsByFirstOwnerInTheCallersOrder pins how a batch
// is divided: one group per first owner, each holding exactly the items
// of that owner, in the order the caller gave them. The order is what
// makes a key written twice end with its later value.
func TestDivide_GroupsItemsByFirstOwnerInTheCallersOrder(t *testing.T) {
	t.Parallel()

	shapes := []struct {
		members, replication int
		hidden               []string
	}{
		{3, 2, nil},
		{5, 3, nil},
		{12, 3, nil},
		{5, 1, []string{"node-1", "node-3"}},
	}

	for _, shape := range shapes {
		_, table := ringFixture(shape.members, shape.replication, 64, shape.hidden...)
		keys := routeKeys(3000)
		route := divideKeys(table, keys)

		requireGroupsCoverTheBatch(t, route, len(keys))
		requireGroupsOfOneOwnerEach(t, table, keys, route)

		// Without hidden members every member is the first owner of some
		// of this many keys; with them, one group has no endpoint.
		if want := shape.members - len(shape.hidden) + min(len(shape.hidden), 1); len(route.groups) != want {
			t.Errorf("%+v: %d groups, want %d", shape, len(route.groups), want)
		}
	}
}

// keysByFirstOwner sorts keys by the endpoint the table names first for
// them; the keys it names none for are under nil.
func keysByFirstOwner(table *ownerTable, keys []string) map[*endpoint][]string {
	out := map[*endpoint][]string{}

	for _, key := range keys {
		owner := table.first(key)

		out[owner] = append(out[owner], key)
	}

	return out
}

// TestDivide_OneOwnerIsNotDivided pins the batch that needs no split:
// when every key has the same first owner the batch stays whole and
// names that owner as the endpoint to ask first, and one key of another
// owner is enough to divide it.
func TestDivide_OneOwnerIsNotDivided(t *testing.T) {
	t.Parallel()

	_, table := ringFixture(5, 3, 64)
	byOwner := keysByFirstOwner(table, routeKeys(500))

	for owner, keys := range byOwner {
		route := divideKeys(table, keys)
		if route.preferred != owner || route.groups != nil || route.order != nil {
			t.Fatalf("%d keys of %s: preferred = %v, %d groups; want the batch whole and sent to their owner",
				len(keys), owner.url, route.preferred, len(route.groups))
		}

		for other, otherKeys := range byOwner {
			mixed := divideKeys(table, slices.Concat(keys, otherKeys[:1]))

			if other != owner && (len(mixed.groups) != 2 || mixed.groups[0].preferred != owner || mixed.groups[1].preferred != other) {
				t.Fatalf("a batch of two owners was divided into %d groups", len(mixed.groups))
			}
		}
	}
}

// TestDivide_KeysWithoutAnAddressableOwnerStayTogether pins the batch
// none of whose keys has an owner the client can address: it stays
// whole as well, and has no endpoint to ask first.
func TestDivide_KeysWithoutAnAddressableOwnerStayTogether(t *testing.T) {
	t.Parallel()

	_, table := ringFixture(3, 1, 64, "node-0", "node-1")

	unowned := keysByFirstOwner(table, routeKeys(500))[nil]
	if len(unowned) == 0 {
		t.Fatal("the fixture has no key without an addressable owner")
	}

	route := divideKeys(table, unowned)
	if route.preferred != nil || route.groups != nil {
		t.Fatalf("%d keys without an addressable owner: preferred = %v, %d groups; want the batch whole",
			len(unowned), route.preferred, len(route.groups))
	}
}

// TestBatchFailure_KeepsTheFailureOfTheEarliestItem pins what a batch
// reports when several of its requests failed: how many items they
// carried together, and the failure of the one with the earliest item,
// in whatever order the failures are recorded.
func TestBatchFailure_KeepsTheFailureOfTheEarliestItem(t *testing.T) {
	t.Parallel()

	early := &StatusError{HTTPStatus: 503, Code: codeDraining}
	late := &StatusError{HTTPStatus: 500, Code: codeInternal}

	orders := [][]struct {
		first, count int
		err          error
	}{
		{{40, 10, late}, {3, 5, early}},
		{{3, 5, early}, {40, 10, late}},
	}

	for _, order := range orders {
		var failed batchFailure

		for _, failure := range order {
			failed.add(failure.first, failure.count, failure.err)
		}

		if failed.items != 15 || failed.first != 3 || !errors.Is(failed.err, early) {
			t.Errorf("recorded as %+v: %d items, first %d, %v; want 15 items and the failure of item 3",
				order, failed.items, failed.first, failed.err)
		}
	}

	var none batchFailure

	if none.err != nil || none.items != 0 {
		t.Errorf("a batch nothing failed in reports %+v", none)
	}
}

// planOf returns the URLs of the endpoints a view plans for req.
func planOf(v *view, req *request, rotation int64) []string {
	var buf [inlinePlan]*endpoint

	plan := v.plan(req, rotation, buf[:0])

	urls := make([]string, 0, len(plan))
	for _, ep := range plan {
		urls = append(urls, ep.url)
	}

	return urls
}

// TestPlan_PreferredEndpointComesFirst pins what a request with a
// preferred endpoint gets: that endpoint first, then every other one
// once, in the order the rotation gives. An endpoint the view no longer
// lists is not tried at all: the cluster has taken the node away.
func TestPlan_PreferredEndpointComesFirst(t *testing.T) {
	t.Parallel()

	const last = "seed"

	alive := []*endpoint{{url: "a"}, {url: "b"}, {url: "c"}}
	seed := &endpoint{url: last}
	gone := &endpoint{url: "gone"}

	v := &view{}

	v.tiers[tierAlive] = alive
	v.tiers[tierSeed] = []*endpoint{seed}

	tests := []struct {
		name     string
		req      *request
		rotation int64
		want     []string
	}{
		{"no preference", &request{}, 0, []string{"a", "b", "c", last}},
		{"no preference, rotated", &request{}, 1, []string{"b", "c", "a", last}},
		{"preferred is where the rotation starts", &request{preferred: alive[0]}, 0, []string{"a", "b", "c", last}},
		{"preferred is further on", &request{preferred: alive[2]}, 0, []string{"c", "a", "b", last}},
		{"preferred with a rotation", &request{preferred: alive[1]}, 2, []string{"b", "c", "a", last}},
		{"preferred is a seed", &request{preferred: seed}, 0, []string{last, "a", "b", "c"}},
		{"preferred left the view", &request{preferred: gone}, 1, []string{"b", "c", "a", last}},
	}

	for _, tc := range tests {
		if got := planOf(v, tc.req, tc.rotation); !slices.Equal(got, tc.want) {
			t.Errorf("%s: plan = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestPlan_PreferredEndpointTakesThePlaceOfTheKey pins the precedence of
// the two ways a request names where it goes: a preferred endpoint is a
// decision already made, so the owners of a key are not looked up on top
// of it.
func TestPlan_PreferredEndpointTakesThePlaceOfTheKey(t *testing.T) {
	t.Parallel()

	_, table := ringFixture(3, 2, 64)

	v := &view{owners: table}
	for _, ep := range table.endpoints {
		v.place(tierAlive, ep)
	}

	const key = "user:12345/profile"

	owners := table.owners(key, nil)

	var other *endpoint

	for _, ep := range v.tiers[tierAlive] {
		if !slices.Contains(owners, ep) {
			other = ep
		}
	}

	if len(owners) != 2 || other == nil {
		t.Fatalf("the fixture needs two owners and one node that is neither: %d owners", len(owners))
	}

	byKey := planOf(v, &request{key: key}, 0)
	if !slices.Equal(byKey[:2], []string{owners[0].url, owners[1].url}) {
		t.Fatalf("a request for a key is planned as %v, want its owners %s and %s first", byKey, owners[0].url, owners[1].url)
	}

	preferred := planOf(v, &request{key: key, preferred: other}, 0)
	if len(preferred) != 3 || preferred[0] != other.url {
		t.Errorf("a request with a preferred endpoint is planned as %v, want %s first and every endpoint once", preferred, other.url)
	}
}

// BenchmarkBatchRoute measures what dividing a batch of 100 keys costs
// the caller of a batch command: for a batch with one owner, which must
// cost the lookups and no allocation, and for one spread over a cluster.
func BenchmarkBatchRoute(b *testing.B) {
	const batch = 100

	_, table := ringFixture(5, 3, 64)

	spread := routeKeys(batch)
	oneOwner := keysByFirstOwner(table, routeKeys(20*batch))[table.first(spread[0])][:batch]

	for name, keys := range map[string][]string{"one owner": oneOwner, "five owners": spread} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()

			for b.Loop() {
				_ = divideKeys(table, keys)
			}
		})
	}
}

// BenchmarkPlan measures lining up the endpoints for one request: with
// no first choice, by key, and with the preferred endpoint of a batch.
// None of the three may allocate.
func BenchmarkPlan(b *testing.B) {
	_, table := ringFixture(5, 3, 64)

	v := &view{owners: table}
	for _, ep := range table.endpoints {
		v.place(tierAlive, ep)
	}

	requests := map[string]*request{
		"rotation":  {},
		"by key":    {key: "user:12345/profile"},
		"preferred": {preferred: v.tiers[tierAlive][3]},
	}

	for name, req := range requests {
		b.Run(name, func(b *testing.B) {
			var buf [inlinePlan]*endpoint

			b.ReportAllocs()

			for b.Loop() {
				_ = v.plan(req, 1, buf[:0])
			}
		})
	}
}
