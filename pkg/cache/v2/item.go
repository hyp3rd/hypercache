package v2

import (
	"bytes"
	"strings"
	"sync"
	"time"

	"github.com/ugorji/go/codec"

	"github.com/hyp3rd/hypercache/internal/sentinel"
)

const bytesPerKB = 1024

// Global pools and codec handle for zero-alloc SetSize.
// These are intentionally package-scoped to amortize allocations across calls.
//
//nolint:gochecknoglobals
var cborHandle = &codec.CborHandle{}

//nolint:gochecknoglobals
var bufPool = sync.Pool{ // *sizeScratch
	New: func() any { return newSizeScratch() },
}

// sizeScratch is what one size computation needs: a buffer to encode
// into and an encoder that writes to it.
type sizeScratch struct {
	buf     bytes.Buffer
	encoder *codec.Encoder
}

// newSizeScratch returns a buffer with an encoder bound to it.
func newSizeScratch() *sizeScratch {
	scratch := &sizeScratch{}

	scratch.encoder = codec.NewEncoder(&scratch.buf, cborHandle)

	return scratch
}

// ItemPoolManager manages Item object pools for memory efficiency (v2).
type ItemPoolManager struct {
	pool sync.Pool
}

// NewItemPoolManager creates a new ItemPoolManager with default configuration (v2).
func NewItemPoolManager() *ItemPoolManager {
	return &ItemPoolManager{
		pool: sync.Pool{New: func() any { return &Item{} }},
	}
}

// Get retrieves an Item from the pool (v2).
func (m *ItemPoolManager) Get() *Item {
	if v, ok := m.pool.Get().(*Item); ok {
		return v
	}

	return &Item{}
}

// Put returns an Item to the pool (v2).
func (m *ItemPoolManager) Put(it *Item) {
	if it == nil {
		return
	}

	// Zero to avoid retaining references across pool reuses
	*it = Item{}
	m.pool.Put(it)
}

// Item is a struct that represents an item in the cache (v2 optimized layout).
// It mirrors pkg/cache.Item behavior but with minor layout tweaks for locality.
type Item struct {
	Key         string        // key of the item
	Value       any           // value of the item
	LastAccess  time.Time     // last time the item was written or read
	LastUpdated time.Time     // time of the write; the time to live counts from it
	Size        int64         // size in bytes
	Expiration  time.Duration // expiration duration
	AccessCount uint32        // number of times the item has been accessed
	Version     uint64        // logical version (monotonic per key)
	Origin      string        // originating node id (tiebreaker)
}

// Touch updates last access time and increments access count.
func (it *Item) Touch() {
	it.LastAccess = time.Now()
	it.AccessCount++
}

// SizeMB returns the size of the Item in megabytes.
func (it *Item) SizeMB() float64 { return float64(it.Size) / (bytesPerKB * bytesPerKB) }

// SizeKB returns the size of the Item in kilobytes.
func (it *Item) SizeKB() float64 { return float64(it.Size) / bytesPerKB }

// Valid returns an error if the item is invalid, nil otherwise.
// Semantics match pkg/cache.Item.Valid but without atomics.
func (it *Item) Valid() error {
	if strings.TrimSpace(it.Key) == "" {
		return sentinel.ErrInvalidKey
	}

	if it.Value == nil {
		return sentinel.ErrNilValue
	}

	if it.Expiration < 0 {
		it.Expiration = 0

		return sentinel.ErrInvalidExpiration
	}

	return nil
}

// Expired reports whether the item has expired.
func (it *Item) Expired() bool {
	return it.ExpiredAt(time.Now())
}

// ExpiredAt reports whether the item has expired at the given time. It
// lets a caller that checks many items read the clock once.
//
// The time to live counts from the write (see WrittenAt). Reading an
// item moves LastAccess and does not extend its life.
func (it *Item) ExpiredAt(now time.Time) bool {
	return it.Expiration > 0 && now.Sub(it.WrittenAt()) > it.Expiration
}

// WrittenAt returns the moment the item was written, which is what its
// time to live counts from: LastUpdated, or LastAccess for an item that
// carries no write time, as one read back from a store that records a
// single time does.
func (it *Item) WrittenAt() time.Time {
	if it.LastUpdated.IsZero() {
		return it.LastAccess
	}

	return it.LastUpdated
}

// SetSize computes the size of the item's value with SizeOf and stores
// it in Size.
func (it *Item) SetSize() error {
	size, err := SizeOf(it.Value)
	if err != nil {
		return err
	}

	it.Size = size

	return nil
}

// expiredInStore is ExpiredAt for an item a ConcurrentMap holds. Such an
// item always carries its write time (see pinWriteTime), so the check
// reads one field and stays small enough for the compiler to inline it
// into every read: with the general form a hit cost about 5 ns more.
func (it *Item) expiredInStore(now time.Time) bool {
	return it.Expiration > 0 && now.Sub(it.LastUpdated) > it.Expiration
}
