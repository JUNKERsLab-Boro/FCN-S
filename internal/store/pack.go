package store

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"
)

// Record layout (little endian), 52-byte header followed by the payload:
//
//	magic u32 "FCS1" | version u8 | kind u8 | reserved u16 | length u32 |
//	payload CRC-32C u32 | key [32]byte | header CRC-32C u32 (over the 48 bytes before it)
//
// kind 1 is an object, kind 2 a tombstone (length 0) written by Delete.
const (
	recordHeaderLen = 52
	recordVersion   = 1
	kindObject      = 1
	kindTomb        = 2
)

var (
	recordMagic = binary.LittleEndian.Uint32([]byte("FCS1"))
	castagnoli  = crc32.MakeTable(crc32.Castagnoli)
	segName     = regexp.MustCompile(`^([0-9]{8})\.pack$`)
)

type segment struct {
	id      uint32
	f       *os.File
	size    int64 // bytes of valid records
	live    int64 // payload bytes of indexed objects
	sealed  bool
	sealGen uint32 // access generation when sealed
	lastOff int64  // offset of the last record, -1 if none
}

// Pack is the segment-file store. Use OpenPack.
type Pack struct {
	cfg  Config
	dir  string
	lock *dirLock

	mu      sync.Mutex
	idx     *table
	segs    map[uint32]*segment
	order   []uint32 // segment ids, oldest first; the last one is active
	ram     *ramCache
	gen     uint32
	disk    int64
	live    int64
	freeAt  time.Time
	freeVal int64
	st      Stats
	closed  bool

	lastSnapshot time.Time
}

func segPath(dir string, id uint32) string { return filepath.Join(dir, fmt.Sprintf("%08d.pack", id)) }

// OpenPack opens or creates a pack store in cfg.Dir and restores its index
// from the segment files.
func OpenPack(cfg Config) (*Pack, error) {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	dir := filepath.Join(cfg.Dir, "packs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lk, err := lockDir(cfg.Dir)
	if err != nil {
		return nil, err
	}
	p := &Pack{cfg: cfg, dir: dir, lock: lk, idx: newTable(cfg.IndexMaxEntries),
		segs: make(map[uint32]*segment), ram: newRAMCache(cfg.RAMCacheBytes), gen: 1}
	if err := p.load(); err != nil {
		p.closeFiles()
		lk.release()
		return nil, err
	}
	if p.active() == nil || p.active().size >= cfg.SegmentBytes {
		if err := p.rotate(); err != nil {
			p.closeFiles()
			lk.release()
			return nil, err
		}
	}
	// a smaller MaxBytes than before, or less free disk: evict now
	if !p.makeRoom(0) {
		p.closeFiles()
		lk.release()
		return nil, ErrNoSpace
	}
	p.st.OpenDuration = time.Since(start)
	return p, nil
}

func (p *Pack) active() *segment {
	if len(p.order) == 0 {
		return nil
	}
	return p.segs[p.order[len(p.order)-1]]
}

// load restores the index: from the snapshot (plus what was appended after
// it) when it is usable, otherwise by scanning every segment, oldest first.
// A record that fails its checks ends its segment's valid data: the last
// segment is truncated there (a torn write), an older one keeps its prefix.
func (p *Pack) load() error {
	ents, err := os.ReadDir(p.dir)
	if err != nil {
		return err
	}
	var ids []uint32
	for _, e := range ents {
		if m := segName.FindStringSubmatch(e.Name()); m != nil && e.Type().IsRegular() {
			var id uint32
			fmt.Sscanf(m[1], "%d", &id)
			if id > 0 {
				ids = append(ids, id)
			}
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	files := make(map[uint32]*os.File, len(ids))
	sizes := make(map[uint32]int64, len(ids))
	closeAll := func() {
		for _, g := range files {
			g.Close()
		}
	}
	for _, id := range ids {
		f, err := os.OpenFile(segPath(p.dir, id), os.O_RDWR, 0o600)
		if err != nil {
			closeAll()
			return err
		}
		fi, err := f.Stat()
		if err != nil {
			f.Close()
			closeAll()
			return err
		}
		files[id], sizes[id] = f, fi.Size()
	}
	os.Remove(filepath.Join(p.dir, snapshotTmpName)) // an interrupted snapshot write
	if boolOr(p.cfg.IndexSnapshot, true) {
		if ok, err := p.loadFromSnapshot(ids, files, sizes); ok || err != nil {
			return err
		}
	}
	p.resetIndex()
	verify := boolOr(p.cfg.VerifyOnOpen, true)
	for n, id := range ids {
		s := &segment{id: id, f: files[id], sealed: true, lastOff: -1}
		p.segs[id] = s
		p.order = append(p.order, id)
		if err := p.finishSegment(s, 0, sizes[id], verify, n == len(ids)-1); err != nil {
			return err
		}
	}
	p.st.OpenMode = "scan"
	return nil
}

// finishSegment scans s from offset from to size and settles its size,
// truncating a torn tail when it is the last segment.
func (p *Pack) finishSegment(s *segment, from, size int64, verify, last bool) error {
	valid, bad := p.scan(s, from, size, verify)
	s.size = valid
	p.st.ScannedBytes += uint64(valid - from)
	if valid < size {
		p.st.RecoveredBytes += uint64(size - valid)
		if bad {
			p.st.Corrupt++
		}
		if last {
			if err := s.f.Truncate(valid); err != nil {
				return err
			}
		}
	}
	p.disk += size
	if last {
		p.disk -= size - valid
		s.sealed = false
	}
	return nil
}

// scan indexes the records of s; it returns the length of the valid prefix
// and whether it stopped at a damaged record (rather than a clean end).
func (p *Pack) scan(s *segment, from, size int64, verify bool) (int64, bool) {
	r := bufio.NewReaderSize(io.NewSectionReader(s.f, from, size-from), 1<<20)
	var hdr [recordHeaderLen]byte
	var buf []byte
	off := from
	for off < size {
		if size-off < recordHeaderLen {
			return off, true
		}
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			return off, true
		}
		kind, n, sum, key, ok := parseHeader(hdr[:])
		if !ok || n > p.cfg.MaxObject || off+recordHeaderLen+int64(n) > size {
			return off, true
		}
		if verify || kind == kindObject {
			if cap(buf) < n {
				buf = make([]byte, n)
			}
			buf = buf[:n]
			if _, err := io.ReadFull(r, buf); err != nil {
				return off, true
			}
			if verify && crc32.Checksum(buf, castagnoli) != sum {
				return off, true
			}
		}
		pk := prefix(key)
		switch kind {
		case kindObject:
			if old := p.idx.find(pk); old != nil {
				p.dropLoc(*old)
			} else if p.idx.full() {
				break // the index is smaller than the data: the rest is dead space
			}
			p.idx.put(pk, slot{seg: s.id, off: uint32(off), n: uint32(n)})
			s.live += int64(n)
			p.live += int64(n)
		case kindTomb:
			if old, ok := p.idx.del(pk); ok {
				p.dropLoc(old)
			}
		}
		s.lastOff = off
		off += recordHeaderLen + int64(n)
	}
	return off, false
}

// dropLoc subtracts an entry's bytes from its segment's live count.
func (p *Pack) dropLoc(s slot) {
	if seg := p.segs[s.seg]; seg != nil {
		seg.live -= int64(s.n)
	}
	p.live -= int64(s.n)
}

func parseHeader(h []byte) (kind byte, n int, sum uint32, key Key, ok bool) {
	if binary.LittleEndian.Uint32(h[0:]) != recordMagic || h[4] != recordVersion {
		return
	}
	if crc32.Checksum(h[:48], castagnoli) != binary.LittleEndian.Uint32(h[48:]) {
		return
	}
	kind = h[5]
	if kind != kindObject && kind != kindTomb {
		return
	}
	n = int(binary.LittleEndian.Uint32(h[8:]))
	if kind == kindTomb && n != 0 {
		return
	}
	sum = binary.LittleEndian.Uint32(h[12:])
	copy(key[:], h[16:48])
	return kind, n, sum, key, true
}

func putHeader(h []byte, kind byte, k Key, payload []byte) {
	binary.LittleEndian.PutUint32(h[0:], recordMagic)
	h[4], h[5], h[6], h[7] = recordVersion, kind, 0, 0
	binary.LittleEndian.PutUint32(h[8:], uint32(len(payload)))
	binary.LittleEndian.PutUint32(h[12:], crc32.Checksum(payload, castagnoli))
	copy(h[16:48], k[:])
	binary.LittleEndian.PutUint32(h[48:], crc32.Checksum(h[:48], castagnoli))
}

func (p *Pack) nextGen() uint32 {
	p.gen++
	if p.gen == 0 {
		p.gen = 1
	}
	return p.gen
}

// free returns the filesystem's free bytes, re-reading at most once per
// FreeCheckInterval; between readings it is adjusted by our own writes.
func (p *Pack) free() int64 {
	if time.Since(p.freeAt) >= p.cfg.FreeCheckInterval {
		if v, err := p.cfg.FreeSpace(p.dir); err == nil {
			p.freeVal = v
			p.freeAt = time.Now()
		}
	}
	return p.freeVal
}

// makeRoom evicts until need more bytes fit within MaxBytes and above
// MinFreeBytes. It returns false if that is impossible.
func (p *Pack) makeRoom(need int64) bool {
	for {
		if p.disk+need <= p.cfg.MaxBytes && p.free()-need >= p.cfg.MinFreeBytes {
			return true
		}
		if !p.evictOldest() {
			return false
		}
	}
}

// rotate seals the active segment and starts a new one.
func (p *Pack) rotate() error {
	var id uint32 = 1
	if a := p.active(); a != nil {
		if err := p.seal(a); err != nil {
			return err
		}
		id = a.id + 1
	}
	f, err := os.OpenFile(segPath(p.dir, id), os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	p.segs[id] = &segment{id: id, f: f, lastOff: -1}
	p.order = append(p.order, id)
	if id > 1 && p.snapshotDue() {
		if err := p.writeSnapshot(); err != nil {
			p.st.SnapshotErrors++
		}
	}
	return nil
}

// snapshotDue: snapshots are on, periodic ones are allowed and the last one
// is at least SnapshotInterval old.
func (p *Pack) snapshotDue() bool {
	return boolOr(p.cfg.IndexSnapshot, true) && p.cfg.SnapshotInterval > 0 &&
		time.Since(p.lastSnapshot) >= p.cfg.SnapshotInterval
}

// Snapshot writes the index snapshot now.
func (p *Pack) Snapshot() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrClosed
	}
	return p.writeSnapshot()
}

func (p *Pack) seal(s *segment) error {
	if s.sealed {
		return nil
	}
	if p.cfg.Sync != SyncNever {
		if err := s.f.Sync(); err != nil {
			return err
		}
	}
	s.sealed = true
	s.sealGen = p.gen
	return nil
}

// appendRecord writes one record to the active segment (rotating if it is
// full) and returns its location. It does not check the limits.
func (p *Pack) appendRecord(kind byte, k Key, payload []byte) (*segment, int64, error) {
	need := int64(recordHeaderLen + len(payload))
	if a := p.active(); a.size+need > p.cfg.SegmentBytes {
		if err := p.rotate(); err != nil {
			return nil, 0, err
		}
	}
	a := p.active()
	buf := make([]byte, need)
	putHeader(buf, kind, k, payload)
	copy(buf[recordHeaderLen:], payload)
	if _, err := a.f.WriteAt(buf, a.size); err != nil {
		a.f.Truncate(a.size) // drop a partial record
		return nil, 0, err
	}
	if p.cfg.Sync == SyncAlways {
		if err := a.f.Sync(); err != nil {
			return nil, 0, err
		}
	}
	off := a.size
	a.lastOff = off
	a.size += need
	p.disk += need
	p.freeVal -= need
	return a, off, nil
}

// evictOldest removes the oldest segment. Objects accessed since it was
// sealed are copied forward, most recent first, up to HotCopyFraction of
// its size; the rest leave the cache. It returns false if nothing can go.
func (p *Pack) evictOldest() bool {
	if len(p.order) == 0 {
		return false
	}
	if len(p.order) == 1 {
		if p.active().size == 0 {
			return false
		}
		if err := p.rotate(); err != nil {
			return false
		}
	}
	v := p.segs[p.order[0]]
	type cand struct {
		p      [16]byte
		access uint32
		off    uint32
		n      uint32
	}
	var hot []cand
	p.idx.each(func(s *slot) bool {
		if s.seg != v.id {
			return false
		}
		if s.access != 0 && s.access > v.sealGen {
			hot = append(hot, cand{s.k, s.access, s.off, s.n})
			return false
		}
		p.st.Evictions++
		p.st.EvictedBytes += uint64(s.n)
		p.live -= int64(s.n)
		return true
	})
	sort.Slice(hot, func(i, j int) bool { return hot[i].access > hot[j].access })
	budget := int64(p.cfg.HotCopyFraction * float64(v.size))
	for _, c := range hot {
		moved := false
		if need := int64(recordHeaderLen + c.n); need <= budget {
			if data, k, err := readRecord(v.f, int64(c.off), int(c.n)); err == nil && prefix(k) == c.p {
				if a, off, err := p.appendRecord(kindObject, k, data); err == nil {
					p.idx.put(c.p, slot{seg: a.id, off: uint32(off), n: c.n, access: c.access})
					a.live += int64(c.n)
					budget -= need
					p.st.HotCopies++
					moved = true
				}
			}
		}
		if !moved {
			p.idx.del(c.p)
			p.st.Evictions++
			p.st.EvictedBytes += uint64(c.n)
			p.live -= int64(c.n)
		}
	}
	v.f.Close()
	os.Remove(segPath(p.dir, v.id)) // a file this store created, inside its own directory
	p.disk -= v.size
	p.freeVal += v.size
	delete(p.segs, v.id)
	p.order = p.order[1:]
	return true
}

// readRecord reads and checks one object record (header, CRC).
func readRecord(f *os.File, off int64, n int) ([]byte, Key, error) {
	buf := make([]byte, recordHeaderLen+n)
	if _, err := f.ReadAt(buf, off); err != nil {
		return nil, Key{}, err
	}
	kind, ln, sum, k, ok := parseHeader(buf[:recordHeaderLen])
	data := buf[recordHeaderLen:]
	if !ok || kind != kindObject || ln != n || crc32.Checksum(data, castagnoli) != sum {
		return nil, k, ErrCorrupt
	}
	return data, k, nil
}

func (p *Pack) Put(data []byte) (Key, error) { return p.PutKey(KeyOf(data), data) }

// PutKey is Put for a caller that has just checked that k is KeyOf(data).
func (p *Pack) PutKey(k Key, data []byte) (Key, error) {
	if len(data) > p.cfg.MaxObject {
		p.mu.Lock()
		p.st.Rejected++
		p.mu.Unlock()
		return k, ErrTooLarge
	}
	pk := prefix(k)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return k, ErrClosed
	}
	if s := p.idx.find(pk); s != nil {
		s.access = p.nextGen()
		p.st.Duplicates++
		return k, nil
	}
	for p.idx.full() {
		if !p.evictOldest() {
			p.st.Rejected++
			return k, ErrNoSpace
		}
	}
	if !p.makeRoom(int64(recordHeaderLen + len(data))) {
		p.st.Rejected++
		return k, ErrNoSpace
	}
	a, off, err := p.appendRecord(kindObject, k, data)
	if err != nil {
		return k, err
	}
	p.idx.put(pk, slot{seg: a.id, off: uint32(off), n: uint32(len(data)), access: p.nextGen()})
	a.live += int64(len(data))
	p.live += int64(len(data))
	p.st.Puts++
	p.st.PutBytes += uint64(len(data))
	if p.cfg.RAMCacheBytes > 0 && int64(len(data)) <= p.cfg.RAMCacheBytes/4 {
		p.ram.add(k, bytes.Clone(data))
	}
	return k, nil
}

func (p *Pack) Get(k Key) ([]byte, error) {
	d, _, err := p.GetTier(k)
	return d, err
}

// GetTier is Get that also says which tier answered: TierRAM or TierDisk.
func (p *Pack) GetTier(k Key) ([]byte, int, error) {
	pk := prefix(k)
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil, 0, ErrClosed
	}
	s := p.idx.find(pk)
	if s == nil {
		// evicted from disk: the RAM copy goes too, so Get agrees with Has
		// and hit rates reflect the disk cache
		p.ram.remove(k)
	} else if data, ok := p.ram.get(k); ok {
		s.access = p.nextGen()
		p.st.Hits++
		p.st.RAMHits++
		p.mu.Unlock()
		return data, TierRAM, nil
	}
	if s == nil {
		p.st.Misses++
		p.mu.Unlock()
		return nil, 0, ErrNotFound
	}
	s.access = p.nextGen()
	loc := *s
	seg := p.segs[loc.seg]
	p.mu.Unlock()

	var data []byte
	var gotKey Key
	err := ErrNotFound
	if seg != nil {
		data, gotKey, err = readRecord(seg.f, int64(loc.off), int(loc.n))
		if err == nil && gotKey != k {
			err = ErrNotFound // another key with the same 128-bit prefix
		} else if err == nil && boolOr(p.cfg.VerifyHash, true) && sha256.Sum256(data) != k {
			err = ErrCorrupt
		} else if err != nil && !errors.Is(err, ErrCorrupt) {
			err = ErrNotFound // the segment was evicted meanwhile
		}
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if err != nil {
		p.st.Misses++
		if errors.Is(err, ErrCorrupt) {
			p.st.Corrupt++
			if cur := p.idx.find(pk); cur != nil && cur.seg == loc.seg && cur.off == loc.off {
				p.idx.del(pk)
				p.dropLoc(loc)
			}
		}
		return nil, 0, err
	}
	p.st.Hits++
	p.ram.add(k, data)
	return data, TierDisk, nil
}

func (p *Pack) Has(k Key) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return !p.closed && p.idx.find(prefix(k)) != nil
}

// Delete removes k and appends a tombstone so it stays deleted after a
// restart (best effort: without room for the tombstone the object may come
// back, which is harmless for content-addressed data).
func (p *Pack) Delete(k Key) error {
	pk := prefix(k)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return ErrClosed
	}
	p.ram.remove(k)
	old, ok := p.idx.del(pk)
	if !ok {
		return nil
	}
	p.dropLoc(old)
	p.st.Deletes++
	if p.makeRoom(recordHeaderLen) {
		_, _, err := p.appendRecord(kindTomb, k, nil)
		return err
	}
	return nil
}

func (p *Pack) Stats() Stats {
	p.mu.Lock()
	defer p.mu.Unlock()
	st := p.st
	st.Objects = p.idx.live
	st.DiskBytes = p.disk
	st.LiveBytes = p.live
	st.Segments = len(p.order)
	st.IndexCap = len(p.idx.slots)
	st.RAMBytes = p.ram.bytes
	return st
}

func (p *Pack) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil
	}
	p.closed = true
	var err error
	if a := p.active(); a != nil && p.cfg.Sync != SyncNever {
		err = a.f.Sync()
	}
	if err == nil && boolOr(p.cfg.IndexSnapshot, true) {
		err = p.writeSnapshot()
	}
	p.closeFiles()
	p.lock.release()
	return err
}

func (p *Pack) closeFiles() {
	for _, s := range p.segs {
		s.f.Close()
	}
}

func (p *Pack) Verify() (checked, removed int, err error) {
	p.mu.Lock()
	type loc struct {
		p   [16]byte
		seg uint32
		off uint32
		n   uint32
	}
	var all []loc
	p.idx.each(func(s *slot) bool { all = append(all, loc{s.k, s.seg, s.off, s.n}); return false })
	p.mu.Unlock()
	for _, l := range all {
		p.mu.Lock()
		seg := p.segs[l.seg]
		p.mu.Unlock()
		if seg == nil {
			continue // evicted meanwhile
		}
		data, k, rerr := readRecord(seg.f, int64(l.off), int(l.n))
		checked++
		if rerr == nil && prefix(k) == l.p && sha256.Sum256(data) == k {
			continue
		}
		p.mu.Lock()
		if cur := p.idx.find(l.p); cur != nil && cur.seg == l.seg && cur.off == l.off {
			p.idx.del(l.p)
			p.dropLoc(slot{seg: l.seg, n: l.n})
			p.st.Corrupt++
			removed++
		}
		p.mu.Unlock()
	}
	return checked, removed, nil
}
