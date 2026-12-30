package client_test

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"time"
)

// stubMaxBatchItems is the server's limit on the items of one batch
// request. Like the server, a stub node refuses a larger batch as a whole.
const stubMaxBatchItems = 10_000

// stubBatchCall is one batch request a node received: its route and the
// keys it carried, in the order of the request.
type stubBatchCall struct {
	route string
	keys  []string
}

// Wire shapes of the batch routes, field for field as the server
// declares them.
type (
	stubBatchGetRequest struct {
		Keys []string `json:"keys"`
	}

	stubBatchGetResult struct {
		Key           string   `json:"key"`
		Found         bool     `json:"found"`
		Value         string   `json:"value,omitempty"`
		ValueEncoding string   `json:"value_encoding,omitempty"`
		Version       uint64   `json:"version,omitempty"`
		Origin        string   `json:"origin,omitempty"`
		Owners        []string `json:"owners,omitempty"`
	}

	stubBatchPutItem struct {
		Key           string `json:"key"`
		Value         string `json:"value"`
		ValueEncoding string `json:"value_encoding,omitempty"`
		TTLMs         int64  `json:"ttl_ms,omitempty"`
	}

	stubBatchPutRequest struct {
		Items []stubBatchPutItem `json:"items"`
	}

	stubBatchPutResult struct {
		Key    string   `json:"key"`
		Stored bool     `json:"stored"`
		Bytes  int      `json:"bytes,omitempty"`
		Owners []string `json:"owners,omitempty"`
		Error  string   `json:"error,omitempty"`
		Code   string   `json:"code,omitempty"`
	}

	stubBatchDeleteResult struct {
		Key     string   `json:"key"`
		Deleted bool     `json:"deleted"`
		Owners  []string `json:"owners,omitempty"`
		Error   string   `json:"error,omitempty"`
		Code    string   `json:"code,omitempty"`
	}
)

// serveBatch handles the three batch routes.
func (n *stubNode) serveBatch(w http.ResponseWriter, r *http.Request, path string) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeText(w, http.StatusMethodNotAllowed, "Method Not Allowed")

		return
	}

	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusInternalServerError, codeInternal, err.Error())

		return
	}

	inFlight := n.batchesInFlight.Add(1)
	defer n.batchesInFlight.Add(-1)

	for {
		peak := n.batchPeak.Load()
		if inFlight <= peak || n.batchPeak.CompareAndSwap(peak, inFlight) {
			break
		}
	}

	switch path {
	case routeBatchGet:
		n.serveBatchGet(w, body)
	case routeBatchPut:
		n.serveBatchPut(w, body)
	default:
		n.serveBatchDelete(w, body)
	}
}

// recordBatch notes a batch request this node received, whatever the
// node goes on to answer.
func (n *stubNode) recordBatch(route string, keys []string) {
	n.seenMu.Lock()
	defer n.seenMu.Unlock()

	n.batches = append(n.batches, stubBatchCall{route: route, keys: slices.Clone(keys)})
}

// refusesBatch answers a batch the node does not serve and reports that
// it did: one above the server's item limit, refused as a whole with 400,
// and one that carries the poisoned key, failed with 500.
func (n *stubNode) refusesBatch(w http.ResponseWriter, keys []string) bool {
	if len(keys) > stubMaxBatchItems {
		writeError(w, http.StatusBadRequest, codeBadRequest, "a batch holds at most "+strconv.Itoa(stubMaxBatchItems)+" items")

		return true
	}

	poisoned := n.poisonKey.Load()
	if poisoned != nil && slices.Contains(keys, *poisoned) && n.poisonLeft.Add(-1) >= 0 {
		writeError(w, http.StatusInternalServerError, codeInternal, "the batch carries a poisoned key")

		return true
	}

	return false
}

// batchCalls returns the keys of every batch request this node received
// on route, one slice per request, in the order the requests arrived.
func (n *stubNode) batchCalls(route string) [][]string {
	n.seenMu.Lock()
	defer n.seenMu.Unlock()

	var out [][]string

	for _, call := range n.batches {
		if call.route == route {
			out = append(out, call.keys)
		}
	}

	return out
}

// poison makes every node fail its next times batch requests that carry
// key.
func (sc *stubCluster) poison(key string, times int64) {
	for _, node := range sc.nodes {
		node.poisonLeft.Store(times)
		node.poisonKey.Store(&key)
	}
}

// answered returns the results a node writes: all of them, or all but
// the last when the node is set to answer short.
func answered[T any](n *stubNode, results []T) []T {
	if n.shortAnswers.Load() && len(results) > 0 {
		return results[:len(results)-1]
	}

	return results
}

func (n *stubNode) serveBatchGet(w http.ResponseWriter, body []byte) {
	var req stubBatchGetRequest

	err := json.Unmarshal(body, &req)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, "invalid JSON: "+err.Error())

		return
	}

	n.recordBatch(routeBatchGet, req.Keys)

	if n.refusesBatch(w, req.Keys) {
		return
	}

	results := make([]stubBatchGetResult, 0, len(req.Keys))

	for _, key := range req.Keys {
		entry, ok := n.cluster.entry(key)
		if !ok {
			results = append(results, stubBatchGetResult{Key: key})

			continue
		}

		results = append(results, stubBatchGetResult{
			Key:           key,
			Found:         true,
			Value:         base64.StdEncoding.EncodeToString(entry.value),
			ValueEncoding: "base64",
			Version:       entry.version,
			Origin:        n.id,
			Owners:        n.cluster.owners(key),
		})
	}

	writeJSON(w, http.StatusOK, map[string]any{jsonResults: answered(n, results), jsonNode: n.id})
}

func (n *stubNode) serveBatchPut(w http.ResponseWriter, body []byte) {
	var req stubBatchPutRequest

	err := json.Unmarshal(body, &req)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, "invalid JSON: "+err.Error())

		return
	}

	keys := make([]string, 0, len(req.Items))
	for _, item := range req.Items {
		keys = append(keys, item.Key)
	}

	n.recordBatch(routeBatchPut, keys)

	if n.draining.Load() && !n.perItemDraining.Load() {
		writeError(w, http.StatusServiceUnavailable, codeDraining, msgDraining)

		return
	}

	if n.refusesBatch(w, keys) {
		return
	}

	results := make([]stubBatchPutResult, 0, len(req.Items))
	for _, item := range req.Items {
		results = append(results, n.applyBatchPut(item))
	}

	writeJSON(w, http.StatusOK, map[string]any{jsonResults: answered(n, results), jsonNode: n.id})
}

// applyBatchPut stores one batch item, or reports why it could not.
func (n *stubNode) applyBatchPut(item stubBatchPutItem) stubBatchPutResult {
	if item.Key == "" {
		return stubBatchPutResult{Error: "missing key", Code: codeBadRequest}
	}

	value := []byte(item.Value)

	if item.ValueEncoding == "base64" {
		decoded, err := base64.StdEncoding.DecodeString(item.Value)
		if err != nil {
			return stubBatchPutResult{Key: item.Key, Error: "invalid base64 value: " + err.Error(), Code: codeBadRequest}
		}

		value = decoded
	}

	if n.draining.Load() {
		return stubBatchPutResult{Key: item.Key, Error: msgDraining, Code: codeDraining}
	}

	n.cluster.put(item.Key, value, time.Duration(item.TTLMs)*time.Millisecond)

	return stubBatchPutResult{Key: item.Key, Stored: true, Bytes: len(value), Owners: n.cluster.owners(item.Key)}
}

func (n *stubNode) serveBatchDelete(w http.ResponseWriter, body []byte) {
	var req stubBatchGetRequest

	err := json.Unmarshal(body, &req)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, "invalid JSON: "+err.Error())

		return
	}

	n.recordBatch(routeBatchDelete, req.Keys)

	if n.draining.Load() && !n.perItemDraining.Load() {
		writeError(w, http.StatusServiceUnavailable, codeDraining, msgDraining)

		return
	}

	if n.refusesBatch(w, req.Keys) {
		return
	}

	results := make([]stubBatchDeleteResult, 0, len(req.Keys))

	for _, key := range req.Keys {
		results = append(results, n.applyBatchDelete(key))
	}

	writeJSON(w, http.StatusOK, map[string]any{jsonResults: answered(n, results), jsonNode: n.id})
}

// applyBatchDelete removes one key, or reports why it could not.
func (n *stubNode) applyBatchDelete(key string) stubBatchDeleteResult {
	if key == "" {
		return stubBatchDeleteResult{Error: "missing key", Code: codeBadRequest}
	}

	owners := n.cluster.owners(key)

	if n.draining.Load() {
		return stubBatchDeleteResult{Key: key, Owners: owners, Error: msgDraining, Code: codeDraining}
	}

	n.cluster.remove(key)

	return stubBatchDeleteResult{Key: key, Deleted: true, Owners: owners}
}
