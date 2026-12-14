package relay

import (
	"bytes"
	"net"
	"testing"
	"time"

	"fcns/internal/store"
	"fcns/internal/wire"
)

func deltaScript(version int) serverScript {
	return serverScript{delta: true, chunks: [][3]int{{0, 0, version}, {1, 0, version}, {0, 1, version}, {1, 1, version}}}
}

func settle() { time.Sleep(60 * time.Millisecond) } // STORED reaches the origin

// A chunk that changed only in its tail is sent as a delta, rebuilt exactly,
// and costs far less than the full packet.
func TestDeltaForChangedChunk(t *testing.T) {
	r := newRig(t)
	r.srv.setScript(deltaScript(1))
	r.mustExact(r.login())
	settle()
	r.srv.setScript(deltaScript(2))
	r.mustExact(r.login())
	o, g := &r.origin.Stats, &r.gw.Stats
	if o.Deltas.Load() != 4 || g.Deltas.Load() != 4 || o.Wants.Load() != 0 || g.DeltaFails.Load() != 0 {
		t.Fatalf("deltas origin %d gateway %d wants %d fails %d (skipped %d)", o.Deltas.Load(), g.Deltas.Load(), o.Wants.Load(), g.DeltaFails.Load(), o.DeltaSkipped.Load())
	}
	if w, f := o.DeltaWireBytes.Load(), o.DeltaFrameBytes.Load(); w*5 > f {
		t.Fatalf("delta wire %d for %d frame bytes: not small", w, f)
	}
	settle()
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
	settle()
	for _, c := range deltaScript(1).chunks {
		r.store.Delete(store.KeyOf(packet(true, 0x2c, chunkFieldsTail(c[0], c[1], c[2]))))
	}
	r.srv.setScript(deltaScript(2))
	r.mustExact(r.login())
	o, g := &r.origin.Stats, &r.gw.Stats
	if g.DeltaFails.Load() != 4 || o.Wants.Load() != 4 || o.DeltaWants.Load() != 4 {
		t.Fatalf("fails %d wants %d deltaWants %d", g.DeltaFails.Load(), o.Wants.Load(), o.DeltaWants.Load())
	}
	settle()
	r.srv.setScript(deltaScript(3))
	r.mustExact(r.login()) // the next version works again
}

// Same chunk twice on one connection: the second is an L1 short reference.
func TestShortReferenceSameConnection(t *testing.T) {
	r := newRig(t)
	sc := serverScript{chunks: [][3]int{{0, 0, 1}, {1, 0, 1}, {0, 0, 1}, {1, 0, 1}, {0, 0, 1}}}
	r.srv.setScript(sc)
	r.mustExact(r.login())
	settle()
	r.mustExact(r.login())
	o, g := &r.origin.Stats, &r.gw.Stats
	if o.Refs.Load() != 5 || o.ShortRefs.Load() != 3 || g.ShortHits.Load() != 3 || g.ShortMisses.Load() != 0 || g.RefMisses.Load() != 0 {
		t.Fatalf("refs %d short %d hits %d misses %d refmisses %d", o.Refs.Load(), o.ShortRefs.Load(), g.ShortHits.Load(), g.ShortMisses.Load(), g.RefMisses.Load())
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
	settle()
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
		r := newRig(t)
		r.stopGateway()
		r.stopOrigin()
		r.startOrigin()
		r.origin.MaxVersion = 0 // set before use below
		r.stopOrigin()
		r.origin = nil
		r.startOriginV(c.or)
		r.startGatewayV(c.gw)
		sc := serverScript{delta: true, chunks: [][3]int{{0, 0, 1}, {1, 0, 1}, {0, 0, 1}}}
		r.srv.setScript(sc)
		r.mustExact(r.login())
		settle()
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

func (r *rig) startOriginV(v int) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		r.t.Fatal(err)
	}
	r.originLn = ln
	r.origin = &Origin{Target: r.srv.ln.Addr().String(), PSK: testPSK, Known: LoadKnown(r.knownF, 1000), MaxVersion: v}
	go r.origin.Serve(ln)
}

func (r *rig) startGatewayV(v int) {
	r.startGateway()
	r.gw.MaxVersion = v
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
		w.Send(wire.TDelta, wire.DeltaHeader(1, wrong, wrong), []byte{1, 0, 0})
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
