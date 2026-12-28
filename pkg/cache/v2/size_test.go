package v2

import (
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/hyp3rd/hypercache/internal/sentinel"
)

// linkedNode is a value that can point back at itself.
type linkedNode struct {
	Name string
	Next *linkedNode
}

// holder keeps any value behind an interface.
type holder struct {
	Value any
}

// tree embeds a struct and keeps a private pointer, as real values do.
type tree struct {
	linkedNode

	Children []*tree
	parent   *tree
}

// selfReferringValues returns values whose encoding would never end.
func selfReferringValues() map[string]any {
	single := &linkedNode{Name: "single"}

	single.Next = single

	first := &linkedNode{Name: "first"}
	second := &linkedNode{Name: "second", Next: first}

	first.Next = second

	selfMap := map[string]any{}

	selfMap["self"] = selfMap

	selfSlice := make([]any, 1)

	selfSlice[0] = selfSlice

	boxed := &holder{}

	boxed.Value = boxed

	root := &tree{}

	root.Children = []*tree{root}

	embedded := &tree{}

	embedded.Next = &embedded.linkedNode

	return map[string]any{
		"pointer to itself":         single,
		"two pointers in a ring":    first,
		"struct holding a ring":     holder{Value: first},
		"map holding itself":        selfMap,
		"slice holding itself":      selfSlice,
		"interface holding itself":  boxed,
		"slice of pointers to self": root,
		"ring through an embedding": embedded,
	}
}

// TestSizeOf_RejectsValuesThatReferToThemselves sizes values that point
// back at themselves. Encoding one would recurse until the stack is
// exhausted, which ends the process; the size function has to notice
// first and report an error.
func TestSizeOf_RejectsValuesThatReferToThemselves(t *testing.T) {
	t.Parallel()

	for name, value := range selfReferringValues() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			size, err := SizeOf(value)
			if !errors.Is(err, sentinel.ErrInvalidSize) {
				t.Fatalf("SizeOf = (%d, %v), want ErrInvalidSize", size, err)
			}

			item := &Item{Key: opsKey, Value: value, Size: 7}

			err = item.SetSize()
			if !errors.Is(err, sentinel.ErrInvalidSize) {
				t.Fatalf("SetSize error: got %v, want ErrInvalidSize", err)
			}

			if item.Size != 7 {
				t.Fatalf("a failed SetSize must leave Size alone, got %d", item.Size)
			}
		})
	}
}

// TestSizeOf_AcceptsSharedAndNestedValues checks that the cycle check
// does not mistake sharing or depth for a cycle.
func TestSizeOf_AcceptsSharedAndNestedValues(t *testing.T) {
	t.Parallel()

	shared := &linkedNode{Name: "shared"}

	// A chain far longer than the depth the walk handles without a map.
	var chain *linkedNode

	for i := range 1000 {
		chain = &linkedNode{Name: strconv.Itoa(i), Next: chain}
	}

	view := []any{nil, 1}

	view[0] = view[1:]

	// The private parent pointer closes a ring the encoder never follows.
	parent := &tree{}
	child := &tree{parent: parent}

	parent.Children = []*tree{child}

	values := map[string]any{
		"same pointer twice":       []*linkedNode{shared, shared},
		"same pointer in two maps": map[string]any{"a": map[string]any{"n": shared}, "b": map[string]any{"n": shared}},
		"long chain":               chain,
		"shorter view of itself":   view,
		"ring through a private":   parent,
		"nil pointer":              (*linkedNode)(nil),
		"struct with time":         struct{ At time.Time }{At: time.Now()},
	}

	for name, value := range values {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			size, err := SizeOf(value)
			if err != nil || size <= 0 {
				t.Fatalf("SizeOf = (%d, %v), want a positive size", size, err)
			}
		})
	}
}

// binaryValue reports the size of its own binary form.
type binaryValue struct{ payload []byte }

func (b binaryValue) MarshalBinary() ([]byte, error) { return b.payload, nil }

// sizedValue reports its size without being encoded.
type sizedValue struct{ size int }

func (s sizedValue) SizeBytes() int { return s.size }

// TestSizeOf_CountsByKindOfValue pins the sizes of the cases that do not
// need an encoder, and of one that does.
func TestSizeOf_CountsByKindOfValue(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		value any
		want  int64
	}{
		{name: "string", value: "hello", want: 5},
		{name: "bytes", value: []byte{1, 2, 3}, want: 3},
		{name: "binary marshaler", value: binaryValue{payload: make([]byte, 11)}, want: 11},
		{name: "sizer", value: sizedValue{size: 42}, want: 42},
		{name: "small int", value: 7, want: 1},
	}

	for _, tc := range cases {
		size, err := SizeOf(tc.value)
		if err != nil || size != tc.want {
			t.Errorf("%s: SizeOf = (%d, %v), want %d", tc.name, size, err, tc.want)
		}
	}
}

// TestSizeOf_IsRepeatable sizes different values in turn. The encoder
// and its buffer are reused between calls, and a value's size must not
// depend on what was sized before it.
func TestSizeOf_IsRepeatable(t *testing.T) {
	t.Parallel()

	values := []any{
		42,
		struct{ Name string }{Name: "a longer value that needs more room"},
		map[string]any{"id": 1, "tags": []string{"a", "b"}},
		[]int{1, 2, 3},
		3.5,
	}

	first := make([]int64, len(values))

	for i, value := range values {
		size, err := SizeOf(value)
		if err != nil {
			t.Fatalf("value %d: %v", i, err)
		}

		first[i] = size
	}

	for round := range 3 {
		for i, value := range slices.Backward(values) {
			size, err := SizeOf(value)
			if err != nil || size != first[i] {
				t.Fatalf("round %d, value %d: SizeOf = (%d, %v), want %d", round, i, size, err, first[i])
			}
		}
	}
}
