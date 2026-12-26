package relay

import (
	"os"
	"path/filepath"
	"testing"

	"fcns/internal/store"
)

// A restarted origin finds the previous packet of a chunk on disk; a damaged
// position file or a removed object is a miss, never wrong data.
func TestLineageDiskSurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	l := NewLineage(1 << 20)
	if err := l.AttachLineageDisk(dir, 64<<20); err != nil {
		t.Fatal(err)
	}
	p := chunkPos{3, -7}
	frame := []byte("packet bytes of chunk 3,-7")
	key := store.KeyOf(frame)
	l.Put(p, key, frame)
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}

	l2 := NewLineage(1 << 20)
	if err := l2.AttachLineageDisk(dir, 64<<20); err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	k, f, ok := l2.Get(p)
	if !ok || k != key || string(f) != string(frame) {
		t.Fatalf("after restart: ok=%v key-ok=%v frame=%q", ok, k == key, f)
	}
	if _, _, ok := l2.Get(chunkPos{0, 0}); ok {
		t.Fatal("unknown position must miss")
	}
}

func TestLineageDiskCorruptPositionFileIsMiss(t *testing.T) {
	dir := t.TempDir()
	l := NewLineage(1 << 20)
	if err := l.AttachLineageDisk(dir, 64<<20); err != nil {
		t.Fatal(err)
	}
	frame := []byte("x")
	l.Put(chunkPos{1, 1}, store.KeyOf(frame), frame)
	l.Close()
	fn := filepath.Join(dir, "lineage.fcli")
	b, _ := os.ReadFile(fn)
	b[len(b)-6] ^= 0xff
	os.WriteFile(fn, b, 0o600)

	l2 := NewLineage(1 << 20)
	if err := l2.AttachLineageDisk(dir, 64<<20); err != nil {
		t.Fatal(err)
	}
	defer l2.Close()
	if _, _, ok := l2.Get(chunkPos{1, 1}); ok {
		t.Fatal("corrupt position file must give a miss")
	}
}
