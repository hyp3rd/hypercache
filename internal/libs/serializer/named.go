package serializer

import (
	"reflect"

	"github.com/hyp3rd/ewrap"
	"github.com/hyp3rd/sectools/pkg/converters"
)

const (
	// namedMarker starts a value written under a type name. No JSON
	// document starts with this byte, so it cannot be mistaken for the
	// plain JSON a value of an unnamed type is written as.
	namedMarker byte = 0x01
	// maxTypeName is the longest type name: its length is written in one
	// byte.
	maxTypeName = 255
	// namedHeader is the number of bytes before the name: the marker and
	// the length of the name.
	namedHeader = 2
)

var (
	// ErrInvalidTypeName reports a set of named types that cannot be
	// used: a name that is empty or too long, a name or a type given
	// twice, or a type no value can have.
	ErrInvalidTypeName = ewrap.New("invalid named type")
	// ErrUnknownTypeName reports a value written under a type name the
	// reading serializer was not given.
	ErrUnknownTypeName = ewrap.New("value has a type name that is not known here")
)

// NamedType is a Go type together with the name its values are written
// under. Build one with TypeNamed.
type NamedType struct {
	name   string
	goType reflect.Type
	// decode reads the JSON of one value into a new value of the type.
	decode func(data []byte) (any, error)
}

// TypeNamed returns the type V under the given name. The name is what a
// stored or transmitted value carries, so it has to stay the same for as
// long as such values exist, and mean the same type to every program
// that reads them. A pointer type and the type it points to are two
// types, and a value of one is not written under the name of the other.
func TypeNamed[V any](name string) NamedType {
	return NamedType{
		name:   name,
		goType: reflect.TypeFor[V](),
		decode: func(data []byte) (any, error) {
			var value V

			err := unmarshalJSON(data, &value)
			if err != nil {
				return nil, err
			}

			return value, nil
		},
	}
}

// NamedTypesJSONSerializer encodes values as JSON and, for the types it
// was given, writes the name of the type in front of the value. Reading
// such a value back into an untyped destination yields that type again.
//
// It is the serializer for a cache that holds values of several types. A
// value of a type that was not named is written as plain JSON and comes
// back in the generic shapes, as with the plain JSON serializer; the two
// read each other's output for such values.
type NamedTypesJSONSerializer struct {
	// headers holds, for each named type, the bytes that go in front of
	// its values: the marker, the length of the name and the name.
	headers map[reflect.Type][]byte
	types   map[string]NamedType
}

// NewNamedTypesJSON returns a JSON serializer that restores the given
// types by name. It fails with ErrInvalidTypeName when the names could
// not be told apart or written.
func NewNamedTypesJSON(types ...NamedType) (ISerializer, error) {
	ser := &NamedTypesJSONSerializer{
		headers: make(map[reflect.Type][]byte, len(types)),
		types:   make(map[string]NamedType, len(types)),
	}

	for _, named := range types {
		err := ser.add(named)
		if err != nil {
			return nil, err
		}
	}

	return ser, nil
}

// Marshal serializes the given value into a byte slice.
func (s *NamedTypesJSONSerializer) Marshal(v any) ([]byte, error) {
	payload, err := marshalJSON(v)
	if err != nil {
		return nil, err
	}

	header, named := s.headers[reflect.TypeOf(v)]
	if !named {
		return payload, nil
	}

	out := make([]byte, 0, len(header)+len(payload))

	out = append(out, header...)

	return append(out, payload...), nil
}

// Unmarshal decodes data into the value dst points to. A value written
// under a type name fills a *any with a value of that type; any other
// destination is decoded as it is.
func (s *NamedTypesJSONSerializer) Unmarshal(data []byte, dst any) error {
	if len(data) == 0 || data[0] != namedMarker {
		return unmarshalJSON(data, dst)
	}

	if len(data) < namedHeader || len(data) < namedHeader+int(data[1]) {
		return ewrap.Wrap(ErrInvalidRecord, "named value is cut short")
	}

	name := string(data[namedHeader : namedHeader+int(data[1])])
	payload := data[namedHeader+len(name):]

	untyped, ok := dst.(*any)
	if !ok {
		return unmarshalJSON(payload, dst)
	}

	named, known := s.types[name]
	if !known {
		return ewrap.Wrapf(ErrUnknownTypeName, "type name %q", name)
	}

	value, err := named.decode(payload)
	if err != nil {
		return err
	}

	*untyped = value

	return nil
}

// add registers one named type, refusing what would make the set
// ambiguous.
func (s *NamedTypesJSONSerializer) add(named NamedType) error {
	length, err := converters.ToUint8(len(named.name))
	if err != nil || length == 0 {
		return ewrap.Wrapf(ErrInvalidTypeName, "name %q must have 1 to %d bytes", named.name, maxTypeName)
	}

	// A value held in an interface has the type of what is in it, never
	// the interface's own.
	if named.goType == nil || named.decode == nil || named.goType.Kind() == reflect.Interface {
		return ewrap.Wrapf(ErrInvalidTypeName, "name %q is given to a type no value has", named.name)
	}

	if _, taken := s.types[named.name]; taken {
		return ewrap.Wrapf(ErrInvalidTypeName, "name %q is used twice", named.name)
	}

	if _, taken := s.headers[named.goType]; taken {
		return ewrap.Wrapf(ErrInvalidTypeName, "type %s is named twice, the second time %q", named.goType, named.name)
	}

	header := make([]byte, 0, namedHeader+len(named.name))

	header = append(header, namedMarker, length)

	s.types[named.name] = named
	s.headers[named.goType] = append(header, named.name...)

	return nil
}
