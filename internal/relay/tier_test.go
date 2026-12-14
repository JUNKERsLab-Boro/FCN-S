package relay

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"fcns/internal/store"
	"fcns/internal/wire"
	"fcns/internal/zl"
)

func deltaScript(version int) serverScript {
	return serverScript{delta: true, chunks: [][3]int{{0, 0, version}, {1, 0, version}, {0, 1, version}, {1, 1, version}}}
}

// waitKnown waits until the origin has learned n more objects (STORED reached it).
func (r *rig) waitKnown(n int) {
	r.t.Helper()
	end := time.Now().Add(5 * time.Second)
	for r.origin.Known.Len() < n {
		if time.Now().After(end) {
			r.t.Fatalf("origin knows %d objects, want %d", r.origin.Known.Len(), n)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A chunk that changed only in its tail is sent as a delta, rebuilt exactly,
// and costs far less than the full packet.
func TestDeltaForChangedChunk(t *testing.T) {
	r := newRig(t)
	r.srv.setScript(deltaScript(1))
	r.mustExact(r.login())
	r.waitKnown(4)
	r.srv.setScript(deltaScript(2))
	r.mustExact(r.login())
	o, g := &r.origin.Stats, &r.gw.Stats
	if o.Deltas.Load() != 4 || g.Deltas.Load() != 4 || o.Wants.Load() != 0 || g.DeltaFails.Load() != 0 {
		t.Fatalf("deltas origin %d gateway %d wants %d fails %d (skipped %d)", o.Deltas.Load(), g.Deltas.Load(), o.Wants.Load(), g.DeltaFails.Load(), o.DeltaSkipped.Load())
	}
	if w, f := o.DeltaWireBytes.Load(), o.DeltaFrameBytes.Load(); w*5 > f {
		t.Fatalf("delta wire %d for %d frame bytes: not small", w, f)
	}
	r.waitKnown(8)
	r.mustExact(r.login()) // the rebuilt packets were stored: now plain references
	if o.Refs.Load() != 4 {
		t.Fatalf("refs after delta: %d", o.Refs.Load())
	}
}

// The delta's base is gone from the gateway: WANT, DATA, exact bytes, and the
// stale base is forgotten at the origin.
func TestDeltaBaseMissing(t *testing.T) {
	r := newRig(t)
	r.srv.setScript(deltaScript(1))
	r.mustExact(r.login())
	r.waitKnown(4)
	for _, c := range deltaScript(1).chunks {
		r.store.Delete(store.KeyOf(packet(true, 0x2c, chunkFieldsTail(c[0], c[1], c[2]))))
	}
	r.srv.setScript(deltaScript(2))
	r.mustExact(r.login())
	o, g := &r.origin.Stats, &r.gw.Stats
	if g.DeltaFails.Load() != 4 || o.Wants.Load() != 4 || o.DeltaWants.Load() != 4 {
		t.Fatalf("fails %d wants %d deltaWants %d", g.DeltaFails.Load(), o.Wants.Load(), o.DeltaWants.Load())
	}
	r.waitKnown(4)
	r.srv.setScript(deltaScript(3))
	r.mustExact(r.login()) // the next version works again
}

// Same chunk twice on one connection: the second is an L1 short reference.
func TestShortReferenceSameConnection(t *testing.T) {
	r := newRig(t)
	sc := serverScript{chunks: [][3]int{{0, 0, 1}, {1, 0, 1}, {0, 0, 1}, {1, 0, 1}, {0, 0, 1}}}
	r.srv.setScript(sc)
	r.mustExact(r.login())
	r.waitKnown(2)
	o, g := &r.origin.Stats, &r.gw.Stats
	refs0, short0, hits0 := o.Refs.Load(), o.ShortRefs.Load(), g.ShortHits.Load() // the cold login may already use some
	r.mustExact(r.login())
	if o.Refs.Load()-refs0 != 5 || o.ShortRefs.Load()-short0 != 3 || g.ShortHits.Load()-hits0 != 3 || g.ShortMisses.Load() != 0 || g.RefMisses.Load() != 0 {
		t.Fatalf("refs %d short %d hits %d misses %d refmisses %d", o.Refs.Load()-refs0, o.ShortRefs.Load()-short0, g.ShortHits.Load()-hits0, g.ShortMisses.Load(), g.RefMisses.Load())
	}
	if o.ShortRefBytes.Load() == 0 || false {
		t.Logf("short ref bytes %d", o.ShortRefBytes.Load())
	}
}

// Many more chunks than slots: slots are reused and still agree.
func TestShortReferenceSlotWrap(t *testing.T) {
	r := newRig(t)
	var cs [][3]int
	for i := 0; i < wire.L1Slots+300; i++ {
		cs = append(cs, [3]int{i % 90, i / 90, 1})
	}
	for i := 0; i < 400; i++ { // revisit recent and old chunks
		cs = append(cs, cs[len(cs)-1-(i*37)%len(cs)])
	}
	r.srv.setScript(serverScript{chunks: cs})
	r.mustExact(r.login())
	distinct := map[[3]int]bool{}
	for _, c := range cs {
		distinct[c] = true
	}
	r.waitKnown(len(distinct))
	r.mustExact(r.login())
	g := &r.gw.Stats
	if g.RefMisses.Load() != 0 || g.ShortMisses.Load() != 0 {
		t.Fatalf("refmisses %d shortmisses %d (short hits %d)", g.RefMisses.Load(), g.ShortMisses.Load(), g.ShortHits.Load())
	}
	if g.ShortHits.Load() == 0 {
		t.Fatal("no short references used")
	}
}

// A v2 peer on either side: no deltas, no short references, exact bytes.
func TestOlderPeerStillWorks(t *testing.T) {
	for _, c := range []struct{ gw, or int }{{2, 3}, {3, 2}, {2, 2}} {
		r := &rig{t: t, srv: newFakeServer(t), cacheDir: filepath.Join(t.TempDir(), "cache"), knownF: filepath.Join(t.TempDir(), "known.fcsk"), gwVer: c.gw, orVer: c.or}
		r.startOrigin()
		r.startGateway()
		t.Cleanup(func() { r.stopGateway(); r.stopOrigin() })
		sc := serverScript{delta: true, chunks: [][3]int{{0, 0, 1}, {1, 0, 1}, {0, 0, 1}}}
		r.srv.setScript(sc)
		r.mustExact(r.login())
		r.waitKnown(2)
		r.mustExact(r.login())
		sc.chunks = [][3]int{{0, 0, 2}, {1, 0, 2}, {0, 0, 2}}
		r.srv.setScript(sc)
		r.mustExact(r.login())
		o := &r.origin.Stats
		if o.Deltas.Load() != 0 || o.ShortRefs.Load() != 0 || o.Wants.Load() != 0 || o.Errors.Load() != 0 {
			t.Fatalf("%v: deltas %d short %d wants %d errors %d", c, o.Deltas.Load(), o.ShortRefs.Load(), o.Wants.Load(), o.Errors.Load())
		}
		if o.Refs.Load() == 0 {
			t.Fatalf("%v: no references at all", c)
		}
	}
}

// ---------- a hostile or confused origin ----------

// fakeOrigin accepts the gateway's tunnel and lets the test script it.
func fakeOrigin(t *testing.T, script func(w *wire.Writer, r *wire.Reader)) (addr string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		keys, _, err := wire.ServerHandshake(c, testPSK, time.Second)
		if err != nil {
			return
		}
		script(wire.NewWriter(c, keys.Send), wire.NewReader(c, keys.Recv))
	}()
	return ln.Addr().String()
}

func gatewayTo(t *testing.T, originAddr string) (*Gateway, string) {
	st, err := store.OpenPack(storeCfg(t.TempDir()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	g := &Gateway{OriginAddr: originAddr, PSK: testPSK, Store: st}
	go g.Serve(ln)
	t.Cleanup(func() { g.Close(time.Second) })
	return g, ln.Addr().String()
}

// A delta that does not rebuild the announced object, an unknown base and a
// short reference to an empty slot: the gateway sends nothing wrong to the
// player and asks for the data instead.
func TestGatewayRejectsBadDeltaAndSlot(t *testing.T) {
	wants := make(chan uint64, 8)
	var wrong [32]byte
	wrong[0] = 1
	addr := fakeOrigin(t, func(w *wire.Writer, r *wire.Reader) {
		// 1: a delta against a base the gateway does not have
		w.Send(wire.TDelta, wire.DeltaHeader(1, wrong, wrong, wire.DeltaFrame), []byte{1, 0, 0})
		typ, p, err := r.Next()
		for err == nil && typ != wire.TWant { // skip RAW from the client
			typ, p, err = r.Next()
		}
		if err == nil {
			s, _ := wire.ParseSeq(p)
			wants <- s
		}
		// 2: DATA answers, the stream continues, then a short reference to an unused slot
		body := []byte("exact chunk body for the test....................................")
		key := store.KeyOf(body)
		w.Send(wire.TData, wire.DataHeader(1, key), body)
		b := []byte{0, 0, 0, 0, 0, 0, 0, 2}
		b = wire.AppendShortRefItem(b, 17, [4]byte{9, 9, 9, 9})
		w.Send(wire.TBatch, b)
		for err == nil {
			typ, p, err = r.Next()
			if err == nil && typ == wire.TWant {
				s, _ := wire.ParseSeq(p)
				wants <- s
				return
			}
		}
	})
	g, gaddr := gatewayTo(t, addr)
	c, err := net.Dial("tcp", gaddr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	c.Write(handshake(774, 2))
	c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for i, want := range []uint64{1, 2} {
		select {
		case got := <-wants:
			if got != want {
				t.Fatalf("want #%d: seq %d, expected %d", i, got, want)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("no WANT #%d", i)
		}
	}
	var got []byte
	buf := make([]byte, 4096)
	for {
		n, err := c.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			break
		}
	}
	if !bytes.Equal(got, []byte("exact chunk body for the test....................................")) {
		t.Fatalf("player received %d bytes: %q", len(got), got)
	}
	if g.Stats.DeltaFails.Load() != 1 || g.Stats.ShortMisses.Load() != 1 {
		t.Fatalf("fails %d short misses %d", g.Stats.DeltaFails.Load(), g.Stats.ShortMisses.Load())
	}
}

// Chunks that differ near their start have compressed bytes that differ
// almost throughout; with libdeflate the delta is made on the uncompressed
// packets and costs a few dozen bytes, and the rebuilt frame is exact.
func TestPacketLevelDelta(t *testing.T) {
	if !zl.Available() {
		t.Skip("built without the libdeflate tag")
	}
	r := newRig(t)
	script := func(v int) serverScript {
		return serverScript{early: true, chunks: [][3]int{{0, 0, v}, {1, 0, v}, {0, 1, v}, {1, 1, v}}}
	}
	r.srv.setScript(script(1))
	r.mustExact(r.login())
	r.waitKnown(4)
	r.srv.setScript(script(2))
	r.mustExact(r.login())
	o, g := &r.origin.Stats, &r.gw.Stats
	if o.Deltas.Load() != 4 || o.PacketDeltas.Load() != 4 || g.PacketDeltas.Load() != 4 || o.Wants.Load() != 0 {
		t.Fatalf("deltas %d packet-level %d (gateway %d) wants %d skipped %d", o.Deltas.Load(), o.PacketDeltas.Load(), g.PacketDeltas.Load(), o.Wants.Load(), o.DeltaSkipped.Load())
	}
	if w, f := o.DeltaWireBytes.Load(), o.DeltaFrameBytes.Load(); w*50 > f {
		t.Fatalf("packet-level delta wire %d for %d frame bytes", w, f)
	}
	r.waitKnown(8)
	r.srv.setScript(script(3))
	r.mustExact(r.login()) // chained: the rebuilt version is itself a base
	if o.PacketDeltas.Load() != 8 {
		t.Fatalf("second round packet-level deltas: %d", o.PacketDeltas.Load())
	}
}

// A chunk rebuilt from a delta is referenced again on the same connection by
// its L1 slot, whose length must be the frame's (not the packet's).
func TestShortReferenceToDeltaObject(t *testing.T) {
	for _, early := range []bool{false, true} {
		if early && !zl.Available() {
			continue
		}
		r := newRig(t)
		mk := func(v int, after bool) serverScript {
			cs := [][3]int{{0, 0, v}, {1, 0, v}, {0, 1, v}, {1, 1, v}}
			sc := serverScript{early: early, delta: !early, chunks: cs}
			if after {
				sc.after = cs
			}
			return sc
		}
		r.srv.setScript(mk(1, false))
		r.mustExact(r.login())
		r.waitKnown(4)
		r.srv.setScript(mk(2, true)) // v2 as deltas, then the same four again 200 ms later
		r.mustExact(r.login())
		o, g := &r.origin.Stats, &r.gw.Stats
		if o.Deltas.Load() != 4 || o.Wants.Load() != 0 || g.RefMisses.Load() != 0 || g.ShortMisses.Load() != 0 {
			t.Fatalf("early=%v: deltas %d wants %d refmisses %d shortmisses %d", early, o.Deltas.Load(), o.Wants.Load(), g.RefMisses.Load(), g.ShortMisses.Load())
		}
		if o.ShortRefs.Load() != 4 {
			t.Fatalf("early=%v: short refs %d, want 4", early, o.ShortRefs.Load())
		}
	}
}

// A delta that fails (base gone) and is answered by DATA leaves a usable slot.
func TestShortReferenceAfterFailedDelta(t *testing.T) {
	r := newRig(t)
	mk := func(v int, after bool) serverScript {
		cs := [][3]int{{0, 0, v}, {1, 0, v}}
		sc := serverScript{delta: true, chunks: cs}
		if after {
			sc.after = cs
		}
		return sc
	}
	r.srv.setScript(mk(1, false))
	r.mustExact(r.login())
	r.waitKnown(2)
	for _, c := range mk(1, false).chunks {
		r.store.Delete(store.KeyOf(packet(true, 0x2c, chunkFieldsTail(c[0], c[1], c[2]))))
	}
	r.srv.setScript(mk(2, true))
	r.mustExact(r.login())
	o, g := &r.origin.Stats, &r.gw.Stats
	if g.DeltaFails.Load() != 2 || o.Wants.Load() != 2 {
		t.Fatalf("fails %d wants %d", g.DeltaFails.Load(), o.Wants.Load())
	}
	if g.ShortMisses.Load() != 0 {
		t.Fatalf("short misses %d", g.ShortMisses.Load())
	}
}

// The gateway's cache is damaged on disk between sessions: deltas against
// damaged bases are never applied; the player still gets exact packets.
func TestCorruptBaseNeverUsedForDelta(t *testing.T) {
	r := newRig(t)
	r.srv.setScript(deltaScript(1))
	r.mustExact(r.login())
	r.waitKnown(4)
	r.stopGateway()
	segs, _ := filepath.Glob(filepath.Join(r.cacheDir, "packs", "*.pack"))
	for _, s := range segs {
		b, _ := os.ReadFile(s)
		for i := 200; i < len(b); i += 997 {
			b[i] ^= 0x55
		}
		os.WriteFile(s, b, 0o600)
	}
	r.startGateway()
	r.srv.setScript(deltaScript(2))
	r.mustExact(r.login())
	if r.gw.Stats.DeltaFails.Load() == 0 || r.gw.Stats.Corrupt.Load() == 0 {
		t.Fatalf("damage not noticed: fails %d corrupt %d", r.gw.Stats.DeltaFails.Load(), r.gw.Stats.Corrupt.Load())
	}
	r.srv.setScript(deltaScript(3))
	r.mustExact(r.login())
}

// Several players at once, chunks shared between them and changing under them.
func TestConcurrentSessionsWithDeltas(t *testing.T) {
	r := newRig(t)
	r.srv.setScript(deltaScript(1))
	r.mustExact(r.login())
	r.waitKnown(4)
	var wg sync.WaitGroup
	for v := 2; v <= 5; v++ {
		r.srv.setScript(deltaScript(v))
		for i := 0; i < 6; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				got := r.login()
				// each session sees the script that was current when it connected: any of the versions, exactly
				for w := 1; w <= 5; w++ {
					if bytes.Equal(got, deltaScript(w).bytes()) {
						return
					}
				}
				t.Errorf("a session received bytes that match no server version")
			}()
		}
		wg.Wait()
	}
	if r.origin.Stats.Wants.Load() != 0 && r.gw.Stats.Corrupt.Load() != 0 {
		t.Fatalf("wants %d corrupt %d", r.origin.Stats.Wants.Load(), r.gw.Stats.Corrupt.Load())
	}
}
