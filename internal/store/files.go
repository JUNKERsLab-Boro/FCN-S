package store

import (
	"bytes"
	"container/list"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"
)

// Files stores each object as its own file, objects/<2 hex>/<64 hex>,
// written to tmp/ and renamed into place. It exists to compare against the
// pack store; recency is kept in RAM (and approximated by file modification
// times after a restart). Use OpenFiles.
type Files struct {
	cfg  Config
	obj  string
	tmp  string
	lock *dirLock

	mu      sync.Mutex
	lru     *list.List // front = most recent; values are *fileEntry
	byKey   map[Key]*list.Element
	ram     *ramCache
	disk    int64
	freeAt  time.Time
	freeVal int64
	st      Stats
	closed  bool
}

type fileEntry struct {
	k    Key
	size int64
}

var (
	objName = regexp.MustCompile(`^[0-9a-f]{64}$`)
	tmpName = regexp.MustCompile(`^obj-[0-9a-f]{16}\.tmp$`)
)

// OpenFiles opens or creates a file-per-object store in cfg.Dir.
func OpenFiles(cfg Config) (*Files, error) {
	cfg, err := cfg.withDefaults()
	if err != nil {
		return nil, err
	}
	start := time.Now()
	s := &Files{cfg: cfg, obj: filepath.Join(cfg.Dir, "objects"), tmp: filepath.Join(cfg.Dir, "tmp"),
		lru: list.New(), byKey: make(map[Key]*list.Element), ram: newRAMCache(cfg.RAMCacheBytes)}
	for _, d := range []string{s.obj, s.tmp} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	if s.lock, err = lockDir(cfg.Dir); err != nil {
		return nil, err
	}
	// incomplete writes from a crash: only our own temp-file names
	if ents, err := os.ReadDir(s.tmp); err == nil {
		for _, e := range ents {
			if e.Type().IsRegular() && tmpName.MatchString(e.Name()) {
				os.Remove(filepath.Join(s.tmp, e.Name()))
				s.st.RecoveredBytes++
			}
		}
	}
	type found struct {
		k     Key
		size  int64
		mtime time.Time
	}
	var all []found
	filepath.WalkDir(s.obj, func(path string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() || !objName.MatchString(d.Name()) {
			return nil
		}
		k, err := ParseKey(d.Name())
		if err != nil || filepath.Base(filepath.Dir(path)) != d.Name()[:2] {
			return nil
		}
		if fi, err := d.Info(); err == nil {
			all = append(all, found{k, fi.Size(), fi.ModTime()})
		}
		return nil
	})
	sort.Slice(all, func(i, j int) bool { return all[i].mtime.Before(all[j].mtime) })
	for _, f := range all {
		if len(s.byKey) >= cfg.IndexMaxEntries {
			break
		}
		s.byKey[f.k] = s.lru.PushFront(&fileEntry{f.k, f.size})
		s.disk += f.size
	}
	if !s.makeRoom(0) {
		s.lock.release()
		return nil, ErrNoSpace
	}
	s.st.OpenDuration = time.Since(start)
	return s, nil
}

func (s *Files) path(k Key) string {
	h := k.String()
	return filepath.Join(s.obj, h[:2], h)
}

func (s *Files) free() int64 {
	if time.Since(s.freeAt) >= s.cfg.FreeCheckInterval {
		if v, err := s.cfg.FreeSpace(s.obj); err == nil {
			s.freeVal, s.freeAt = v, time.Now()
		}
	}
	return s.freeVal
}

func (s *Files) makeRoom(need int64) bool {
	for {
		if s.disk+need <= s.cfg.MaxBytes && s.free()-need >= s.cfg.MinFreeBytes && len(s.byKey) < s.cfg.IndexMaxEntries {
			return true
		}
		back := s.lru.Back()
		if back == nil {
			return false
		}
		s.removeEntry(back.Value.(*fileEntry), true)
	}
}

func (s *Files) removeEntry(e *fileEntry, evict bool) {
	os.Remove(s.path(e.k))
	s.lru.Remove(s.byKey[e.k])
	delete(s.byKey, e.k)
	s.ram.remove(e.k)
	s.disk -= e.size
	s.freeVal += e.size
	if evict {
		s.st.Evictions++
		s.st.EvictedBytes += uint64(e.size)
	}
}

func (s *Files) Put(data []byte) (Key, error) {
	k := KeyOf(data)
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.closed:
		return k, ErrClosed
	case len(data) > s.cfg.MaxObject:
		s.st.Rejected++
		return k, ErrTooLarge
	}
	if e, ok := s.byKey[k]; ok {
		s.lru.MoveToFront(e)
		s.st.Duplicates++
		return k, nil
	}
	if !s.makeRoom(int64(len(data))) {
		s.st.Rejected++
		return k, ErrNoSpace
	}
	var rnd [8]byte
	rand.Read(rnd[:])
	tmp := filepath.Join(s.tmp, "obj-"+hex.EncodeToString(rnd[:])+".tmp")
	if err := writeFileSync(tmp, data, s.cfg.Sync == SyncAlways); err != nil {
		os.Remove(tmp)
		return k, err
	}
	dst := s.path(k)
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		os.Remove(tmp)
		return k, err
	}
	if err := os.Rename(tmp, dst); err != nil {
		os.Remove(tmp)
		return k, err
	}
	s.byKey[k] = s.lru.PushFront(&fileEntry{k, int64(len(data))})
	s.disk += int64(len(data))
	s.freeVal -= int64(len(data))
	s.st.Puts++
	s.st.PutBytes += uint64(len(data))
	if s.cfg.RAMCacheBytes > 0 && int64(len(data)) <= s.cfg.RAMCacheBytes/4 {
		s.ram.add(k, bytes.Clone(data))
	}
	return k, nil
}

func writeFileSync(path string, data []byte, sync bool) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if sync {
		if err := f.Sync(); err != nil {
			f.Close()
			return err
		}
	}
	return f.Close()
}

func (s *Files) Get(k Key) ([]byte, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	e, ok := s.byKey[k]
	if !ok {
		s.st.Misses++
		s.mu.Unlock()
		return nil, ErrNotFound
	}
	s.lru.MoveToFront(e)
	if data, ok := s.ram.get(k); ok {
		s.st.Hits++
		s.st.RAMHits++
		s.mu.Unlock()
		return data, nil
	}
	s.mu.Unlock()

	data, err := os.ReadFile(s.path(k))
	if err == nil && boolOr(s.cfg.VerifyHash, true) && sha256.Sum256(data) != k {
		err = ErrCorrupt
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.st.Misses++
		if cur, ok := s.byKey[k]; ok {
			if err == ErrCorrupt {
				s.st.Corrupt++
			}
			s.removeEntry(cur.Value.(*fileEntry), false)
		}
		if err != ErrCorrupt {
			err = ErrNotFound
		}
		return nil, err
	}
	s.st.Hits++
	s.ram.add(k, data)
	return data, nil
}

func (s *Files) Has(k Key) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.byKey[k]
	return ok && !s.closed
}

func (s *Files) Delete(k Key) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return ErrClosed
	}
	if e, ok := s.byKey[k]; ok {
		s.removeEntry(e.Value.(*fileEntry), false)
		s.st.Deletes++
	}
	return nil
}

func (s *Files) Stats() Stats {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.st
	st.Objects = len(s.byKey)
	st.DiskBytes = s.disk
	st.LiveBytes = s.disk
	st.RAMBytes = s.ram.bytes
	return st
}

func (s *Files) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		s.lock.release()
	}
	return nil
}

func (s *Files) Verify() (checked, removed int, err error) {
	s.mu.Lock()
	keys := make([]Key, 0, len(s.byKey))
	for k := range s.byKey {
		keys = append(keys, k)
	}
	s.mu.Unlock()
	for _, k := range keys {
		data, rerr := os.ReadFile(s.path(k))
		checked++
		if rerr == nil && sha256.Sum256(data) == k {
			continue
		}
		s.mu.Lock()
		if e, ok := s.byKey[k]; ok {
			s.removeEntry(e.Value.(*fileEntry), false)
			s.st.Corrupt++
			removed++
		}
		s.mu.Unlock()
	}
	return checked, removed, nil
}
