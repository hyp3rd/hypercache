package backend

import (
	"github.com/hyp3rd/hypercache/internal/libs/serializer"
)

// Serializer encodes the values a backend keeps or sends outside the
// process and does not encode itself: the Redis backends for every item
// they store, the distributed backend for what it sends to other nodes
// when it is given one (see WithDistSerializer).
//
// Byte slices, strings, booleans and the sized integer and float types are
// written in a form that restores their exact Go type; they never reach
// the serializer. Any other value is passed to Marshal on the way out, and
// its bytes to Unmarshal on the way in. The backend does not know the type
// it wrote, so Unmarshal receives a *any to fill. What it puts there is
// what a read returns.
type Serializer interface {
	// Marshal serializes the given value into a byte slice.
	Marshal(v any) ([]byte, error)
	// Unmarshal deserializes the given byte slice into the given value.
	Unmarshal(data []byte, v any) error
}

// NamedType is a Go type together with the name its values are written
// under. Build one with TypeNamed and pass it to
// NewNamedTypesJSONSerializer.
type NamedType = serializer.NamedType

var (
	// ErrInvalidTypeName reports a set of named types that cannot be
	// used: a name that is empty or longer than 255 bytes, a name or a
	// type given twice, or an interface type, which no value has.
	ErrInvalidTypeName = serializer.ErrInvalidTypeName
	// ErrUnknownTypeName reports a value written under a type name the
	// serializer reading it was not given.
	ErrUnknownTypeName = serializer.ErrUnknownTypeName
)

// NewJSONSerializer returns the serializer a Redis backend uses when none
// is configured. Reading back a value it wrote yields the shapes JSON has:
// a struct or map becomes map[string]any, a slice []any, and a number
// inside them float64.
func NewJSONSerializer() Serializer {
	return serializer.NewJSON()
}

// NewTypedJSONSerializer returns a JSON serializer for a cache whose
// serialized values all have type V. Reading returns a V instead of the
// generic shapes, so a struct comes back as that struct and the typed
// cache wrapper finds the type it asserts.
func NewTypedJSONSerializer[V any]() Serializer {
	return serializer.NewTypedJSON[V]()
}

// TypeNamed returns the type V under the given name, for
// NewNamedTypesJSONSerializer. The name is what a stored or transmitted
// value carries: it has to stay the same for as long as such values exist
// and mean the same type on every node and in every program that reads
// them. A pointer type and the type it points to are two types.
func TypeNamed[V any](name string) NamedType {
	return serializer.TypeNamed[V](name)
}

// NewNamedTypesJSONSerializer returns a JSON serializer for a cache whose
// values have several types. A value of one of the given types is written
// with the name of its type and read back as that type: a struct as the
// struct, a map[string]int as a map[string]int. A value of any other type
// is written as plain JSON and comes back in the generic shapes, as with
// NewJSONSerializer.
//
// Reading a value whose name was not given fails with ErrUnknownTypeName:
// a node that lacks a type refuses the value instead of turning it into
// another type. The call itself fails with ErrInvalidTypeName when the
// names could not be told apart.
func NewNamedTypesJSONSerializer(types ...NamedType) (Serializer, error) {
	return serializer.NewNamedTypesJSON(types...)
}

// NewSerializer returns the built-in serializer registered under name:
// "json", or "default" for whichever one the backends default to.
func NewSerializer(name string) (Serializer, error) {
	return serializer.New(name)
}
