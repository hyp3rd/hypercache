package serializer

import (
	"bytes"
	"encoding/binary"
	"errors"
	"maps"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// roundTrip encodes item and decodes the result under the same key.
func roundTrip(t *testing.T, item *cache.Item, values ISerializer) *cache.Item {
	t.Helper()

	record, err := EncodeItem(item, values)
	if err != nil {
		t.Fatalf("EncodeItem: %v", err)
	}

	got, err := DecodeItem(item.Key, string(record), values)
	if err != nil {
		t.Fatalf("DecodeItem: %v", err)
	}

	return got
}

// floatBits replaces a float by its bit pattern, so that a NaN compares
// equal to a NaN of the same bits, which reflect.DeepEqual denies.
func floatBits(value any) any {
	switch typed := value.(type) {
	case float32:
		return math.Float32bits(typed)
	case float64:
		return math.Float64bits(typed)
	default:
		return value
	}
}

// sameValue reports whether two values have the same type and content.
func sameValue(a, b any) bool {
	return reflect.TypeOf(a) == reflect.TypeOf(b) && reflect.DeepEqual(floatBits(a), floatBits(b))
}

// exactValues are values whose Go type and content a record restores
// without help from a serializer.
func exactValues() map[string]any {
	return map[string]any{
		"bytes":            []byte("hello"),
		"bytes binary":     []byte{0x00, 0xff, 0x01, '\r', '\n', 0x00},
		"bytes empty":      []byte{},
		"string":           "text",
		"string empty":     "",
		"string unicode":   "café ☃ 😀",
		"string json-like": `{"not":"decoded"}`,
		"bool true":        true,
		"bool false":       false,
		"int":              42,
		"int negative":     -42,
		"int min":          math.MinInt,
		"int max":          math.MaxInt,
		"int8 min":         int8(math.MinInt8),
		"int8 max":         int8(math.MaxInt8),
		"int16 min":        int16(math.MinInt16),
		"int16 max":        int16(math.MaxInt16),
		"int32 min":        int32(math.MinInt32),
		"int32 max":        int32(math.MaxInt32),
		"int64 min":        int64(math.MinInt64),
		"int64 max":        int64(math.MaxInt64),
		"int64 above 2^53": bigInt,
		"uint":             uint(42),
		"uint max":         uint(math.MaxUint),
		"uint8 max":        uint8(math.MaxUint8),
		"uint16 max":       uint16(math.MaxUint16),
		"uint32 max":       uint32(math.MaxUint32),
		"uint64 max":       uint64(math.MaxUint64),
		"float32":          float32(3.25),
		"float32 max":      float32(math.MaxFloat32),
		"float64":          3.141592653589793,
		"float64 tiny":     math.SmallestNonzeroFloat64,
		"float64 -0":       math.Copysign(0, -1),
		"float64 +Inf":     math.Inf(1),
		"float64 -Inf":     math.Inf(-1),
		"float64 NaN":      math.NaN(),
	}
}

// TestRecord_RestoresExactTypes checks every value kind a record encodes
// itself comes back with the Go type and content it went in with, whatever
// serializer is configured: these values never reach it.
func TestRecord_RestoresExactTypes(t *testing.T) {
	t.Parallel()

	serializers := map[string]ISerializer{"json": NewJSON(), "typed json": NewTypedJSON[account](), "none": nil}

	for name, want := range exactValues() {
		for serName, values := range serializers {
			t.Run(name+"/"+serName, func(t *testing.T) {
				t.Parallel()

				got := roundTrip(t, &cache.Item{Key: "k", Value: want}, values)

				if !sameValue(got.Value, want) {
					t.Fatalf("got %T %#v, want %T %#v", got.Value, got.Value, want, want)
				}
			})
		}
	}
}

// TestRecord_DecodedBytesAreIndependent checks a decoded byte slice does
// not alias the record: the record is a string and must stay immutable.
func TestRecord_DecodedBytesAreIndependent(t *testing.T) {
	t.Parallel()

	record, err := EncodeItem(&cache.Item{Key: "k", Value: []byte("abc")}, nil)
	if err != nil {
		t.Fatalf("EncodeItem: %v", err)
	}

	stored := string(record)

	first, err := DecodeItem("k", stored, nil)
	if err != nil {
		t.Fatalf("DecodeItem: %v", err)
	}

	raw, ok := first.Value.([]byte)
	if !ok {
		t.Fatalf("decoded as %T", first.Value)
	}

	raw[0] = 'X'

	second, err := DecodeItem("k", stored, nil)
	if err != nil {
		t.Fatalf("DecodeItem: %v", err)
	}

	if !sameValue(second.Value, []byte("abc")) {
		t.Fatalf("mutating a decoded value changed the record: %q", second.Value)
	}
}

// TestRecord_RestoresMetadata checks every item field besides the value.
func TestRecord_RestoresMetadata(t *testing.T) {
	t.Parallel()

	accessed := time.Date(2026, time.December, 28, 17, 30, 15, 123456789, time.UTC)
	updated := time.Date(1969, time.July, 20, 20, 17, 40, 1, time.UTC)

	tests := map[string]*cache.Item{
		"typical": {Key: "k", Value: "v", Expiration: time.Hour, Size: 1, LastAccess: accessed},
		"everything set": {
			Key: "k", Value: "v", Expiration: 1500 * time.Millisecond, Size: math.MaxInt64, AccessCount: math.MaxUint32,
			Version: math.MaxUint64, LastAccess: accessed, LastUpdated: updated, Origin: "node-a",
		},
		"nothing set":            {Key: "k", Value: "v"},
		"negative size":          {Key: "k", Value: "v", Size: -1},
		"origin with odd bytes":  {Key: "k", Value: "v", Origin: "a\x00b\xff"},
		"key is not in the body": {Key: strings.Repeat("long-key-", 100), Value: "v"},
	}

	for name, want := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			got := roundTrip(t, want, nil)

			assertSameMetadata(t, got, want)
		})
	}
}

func assertSameMetadata(t *testing.T, got, want *cache.Item) {
	t.Helper()

	if got.Key != want.Key || got.Expiration != want.Expiration || got.Size != want.Size ||
		got.AccessCount != want.AccessCount || got.Version != want.Version || got.Origin != want.Origin {
		t.Errorf("got %+v, want %+v", got, want)
	}

	if !got.LastAccess.Equal(want.LastAccess) || got.LastAccess.IsZero() != want.LastAccess.IsZero() {
		t.Errorf("LastAccess = %v, want %v", got.LastAccess, want.LastAccess)
	}

	if !got.LastUpdated.Equal(want.LastUpdated) || got.LastUpdated.IsZero() != want.LastUpdated.IsZero() {
		t.Errorf("LastUpdated = %v, want %v", got.LastUpdated, want.LastUpdated)
	}
}

// TestRecord_KeyIsNotStored checks the record does not grow with the key,
// which the backend already holds as the name of the record.
func TestRecord_KeyIsNotStored(t *testing.T) {
	t.Parallel()

	short, err := EncodeItem(&cache.Item{Key: "k", Value: "v"}, nil)
	if err != nil {
		t.Fatalf("EncodeItem: %v", err)
	}

	long, err := EncodeItem(&cache.Item{Key: strings.Repeat("k", 1000), Value: "v"}, nil)
	if err != nil {
		t.Fatalf("EncodeItem: %v", err)
	}

	if len(short) != len(long) {
		t.Fatalf("record length depends on the key: %d and %d bytes", len(short), len(long))
	}
}

// TestRecord_OverheadIsSmall pins the cost of the header for the item a
// cache writes most: a value with a TTL, a size and a last-access time.
func TestRecord_OverheadIsSmall(t *testing.T) {
	t.Parallel()

	const maxOverhead = 32

	value := []byte("payload")

	record, err := EncodeItem(&cache.Item{Key: "k", Value: value, Expiration: 24 * time.Hour, Size: 7, LastAccess: time.Now()}, nil)
	if err != nil {
		t.Fatalf("EncodeItem: %v", err)
	}

	if overhead := len(record) - len(value); overhead > maxOverhead {
		t.Fatalf("header is %d bytes, want at most %d", overhead, maxOverhead)
	}
}

// TestRecord_OtherValuesGoThroughTheSerializer checks values without a
// kind of their own are the serializer's to encode and to restore.
func TestRecord_OtherValuesGoThroughTheSerializer(t *testing.T) {
	t.Parallel()

	t.Run("json returns generic shapes", func(t *testing.T) {
		t.Parallel()

		got := roundTrip(t, &cache.Item{Key: "k", Value: account{Name: sampleName, Balance: 7}}, NewJSON())

		want := map[string]any{"name": sampleName, "balance": float64(7), "tags": nil, "timeout": float64(0)}
		if !reflect.DeepEqual(got.Value, want) {
			t.Fatalf("got %T %#v, want %#v", got.Value, got.Value, want)
		}
	})

	t.Run("typed json returns the declared type", func(t *testing.T) {
		t.Parallel()

		got := roundTrip(t, &cache.Item{Key: "k", Value: sampleAccount()}, NewTypedJSON[account]())

		if !reflect.DeepEqual(got.Value, sampleAccount()) {
			t.Fatalf("got %T %#v, want %#v", got.Value, got.Value, sampleAccount())
		}
	})

	t.Run("a named integer is not a plain integer", func(t *testing.T) {
		t.Parallel()

		got := roundTrip(t, &cache.Item{Key: "k", Value: 90 * time.Second}, NewJSON())

		if !sameValue(got.Value, float64(90*time.Second)) {
			t.Fatalf("got %T %#v, want the serializer's float64", got.Value, got.Value)
		}

		typed := roundTrip(t, &cache.Item{Key: "k", Value: 90 * time.Second}, NewTypedJSON[time.Duration]())

		if !sameValue(typed.Value, 90*time.Second) {
			t.Fatalf("got %T %#v, want time.Duration", typed.Value, typed.Value)
		}
	})
}

// TestRecord_ReportsSerializerFailures checks a value the serializer
// rejects, or a missing serializer, is an error and not a broken record.
func TestRecord_ReportsSerializerFailures(t *testing.T) {
	t.Parallel()

	_, err := EncodeItem(&cache.Item{Key: "k", Value: make(chan int)}, NewJSON())
	if err == nil {
		t.Error("EncodeItem of a value the serializer rejects reported no error")
	}

	_, err = EncodeItem(&cache.Item{Key: "k", Value: account{}}, nil)
	if !errors.Is(err, sentinel.ErrSerializerNotFound) {
		t.Errorf("EncodeItem without a serializer: %v", err)
	}

	record, err := EncodeItem(&cache.Item{Key: "k", Value: account{}}, NewJSON())
	if err != nil {
		t.Fatalf("EncodeItem: %v", err)
	}

	_, err = DecodeItem("k", string(record), nil)
	if !errors.Is(err, sentinel.ErrSerializerNotFound) {
		t.Errorf("DecodeItem without a serializer: %v", err)
	}

	_, err = DecodeItem("k", string(record[:len(record)-1]), NewJSON())
	if err == nil {
		t.Error("DecodeItem of a truncated serialized value reported no error")
	}

	_, err = EncodeItem(&cache.Item{Key: "k", Value: "v", Expiration: -time.Second}, nil)
	if !errors.Is(err, sentinel.ErrInvalidExpiration) {
		t.Errorf("EncodeItem with a negative expiration: %v", err)
	}
}

// header builds the bytes that precede the payload of a record with no
// metadata set, so a test can attach a payload of its choosing.
func header(kind byte) []byte {
	return []byte{recordVersion, kind, 0, 0, 0, 0, timeAbsent, timeAbsent, 0}
}

// join concatenates the parts of a hand-built record.
func join(parts ...[]byte) string {
	return string(slices.Concat(parts...))
}

func varint(value int64) []byte { return binary.AppendVarint(nil, value) }

func uvarint(value uint64) []byte { return binary.AppendUvarint(nil, value) }

// malformedHeaders are records whose header cannot be read.
func malformedHeaders() map[string]string {
	var (
		start    = []byte{recordVersion, kindString}
		numbers  = []byte{0, 0, 0, 0} // expiration, size, access count, item version
		noTimes  = []byte{timeAbsent, timeAbsent}
		oneTime  = []byte{timeAbsent}
		noOrigin = []byte{0}
		tooLong  = bytes.Repeat([]byte{0xff}, binary.MaxVarintLen64+1)
		second   = varint(int64(time.Second))
	)

	return map[string]string{
		"empty":                      "",
		"version only":               string([]byte{recordVersion}),
		"unknown version":            join([]byte{recordVersion + 1}, header(kindString)[1:]),
		"a JSON document":            `{"Key":"k","Value":"v"}`,
		"unknown kind":               join(header(200)),
		"header cut short":           string(header(kindString)[:4]),
		"negative expiration":        join(start, varint(-1), numbers[1:], noTimes, noOrigin),
		"oversized integer":          join(start, tooLong),
		"access count beyond uint32": join(start, numbers[:2], uvarint(math.MaxUint32+1), numbers[:1], noTimes, noOrigin),
		"unknown time marker":        join(start, numbers, []byte{2}, oneTime, noOrigin),
		"nanoseconds out of range":   join(start, numbers, []byte{timePresent}, varint(1), second, oneTime, noOrigin),
		"negative nanoseconds":       join(start, numbers, []byte{timePresent}, varint(1), varint(-1), oneTime, noOrigin),
		"origin longer than record":  join(start, numbers, noTimes, varint(5), []byte("abc")),
		"negative origin length":     join(start, numbers, noTimes, varint(-1)),
	}
}

// malformedValues are records with a sound header and a payload that does
// not fit the kind it is filed under.
func malformedValues() map[string]string {
	return map[string]string{
		"bool without payload":        join(header(kindBool)),
		"bool with a third state":     join(header(kindBool), []byte{2}),
		"bool with two bytes":         join(header(kindBool), []byte{1, 1}),
		"int without payload":         join(header(kindInt)),
		"int with trailing bytes":     join(header(kindInt), varint(1), []byte{0}),
		"int8 out of range":           join(header(kindInt8), varint(math.MaxInt8+1)),
		"int16 out of range":          join(header(kindInt16), varint(math.MinInt16-1)),
		"int32 out of range":          join(header(kindInt32), varint(math.MaxInt32+1)),
		"uint without payload":        join(header(kindUint)),
		"uint with trailing bytes":    join(header(kindUint), uvarint(1), []byte{0}),
		"uint8 out of range":          join(header(kindUint8), uvarint(math.MaxUint8+1)),
		"uint16 out of range":         join(header(kindUint16), uvarint(math.MaxUint16+1)),
		"uint16 far out of range":     join(header(kindUint16), uvarint(math.MaxUint64)),
		"uint32 out of range":         join(header(kindUint32), uvarint(math.MaxUint32+1)),
		"float32 with 8 bytes":        join(header(kindFloat32), make([]byte, float64Len)),
		"float64 with 4 bytes":        join(header(kindFloat64), make([]byte, float32Len)),
		"float64 without payload":     join(header(kindFloat64)),
		"serialized value not JSON":   join(header(kindSerialized), []byte("{")),
		"serialized value is missing": join(header(kindSerialized)),
	}
}

// TestRecord_RejectsMalformedInput checks damaged or foreign bytes are
// refused with ErrInvalidRecord instead of being decoded into something.
func TestRecord_RejectsMalformedInput(t *testing.T) {
	t.Parallel()

	tests := malformedHeaders()
	maps.Copy(tests, malformedValues())

	for name, record := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			item, err := DecodeItem("k", record, NewJSON())
			if err == nil {
				t.Fatalf("decoded %q into %+v", record, item)
			}

			if item != nil {
				t.Errorf("returned an item alongside the error: %+v", item)
			}

			if !errors.Is(err, ErrInvalidRecord) {
				t.Errorf("error %v is not ErrInvalidRecord", err)
			}
		})
	}
}

// TestRecord_EveryHeaderPrefixIsRejected cuts a valid record at each byte
// of its header: none of the pieces may decode.
func TestRecord_EveryHeaderPrefixIsRejected(t *testing.T) {
	t.Parallel()

	item := &cache.Item{
		Key: "k", Value: "", Expiration: time.Hour, Size: 300, AccessCount: 70000, Version: 1 << 40,
		LastAccess: time.Now(), LastUpdated: time.Now(), Origin: "node-a",
	}

	record, err := EncodeItem(item, nil)
	if err != nil {
		t.Fatalf("EncodeItem: %v", err)
	}

	// The value is the empty string, so the whole record is header.
	for cut := range record {
		_, err = DecodeItem("k", string(record[:cut]), nil)
		if !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("record cut at byte %d of %d: error %v, want ErrInvalidRecord", cut, len(record), err)
		}
	}

	_, err = DecodeItem("k", string(record), nil)
	if err != nil {
		t.Fatalf("the uncut record does not decode: %v", err)
	}
}

// FuzzDecodeItem feeds arbitrary bytes to the decoder. Whatever a backend
// reads from a shared store must not crash the process, and anything that
// does decode must encode back to a record that decodes the same.
func FuzzDecodeItem(f *testing.F) {
	for _, value := range exactValues() {
		record, err := EncodeItem(&cache.Item{Key: "k", Value: value, Expiration: time.Minute, LastAccess: time.Now()}, nil)
		if err != nil {
			f.Fatalf("EncodeItem: %v", err)
		}

		f.Add(string(record))
	}

	composite, err := EncodeItem(&cache.Item{Key: "k", Value: sampleAccount(), Origin: "node-a"}, NewJSON())
	if err != nil {
		f.Fatalf("EncodeItem: %v", err)
	}

	f.Add(string(composite))
	f.Add(`{"Key":"k","Value":"v"}`)

	values := NewJSON()

	f.Fuzz(func(t *testing.T, record string) {
		item, err := DecodeItem("k", record, values)
		if err != nil {
			return
		}

		again, err := EncodeItem(item, values)
		if err != nil {
			t.Fatalf("a decoded item does not encode: %v", err)
		}

		back, err := DecodeItem("k", string(again), values)
		if err != nil {
			t.Fatalf("a re-encoded item does not decode: %v", err)
		}

		assertSameMetadata(t, back, item)

		if !sameValue(back.Value, item.Value) {
			t.Fatalf("value changed on re-encoding: %T %#v, then %T %#v", item.Value, item.Value, back.Value, back.Value)
		}
	})
}
