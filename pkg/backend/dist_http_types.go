package backend

import (
	"encoding/binary"
	"math"
	"strconv"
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
//   - the value's Go type, for []byte, string and every scalar: bool,
//     the integers and the floats. JSON alone turns []byte into a base64
//     string and every number into a float64, which is why a value used
//     to change type, and a large integer its value, from node to node.
//     Structs, maps and slices carry no tag and arrive as generic JSON,
//     unless the nodes were given a serializer: they then travel as its
//     bytes and arrive as what it restores (see wireValues).
//   - an absolute expiry instant, so every replica drops the item at the
//     same moment no matter how many hops it took to arrive.
//   - the (version, origin) stamp that orders it against other writes.

// Value type tags carried in wireItem.ValueType. Apart from "bytes" they
// are the names of the Go types they stand for.
const (
	wireValueBytes   = "bytes"
	wireValueString  = "string"
	wireValueBool    = "bool"
	wireValueInt     = "int"
	wireValueInt8    = "int8"
	wireValueInt16   = "int16"
	wireValueInt32   = "int32"
	wireValueInt64   = "int64"
	wireValueUint    = "uint"
	wireValueUint8   = "uint8"
	wireValueUint16  = "uint16"
	wireValueUint32  = "uint32"
	wireValueUint64  = "uint64"
	wireValueFloat32 = "float32"
	wireValueFloat64 = "float64"
	// wireValueSerialized marks a value that travels as the bytes a
	// Serializer made of it. Only a node that was given one sends it.
	wireValueSerialized = "serialized"
)

// The floats JSON has no notation for travel as these strings.
const (
	wireFloatNaN    = "NaN"
	wireFloatPosInf = "+Inf"
	wireFloatNegInf = "-Inf"
)

// maxWireTTLMillis is the longest TTL, in the wire's milliseconds, that
// still fits a time.Duration.
const maxWireTTLMillis = math.MaxInt64 / int64(time.Millisecond)

var (
	errWireMissingKey   = ewrap.New("dist wire: item has no key")
	errWireMissingValue = ewrap.New("dist wire: item has no value")
	errWireBadTTL       = ewrap.New("dist wire: expiration out of range")
	errWireBadFloat     = ewrap.New("dist wire: value is not a float")
	errWireNoSerializer = ewrap.New("dist wire: value needs a serializer and this node has none")
)

// wireValues is how one node writes and reads the values that have no
// type tag of their own: everything but []byte, string and the scalars.
//
// Without a serializer such a value travels as plain JSON, and arrives as
// the shapes JSON has. With one it travels as the serializer's bytes and
// arrives as whatever the serializer restores, which is how a struct or a
// map keeps its Go type from node to node. The zero value has none.
type wireValues struct {
	serializer Serializer
}

// wireItem is the outbound wire form of a cache item.
type wireItem struct {
	Key   string `json:"key"`
	Value any    `json:"value"`
	// ValueType names the Go type of the value on the sender when it is
	// []byte, string or a scalar; empty for any other type.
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

// toWireItem renders an item for the wire. It fails only when the
// serializer cannot encode the value.
func (v wireValues) toWireItem(item *cache.Item) (wireItem, error) {
	out := wireItem{
		Key:     item.Key,
		Value:   item.Value,
		Version: item.Version,
		Origin:  item.Origin,
	}

	out.ValueType, out.Value = wireValueOf(item.Value)

	if out.ValueType == "" && v.serializer != nil {
		encoded, err := v.serializer.Marshal(item.Value)
		if err != nil {
			return wireItem{}, ewrap.Wrapf(err, "dist wire: serialize the value of %q", item.Key)
		}

		out.ValueType, out.Value = wireValueSerialized, encoded
	}

	if item.Expiration > 0 {
		// Round up so a sub-millisecond TTL does not become "no TTL".
		out.Expiration = max(item.Expiration.Milliseconds(), 1)

		if deadline := expiryDeadline(item); !deadline.IsZero() {
			out.ExpiresAt = deadline.UnixMilli()
		}
	}

	return out, nil
}

// toItem rebuilds a cache item from its wire form. keepRaw selects how a
// value without a type tag is decoded: as raw JSON (the read path, which
// hands the bytes back untouched) or generically into Go values (the
// write path).
func (v wireValues) toItem(w *wireItemIn, now time.Time, keepRaw bool) (*cache.Item, error) {
	if w.Key == "" {
		return nil, errWireMissingKey
	}

	if len(w.Key) > MaxDistKeyBytes {
		return nil, sentinel.ErrKeyTooLong
	}

	value, err := v.decodeValue(w, keepRaw)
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
	case w.Expiration < 0 || w.LegacyExpiration < 0 || w.Expiration > maxWireTTLMillis:
		// Past the bound the conversion below would wrap to a negative
		// duration, and the item would never expire.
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
func (v wireValues) decodeValue(w *wireItemIn, keepRaw bool) (any, error) {
	if len(w.Value) == 0 {
		return nil, nil //nolint:nilnil // an absent value is reported by the caller as errWireMissingValue
	}

	switch w.ValueType {
	case wireValueSerialized:
		return v.restore(w.Value)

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
		if scalar, known, err := decodeWireScalar(w.ValueType, w.Value); known {
			return scalar, err
		}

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

// restore turns the bytes a serializer made of a value back into that
// value. A node without a serializer refuses them: stored as they came,
// they would be a value nobody wrote.
func (v wireValues) restore(raw json.RawMessage) (any, error) {
	if v.serializer == nil {
		return nil, errWireNoSerializer
	}

	var encoded []byte

	err := json.Unmarshal(raw, &encoded)
	if err != nil {
		return nil, ewrap.Wrap(err, "dist wire: decode serialized value")
	}

	var value any

	err = v.serializer.Unmarshal(encoded, &value)
	if err != nil {
		return nil, ewrap.Wrap(err, "dist wire: restore serialized value")
	}

	return value, nil
}

// wireValueOf returns the type tag for value and the form it travels in.
// That form is the value itself, except for the floats JSON cannot
// write. A value of a type without a tag travels as plain JSON.
func wireValueOf(value any) (string, any) {
	switch typed := value.(type) {
	case []byte:
		return wireValueBytes, value
	case string:
		return wireValueString, value
	case bool:
		return wireValueBool, value
	case float32:
		return wireValueFloat32, wireFloat(float64(typed), value)
	case float64:
		return wireValueFloat64, wireFloat(typed, value)
	default:
		return wireIntegerTag(value), value
	}
}

// wireIntegerTag returns the type tag of an integer value, or the empty
// string for a value of any other type.
func wireIntegerTag(value any) string {
	switch value.(type) {
	case int:
		return wireValueInt
	case int8:
		return wireValueInt8
	case int16:
		return wireValueInt16
	case int32:
		return wireValueInt32
	case int64:
		return wireValueInt64
	case uint:
		return wireValueUint
	case uint8:
		return wireValueUint8
	case uint16:
		return wireValueUint16
	case uint32:
		return wireValueUint32
	case uint64:
		return wireValueUint64
	default:
		return ""
	}
}

// wireFloat returns the form a float travels in: the number itself, or
// a name for the three values JSON has no notation for.
func wireFloat(f float64, value any) any {
	switch {
	case math.IsNaN(f):
		return wireFloatNaN
	case math.IsInf(f, 1):
		return wireFloatPosInf
	case math.IsInf(f, -1):
		return wireFloatNegInf
	default:
		return value
	}
}

// decodeWireScalar decodes raw as the scalar type tag names. known is
// false when tag is not a scalar's; the value is then decoded some other
// way. A value that does not fit its type is an error: storing it as
// something else would hand readers a value nobody wrote.
func decodeWireScalar(tag string, raw json.RawMessage) (any, bool, error) {
	switch tag {
	case wireValueBool:
		return decodeWireAs[bool](raw)
	case wireValueFloat32:
		decoded, err := decodeWireFloat(raw, float32Bits)

		return float32(decoded), true, err

	case wireValueFloat64:
		decoded, err := decodeWireFloat(raw, float64Bits)

		return decoded, true, err

	case wireValueInt:
		return decodeWireAs[int](raw)
	case wireValueInt8:
		return decodeWireAs[int8](raw)
	case wireValueInt16:
		return decodeWireAs[int16](raw)
	case wireValueInt32:
		return decodeWireAs[int32](raw)
	case wireValueInt64:
		return decodeWireAs[int64](raw)
	default:
		return decodeWireUnsigned(tag, raw)
	}
}

// decodeWireUnsigned is decodeWireScalar for the unsigned integers.
func decodeWireUnsigned(tag string, raw json.RawMessage) (any, bool, error) {
	switch tag {
	case wireValueUint:
		return decodeWireAs[uint](raw)
	case wireValueUint8:
		return decodeWireAs[uint8](raw)
	case wireValueUint16:
		return decodeWireAs[uint16](raw)
	case wireValueUint32:
		return decodeWireAs[uint32](raw)
	case wireValueUint64:
		return decodeWireAs[uint64](raw)
	default:
		return nil, false, nil
	}
}

// decodeWireAs decodes raw into a T, refusing what a T cannot hold.
func decodeWireAs[T any](raw json.RawMessage) (any, bool, error) {
	var decoded T

	err := json.Unmarshal(raw, &decoded)
	if err != nil {
		return nil, true, ewrap.Wrapf(err, "dist wire: decode %T value", decoded)
	}

	return decoded, true, nil
}

// Sizes of the two float types, as strconv counts them.
const (
	float32Bits = 32
	float64Bits = 64
)

// decodeWireFloat decodes a float of the given size: a JSON number, or
// one of the three names for the values JSON cannot write.
//
// The number is parsed at its own size. A float32 written in the
// shortest form that identifies it, parsed as a float64 and then
// narrowed, is rounded twice and can come back as the float32 next to
// it; the JSON decoder also refuses the largest float32 as out of range.
func decodeWireFloat(raw json.RawMessage, bitSize int) (float64, error) {
	if len(raw) > 0 && raw[0] == '"' {
		switch string(raw) {
		case `"` + wireFloatNaN + `"`:
			return math.NaN(), nil
		case `"` + wireFloatPosInf + `"`:
			return math.Inf(1), nil
		case `"` + wireFloatNegInf + `"`:
			return math.Inf(-1), nil
		default:
			return 0, errWireBadFloat
		}
	}

	decoded, err := strconv.ParseFloat(string(raw), bitSize)
	if err != nil {
		return 0, ewrap.Wrap(err, "dist wire: decode float value")
	}

	return decoded, nil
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

// httpPingResponse is the body of the peer-liveness route: who answered.
type httpPingResponse struct {
	ID string `json:"id"`
}

// httpKeyDigest is a KeyDigest on the wire. The field names are short
// because a reconciliation lists one per key.
type httpKeyDigest struct {
	Key     string `json:"k"`
	Version uint64 `json:"v"`
	Origin  string `json:"o,omitempty"`
	Deleted bool   `json:"d,omitempty"`
}

// httpSyncRequest is a SyncRequest on the wire.
type httpSyncRequest struct {
	Op      string          `json:"op"`
	From    string          `json:"from"`
	Leaves  int             `json:"leaves,omitempty"`
	Want    []uint64        `json:"want,omitempty"`
	Keys    []string        `json:"keys,omitempty"`
	Items   []wireItem      `json:"items,omitempty"`
	Deletes []httpKeyDigest `json:"deletes,omitempty"`
	Evict   []httpKeyDigest `json:"evict,omitempty"`
	Cleared uint64          `json:"cleared,omitempty"`
}

// httpSyncRequestIn is the inbound form of httpSyncRequest: item values
// stay raw until their type tag is read.
type httpSyncRequestIn struct {
	Op      string          `json:"op"`
	From    string          `json:"from"`
	Leaves  int             `json:"leaves"`
	Want    []uint64        `json:"want"`
	Keys    []string        `json:"keys"`
	Items   []wireItemIn    `json:"items"`
	Deletes []httpKeyDigest `json:"deletes"`
	Evict   []httpKeyDigest `json:"evict"`
	Cleared uint64          `json:"cleared"`
}

// httpSyncResponse is a SyncResponse on the wire. The tree's leaves
// travel as raw bytes, eight per leaf, which JSON carries as base64: a
// third of the size of the same numbers written out.
type httpSyncResponse struct {
	HasTree bool            `json:"has_tree,omitempty"`
	Leaves  []byte          `json:"leaves,omitempty"`
	Root    uint64          `json:"root,omitempty"`
	Entries int             `json:"entries,omitempty"`
	Digests []httpKeyDigest `json:"digests,omitempty"`
	Items   []wireItem      `json:"items,omitempty"`
	Applied int             `json:"applied,omitempty"`
	Refused int             `json:"refused,omitempty"`
	Cleared uint64          `json:"cleared,omitempty"`
	Clock   uint64          `json:"clock,omitempty"`
}

// httpSyncResponseIn is the inbound form of httpSyncResponse.
type httpSyncResponseIn struct {
	HasTree bool            `json:"has_tree"`
	Leaves  []byte          `json:"leaves"`
	Root    uint64          `json:"root"`
	Entries int             `json:"entries"`
	Digests []httpKeyDigest `json:"digests"`
	Items   []wireItemIn    `json:"items"`
	Applied int             `json:"applied"`
	Refused int             `json:"refused"`
	Cleared uint64          `json:"cleared"`
	Clock   uint64          `json:"clock"`
}

var errWireBadLeaves = ewrap.New("dist wire: tree leaves are not a whole number of 8-byte words")

func toWireDigests(digests []KeyDigest) []httpKeyDigest {
	if len(digests) == 0 {
		return nil
	}

	out := make([]httpKeyDigest, len(digests))
	for i, d := range digests {
		out[i] = httpKeyDigest(d)
	}

	return out
}

func fromWireDigests(digests []httpKeyDigest) []KeyDigest {
	if len(digests) == 0 {
		return nil
	}

	out := make([]KeyDigest, len(digests))
	for i, d := range digests {
		out[i] = KeyDigest(d)
	}

	return out
}

// toWireItems renders the items of a sync payload. An item the serializer
// cannot encode is left out rather than failing the whole batch, as an
// item that does not decode is on the other side.
func (v wireValues) toWireItems(items []*cache.Item) []wireItem {
	if len(items) == 0 {
		return nil
	}

	out := make([]wireItem, 0, len(items))

	for _, item := range items {
		if item == nil {
			continue
		}

		wire, err := v.toWireItem(item)
		if err == nil {
			out = append(out, wire)
		}
	}

	return out
}

// fromWireItems rebuilds the items of a sync payload. An item that does
// not decode is skipped rather than failing the whole batch: the next
// round asks for it again.
func (v wireValues) fromWireItems(items []wireItemIn, now time.Time) []*cache.Item {
	if len(items) == 0 {
		return nil
	}

	out := make([]*cache.Item, 0, len(items))

	for i := range items {
		item, err := v.toItem(&items[i], now, false)
		if err == nil {
			out = append(out, item)
		}
	}

	return out
}

// toWireSyncRequest renders a SyncRequest for the wire.
func (v wireValues) toWireSyncRequest(req *SyncRequest) httpSyncRequest {
	return httpSyncRequest{
		Op:      string(req.Op),
		From:    req.From,
		Leaves:  req.Leaves,
		Want:    req.Want,
		Keys:    req.Keys,
		Items:   v.toWireItems(req.Items),
		Deletes: toWireDigests(req.Deletes),
		Evict:   toWireDigests(req.Evict),
		Cleared: req.ClearedUpTo,
	}
}

// toSyncRequest rebuilds a SyncRequest from its wire form.
func (v wireValues) toSyncRequest(in *httpSyncRequestIn, now time.Time) *SyncRequest {
	return &SyncRequest{
		Op:      SyncOp(in.Op),
		From:    in.From,
		Leaves:  in.Leaves,
		Want:    in.Want,
		Keys:    in.Keys,
		Items:   v.fromWireItems(in.Items, now),
		Deletes: fromWireDigests(in.Deletes),
		Evict:   fromWireDigests(in.Evict),

		ClearedUpTo: in.Cleared,
	}
}

// toWireSyncResponse renders a SyncResponse for the wire.
func (v wireValues) toWireSyncResponse(resp *SyncResponse) httpSyncResponse {
	out := httpSyncResponse{
		Digests: toWireDigests(resp.Digests),
		Items:   v.toWireItems(resp.Items),
		Applied: resp.Applied,
		Refused: resp.Refused,
		Cleared: resp.ClearedUpTo,
		Clock:   resp.Clock,
	}

	if resp.Tree != nil {
		out.HasTree = true
		out.Root = resp.Tree.Root
		out.Entries = resp.Tree.Entries
		out.Leaves = make([]byte, 0, len(resp.Tree.Leaves)*uint64Bytes)

		for _, leaf := range resp.Tree.Leaves {
			out.Leaves = binary.LittleEndian.AppendUint64(out.Leaves, leaf)
		}
	}

	return out
}

// toSyncResponse rebuilds a SyncResponse from its wire form.
func (v wireValues) toSyncResponse(in *httpSyncResponseIn, now time.Time) (*SyncResponse, error) {
	resp := &SyncResponse{
		Digests: fromWireDigests(in.Digests),
		Items:   v.fromWireItems(in.Items, now),
		Applied: in.Applied,
		Refused: in.Refused,

		ClearedUpTo: in.Cleared,
		Clock:       in.Clock,
	}

	if !in.HasTree {
		return resp, nil
	}

	if len(in.Leaves)%uint64Bytes != 0 {
		return nil, errWireBadLeaves
	}

	tree := &MerkleTree{Root: in.Root, Entries: in.Entries, Leaves: make([]uint64, 0, len(in.Leaves)/uint64Bytes)}

	for at := 0; at < len(in.Leaves); at += uint64Bytes {
		tree.Leaves = append(tree.Leaves, binary.LittleEndian.Uint64(in.Leaves[at:at+uint64Bytes]))
	}

	resp.Tree = tree

	return resp, nil
}
