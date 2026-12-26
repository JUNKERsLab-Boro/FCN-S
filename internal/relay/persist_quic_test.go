package relay

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"fcns/internal/transport"
)

// Persistent delta bases together with QUIC: after a restart of the origin changed chunks are deltas again,
// the bytes are right, and a damaged store costs bandwidth only.
func TestQUICPersistentLineage(t *testing.T) {
	r, _ := quicRig(t, 1, true)
	dir := t.TempDir()
	restart := func() {
		r.stopOrigin()
		r.startOriginLineage(dir)
	}
	restart()
	login := func(v int) {
		t.Helper()
		sc := deltaScript(v)
		r.srv.setScript(sc)
		if got := r.login(); !bytes.Equal(got, sc.bytes()) {
			t.Fatalf("version %d: other bytes", v)
		}
		time.Sleep(100 * time.Millisecond)
	}
	login(1)
	restart()
	login(2)
	if n := r.origin.Stats.Deltas.Load(); n != 4 {
		t.Fatalf("%d deltas after the restart, want 4", n)
	}
	r.stopOrigin()
	packs, _ := filepath.Glob(filepath.Join(dir, "packs", "*"))
	if len(packs) == 0 {
		t.Fatal("no pack files")
	}
	for _, f := range packs {
		b, _ := os.ReadFile(f)
		for i := 60; i < len(b); i += 97 {
			b[i] ^= 0xff
		}
		os.WriteFile(f, b, 0o600)
	}
	r.startOriginLineage(dir)
	login(3)
	login(3)
}

func (r *rig) startOriginLineage(dir string) {
	l := NewLineage(32 << 20)
	if err := l.AttachLineageDisk(dir, 64<<20); err != nil {
		r.t.Fatal(err)
	}
	r.lineage = l
	addr := r.quicServer.Addr().String()
	r.quicServer.Close()
	qs, err := transport.Listen(addr, transport.Options{PSK: testPSK})
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { qs.Close() })
	r.quicServer = qs
	r.startOrigin()
}
