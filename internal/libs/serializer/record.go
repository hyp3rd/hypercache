package serializer

import (
	"encoding/binary"
	"fmt"
	"math"
	"time"

	"github.com/hyp3rd/ewrap"
	"github.com/hyp3rd/sectools/pkg/converters"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// A record is what a backend stores for one item. Its layout:
//
//	byte 0   format version
//	byte 1   value kind
//	header   expiration, size, access count, item version,
//	         last access, last update, origin
//	payload  the value, to the end of the record
//
// Header integers are variable-length, so a typical header is about twenty
// bytes. The key is not part of the record: the backend already has it as
// the name the record is stored under.
//
// The value kind is what lets a read return the Go type that was written.
// The value is an untyped any, and a general serializer cannot tell an int
// from a float64 or a []byte from a string once they are text. Byte slices,
// strings, booleans and the sized integer and float types are therefore
// written raw under their own kind and never reach the serializer; byte
// slices and strings cost no encoding at all. Every other value is the
// serializer's business and is tagged as such.

// recordVersion is the format version this package reads and writes. A
// record that starts with another byte is refused, not guessed at.
const recordVersion byte = 1

// recordPrefixLen is the length of the version and kind bytes.
const recordPrefixLen = 2

// recordHeaderCap is room for the largest header without the origin, plus
// the largest scalar payload, so one allocation holds most records.
const recordHeaderCap = 96

const (
	timeAbsent  byte = 0
	timePresent byte = 1

	float32Len = 4
	float64Len = 8
)

// The value kinds say how a record's payload encodes the value. The numbers
// are stored, so they are fixed: a kind is never renumbered or reused.
const (
	kindSerialized byte = 0
	kindBytes      byte = 1
	kindString     byte = 2
	kindBool       byte = 3
	kindInt        byte = 4
	kindInt8       byte = 5
	kindInt16      byte = 6
	kindInt32      byte = 7
	kindInt64      byte = 8
	kindUint       byte = 9
	kindUint8      byte = 10
	kindUint16     byte = 11
	kindUint32     byte = 12
	kindUint64     byte = 13
	kindFloat32    byte = 14
	kindFloat64    byte = 15
)

// ErrInvalidRecord reports bytes that are not a record this package can
// read: written by something else, by a newer format version, or damaged.
var ErrInvalidRecord = ewrap.New("invalid cache record")

// EncodeItem returns the record for item. A value that has a kind of its
// own is encoded here; anything else is passed to values.
func EncodeItem(item *cache.Item, values ISerializer) ([]byte, error) {
	if item.Expiration < 0 {
		return nil, sentinel.ErrInvalidExpiration
	}

	buf := make([]byte, 0, recordHeaderCap+len(item.Origin)+rawLen(item.Value))

	// The kind is known once the value has been appended; its byte is
	// reserved here and set at the end.
	buf = append(buf, recordVersion, kindSerialized)
	buf = binary.AppendVarint(buf, int64(item.Expiration))
	buf = binary.AppendVarint(buf, item.Size)
	buf = binary.AppendUvarint(buf, uint64(item.AccessCount))
	buf = binary.AppendUvarint(buf, item.Version)
	buf = appendTime(buf, item.LastAccess)
	buf = appendTime(buf, item.LastUpdated)
	buf = binary.AppendVarint(buf, int64(len(item.Origin)))
	buf = append(buf, item.Origin...)

	buf, kind, err := appendValue(buf, item.Value, values)
	if err != nil {
		return nil, err
	}

	buf[1] = kind

	return buf, nil
}

// DecodeItem rebuilds the item stored as record under key. The record is
// taken as a string so that a string value can share its memory instead of
// being copied.
func DecodeItem(key, record string, values ISerializer) (*cache.Item, error) {
	if len(record) < recordPrefixLen {
		return nil, ewrap.Wrap(ErrInvalidRecord, "record is too short")
	}

	if record[0] != recordVersion {
		return nil, ewrap.Wrapf(ErrInvalidRecord, "record format version %d is not supported", record[0])
	}

	reader := recordReader{rest: record[recordPrefixLen:]}

	expiration := reader.varint()
	size := reader.varint()
	accessCount := reader.uvarint()
	version := reader.uvarint()
	lastAccess := reader.time()
	lastUpdated := reader.time()
	origin := reader.take(reader.varint())

	if reader.failed || expiration < 0 {
		return nil, ewrap.Wrap(ErrInvalidRecord, "record header is malformed")
	}

	accesses, err := converters.ToUint32(accessCount)
	if err != nil {
		return nil, ewrap.Wrap(ErrInvalidRecord, "record access count is out of range")
	}

	value, err := decodeValue(record[1], reader.rest, values)
	if err != nil {
		return nil, err
	}

	return &cache.Item{
		Key:         key,
		Value:       value,
		LastAccess:  lastAccess,
		LastUpdated: lastUpdated,
		Size:        size,
		Expiration:  time.Duration(expiration),
		AccessCount: accesses,
		Version:     version,
		Origin:      origin,
	}, nil
}

// rawLen is the payload length of the values copied into a record as they
// are, and zero for the rest, whose encoded length is not known up front.
func rawLen(value any) int {
	switch typed := value.(type) {
	case []byte:
		return len(typed)
	case string:
		return len(typed)
	default:
		return 0
	}
}

func appendTime(buf []byte, moment time.Time) []byte {
	// The zero time has no Unix representation that survives the round
	// trip, and it is the common case for the last-update field.
	if moment.IsZero() {
		return append(buf, timeAbsent)
	}

	buf = append(buf, timePresent)
	buf = binary.AppendVarint(buf, moment.Unix())

	return binary.AppendVarint(buf, int64(moment.Nanosecond()))
}

// appendValue appends the payload for value and reports its kind.
func appendValue(buf []byte, value any, values ISerializer) ([]byte, byte, error) {
	switch typed := value.(type) {
	case []byte:
		return append(buf, typed...), kindBytes, nil
	case string:
		return append(buf, typed...), kindString, nil
	case bool:
		if typed {
			return append(buf, 1), kindBool, nil
		}

		return append(buf, 0), kindBool, nil
	}

	if out, kind, ok := appendNumber(buf, value); ok {
		return out, kind, nil
	}

	if values == nil {
		return nil, kindSerialized, ewrap.Wrapf(sentinel.ErrSerializerNotFound, "no serializer for a value of type %T", value)
	}

	payload, err := values.Marshal(value)
	if err != nil {
		return nil, kindSerialized, ewrap.Wrapf(err, "serializing a value of type %T", value)
	}

	return append(buf, payload...), kindSerialized, nil
}

// appendNumber appends value when it is one of the sized integer or float
// types, and reports whether it was. A named type such as time.Duration is
// not: restoring it would need its name, which a record does not carry.
func appendNumber(buf []byte, value any) ([]byte, byte, bool) {
	switch typed := value.(type) {
	case int:
		return binary.AppendVarint(buf, int64(typed)), kindInt, true
	case int8:
		return binary.AppendVarint(buf, int64(typed)), kindInt8, true
	case int16:
		return binary.AppendVarint(buf, int64(typed)), kindInt16, true
	case int32:
		return binary.AppendVarint(buf, int64(typed)), kindInt32, true
	case int64:
		return binary.AppendVarint(buf, typed), kindInt64, true
	case uint:
		return binary.AppendUvarint(buf, uint64(typed)), kindUint, true
	case uint8:
		return binary.AppendUvarint(buf, uint64(typed)), kindUint8, true
	case uint16:
		return binary.AppendUvarint(buf, uint64(typed)), kindUint16, true
	case uint32:
		return binary.AppendUvarint(buf, uint64(typed)), kindUint32, true
	case uint64:
		return binary.AppendUvarint(buf, typed), kindUint64, true
	case float32:
		return binary.BigEndian.AppendUint32(buf, math.Float32bits(typed)), kindFloat32, true
	case float64:
		return binary.BigEndian.AppendUint64(buf, math.Float64bits(typed)), kindFloat64, true
	default:
		return buf, kindSerialized, false
	}
}

// decodeValue rebuilds the value a payload of the given kind encodes.
func decodeValue(kind byte, payload string, values ISerializer) (any, error) {
	switch kind {
	case kindBytes:
		return []byte(payload), nil
	case kindString:
		return payload, nil
	case kindBool:
		return decodeBool(payload)
	case kindInt, kindInt8, kindInt16, kindInt32, kindInt64:
		return decodeSigned(kind, payload)
	case kindUint, kindUint8, kindUint16, kindUint32, kindUint64:
		return decodeUnsigned(kind, payload)
	case kindFloat32, kindFloat64:
		return decodeFloat(kind, payload)
	case kindSerialized:
		return decodeSerialized(payload, values)
	default:
		return nil, ewrap.Wrapf(ErrInvalidRecord, "value kind %d is not known", kind)
	}
}

func decodeBool(payload string) (any, error) {
	switch payload {
	case "\x00":
		return false, nil
	case "\x01":
		return true, nil
	default:
		return nil, ewrap.Wrap(ErrInvalidRecord, "boolean payload is malformed")
	}
}

// decodeSigned reads a signed integer payload back into the type named by
// kind. The range check matters for a record written by a process whose
// int is wider than this one's.
func decodeSigned(kind byte, payload string) (any, error) {
	reader := recordReader{rest: payload}

	number := reader.varint()
	if reader.failed || reader.rest != "" {
		return nil, ewrap.Wrap(ErrInvalidRecord, "integer payload is malformed")
	}

	var (
		value any
		err   error
	)

	switch kind {
	case kindInt:
		value, err = converters.ToInt(number)
	case kindInt8:
		value, err = converters.ToInt8(number)
	case kindInt16:
		value, err = converters.SafeInt16FromInt64(number)
	case kindInt32:
		value, err = converters.ToInt32(number)
	case kindInt64:
		value = number
	default:
		err = ErrInvalidRecord
	}

	if err != nil {
		return nil, ewrap.Wrap(ErrInvalidRecord, "integer payload does not fit its type")
	}

	return value, nil
}

// decodeUnsigned is decodeSigned for the unsigned integer kinds.
func decodeUnsigned(kind byte, payload string) (any, error) {
	reader := recordReader{rest: payload}

	number := reader.uvarint()
	if reader.failed || reader.rest != "" {
		return nil, ewrap.Wrap(ErrInvalidRecord, "unsigned integer payload is malformed")
	}

	var (
		value any
		err   error
	)

	switch kind {
	case kindUint:
		value, err = converters.ToUint(number)
	case kindUint8:
		value, err = converters.ToUint8(number)
	case kindUint16:
		value, err = toUint16(number)
	case kindUint32:
		value, err = converters.ToUint32(number)
	case kindUint64:
		value = number
	default:
		err = ErrInvalidRecord
	}

	if err != nil {
		return nil, ewrap.Wrap(ErrInvalidRecord, "unsigned integer payload does not fit its type")
	}

	return value, nil
}

func toUint16(number uint64) (uint16, error) {
	signed, err := converters.ToInt64(number)
	if err != nil {
		return 0, err
	}

	return converters.SafeUint16FromInt64(signed)
}

func decodeFloat(kind byte, payload string) (any, error) {
	switch {
	case kind == kindFloat32 && len(payload) == float32Len:
		return math.Float32frombits(binary.BigEndian.Uint32([]byte(payload))), nil
	case kind == kindFloat64 && len(payload) == float64Len:
		return math.Float64frombits(binary.BigEndian.Uint64([]byte(payload))), nil
	default:
		return nil, ewrap.Wrap(ErrInvalidRecord, "float payload has the wrong length")
	}
}

func decodeSerialized(payload string, values ISerializer) (any, error) {
	if values == nil {
		return nil, ewrap.Wrap(sentinel.ErrSerializerNotFound, "no serializer for the stored value")
	}

	var value any

	err := values.Unmarshal([]byte(payload), &value)
	if err != nil {
		// Both causes stay in the chain: the record is unreadable, and the
		// serializer says why.
		return nil, fmt.Errorf("%w: deserializing the stored value: %w", ErrInvalidRecord, err)
	}

	return value, nil
}

// recordReader consumes a record front to back. A read that cannot be
// satisfied sets failed and returns a zero value, so a caller reads every
// field in sequence and checks once.
type recordReader struct {
	rest   string
	failed bool
}

func (r *recordReader) byte() byte {
	if r.failed || r.rest == "" {
		r.failed = true

		return 0
	}

	first := r.rest[0]

	r.rest = r.rest[1:]

	return first
}

// varint reads a signed variable-length integer. It decodes from a copy of
// the next few bytes on the stack, which keeps the record itself a string.
func (r *recordReader) varint() int64 {
	var head [binary.MaxVarintLen64]byte

	value, size := binary.Varint(head[:copy(head[:], r.rest)])
	if !r.advance(size) {
		return 0
	}

	return value
}

func (r *recordReader) uvarint() uint64 {
	var head [binary.MaxVarintLen64]byte

	value, size := binary.Uvarint(head[:copy(head[:], r.rest)])
	if !r.advance(size) {
		return 0
	}

	return value
}

// advance consumes the size bytes a decoded integer occupied. A size of
// zero or less is how encoding/binary reports a truncated or oversized
// integer; the reader fails then.
func (r *recordReader) advance(size int) bool {
	if r.failed || size <= 0 {
		r.failed = true

		return false
	}

	r.rest = r.rest[size:]

	return true
}

func (r *recordReader) time() time.Time {
	switch r.byte() {
	case timeAbsent:
		return time.Time{}
	case timePresent:
		seconds := r.varint()
		nanos := r.varint()

		if r.failed || nanos < 0 || nanos >= int64(time.Second) {
			r.failed = true

			return time.Time{}
		}

		return time.Unix(seconds, nanos)

	default:
		r.failed = true

		return time.Time{}
	}
}

// take returns the next size bytes.
func (r *recordReader) take(size int64) string {
	if r.failed || size < 0 || size > int64(len(r.rest)) {
		r.failed = true

		return ""
	}

	taken := r.rest[:size]

	r.rest = r.rest[size:]

	return taken
}
