package v2

import (
	"testing"
	"time"
)

// benchProfile is a small struct value of the kind applications cache.
type benchProfile struct {
	ID      int64
	Name    string
	Email   string
	Tags    []string
	Created time.Time
}

// benchmarkSetSize measures computing the size of one value.
func benchmarkSetSize(b *testing.B, value any) {
	b.Helper()

	item := &Item{Key: opsKey, Value: value}

	b.ReportAllocs()

	for b.Loop() {
		_ = item.SetSize()
	}
}

func BenchmarkItem_SetSize_String(b *testing.B) { benchmarkSetSize(b, "some-value") }

func BenchmarkItem_SetSize_Int(b *testing.B) { benchmarkSetSize(b, 42) }

func BenchmarkItem_SetSize_Struct(b *testing.B) {
	benchmarkSetSize(b, benchProfile{ID: 1, Name: "ann", Email: "ann@example.com", Tags: []string{"a", "b"}, Created: time.Now()})
}

func BenchmarkItem_SetSize_StructPointer(b *testing.B) {
	benchmarkSetSize(b, &benchProfile{ID: 1, Name: "ann", Email: "ann@example.com", Tags: []string{"a", "b"}, Created: time.Now()})
}

func BenchmarkItem_SetSize_Map(b *testing.B) {
	benchmarkSetSize(b, map[string]any{"id": 1, "name": "ann", "tags": []string{"a", "b"}})
}
