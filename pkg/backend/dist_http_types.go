package backend

import (
	"time"

	"github.com/goccy/go-json"
	"github.com/hyp3rd/ewrap"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// Wire DTOs shared by the dist HTTP transport (client) and server.
//
// An item travels as an explicit DTO rather than as the storage struct,
// so the wire carries exactly three things the receiver must not guess:
//
//   - the value's Go type, for the two types caches overwhelmingly hold
//     ([]byte and string). JSON alone turns []byte into a base64 string,
//     which is why a value used to change type from node to node.
//   - an absolute expiry instant, so every replica drops the item at the
//     same moment no matter how many hops it took to arrive.
//   - the (version, origin) stamp that orders it against other writes.

// Value type tags carried in wireItem.ValueType.
const (
	wireValueBytes  = "bytes"
	wireValueString = "string"
)

var (
	errWireMissingKey   = ewrap.New("dist wire: item has no key")
	errWireMissingValue = ewrap.New("dist wire: item has no value")
	errWireBadTTL       = ewrap.New("dist wire: negative expiration")
)

// wireItem is the outbound wire form of a cache item.
type wireItem struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
	// ValueType is "bytes" or "string" when the value has that Go type
	// on the sender; empty for any other type.
	ValueType string `json:"value_type,omitempty"`
	// Expiration is the TTL the item was written with, in milliseconds.
	// Zero means the item does not expire.
	Expiration int64 `json:"expiration_ms"`
	// ExpiresAt is the absolute expiry instant in Unix milliseconds.
	// Zero means the item does not expire.
	ExpiresAt int64  `json:"expires_at_ms,omitempty"`
	Version   uint64 `json:"version"`
	Origin    string `json:"origin"`
}

// wireItemIn is the inbound wire form. The value stays raw until its
// type tag is known. LegacyExpiration accepts the response shape of
// nodes running the previous protocol, which serialized the storage
// struct directly and therefore sent the TTL in nanoseconds under the
// name "Expiration".
type wireItemIn struct {
	Key              string          `json:"key"`
	Value            json.RawMessage `json:"value"`
	ValueType        string          `json:"value_type"`
	Expiration       int64           `json:"expiration_ms"`
	ExpiresAt        int64           `json:"expires_at_ms"`
	LegacyExpiration int64           `json:"expiration"`
	Version          uint64          `json:"version"`
	Origin           string          `json:"origin"`
}

type httpSetRequest struct {
	wireItem

	Replicate bool `json:"replicate"`
}

type httpSetRequestIn struct {
	wireItemIn

	Replicate bool `json:"replicate"`
}

type httpSetResponse struct {
	Error string `json:"error,omitempty"`
}

// httpTombstone is the write stamp of a delete.
type httpTombstone struct {
	Version uint64 `json:"version"`
	Origin  string `json:"origin"`
}

// httpGetResponse answers an internal read. Exactly one of three shapes
// is sent: a live item (Found), a tombstone (Tombstone set), or neither
// when the node holds nothing for the key.
type httpGetResponse struct {
	Found     bool           `json:"found"`
	Item      *wireItem      `json:"item,omitempty"`
	Tombstone *httpTombstone `json:"tombstone,omitempty"`
	Error     string         `json:"error,omitempty"`
}

type httpGetResponseIn struct {
	Found     bool           `json:"found"`
	Item      *wireItemIn    `json:"item"`
	Tombstone *httpTombstone `json:"tombstone"`
}

// toWireItem renders an item for the wire.
func toWireItem(item *cache.Item) wireItem {
	out := wireItem{
		Key:     item.Key,
		Value:   item.Value,
		Version: item.Version,
		Origin:  item.Origin,
	}

	switch item.Value.(type) {
	case []byte:
		out.ValueType = wireValueBytes
	case string:
		out.ValueType = wireValueString
	default:
		// Other types travel as plain JSON and are decoded generically.
	}

	if item.Expiration > 0 {
		// Round up so a sub-millisecond TTL does not become "no TTL".
		out.Expiration = max(item.Expiration.Milliseconds(), 1)

		if deadline := expiryDeadline(item); !deadline.IsZero() {
			out.ExpiresAt = deadline.UnixMilli()
		}
	}

	return out
}

// toItem rebuilds a cache item from its wire form. keepRaw selects how a
// value without a type tag is decoded: as raw JSON (the read path, which
// hands the bytes back untouched) or generically into Go values (the
// write path).
func (w *wireItemIn) toItem(now time.Time, keepRaw bool) (*cache.Item, error) {
	if w.Key == "" {
		return nil, errWireMissingKey
	}

	value, err := w.decodeValue(keepRaw)
	if err != nil {
		return nil, err
	}

	if value == nil {
		return nil, errWireMissingValue
	}

	item := &cache.Item{
		Key:         w.Key,
		Value:       value,
		Version:     w.Version,
		Origin:      w.Origin,
		LastUpdated: now,
		LastAccess:  now,
	}

	switch {
	case w.Expiration < 0 || w.LegacyExpiration < 0:
		return nil, errWireBadTTL
	case w.Expiration > 0:
		item.Expiration = time.Duration(w.Expiration) * time.Millisecond
	case w.LegacyExpiration > 0:
		item.Expiration = time.Duration(w.LegacyExpiration) // nanoseconds
	default:
		// No TTL.
	}

	if item.Expiration > 0 && w.ExpiresAt > 0 {
		// Anchor the TTL on the sender's write time so this replica
		// expires the item at the same instant as every other one.
		item.LastUpdated = time.UnixMilli(w.ExpiresAt).Add(-item.Expiration)
	}

	return item, nil
}

// decodeValue turns the raw wire value back into a Go value according
// to its type tag.
func (w *wireItemIn) decodeValue(keepRaw bool) (any, error) {
	if len(w.Value) == 0 {
		return nil, nil //nolint:nilnil // an absent value is reported by the caller as errWireMissingValue
	}

	switch w.ValueType {
	case wireValueBytes:
		var decoded []byte

		err := json.Unmarshal(w.Value, &decoded)
		if err != nil {
			return nil, ewrap.Wrap(err, "dist wire: decode bytes value")
		}

		if decoded == nil {
			decoded = []byte{}
		}

		return decoded, nil

	case wireValueString:
		var decoded string

		err := json.Unmarshal(w.Value, &decoded)
		if err != nil {
			return nil, ewrap.Wrap(err, "dist wire: decode string value")
		}

		return decoded, nil

	default:
		if keepRaw {
			return w.Value, nil
		}

		var decoded any

		err := json.Unmarshal(w.Value, &decoded)
		if err != nil {
			return nil, ewrap.Wrap(err, "dist wire: decode value")
		}

		return decoded, nil
	}
}

// errNotOwnerStatus is the HTTP status a node answers with when it
// refuses a write or delete for a key it does not own.
const errNotOwnerStatus = 409

// notOwnerOrNil maps the refusal status back to the sentinel so senders
// see the same error over HTTP as over the in-process transport.
func notOwnerOrNil(status int) error {
	if status == errNotOwnerStatus {
		return sentinel.ErrNotOwner
	}

	return nil
}
