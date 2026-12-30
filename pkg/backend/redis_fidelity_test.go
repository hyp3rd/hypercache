package backend

import (
	"math"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/sentinel"
	cache "github.com/hyp3rd/hypercache/pkg/cache/v2"
)

type profile struct {
	Name string `json:"name"`
	Age  int    `json:"age"`
}

const (
	// aboveFloatPrecision does not fit the 53 bits a float64 holds
	// exactly.
	aboveFloatPrecision = int64(1)<<60 + 1

	profileName = "ann"
	profileAge  = 7
)

func sampleProfile() profile {
	return profile{Name: profileName, Age: profileAge}
}

// sameAsWritten are values of the types a backend restores exactly,
// whichever serializer is configured.
func sameAsWritten() map[string]any {
	return map[string]any{
		"bytes":               []byte("hello"),
		"bytes with zeros":    []byte{0, 1, 0, 255, '\r', '\n'},
		"empty bytes":         []byte{},
		"string":              "text",
		"empty string":        "",
		"string of JSON":      `{"left":"alone"}`,
		"string of digits":    "42",
		"bool true":           true,
		"bool false":          false,
		"int":                 42,
		"negative int":        -42,
		"int8":                int8(-8),
		"int16":               int16(-16),
		"int32":               int32(-32),
		"int64":               int64(-64),
		"int64 beyond 2^53":   aboveFloatPrecision,
		"uint":                uint(42),
		"uint8":               uint8(8),
		"uint16":              uint16(16),
		"uint32":              uint32(32),
		"uint64 at its limit": uint64(math.MaxUint64),
		"float32":             float32(1.5),
		"float64":             3.141592653589793,
		"float64 whole":       float64(7),
		"float64 NaN":         math.NaN(),
		"float64 infinity":    math.Inf(1),
	}
}

// valueCase is a value handed to a backend and what a read returns for it.
type valueCase struct {
	name string
	in   any
	want any
}

// throughJSON are values the default serializer encodes, and the generic
// shapes it returns for them.
func throughJSON() []valueCase {
	moment := time.Date(2026, time.December, 28, 17, 30, 15, 0, time.UTC)
	asMap := map[string]any{"name": profileName, "age": float64(profileAge)}

	return []valueCase{
		{name: "struct", in: sampleProfile(), want: asMap},
		{name: "pointer to struct", in: &profile{Name: profileName, Age: profileAge}, want: asMap},
		{name: "map", in: map[string]int{"a": 1}, want: map[string]any{"a": float64(1)}},
		{name: "slice of strings", in: []string{"a", "b"}, want: []any{"a", "b"}},
		{name: "slice of ints", in: []int{1, 2}, want: []any{float64(1), float64(2)}},
		{name: "named integer", in: 90 * time.Second, want: float64(90 * time.Second)},
		{name: "time", in: moment, want: "2026-12-28T17:30:15Z"},
		{name: "integer beyond 2^53 inside a map", in: map[string]int64{"n": aboveFloatPrecision}, want: map[string]any{
			"n": float64(aboveFloatPrecision),
		}},
	}
}

// allValueCases is the whole table: the types that come back as written,
// then the ones that go through the default serializer.
func allValueCases() []valueCase {
	cases := throughJSON()

	for name, value := range sameAsWritten() {
		cases = append(cases, valueCase{name: name, in: value, want: value})
	}

	return cases
}

// TestRedisBackends_ValueTypes is the table of what a value of each type
// comes back as, read alone and read through List, on every deployment.
func TestRedisBackends_ValueTypes(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			backend := target.start(t).open(t, redisSetup{})

			for _, tt := range allValueCases() {
				mustSet(t, backend, tt.name, tt.in, 0)
				assertValue(t, backend, tt.name, tt.want)
			}

			listed, err := backend.List(t.Context())
			must(t, err, "List")

			byKey := map[string]any{}
			for _, item := range listed {
				byKey[item.Key] = item.Value
			}

			for _, tt := range allValueCases() {
				if got := byKey[tt.name]; !sameTypeAndValue(got, tt.want) {
					t.Errorf("%s: List returned %T %v, want %T %v", tt.name, got, got, tt.want, tt.want)
				}
			}
		})
	}
}

// TestRedisBackends_AgreeOnEveryValue checks the two backends return the
// same item for the same write, value and metadata alike.
func TestRedisBackends_AgreeOnEveryValue(t *testing.T) {
	t.Parallel()

	single := startFakeRedis(t).open(t, redisSetup{})
	cluster := startFakeCluster(t).open(t, redisSetup{})
	written := time.Now()

	for _, tt := range allValueCases() {
		item := &cache.Item{
			Key: tt.name, Value: tt.in, Expiration: 90 * time.Second, Size: 12, AccessCount: 3, Version: 4,
			LastAccess: written, LastUpdated: written.Add(-time.Minute), Origin: "node-a",
		}

		must(t, single.Set(t.Context(), item), "Set on a single node")
		must(t, cluster.Set(t.Context(), item), "Set on a cluster")

		fromSingle, fromCluster := mustGet(t, single, tt.name), mustGet(t, cluster, tt.name)

		if !sameTypeAndValue(fromSingle.Value, fromCluster.Value) {
			t.Errorf("%s: single node returns %T %v, cluster %T %v",
				tt.name, fromSingle.Value, fromSingle.Value, fromCluster.Value, fromCluster.Value)
		}

		// The values were compared above, NaN included; what is left
		// to compare is everything else an item carries.
		fromSingle.Value, fromCluster.Value = nil, nil

		if !reflect.DeepEqual(fromSingle, fromCluster) {
			t.Errorf("%s: metadata differs: %+v and %+v", tt.name, fromSingle, fromCluster)
		}
	}
}

// TestRedisBackends_ItemFieldsRoundTrip checks an item comes back with
// every field it was stored with, not only its value.
func TestRedisBackends_ItemFieldsRoundTrip(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			backend := target.start(t).open(t, redisSetup{})
			// Written a minute ago and read a second ago: well within the
			// hour it lives for, which counts from the write.
			accessed := time.Now().Add(-time.Second)
			want := &cache.Item{
				Key: "k", Value: "v", Expiration: time.Hour, Size: 1234, AccessCount: 56, Version: 78,
				LastAccess: accessed, LastUpdated: accessed.Add(-time.Minute), Origin: "node-a",
			}

			must(t, backend.Set(t.Context(), want), "Set")

			got := mustGet(t, backend, "k")
			timesMatch := got.LastAccess.Equal(want.LastAccess) && got.LastUpdated.Equal(want.LastUpdated)

			// The times are compared as instants; the rest field by field.
			got.LastAccess, got.LastUpdated = want.LastAccess, want.LastUpdated

			if !timesMatch || !reflect.DeepEqual(got, want) {
				t.Errorf("read %+v, want %+v", got, want)
			}

			if got.Expired() {
				t.Error("an item read back within its expiration reports itself expired")
			}

			mustSet(t, backend, "bare", "v", 0)

			bare := mustGet(t, backend, "bare")
			if !bare.LastUpdated.IsZero() || bare.Origin != "" || bare.Version != 0 || bare.Expiration != 0 {
				t.Errorf("fields that were not set read as %+v", bare)
			}
		})
	}
}

// TestRedisBackends_TypedSerializerRestoresStructs checks a cache that
// declares its value type reads that type back, so a typed wrapper over
// the cache finds what it asserts.
func TestRedisBackends_TypedSerializerRestoresStructs(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			fx := target.start(t)
			values := fx.open(t, redisSetup{namespace: fx.namespace("values"), serializer: NewTypedJSONSerializer[profile]()})
			pointers := fx.open(t, redisSetup{namespace: fx.namespace("pointers"), serializer: NewTypedJSONSerializer[*profile]()})
			want := sampleProfile()

			mustSet(t, values, "k", want, 0)
			mustSet(t, pointers, "k", &want, 0)

			assertValue(t, values, "k", want)
			assertValue(t, pointers, "k", &want)

			// The types a backend encodes itself do not depend on the
			// serializer.
			mustSet(t, values, "count", 42, 0)
			assertValue(t, values, "count", 42)
		})
	}
}

// spySerializer records what a backend hands to its serializer.
type spySerializer struct {
	inner Serializer

	mu           sync.Mutex
	marshaled    []any
	destinations []any
}

func (s *spySerializer) Marshal(v any) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.marshaled = append(s.marshaled, v)

	return s.inner.Marshal(v)
}

func (s *spySerializer) Unmarshal(data []byte, v any) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.destinations = append(s.destinations, v)

	return s.inner.Unmarshal(data, v)
}

// assertUnused fails the test if the serializer was consulted at all.
func (s *spySerializer) assertUnused(t *testing.T) {
	t.Helper()

	if len(s.marshaled) != 0 || len(s.destinations) != 0 {
		t.Fatalf("the serializer was used for %d writes and %d reads of types the backend encodes itself",
			len(s.marshaled), len(s.destinations))
	}
}

// assertOneRoundTrip fails the test unless the serializer was given value
// once to encode, and once an untyped destination to decode into.
func (s *spySerializer) assertOneRoundTrip(t *testing.T, value any) {
	t.Helper()

	if len(s.marshaled) != 1 || s.marshaled[0] != value {
		t.Errorf("Marshal received %#v, want the value %#v", s.marshaled, value)
	}

	if len(s.destinations) != 1 {
		t.Fatalf("Unmarshal was called %d times, want once", len(s.destinations))
	}

	if _, untyped := s.destinations[0].(*any); !untyped {
		t.Errorf("Unmarshal received a %T to fill, want *any", s.destinations[0])
	}
}

// TestRedisBackends_SerializerContract checks what a custom serializer can
// rely on: it is given the value and nothing else, asked to fill a *any,
// and never consulted for the types the backend encodes itself.
func TestRedisBackends_SerializerContract(t *testing.T) {
	t.Parallel()

	for _, target := range redisTargets() {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()

			spy := &spySerializer{inner: NewJSONSerializer()}
			backend := target.start(t).open(t, redisSetup{serializer: spy})

			for name, value := range sameAsWritten() {
				mustSet(t, backend, name, value, 0)
				mustGet(t, backend, name)
			}

			spy.assertUnused(t)

			mustSet(t, backend, "composite", sampleProfile(), 0)
			mustGet(t, backend, "composite")

			spy.assertOneRoundTrip(t, sampleProfile())
		})
	}
}

// TestRedisSerializers_Selection checks the built-in serializers can be
// obtained by constructor and by name, that a backend built without one
// gets JSON, and that a name without a working serializer behind it is
// refused when it is selected.
func TestRedisSerializers_Selection(t *testing.T) {
	t.Parallel()

	const encoded = `{"name":"ann","age":7}`

	fx := startFakeRedis(t)

	built, isRedis := fx.build(t, redisSetup{namespace: fx.namespace("defaults")}).(*Redis)
	if !isRedis || built.Serializer == nil {
		t.Fatalf("a backend built without a serializer has none: %+v", built)
	}

	byName, err := NewSerializer("json")
	must(t, err, `NewSerializer("json")`)

	byDefault, err := NewSerializer("default")
	must(t, err, `NewSerializer("default")`)

	for name, values := range map[string]Serializer{
		"constructor": NewJSONSerializer(), "typed constructor": NewTypedJSONSerializer[profile](),
		"by name": byName, "by default name": byDefault, "backend default": built.Serializer,
	} {
		data, encodeErr := values.Marshal(sampleProfile())
		if encodeErr != nil || string(data) != encoded {
			t.Errorf("%s: encoded %q, %v; want %s", name, data, encodeErr, encoded)
		}
	}

	_, err = NewSerializer("msgpack")
	assertIs(t, err, sentinel.ErrSerializerNotFound, "NewSerializer of a name with no serializer")
}
