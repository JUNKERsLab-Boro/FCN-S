package store

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
)

// plentyFree pretends the filesystem has 1 TiB free.
func plentyFree(string) (int64, error) { return 1 << 40, nil }

func testConfig(t *testing.T) Config {
	return Config{Dir: t.TempDir(), MaxBytes: 64 << 20, MinFreeBytes: 1, SegmentBytes: 1 << 20,
		MaxObject: 256 << 10, RAMCacheBytes: 1 << 20, FreeSpace: plentyFree}
}

type opener func(Config) (Store, error)

var openers = map[string]opener{
	"pack":  func(c Config) (Store, error) { return OpenPack(c) },
	"files": func(c Config) (Store, error) { return OpenFiles(c) },
}

func forEach(t *testing.T, f func(t *testing.T, open opener)) {
	for name, o := range openers {
		t.Run(name, func(t *testing.T) { f(t, o) })
	}
}

func mustOpen(t *testing.T, open opener, c Config) Store {
	t.Helper()
	s, err := open(c)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// object i of a test set: distinct, 1..maxLen bytes, deterministic
func object(i, maxLen int) []byte {
	r := rand.New(rand.NewSource(int64(i) + 1))
	b := make([]byte, 1+r.Intn(maxLen))
	r.Read(b)
	return b
}

func TestPutGetRoundTrip(t *testing.T) {
	forEach(t, func(t *testing.T, open opener) {
		s := mustOpen(t, open, testConfig(t))
		defer s.Close()
		keys := map[Key][]byte{}
		for i := 0; i < 300; i++ {
			d := object(i, 9000)
			k, err := s.Put(d)
			if err != nil {
				t.Fatal(err)
			}
			if k != KeyOf(d) {
				t.Fatal("key is not the SHA-256 of the content")
			}
			keys[k] = d
		}
		for k, want := range keys {
			got, err := s.Get(k)
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("get %s: %v", k, err)
			}
		}
		if _, err := s.Get(KeyOf([]byte("absent"))); !errors.Is(err, ErrNotFound) {
			t.Fatalf("absent key: %v", err)
		}
		st := s.Stats()
		if st.Objects != 300 || st.Puts != 300 || st.Hits != 300 || st.Misses != 1 {
			t.Fatalf("stats %+v", st)
		}
	})
}

func TestDuplicatePutStoresOnce(t *testing.T) {
	forEach(t, func(t *testing.T, open opener) {
		s := mustOpen(t, open, testConfig(t))
		defer s.Close()
		d := object(1, 5000)
		for i := 0; i < 5; i++ {
			if _, err := s.Put(d); err != nil {
				t.Fatal(err)
			}
		}
		st := s.Stats()
		if st.Puts != 1 || st.Duplicates != 4 || st.Objects != 1 {
			t.Fatalf("stats %+v", st)
		}
	})
}

func TestRestartRestoresCache(t *testing.T) {
	forEach(t, func(t *testing.T, open opener) {
		c := testConfig(t)
		s := mustOpen(t, open, c)
		var keys []Key
		for i := 0; i < 500; i++ {
			k, err := s.Put(object(i, 9000))
			if err != nil {
				t.Fatal(err)
			}
			keys = append(keys, k)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
		s = mustOpen(t, open, c)
		defer s.Close()
		if n := s.Stats().Objects; n != 500 {
			t.Fatalf("restored %d objects, want 500", n)
		}
		for i, k := range keys {
			got, err := s.Get(k)
			if err != nil || !bytes.Equal(got, object(i, 9000)) {
				t.Fatalf("object %d after restart: %v", i, err)
			}
		}
	})
}

func TestSecondOpenIsRefused(t *testing.T) {
	forEach(t, func(t *testing.T, open opener) {
		c := testConfig(t)
		s := mustOpen(t, open, c)
		defer s.Close()
		if _, err := open(c); !errors.Is(err, ErrLocked) {
			t.Fatalf("second open: %v", err)
		}
	})
}

func TestTooLargeRejected(t *testing.T) {
	forEach(t, func(t *testing.T, open opener) {
		c := testConfig(t)
		s := mustOpen(t, open, c)
		defer s.Close()
		if _, err := s.Put(make([]byte, c.MaxObject+1)); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("got %v", err)
		}
	})
}

// The cache never exceeds MaxBytes; the oldest objects go first.
func TestCapacityLimitEvictsOldest(t *testing.T) {
	forEach(t, func(t *testing.T, open opener) {
		c := testConfig(t)
		c.MaxBytes, c.SegmentBytes, c.MaxObject = 4<<20, 256<<10, 64<<10
		s := mustOpen(t, open, c)
		defer s.Close()
		var keys []Key
		for i := 0; i < 3000; i++ { // ~12 MiB of 4 KiB objects
			k, err := s.Put(bytes.Repeat([]byte{byte(i), byte(i >> 8)}, 2048))
			if err != nil {
				t.Fatal(err)
			}
			keys = append(keys, k)
			if st := s.Stats(); st.DiskBytes > c.MaxBytes {
				t.Fatalf("disk %d > max %d after %d puts", st.DiskBytes, c.MaxBytes, i+1)
			}
		}
		if s.Has(keys[0]) || !s.Has(keys[len(keys)-1]) {
			t.Fatal("oldest object kept or newest lost")
		}
		if st := s.Stats(); st.Evictions == 0 {
			t.Fatalf("no evictions: %+v", st)
		}
	})
}

// Below the free-space floor nothing is written and Put reports ErrNoSpace.
func TestFreeSpaceFloor(t *testing.T) {
	forEach(t, func(t *testing.T, open opener) {
		c := testConfig(t)
		free := int64(10 << 20)
		var mu sync.Mutex
		c.FreeSpace = func(string) (int64, error) { mu.Lock(); defer mu.Unlock(); return free, nil }
		c.FreeCheckInterval = 1 // re-read every time
		c.MinFreeBytes = 8 << 20
		s := mustOpen(t, open, c)
		defer s.Close()
		if _, err := s.Put(make([]byte, 200<<10)); err != nil {
			t.Fatalf("200 KiB with 2 MiB headroom: %v", err)
		}
		mu.Lock()
		free = 8<<20 + 100 // the disk filled up from elsewhere
		mu.Unlock()
		before := s.Stats().DiskBytes
		_, err := s.Put(object(7, 200000))
		if !errors.Is(err, ErrNoSpace) && s.Stats().DiskBytes > before {
			t.Fatalf("wrote below the floor: %v", err)
		}
		if st := s.Stats(); st.Rejected == 0 && st.Evictions == 0 {
			t.Fatalf("neither rejected nor evicted: %+v", st)
		}
	})
}

func TestDeleteSurvivesRestart(t *testing.T) {
	forEach(t, func(t *testing.T, open opener) {
		c := testConfig(t)
		s := mustOpen(t, open, c)
		a, _ := s.Put(object(1, 3000))
		b, _ := s.Put(object(2, 3000))
		if err := s.Delete(a); err != nil {
			t.Fatal(err)
		}
		s.Close()
		s = mustOpen(t, open, c)
		defer s.Close()
		if s.Has(a) || !s.Has(b) {
			t.Fatalf("after restart: deleted present %v, kept present %v", s.Has(a), s.Has(b))
		}
	})
}

func TestRAMCacheBounded(t *testing.T) {
	forEach(t, func(t *testing.T, open opener) {
		c := testConfig(t)
		c.RAMCacheBytes = 64 << 10
		s := mustOpen(t, open, c)
		defer s.Close()
		var keys []Key
		for i := 0; i < 200; i++ {
			k, _ := s.Put(object(i, 8000))
			keys = append(keys, k)
		}
		for _, k := range keys {
			s.Get(k)
		}
		if st := s.Stats(); st.RAMBytes > c.RAMCacheBytes {
			t.Fatalf("RAM cache %d > %d", st.RAMBytes, c.RAMCacheBytes)
		}
	})
}

func TestIndexEntryLimit(t *testing.T) {
	forEach(t, func(t *testing.T, open opener) {
		c := testConfig(t)
		c.IndexMaxEntries = 100
		s := mustOpen(t, open, c)
		defer s.Close()
		for i := 0; i < 400; i++ {
			if _, err := s.Put(object(i, 2000)); err != nil {
				t.Fatal(err)
			}
		}
		if n := s.Stats().Objects; n > 100 {
			t.Fatalf("%d objects indexed, limit 100", n)
		}
	})
}

// Readers, writers and deleters at once; every Get returns either an error
// or content matching its key. Run with -race.
func TestConcurrentAccess(t *testing.T) {
	forEach(t, func(t *testing.T, open opener) {
		c := testConfig(t)
		c.MaxBytes, c.SegmentBytes = 8<<20, 512<<10 // force evictions during the test
		s := mustOpen(t, open, c)
		defer s.Close()
		var wg sync.WaitGroup
		errc := make(chan error, 16)
		for g := 0; g < 8; g++ {
			wg.Add(1)
			go func(g int) {
				defer wg.Done()
				r := rand.New(rand.NewSource(int64(g)))
				for i := 0; i < 400; i++ {
					n := r.Intn(600)
					d := object(n, 12000)
					switch r.Intn(4) {
					case 0, 1:
						if _, err := s.Put(d); err != nil && !errors.Is(err, ErrNoSpace) {
							errc <- err
							return
						}
					case 2:
						got, err := s.Get(KeyOf(d))
						if err == nil && !bytes.Equal(got, d) {
							errc <- fmt.Errorf("wrong content for object %d", n)
							return
						}
					case 3:
						if r.Intn(10) == 0 {
							s.Delete(KeyOf(d))
						}
					}
				}
			}(g)
		}
		wg.Wait()
		close(errc)
		for err := range errc {
			t.Fatal(err)
		}
	})
}

// --- pack-specific: corruption, torn writes, second chance ---

func packFiles(t *testing.T, dir string) []string {
	m, _ := filepath.Glob(filepath.Join(dir, "packs", "*.pack"))
	sort.Strings(m)
	return m
}

// A flipped payload byte is caught on read; the object leaves the cache.
func TestPackCorruptionDetectedOnRead(t *testing.T) {
	c := testConfig(t)
	off := false
	c.VerifyOnOpen = &off
	s, _ := OpenPack(c)
	k, _ := s.Put(object(3, 4000))
	s.Close()
	f := packFiles(t, c.Dir)[0]
	b, _ := os.ReadFile(f)
	b[recordHeaderLen+10] ^= 0xff
	os.WriteFile(f, b, 0o600)

	s, err := OpenPack(c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := s.Get(k); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("first read: %v", err)
	}
	if _, err := s.Get(k); !errors.Is(err, ErrNotFound) {
		t.Fatalf("second read: %v", err)
	}
	if st := s.Stats(); st.Corrupt != 1 {
		t.Fatalf("corrupt count %d", st.Corrupt)
	}
}

// With VerifyOnOpen, a damaged record ends its segment's valid prefix:
// objects before it survive, the damaged one and later ones are dropped.
func TestPackCorruptionDetectedOnOpen(t *testing.T) {
	c := testConfig(t)
	off := false
	c.IndexSnapshot = &off // full scan; with a snapshot the damage is caught on read (snapshot_test.go)
	s, _ := OpenPack(c)
	var keys []Key
	for i := 0; i < 10; i++ {
		k, _ := s.Put(bytes.Repeat([]byte{byte(i)}, 1000))
		keys = append(keys, k)
	}
	s.Close()
	f := packFiles(t, c.Dir)[0]
	b, _ := os.ReadFile(f)
	b[5*(recordHeaderLen+1000)+recordHeaderLen+3] ^= 1 // payload of object 5
	os.WriteFile(f, b, 0o600)
	s, err := OpenPack(c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i, k := range keys {
		if s.Has(k) != (i < 5) {
			t.Fatalf("object %d present=%v", i, s.Has(k))
		}
	}
	if st := s.Stats(); st.Corrupt != 1 || st.RecoveredBytes == 0 {
		t.Fatalf("stats %+v", st)
	}
}

// A crash in the middle of an append leaves a partial record at the end of
// the active segment; opening cuts it off and keeps everything before it.
func TestPackTornTailRecovered(t *testing.T) {
	c := testConfig(t)
	s, _ := OpenPack(c)
	var keys []Key
	for i := 0; i < 20; i++ {
		k, _ := s.Put(object(i, 3000))
		keys = append(keys, k)
	}
	s.Close()
	f := packFiles(t, c.Dir)[len(packFiles(t, c.Dir))-1]
	fi, _ := os.Stat(f)
	// half of a new record: a valid-looking header and part of its payload
	partial := make([]byte, recordHeaderLen+500)
	putHeader(partial, kindObject, KeyOf(make([]byte, 2000)), make([]byte, 2000))
	fh, _ := os.OpenFile(f, os.O_WRONLY|os.O_APPEND, 0)
	fh.Write(partial)
	fh.Close()

	s, err := OpenPack(c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for i, k := range keys {
		if got, err := s.Get(k); err != nil || !bytes.Equal(got, object(i, 3000)) {
			t.Fatalf("object %d: %v", i, err)
		}
	}
	if st := s.Stats(); st.RecoveredBytes != uint64(len(partial)) {
		t.Fatalf("recovered %d bytes, want %d", st.RecoveredBytes, len(partial))
	}
	if fi2, _ := os.Stat(f); fi2.Size() != fi.Size() {
		t.Fatalf("segment not truncated: %d, was %d", fi2.Size(), fi.Size())
	}
	if _, err := s.Put(object(99, 3000)); err != nil {
		t.Fatalf("put after recovery: %v", err)
	}
}

// Objects read after their segment was sealed are copied forward when the
// segment is evicted; untouched ones are dropped.
func TestPackHotObjectsSurviveEviction(t *testing.T) {
	c := testConfig(t)
	c.MaxBytes, c.SegmentBytes = 2<<20, 512<<10
	s, _ := OpenPack(c)
	defer s.Close()
	put := func(i int) Key {
		k, err := s.Put(bytes.Repeat([]byte{byte(i), byte(i >> 8), 7}, 1000))
		if err != nil {
			t.Fatal(err)
		}
		return k
	}
	var first []Key
	for i := 0; i < 150; i++ { // fills the first segment (~450 KiB) and seals it
		first = append(first, put(i))
	}
	for i := 150; i < 200; i++ {
		put(i)
	}
	hot := first[:10]
	for _, k := range hot {
		if _, err := s.Get(k); err != nil {
			t.Fatal(err)
		}
	}
	// fill until the first segment is evicted (its cold objects disappear)
	for i := 200; s.Has(first[100]); i++ {
		if i > 3000 {
			t.Fatal("the first segment was never evicted")
		}
		put(i)
	}
	// The hot objects got their second chance (copied forward). It is one
	// chance: unless read again they leave with the segment they moved to.
	for _, k := range hot {
		if !s.Has(k) {
			t.Fatal("a hot object was evicted with its segment")
		}
	}
	if st := s.Stats(); st.HotCopies < uint64(len(hot)) {
		t.Fatalf("hot copies %d", st.HotCopies)
	}
}

// Unknown files in the cache directory are never touched.
func TestForeignFilesUntouched(t *testing.T) {
	forEach(t, func(t *testing.T, open opener) {
		c := testConfig(t)
		c.MaxBytes, c.SegmentBytes, c.MaxObject = 2<<20, 256<<10, 64<<10
		os.MkdirAll(filepath.Join(c.Dir, "packs"), 0o700)
		os.MkdirAll(filepath.Join(c.Dir, "tmp"), 0o700)
		foreign := []string{filepath.Join(c.Dir, "notes.txt"), filepath.Join(c.Dir, "packs", "keep.bin"), filepath.Join(c.Dir, "tmp", "other.tmp")}
		for _, f := range foreign {
			os.WriteFile(f, []byte("x"), 0o600)
		}
		s := mustOpen(t, open, c)
		for i := 0; i < 2000; i++ {
			s.Put(bytes.Repeat([]byte{byte(i), byte(i >> 8)}, 1000))
		}
		s.Close()
		for _, f := range foreign {
			if _, err := os.Stat(f); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
		}
	})
}

// The files store removes only its own temp files left by a crash.
func TestFilesTempCleanup(t *testing.T) {
	c := testConfig(t)
	os.MkdirAll(filepath.Join(c.Dir, "tmp"), 0o700)
	left := filepath.Join(c.Dir, "tmp", "obj-0123456789abcdef.tmp")
	os.WriteFile(left, []byte("partial"), 0o600)
	s, err := OpenFiles(c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := os.Stat(left); !os.IsNotExist(err) {
		t.Fatal("leftover temp file kept")
	}
}

func TestFilesCorruptionDetected(t *testing.T) {
	c := testConfig(t)
	s, _ := OpenFiles(c)
	k, _ := s.Put(object(5, 4000))
	s.Close()
	p := filepath.Join(c.Dir, "objects", k.String()[:2], k.String())
	b, _ := os.ReadFile(p)
	b[0] ^= 1
	os.WriteFile(p, b, 0o600)
	s, _ = OpenFiles(c)
	defer s.Close()
	if _, err := s.Get(k); !errors.Is(err, ErrCorrupt) {
		t.Fatalf("got %v", err)
	}
	if s.Has(k) {
		t.Fatal("corrupt object still indexed")
	}
}

func TestTableBasics(t *testing.T) {
	tb := newTable(1000)
	var ps [][16]byte
	for i := 0; i < 1000; i++ {
		p := prefix(KeyOf([]byte{byte(i), byte(i >> 8)}))
		tb.put(p, slot{seg: 1, off: uint32(i)})
		ps = append(ps, p)
	}
	if !tb.full() {
		t.Fatal("table not full at its limit")
	}
	for i, p := range ps {
		if s := tb.find(p); s == nil || s.off != uint32(i) {
			t.Fatalf("entry %d", i)
		}
	}
	for i := 0; i < 1000; i += 2 {
		tb.del(ps[i])
	}
	for i := 0; i < 500; i++ { // reuses tombstones / rehashes
		tb.put(prefix(KeyOf([]byte{byte(i), byte(i >> 8), 9})), slot{seg: 2})
	}
	for i := 1; i < 1000; i += 2 {
		if tb.find(ps[i]) == nil {
			t.Fatalf("lost entry %d after deletes and inserts", i)
		}
	}
	if tb.live != 1000 {
		t.Fatalf("live %d", tb.live)
	}
}

// The index grows with its entries and stops near maxEntries/0.85 slots.
func TestTableGrowsToItsLimit(t *testing.T) {
	tb := newTable(100000)
	if len(tb.slots) > 1024 {
		t.Fatalf("starts with %d slots", len(tb.slots))
	}
	for i := 0; i < 100000; i++ {
		tb.put(prefix(KeyOf([]byte(fmt.Sprint(i)))), slot{seg: 1, off: uint32(i)})
	}
	if len(tb.slots) > tb.maxSlots || len(tb.slots) < 100000 {
		t.Fatalf("%d slots for 100000 entries (max %d)", len(tb.slots), tb.maxSlots)
	}
	for i := 0; i < 100000; i += 997 {
		if s := tb.find(prefix(KeyOf([]byte(fmt.Sprint(i))))); s == nil || s.off != uint32(i) {
			t.Fatalf("entry %d lost while growing", i)
		}
	}
}

// After eviction, a RAM copy is not returned for an object no longer indexed.
func TestPackGetAgreesWithHasAfterEviction(t *testing.T) {
	c := testConfig(t)
	c.MaxBytes, c.SegmentBytes, c.RAMCacheBytes, c.MaxObject = 2<<20, 256<<10, 8<<20, 64<<10
	s, err := OpenPack(c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	first, _ := s.Put(bytes.Repeat([]byte{1}, 4000))
	for i := 0; s.Has(first); i++ {
		s.Put(bytes.Repeat([]byte{byte(i), byte(i >> 8), 2}, 2000))
	}
	if _, err := s.Get(first); !errors.Is(err, ErrNotFound) {
		t.Fatalf("evicted object returned from RAM: %v", err)
	}
}

func TestVerifyRemovesCorrupt(t *testing.T) {
	forEach(t, func(t *testing.T, open opener) {
		c := testConfig(t)
		off := false
		c.VerifyOnOpen = &off
		s := mustOpen(t, open, c)
		var keys []Key
		for i := 0; i < 20; i++ {
			k, _ := s.Put(bytes.Repeat([]byte{byte(i)}, 2000))
			keys = append(keys, k)
		}
		s.Close()
		// damage object 7 on disk
		if m := packFiles(t, c.Dir); len(m) > 0 {
			b, _ := os.ReadFile(m[0])
			b[7*(recordHeaderLen+2000)+recordHeaderLen+1] ^= 1
			os.WriteFile(m[0], b, 0o600)
		} else {
			p := filepath.Join(c.Dir, "objects", keys[7].String()[:2], keys[7].String())
			b, _ := os.ReadFile(p)
			b[1] ^= 1
			os.WriteFile(p, b, 0o600)
		}
		s = mustOpen(t, open, c)
		defer s.Close()
		checked, removed, err := s.Verify()
		if err != nil || checked != 20 || removed != 1 || s.Has(keys[7]) || !s.Has(keys[8]) {
			t.Fatalf("checked %d removed %d err %v", checked, removed, err)
		}
	})
}

// Bulk-loading entries in hash order must stay fast once reserved.
func TestTableReserveSortedLoad(t *testing.T) {
	src := newTable(20000)
	for i := 0; i < 20000; i++ {
		src.put(prefix(KeyOf([]byte(fmt.Sprint("r", i)))), slot{seg: 1})
	}
	dst := newTable(20000)
	dst.reserve(20000)
	slots := len(dst.slots)
	src.each(func(s *slot) bool { dst.put(s.k, *s); return false }) // slot order = hash order
	if dst.live != 20000 || len(dst.slots) != slots {
		t.Fatalf("live %d, slots %d -> %d", dst.live, slots, len(dst.slots))
	}
}
