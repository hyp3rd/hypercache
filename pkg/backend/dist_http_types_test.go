package backend

import (
	"errors"
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/goccy/go-json"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

// A write received from a peer is stored as it arrives, so the wire form
// is where a malformed one has to be refused: an item without a key or a
// value, or with a TTL that cannot be a duration.
func TestWireItem_RefusesWhatCannotBeStored(t *testing.T) {
	t.Parallel()

	value := json.RawMessage(`"v"`)

	cases := []struct {
		name string
		in   wireItemIn
		want error
	}{
		{name: "no key", in: wireItemIn{Value: value}, want: errWireMissingKey},
		{name: "no value", in: wireItemIn{Key: "k"}, want: errWireMissingValue},
		{name: "null value", in: wireItemIn{Key: "k", Value: json.RawMessage(`null`)}, want: errWireMissingValue},
		{name: "negative ttl", in: wireItemIn{Key: "k", Value: value, Expiration: -1}, want: errWireBadTTL},
		{name: "negative legacy ttl", in: wireItemIn{Key: "k", Value: value, LegacyExpiration: -1}, want: errWireBadTTL},
		{
			// One more millisecond than a time.Duration can hold: the
			// multiplication would wrap to a negative duration, and the
			// item would never expire.
			name: "ttl that overflows a duration",
			in:   wireItemIn{Key: "k", Value: value, Expiration: math.MaxInt64/int64(time.Millisecond) + 1},
			want: errWireBadTTL,
		},
		{name: "largest ttl", in: wireItemIn{Key: "k", Value: value, Expiration: math.MaxInt64}, want: errWireBadTTL},
		{
			name: "key over the limit",
			in:   wireItemIn{Key: strings.Repeat("k", MaxDistKeyBytes+1), Value: value},
			want: sentinel.ErrKeyTooLong,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			item, err := wireValues{}.toItem(&tc.in, time.Now(), false)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got item=%+v err=%v, want %v", item, err, tc.want)
			}
		})
	}
}

// The value comes back as the Go type it was sent as, for the two types
// a cache overwhelmingly holds, and the item expires at the instant the
// sender set — not a TTL later than its arrival.
func TestWireItem_RoundTripsTypeAndExpiry(t *testing.T) {
	t.Parallel()

	written := time.Now().Add(-40 * time.Second)

	cases := []struct {
		name  string
		value any
	}{
		{name: "bytes", value: []byte{0x00, 0xff, 'x'}},
		{name: "empty bytes", value: []byte{}},
		{name: "string", value: "plain text"},
		{name: "string that looks like base64", value: "aGVsbG8="},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			sent := &cache.Item{
				Key: "k", Value: tc.value, Version: 7, Origin: "sender",
				Expiration: time.Minute, LastUpdated: written,
			}

			got := throughTheWire(t, sent)

			requireSameValue(t, got.Value, tc.value)

			if got.Version != sent.Version || got.Origin != sent.Origin || got.Expiration != sent.Expiration {
				t.Fatalf("stamp or ttl changed: got version=%d origin=%q ttl=%v", got.Version, got.Origin, got.Expiration)
			}

			// 20 s of the minute are left on the sender; the receiver must
			// agree to within the wire's millisecond resolution.
			drift := got.LastUpdated.Sub(written)
			if drift < -time.Millisecond || drift > time.Millisecond {
				t.Fatalf("the receiver anchors the ttl %v away from the sender's write time", drift)
			}
		})
	}
}

// encodeForWire renders item the way the given node sends it.
func encodeForWire(t *testing.T, values wireValues, item *cache.Item) []byte {
	t.Helper()

	wire, err := values.toWireItem(item)
	if err != nil {
		t.Fatalf("toWireItem: %v", err)
	}

	encoded, err := json.Marshal(wire)
	if err != nil {
		t.Fatalf("encode: %v", err)
	}

	return encoded
}

// decodeFromWire reads what a node received into the wire form.
func decodeFromWire(t *testing.T, encoded []byte) *wireItemIn {
	t.Helper()

	var in wireItemIn

	err := json.Unmarshal(encoded, &in)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}

	return &in
}

// throughTheWire encodes item as a sender does and decodes it as a
// receiver does.
func throughTheWire(t *testing.T, item *cache.Item) *cache.Item {
	t.Helper()

	got, err := wireValues{}.toItem(decodeFromWire(t, encodeForWire(t, wireValues{}, item)), time.Now(), false)
	if err != nil {
		t.Fatalf("toItem: %v", err)
	}

	return got
}

func requireSameValue(t *testing.T, got, want any) {
	t.Helper()

	switch w := want.(type) {
	case []byte:
		g, isBytes := got.([]byte)
		if !isBytes || string(g) != string(w) {
			t.Fatalf("sent []byte %v, received %T %v", w, got, got)
		}

	case string:
		g, isString := got.(string)
		if !isString || g != w {
			t.Fatalf("sent string %q, received %T %v", w, got, got)
		}

	default:
		t.Fatalf("unexpected test value type %T", want)
	}
}

// sameScalar reports whether got is the value want with the same Go
// type. Floats are compared by their bits, so that negative zero is not
// zero; a NaN is the same as any other NaN, since the wire carries the
// fact and not the payload bits.
func sameScalar(got, want any) bool {
	switch w := want.(type) {
	case float64:
		g, ok := got.(float64)

		return ok && (math.Float64bits(g) == math.Float64bits(w) || (math.IsNaN(g) && math.IsNaN(w)))

	case float32:
		g, ok := got.(float32)

		return ok && (math.Float32bits(g) == math.Float32bits(w) || (math.IsNaN(float64(g)) && math.IsNaN(float64(w))))

	default:
		return reflect.TypeOf(got) == reflect.TypeOf(want) && reflect.DeepEqual(got, want)
	}
}

// A number is a number of some Go type, and a replica has to hold the
// one that was written: an int that arrives as a float64 fails the type
// assertion of the code that stored it, and an integer past 2^53 arrives
// as another number. Every scalar type keeps its type and its exact
// value over the wire, on the way to a replica and on the way back from
// a forwarded read, including the floats JSON has no notation for.
func TestWireItem_ScalarsKeepTheirGoTypeAndValue(t *testing.T) {
	t.Parallel()

	values := []any{
		true, false,
		int(-42), int8(math.MinInt8), int16(math.MaxInt16), int32(math.MinInt32),
		int64(math.MinInt64), int64(math.MaxInt64), int64(1<<53 + 1),
		uint(7), uint8(math.MaxUint8), uint16(math.MaxUint16), uint32(math.MaxUint32),
		uint64(math.MaxUint64), uint64(1<<53 + 1),
		float32(1.5), float32(math.MaxFloat32), float32(math.Inf(-1)),
		float64(math.Pi), float64(math.MaxFloat64), float64(math.SmallestNonzeroFloat64),
		math.NaN(), math.Inf(1), math.Inf(-1), math.Copysign(0, -1),
	}

	for _, value := range values {
		sent := &cache.Item{Key: "k", Value: value, Version: 1, Origin: "sender"}

		encoded := encodeForWire(t, wireValues{}, sent)

		for _, readPath := range []bool{false, true} {
			got, itemErr := wireValues{}.toItem(decodeFromWire(t, encoded), time.Now(), readPath)
			if itemErr != nil {
				t.Fatalf("%T %v: toItem: %v", value, value, itemErr)
			}

			if !sameScalar(got.Value, value) {
				t.Errorf("sent %T %v, received %T %v (read path: %v, wire: %s)", value, value, got.Value, got.Value, readPath, encoded)
			}
		}
	}
}

// A value type the receiver has a name for must match what was sent:
// a number tagged as one type and written as another is refused instead
// of being stored as something the sender did not write.
func TestWireItem_RefusesAScalarThatDoesNotFitItsType(t *testing.T) {
	t.Parallel()

	refused := map[string]string{
		"a fraction as an int":       `{"key":"k","value":1.5,"value_type":"int","version":1,"origin":"s"}`,
		"a number too large":         `{"key":"k","value":300,"value_type":"uint8","version":1,"origin":"s"}`,
		"a negative unsigned number": `{"key":"k","value":-1,"value_type":"uint64","version":1,"origin":"s"}`,
		"text as a float":            `{"key":"k","value":"three","value_type":"float64","version":1,"origin":"s"}`,
		"a number as a bool":         `{"key":"k","value":1,"value_type":"bool","version":1,"origin":"s"}`,
	}

	for name, body := range refused {
		var in wireItemIn

		err := json.Unmarshal([]byte(body), &in)
		if err != nil {
			t.Fatalf("%s: decode: %v", name, err)
		}

		item, err := wireValues{}.toItem(&in, time.Now(), false)
		if err == nil {
			t.Errorf("%s: stored as %T %v, want it refused", name, item.Value, item.Value)
		}
	}
}

// Every float and every 64-bit integer comes back bit for bit. The edge
// values are in the test above; this one sweeps the space between them
// with a fixed sequence, so a failure can be reproduced.
func TestWireItem_NumbersSurviveExactlyAcrossTheirRange(t *testing.T) {
	t.Parallel()

	const samples = 20_000

	// A fixed pseudo-random sequence of 64-bit patterns, each of which
	// is a possible float.
	state := uint64(0x9E3779B97F4A7C15)
	next := func() uint64 {
		state += 0x9E3779B97F4A7C15

		z := state

		z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
		z = (z ^ (z >> 27)) * 0x94D049BB133111EB

		return z ^ (z >> 31)
	}

	for range samples {
		bits := next()

		// The cut to 32 bits is the point: any pattern is a float32.
		low := uint32(bits & math.MaxUint32)

		for _, value := range []any{math.Float64frombits(bits), math.Float32frombits(low), bits, int64(bits >> 1)} {
			got := throughTheWire(t, &cache.Item{Key: "k", Value: value, Version: 1, Origin: "sender"})

			if !sameScalar(got.Value, value) {
				t.Fatalf("sent %T %v, received %T %v", value, value, got.Value, got.Value)
			}
		}
	}
}

// wireOrder is a struct an application sends between nodes.
type wireOrder struct {
	ID    int64    `json:"id"`
	Lines []string `json:"lines"`
}

// wireSender is the node the items of these tests come from.
const wireSender = "sender"

// refusingSerializer fails every call. A value that reaches it was not
// meant to.
type refusingSerializer struct{}

var errRefusingSerializer = errors.New("this value has a wire tag of its own")

func (refusingSerializer) Marshal(any) ([]byte, error) { return nil, errRefusingSerializer }

func (refusingSerializer) Unmarshal([]byte, any) error { return errRefusingSerializer }

// A node with a serializer sends a struct as the serializer's bytes, and
// a node with the same serializer restores the struct from them: when it
// stores a replicated write and when it hands back a read it forwarded.
func TestWireItem_SerializedValueKeepsItsType(t *testing.T) {
	t.Parallel()

	const largeID = int64(1)<<60 + 1

	values := wireValues{serializer: NewTypedJSONSerializer[wireOrder]()}
	sent := &cache.Item{Key: "k", Value: wireOrder{ID: largeID, Lines: []string{"a", "b"}}, Version: 1, Origin: wireSender}
	encoded := encodeForWire(t, values, sent)

	if tag := decodeFromWire(t, encoded).ValueType; tag != wireValueSerialized {
		t.Fatalf("a struct travels under the tag %q, want %q (wire: %s)", tag, wireValueSerialized, encoded)
	}

	for _, readPath := range []bool{false, true} {
		got, err := values.toItem(decodeFromWire(t, encoded), time.Now(), readPath)
		if err != nil {
			t.Fatalf("toItem (read path: %v): %v", readPath, err)
		}

		if !reflect.DeepEqual(got.Value, sent.Value) {
			t.Errorf("sent %T %v, received %T %v (read path: %v)", sent.Value, sent.Value, got.Value, got.Value, readPath)
		}
	}
}

// A node without a serializer does not store the bytes of one, and a
// node whose serializer cannot restore the value does not store what is
// left of it.
func TestWireItem_RefusesASerializedValueItCannotRestore(t *testing.T) {
	t.Parallel()

	sender := wireValues{serializer: NewTypedJSONSerializer[wireOrder]()}
	encoded := encodeForWire(t, sender, &cache.Item{Key: "k", Value: wireOrder{ID: 1}, Version: 1, Origin: wireSender})

	item, err := wireValues{}.toItem(decodeFromWire(t, encoded), time.Now(), false)
	if !errors.Is(err, errWireNoSerializer) || item != nil {
		t.Errorf("a node without a serializer: (%v, %v), want errWireNoSerializer", item, err)
	}

	item, err = wireValues{serializer: refusingSerializer{}}.toItem(decodeFromWire(t, encoded), time.Now(), false)
	if !errors.Is(err, errRefusingSerializer) || item != nil {
		t.Errorf("a node whose serializer fails: (%v, %v), want the serializer's error", item, err)
	}
}

// The values that have a wire tag of their own never reach the
// serializer, whose form of them could differ from node to node.
func TestWireItem_TaggedValuesBypassTheSerializer(t *testing.T) {
	t.Parallel()

	values := wireValues{serializer: refusingSerializer{}}

	for _, value := range []any{[]byte{0, 1}, "text", true, int64(-7), uint8(9), float32(1.5)} {
		sent := &cache.Item{Key: "k", Value: value, Version: 1, Origin: wireSender}

		got, err := values.toItem(decodeFromWire(t, encodeForWire(t, values, sent)), time.Now(), false)
		if err != nil {
			t.Fatalf("%T: %v", value, err)
		}

		if !reflect.DeepEqual(got.Value, value) {
			t.Errorf("sent %T %v, received %T %v", value, value, got.Value, got.Value)
		}
	}
}

// A value the serializer cannot encode fails the one write it belongs
// to, and is left out of a batch without taking the batch with it.
func TestWireItem_ValueThatCannotBeEncodedDoesNotSinkABatch(t *testing.T) {
	t.Parallel()

	values := wireValues{serializer: refusingSerializer{}}
	bad := &cache.Item{Key: "bad", Value: wireOrder{ID: 1}, Version: 1, Origin: wireSender}
	good := &cache.Item{Key: "good", Value: "text", Version: 1, Origin: wireSender}

	_, err := values.toWireItem(bad)
	if !errors.Is(err, errRefusingSerializer) {
		t.Errorf("toWireItem of a value the serializer refuses = %v, want its error", err)
	}

	batch := values.toWireItems([]*cache.Item{bad, nil, good})
	if len(batch) != 1 || batch[0].Key != "good" {
		t.Errorf("the batch holds %d items, want only the one that could be encoded", len(batch))
	}
}
