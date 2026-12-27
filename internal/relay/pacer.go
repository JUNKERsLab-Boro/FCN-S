package relay

import (
	"errors"
	"io"
	"math"
	"sync"
	"sync/atomic"
	"time"
)

// Governor shares one downstream budget (bytes/s) among the paced players that
// have bulk queued: each gets at most an equal share (and its own limit still
// applies). Players with nothing queued do not count, so an idle player does
// not hold bandwidth back from the others.
type Governor struct {
	Total  float64
	mu     sync.Mutex
	active map[*Pacer]struct{}
}

func (g *Governor) join(p *Pacer, busy bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active == nil {
		g.active = map[*Pacer]struct{}{}
	}
	if busy {
		g.active[p] = struct{}{}
	} else {
		delete(g.active, p)
	}
}

func (g *Governor) share() float64 {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.Total / float64(max(len(g.active), 1))
}

// Pacer sits between the tunnel and the player's connection (the gateway
// writes everything for one player through it). It does two things for a
// player whose line is slow or lossy, without touching any other player:
//
//   - bulk is released at no more than Rate bytes/s (with a small burst), so
//     the queues behind it (the proxy, nginx, the kernel) stay short instead
//     of filling with megabytes that a keep alive would then wait behind;
//   - a priority frame (a Keep Alive) is written before every ordered frame
//     that is still queued, at the next frame boundary.
//
// Ordered data keeps its order; only whole items are ever written, and a
// priority item is only taken between items. Rate 0 writes at once (the
// priority order still applies to what is queued).
type Pacer struct {
	w       io.Writer
	rate    atomic.Uint64 // float64 bits: bytes per second; 0: unlimited
	gov     *Governor
	maxWait time.Duration // 0: none; else the rate never falls below backlog/maxWait
	maxQ    int
	mu      sync.Mutex
	cond    *sync.Cond
	q       [][]byte
	prio    []prioItem
	ord     uint64 // ordered bytes fully written
	qBytes  int
	closed  bool
	err     error
	done    chan struct{}
	allow   float64 // token bucket, bytes
	stamp   time.Time
	written atomic.Uint64 // bytes handed to w

	// diagnostics: when each queued item arrived, and how long items waited
	qt       []time.Time
	maxBack  int
	dwellN   uint64
	dwellSum time.Duration
	dwellMax time.Duration
}

// PaceTrace is a snapshot of what the queue did (for diagnosis).
type PaceTrace struct {
	MaxBacklog int           // most bytes ever queued
	Items      uint64        // ordered items written
	DwellMean  time.Duration // time from Write to the start of the write
	DwellMax   time.Duration
}

// Trace returns the queue statistics so far.
func (p *Pacer) Trace() PaceTrace {
	p.mu.Lock()
	defer p.mu.Unlock()
	t := PaceTrace{MaxBacklog: p.maxBack, Items: p.dwellN, DwellMax: p.dwellMax}
	if p.dwellN > 0 {
		t.DwellMean = p.dwellSum / time.Duration(p.dwellN)
	}
	return t
}

var errPacerClosed = errors.New("relay: pacer closed")

// NewPacer starts a pacer writing to w. maxQueue bounds the queued bytes;
// Write blocks beyond it (so the tunnel backs up, as it does without a pacer).
func NewPacer(w io.Writer, rate float64, maxQueue int) *Pacer {
	p := &Pacer{w: w, maxQ: maxQueue, done: make(chan struct{}), stamp: time.Now()}
	if p.maxQ <= 0 {
		p.maxQ = 1 << 20
	}
	p.SetRate(rate)
	p.allow = float64(p.burstFor(rate))
	p.cond = sync.NewCond(&p.mu)
	go p.run()
	return p
}

// SetRate changes the limit (bytes per second, 0: none); safe at any time.
func (p *Pacer) SetRate(r float64) { p.rate.Store(math.Float64bits(r)) }

// SetMaxWait bounds how long queued data may wait: the rate in force is raised
// to at least backlog/d, so a queue that a low rate would hold for minutes is
// worked off in about d. 0 turns this off.
func (p *Pacer) SetMaxWait(d time.Duration) { p.maxWait = d }

// SetGovernor shares a total budget with other pacers (before the first Write).
func (p *Pacer) SetGovernor(g *Governor) { p.gov = g }

// Written is the number of bytes handed to the connection so far.
func (p *Pacer) Written() uint64 { return p.written.Load() }

// Backlog is the number of bytes queued.
func (p *Pacer) Backlog() int { p.mu.Lock(); defer p.mu.Unlock(); return p.qBytes }

func (p *Pacer) burstFor(rate float64) int {
	b := int(rate / 20) // 50 ms
	return min(max(b, 4096), 256<<10)
}

// effective is the rate in force now: the player's own limit, held down to an equal share of the total.
func (p *Pacer) effective() float64 {
	r := math.Float64frombits(p.rate.Load())
	if r > 0 && p.maxWait > 0 {
		p.mu.Lock()
		q := p.qBytes
		p.mu.Unlock()
		r = math.Max(r, float64(q)/p.maxWait.Seconds())
	}
	if p.gov != nil {
		if sh := p.gov.share(); r == 0 || sh < r {
			r = sh
		}
	}
	return r
}

// Write queues b (whole frames) in order, blocking while the queue is full.
func (p *Pacer) Write(b []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.qBytes >= p.maxQ && !p.closed && p.err == nil {
		p.cond.Wait()
	}
	if p.err != nil {
		return p.err
	}
	if p.closed {
		return errPacerClosed
	}
	p.q = append(p.q, append([]byte(nil), b...))
	p.qt = append(p.qt, time.Now())
	p.qBytes += len(b)
	if p.qBytes > p.maxBack {
		p.maxBack = p.qBytes
	}
	if p.gov != nil {
		p.gov.join(p, true)
	}
	p.cond.Broadcast()
	return nil
}

// WritePrio queues b ahead of the ordered items not yet started; it never blocks.
func (p *Pacer) WritePrio(b []byte) error { return p.WritePrioAfter(b, 0) }

type prioItem struct {
	b     []byte
	after uint64
}

func (p *Pacer) prioReady() bool { return len(p.prio) > 0 && p.prio[0].after <= p.ord }

// WritePrioAfter is WritePrio for a frame that must not be written before
// after bytes of ordered data have been.
func (p *Pacer) WritePrioAfter(b []byte, after uint64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	if p.closed {
		return errPacerClosed
	}
	p.prio = append(p.prio, prioItem{append([]byte(nil), b...), after})
	p.cond.Broadcast()
	return nil
}

// Close writes what is queued, then stops.
func (p *Pacer) Close() error {
	p.mu.Lock()
	p.closed = true
	p.cond.Broadcast()
	p.mu.Unlock()
	<-p.done
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// Abort drops the queue and stops at once.
func (p *Pacer) Abort() {
	p.mu.Lock()
	p.closed, p.err = true, errPacerClosed
	p.q, p.qt, p.prio, p.qBytes = nil, nil, nil, 0
	if p.gov != nil {
		p.gov.join(p, false)
	}
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *Pacer) run() {
	defer close(p.done)
	for {
		p.mu.Lock()
		for len(p.q) == 0 && !p.prioReady() && !p.closed {
			p.cond.Wait()
		}
		if len(p.q) == 0 && !p.prioReady() {
			p.mu.Unlock()
			return
		}
		var item []byte
		isPrio := false
		if p.prioReady() {
			item, p.prio, isPrio = p.prio[0].b, p.prio[1:], true
		} else {
			item, p.q = p.q[0], p.q[1:]
			d := time.Since(p.qt[0])
			p.qt = p.qt[1:]
			p.dwellN++
			p.dwellSum += d
			if d > p.dwellMax {
				p.dwellMax = d
			}
		}
		p.mu.Unlock()

		n := len(item)
		if err := p.send(item, isPrio); err != nil {
			p.mu.Lock()
			p.err = err
			p.q, p.qt, p.prio, p.qBytes = nil, nil, nil, 0
			p.cond.Broadcast()
			p.mu.Unlock()
			return
		}
		if !isPrio {
			p.mu.Lock()
			p.qBytes -= n
			p.ord += uint64(n)
			if p.gov != nil && p.qBytes == 0 {
				p.gov.join(p, false)
			}
			p.cond.Broadcast()
			p.mu.Unlock()
		}
	}
}

// send writes one item, in slices when a rate is set (a priority item is
// small and goes out whole, its bytes charged to the bucket).
func (p *Pacer) send(item []byte, isPrio bool) error {
	for len(item) > 0 {
		rate := p.effective()
		if rate <= 0 { // no limit
			n, err := p.w.Write(item)
			p.written.Add(uint64(n))
			return err
		}
		burst := p.burstFor(rate)
		n := len(item)
		if !isPrio && n > burst {
			n = burst
		}
		now := time.Now()
		p.allow += now.Sub(p.stamp).Seconds() * rate
		p.stamp = now
		if p.allow > float64(burst) {
			p.allow = float64(burst)
		}
		if !isPrio && p.allow < float64(n) {
			wait := time.Duration((float64(n) - p.allow) / rate * float64(time.Second))
			time.Sleep(min(wait, 100*time.Millisecond)) // look at the rate again soon: it may have changed
			continue
		}
		p.allow -= float64(n)
		m, err := p.w.Write(item[:n])
		p.written.Add(uint64(m))
		if err != nil {
			return err
		}
		item = item[n:]
	}
	return nil
}
