package client_test

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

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

	switch path {
	case routeBatchGet:
		n.serveBatchGet(w, body)
	case routeBatchPut:
		n.serveBatchPut(w, body)
	default:
		n.serveBatchDelete(w, body)
	}
}

func (n *stubNode) serveBatchGet(w http.ResponseWriter, body []byte) {
	var req stubBatchGetRequest

	err := json.Unmarshal(body, &req)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, "invalid JSON: "+err.Error())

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

	writeJSON(w, http.StatusOK, map[string]any{jsonResults: results, jsonNode: n.id})
}

func (n *stubNode) serveBatchPut(w http.ResponseWriter, body []byte) {
	var req stubBatchPutRequest

	err := json.Unmarshal(body, &req)
	if err != nil {
		writeError(w, http.StatusBadRequest, codeBadRequest, "invalid JSON: "+err.Error())

		return
	}

	if n.draining.Load() && !n.perItemDraining.Load() {
		writeError(w, http.StatusServiceUnavailable, codeDraining, msgDraining)

		return
	}

	results := make([]stubBatchPutResult, 0, len(req.Items))
	for _, item := range req.Items {
		results = append(results, n.applyBatchPut(item))
	}

	writeJSON(w, http.StatusOK, map[string]any{jsonResults: results, jsonNode: n.id})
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

	if n.draining.Load() && !n.perItemDraining.Load() {
		writeError(w, http.StatusServiceUnavailable, codeDraining, msgDraining)

		return
	}

	results := make([]stubBatchDeleteResult, 0, len(req.Keys))

	for _, key := range req.Keys {
		results = append(results, n.applyBatchDelete(key))
	}

	writeJSON(w, http.StatusOK, map[string]any{jsonResults: results, jsonNode: n.id})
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
