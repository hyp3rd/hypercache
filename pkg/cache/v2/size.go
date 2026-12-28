package v2

import (
	"encoding"
	"reflect"

	"github.com/hyp3rd/ewrap"

	"github.com/hyp3rd/hypercache/internal/sentinel"
)

// maxPooledBuffer is the largest encode buffer returned to the pool. A
// single huge value must not keep its buffer alive for good.
const maxPooledBuffer = 1 << 20

// Sizer allows custom values to report their encoded size without serialization.
type Sizer interface{ SizeBytes() int }

// SizeOf returns the size in bytes a value is accounted with.
//
// Strings and byte slices count their length. A value that implements
// encoding.BinaryMarshaler counts the length of its binary form, and a
// Sizer reports its own size. Every other value counts the length of its
// CBOR encoding, which is what makes the call expensive: callers that do
// not need a size should not ask for one.
//
// A value that cannot be encoded yields sentinel.ErrInvalidSize. That
// includes a value that refers to itself, such as a node pointing back
// at its parent: encoding it would never end.
func SizeOf(value any) (int64, error) {
	switch val := value.(type) {
	case []byte:
		return int64(len(val)), nil

	case string:
		return int64(len(val)), nil

	case encoding.BinaryMarshaler:
		encoded, err := val.MarshalBinary()
		if err != nil {
			return 0, sentinel.ErrInvalidSize
		}

		return int64(len(encoded)), nil

	case Sizer:
		return int64(val.SizeBytes()), nil
	}

	if refersToItself(value) {
		return 0, ewrap.Wrap(sentinel.ErrInvalidSize, "value refers to itself")
	}

	return encodedSize(value)
}

// encodedSize returns the length of the CBOR encoding of value. Buffer
// and encoder come from a pool, so sizing a value allocates only what
// the encoder needs for the value itself.
func encodedSize(value any) (int64, error) {
	scratch, ok := bufPool.Get().(*sizeScratch)
	if !ok {
		scratch = newSizeScratch()
	}

	scratch.buf.Reset()
	scratch.encoder.Reset(&scratch.buf)

	err := scratch.encoder.Encode(value)
	size := int64(scratch.buf.Len())

	// A single huge value must not keep its buffer alive for good.
	if scratch.buf.Cap() <= maxPooledBuffer {
		bufPool.Put(scratch)
	}

	if err != nil {
		return 0, sentinel.ErrInvalidSize
	}

	return size, nil
}

// shallowPath is the nesting depth up to which a walk checks for a
// repeated reference by looking at the references it is inside of one
// by one. Most values are far shallower; a deeper walk switches to a
// map so that a long chain is still checked in linear time.
const shallowPath = 16

// reference identifies a pointer, map or slice a walk is inside of.
type reference struct {
	address uintptr
	kind    reflect.Kind
	length  int
}

// cycleWalk follows the references inside a value and remembers the ones
// it is currently inside of. Meeting one of them again means the value
// refers to itself. Two paths to the same value are not a cycle, so a
// reference is forgotten once the walk has left it.
type cycleWalk struct {
	// depth is the number of references the walk is inside of.
	depth int
	// shallow holds the outermost of them, which is all of them for most
	// values, so that such a walk allocates nothing.
	shallow [shallowPath]reference
	// deep holds the ones beyond shallowPath.
	deep map[reference]struct{}
}

// refersToItself reports whether encoding value would recurse forever.
// The walk visits what an encoder visits: exported struct fields and
// embedded structs, the elements of slices, arrays and maps, and what
// pointers and interfaces lead to.
func refersToItself(value any) bool {
	root := reflect.ValueOf(value)
	if !root.IsValid() || !canRefer(root.Kind()) {
		return false
	}

	var walk cycleWalk

	return walk.visit(root)
}

// isReference reports whether kind is one of the kinds that point at
// other values: the kinds a cycle can run through.
func isReference(kind reflect.Kind) bool {
	return kind == reflect.Pointer || kind == reflect.Map || kind == reflect.Slice || kind == reflect.Interface
}

// canRefer reports whether a value of the given kind can be, or
// contain, a pointer, map, slice or interface.
func canRefer(kind reflect.Kind) bool {
	return isReference(kind) || kind == reflect.Array || kind == reflect.Struct
}

// mayHoldReference reports whether a value of type t can contain a
// pointer, map, slice or interface at all. Slices of values that cannot
// are not walked, which keeps the check cheap for plain data.
func mayHoldReference(t reflect.Type) bool {
	kind := t.Kind()

	if isReference(kind) {
		return true
	}

	if kind == reflect.Array {
		return mayHoldReference(t.Elem())
	}

	if kind != reflect.Struct {
		return false
	}

	for field := range t.Fields() {
		if mayHoldReference(field.Type) {
			return true
		}
	}

	return false
}

// visit walks v and reports whether it found a cycle.
func (w *cycleWalk) visit(v reflect.Value) bool {
	kind := v.Kind()

	if kind == reflect.Pointer || kind == reflect.Interface {
		return w.visitIndirect(v)
	}

	if kind == reflect.Map {
		return w.visitMap(v)
	}

	if kind == reflect.Slice {
		return w.visitSlice(v)
	}

	if kind == reflect.Array {
		return w.visitElements(v)
	}

	if kind == reflect.Struct {
		return w.visitFields(v)
	}

	return false
}

// visitIndirect follows a pointer or an interface.
func (w *cycleWalk) visitIndirect(v reflect.Value) bool {
	if v.IsNil() {
		return false
	}

	if v.Kind() == reflect.Interface {
		return w.visit(v.Elem())
	}

	if !canRefer(v.Type().Elem().Kind()) {
		return false
	}

	ref := reference{address: v.Pointer(), kind: reflect.Pointer}
	if !w.enter(ref) {
		return true
	}

	defer w.leave(ref)

	return w.visit(v.Elem())
}

// visitMap walks the keys and values of a map.
func (w *cycleWalk) visitMap(v reflect.Value) bool {
	if v.IsNil() || v.Len() == 0 {
		return false
	}

	mapType := v.Type()
	walkKeys := mayHoldReference(mapType.Key())
	walkValues := mayHoldReference(mapType.Elem())

	if !walkKeys && !walkValues {
		return false
	}

	ref := reference{address: v.Pointer(), kind: reflect.Map}
	if !w.enter(ref) {
		return true
	}

	defer w.leave(ref)

	return w.visitEntries(v, walkKeys, walkValues)
}

// visitEntries walks the entries of a map. Keys and values are read
// into one reusable holder each instead of a fresh value per entry.
func (w *cycleWalk) visitEntries(v reflect.Value, walkKeys, walkValues bool) bool {
	var key, value reflect.Value

	if walkKeys {
		key = reflect.New(v.Type().Key()).Elem()
	}

	if walkValues {
		value = reflect.New(v.Type().Elem()).Elem()
	}

	for entries := v.MapRange(); entries.Next(); {
		if walkKeys {
			key.SetIterKey(entries)

			if w.visit(key) {
				return true
			}
		}

		if walkValues {
			value.SetIterValue(entries)

			if w.visit(value) {
				return true
			}
		}
	}

	return false
}

// visitSlice walks the elements of a slice. Two slices are the same
// reference when they start at the same element and have the same
// length; a slice that holds a shorter view of its own array is not a
// cycle.
func (w *cycleWalk) visitSlice(v reflect.Value) bool {
	if v.IsNil() || v.Len() == 0 || !mayHoldReference(v.Type().Elem()) {
		return false
	}

	ref := reference{address: v.Pointer(), kind: reflect.Slice, length: v.Len()}
	if !w.enter(ref) {
		return true
	}

	defer w.leave(ref)

	return w.visitElements(v)
}

// visitElements walks the elements of a slice or an array.
func (w *cycleWalk) visitElements(v reflect.Value) bool {
	for i := range v.Len() {
		if w.visit(v.Index(i)) {
			return true
		}
	}

	return false
}

// visitFields walks the fields of a struct that an encoder would visit.
func (w *cycleWalk) visitFields(v reflect.Value) bool {
	t := v.Type()

	for i := range v.NumField() {
		fieldValue := v.Field(i)
		if !canRefer(fieldValue.Kind()) {
			continue
		}

		field := t.Field(i)
		if !field.IsExported() && !field.Anonymous {
			continue
		}

		if w.visit(fieldValue) {
			return true
		}
	}

	return false
}

// enter records that the walk is inside ref. It reports false when the
// walk was inside it already.
func (w *cycleWalk) enter(ref reference) bool {
	if w.contains(ref) {
		return false
	}

	if w.depth < shallowPath {
		w.shallow[w.depth] = ref
	} else {
		if w.deep == nil {
			w.deep = make(map[reference]struct{})
		}

		w.deep[ref] = struct{}{}
	}

	w.depth++

	return true
}

// contains reports whether the walk is inside ref.
func (w *cycleWalk) contains(ref reference) bool {
	for i := range min(w.depth, shallowPath) {
		if w.shallow[i] == ref {
			return true
		}
	}

	_, inside := w.deep[ref]

	return inside
}

// leave records that the walk has left ref, the reference it entered
// last.
func (w *cycleWalk) leave(ref reference) {
	w.depth--

	if w.depth >= shallowPath {
		delete(w.deep, ref)
	}
}
