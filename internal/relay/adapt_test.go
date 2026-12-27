package relay

import (
	"bytes"
	"encoding/binary"
	"math/rand"
	"net"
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

// ---- the controller against a modelled line ----

// virtualLine drives a rateControl against a modelled path on a virtual clock: a token
// bucket (the pacer) fills a buffer that a line drains; a probe every 250 ms goes in behind
// what the buffer holds and is answered oneWay (plus seeded jitter) after it drains. No
// goroutines or sleeps, so a run depends only on its arguments, not on the machine's load.
type virtualLine struct {
	ctl               *rateControl
	now               time.Time
	lineRate, offered float64
	written, drained  float64
	credit, backlog   float64
	jitter            *rand.Rand
	jitterMax         time.Duration
	every             time.Duration // probe interval (0: 250 ms)
	probes, answers   []virtualProbe
}

type virtualProbe struct {
	at, due time.Time
	written uint64
}

func (v *virtualLine) interval() time.Duration {
	if v.every > 0 {
		return v.every
	}
	return 250 * time.Millisecond
}

// run advances d in 1 ms steps and returns the round trips answered meanwhile.
func (v *virtualLine) run(d time.Duration) (rtts []time.Duration) {
	const step, bufCap = time.Millisecond, 4 << 20
	for end := v.now.Add(d); v.now.Before(end); v.now = v.now.Add(step) {
		rate := v.ctl.Rate()
		v.backlog = min(v.backlog+v.offered*step.Seconds(), 16<<20)
		send := min(v.backlog, bufCap-(v.written-v.drained))
		if rate > 0 {
			v.credit = min(v.credit+rate*step.Seconds(), max(rate/20, 4096))
			send = min(send, v.credit)
			v.credit -= send
		}
		v.written += send
		v.backlog -= send
		v.drained = min(v.drained+v.lineRate*step.Seconds(), v.written)
		for len(v.probes) > 0 && float64(v.probes[0].written) <= v.drained {
			p := v.probes[0]
			v.probes = v.probes[1:]
			p.due = v.now.Add(30*time.Millisecond + time.Duration(v.jitter.Int63n(int64(v.jitterMax)+1)))
			if n := len(v.answers); n > 0 && p.due.Before(v.answers[n-1].due) {
				p.due = v.answers[n-1].due // a stream: answers keep their order
			}
			v.answers = append(v.answers, p)
		}
		for len(v.answers) > 0 && !v.answers[0].due.After(v.now) {
			p := v.answers[0]
			v.answers = v.answers[1:]
			rtt := v.now.Sub(p.at)
			v.ctl.Sample(v.now, rtt, uint64(v.written), p.written)
			rtts = append(rtts, rtt)
		}
		if v.now.UnixMilli()%v.interval().Milliseconds() == 0 {
			var oldest time.Duration
			for _, q := range [][]virtualProbe{v.answers, v.probes} {
				if len(q) > 0 {
					oldest = max(oldest, v.now.Sub(q[0].at))
				}
			}
			v.ctl.Tick(v.now, oldest, uint64(v.written))
			v.probes = append(v.probes, virtualProbe{at: v.now, written: uint64(v.written)})
		}
	}
	return
}

// A line much slower than the starting rate: the rate comes down, the queue stays short
// (small round trips), and when the line speeds up the rate follows.
func TestAdaptiveFollowsTheLine(t *testing.T) {
	for _, jit := range []time.Duration{0, 10 * time.Millisecond, 30 * time.Millisecond} {
		for seed := int64(1); seed <= 5; seed++ {
			v := &virtualLine{ctl: newRateControl(100_000, 20<<10, 64<<20), now: time.Unix(1000, 0),
				lineRate: 40_000, offered: 500_000, jitter: rand.New(rand.NewSource(seed)), jitterMax: jit}
			v.run(14 * time.Second) // the transient: the starting rate was far too high
			var worst time.Duration
			rtts := v.run(8 * time.Second)
			for _, d := range rtts {
				worst = max(worst, d)
			}
			slow := v.ctl.Rate()
			v.lineRate = 400_000
			v.run(14 * time.Second)
			fast := v.ctl.Rate()
			t.Logf("jitter %v seed %d: slow %.0f KB/s, %d answers, worst %v; fast %.0f KB/s", jit, seed, slow/1000, len(rtts), worst, fast/1000)
			if slow > 100_000 || slow < 20_000 {
				t.Errorf("jitter %v seed %d: rate %.0f B/s on a 40 KB/s line", jit, seed, slow)
			}
			if len(rtts) < 8 || worst > 1500*time.Millisecond {
				t.Errorf("jitter %v seed %d: queue not kept short: %d answers, worst %v", jit, seed, len(rtts), worst)
			}
			if fast != 0 && fast < 150_000 {
				t.Errorf("jitter %v seed %d: rate did not recover: %.0f B/s", jit, seed, fast)
			}
		}
	}
}

// A healthy fast line is not limited for long.
func TestAdaptiveUnlimitsAFastLine(t *testing.T) {
	for _, jit := range []time.Duration{0, 10 * time.Millisecond, 30 * time.Millisecond} {
		for seed := int64(1); seed <= 20; seed++ {
			v := &virtualLine{ctl: newRateControl(100_000, 20<<10, 64<<20), now: time.Unix(1000, 0),
				lineRate: 20_000_000, offered: 3_000_000, jitter: rand.New(rand.NewSource(seed)), jitterMax: jit}
			v.run(9 * time.Second)
			if rate := v.ctl.Rate(); rate != 0 && rate < 3_000_000 {
				t.Errorf("jitter %v seed %d: rate still %.0f B/s on a 20 MB/s line", jit, seed, rate)
			}
		}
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
