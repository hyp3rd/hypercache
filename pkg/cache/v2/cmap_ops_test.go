package v2

import (
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

// opsKey is the key of the tests that need a single one.
const opsKey = "key"

// expiringItem returns an item that was last accessed at accessed and
// lives for ttl after that.
func expiringItem(key string, accessed time.Time, ttl time.Duration) *Item {
	return &Item{Key: key, Value: key, LastAccess: accessed, Expiration: ttl}
}

func TestConcurrentMap_SwapReturnsReplacedItem(t *testing.T) {
	t.Parallel()

	cm := New()
	first := &Item{Key: opsKey, Value: "first"}
	second := &Item{Key: opsKey, Value: "second"}

	if previous, existed := cm.Swap(opsKey, first); existed || previous != nil {
		t.Fatalf("Swap into an empty map: got (%v, %v), want nothing replaced", previous, existed)
	}

	previous, existed := cm.Swap(opsKey, second)
	if !existed || previous != first {
		t.Fatalf("Swap over an item: got (%v, %v), want the first item back", previous, existed)
	}

	if cm.Count() != 1 {
		t.Fatalf("Count after two swaps of one key: got %d, want 1", cm.Count())
	}

	if stored, _ := cm.Get(opsKey); stored != second {
		t.Fatal("the map must hold the item swapped in last")
	}
}

func TestConcurrentMap_ReadRecordsAccess(t *testing.T) {
	t.Parallel()

	cm := New()
	written := time.Now()
	read := written.Add(time.Minute)

	cm.Set(opsKey, expiringItem(opsKey, written, time.Hour))

	value, status := cm.ReadAt(opsKey, read)
	if status != ReadHit || value != opsKey {
		t.Fatalf("ReadAt = (%v, %v), want the value and ReadHit", value, status)
	}

	stored, _ := cm.Get(opsKey)
	if !stored.LastAccess.Equal(read) || stored.AccessCount != 1 {
		t.Fatalf("after one read: LastAccess %v, AccessCount %d; want %v and 1", stored.LastAccess, stored.AccessCount, read)
	}

	before := time.Now()

	value, status = cm.Read(opsKey)
	if status != ReadHit || value != opsKey {
		t.Fatalf("Read = (%v, %v), want the value and ReadHit", value, status)
	}

	item, status := cm.ReadItem(opsKey)
	if status != ReadHit || item.Value != opsKey || item.AccessCount != 3 || item.LastAccess.Before(before) {
		t.Fatalf("ReadItem = (%+v, %v), want a copy taken after the third access", item, status)
	}

	// The copy is the caller's: changing it must not reach the map.
	item.Value = "changed"

	if stored.Value != opsKey {
		t.Fatal("ReadItem must return a copy, not the stored item")
	}

	if size, ok := cm.SizeOf(opsKey); !ok || size != stored.Size {
		t.Fatalf("SizeOf = (%d, %v), want the size of the stored item", size, ok)
	}
}

// The time to live of an item counts from the moment it was written. A
// read records the access and leaves the deadline where it is: an item
// that is read all the time still expires when its time is up.
func TestConcurrentMap_ReadDoesNotExtendTheTimeToLive(t *testing.T) {
	t.Parallel()

	const ttl = time.Minute

	cm := New()
	written := time.Now()

	cm.Set(opsKey, &Item{Key: opsKey, Value: opsKey, LastUpdated: written, LastAccess: written, Expiration: ttl})

	for _, elapsed := range []time.Duration{ttl / 4, ttl / 2, ttl * 3 / 4} {
		if _, status := cm.ReadAt(opsKey, written.Add(elapsed)); status != ReadHit {
			t.Fatalf("read %v after the write: got %v, want ReadHit", elapsed, status)
		}
	}

	if value, status := cm.ReadAt(opsKey, written.Add(ttl+time.Second)); status != ReadExpired || value != nil {
		t.Fatalf("read after the time to live, a quarter of it after the last read: got (%v, %v), want ReadExpired", value, status)
	}

	if _, removed := cm.RemoveExpired(opsKey, written.Add(ttl+time.Second)); !removed {
		t.Fatal("the item was not removed as expired although its time to live had passed")
	}
}

// An item counts its time to live from LastUpdated, the time of the
// write. One that carries no write time, as an item read back from a
// store that records a single time does, counts from LastAccess.
func TestItem_TimeToLiveCountsFromTheWrite(t *testing.T) {
	t.Parallel()

	const ttl = time.Minute

	written := time.Now()
	read := written.Add(ttl / 2)

	withWriteTime := &Item{Key: opsKey, Value: opsKey, LastUpdated: written, LastAccess: read, Expiration: ttl}
	if !withWriteTime.WrittenAt().Equal(written) {
		t.Errorf("WrittenAt = %v, want the write time %v", withWriteTime.WrittenAt(), written)
	}

	if withWriteTime.ExpiredAt(written.Add(ttl - time.Second)) {
		t.Error("the item expired before its time to live had passed since the write")
	}

	if !withWriteTime.ExpiredAt(written.Add(ttl + time.Second)) {
		t.Error("the item outlived its time to live because it was read in between")
	}

	withoutWriteTime := &Item{Key: opsKey, Value: opsKey, LastAccess: read, Expiration: ttl}
	if !withoutWriteTime.WrittenAt().Equal(read) {
		t.Errorf("WrittenAt of an item without a write time = %v, want its last access %v", withoutWriteTime.WrittenAt(), read)
	}

	if withoutWriteTime.ExpiredAt(read.Add(ttl-time.Second)) || !withoutWriteTime.ExpiredAt(read.Add(ttl+time.Second)) {
		t.Error("an item without a write time must count its time to live from its last access")
	}

	forever := &Item{Key: opsKey, Value: opsKey, LastUpdated: written}
	if forever.ExpiredAt(written.Add(1000 * time.Hour)) {
		t.Error("an item without a time to live expired")
	}
}

func TestConcurrentMap_ReadReportsMiss(t *testing.T) {
	t.Parallel()

	cm := New()

	if value, status := cm.Read("absent"); status != ReadMiss || value != nil {
		t.Fatalf("Read of an absent key = (%v, %v), want ReadMiss", value, status)
	}

	if value, status := cm.ReadAt("absent", time.Now()); status != ReadMiss || value != nil {
		t.Fatalf("ReadAt of an absent key = (%v, %v), want ReadMiss", value, status)
	}

	if item, status := cm.ReadItem("absent"); status != ReadMiss || item.Key != "" {
		t.Fatalf("ReadItem of an absent key = (%+v, %v), want ReadMiss", item, status)
	}

	if _, ok := cm.SizeOf("absent"); ok {
		t.Fatal("SizeOf reported a size for an absent key")
	}
}

func TestConcurrentMap_ReadReportsExpired(t *testing.T) {
	t.Parallel()

	cm := New()

	// Last accessed an hour ago with a second to live: expired by now.
	written := time.Now().Add(-time.Hour)

	cm.Set(opsKey, expiringItem(opsKey, written, time.Second))

	if value, status := cm.Read(opsKey); status != ReadExpired || value != nil {
		t.Fatalf("Read of an expired key = (%v, %v), want ReadExpired", value, status)
	}

	if value, status := cm.ReadAt(opsKey, written.Add(2*time.Second)); status != ReadExpired || value != nil {
		t.Fatalf("ReadAt of an expired key = (%v, %v), want ReadExpired", value, status)
	}

	if _, status := cm.ReadItem(opsKey); status != ReadExpired {
		t.Fatalf("ReadItem of an expired key: got %v, want ReadExpired", status)
	}

	// An expired read neither removes the item nor revives it.
	stored, ok := cm.Get(opsKey)
	if !ok || !stored.LastAccess.Equal(written) || stored.AccessCount != 0 {
		t.Fatalf("an expired read changed the item: present=%v item=%+v", ok, stored)
	}

	// Before the time to live has run out, the same item is a hit.
	if _, status := cm.ReadAt(opsKey, written.Add(time.Millisecond)); status != ReadHit {
		t.Fatalf("ReadAt within the time to live: got %v, want ReadHit", status)
	}
}

func TestConcurrentMap_RemoveExpiredJudgesTheStoredItem(t *testing.T) {
	t.Parallel()

	cm := New()
	written := time.Now()
	later := written.Add(time.Minute)

	cm.Set("stale", expiringItem("stale", written, time.Second))
	cm.Set("fresh", expiringItem("fresh", written, time.Hour))
	cm.Set("forever", expiringItem("forever", written, 0))

	for _, key := range []string{"fresh", "forever", "absent"} {
		if removed, ok := cm.RemoveExpired(key, later); ok || removed != nil {
			t.Errorf("RemoveExpired(%q) removed an item that has not expired", key)
		}
	}

	// The item is replaced after the caller saw it expired: the new one stays.
	cm.Set("stale", expiringItem("stale", later, time.Hour))

	if _, ok := cm.RemoveExpired("stale", later); ok {
		t.Fatal("RemoveExpired removed an item written after the expired one")
	}

	cm.Set("stale", expiringItem("stale", written, time.Second))

	removed, ok := cm.RemoveExpired("stale", later)
	if !ok || removed == nil || removed.Key != "stale" {
		t.Fatalf("RemoveExpired of an expired item = (%v, %v), want the item", removed, ok)
	}

	if cm.Count() != 2 || cm.Has("stale") {
		t.Fatalf("after removing the expired item the map holds %d items", cm.Count())
	}
}

func TestConcurrentMap_ExpiredVisitsOnlyExpiredKeys(t *testing.T) {
	t.Parallel()

	cm := New()
	written := time.Now()
	later := written.Add(time.Minute)

	var want []string

	for i := range 500 {
		key := "key-" + strconv.Itoa(i)

		switch i % 3 {
		case 0:
			cm.Set(key, expiringItem(key, written, time.Second))

			want = append(want, key)

		case 1:
			cm.Set(key, expiringItem(key, written, time.Hour))

		default:
			cm.Set(key, expiringItem(key, written, 0))
		}
	}

	var got []string

	cm.Expired(later, func(keys []string) bool {
		got = append(got, keys...)

		// The visitor may modify the map while it is being scanned.
		for _, key := range keys {
			cm.RemoveExpired(key, later)
		}

		return true
	})

	slices.Sort(got)
	slices.Sort(want)

	if !slices.Equal(got, want) {
		t.Fatalf("Expired reported %d keys, want the %d expired ones", len(got), len(want))
	}

	if cm.Count() != 500-len(want) {
		t.Fatalf("after removing the expired keys the map holds %d items, want %d", cm.Count(), 500-len(want))
	}

	batches := 0

	cm.Expired(later, func([]string) bool {
		batches++

		return true
	})

	if batches != 0 {
		t.Fatalf("a map without expired items produced %d batches", batches)
	}
}

func TestConcurrentMap_ExpiredStopsWhenAsked(t *testing.T) {
	t.Parallel()

	cm := New()
	written := time.Now()

	for i := range 500 {
		key := "key-" + strconv.Itoa(i)

		cm.Set(key, expiringItem(key, written, time.Second))
	}

	batches := 0

	cm.Expired(written.Add(time.Minute), func([]string) bool {
		batches++

		return false
	})

	if batches != 1 {
		t.Fatalf("Expired called the visitor %d times after it asked to stop", batches)
	}
}

// TestConcurrentMap_ReadsAndSwapsDoNotRace mixes the single-lock read
// with writers replacing the same items, for the race detector.
func TestConcurrentMap_ReadsAndSwapsDoNotRace(t *testing.T) {
	t.Parallel()

	const (
		keys    = 64
		workers = 4
		rounds  = 2000
	)

	cm := New()

	for i := range keys {
		key := strconv.Itoa(i)

		cm.Set(key, expiringItem(key, time.Now(), time.Hour))
	}

	var wg sync.WaitGroup

	for worker := range workers {
		wg.Go(func() {
			for round := range rounds {
				key := strconv.Itoa((worker + round) % keys)
				now := time.Now()

				switch round % 5 {
				case 0:
					cm.Swap(key, expiringItem(key, now, time.Hour))
				case 1:
					cm.ReadItem(key)
				case 2:
					cm.RemoveExpired(key, now)
				case 3:
					cm.Read(key)
				default:
					cm.ReadAt(key, now)
				}
			}
		})
	}

	wg.Wait()

	if cm.Count() != keys {
		t.Fatalf("the map holds %d items, want %d: nothing expired", cm.Count(), keys)
	}
}
