package store

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"
)

// abandon simulates a crash: files and the lock are dropped without a
// snapshot or fsync.
func (p *Pack) abandon() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.closeFiles()
	p.lock.release()
}

// small segments so a few hundred objects span several of them
func snapConfig(t *testing.T) Config {
	c := testConfig(t)
	c.SegmentBytes, c.MaxObject = 256<<10, 64<<10
	return c
}

func snapPath(c Config) string { return filepath.Join(c.Dir, "packs", snapshotName) }

func putN(t *testing.T, s Store, from, to int) []Key {
	t.Helper()
	var keys []Key
	for i := from; i < to; i++ {
		k, err := s.Put(object(i, 6000))
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, k)
	}
	return keys
}

func checkAll(t *testing.T, s Store, keys []Key, from int) {
	t.Helper()
	for i, k := range keys {
		got, err := s.Get(k)
		if err != nil || !bytes.Equal(got, object(from+i, 6000)) {
			t.Fatalf("object %d: %v", from+i, err)
		}
	}
}

func TestSnapshotUsedOnReopen(t *testing.T) {
	c := snapConfig(t)
	s, _ := OpenPack(c)
	keys := putN(t, s, 0, 600) // several segments
	s.Close()
	if _, err := os.Stat(snapPath(c)); err != nil {
		t.Fatal("no snapshot after Close")
	}
	s, err := OpenPack(c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	st := s.Stats()
	if st.OpenMode != "snapshot" || st.ScannedBytes != 0 || st.Objects != 600 || st.SnapshotSegments < 4 {
		t.Fatalf("open %+v", st)
	}
	checkAll(t, s, keys, 0)
}

// Writes and a delete after the last snapshot, then a crash: the snapshot is
// the base and only the newer bytes are scanned; the delete sticks.
func TestSnapshotPlusTailAfterCrash(t *testing.T) {
	c := snapConfig(t)
	s, _ := OpenPack(c)
	a := putN(t, s, 0, 300)
	if err := s.Snapshot(); err != nil {
		t.Fatal(err)
	}
	b := putN(t, s, 300, 450)
	s.Delete(a[7])
	s.abandon()

	s, err := OpenPack(c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	st := s.Stats()
	if st.OpenMode != "snapshot" || st.ScannedBytes == 0 {
		t.Fatalf("open %+v", st)
	}
	if s.Has(a[7]) {
		t.Fatal("deleted object came back")
	}
	checkAll(t, s, a[:7], 0)
	checkAll(t, s, a[8:], 8)
	checkAll(t, s, b, 300)
	if st.Objects != 449 {
		t.Fatalf("%d objects, want 449", st.Objects)
	}
}

func TestSnapshotCorruptFallsBackToScan(t *testing.T) {
	c := snapConfig(t)
	s, _ := OpenPack(c)
	keys := putN(t, s, 0, 300)
	s.Close()
	b, _ := os.ReadFile(snapPath(c))
	b[len(b)/2] ^= 0x40
	os.WriteFile(snapPath(c), b, 0o600)
	s, err := OpenPack(c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if st := s.Stats(); st.OpenMode != "scan" || st.Objects != 300 {
		t.Fatalf("open %+v", st)
	}
	checkAll(t, s, keys, 0)
}

// A snapshot of another format version (valid CRC) is ignored.
func TestSnapshotOtherVersionIgnored(t *testing.T) {
	c := snapConfig(t)
	s, _ := OpenPack(c)
	putN(t, s, 0, 50)
	s.Close()
	b, _ := os.ReadFile(snapPath(c))
	binary.LittleEndian.PutUint32(b[4:], snapshotVersion+1)
	binary.LittleEndian.PutUint32(b[len(b)-8:], crc32.Checksum(b[:len(b)-8], castagnoli))
	os.WriteFile(snapPath(c), b, 0o600)
	s, _ = OpenPack(c)
	defer s.Close()
	if st := s.Stats(); st.OpenMode != "scan" || st.Objects != 50 {
		t.Fatalf("open %+v", st)
	}
}

// A segment whose first record header changed is not trusted: it is
// rescanned (and its damaged start ends its valid data); others stay trusted.
func TestSnapshotSegmentMismatchRescanned(t *testing.T) {
	c := snapConfig(t)
	s, _ := OpenPack(c)
	keys := putN(t, s, 0, 600)
	s.Close()
	segs := packFiles(t, c.Dir)
	if len(segs) < 3 {
		t.Fatalf("%d segments", len(segs))
	}
	b, _ := os.ReadFile(segs[0])
	b[20] ^= 1 // inside the first record's key: header CRC no longer matches
	os.WriteFile(segs[0], b, 0o600)
	s, err := OpenPack(c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	st := s.Stats()
	if st.OpenMode != "snapshot" || st.SnapshotSegments != len(segs)-1 || st.ScannedBytes != 0 || st.Corrupt != 1 {
		t.Fatalf("open %+v", st)
	}
	for i, k := range keys {
		got, err := s.Get(k)
		if err == nil && !bytes.Equal(got, object(i, 6000)) {
			t.Fatalf("object %d: wrong content", i)
		}
	}
}

func TestSnapshotMissingSegmentDropped(t *testing.T) {
	c := snapConfig(t)
	s, _ := OpenPack(c)
	keys := putN(t, s, 0, 600)
	s.Close()
	segs := packFiles(t, c.Dir)
	os.Remove(segs[1])
	s, err := OpenPack(c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	gone := 0
	for i, k := range keys {
		got, err := s.Get(k)
		switch {
		case errors.Is(err, ErrNotFound):
			gone++
		case err != nil:
			t.Fatalf("object %d: %v", i, err)
		case !bytes.Equal(got, object(i, 6000)):
			t.Fatalf("object %d: wrong content", i)
		}
	}
	if gone == 0 || gone == len(keys) {
		t.Fatalf("%d of %d objects gone", gone, len(keys))
	}
}

// A snapshot that points at wrong offsets (valid CRC: as if written by a
// buggy version) can cause misses, never wrong data.
func TestSnapshotWrongOffsetsNeverReturnWrongData(t *testing.T) {
	c := snapConfig(t)
	s, _ := OpenPack(c)
	keys := putN(t, s, 0, 400)
	s.mu.Lock()
	i := 0
	s.idx.each(func(sl *slot) bool {
		if i%2 == 0 {
			sl.off += recordHeaderLen + 10 // misaligned
		} else if sl.off >= recordHeaderLen+100 {
			sl.off -= recordHeaderLen + 100
		}
		i++
		return false
	})
	s.mu.Unlock()
	s.Close()
	s, err := OpenPack(c)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if s.Stats().OpenMode != "snapshot" {
		t.Fatal("snapshot not used")
	}
	wrong, ok := 0, 0
	for i, k := range keys {
		got, err := s.Get(k)
		if err == nil {
			if !bytes.Equal(got, object(i, 6000)) {
				wrong++
			}
			ok++
		}
	}
	if wrong != 0 {
		t.Fatalf("%d objects returned with wrong content", wrong)
	}
	t.Logf("%d of %d still readable", ok, len(keys))
}

func TestSnapshotOnSeal(t *testing.T) {
	c := snapConfig(t)
	c.SnapshotInterval = time.Nanosecond
	s, _ := OpenPack(c)
	defer s.Close()
	putN(t, s, 0, 600)
	st := s.Stats()
	if st.SnapshotWrites < 2 || st.LastSnapshotBytes == 0 || st.SnapshotErrors != 0 {
		t.Fatalf("stats %+v", st)
	}
	t.Logf("%d snapshots, %d bytes total, %d data bytes written", st.SnapshotWrites, st.SnapshotBytes, st.PutBytes)
}

func TestSnapshotDisabled(t *testing.T) {
	c := snapConfig(t)
	off := false
	c.IndexSnapshot = &off
	s, _ := OpenPack(c)
	putN(t, s, 0, 100)
	s.Close()
	if _, err := os.Stat(snapPath(c)); !os.IsNotExist(err) {
		t.Fatal("snapshot written although disabled")
	}
}

// --- a real crash: a child process is killed with SIGKILL while writing ---

const crashEnv = "FCNS_CRASH_HELPER_DIR"

// TestCrashHelper is the child: it writes objects forever (snapshots at every
// seal) and prints the index of each object after Put returns.
func TestCrashHelper(t *testing.T) {
	dir := os.Getenv(crashEnv)
	if dir == "" {
		t.Skip("helper for TestKillDuringWrites")
	}
	c := Config{Dir: dir, MaxBytes: 64 << 20, MinFreeBytes: 1, SegmentBytes: 1 << 20, MaxObject: 256 << 10,
		RAMCacheBytes: 1 << 20, FreeSpace: plentyFree, SnapshotInterval: time.Nanosecond}
	s, err := OpenPack(c)
	if err != nil {
		fmt.Println("ERR", err)
		os.Exit(1)
	}
	w := bufio.NewWriter(os.Stdout)
	for i := 0; ; i++ {
		if _, err := s.Put(object(i, 6000)); err != nil {
			fmt.Fprintln(w, "ERR", err)
			w.Flush()
			os.Exit(1)
		}
		fmt.Fprintln(w, i)
		w.Flush()
	}
}

func TestKillDuringWrites(t *testing.T) {
	dir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestCrashHelper$", "-test.count=1")
	cmd.Env = append(os.Environ(), crashEnv+"="+dir)
	out, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	sc := bufio.NewScanner(out)
	acked := -1
	for sc.Scan() {
		n, err := strconv.Atoi(sc.Text())
		if err != nil {
			continue // test framework output
		}
		acked = n
		if acked >= 900 { // several seals and snapshots
			break
		}
	}
	cmd.Process.Signal(syscall.SIGKILL)
	cmd.Wait()
	if acked < 900 {
		t.Fatalf("helper acknowledged only %d objects", acked)
	}
	c := Config{Dir: dir, MaxBytes: 64 << 20, MinFreeBytes: 1, SegmentBytes: 1 << 20, MaxObject: 256 << 10, FreeSpace: plentyFree}
	s, err := OpenPack(c)
	if err != nil {
		t.Fatal(err)
	}
	st := s.Stats()
	if st.OpenMode != "snapshot" {
		t.Fatalf("after the kill: open mode %q", st.OpenMode)
	}
	for i := 0; i <= acked; i++ {
		got, err := s.Get(KeyOf(object(i, 6000)))
		if err != nil || !bytes.Equal(got, object(i, 6000)) {
			t.Fatalf("acknowledged object %d: %v", i, err)
		}
	}
	n := st.Objects
	s.abandon() // keep the files exactly as they are for the second open
	off := false
	c.IndexSnapshot = &off
	s2, err := OpenPack(c)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if s2.Stats().Objects != n {
		t.Fatalf("snapshot open: %d objects, full scan: %d", n, s2.Stats().Objects)
	}
	t.Logf("killed after %d acknowledged objects; snapshot open scanned %d bytes, recovered %d", acked+1, st.ScannedBytes, st.RecoveredBytes)
}
