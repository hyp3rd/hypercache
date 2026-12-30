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

// MaxBatchItems is the number of items the server takes in one batch
// request; it refuses a larger one as a whole. The batch commands take
// any number of items and send them in requests of at most this many.
//
// The number is the server's. A test next to the server keeps the two
// from drifting apart.
const MaxBatchItems = 10_000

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
//
// Err is nil when the cluster answered for the key. It is set when the
// request that carried the key failed while others of the same batch
// were answered, which BatchGet reports as ErrPartialBatch; it then
// holds the failure of that request. With Err set, Found is false and
// says nothing about the key: the cache was not heard on it.
type BatchGetResult struct {
	Key   string
	Found bool
	Item  *Item
	Err   error
}

// BatchPutResult is the per-key result of a BatchSet call. Stored
// reports whether the item was written; Bytes and Owners are set when
// it was.
//
// Err is nil for a stored item. For one the server refused it holds the
// server's reason as a *StatusError: match it with errors.Is against the
// sentinels, or reach the code and message with errors.As. For an item
// whose request failed while others of the same batch were answered,
// which BatchSet reports as ErrPartialBatch, it holds the failure of
// that request; such an item may or may not have been written.
type BatchPutResult struct {
	Key    string
	Stored bool
	Bytes  int
	Owners []string
	Err    error
}

// BatchDeleteResult is the per-key result of a BatchDelete call.
// Deleted is true for a key that is gone afterwards, whether or not it
// existed before. Err is nil for a deleted item. It holds the server's
// reason, as a *StatusError, for one the server could not delete, and
// the failure of the request for an item whose request failed while
// others of the same batch were answered, which BatchDelete reports as
// ErrPartialBatch; such an item may or may not have been deleted.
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

// BatchSet stores several key/value pairs.
//
// A client that knows the ring (see WithTopologyRefresh) groups the
// items by the node that owns their key and sends each group to its
// owner, the groups side by side, so that no node has to pass an item on
// to another. Without the ring the batch is one group, sent to one node.
// A request carries at most MaxBatchItems items: a group with more goes
// out as several requests, one after the other, all asking the same node
// first. Each request moves on to other endpoints and is retried like
// any other call.
//
// The items of one group keep their order, so a batch that writes a key
// more than once leaves it with the value named last.
//
// The returned slice mirrors items: one result per item, in the same
// order. The error says how much of the batch was answered:
//
//   - A nil error: all of it. An item the server refused carries the
//     reason in its Err while the call itself succeeds.
//   - An error matching ErrPartialBatch: some requests were answered and
//     some failed. The results are returned with it. The items of a
//     request that failed carry its failure in their Err, and the other
//     items are as the server answered them. The error also wraps the
//     failure of the request that carried the earliest such item, for
//     errors.Is and errors.As.
//   - Any other error: none of it, and the results are nil. That is the
//     case when every node is draining: a request a draining node
//     refuses goes to another node, and fails only when all of them
//     refuse, with an error matching ErrDraining.
//
// Empty input sends nothing and returns an empty slice.
func (c *Client) BatchSet(ctx context.Context, items []BatchSetItem) ([]BatchPutResult, error) {
	if len(items) == 0 {
		return []BatchPutResult{}, nil
	}

	route := c.routeBatch(len(items), func(i int) string { return items[i].Key })
	if route.whole() {
		return sendBatchSet(ctx, c, route.preferred, items)
	}

	return runBatch(ctx, c, items, route, batchCommand[BatchSetItem, BatchPutResult]{
		send:   sendBatchSet,
		failed: func(item *BatchSetItem, err error) BatchPutResult { return BatchPutResult{Key: item.Key, Err: err} },
	})
}

// BatchGet fetches several keys. Every requested key gets a result; a
// key the cache does not hold has Found false and is not an error.
//
// The keys are grouped by owner, sent and answered as the items of a
// BatchSet are: the results mirror keys, an error matching
// ErrPartialBatch comes with results in which the keys of a request that
// failed have their Err set, and any other error comes with nil results.
//
// Empty input sends nothing and returns an empty slice.
func (c *Client) BatchGet(ctx context.Context, keys []string) ([]BatchGetResult, error) {
	if len(keys) == 0 {
		return []BatchGetResult{}, nil
	}

	route := c.routeBatch(len(keys), func(i int) string { return keys[i] })
	if route.whole() {
		return sendBatchGet(ctx, c, route.preferred, keys)
	}

	return runBatch(ctx, c, keys, route, batchCommand[string, BatchGetResult]{
		send:   sendBatchGet,
		failed: func(key *string, err error) BatchGetResult { return BatchGetResult{Key: *key, Err: err} },
	})
}

// BatchDelete removes several keys. A key that was not there is
// reported as deleted, as with Delete.
//
// The keys are grouped by owner, sent and answered as the items of a
// BatchSet are, draining nodes included: the results mirror keys, an
// item the server could not delete carries the reason in its Err while
// the call succeeds, an error matching ErrPartialBatch comes with
// results in which the keys of a request that failed carry its failure,
// and any other error comes with nil results.
//
// Empty input sends nothing and returns an empty slice.
func (c *Client) BatchDelete(ctx context.Context, keys []string) ([]BatchDeleteResult, error) {
	if len(keys) == 0 {
		return []BatchDeleteResult{}, nil
	}

	route := c.routeBatch(len(keys), func(i int) string { return keys[i] })
	if route.whole() {
		return sendBatchDelete(ctx, c, route.preferred, keys)
	}

	return runBatch(ctx, c, keys, route, batchCommand[string, BatchDeleteResult]{
		send:   sendBatchDelete,
		failed: func(key *string, err error) BatchDeleteResult { return BatchDeleteResult{Key: *key, Err: err} },
	})
}

// --- one request each ---

// sendBatchSet stores items with one request, which goes to preferred
// first when it is set, and returns one result for each item, in order.
func sendBatchSet(ctx context.Context, c *Client, preferred *endpoint, items []BatchSetItem) ([]BatchPutResult, error) {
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
		preferred:   preferred,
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

	err = matchBatchAnswer(len(out.Results), len(items))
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

// sendBatchGet fetches keys with one request, which goes to preferred
// first when it is set, and returns one result for each key, in order.
func sendBatchGet(ctx context.Context, c *Client, preferred *endpoint, keys []string) ([]BatchGetResult, error) {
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
		preferred:   preferred,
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

	err = matchBatchAnswer(len(out.Results), len(keys))
	if err != nil {
		return nil, err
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

// sendBatchDelete removes keys with one request, which goes to preferred
// first when it is set, and returns one result for each key, in order.
func sendBatchDelete(ctx context.Context, c *Client, preferred *endpoint, keys []string) ([]BatchDeleteResult, error) {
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
		preferred:   preferred,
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

	err = matchBatchAnswer(len(out.Results), len(keys))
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
