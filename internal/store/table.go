package store

import (
	"encoding/binary"
	"math/bits"
)

// table is an open-addressing hash index (linear probing) from the first 16
// bytes of a Key to an object's location. 32 bytes per slot and no
// per-entry allocation, so the index stays small and GC-friendly. It starts
// small and grows with the number of entries, up to maxEntries/0.85 slots
// (not rounded to a power of two: slots are chosen by multiply-shift).
// The full 32-byte key is stored in the record on disk and checked on every
// read, so a 128-bit prefix collision can only cause a miss, never wrong data.
type table struct {
	slots    []slot
	live     int
	dead     int // tombstones
	max      int // live entries allowed
	maxSlots int
}

type slot struct {
	k      [16]byte
	seg    uint32 // 0 empty, tombSeg deleted, else segment id
	off    uint32
	n      uint32 // payload length
	access uint32 // generation of the last access
}

const (
	tombSeg   = ^uint32(0)
	loadLimit = 0.9 // grow or clean up above this fill (live + tombstones)
)

func prefix(k Key) (p [16]byte) { copy(p[:], k[:16]); return }

func newTable(maxEntries int) *table {
	ms := max(16, int(float64(maxEntries)/0.85)+1)
	return &table{slots: make([]slot, min(ms, 1024)), max: maxEntries, maxSlots: ms}
}

func (t *table) home(p [16]byte) int {
	hi, _ := bits.Mul64(binary.LittleEndian.Uint64(p[:8]), uint64(len(t.slots)))
	return int(hi)
}

func (t *table) next(i int) int {
	if i++; i == len(t.slots) {
		return 0
	}
	return i
}

// find returns the slot holding p, or nil.
func (t *table) find(p [16]byte) *slot {
	for i, n := t.home(p), 0; n < len(t.slots); i, n = t.next(i), n+1 {
		s := &t.slots[i]
		if s.seg == 0 {
			return nil
		}
		if s.seg != tombSeg && s.k == p {
			return s
		}
	}
	return nil
}

// full reports whether another entry would exceed the entry limit.
func (t *table) full() bool { return t.live >= t.max }

// put inserts or replaces p. The caller checks full() first for new keys.
func (t *table) put(p [16]byte, v slot) {
	v.k = p
	if s := t.find(p); s != nil {
		*s = v
		return
	}
	if float64(t.live+t.dead+1) > loadLimit*float64(len(t.slots)) {
		size := len(t.slots)
		if float64(t.live+1) > 0.5*float64(size) && size < t.maxSlots {
			size = min(2*size, t.maxSlots)
		}
		t.resize(size)
	}
	for i := t.home(p); ; i = t.next(i) {
		s := &t.slots[i]
		if s.seg == 0 || s.seg == tombSeg {
			if s.seg == tombSeg {
				t.dead--
			}
			*s = v
			t.live++
			return
		}
	}
}

func (t *table) del(p [16]byte) (slot, bool) {
	s := t.find(p)
	if s == nil {
		return slot{}, false
	}
	old := *s
	*s = slot{seg: tombSeg}
	t.live--
	t.dead++
	return old, true
}

// reserve grows the table once so n entries fit without further resizing.
// Bulk loads need it: the snapshot lists entries in slot (hash) order, and
// inserting sorted keys into a table that keeps growing builds long probe
// runs (measured: 11.5 ms instead of 0.27 ms for 11,761 entries).
func (t *table) reserve(n int) {
	want := min(t.maxSlots, int(float64(n)/0.85)+1)
	if want > len(t.slots) {
		t.resize(want)
	}
}

// resize rebuilds the table with size slots, dropping tombstones.
func (t *table) resize(size int) {
	old := t.slots
	t.slots = make([]slot, size)
	t.live, t.dead = 0, 0
	for _, s := range old {
		if s.seg != 0 && s.seg != tombSeg {
			for i := t.home(s.k); ; i = t.next(i) {
				if t.slots[i].seg == 0 {
					t.slots[i] = s
					t.live++
					break
				}
			}
		}
	}
}

// each calls f for every live entry; f may modify the entry's fields other
// than k, or remove it by returning true.
func (t *table) each(f func(s *slot) (remove bool)) {
	for i := range t.slots {
		s := &t.slots[i]
		if s.seg == 0 || s.seg == tombSeg {
			continue
		}
		if f(s) {
			*s = slot{seg: tombSeg}
			t.live--
			t.dead++
		}
	}
}
