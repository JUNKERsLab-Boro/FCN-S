package store

import (
	"bufio"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"io"
	"os"
	"path/filepath"
	"time"
)

// Index snapshot (packs/index.fcsi): lets a pack store start without reading
// every segment. Written atomically (temporary file, fsync, rename, fsync of
// the directory) on Close and, at most once per SnapshotInterval, when a
// segment is sealed.
//
// Layout (little endian):
//
//	"FCSI" | version u32 | created unix ns i64 | segments u32 | entries u32
//	per segment (28 B): id u32 | size u64 | lastOff i64 | first header CRC u32 | last header CRC u32
//	per entry   (28 B): key prefix [16]byte | segment u32 | offset u32 | length u32
//	CRC-32C of everything above u32 | "FCSE"
//
// On open, a segment is trusted only if it still has at least the recorded
// size and its first and last recorded record headers have the recorded
// CRCs (two 52-byte reads). Its snapshot entries are then used and only the
// bytes appended after the snapshot are scanned. Segments that do not match,
// or are not in the snapshot, are scanned in full; entries of segments that
// no longer exist are dropped. A snapshot that fails its CRC, its version or
// its structure is ignored (full scan). Reads always re-check the record
// header, the full key and the SHA-256, so a wrong snapshot can cause misses
// but never wrong data.
//
// Known limit: deletions are replayed from tombstones only in scanned bytes;
// if a segment fails its check and is rescanned, an object deleted later
// (in a trusted segment) can come back. That is harmless for
// content-addressed data.
const (
	snapshotName    = "index.fcsi"
	snapshotTmpName = "index.fcsi.tmp"
	snapshotVersion = 1
	snapSegLen      = 28
	snapEntLen      = 28
	snapHeaderLen   = 4 + 4 + 8 + 4 + 4
)

var (
	snapMagic    = []byte("FCSI")
	snapEndMagic = []byte("FCSE")
	errSnapshot  = errors.New("store: index snapshot unusable")
)

type snapSeg struct {
	id                uint32
	size, lastOff     int64
	crcFirst, crcLast uint32
}

func headerCRC(f *os.File, off int64) (uint32, error) {
	if off < 0 {
		return 0, nil
	}
	var h [recordHeaderLen]byte
	if _, err := f.ReadAt(h[:], off); err != nil {
		return 0, err
	}
	return crc32.Checksum(h[:], castagnoli), nil
}

// writeSnapshot writes the index atomically. Caller holds p.mu.
func (p *Pack) writeSnapshot() error {
	start := time.Now()
	tmp := filepath.Join(p.dir, snapshotTmpName)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	crc := crc32.New(castagnoli)
	w := bufio.NewWriterSize(io.MultiWriter(f, crc), 1<<20)
	fail := func(err error) error { f.Close(); os.Remove(tmp); return err }

	var segs []snapSeg
	for _, id := range p.order {
		s := p.segs[id]
		cf, err := headerCRC(s.f, firstOff(s))
		if err != nil {
			return fail(err)
		}
		cl, err := headerCRC(s.f, s.lastOff)
		if err != nil {
			return fail(err)
		}
		segs = append(segs, snapSeg{id, s.size, s.lastOff, cf, cl})
	}
	var b [snapHeaderLen]byte
	copy(b[0:], snapMagic)
	binary.LittleEndian.PutUint32(b[4:], snapshotVersion)
	binary.LittleEndian.PutUint64(b[8:], uint64(time.Now().UnixNano()))
	binary.LittleEndian.PutUint32(b[16:], uint32(len(segs)))
	binary.LittleEndian.PutUint32(b[20:], uint32(p.idx.live))
	w.Write(b[:])
	var sb [snapSegLen]byte
	for _, s := range segs {
		binary.LittleEndian.PutUint32(sb[0:], s.id)
		binary.LittleEndian.PutUint64(sb[4:], uint64(s.size))
		binary.LittleEndian.PutUint64(sb[12:], uint64(s.lastOff))
		binary.LittleEndian.PutUint32(sb[20:], s.crcFirst)
		binary.LittleEndian.PutUint32(sb[24:], s.crcLast)
		w.Write(sb[:])
	}
	var eb [snapEntLen]byte
	n := 0
	p.idx.each(func(s *slot) bool {
		copy(eb[0:16], s.k[:])
		binary.LittleEndian.PutUint32(eb[16:], s.seg)
		binary.LittleEndian.PutUint32(eb[20:], s.off)
		binary.LittleEndian.PutUint32(eb[24:], s.n)
		w.Write(eb[:])
		n++
		return false
	})
	if err := w.Flush(); err != nil {
		return fail(err)
	}
	var t [8]byte
	binary.LittleEndian.PutUint32(t[0:], crc.Sum32())
	copy(t[4:], snapEndMagic)
	if _, err := f.Write(t[:]); err != nil {
		return fail(err)
	}
	if err := f.Sync(); err != nil {
		return fail(err)
	}
	fi, _ := f.Stat()
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, filepath.Join(p.dir, snapshotName)); err != nil {
		os.Remove(tmp)
		return err
	}
	syncDir(p.dir)
	p.lastSnapshot = time.Now()
	p.st.SnapshotWrites++
	if fi != nil {
		p.st.SnapshotBytes += uint64(fi.Size())
		p.st.LastSnapshotBytes = fi.Size()
	}
	p.st.SnapshotTime += time.Since(start)
	return nil
}

func firstOff(s *segment) int64 {
	if s.size == 0 {
		return -1
	}
	return 0
}

func syncDir(dir string) {
	if d, err := os.Open(dir); err == nil {
		d.Sync()
		d.Close()
	}
}

// readSnapshot validates the snapshot's CRC and structure (first pass) and
// returns its segment table and an iterator over its entries (second pass).
func readSnapshot(path string) ([]snapSeg, int, func(func(pk [16]byte, seg, off, n uint32)) error, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, 0, nil, err
	}
	size := fi.Size()
	if size < snapHeaderLen+8 {
		return nil, 0, nil, errSnapshot
	}
	// pass 1: CRC over everything before the trailer
	crc := crc32.New(castagnoli)
	if _, err := io.Copy(crc, io.NewSectionReader(f, 0, size-8)); err != nil {
		return nil, 0, nil, err
	}
	var t [8]byte
	if _, err := f.ReadAt(t[:], size-8); err != nil {
		return nil, 0, nil, err
	}
	if binary.LittleEndian.Uint32(t[:4]) != crc.Sum32() || string(t[4:]) != string(snapEndMagic) {
		return nil, 0, nil, errSnapshot
	}
	var h [snapHeaderLen]byte
	if _, err := f.ReadAt(h[:], 0); err != nil {
		return nil, 0, nil, err
	}
	if string(h[:4]) != string(snapMagic) || binary.LittleEndian.Uint32(h[4:]) != snapshotVersion {
		return nil, 0, nil, errSnapshot
	}
	nseg := int64(binary.LittleEndian.Uint32(h[16:]))
	nent := int64(binary.LittleEndian.Uint32(h[20:]))
	if snapHeaderLen+nseg*snapSegLen+nent*snapEntLen+8 != size {
		return nil, 0, nil, errSnapshot
	}
	segs := make([]snapSeg, nseg)
	sb := make([]byte, nseg*snapSegLen)
	if _, err := f.ReadAt(sb, snapHeaderLen); err != nil {
		return nil, 0, nil, err
	}
	for i := range segs {
		b := sb[i*snapSegLen:]
		segs[i] = snapSeg{binary.LittleEndian.Uint32(b[0:]), int64(binary.LittleEndian.Uint64(b[4:])),
			int64(binary.LittleEndian.Uint64(b[12:])), binary.LittleEndian.Uint32(b[20:]), binary.LittleEndian.Uint32(b[24:])}
		if segs[i].size < 0 || segs[i].lastOff >= segs[i].size || (segs[i].size > 0 && segs[i].lastOff < 0) {
			return nil, 0, nil, errSnapshot
		}
	}
	entStart := snapHeaderLen + nseg*snapSegLen
	iter := func(fn func(pk [16]byte, seg, off, n uint32)) error {
		g, err := os.Open(path)
		if err != nil {
			return err
		}
		defer g.Close()
		r := bufio.NewReaderSize(io.NewSectionReader(g, entStart, nent*snapEntLen), 1<<20)
		var eb [snapEntLen]byte
		for i := int64(0); i < nent; i++ {
			if _, err := io.ReadFull(r, eb[:]); err != nil {
				return err
			}
			var pk [16]byte
			copy(pk[:], eb[:16])
			fn(pk, binary.LittleEndian.Uint32(eb[16:]), binary.LittleEndian.Uint32(eb[20:]), binary.LittleEndian.Uint32(eb[24:]))
		}
		return nil
	}
	return segs, int(nent), iter, nil
}

// loadFromSnapshot applies a valid snapshot: entries of segments that pass
// their checks, then scans what was appended after it and every segment it
// does not cover. It returns false (with nothing applied) if the snapshot
// cannot be used at all.
func (p *Pack) loadFromSnapshot(ids []uint32, files map[uint32]*os.File, sizes map[uint32]int64) (bool, error) {
	segs, nent, iter, err := readSnapshot(filepath.Join(p.dir, snapshotName))
	if err != nil {
		return false, nil
	}
	p.idx.reserve(min(nent, p.cfg.IndexMaxEntries))
	trusted := map[uint32]snapSeg{}
	for _, s := range segs {
		f, ok := files[s.id]
		if !ok || sizes[s.id] < s.size {
			continue
		}
		if s.size > 0 {
			cf, err1 := headerCRC(f, 0)
			cl, err2 := headerCRC(f, s.lastOff)
			if err1 != nil || err2 != nil || cf != s.crcFirst || cl != s.crcLast {
				continue
			}
		}
		trusted[s.id] = s
	}
	for _, id := range ids {
		p.segs[id] = &segment{id: id, f: files[id], sealed: true, lastOff: -1}
		p.order = append(p.order, id)
	}
	if err := iter(func(pk [16]byte, seg, off, n uint32) {
		ts, ok := trusted[seg]
		if !ok || int64(off)+recordHeaderLen+int64(n) > ts.size || int(n) > p.cfg.MaxObject {
			return
		}
		if old := p.idx.find(pk); old != nil {
			p.dropLoc(*old)
		} else if p.idx.full() {
			return
		}
		p.idx.put(pk, slot{seg: seg, off: off, n: n})
		p.segs[seg].live += int64(n)
		p.live += int64(n)
	}); err != nil {
		// unreadable after validation: start over with a full scan
		p.resetIndex()
		return false, nil
	}
	verify := boolOr(p.cfg.VerifyOnOpen, true)
	for n, id := range ids {
		s := p.segs[id]
		size := sizes[id]
		from := int64(0)
		if ts, ok := trusted[id]; ok {
			from, s.size, s.lastOff = ts.size, ts.size, ts.lastOff
			p.st.SnapshotSegments++
		}
		if err := p.finishSegment(s, from, size, verify, n == len(ids)-1); err != nil {
			return true, err
		}
	}
	p.st.OpenMode = "snapshot"
	return true, nil
}

func (p *Pack) resetIndex() {
	p.idx = newTable(p.cfg.IndexMaxEntries)
	p.segs = make(map[uint32]*segment)
	p.order = nil
	p.live, p.disk = 0, 0
}
