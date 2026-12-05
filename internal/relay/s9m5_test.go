package relay

import (
	"net"
	"runtime"
	"testing"
	"time"

	"fcns/internal/wire"
)

func manyChunks(n int) serverScript {
	var cs [][3]int
	for i := 0; i < n; i++ {
		cs = append(cs, [3]int{i, i * 3, 1})
	}
	return serverScript{chunks: cs}
}

// Only the origin restarts: it reloads what the gateway confirmed.
func TestOriginRestartOnly(t *testing.T) {
	r := newRig(t)
	r.mustExact(r.login())
	time.Sleep(50 * time.Millisecond)
	r.stopOrigin()
	r.startOrigin()
	r.mustExact(r.login())
	if r.origin.Stats.Refs.Load() != 4 || r.gw.Stats.RefHits.Load() != 4 {
		t.Fatalf("after origin restart: refs %d hits %d", r.origin.Stats.Refs.Load(), r.gw.Stats.RefHits.Load())
	}
}

// References are batched; a miss in the middle of a batch is fetched and
// everything after it waits, in order.
func TestMissesInsideBatches(t *testing.T) {
	r := newRig(t)
	sc := manyChunks(60)
	r.srv.setScript(sc)
	r.mustExact(r.login())
	time.Sleep(50 * time.Millisecond)
	for i, k := range chunkKeys(sc) {
		if i%3 == 1 {
			r.store.Delete(k)
		}
	}
	r.mustExact(r.login())
	if m := r.gw.Stats.RefMisses.Load(); m != 20 {
		t.Fatalf("misses %d, want 20", m)
	}
	if r.origin.Stats.Wire[wire.TBatch].Load() == 0 {
		t.Fatal("no batches sent")
	}
	time.Sleep(50 * time.Millisecond)
	r.mustExact(r.login())
}

// Revisit cost: REF items and ACKs are batched (measured bytes per chunk).
func TestRevisitWireBytes(t *testing.T) {
	r := newRig(t)
	sc := manyChunks(100)
	r.srv.setScript(sc)
	r.mustExact(r.login())
	time.Sleep(50 * time.Millisecond)
	b0, a0 := r.origin.Stats.Wire[wire.TBatch].Load(), r.gw.Stats.Wire[wire.TAck].Load()
	r.mustExact(r.login())
	b, a := r.origin.Stats.Wire[wire.TBatch].Load()-b0, r.gw.Stats.Wire[wire.TAck].Load()-a0
	// per chunk: 35 B REF item + the 18 B light packet item, plus batch
	// framing; v1 needed 65 B per REF message + RAW messages + 29 B per ACK
	if perChunk := float64(b) / 100; perChunk > 60 {
		t.Fatalf("revisit: %.1f B per chunk in batches", perChunk)
	}
	if a > 29*10 {
		t.Fatalf("revisit: %d B of ACKs for 100 chunks", a)
	}
	t.Logf("revisit per chunk: batch %.1f B, ack %.2f B", float64(b)/100, float64(a)/100)
}

// A client that disconnects mid-stream does not hurt later sessions and
// leaves no goroutines behind.
func TestClientDisconnectMidStream(t *testing.T) {
	r := newRig(t)
	r.srv.setScript(manyChunks(200))
	r.mustExact(r.login())
	time.Sleep(50 * time.Millisecond)
	base := runtime.NumGoroutine()
	t0 := time.Now()
	for i := 0; i < 20; i++ {
		c, err := net.Dial("tcp", r.gwLn.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c.Write(append(handshake(774, 2), frame(append(varint(0), "login start"...))...))
		buf := make([]byte, 3000)
		c.Read(buf)
		c.Close()
	}
	t.Logf("20 aborted sessions: %v", time.Since(t0))
	t1 := time.Now()
	r.mustExact(r.login())
	t.Logf("next login: %v", time.Since(t1))
	deadline := time.Now().Add(5 * time.Second)
	for runtime.NumGoroutine() > base+4 && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if g := runtime.NumGoroutine(); g > base+4 {
		t.Fatalf("goroutines %d, before %d", g, base)
	}
}

// The origin vanishes mid-stream: the client's connection ends (no hang),
// and after the origin is back, sessions are exact again.
func TestOriginDownAndBack(t *testing.T) {
	r := newRig(t)
	r.srv.setScript(manyChunks(50))
	r.mustExact(r.login())
	r.stopOrigin()
	c, err := net.Dial("tcp", r.gwLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	c.Write(handshake(774, 2))
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	buf := make([]byte, 100)
	if _, err := c.Read(buf); err == nil {
		t.Fatal("got data with the origin down")
	} else if ne, ok := err.(net.Error); ok && ne.Timeout() {
		t.Fatal("client hung with the origin down")
	}
	c.Close()
	r.startOrigin()
	r.mustExact(r.login())
}

// Many sequential sessions: heap and goroutines stay flat (no retention).
func TestLongRunNoGrowth(t *testing.T) {
	if testing.Short() {
		t.Skip()
	}
	r := newRig(t)
	r.srv.setScript(manyChunks(50))
	var m0, m1 runtime.MemStats
	for i := 0; i < 50; i++ {
		r.mustExact(r.login())
	}
	runtime.GC()
	runtime.ReadMemStats(&m0)
	g0 := runtime.NumGoroutine()
	for i := 0; i < 300; i++ {
		r.mustExact(r.login())
	}
	time.Sleep(100 * time.Millisecond)
	runtime.GC()
	runtime.ReadMemStats(&m1)
	if m1.HeapInuse > m0.HeapInuse+8<<20 {
		t.Fatalf("heap grew %d -> %d", m0.HeapInuse, m1.HeapInuse)
	}
	if g := runtime.NumGoroutine(); g > g0+4 {
		t.Fatalf("goroutines %d -> %d", g0, g)
	}
	t.Logf("heap %d KiB -> %d KiB over 300 sessions", m0.HeapInuse>>10, m1.HeapInuse>>10)
}

// A queue limit exceeded behind a missing object ends only that connection.
func TestQueueLimitEndsOnlyThatConnection(t *testing.T) {
	r := newRig(t)
	sc := manyChunks(100)
	r.srv.setScript(sc)
	r.mustExact(r.login())
	time.Sleep(50 * time.Millisecond)
	r.stopGateway()
	r.queueMax = 1 // every wait overflows
	r.startGateway()
	r.store.Delete(chunkKeys(sc)[0])
	got := r.login()
	if len(got) >= len(r.expect()) {
		t.Fatal("stream completed despite the queue limit")
	}
	if want := r.expect(); string(got) != string(want[:len(got)]) {
		t.Fatal("bytes before the cut differ")
	}
	r.stopGateway()
	r.queueMax = 0
	r.startGateway()
	r.mustExact(r.login())
}
