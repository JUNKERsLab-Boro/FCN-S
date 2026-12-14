package relay

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"sort"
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

// ---------- pacing ----------

// slowLink models what is between the gateway and a slow player: a buffer
// (the proxy and kernel queues) in front of a line that drains at rate B/s.
type slowLink struct {
	mu       sync.Mutex
	cond     *sync.Cond
	buf      []byte
	capacity int
	closed   bool
	rate     float64
	got      []byte
	times    []time.Time // arrival time of each byte of got (sampled per read)
	marks    map[int]time.Time
}

func newSlowLink(capacity int, rate float64) *slowLink {
	l := &slowLink{capacity: capacity, rate: rate, marks: map[int]time.Time{}}
	l.cond = sync.NewCond(&l.mu)
	go func() { // the line
		for {
			l.mu.Lock()
			for len(l.buf) == 0 && !l.closed {
				l.cond.Wait()
			}
			if len(l.buf) == 0 {
				l.mu.Unlock()
				return
			}
			n := min(len(l.buf), 1000)
			chunk := l.buf[:n]
			l.buf = l.buf[n:]
			l.cond.Broadcast()
			l.mu.Unlock()
			time.Sleep(time.Duration(float64(n) / l.rate * float64(time.Second)))
			l.mu.Lock()
			l.marks[len(l.got)] = time.Now()
			l.got = append(l.got, chunk...)
			l.mu.Unlock()
		}
	}()
	return l
}

func (l *slowLink) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.buf)+len(b) > l.capacity && len(l.buf) > 0 {
		l.cond.Wait()
	}
	l.buf = append(l.buf, b...)
	l.cond.Broadcast()
	return len(b), nil
}

func (l *slowLink) waitFor(sub []byte, d time.Duration) (time.Time, bool) {
	end := time.Now().Add(d)
	for time.Now().Before(end) {
		l.mu.Lock()
		if i := bytes.Index(l.got, sub); i >= 0 {
			var at time.Time
			for off, t := range l.marks { // the read that completed the marker
				if off <= i+len(sub) && t.After(at) {
					at = t
				}
			}
			l.mu.Unlock()
			return at, true
		}
		l.mu.Unlock()
		time.Sleep(2 * time.Millisecond)
	}
	return time.Time{}, false
}

func (l *slowLink) close() { l.mu.Lock(); l.closed = true; l.cond.Broadcast(); l.mu.Unlock() }

// A burst of bulk frames, then a keep alive: through a slow line with a big
// hidden buffer the keep alive waits behind everything. With the pacer held
// below the line rate the buffer stays empty and the keep alive jumps the
// frames still queued, so it arrives in a fraction of a second.
func TestPacerKeepsKeepAliveEarly(t *testing.T) {
	const line = 100_000.0 // 100 KB/s
	bulk := make([]byte, 5000)
	for i := range bulk {
		bulk[i] = 'b'
	}
	run := func(paced bool) (latency time.Duration, order bool) {
		l := newSlowLink(1<<20, line) // 1 MiB hidden in the path
		defer l.close()
		var w interface {
			Write([]byte) error
			WritePrio([]byte) error
		}
		if paced {
			p := NewPacer(l, line*0.8, 1<<20)
			defer p.Abort()
			w = p
		} else {
			w = directWriter{l}
		}
		for i := 0; i < 60; i++ { // 300 KB of bulk: 3 s of line
			w.Write(bulk)
		}
		t0 := time.Now()
		w.WritePrio([]byte("KEEPALIVE"))
		at, ok := l.waitFor([]byte("KEEPALIVE"), 8*time.Second)
		if !ok {
			t.Fatalf("paced=%v: keep alive never arrived", paced)
		}
		return at.Sub(t0), true
	}
	free, _ := run(false)
	paced, _ := run(true)
	t.Logf("keep alive latency: unpaced %v, paced %v", free.Round(time.Millisecond), paced.Round(time.Millisecond))
	if paced > 700*time.Millisecond {
		t.Fatalf("paced keep alive took %v", paced)
	}
	if free < 2*time.Second {
		t.Fatalf("model broken: unpaced keep alive took only %v", free)
	}
}

type directWriter struct {
	w interface{ Write([]byte) (int, error) }
}

func (d directWriter) Write(b []byte) error     { _, err := d.w.Write(b); return err }
func (d directWriter) WritePrio(b []byte) error { _, err := d.w.Write(b); return err }

// Ordered data is never reordered or cut by pacing, and priority items only
// appear between items.
func TestPacerOrderAndIntegrity(t *testing.T) {
	var out bytes.Buffer
	var mu sync.Mutex
	w := writerFunc(func(b []byte) (int, error) { mu.Lock(); defer mu.Unlock(); return out.Write(b) })
	p := NewPacer(w, 2_000_000, 1<<16)
	var want bytes.Buffer
	for i := 0; i < 300; i++ {
		item := bytes.Repeat([]byte{byte('A' + i%26)}, 50+i*7%900)
		want.Write(item)
		if err := p.Write(item); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out.Bytes(), want.Bytes()) {
		t.Fatal("paced bytes differ from what was written")
	}
	if p.Write([]byte("x")) == nil {
		t.Fatal("write after close accepted")
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(b []byte) (int, error) { return f(b) }

// splitFrames cuts a Minecraft stream into frames.
func splitFrames(t *testing.T, b []byte) [][]byte {
	var out [][]byte
	for len(b) > 0 {
		l, n, shift := 0, 0, 0
		for {
			if n >= len(b) || n > 3 {
				t.Fatalf("bad frame header")
			}
			l |= int(b[n]&0x7f) << shift
			shift += 7
			n++
			if b[n-1]&0x80 == 0 {
				break
			}
		}
		if n+l > len(b) {
			t.Fatalf("truncated frame")
		}
		out = append(out, b[:n+l])
		b = b[n+l:]
	}
	return out
}

// End to end: a v3 tunnel with pacing on delivers exactly the frames the
// server sent (a Keep Alive may arrive ahead of earlier frames), and the
// origin tags Keep Alives so the gateway can do that.
func TestPacingEndToEnd(t *testing.T) {
	r := newRig(t)
	r.stopGateway()
	r.gwRate = 2_000_000
	r.startGateway()
	sc := serverScript{keepalives: true, chunks: [][3]int{{0, 0, 1}, {1, 0, 1}, {0, 1, 1}, {1, 1, 1}}}
	r.srv.setScript(sc)
	same := func(got []byte) {
		t.Helper()
		a, b := splitFrames(t, got), splitFrames(t, sc.bytes())
		sort.Slice(a, func(i, j int) bool { return bytes.Compare(a[i], a[j]) < 0 })
		sort.Slice(b, func(i, j int) bool { return bytes.Compare(b[i], b[j]) < 0 })
		if len(a) != len(b) {
			t.Fatalf("%d frames, want %d", len(a), len(b))
		}
		for i := range a {
			if !bytes.Equal(a[i], b[i]) {
				t.Fatalf("frame %d differs", i)
			}
		}
	}
	same(r.login())
	r.waitKnown(4)
	same(r.login())
	if r.origin.Stats.PrioFrames.Load() != 8 || r.gw.Stats.PrioWrites.Load() != 8 {
		t.Fatalf("prio frames: origin %d gateway %d, want 8 (4 per session)", r.origin.Stats.PrioFrames.Load(), r.gw.Stats.PrioWrites.Load())
	}
}
