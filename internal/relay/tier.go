package relay

import (
	"container/list"
	"sync"

	"fcns/internal/wire"
)

// The cache tiers, from the player's connection outwards:
//
//	L1  slots   per tunnel connection, both ends keep the last wire.L1Slots
//	            objects sent in full on it (same order, no messages), so a chunk
//	            sent again on the same connection costs a few bytes
//	L2  RAM     shared by all connections: at the gateway the store's RAM cache,
//	            at the origin the lineage below (the latest packet of each chunk,
//	            the base for deltas)
//	L3  disk    the gateway's persistent pack store and the origin's known set,
//	            kept across restarts
//
// Every tier holds content-addressed bytes (key = SHA-256), so a tier can lose
// or evict anything at any time: the result is a WANT and a full resend, never
// different bytes.

type chunkPos struct{ x, z int32 }

type lineageEntry struct {
	p     chunkPos
	key   [32]byte
	frame []byte
}

// Lineage keeps the most recent chunk packet of each chunk position, up to a
// byte budget (least recently used positions go first). Not keyed by
// dimension: a delta against the wrong base is only less efficient, never
// wrong, because the gateway checks the hash of the result.
type Lineage struct {
	mu    sync.Mutex
	max   int64
	bytes int64
	ll    *list.List
	m     map[chunkPos]*list.Element
	disk  *lineageDisk // optional persistent copy (AttachLineageDisk)
	// counters
	Hits, Misses, Evicted uint64
	DiskHits, DiskPuts    uint64
}

func NewLineage(maxBytes int64) *Lineage {
	return &Lineage{max: maxBytes, ll: list.New(), m: make(map[chunkPos]*list.Element)}
}

// Get returns the stored packet for p.
func (l *Lineage) Get(p chunkPos) (key [32]byte, frame []byte, ok bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, found := l.m[p]
	if !found {
		if l.disk != nil {
			if k, f, ok := l.disk.fromDisk(p); ok && int64(len(f)) <= l.max/8 {
				l.DiskHits++
				l.Hits++
				l.putLocked(p, k, f)
				return k, f, true
			}
		}
		l.Misses++
		return key, nil, false
	}
	l.ll.MoveToFront(e)
	l.Hits++
	en := e.Value.(*lineageEntry)
	return en.key, en.frame, true
}

// Put records frame (kept, not copied) as the latest packet of p.
func (l *Lineage) Put(p chunkPos, key [32]byte, frame []byte) {
	if l.max <= 0 || int64(len(frame)) > l.max/8 {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.disk != nil {
		l.DiskPuts++
		l.disk.record(p, key, frame)
	}
	l.putLocked(p, key, frame)
}

// putLocked is Put without the disk copy; l.mu must be held.
func (l *Lineage) putLocked(p chunkPos, key [32]byte, frame []byte) {
	if e, ok := l.m[p]; ok {
		en := e.Value.(*lineageEntry)
		l.bytes += int64(len(frame)) - int64(len(en.frame))
		en.key, en.frame = key, frame
		l.ll.MoveToFront(e)
	} else {
		l.m[p] = l.ll.PushFront(&lineageEntry{p, key, frame})
		l.bytes += int64(len(frame))
	}
	for l.bytes > l.max {
		last := l.ll.Back()
		en := last.Value.(*lineageEntry)
		l.bytes -= int64(len(en.frame))
		delete(l.m, en.p)
		l.ll.Remove(last)
		l.Evicted++
	}
}

// Bytes reports the memory held.
func (l *Lineage) Bytes() int64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.bytes
}

// slotTable is one end's L1 table. Both ends call add for every object sent
// in full on the connection, in stream order, so slot numbers agree without
// any message. Not safe for concurrent use.
type slotTable struct {
	next uint64
	keys [wire.L1Slots][32]byte
	ns   [wire.L1Slots]int32
	used [wire.L1Slots]bool
	idx  map[[32]byte]uint64 // origin side only (nil at the gateway)
}

func newSlotTable(origin bool) *slotTable {
	t := &slotTable{}
	if origin {
		t.idx = make(map[[32]byte]uint64)
	}
	return t
}

func (t *slotTable) add(key [32]byte, n int) {
	s := t.next % wire.L1Slots
	t.next++
	if t.idx != nil && t.used[s] && t.idx[t.keys[s]] == s {
		delete(t.idx, t.keys[s])
	}
	t.keys[s], t.ns[s], t.used[s] = key, int32(n), true
	if t.idx != nil {
		t.idx[key] = s
	}
}

// lookup (origin) returns the slot currently holding key.
func (t *slotTable) lookup(key [32]byte) (uint64, bool) {
	s, ok := t.idx[key]
	if !ok || !t.used[s] || t.keys[s] != key {
		return 0, false
	}
	return s, true
}

// resolve (gateway) returns the key and length in slot s if its tag matches.
func (t *slotTable) resolve(s uint64, tag [4]byte) (key [32]byte, n int, ok bool) {
	if s >= wire.L1Slots || !t.used[s] {
		return key, 0, false
	}
	k := t.keys[s]
	if [4]byte(k[:4]) != tag {
		return key, 0, false
	}
	return k, int(t.ns[s]), true
}
