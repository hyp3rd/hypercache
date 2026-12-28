package client

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"
)

const (
	batchPutPath    = "/v1/cache/batch/put"
	batchGetPath    = "/v1/cache/batch/get"
	batchDeletePath = "/v1/cache/batch/delete"

	msgAllItemsDraining = "the node is draining: it refused every item of the batch"

	batchPutOpen  = `{"items":[`
	batchPutClose = `]}`
	// batchPutItemOverhead is room for what surrounds one item's key and
	// value: the field names, the punctuation, a TTL of any length, and
	// the escapes a key usually needs.
	batchPutItemOverhead = 96

	decimal = 10
)

// BatchSetItem is one entry in a BatchSet call. Each item carries its
// own TTL, with the same meaning as in Set: zero or less means the
// entry does not expire, and a positive TTL below one millisecond is
// rounded up to one.
type BatchSetItem struct {
	Key   string
	Value []byte
	TTL   time.Duration
}

// BatchGetResult is the per-key result of a BatchGet call. Found
// reports whether the key existed; Item carries the value and its
// metadata when it did and is nil otherwise.
type BatchGetResult struct {
	Key   string
	Found bool
	Item  *Item
}

// BatchPutResult is the per-key result of a BatchSet call. Stored
// reports whether the item was written; Bytes and Owners are set when
// it was.
//
// Err is nil for a stored item. For a refused one it holds the server's
// reason as a *StatusError: match it with errors.Is against the
// sentinels, or reach the code and message with errors.As.
type BatchPutResult struct {
	Key    string
	Stored bool
	Bytes  int
	Owners []string
	Err    error
}

// BatchDeleteResult is the per-key result of a BatchDelete call.
// Deleted is true for a key that is gone afterwards, whether or not it
// existed before. Err is nil for a deleted item and holds the server's
// reason, as a *StatusError, for one it could not delete.
type BatchDeleteResult struct {
	Key     string
	Deleted bool
	Owners  []string
	Err     error
}

// --- wire shapes ---

type batchGetRequest struct {
	Keys []string `json:"keys"`
}

type batchGetResultWire struct {
	Key           string   `json:"key"`
	Found         bool     `json:"found"`
	Value         string   `json:"value,omitempty"`
	ValueEncoding string   `json:"value_encoding,omitempty"`
	TTLMs         int64    `json:"ttl_ms,omitempty"`
	ExpiresAt     string   `json:"expires_at,omitempty"`
	Version       uint64   `json:"version,omitempty"`
	Origin        string   `json:"origin,omitempty"`
	LastUpdated   string   `json:"last_updated,omitempty"`
	Owners        []string `json:"owners,omitempty"`
}

type batchGetResponse struct {
	Results []batchGetResultWire `json:"results"`
	Node    string               `json:"node"`
}

type batchPutResultWire struct {
	Key    string   `json:"key"`
	Stored bool     `json:"stored"`
	Bytes  int      `json:"bytes,omitempty"`
	Owners []string `json:"owners,omitempty"`
	Error  string   `json:"error,omitempty"`
	Code   string   `json:"code,omitempty"`
}

type batchPutResponse struct {
	Results []batchPutResultWire `json:"results"`
	Node    string               `json:"node"`
}

type batchDeleteRequest struct {
	Keys []string `json:"keys"`
}

type batchDeleteResultWire struct {
	Key     string   `json:"key"`
	Deleted bool     `json:"deleted"`
	Owners  []string `json:"owners,omitempty"`
	Error   string   `json:"error,omitempty"`
	Code    string   `json:"code,omitempty"`
}

type batchDeleteResponse struct {
	Results []batchDeleteResultWire `json:"results"`
	Node    string                  `json:"node"`
}

// --- commands ---

// BatchSet stores several key/value pairs in one round trip.
//
// The returned slice mirrors items in order. An item the server refused
// carries its reason in Err while the call itself succeeds. The call
// fails when the request as a whole did, which includes a node that is
// draining: the batch then goes to another node, and only when every
// node refuses does the call return an error, matching ErrDraining.
//
// Empty input sends nothing and returns an empty slice.
func (c *Client) BatchSet(ctx context.Context, items []BatchSetItem) ([]BatchPutResult, error) {
	if len(items) == 0 {
		return []BatchPutResult{}, nil
	}

	encoded, err := encodeBatchPut(items)
	if err != nil {
		return nil, err
	}

	var out batchPutResponse

	_, err = c.do(ctx, &request{
		method:      http.MethodPost,
		path:        batchPutPath,
		body:        encoded,
		hasBody:     true,
		contentType: contentTypeJSON,
		idempotent:  true,
		inspect: func(answer []byte) error {
			out = batchPutResponse{}

			decodeErr := json.Unmarshal(answer, &out)
			if decodeErr != nil {
				return &terminalError{err: fmt.Errorf("decode batch set response: %w", decodeErr)}
			}

			return drainingBatch(len(out.Results), func(i int) string { return out.Results[i].Code })
		},
	})
	if err != nil {
		return nil, err
	}

	results := make([]BatchPutResult, 0, len(out.Results))
	for _, r := range out.Results {
		results = append(results, BatchPutResult{
			Key:    r.Key,
			Stored: r.Stored,
			Bytes:  r.Bytes,
			Owners: r.Owners,
			Err:    batchItemError(r.Stored, r.Code, r.Error),
		})
	}

	return results, nil
}

// BatchGet fetches several keys in one round trip. Every requested key
// gets a result; a key the cache does not hold has Found false and is
// not an error.
//
// Empty input sends nothing and returns an empty slice.
func (c *Client) BatchGet(ctx context.Context, keys []string) ([]BatchGetResult, error) {
	if len(keys) == 0 {
		return []BatchGetResult{}, nil
	}

	encoded, err := json.Marshal(batchGetRequest{Keys: keys})
	if err != nil {
		return nil, fmt.Errorf("marshal batch get: %w", err)
	}

	body, err := c.do(ctx, &request{
		method:      http.MethodPost,
		path:        batchGetPath,
		body:        encoded,
		hasBody:     true,
		contentType: contentTypeJSON,
		idempotent:  true,
	})
	if err != nil {
		return nil, err
	}

	var out batchGetResponse

	err = json.Unmarshal(body, &out)
	if err != nil {
		return nil, fmt.Errorf("decode batch get response: %w", err)
	}

	results := make([]BatchGetResult, 0, len(out.Results))
	for _, r := range out.Results {
		result := BatchGetResult{Key: r.Key, Found: r.Found}
		if r.Found {
			item, itemErr := itemFromBatchGet(r, out.Node)
			if itemErr != nil {
				return nil, fmt.Errorf("decode batch get item %q: %w", r.Key, itemErr)
			}

			result.Item = item
		}

		results = append(results, result)
	}

	return results, nil
}

// BatchDelete removes several keys in one round trip. A key that was
// not there is reported as deleted, as with Delete. Per-item failures
// and a draining node are handled as in BatchSet.
//
// Empty input sends nothing and returns an empty slice.
func (c *Client) BatchDelete(ctx context.Context, keys []string) ([]BatchDeleteResult, error) {
	if len(keys) == 0 {
		return []BatchDeleteResult{}, nil
	}

	encoded, err := json.Marshal(batchDeleteRequest{Keys: keys})
	if err != nil {
		return nil, fmt.Errorf("marshal batch delete: %w", err)
	}

	var out batchDeleteResponse

	_, err = c.do(ctx, &request{
		method:      http.MethodPost,
		path:        batchDeletePath,
		body:        encoded,
		hasBody:     true,
		contentType: contentTypeJSON,
		idempotent:  true,
		inspect: func(answer []byte) error {
			out = batchDeleteResponse{}

			decodeErr := json.Unmarshal(answer, &out)
			if decodeErr != nil {
				return &terminalError{err: fmt.Errorf("decode batch delete response: %w", decodeErr)}
			}

			return drainingBatch(len(out.Results), func(i int) string { return out.Results[i].Code })
		},
	})
	if err != nil {
		return nil, err
	}

	results := make([]BatchDeleteResult, 0, len(out.Results))
	for _, r := range out.Results {
		results = append(results, BatchDeleteResult{
			Key:     r.Key,
			Deleted: r.Deleted,
			Owners:  r.Owners,
			Err:     batchItemError(r.Deleted, r.Code, r.Error),
		})
	}

	return results, nil
}

// --- helpers ---

// encodeBatchPut renders the batch-put request body.
//
// It writes the JSON by hand into one buffer of the final size and
// encodes each value straight into it. Going through the wire structs
// would hold every value three times over on the way: as a base64
// string, inside the marshaler's growing buffer, and in the result.
func encodeBatchPut(items []BatchSetItem) ([]byte, error) {
	size := len(batchPutOpen) + len(batchPutClose)
	for _, it := range items {
		size += batchPutItemOverhead + len(it.Key) + base64.StdEncoding.EncodedLen(len(it.Value))
	}

	out := make([]byte, 0, size)

	out = append(out, batchPutOpen...)

	for i, it := range items {
		if i > 0 {
			out = append(out, ',')
		}

		out = append(out, `{"key":`...)

		var err error

		out, err = appendJSONString(out, it.Key)
		if err != nil {
			return nil, err
		}

		out = append(out, `,"value":"`...)
		out = base64.StdEncoding.AppendEncode(out, it.Value)
		out = append(out, `","value_encoding":"base64"`...)

		millis := ttlMillis(it.TTL)
		if millis > 0 {
			out = append(out, `,"ttl_ms":`...)
			out = strconv.AppendInt(out, millis, decimal)
		}

		out = append(out, '}')
	}

	return append(out, batchPutClose...), nil
}

// appendJSONString appends s to dst as a JSON string. A key is nearly
// always printable ASCII, which JSON takes as it is between quotes.
// Anything else goes through the JSON encoder, so that the escaping
// rules have one implementation.
func appendJSONString(dst []byte, s string) ([]byte, error) {
	if needsNoEscape(s) {
		dst = append(dst, '"')
		dst = append(dst, s...)

		return append(dst, '"'), nil
	}

	quoted, err := json.Marshal(s)
	if err != nil {
		return nil, fmt.Errorf("marshal batch set key: %w", err)
	}

	return append(dst, quoted...), nil
}

// needsNoEscape reports whether s is printable ASCII without the two
// characters JSON escapes inside a string.
func needsNoEscape(s string) bool {
	for i := range len(s) {
		c := s[i]
		if c < ' ' || c > '~' || c == '"' || c == '\\' {
			return false
		}
	}

	return true
}

// drainingBatch reports a batch answer in which the node refused every
// item as draining. Such a node took nothing, exactly as if it had
// answered 503 to the whole request, so the answer is turned into that
// failure and the batch goes to another node.
func drainingBatch(count int, code func(i int) string) error {
	if count == 0 {
		return nil
	}

	for i := range count {
		if code(i) != codeDraining {
			return nil
		}
	}

	return &StatusError{HTTPStatus: http.StatusServiceUnavailable, Code: codeDraining, Message: msgAllItemsDraining}
}

// batchItemError builds the error of one batch item from its code and
// message, or returns nil for an item that went through. The return
// type is error, not *StatusError, so that a successful item yields a
// nil error value and not a nil pointer wrapped in a non-nil one.
func batchItemError(success bool, code, message string) error {
	if success && code == "" {
		return nil
	}

	if code == "" && message == "" {
		return nil
	}

	// The batch wire carries a code and no status. The status the same
	// failure has on the single-key routes is filled in, so the error
	// reads like theirs; an unknown code keeps a zero status.
	var status int

	switch code {
	case codeBadRequest:
		status = http.StatusBadRequest
	case codeDraining, codeQuorumFailed, codeClusterTooSmall:
		status = http.StatusServiceUnavailable
	case codeInternal:
		status = http.StatusInternalServerError
	default:
		status = 0
	}

	return &StatusError{
		HTTPStatus: status,
		Code:       code,
		Message:    message,
	}
}

// itemFromBatchGet lifts a batch-get result into the public Item,
// decoding the value and filling in the node that answered.
func itemFromBatchGet(r batchGetResultWire, node string) (*Item, error) {
	value, err := decodeEnvelopeValue(itemEnvelope{
		Value:         r.Value,
		ValueEncoding: r.ValueEncoding,
	})
	if err != nil {
		return nil, err
	}

	return &Item{
		Key:         r.Key,
		Value:       value,
		TTLMs:       r.TTLMs,
		ExpiresAt:   r.ExpiresAt,
		Version:     r.Version,
		Origin:      r.Origin,
		LastUpdated: r.LastUpdated,
		Node:        node,
		Owners:      r.Owners,
	}, nil
}
