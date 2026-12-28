package main

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/goccy/go-json"
	"github.com/gofiber/fiber/v3"

	"github.com/hyp3rd/hypercache/pkg/backend"
)

// The name "keys" belongs to the listing route: a GET of it returns the
// key listing, never a value. The single-key routes used to accept a
// write under that name all the same, and the value then read back as a
// JSON listing with status 200. They refuse it now, in either spelling.
func TestSingleKeyRoutes_RefuseTheListingRoutesName(t *testing.T) {
	t.Parallel()

	app, _ := newTestNode(t)

	for _, target := range []string{"/v1/cache/keys", "/v1/cache/%6Beys"} {
		for _, method := range []string{http.MethodPut, http.MethodDelete} {
			res := doRequest(t, app, method, target, "v", nil)

			var body errorResponse

			err := json.Unmarshal([]byte(res.body), &body)
			if err != nil {
				t.Fatalf("%s %s: body is not the error envelope: %q", method, target, res.body)
			}

			if res.status != http.StatusBadRequest || body.Code != codeBadRequest || !strings.Contains(body.Error, "batch") {
				t.Fatalf("%s %s: got %d %+v, want 400 %s pointing at the batch routes", method, target, res.status, body, codeBadRequest)
			}
		}
	}

	listing := doRequest(t, app, http.MethodGet, "/v1/cache/keys", "", nil)
	if listing.status != http.StatusOK || !strings.Contains(listing.body, `"keys":[]`) {
		t.Fatalf("a refused write left something behind: %d %s", listing.status, listing.body)
	}
}

// The batch routes carry the key named "keys" like any other: they take
// keys from the request body, where no route name can collide with them.
func TestBatchRoutes_CarryTheListingRoutesName(t *testing.T) {
	t.Parallel()

	app, _ := newTestNode(t)

	put := doRequest(t, app, http.MethodPost, "/v1/cache/batch/put", `{"items":[{"key":"keys","value":"the value"}]}`, nil)
	if put.status != http.StatusOK || !strings.Contains(put.body, `"stored":true`) {
		t.Fatalf("batch put of the key: %d %s", put.status, put.body)
	}

	got := doRequest(t, app, http.MethodPost, "/v1/cache/batch/get", `{"keys":["keys"]}`, nil)

	var read batchGetResponse

	err := json.Unmarshal([]byte(got.body), &read)
	if err != nil || len(read.Results) != 1 || !read.Results[0].Found {
		t.Fatalf("batch get: %d %s (%v)", got.status, got.body, err)
	}

	// Batch reads always return the value base64-encoded.
	value, err := base64.StdEncoding.DecodeString(read.Results[0].Value)
	if err != nil || string(value) != "the value" {
		t.Fatalf("batch get of the key returned %+v (%v)", read.Results[0], err)
	}

	listing := doRequest(t, app, http.MethodGet, "/v1/cache/keys", "", nil)
	if listing.status != http.StatusOK || !strings.Contains(listing.body, `"keys":["keys"]`) {
		t.Fatalf("the listing route: %d %s", listing.status, listing.body)
	}

	del := doRequest(t, app, http.MethodPost, "/v1/cache/batch/delete", `{"keys":["keys"]}`, nil)
	if del.status != http.StatusOK || !strings.Contains(del.body, `"deleted":true`) {
		t.Fatalf("batch delete of the key: %d %s", del.status, del.body)
	}
}

// Keys are opaque: one that spells another route, or carries a path
// separator, is an ordinary key once it is percent-encoded.
func TestSingleKeyRoutes_CarryKeysThatLookLikePaths(t *testing.T) {
	t.Parallel()

	app, _ := newTestNode(t)

	cases := map[string]string{
		"/v1/cache/batch":       "batch",
		"/v1/cache/a%2Fb":       "a/b",
		"/v1/cache/caf%C3%A9":   "café",
		"/v1/cache/50%25%20off": "50% off",
	}

	for target, key := range cases {
		put := doRequest(t, app, http.MethodPut, target, "value of "+key, nil)
		if put.status != http.StatusOK || !strings.Contains(put.body, `"stored":true`) {
			t.Fatalf("PUT %s: %d %s", target, put.status, put.body)
		}

		got := doRequest(t, app, http.MethodGet, target, "", nil)
		if got.status != http.StatusOK || got.body != "value of "+key {
			t.Fatalf("GET %s: %d %q", target, got.status, got.body)
		}

		request, err := json.Marshal(map[string][]string{"keys": {key}})
		if err != nil {
			t.Fatalf("encode batch request: %v", err)
		}

		batch := doRequest(t, app, http.MethodPost, "/v1/cache/batch/get", string(request), nil)
		if !strings.Contains(batch.body, `"found":true`) {
			t.Fatalf("the key %q written through %s is not the key the batch route reads: %s", key, target, batch.body)
		}
	}
}

// A key longer than the API's limit is refused on every route that
// names one, before it reaches the cache. The limit is the one the API
// description has always stated; it was not applied.
func TestKeyRoutes_RefuseKeysOverTheLimit(t *testing.T) {
	t.Parallel()

	app, _ := newTestNode(t)
	tooLong := strings.Repeat("k", backend.MaxDistKeyBytes+1)
	atLimit := strings.Repeat("k", backend.MaxDistKeyBytes)

	for _, method := range []string{http.MethodPut, http.MethodGet, http.MethodHead, http.MethodDelete} {
		res := doRequest(t, app, method, "/v1/cache/"+tooLong, "v", nil)
		if res.status != http.StatusBadRequest {
			t.Fatalf("%s of a %d-byte key answered %d, want 400", method, len(tooLong), res.status)
		}
	}

	put := doRequest(t, app, http.MethodPut, "/v1/cache/"+atLimit, "v", nil)
	if put.status != http.StatusOK {
		t.Fatalf("PUT of a key at the limit answered %d: %s", put.status, put.body)
	}

	if got := doRequest(t, app, http.MethodGet, "/v1/cache/"+atLimit, "", nil); got.status != http.StatusOK || got.body != "v" {
		t.Fatalf("GET of a key at the limit answered %d %q", got.status, got.body)
	}

	body, err := json.Marshal(batchPutRequest{Items: []batchPutItem{
		{Key: tooLong, Value: "v"},
		{Key: "fine", Value: "v"},
	}})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	batch := doRequest(t, app, http.MethodPost, "/v1/cache/batch/put", string(body), nil)

	var stored batchPutResponse

	err = json.Unmarshal([]byte(batch.body), &stored)
	if err != nil || len(stored.Results) != 2 {
		t.Fatalf("batch put: %d %s (%v)", batch.status, batch.body, err)
	}

	if stored.Results[0].Stored || stored.Results[0].Code != codeBadRequest || !stored.Results[1].Stored {
		t.Fatalf("batch put: the long key must be refused and the other stored: %+v", stored.Results)
	}
}

// A request the cache refuses because of what it asks for is the
// caller's to fix, and is answered 400. A negative TTL used to be
// answered 500, as if the node had failed.
func TestPut_RefusedInputIsABadRequest(t *testing.T) {
	t.Parallel()

	app, _ := newTestNode(t)

	res := doRequest(t, app, http.MethodPut, "/v1/cache/k?ttl=-5s", "v", nil)

	var body errorResponse

	err := json.Unmarshal([]byte(res.body), &body)
	if err != nil {
		t.Fatalf("body %q is not the error envelope: %v", res.body, err)
	}

	if res.status != http.StatusBadRequest || body.Code != codeBadRequest {
		t.Fatalf("a negative ttl answered %d %+v, want 400 %s", res.status, body, codeBadRequest)
	}

	batch := doRequest(t, app, http.MethodPost, "/v1/cache/batch/put", `{"items":[{"key":"k","value":"v","ttl_ms":-5}]}`, nil)
	if !strings.Contains(batch.body, `"code":"`+codeBadRequest+`"`) {
		t.Fatalf("a negative ttl in a batch: %d %s, want the item refused with %s", batch.status, batch.body, codeBadRequest)
	}
}

// listKeysPage fetches one page of the key listing.
func listKeysPage(t *testing.T, app *fiber.App, query string) listKeysResponse {
	t.Helper()

	res := doRequest(t, app, http.MethodGet, "/v1/cache/keys?"+query, "", nil)
	if res.status != http.StatusOK {
		t.Fatalf("GET /v1/cache/keys?%s: %d %s", query, res.status, res.body)
	}

	var page listKeysResponse

	err := json.Unmarshal([]byte(res.body), &page)
	if err != nil {
		t.Fatalf("decode the listing: %v (%s)", err, res.body)
	}

	return page
}

// A cursor names the last key of the page before, not a position in the
// listing. A key deleted between two pages therefore moves nothing: the
// next page starts with the key that followed the cursor. Counted by
// position, every key after the deleted one would shift up by one and
// the first key of the next page would be skipped.
func TestListKeys_NextPageFollowsTheLastKeyNotAPosition(t *testing.T) {
	t.Parallel()

	app, _ := newTestNode(t)

	const seeded = 30

	want := make([]string, 0, seeded)

	for i := range seeded {
		key := fmt.Sprintf("page-%02d", i)

		if res := doRequest(t, app, http.MethodPut, "/v1/cache/"+key, "v", nil); res.status != http.StatusOK {
			t.Fatalf("seed %s: %d %s", key, res.status, res.body)
		}

		want = append(want, key)
	}

	first := listKeysPage(t, app, "q=page-&limit=10")
	if !slices.Equal(first.Keys, want[:10]) || first.NextCursor == "" || first.TotalMatched != seeded {
		t.Fatalf("first page: %v, next %q, total %d; want the first ten keys, a cursor and a total of %d",
			first.Keys, first.NextCursor, first.TotalMatched, seeded)
	}

	if res := doRequest(t, app, http.MethodDelete, "/v1/cache/"+want[3], "", nil); res.status != http.StatusOK {
		t.Fatalf("delete %s: %d %s", want[3], res.status, res.body)
	}

	second := listKeysPage(t, app, "q=page-&limit=10&cursor="+url.QueryEscape(first.NextCursor))
	if !slices.Equal(second.Keys, want[10:20]) {
		t.Fatalf("second page after a key of the first was deleted: %v, want %v", second.Keys, want[10:20])
	}

	third := listKeysPage(t, app, "q=page-&limit=10&cursor="+url.QueryEscape(second.NextCursor))
	if !slices.Equal(third.Keys, want[20:]) || third.NextCursor != "" {
		t.Fatalf("last page: %v, next %q; want the last ten keys and no cursor", third.Keys, third.NextCursor)
	}
}

// A cursor is whatever the server issued. A position, which is what a
// cursor used to be, is refused rather than read as a key to continue
// after.
func TestListKeys_RefusesACursorItDidNotIssue(t *testing.T) {
	t.Parallel()

	app, _ := newTestNode(t)

	for _, cursor := range []string{"10", "0", "k.", "k.%%%", "x.YQ"} {
		res := doRequest(t, app, http.MethodGet, "/v1/cache/keys?cursor="+url.QueryEscape(cursor), "", nil)

		var body errorResponse

		err := json.Unmarshal([]byte(res.body), &body)
		if err != nil || res.status != http.StatusBadRequest || body.Code != codeBadRequest {
			t.Errorf("cursor %q: got %d %s, want 400 %s", cursor, res.status, res.body, codeBadRequest)
		}
	}
}
