package relay

import (
	"errors"
	"io"
	"sync"
	"time"
)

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
	rate    float64 // bytes per second; 0: unlimited
	burst   int
	maxQ    int
	mu      sync.Mutex
	cond    *sync.Cond
	q       [][]byte
	prio    [][]byte
	qBytes  int
	closed  bool
	err     error
	done    chan struct{}
	allow   float64 // token bucket, bytes
	stamp   time.Time
	Written uint64 // bytes handed to w
}

var errPacerClosed = errors.New("relay: pacer closed")

// NewPacer starts a pacer writing to w. maxQueue bounds the queued bytes;
// Write blocks beyond it (so the tunnel backs up, as it does without a pacer).
func NewPacer(w io.Writer, rate float64, maxQueue int) *Pacer {
	p := &Pacer{w: w, rate: rate, maxQ: maxQueue, done: make(chan struct{}), stamp: time.Now()}
	if p.maxQ <= 0 {
		p.maxQ = 1 << 20
	}
	p.burst = int(rate / 20) // 50 ms
	if p.burst < 4096 {
		p.burst = 4096
	}
	p.allow = float64(p.burst)
	p.cond = sync.NewCond(&p.mu)
	go p.run()
	return p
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
	p.qBytes += len(b)
	p.cond.Broadcast()
	return nil
}

// WritePrio queues b ahead of the ordered items not yet started; it never blocks.
func (p *Pacer) WritePrio(b []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	if p.closed {
		return errPacerClosed
	}
	p.prio = append(p.prio, append([]byte(nil), b...))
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
	p.q, p.prio, p.qBytes = nil, nil, 0
	p.cond.Broadcast()
	p.mu.Unlock()
}

func (p *Pacer) run() {
	defer close(p.done)
	for {
		p.mu.Lock()
		for len(p.q) == 0 && len(p.prio) == 0 && !p.closed {
			p.cond.Wait()
		}
		if len(p.q) == 0 && len(p.prio) == 0 {
			p.mu.Unlock()
			return
		}
		var item []byte
		isPrio := false
		if len(p.prio) > 0 {
			item, p.prio, isPrio = p.prio[0], p.prio[1:], true
		} else {
			item, p.q = p.q[0], p.q[1:]
		}
		p.mu.Unlock()

		if err := p.send(item, isPrio); err != nil {
			p.mu.Lock()
			p.err = err
			p.q, p.prio, p.qBytes = nil, nil, 0
			p.cond.Broadcast()
			p.mu.Unlock()
			return
		}
		if !isPrio {
			p.mu.Lock()
			p.qBytes -= len(item)
			p.cond.Broadcast()
			p.mu.Unlock()
		}
	}
}

// send writes one item, in slices when a rate is set (a priority item is
// small and goes out whole, its bytes charged to the bucket).
func (p *Pacer) send(item []byte, isPrio bool) error {
	if p.rate <= 0 {
		n, err := p.w.Write(item)
		p.Written += uint64(n)
		return err
	}
	for len(item) > 0 {
		n := len(item)
		if !isPrio && n > p.burst {
			n = p.burst
		}
		now := time.Now()
		p.allow += now.Sub(p.stamp).Seconds() * p.rate
		p.stamp = now
		if p.allow > float64(p.burst) {
			p.allow = float64(p.burst)
		}
		if !isPrio && p.allow < float64(n) {
			time.Sleep(time.Duration((float64(n) - p.allow) / p.rate * float64(time.Second)))
			continue
		}
		p.allow -= float64(n)
		m, err := p.w.Write(item[:n])
		p.Written += uint64(m)
		if err != nil {
			return err
		}
		item = item[n:]
	}
	return nil
}
