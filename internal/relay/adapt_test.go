package relay

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"net"
	"sync"
	"testing"
	"time"

	"fcns/internal/wire"
)

func pongFrame(pong, threshold int, id uint32) []byte {
	var body []byte
	if threshold >= 0 {
		body = append(body, 0)
	}
	body = append(body, byte(pong))
	body = binary.BigEndian.AppendUint32(body, id)
	return append([]byte{byte(len(body))}, body...)
}

// The filter removes exactly the probe Pongs, however the stream is cut into reads.
func TestServerFilterRemovesOnlyProbePongs(t *testing.T) {
	r := rand.New(rand.NewSource(1))
	for _, th := range []int{-1, 256} {
		var in, want bytes.Buffer
		var got []uint32
		wantIDs := 0
		for i := 0; i < 400; i++ {
			switch r.Intn(5) {
			case 0: // our probe's answer
				in.Write(pongFrame(44, th, probeMagic|uint32(i)))
				wantIDs++
			case 1: // the server's own Pong (not ours): must pass
				f := pongFrame(44, th, uint32(i)) // magic bits not set
				in.Write(f)
				want.Write(f)
			case 2: // a long frame
				body := make([]byte, 20+r.Intn(3000))
				r.Read(body)
				f := append(binary.AppendUvarint(nil, uint64(len(body))), body...)
				in.Write(f)
				want.Write(f)
			default: // a short frame of another type
				body := make([]byte, 1+r.Intn(12))
				r.Read(body)
				body[0] = 0x10
				f := append([]byte{byte(len(body))}, body...)
				in.Write(f)
				want.Write(f)
			}
		}
		f := &serverFilter{}
		f.arm(44, th)
		var out bytes.Buffer
		b := in.Bytes()
		for len(b) > 0 { // random read sizes
			n := min(1+r.Intn(40), len(b))
			out.Write(f.Filter(b[:n], func(id uint32) { got = append(got, id) }))
			b = b[n:]
		}
		if !bytes.Equal(out.Bytes(), want.Bytes()) || len(got) != wantIDs {
			t.Fatalf("threshold %d: out %d bytes want %d, pongs %d want %d", th, out.Len(), want.Len(), len(got), wantIDs)
		}
	}
}

// Before arming (and on garbage) nothing is touched.
func TestServerFilterUnarmedAndGarbage(t *testing.T) {
	f := &serverFilter{}
	in := append(pongFrame(44, -1, probeMagic|1), 5, 1, 2, 3, 4, 5)
	if out := f.Filter(in, func(uint32) { t.Fatal("pong seen unarmed") }); !bytes.Equal(out, in) {
		t.Fatal("unarmed filter changed the stream")
	}
	g := &serverFilter{}
	g.arm(44, -1)
	junk := []byte{0xff, 0xff, 0xff, 0xff, 1, 2, 3}
	if out := g.Filter(junk, func(uint32) {}); !bytes.Equal(out, junk) {
		t.Fatal("garbage altered")
	}
	if out := g.Filter(pongFrame(44, -1, probeMagic|1), func(uint32) { t.Fatal("after garbage the filter must stay off") }); len(out) == 0 {
		t.Fatal("stream swallowed after garbage")
	}
}

// ---- the controller against a simulated line ----

// simLine is the path to a player: a buffer (proxy, nginx, kernel) in front of a line
// that drains at a rate which can change, plus a fixed delay each way. Ping frames
// that drain come back as Pongs through onPong.
type simLine struct {
	mu      sync.Mutex
	cond    *sync.Cond
	buf     []byte
	cap     int
	rate    float64
	oneWay  time.Duration
	closed  bool
	drained int
	onPing  func(n uint32)
	ping    int
	th      int
	pend    []byte
	free    time.Time
}

func newSimLine(capacity int, rate float64, oneWay time.Duration, ping, th int) *simLine {
	l := &simLine{cap: capacity, rate: rate, oneWay: oneWay, ping: ping, th: th}
	l.cond = sync.NewCond(&l.mu)
	go l.run()
	return l
}

func (l *simLine) setRate(r float64) { l.mu.Lock(); l.rate = r; l.mu.Unlock() }

func (l *simLine) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for len(l.buf)+len(b) > l.cap && len(l.buf) > 0 && !l.closed {
		l.cond.Wait()
	}
	l.buf = append(l.buf, b...)
	l.cond.Broadcast()
	return len(b), nil
}

func (l *simLine) run() {
	for {
		l.mu.Lock()
		for len(l.buf) == 0 && !l.closed {
			l.cond.Wait()
		}
		if l.closed {
			l.mu.Unlock()
			return
		}
		n := min(len(l.buf), 1460)
		chunk := append([]byte(nil), l.buf[:n]...)
		l.buf = l.buf[n:]
		rate := l.rate
		l.cond.Broadcast()
		l.mu.Unlock()
		// pace by a schedule, not a sleep per chunk (a sleep is 1 ms at best)
		if l.free.Before(time.Now()) {
			l.free = time.Now()
		}
		l.free = l.free.Add(time.Duration(float64(n) / rate * float64(time.Second)))
		if d := time.Until(l.free); d > time.Millisecond {
			time.Sleep(d)
		}
		l.mu.Lock()
		l.drained += n
		l.pend = append(l.pend, chunk...)
		// find whole probe frames in what drained (they are written whole and are small)
		for {
			ok, used := l.takePing()
			if !ok {
				break
			}
			l.pend = l.pend[used:]
		}
		l.mu.Unlock()
	}
}

// takePing: is a probe Ping frame at the start of pend? Other bytes before it are skipped by
// scanning for the frame signature.
func (l *simLine) takePing() (bool, int) {
	want := pingFrame(l.ping, l.th, 0)
	sig := want[:len(want)-4] // length, (data length), id, then the magic's first bytes follow
	i := bytes.Index(l.pend, append(append([]byte(nil), sig...), 0x46))
	if i < 0 || len(l.pend) < i+len(want) {
		if len(l.pend) > 4096 && i < 0 {
			l.pend = l.pend[len(l.pend)-64:]
		}
		return false, 0
	}
	n := binary.BigEndian.Uint32(l.pend[i+len(sig):]) & 0xFFFFF
	cb := l.onPing
	delay := l.oneWay
	go func() { time.Sleep(delay); cb(n) }()
	return true, i + len(want)
}

func (l *simLine) close() { l.mu.Lock(); l.closed = true; l.cond.Broadcast(); l.mu.Unlock() }

type adaptiveRun struct {
	line  *simLine
	pace  *Pacer
	ctl   *rateControl
	rtts  chan time.Duration
	sent  map[uint32]probeRec
	smu   sync.Mutex
	stop  chan struct{}
	probe int
}

func startAdaptive(t *testing.T, capacity int, lineRate float64, initial float64) *adaptiveRun {
	r := &adaptiveRun{stop: make(chan struct{}), sent: map[uint32]probeRec{}, rtts: make(chan time.Duration, 4096)}
	r.line = newSimLine(capacity, lineRate, 30*time.Millisecond, 59, 256)
	r.pace = NewPacer(r.line, initial, 16<<20)
	r.ctl = newRateControl(initial, 20<<10, 64<<20)
	r.line.onPing = func(n uint32) {
		r.smu.Lock()
		rec, ok := r.sent[n]
		delete(r.sent, n)
		r.smu.Unlock()
		if !ok {
			return
		}
		rtt := time.Since(rec.at) // the pong's way back adds the line's one-way delay again (the delay below)
		r.pace.SetRate(r.ctl.Sample(time.Now(), rtt, r.pace.Written(), rec.written))
		select {
		case r.rtts <- rtt:
		default:
		}
	}
	go func() {
		tk := time.NewTicker(250 * time.Millisecond)
		defer tk.Stop()
		for n := uint32(1); ; n++ {
			select {
			case <-r.stop:
				return
			case <-tk.C:
			}
			r.smu.Lock()
			r.sent[n] = probeRec{time.Now(), r.pace.Written()}
			var oldest time.Duration
			for _, v := range r.sent {
				oldest = max(oldest, time.Since(v.at))
			}
			r.smu.Unlock()
			r.pace.SetRate(r.ctl.Tick(time.Now(), oldest, r.pace.Written()))
			r.pace.WritePrio(pingFrame(59, 256, n))
		}
	}()
	return r
}

func (r *adaptiveRun) close() { close(r.stop); r.pace.Abort(); r.line.close() }

func feed(p *Pacer, secs float64, perSec int, frame []byte) {
	end := time.Now().Add(time.Duration(secs * float64(time.Second)))
	for time.Now().Before(end) {
		p.Write(frame)
		time.Sleep(time.Duration(float64(len(frame)) / float64(perSec) * float64(time.Second)))
	}
}

// A line much slower than the starting rate: the rate comes down, the queue stays short
// (small round trips), and when the line speeds up the rate follows.
func TestAdaptiveFollowsTheLine(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about 25 s")
	}
	r := startAdaptive(t, 4<<20, 40_000, 100_000) // 40 KB/s line, started at 100 KB/s
	defer r.close()
	frame := bytes.Repeat([]byte{'x'}, 4000)
	go feed(r.pace, 45, 500_000, frame) // the server offers 500 KB/s
	time.Sleep(14 * time.Second)        // the first seconds are the transient: the starting rate was far too high
	for len(r.rtts) > 0 {
		<-r.rtts
	}
	time.Sleep(8 * time.Second)
	slow := r.ctl.Rate()
	var rtts []time.Duration
drain:
	for {
		select {
		case d := <-r.rtts:
			rtts = append(rtts, d)
		default:
			break drain
		}
	}
	var worst time.Duration
	for _, d := range rtts {
		worst = max(worst, d)
	}
	t.Logf("settled on a 40 KB/s line: rate %.0f KB/s, %d probe answers in 8 s, worst round trip %v", slow/1000, len(rtts), worst)
	if slow > 100_000 || slow < 20_000 {
		t.Fatalf("rate %.0f B/s on a 40 KB/s line", slow)
	}
	if len(rtts) < 8 || worst > 1500*time.Millisecond {
		t.Fatalf("queue not kept short: %d answers, worst round trip %v", len(rtts), worst)
	}
	r.line.setRate(400_000) // the line improves
	time.Sleep(14 * time.Second)
	fast := r.ctl.Rate()
	t.Logf("12 s after the line got 10x faster: rate %.0f KB/s", fast/1000)
	if fast != 0 && fast < 150_000 {
		t.Fatalf("rate did not recover: %.0f B/s", fast)
	}
}

// A healthy fast line is not limited for long.
func TestAdaptiveUnlimitsAFastLine(t *testing.T) {
	if testing.Short() {
		t.Skip("takes about 10 s")
	}
	r := startAdaptive(t, 4<<20, 20_000_000, 100_000)
	defer r.close()
	frame := bytes.Repeat([]byte{'x'}, 8000)
	go feed(r.pace, 9, 3_000_000, frame)
	time.Sleep(9 * time.Second)
	if rate := r.ctl.Rate(); rate != 0 && rate < 3_000_000 {
		t.Fatalf("rate still %.0f B/s on a 20 MB/s line", rate)
	}
}

// Two paced players share a total budget equally; an idle one does not hold any back.
func TestGovernorSharesAmongBusyPlayers(t *testing.T) {
	g := &Governor{Total: 100_000}
	a := NewPacer(discardWriter{}, 0, 1<<20)
	b := NewPacer(discardWriter{}, 0, 1<<20)
	a.SetGovernor(g)
	b.SetGovernor(g)
	defer a.Abort()
	defer b.Abort()
	if got := a.effective(); got != 100_000 {
		t.Fatalf("alone: %v", got)
	}
	g.join(a, true)
	g.join(b, true)
	if got := a.effective(); got != 50_000 {
		t.Fatalf("two busy: %v", got)
	}
	g.join(b, false)
	if got := a.effective(); got != 100_000 {
		t.Fatalf("one idle: %v", got)
	}
}

type discardWriter struct{}

func (discardWriter) Write(b []byte) (int, error) { return len(b), nil }

// End to end through the real gateway and origin: probes are sent, a player that answers them
// is measured, and the server never sees a probe answer.
func TestProbesEndToEnd(t *testing.T) {
	r := newRig(t)
	r.stopGateway()
	r.gwAuto, r.gwRate = true, 5_000_000
	r.startGateway()
	r.srv.setScript(serverScript{keepalives: true, pause: 1800 * time.Millisecond, chunks: [][3]int{{0, 0, 1}, {1, 0, 1}}, after: [][3]int{{0, 1, 1}}})
	c, err := net.Dial("tcp", r.gwLn.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	sent := append(handshake(774, 2), frame(append(varint(0), "login start"...))...)
	c.Write(sent)
	// read frames, answer probe pings (play Ping 59) with Pong 44
	buf := make([]byte, 0, 1<<16)
	tmp := make([]byte, 4096)
	pings := 0
	end := time.Now().Add(6 * time.Second)
	c.SetReadDeadline(end)
	done := false
	for !done {
		n, err := c.Read(tmp)
		buf = append(buf, tmp[:n]...)
		for {
			l, k := binary.Uvarint(buf)
			if k <= 0 || k+int(l) > len(buf) {
				break
			}
			body := buf[k : k+int(l)]
			buf = buf[k+int(l):]
			if len(body) == 6 && body[0] == 0 && body[1] == 59 && isProbeID(binary.BigEndian.Uint32(body[2:])) {
				pings++
				c.Write(pongFrame(44, 256, binary.BigEndian.Uint32(body[2:])))
			}
		}
		if err != nil {
			done = true
		}
	}
	if pings < 2 {
		t.Fatalf("only %d probe pings reached the player", pings)
	}
	st := &r.gw.Stats
	if st.Probes.Load() < 2 || st.ProbeReplies.Load() < 2 {
		t.Fatalf("probes %d replies %d", st.Probes.Load(), st.ProbeReplies.Load())
	}
	time.Sleep(200 * time.Millisecond)
	r.srv.mu.Lock()
	defer r.srv.mu.Unlock()
	for _, g := range r.srv.got {
		if !bytes.Equal(g, sent) {
			t.Fatalf("the server received %d bytes, the player sent %d: a probe answer leaked", len(g), len(sent))
		}
	}
}

var _ = wire.Version
