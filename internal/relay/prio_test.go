package relay

import (
	"bytes"
	"encoding/binary"
	"io"
	"net"
	"slices"
	"sync"
	"testing"
	"time"
)

func prioRig(t *testing.T) *rig {
	t.Helper()
	r := newRig(t)
	r.stopGateway()
	r.stopOrigin()
	r.originLn = nil
	r.prio = true
	r.startOrigin()
	r.startGateway()
	return r
}

// many sends n chunks with a Keep Alive after each: a sixth of them at once, before the
// priority connection can be up, and the rest after a pause.
func many(n int, pause time.Duration) serverScript {
	sc := serverScript{keepalives: true, pause: pause}
	for i := range n {
		c := [3]int{0, i, 1} // Keep Alive ids 0..n-1
		if i < n/6 {
			sc.chunks = append(sc.chunks, c)
		} else {
			sc.after = append(sc.after, c)
		}
	}
	return sc
}

// split separates the Keep Alive ids (in arrival order) from all other frames.
func split(t *testing.T, stream []byte, sc serverScript) (ids []uint64, rest [][]byte) {
	t.Helper()
	ka := map[string]uint64{}
	for _, c := range slices.Concat(sc.chunks, sc.after) {
		id := uint64(c[0]*1000 + c[1])
		ka[string(packet(true, 0x2b, binary.BigEndian.AppendUint64(nil, id)))] = id
	}
	for _, f := range splitFrames(t, stream) {
		if id, ok := ka[string(f)]; ok {
			ids = append(ids, id)
		} else {
			rest = append(rest, f)
		}
	}
	return ids, rest
}

// Over the priority connection no Keep Alive is lost, repeated or reordered,
// and all other frames arrive unchanged and in order.
func TestPrioConnectionNoLossNoReorder(t *testing.T) {
	r := prioRig(t)
	sc := many(60, 250*time.Millisecond)
	r.srv.setScript(sc)
	wantIDs, wantRest := split(t, sc.bytes(), sc)
	if len(wantIDs) != 60 || !slices.IsSorted(wantIDs) {
		t.Fatalf("script: %d ids", len(wantIDs))
	}
	for round := range 6 { // later rounds are mostly references
		ids, rest := split(t, r.login(), sc)
		if !slices.Equal(ids, wantIDs) {
			t.Fatalf("round %d: keep alives %v", round, ids)
		}
		if !slices.EqualFunc(rest, wantRest, bytes.Equal) {
			t.Fatalf("round %d: other frames differ (%d, want %d)", round, len(rest), len(wantRest))
		}
	}
	if n := r.gw.Stats.PrioWrites.Load(); n != 360 || r.gw.Stats.Errors.Load() != 0 {
		t.Fatalf("prio writes %d (want 360), errors %d", n, r.gw.Stats.Errors.Load())
	}
}

// Keep Alives that come before the control stream is up go in line; the later ones
// use it all the same, and none overtakes another.
func TestPrioLateControlStream(t *testing.T) {
	r := prioRig(t)
	r.stopGateway()
	r.prioDelay = 100 * time.Millisecond
	r.startGateway()
	sc := many(60, 400*time.Millisecond)
	r.srv.setScript(sc)
	wantIDs, wantRest := split(t, sc.bytes(), sc)
	for round := range 3 {
		ids, rest := split(t, r.login(), sc)
		if !slices.Equal(ids, wantIDs) || !slices.EqualFunc(rest, wantRest, bytes.Equal) {
			t.Fatalf("round %d: stream differs, keep alives %v", round, ids)
		}
	}
	if n := r.gw.Stats.PrioWrites.Load(); n < 150 {
		t.Fatalf("prio writes %d (want at least 150: all but the first 10 of each session)", n)
	}
}

// Without a reachable priority listener everything stays on the tunnel, byte for byte.
func TestPrioUnreachableFallsBack(t *testing.T) {
	r := prioRig(t)
	r.stopGateway()
	r.prioLn.Close()
	r.startGateway()
	r.mustExact(r.login())
	if n := r.gw.Stats.PrioWrites.Load(); n != 0 {
		t.Fatalf("prio writes %d", n)
	}
}

// cutProxy forwards to addr until cut.
type cutProxy struct {
	ln    net.Listener
	mu    sync.Mutex
	conns []net.Conn
}

func newCutProxy(t *testing.T, addr string) *cutProxy {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &cutProxy{ln: ln}
	t.Cleanup(func() { ln.Close(); p.cut() })
	go func() {
		for {
			a, err := ln.Accept()
			if err != nil {
				return
			}
			b, err := net.Dial("tcp", addr)
			if err != nil {
				a.Close()
				continue
			}
			p.mu.Lock()
			p.conns = append(p.conns, a, b)
			p.mu.Unlock()
			go func() { io.Copy(a, b); a.Close() }()
			go func() { io.Copy(b, a); b.Close() }()
		}
	}()
	return p
}

func (p *cutProxy) cut() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, c := range p.conns {
		c.Close()
	}
}

// If only one of the two connections fails, the session ends: it never goes on
// with Keep Alives missing.
func TestPrioOneSidedDisconnect(t *testing.T) {
	for _, which := range []string{"priority", "tunnel"} {
		t.Run(which, func(t *testing.T) {
			r := prioRig(t)
			prioP := newCutProxy(t, r.prioLn.Addr().String())
			mainP := newCutProxy(t, r.originLn.Addr().String())
			r.stopGateway()
			realPrio, realMain := r.prioLn, r.originLn
			r.prioLn, r.originLn = prioP.ln, mainP.ln
			r.startGateway()
			defer func() { r.prioLn, r.originLn = realPrio, realMain }()

			// the first Keep Alives go over the priority connection, then silence
			sc := many(5, 300*time.Millisecond)
			sc.chunks, sc.after = sc.after, [][3]int{{1, 0, 1}}
			sc.pause = 3 * time.Second
			r.srv.setScript(sc)
			c, err := net.Dial("tcp", r.gwLn.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.Write(append(handshake(774, 2), frame(append(varint(0), "login start"...))...))
			time.AfterFunc(800*time.Millisecond, func() {
				if which == "priority" {
					prioP.cut()
				} else {
					mainP.cut()
				}
			})
			t0 := time.Now()
			c.SetReadDeadline(t0.Add(10 * time.Second))
			got, _ := io.ReadAll(c)
			if d := time.Since(t0); d > 2500*time.Millisecond {
				t.Fatalf("session still open %v after the cut", d)
			}
			if bytes.Contains(got, packet(true, 0x2b, binary.BigEndian.AppendUint64(nil, 1000))) {
				t.Fatal("data sent after the cut arrived")
			}
		})
	}
}
