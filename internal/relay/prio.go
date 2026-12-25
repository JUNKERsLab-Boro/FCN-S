package relay

// Control stream: Keep Alives travel on a second, prioritized stream so that
// bulk queued on the session's own stream does not delay them.
// Ordering rules: only play-state Keep Alives use it; the gateway writes one
// no earlier than the frame that entered the play state (the barrier) and
// has them all before what leaves the play state (TPrioEnd).

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"net"
	"sync"
	"time"

	"fcns/internal/transport"
	"fcns/internal/wire"
)

// readAheadMax bounds what the origin reads ahead of the tunnel for a session with a control stream.
const readAheadMax = 8 << 20

// frameQueue hands server frames from the goroutine that reads them to the one that
// encodes them. Frames wait here unencoded: whether a chunk goes out as a reference, a delta
// or in full is decided when the tunnel has room for it, with what the gateway has by then.
type frameQueue struct {
	mu   sync.Mutex
	cond *sync.Cond
	q    []srvItem
	n    int
	err  error // set after the last item
	done bool
}

func newFrameQueue() *frameQueue {
	q := &frameQueue{}
	q.cond = sync.NewCond(&q.mu)
	return q
}

// put blocks while the queue is full; it reports whether the consumer is still there.
func (q *frameQueue) put(it srvItem, err error) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	for q.n >= readAheadMax && !q.done {
		q.cond.Wait()
	}
	q.q = append(q.q, it)
	q.n += len(it.frame)
	q.err = err
	q.cond.Broadcast()
	return !q.done
}

func (q *frameQueue) next() (srvItem, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(q.q) == 0 {
		q.cond.Wait()
	}
	it := q.q[0]
	q.q[0] = srvItem{}
	q.q = q.q[1:]
	q.n -= len(it.frame)
	q.cond.Broadcast()
	if len(q.q) == 0 {
		return it, q.err
	}
	return it, nil
}

func (q *frameQueue) more() bool { q.mu.Lock(); defer q.mu.Unlock(); return len(q.q) > 0 }
func (q *frameQueue) stop()      { q.mu.Lock(); q.done = true; q.mu.Unlock(); q.cond.Broadcast() }

// originPrio is the origin's state for one tunnel's priority connection.
// off, barrier, sent and synced belong to the goroutine that reads the server.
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

// sync returns how many priority frames must land before what follows on the tunnel
// (for TPrioEnd), 0 if a previous one covers them all.
func (p *originPrio) sync() uint64 {
	if !p.open() {
		return 0
	}
	p.synced = p.sent
	return p.sent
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
				if typ, p, err = wire.NewReader(c, macKey(c, keys.Recv)).Next(); err == nil && typ == wire.TPrioOpen && len(p) == 16 {
					if ch, ok := o.prio.LoadAndDelete([16]byte(p)); ok { // single use
						c.SetDeadline(time.Time{})
						select {
						case ch.(chan prioJoin) <- prioJoin{c: c, w: wire.NewWriter(c, macKey(c, keys.Send))}:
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
func (g *Gateway) readPrio(p *gatewayPrio, pacer *Pacer, token [16]byte, o transport.ControlOpener, lost func()) {
	c, err := o.OpenControl()
	if err != nil {
		g.Logger.Warn("control stream failed", "err", err)
		return // the origin keeps Keep Alives on the tunnel
	}
	defer c.Close()
	keys, err := wire.ClientHandshakeV(c, g.PSK, g.Epoch, g.Handshake, g.MaxVersion)
	if err != nil {
		g.Logger.Warn("control stream handshake failed", "err", err)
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
	if wire.NewWriter(c, macKey(c, keys.Send)).Send(wire.TPrioOpen, token[:]) != nil {
		return
	}
	r := wire.NewReader(c, macKey(c, keys.Recv))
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

// macKey is the key for the messages' MACs on c: none if c authenticates them itself.
func macKey(c net.Conn, key []byte) []byte {
	if transport.Secured(c) {
		return nil
	}
	return key
}
