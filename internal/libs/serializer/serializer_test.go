package serializer

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/sentinel"
)

type account struct {
	Name    string        `json:"name"`
	Balance int64         `json:"balance"`
	Tags    []string      `json:"tags"`
	Timeout time.Duration `json:"timeout"`
}

const (
	// bigInt has more significant bits than a float64 mantissa, so it
	// only survives a decoder that knows it is an integer.
	bigInt = int64(1)<<60 + 1

	sampleName = "ann"
)

func sampleAccount() account {
	return account{Name: sampleName, Balance: bigInt, Tags: []string{"a", "b"}, Timeout: 90 * time.Second}
}

// TestNew_EveryRegisteredNameWorks checks that a serializer selected by
// name can serialize: a name that resolves to something which fails on
// first use is worse than a name that does not resolve.
func TestNew_EveryRegisteredNameWorks(t *testing.T) {
	t.Parallel()

	for name := range getDefaultSerializers() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			ser, err := New(name)
			if err != nil {
				t.Fatalf("New(%q): %v", name, err)
			}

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
				t.Fatalf("round trip = %+v, want %+v", got, sampleAccount())
			}
		})
	}
}

// TestNew_DefaultIsJSON pins the two names a caller can rely on.
func TestNew_DefaultIsJSON(t *testing.T) {
	t.Parallel()

	for _, name := range []string{DefaultName, JSONName} {
		ser, err := New(name)
		if err != nil {
			t.Fatalf("New(%q): %v", name, err)
		}

		if _, ok := ser.(*DefaultJSONSerializer); !ok {
			t.Fatalf("New(%q) = %T, want the JSON serializer", name, ser)
		}
	}
}

// TestNew_RejectsUnknownNames checks selection fails at construction for
// names nothing is registered under. msgpack is one of them: a name is
// only registered when a working serializer stands behind it.
func TestNew_RejectsUnknownNames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		want error
	}{
		{name: "msgpack", want: sentinel.ErrSerializerNotFound},
		{name: "yaml", want: sentinel.ErrSerializerNotFound},
		{name: "", want: sentinel.ErrParamCannotBeEmpty},
	}

	for _, tt := range tests {
		ser, err := New(tt.name)
		if !errors.Is(err, tt.want) {
			t.Errorf("New(%q) error = %v, want %v", tt.name, err, tt.want)
		}

		if ser != nil {
			t.Errorf("New(%q) returned a serializer alongside its error", tt.name)
		}
	}
}

func TestRegistry_RegisterAddsAName(t *testing.T) {
	t.Parallel()

	registry := NewEmptySerializerRegistry()

	_, err := registry.New(JSONName)
	if !errors.Is(err, sentinel.ErrSerializerNotFound) {
		t.Fatalf("empty registry resolved %q: %v", JSONName, err)
	}

	registry.Register("mine", NewTypedJSON[account])

	ser, err := registry.New("mine")
	if err != nil {
		t.Fatalf("registered name did not resolve: %v", err)
	}

	if _, ok := ser.(*TypedJSONSerializer[account]); !ok {
		t.Fatalf("registered name resolved to %T", ser)
	}
}

// TestJSON_UntypedDestinationGetsGenericShapes documents what the plain
// JSON serializer returns when the reader cannot name a type: the shapes
// JSON has, not the Go types that were written.
func TestJSON_UntypedDestinationGetsGenericShapes(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   any
		want any
	}{
		{name: "struct becomes a map", in: account{Name: sampleName, Balance: 7, Tags: []string{"a"}, Timeout: 5}, want: map[string]any{
			"name": sampleName, "balance": float64(7), "tags": []any{"a"}, "timeout": float64(5),
		}},
		{name: "pointer to struct becomes a map", in: &account{Name: "bob"}, want: map[string]any{
			"name": "bob", "balance": float64(0), "tags": nil, "timeout": float64(0),
		}},
		{name: "slice of ints becomes a slice of float64", in: []int{1, 2}, want: []any{float64(1), float64(2)}},
		{name: "map keeps string keys", in: map[string]int{"a": 1}, want: map[string]any{"a": float64(1)}},
		{name: "named integer becomes float64", in: 90 * time.Second, want: float64(90 * time.Second)},
		{name: "large integer loses precision", in: bigInt, want: float64(bigInt)},
	}

	ser := NewJSON()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			data, err := ser.Marshal(tt.in)
			if err != nil {
				t.Fatalf("Marshal: %v", err)
			}

			var got any

			err = ser.Unmarshal(data, &got)
			if err != nil {
				t.Fatalf("Unmarshal: %v", err)
			}

			if !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("got %T %#v, want %T %#v", got, got, tt.want, tt.want)
			}
		})
	}
}

// TestTypedJSON_UntypedDestinationGetsV checks the typed serializer hands
// back the declared type, including the cases the plain one cannot.
func TestTypedJSON_UntypedDestinationGetsV(t *testing.T) {
	t.Parallel()

	t.Run("struct", func(t *testing.T) {
		t.Parallel()

		assertTypedRoundTrip(t, sampleAccount())
	})

	t.Run("pointer to struct", func(t *testing.T) {
		t.Parallel()

		want := sampleAccount()
		assertTypedRoundTrip(t, &want)
	})

	t.Run("large integer keeps every digit", func(t *testing.T) {
		t.Parallel()

		assertTypedRoundTrip(t, bigInt)
	})

	t.Run("named integer", func(t *testing.T) {
		t.Parallel()

		assertTypedRoundTrip(t, 90*time.Second)
	})

	t.Run("map", func(t *testing.T) {
		t.Parallel()

		assertTypedRoundTrip(t, map[string][]int{"a": {1, 2}})
	})
}

func assertTypedRoundTrip[V any](t *testing.T, want V) {
	t.Helper()

	ser := NewTypedJSON[V]()

	data, err := ser.Marshal(want)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}

	var got any

	err = ser.Unmarshal(data, &got)
	if err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	typed, ok := got.(V)
	if !ok {
		t.Fatalf("decoded as %T, want %T", got, want)
	}

	if !reflect.DeepEqual(typed, want) {
		t.Fatalf("got %#v, want %#v", typed, want)
	}
}

// TestTypedJSON_TypedDestinationIsLeftAlone checks the typed serializer
// only steps in for an untyped destination.
func TestTypedJSON_TypedDestinationIsLeftAlone(t *testing.T) {
	t.Parallel()

	ser := NewTypedJSON[account]()

	var got map[string]any

	err := ser.Unmarshal([]byte(`{"name":"`+sampleName+`"}`), &got)
	if err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}

	if got["name"] != sampleName {
		t.Fatalf("typed destination decoded as %#v", got)
	}
}

func TestJSON_ReportsFailures(t *testing.T) {
	t.Parallel()

	for name, ser := range map[string]ISerializer{"plain": NewJSON(), "typed": NewTypedJSON[account]()} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			_, err := ser.Marshal(make(chan int))
			if err == nil {
				t.Error("Marshal of a channel reported no error")
			}

			var got any

			err = ser.Unmarshal([]byte(`{"name":`), &got)
			if err == nil {
				t.Error("Unmarshal of truncated JSON reported no error")
			}

			if got != nil {
				t.Errorf("failed Unmarshal still produced %#v", got)
			}
		})
	}
}
