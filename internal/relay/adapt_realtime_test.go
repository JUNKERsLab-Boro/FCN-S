package relay

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"math/rand"
	"os"
	"sync"
	"testing"
	"time"
)

// Wall-clock companion of the virtual-clock adaptive tests: the real Pacer against a goroutine
// line model. Depends on the machine's load, so it only runs when asked for and only reports.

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
	jitter  time.Duration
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
	delay := l.oneWay + time.Duration(rand.Int63n(int64(l.jitter)+1))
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

func TestAdaptiveRealTime(t *testing.T) {
	if os.Getenv("FCNS_REALTIME") == "" {
		t.Skip("set FCNS_REALTIME=1")
	}
	for _, jit := range []time.Duration{0, 10 * time.Millisecond, 30 * time.Millisecond} {
		r := startAdaptive(t, 4<<20, 40_000, 100_000)
		r.line.mu.Lock()
		r.line.jitter = jit
		r.line.mu.Unlock()
		go feed(r.pace, 60, 500_000, bytes.Repeat([]byte{'x'}, 4000))
		var trace []string
		floor, recovered := 0, -1
		for s := 1; s <= 60; s++ {
			time.Sleep(time.Second)
			if s == 30 {
				r.line.setRate(400_000)
			}
			rate := r.ctl.Rate()
			trace = append(trace, fmt.Sprintf("%.0f", rate/1000))
			if rate > 0 && rate <= 21_000 && s <= 30 {
				floor++
			}
			if s > 30 && recovered < 0 && (rate == 0 || rate >= 150_000) {
				recovered = s - 30
			}
		}
		r.close()
		t.Logf("jitter %v: %d of 30 s at the floor, recovered %d s after the line got faster; KB/s %v", jit, floor, recovered, trace)
	}
}
