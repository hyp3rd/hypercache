// Package serializer turns cache values and cache items into bytes and back
// for the backends that keep them outside the process.
//
// It has two layers. An ISerializer converts one Go value; the package
// ships a JSON implementation in two flavors. EncodeItem and DecodeItem
// build the record a backend stores for an item: the item's metadata and
// its value, with the common scalar types written in a form that restores
// their exact Go type and every other value handed to an ISerializer.
package serializer

import (
	"github.com/goccy/go-json"
	"github.com/hyp3rd/ewrap"
)

// DefaultJSONSerializer encodes values as JSON.
//
// JSON does not record Go types, so decoding into an untyped destination
// yields the generic shapes: an object becomes map[string]any, an array
// []any, a number float64, a string string. A struct therefore comes back
// as a map, and an integer above 2^53 loses precision. TypedJSONSerializer
// avoids both for a cache that holds a single value type.
type DefaultJSONSerializer struct{}

// NewJSON returns the JSON serializer.
func NewJSON() ISerializer {
	return &DefaultJSONSerializer{}
}

// Marshal serializes the given value into a byte slice.
func (*DefaultJSONSerializer) Marshal(v any) ([]byte, error) {
	return marshalJSON(v)
}

// Unmarshal decodes data into the value dst points to.
func (*DefaultJSONSerializer) Unmarshal(data []byte, dst any) error {
	return unmarshalJSON(data, dst)
}

// TypedJSONSerializer encodes values as JSON and decodes them as V.
//
// A backend that reads a value back has only an untyped destination to
// offer, which is why the plain JSON serializer can return nothing more
// specific than maps and float64. A cache that stores one type can name
// it here and get that type back: a struct as the struct, an int64 with
// all its digits.
type TypedJSONSerializer[V any] struct{}

// NewTypedJSON returns a JSON serializer that decodes untyped destinations as V.
func NewTypedJSON[V any]() ISerializer {
	return &TypedJSONSerializer[V]{}
}

// Marshal serializes the given value into a byte slice.
func (*TypedJSONSerializer[V]) Marshal(v any) ([]byte, error) {
	return marshalJSON(v)
}

// Unmarshal decodes data into the value dst points to. When dst is a *any
// the decoded value is a V; any other destination is decoded as it is.
func (*TypedJSONSerializer[V]) Unmarshal(data []byte, dst any) error {
	untyped, ok := dst.(*any)
	if !ok {
		return unmarshalJSON(data, dst)
	}

	var value V

	err := unmarshalJSON(data, &value)
	if err != nil {
		return err
	}

	*untyped = value

	return nil
}

func marshalJSON(v any) ([]byte, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, ewrap.Wrap(err, "failed to marshal json")
	}

	return data, nil
}

func unmarshalJSON(data []byte, dst any) error {
	err := json.Unmarshal(data, dst)
	if err != nil {
		return ewrap.Wrap(err, "failed to unmarshal json")
	}

	return nil
}
