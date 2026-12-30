package serializer

import (
	"errors"
	"reflect"
	"testing"
	"time"
)

const (
	accountName  = "account"
	countersName = "counters"
)

type counters map[string]int64

// namedSerializer builds the serializer most tests of this file use.
func namedSerializer(t *testing.T) ISerializer {
	t.Helper()

	ser, err := NewNamedTypesJSON(
		TypeNamed[account](accountName),
		TypeNamed[*account]("account-pointer"),
		TypeNamed[counters](countersName),
		TypeNamed[[]time.Duration]("timeouts"),
		TypeNamed[int64]("big"),
	)
	if err != nil {
		t.Fatalf("NewNamedTypesJSON: %v", err)
	}

	return ser
}

// namedRoundTrip encodes value and decodes it into an untyped destination, the
// only kind a backend has to offer.
func namedRoundTrip(t *testing.T, ser ISerializer, value any) any {
	t.Helper()

	data, err := ser.Marshal(value)
	if err != nil {
		t.Fatalf("Marshal of %T: %v", value, err)
	}

	var got any

	err = ser.Unmarshal(data, &got)
	if err != nil {
		t.Fatalf("Unmarshal of %T: %v", value, err)
	}

	return got
}

// TestNamedTypes_ValuesComeBackAsTheirType checks every named type is
// restored as itself, several of them side by side: what a cache that
// holds more than one type needs and a single-type serializer cannot give.
func TestNamedTypes_ValuesComeBackAsTheirType(t *testing.T) {
	t.Parallel()

	ser := namedSerializer(t)
	pointed := sampleAccount()

	values := []any{
		sampleAccount(),
		&pointed,
		counters{"a": bigInt, "b": -1},
		[]time.Duration{time.Second, 90 * time.Minute},
		bigInt,
	}

	for _, want := range values {
		got := namedRoundTrip(t, ser, want)

		if reflect.TypeOf(got) != reflect.TypeOf(want) {
			t.Errorf("a %T came back as %T", want, got)

			continue
		}

		if !reflect.DeepEqual(got, want) {
			t.Errorf("%T came back as %#v, want %#v", want, got, want)
		}
	}
}

// TestNamedTypes_OtherTypesArePlainJSON checks a value of a type that was
// not named is written as plain JSON, readable by anything, and comes back
// in the generic shapes.
func TestNamedTypes_OtherTypesArePlainJSON(t *testing.T) {
	t.Parallel()

	ser := namedSerializer(t)

	type unnamed struct {
		Label string `json:"label"`
	}

	data, err := ser.Marshal(unnamed{Label: "x"})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	if string(data) != `{"label":"x"}` {
		t.Errorf("a value of an unnamed type was written as %q, want plain JSON", data)
	}

	got := namedRoundTrip(t, ser, unnamed{Label: "x"})

	shape, ok := got.(map[string]any)
	if !ok || shape["label"] != "x" {
		t.Errorf("a value of an unnamed type came back as %#v, want the generic shape", got)
	}
}

// TestNamedTypes_TypedDestinationIsFilled checks a caller that knows the
// type and passes a pointer to it gets the value there.
func TestNamedTypes_TypedDestinationIsFilled(t *testing.T) {
	t.Parallel()

	ser := namedSerializer(t)

	data, err := ser.Marshal(sampleAccount())
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var got account

	err = ser.Unmarshal(data, &got)
	if err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	if !reflect.DeepEqual(got, sampleAccount()) {
		t.Errorf("typed destination holds %#v", got)
	}
}

// TestNamedTypes_UnknownNameIsAnError checks a value written under a name
// this serializer was not given is refused. Decoding it into the generic
// shapes instead would quietly turn it into another type, which is the
// defect naming the types is there to prevent.
func TestNamedTypes_UnknownNameIsAnError(t *testing.T) {
	t.Parallel()

	writer, err := NewNamedTypesJSON(TypeNamed[account](accountName), TypeNamed[counters](countersName))
	if err != nil {
		t.Fatalf("NewNamedTypesJSON: %v", err)
	}

	reader, err := NewNamedTypesJSON(TypeNamed[account](accountName))
	if err != nil {
		t.Fatalf("NewNamedTypesJSON: %v", err)
	}

	data, err := writer.Marshal(counters{"a": 1})
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var got any

	err = reader.Unmarshal(data, &got)
	if !errors.Is(err, ErrUnknownTypeName) || got != nil {
		t.Errorf("Unmarshal of an unknown name = (%#v, %v), want ErrUnknownTypeName", got, err)
	}
}

// TestNamedTypes_DamagedHeaderIsAnError checks bytes that start like a
// named value and are cut short are reported, not read past.
func TestNamedTypes_DamagedHeaderIsAnError(t *testing.T) {
	t.Parallel()

	ser := namedSerializer(t)

	data, err := ser.Marshal(sampleAccount())
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	for cut := 1; cut < len(accountName)+2; cut++ {
		var got any

		err = ser.Unmarshal(data[:cut], &got)
		if !errors.Is(err, ErrInvalidRecord) {
			t.Errorf("Unmarshal of the first %d bytes = %v, want ErrInvalidRecord", cut, err)
		}
	}
}

// TestNamedTypes_RejectsAmbiguousSets checks a set of names that cannot
// be told apart, or cannot be written, is refused when the serializer is
// built and not on the first value.
func TestNamedTypes_RejectsAmbiguousSets(t *testing.T) {
	t.Parallel()

	long := make([]byte, maxTypeName+1)
	for i := range long {
		long[i] = 'n'
	}

	sets := map[string][]NamedType{
		"an empty name":               {TypeNamed[account]("")},
		"a name used twice":           {TypeNamed[account](accountName), TypeNamed[counters](accountName)},
		"a type named twice":          {TypeNamed[account](accountName), TypeNamed[account]("other")},
		"a name too long to write":    {TypeNamed[account](string(long))},
		"an interface, never a value": {TypeNamed[any]("anything")},
	}

	for name, set := range sets {
		ser, err := NewNamedTypesJSON(set...)
		if !errors.Is(err, ErrInvalidTypeName) || ser != nil {
			t.Errorf("%s: NewNamedTypesJSON = (%v, %v), want ErrInvalidTypeName", name, ser, err)
		}
	}
}

// TestNamedTypes_NoTypesIsPlainJSON checks a serializer given no types
// behaves as the plain one.
func TestNamedTypes_NoTypesIsPlainJSON(t *testing.T) {
	t.Parallel()

	ser, err := NewNamedTypesJSON()
	if err != nil {
		t.Fatalf("NewNamedTypesJSON: %v", err)
	}

	got := namedRoundTrip(t, ser, sampleAccount())
	if _, generic := got.(map[string]any); !generic {
		t.Errorf("came back as %T, want the generic shape", got)
	}
}
