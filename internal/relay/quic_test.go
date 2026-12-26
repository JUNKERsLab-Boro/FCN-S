package relay

import (
	"bytes"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"fcns/internal/transport"
)

// quicRig is a rig whose sessions go over QUIC.
func quicRig(t *testing.T, conns int, control bool) (*rig, *transport.Client) {
	t.Helper()
	r := newRig(t)
	r.stopGateway()
	r.stopOrigin()
	qs, err := transport.Listen("127.0.0.1:0", transport.Options{PSK: testPSK})
	if err != nil {
		t.Fatal(err)
	}
	r.quicServer, r.originLn = qs, nil
	r.startOrigin()
	qc, err := transport.NewClient(transport.ClientOptions{Options: transport.Options{PSK: testPSK}, Addr: qs.Addr().String(), Conns: conns, Control: control})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.stopGateway(); r.stopOrigin(); qc.Close(); qs.Close() })
	r.quicClient = qc
	r.startGateway()
	return r, qc
}

func eachQUIC(t *testing.T, f func(t *testing.T, conns int, control bool)) {
	for _, conns := range []int{0, 1} {
		for _, control := range []bool{false, true} {
			t.Run(fmt.Sprintf("conns=%d,control=%v", conns, control), func(t *testing.T) { t.Parallel(); f(t, conns, control) })
		}
	}
}

// DATA, then references, then changed chunks (DELTA), then a lost object (WANT):
// the player gets the server's bytes.
func TestQUICByteExact(t *testing.T) {
	eachQUIC(t, func(t *testing.T, conns int, control bool) {
		r, _ := quicRig(t, conns, control)
		for range 3 {
			r.mustExact(r.login())
		}
		if r.gw.Stats.RefHits.Load() == 0 {
			t.Fatal("no references")
		}
		r.srv.setScript(serverScript{chunks: [][3]int{{0, 0, 2}, {1, 0, 2}, {0, 1, 1}}})
		r.mustExact(r.login())
		r.stopGateway()
		r.cacheDir = t.TempDir() // the origin still believes the old epoch's objects are cached
		r.startGateway()
		r.mustExact(r.login())
		if n := r.gw.Stats.Errors.Load(); n != 0 {
			t.Fatalf("%d errors", n)
		}
	})
}

// Keep Alives keep their own order and all other frames theirs, for many players at once.
func TestQUICOrder(t *testing.T) {
	eachQUIC(t, func(t *testing.T, conns int, control bool) {
		r, _ := quicRig(t, conns, control)
		sc := many(60, 250*time.Millisecond)
		r.srv.setScript(sc)
		wantIDs, wantRest := split(t, sc.bytes(), sc)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() {
				for round := range 3 {
					ids, rest := split(t, r.login(), sc)
					if !slices.Equal(ids, wantIDs) || !slices.EqualFunc(rest, wantRest, bytes.Equal) {
						t.Errorf("round %d: stream differs", round)
					}
				}
			})
		}
		wg.Wait()
		if n := r.gw.Stats.PrioWrites.Load(); control != (n > 0) {
			t.Fatalf("control stream frames: %d", n)
		}
	})
}

// TCP keeps working on an origin that also serves QUIC, and is what an old gateway uses.
func TestQUICOriginStillServesTCP(t *testing.T) {
	r, qc := quicRig(t, 1, true)
	r.stopGateway()
	r.quicClient = nil
	r.startGateway()
	r.mustExact(r.login())
	r.mustExact(r.login())
	if qc.Sessions.Load() != 0 || r.gw.Stats.RefHits.Load() == 0 {
		t.Fatal("not over TCP")
	}
}

// Players who load the same chunks at the same time get each in full only once.
func TestQUICSharesWhatIsOnItsWay(t *testing.T) {
	eachQUIC(t, func(t *testing.T, conns int, control bool) {
		r, _ := quicRig(t, conns, control)
		sc := manyChunks(200)
		r.srv.setScript(sc)
		var wg sync.WaitGroup
		for range 8 {
			wg.Go(func() { r.mustExact(r.login()) })
		}
		wg.Wait()
		// not exactly 200: two sessions can look a chunk up at the same instant
		if n := r.gw.Stats.Datas.Load(); n > 300 || r.gw.Stats.RefMisses.Load() != 0 {
			t.Fatalf("%d DATA for 200 chunks, %d misses", n, r.gw.Stats.RefMisses.Load())
		}
	})
}

// What was on its way never arrives (its session died): asked for again, only the first after a wait.
func TestQUICSharedObjectLost(t *testing.T) {
	r, _ := quicRig(t, 1, false)
	sc := manyChunks(30)
	r.srv.setScript(sc)
	for _, k := range chunkKeys(sc) {
		r.origin.sending.add(k)
	}
	start := time.Now()
	r.mustExact(r.login())
	if n, d := r.gw.Stats.RefMisses.Load(), time.Since(start); n != 30 || d > 3*shareWait {
		t.Fatalf("%d misses, %v", n, d)
	}
}

// Players on one connection whose servers' chunks differ at the same positions: nobody
// ever gets a chunk, reference or delta base that belongs to another player's world.
func TestQUICSessionsStayApart(t *testing.T) {
	eachQUIC(t, func(t *testing.T, conns int, control bool) {
		r, _ := quicRig(t, conns, control)
		world := func(i int) serverScript {
			sc := serverScript{delta: true}
			for x := range 60 {
				v := i
				if x%3 == 0 {
					v = 0 // the same for all: shared
				}
				sc.chunks = append(sc.chunks, [3]int{x, 0, v})
			}
			return sc
		}
		r.srv.mu.Lock()
		r.srv.pick = func(got []byte) serverScript { return world(int(got[len(got)-1])) }
		r.srv.mu.Unlock()
		for round := range 3 {
			var wg sync.WaitGroup
			for i := range 8 {
				wg.Go(func() {
					id := byte((i + round) % 8) // another world than last time: old entries of others are around
					got := r.session(774, 2, frame(append(append(varint(0), "login"...), id)))
					if !bytes.Equal(got, world(int(id)).bytes()) {
						t.Errorf("round %d: player of world %d got other bytes", round, id)
					}
				})
			}
			wg.Wait()
		}
		if s := &r.gw.Stats; s.RefHits.Load() == 0 || s.Deltas.Load() == 0 {
			t.Fatalf("nothing shared: %d references, %d deltas", s.RefHits.Load(), s.Deltas.Load())
		}
	})
}
