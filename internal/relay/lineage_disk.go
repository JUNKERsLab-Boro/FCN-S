package relay

import (
	"encoding/binary"
	"errors"
	"hash/crc32"
	"maps"
	"os"
	"path/filepath"
	"sync"

	"fcns/internal/store"
)

// The Lineage's frames are kept in a pack store so that an origin restarted
// with its cache still deltas against them. The store holds the bytes (one
// copy, content addressed, bounded and checked by the store itself); a small
// file maps chunk positions to keys. Both may be stale or lost after a
// crash: a missing or corrupt entry is a miss, and the origin then sends DATA.
//
// Position file (atomic replace): "FCLI" | version u32 | count u32 |
// entries [x i32, z i32, key [32]]*count | CRC-32C u32.
type lineageDisk struct {
	st   *store.Pack
	path string
	mu   sync.Mutex
	pos  map[chunkPos][32]byte
}

const (
	lineageMagic   = "FCLI"
	lineageVersion = 1
	lineageMaxPos  = 1 << 20 // positions remembered; beyond this new ones are not recorded
)

var errLineageCorrupt = errors.New("lineage: position file corrupt")

// AttachLineageDisk makes l persistent in dir, holding at most maxBytes of
// frames. Call before the origin serves. Returns an error if the store cannot
// be opened; the caller then runs memory-only.
func (l *Lineage) AttachLineageDisk(dir string, maxBytes int64) error {
	st, err := store.OpenPack(store.Config{Dir: dir, MaxBytes: maxBytes, MinFreeBytes: 512 << 20})
	if err != nil {
		return err
	}
	d := &lineageDisk{st: st, path: filepath.Join(dir, "lineage.fcli"), pos: map[chunkPos][32]byte{}}
	if pos, err := readLineagePos(d.path); err == nil {
		d.pos = pos
	}
	l.mu.Lock()
	l.disk = d
	l.mu.Unlock()
	return nil
}

// Save writes the position file. A failed save only costs restart deltas.
func (l *Lineage) Save() error {
	l.mu.Lock()
	d := l.disk
	l.mu.Unlock()
	if d == nil {
		return nil
	}
	d.mu.Lock()
	pos := maps.Clone(d.pos) // sessions record meanwhile: do not hold them up while the file is written
	d.mu.Unlock()
	return writeLineagePos(d.path, pos)
}

// Close releases the pack store after Save.
func (l *Lineage) Close() error {
	if err := l.Save(); err != nil {
		return err
	}
	l.mu.Lock()
	d := l.disk
	l.disk = nil
	l.mu.Unlock()
	if d == nil {
		return nil
	}
	return d.st.Close()
}

// fromDisk returns the frame of p from the pack store, nil if unavailable.
// Called with l.mu held; the store checks the hash of what it returns.
func (d *lineageDisk) fromDisk(p chunkPos) (key [32]byte, frame []byte, ok bool) {
	d.mu.Lock()
	k, found := d.pos[p]
	d.mu.Unlock()
	if !found {
		return key, nil, false
	}
	b, err := d.st.Get(store.Key(k))
	if err != nil {
		return key, nil, false
	}
	return k, b, true
}

func (d *lineageDisk) record(p chunkPos, key [32]byte, frame []byte) {
	if _, err := d.st.Put(frame); err != nil {
		return // store full or closed: memory only for this packet
	}
	d.mu.Lock()
	if _, ok := d.pos[p]; ok || len(d.pos) < lineageMaxPos {
		d.pos[p] = key
	}
	d.mu.Unlock()
}

func readLineagePos(path string) (map[chunkPos][32]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if len(b) < 4+4+4+4 || string(b[:4]) != lineageMagic || binary.LittleEndian.Uint32(b[4:]) != lineageVersion {
		return nil, errLineageCorrupt
	}
	body, sum := b[:len(b)-4], binary.LittleEndian.Uint32(b[len(b)-4:])
	n := int(binary.LittleEndian.Uint32(b[8:]))
	if crc32.Checksum(body, castagnoli) != sum || len(body) != 12+40*n {
		return nil, errLineageCorrupt
	}
	m := make(map[chunkPos][32]byte, n)
	for i := 0; i < n; i++ {
		e := body[12+40*i:]
		var k [32]byte
		copy(k[:], e[8:40])
		m[chunkPos{int32(binary.LittleEndian.Uint32(e)), int32(binary.LittleEndian.Uint32(e[4:]))}] = k
	}
	return m, nil
}

func writeLineagePos(path string, m map[chunkPos][32]byte) error {
	b := make([]byte, 12, 12+40*len(m)+4)
	copy(b, lineageMagic)
	binary.LittleEndian.PutUint32(b[4:], lineageVersion)
	binary.LittleEndian.PutUint32(b[8:], uint32(len(m)))
	for p, k := range m {
		var e [40]byte
		binary.LittleEndian.PutUint32(e[:], uint32(p.x))
		binary.LittleEndian.PutUint32(e[4:], uint32(p.z))
		copy(e[8:], k[:])
		b = append(b, e[:]...)
	}
	b = binary.LittleEndian.AppendUint32(b, crc32.Checksum(b, castagnoli))
	tmp := path + ".tmp"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := f.Write(b); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
