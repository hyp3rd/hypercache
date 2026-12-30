package main

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/goccy/go-json"
	fiber "github.com/gofiber/fiber/v3"
)

// A batch larger than the limit is refused as a whole. A batch used to
// be bounded only by the size of the request body, which is room for
// more than a hundred thousand small items worked through one by one.
func TestBatchRoutes_RefuseOversizedBatches(t *testing.T) {
	t.Parallel()

	app, _ := newTestNode(t)

	keys := make([]string, maxBatchItems+1)
	items := make([]batchPutItem, maxBatchItems+1)

	for i := range keys {
		keys[i] = "k" + strconv.Itoa(i)
		items[i] = batchPutItem{Key: keys[i], Value: "v"}
	}

	bodies := map[string]any{
		"/v1/cache/batch/get":    batchGetRequest{Keys: keys},
		"/v1/cache/batch/delete": batchDeleteRequest{Keys: keys},
		"/v1/cache/batch/put":    batchPutRequest{Items: items},
	}

	for route, payload := range bodies {
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatalf("encode: %v", err)
		}

		res := doRequest(t, app, http.MethodPost, route, string(body), nil)
		if res.status != http.StatusBadRequest || !strings.Contains(res.body, codeBadRequest) {
			t.Fatalf("%s with %d items answered %d %.120s, want 400", route, len(keys), res.status, res.body)
		}
	}

	// Nothing of a refused batch was applied.
	listing := doRequest(t, app, http.MethodGet, "/v1/cache/keys", "", nil)
	if !strings.Contains(listing.body, `"keys":[]`) {
		t.Fatalf("a refused batch stored something: %.200s", listing.body)
	}
}

// The results of a batch are in the order of the request, and a key
// written more than once in a batch ends with the value written last,
// whatever runs side by side inside the server.
func TestBatchPut_KeepsRequestOrder(t *testing.T) {
	t.Parallel()

	app, _ := newTestNode(t)

	const distinct = 400

	items := make([]batchPutItem, 0, distinct)
	for i := range distinct {
		items = append(items, batchPutItem{Key: fmt.Sprintf("ordered-%03d", i), Value: strconv.Itoa(i)})
	}

	stored := postBatchPut(t, app, items)
	for i, result := range stored.Results {
		if !result.Stored || result.Key != items[i].Key {
			t.Fatalf("result %d is %+v, want %q stored", i, result, items[i].Key)
		}
	}

	const rewrites = 40

	repeated := make([]batchPutItem, 0, rewrites+distinct)
	for i := range rewrites {
		repeated = append(repeated, batchPutItem{Key: "rewritten", Value: strconv.Itoa(i)})
	}

	// Enough other keys around it that the batch would run side by side.
	repeated = append(repeated, items...)

	postBatchPut(t, app, repeated)

	got := doRequest(t, app, http.MethodGet, "/v1/cache/rewritten", "", nil)
	if got.status != http.StatusOK || got.body != strconv.Itoa(rewrites-1) {
		t.Fatalf("a key written %d times in one batch holds %q, want the last value %d", rewrites, got.body, rewrites-1)
	}
}

func postBatchPut(t *testing.T, app *fiber.App, items []batchPutItem) batchPutResponse {
	t.Helper()

	body, err := json.Marshal(batchPutRequest{Items: items})
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	res := doRequest(t, app, http.MethodPost, "/v1/cache/batch/put", string(body), nil)

	var out batchPutResponse

	err = json.Unmarshal([]byte(res.body), &out)
	if err != nil || len(out.Results) != len(items) {
		t.Fatalf("batch put: %d %.200s (%v)", res.status, res.body, err)
	}

	return out
}

// overlapPatience is how long a visit waits for a second one to start
// before it gives up. It only runs out when the visits are made one
// after the other, which is the defect the test is there to find.
const overlapPatience = 2 * time.Second

// visitLog records what forEachItem did with a run of indexes.
type visitLog struct {
	mu       sync.Mutex
	visits   []int
	inFlight atomic.Int64
	peak     atomic.Int64
	// overlapped is closed once two visits were in flight together, or
	// once a visit gave up waiting for that. It is nil for a run too
	// short to overlap, whose visits do not wait.
	overlapped chan struct{}
	settle     sync.Once
}

// newVisitLog returns the log for a run of count indexes.
func newVisitLog(count int) *visitLog {
	log := &visitLog{visits: make([]int, count)}
	if count > 1 {
		log.overlapped = make(chan struct{})
	}

	return log
}

// visit is the work of one index: it notes how many are in flight, stays
// until a second visit has started, and counts the visit. Waiting for the
// second visit, instead of sleeping and hoping it starts in that time,
// keeps the overlap the test looks for from depending on how busy the
// machine is.
func (v *visitLog) visit(index int) {
	now := v.inFlight.Add(1)

	for {
		seen := v.peak.Load()
		if now <= seen || v.peak.CompareAndSwap(seen, now) {
			break
		}
	}

	if v.overlapped != nil {
		if now > 1 {
			v.settle.Do(func() { close(v.overlapped) })
		}

		select {
		case <-v.overlapped:
		case <-time.After(overlapPatience):
			v.settle.Do(func() { close(v.overlapped) })
		}
	}

	v.mu.Lock()

	v.visits[index]++

	v.mu.Unlock()

	v.inFlight.Add(-1)
}

// forEachItem visits every index once, with a bounded number of them in
// flight.
func TestForEachItem(t *testing.T) {
	t.Parallel()

	for _, count := range []int{0, 1, 2, batchWorkers, batchWorkers + 1, 1000} {
		log := newVisitLog(count)

		forEachItem(count, log.visit)

		for index, times := range log.visits {
			if times != 1 {
				t.Fatalf("count %d: index %d was visited %d times", count, index, times)
			}
		}

		peak := log.peak.Load()
		if peak > batchWorkers || (count > batchWorkers && peak < 2) {
			t.Fatalf("count %d: %d items were in flight at once, want between 2 and %d", count, peak, batchWorkers)
		}
	}
}

// An item the batch's deadline cut off is reported as such and not
// written: a batch that ran out of time must not go on writing.
func TestBatchPut_StopsAtItsDeadline(t *testing.T) {
	t.Parallel()

	_, hc := newTestNode(t)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()

	result := applyBatchPutItem(ctx, &nodeContext{hc: hc, nodeID: testNodeID}, batchPutItem{Key: "late", Value: "v"})
	if result.Stored || result.Code != codeInternal || result.Error == "" {
		t.Fatalf("an item past the deadline: %+v, want it refused with %s", result, codeInternal)
	}

	if _, found := hc.Get(t.Context(), "late"); found {
		t.Fatalf("an item past the batch's deadline was written anyway")
	}
}
