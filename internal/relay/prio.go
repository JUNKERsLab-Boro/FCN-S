package relay

// Experimental priority connection (F9A7): Keep Alives travel on a second
// tunnel connection so that bulk queued on the first does not delay them.
// Ordering rules: only play-state Keep Alives use it; the gateway writes one
// no earlier than the frame that entered the play state (the barrier) and
// has them all before what leaves the play state (TPrioEnd).

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"time"

	"fcns/internal/wire"
)

// asyncWriter queues up to max bytes and writes them from its own goroutine.
type asyncWriter struct {
	w    io.Writer
	max  int
	mu   sync.Mutex
	cond *sync.Cond
	q    [][]byte
	n    int
	err  error
	done bool
	end  chan struct{}
}

func newAsyncWriter(w io.Writer, max int) *asyncWriter {
	a := &asyncWriter{w: w, max: max, end: make(chan struct{})}
	a.cond = sync.NewCond(&a.mu)
	go a.run()
	return a
}

func (a *asyncWriter) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for a.n >= a.max && a.err == nil && !a.done {
		a.cond.Wait()
	}
	if a.err != nil {
		return 0, a.err
	}
	if a.done {
		return 0, net.ErrClosed
	}
	a.q = append(a.q, append([]byte(nil), p...))
	a.n += len(p)
	a.cond.Broadcast()
	return len(p), nil
}

func (a *asyncWriter) run() {
	defer close(a.end)
	for {
		a.mu.Lock()
		for len(a.q) == 0 && !a.done {
			a.cond.Wait()
		}
		if len(a.q) == 0 {
			a.mu.Unlock()
			return
		}
		b := a.q[0]
		a.q = a.q[1:]
		a.mu.Unlock()
		_, err := a.w.Write(b)
		a.mu.Lock()
		a.n -= len(b)
		if err != nil {
			a.err, a.q = err, nil
		}
		a.cond.Broadcast()
		a.mu.Unlock()
		if err != nil {
			return
		}
	}
}

// Close stops the writer; what is still queued goes out unless the connection is closed.
func (a *asyncWriter) Close() error {
	a.mu.Lock()
	a.done = true
	a.cond.Broadcast()
	a.mu.Unlock()
	select {
	case <-a.end:
	case <-time.After(5 * time.Second):
	}
	return nil
}

// originPrio is the origin's state for one tunnel's priority connection.
// off, barrier, sent and synced belong to the server->tunnel goroutine.
type originPrio struct {
	mu           sync.Mutex
	w            *wire.Writer // nil until the gateway has connected
	off, barrier uint64
	sent, synced uint64
	inline       bool // a Keep Alive already went on the tunnel: all later ones do too
}

func (p *originPrio) writer() *wire.Writer {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.w
}

// open reports whether frames were sent that no TPrioEnd covers yet.
func (p *originPrio) open() bool { return p.sent > p.synced }

func (p *originPrio) send(eligible bool, frame []byte) (bool, error) {
	if !eligible || p.inline {
		return false, nil
	}
	w := p.writer()
	if w == nil { // switching later could put a newer Keep Alive ahead of this one
		p.inline = true
		return false, nil
	}
	p.sent++
	return true, w.Send(wire.TPrio, binary.BigEndian.AppendUint64(nil, p.barrier), frame)
}

func (p *originPrio) sync(w *wire.Writer) error {
	if !p.open() {
		return nil
	}
	p.synced = p.sent
	return w.Send(wire.TPrioEnd, binary.BigEndian.AppendUint64(nil, p.sent))
}

type prioJoin struct {
	c    net.Conn
	w    *wire.Writer
	done chan struct{}
}

// openPrio announces a token on the tunnel and waits in the background for the
// gateway's connection; the returned function ends it. lost is called if that
// connection fails first: what was on its way is unknown, so the session ends.
func (o *Origin) openPrio(w *wire.Writer, p *originPrio, lost func()) func() {
	var token [16]byte
	rand.Read(token[:])
	ch := make(chan prioJoin)
	o.prio.Store(token, ch)
	done := make(chan struct{})
	go func() {
		defer o.prio.Delete(token)
		select {
		case j := <-ch:
			p.mu.Lock()
			p.w = j.w
			p.mu.Unlock()
			gone := make(chan struct{})
			go func() { // the gateway sends nothing more: a return means the connection is gone
				j.c.Read(make([]byte, 1))
				close(gone)
			}()
			select {
			case <-done:
			case <-gone:
				select {
				case <-done:
				default:
					lost()
				}
			}
			j.c.Close()
		case <-done:
		case <-time.After(o.Handshake):
		}
	}()
	w.Send(wire.TPrioOpen, token[:])
	return func() { close(done) }
}

func (o *Origin) acceptPrio(ln net.Listener) {
	sem := make(chan struct{}, o.MaxConns)
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		select {
		case sem <- struct{}{}:
		default:
			c.Close()
			continue
		}
		go func() {
			defer func() { <-sem }()
			c.SetDeadline(time.Now().Add(o.Handshake))
			keys, _, err := wire.ServerHandshakeV(c, o.PSK, o.Handshake, o.MaxVersion)
			c.SetDeadline(time.Now().Add(o.Handshake)) // for the token
			if err == nil {
				var typ byte
				var p []byte
				if typ, p, err = wire.NewReader(c, keys.Recv).Next(); err == nil && typ == wire.TPrioOpen && len(p) == 16 {
					if ch, ok := o.prio.LoadAndDelete([16]byte(p)); ok { // single use
						c.SetDeadline(time.Time{})
						select {
						case ch.(chan prioJoin) <- prioJoin{c: c, w: wire.NewWriter(c, keys.Send)}:
							return // the tunnel owns c now
						case <-time.After(o.Handshake):
						}
					}
				}
			}
			o.Stats.Errors.Add(1)
			c.Close()
		}()
	}
}

// gatewayPrio is the gateway's state for one tunnel's priority connection.
type gatewayPrio struct {
	mu     sync.Mutex
	cond   *sync.Cond
	c      net.Conn
	n      uint64
	closed bool
}

func newGatewayPrio() *gatewayPrio {
	p := &gatewayPrio{}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *gatewayPrio) close() {
	p.mu.Lock()
	p.closed = true
	if p.c != nil {
		p.c.Close()
	}
	p.cond.Broadcast()
	p.mu.Unlock()
}

// wait blocks until want priority frames have been queued for the player.
func (p *gatewayPrio) wait(want uint64, limit time.Duration) error {
	t := time.AfterFunc(limit, p.close)
	defer t.Stop()
	p.mu.Lock()
	defer p.mu.Unlock()
	for p.n < want && !p.closed {
		p.cond.Wait()
	}
	if p.n < want {
		return errors.New("relay: priority frames missing")
	}
	return nil
}

// lost is called if the connection fails after priority frames came over it.
func (g *Gateway) readPrio(p *gatewayPrio, pacer *Pacer, token [16]byte, tag []byte, lost func()) {
	c, err := net.DialTimeout("tcp", g.PrioAddr, 5*time.Second)
	if err != nil {
		g.Logger.Warn("priority connection failed", "err", err)
		return // the origin keeps Keep Alives on the tunnel
	}
	defer c.Close()
	if _, err := c.Write(tag); err != nil {
		return
	}
	keys, err := wire.ClientHandshakeV(c, g.PSK, g.Epoch, g.Handshake, g.MaxVersion)
	if err != nil {
		g.Logger.Warn("priority handshake failed", "err", err)
		return
	}
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.c = c
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		broken := !p.closed && p.n > 0
		p.mu.Unlock()
		p.close()
		if broken {
			lost()
		}
	}()
	if wire.NewWriter(c, keys.Send).Send(wire.TPrioOpen, token[:]) != nil {
		return
	}
	r := wire.NewReader(c, keys.Recv)
	for {
		typ, b, err := r.Next()
		if err != nil || typ != wire.TPrio || len(b) <= 8 {
			return
		}
		g.Stats.ToClient.Add(uint64(len(b) - 8))
		g.Stats.PrioWrites.Add(1)
		if pacer.WritePrioAfter(b[8:], binary.BigEndian.Uint64(b)) != nil {
			return
		}
		p.mu.Lock()
		p.n++
		p.cond.Broadcast()
		p.mu.Unlock()
	}
}
