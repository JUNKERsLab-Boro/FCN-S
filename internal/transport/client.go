package transport

import (
	"context"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apernet/quic-go"
)

// ClientOptions configure the gateway's side.
type ClientOptions struct {
	Options
	Addr string // the origin's QUIC address
	// Conns: 0 gives every session its own connection (own congestion control, a lost
	// connection ends one session); n > 0 spreads the sessions over n shared ones.
	Conns   int
	Control bool // offer a control stream per session
	// Timeout is how long a new session tries QUIC before it falls back (default 3 s).
	Timeout  time.Duration
	Fallback *TCP // used while QUIC does not work; nil: none
}

// Client dials sessions over QUIC and falls back to another Dialer while QUIC does
// not get through. Sessions already running stay where they are.
type Client struct {
	o   ClientOptions
	udp net.PacketConn
	tr  *quic.Transport

	mu     sync.Mutex
	pool   []*slot
	down   bool // QUIC failed; probe is checking it
	closed bool
	open   connSet

	Sessions, Fallbacks, Dials, DialErrors, Outages atomic.Uint64
}

// link is one QUIC connection; all but c is guarded by Client.mu.
type link struct {
	c       *quic.Conn
	used    int  // sessions on it
	retired bool // close it after its last session
}

// slot is one place in the pool of shared connections.
type slot struct {
	mu      sync.Mutex // held while connecting
	l       *link      // guarded by Client.mu, as is waiting
	waiting int
}

func (s *slot) sessions() int {
	if s.l == nil {
		return s.waiting
	}
	return s.waiting + s.l.used
}

// NewClient opens the local UDP socket; it does not contact the origin yet.
func NewClient(o ClientOptions) (*Client, error) {
	if err := o.defaults(); err != nil {
		return nil, err
	}
	if o.Timeout <= 0 {
		o.Timeout = 3 * time.Second
	}
	udp, err := net.ListenPacket("udp", ":0")
	if err != nil {
		return nil, err
	}
	c := &Client{o: o, udp: udp, tr: &quic.Transport{Conn: udp}}
	for range o.Conns {
		c.pool = append(c.pool, &slot{})
	}
	return c, nil
}

// Close ends every connection at once; the origin is told.
func (c *Client) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	c.open.close()
	c.tr.Close()
	return c.udp.Close()
}

// Down reports whether new sessions currently use the fallback.
func (c *Client) Down() bool { c.mu.Lock(); defer c.mu.Unlock(); return c.down }

func (c *Client) connect(ctx context.Context) (*quic.Conn, error) {
	addr, err := net.ResolveUDPAddr("udp", c.o.Addr)
	if err != nil {
		return nil, err
	}
	tc, err := tlsConfig(c.o.PSK, "gateway", "origin")
	if err != nil {
		return nil, err
	}
	c.Dials.Add(1)
	q, err := c.tr.Dial(ctx, addr, tc, c.o.quicConfig())
	if err != nil {
		c.DialErrors.Add(1)
		return nil, err
	}
	c.o.congestion(q)
	c.open.add(q)
	go c.watch(q)
	return q, nil
}

func (c *Client) Dial(handshake func(net.Conn) error) (net.Conn, error) {
	c.mu.Lock()
	closed, down := c.closed, c.down
	c.mu.Unlock()
	if closed {
		return nil, net.ErrClosed
	}
	err := errNoQUIC
	if !down || c.o.Fallback == nil {
		var s net.Conn
		var dead bool
		if s, dead, err = c.session(handshake); err == nil {
			c.Sessions.Add(1)
			return s, nil
		}
		if !dead {
			return nil, err
		}
		c.failed(err)
	}
	if c.o.Fallback == nil {
		return nil, err
	}
	s, ferr := c.o.Fallback.Dial(handshake)
	if ferr != nil {
		return nil, errors.Join(err, ferr)
	}
	c.Fallbacks.Add(1)
	return s, nil
}

const quiet = 5 * time.Second // see watch

// watch sends a datagram per second. It makes an origin that crashed and came back answer
// at once: its stateless reset is only sent for packets of more than 42 bytes, which pings and
// acknowledgements are not. Nobody reads the datagrams; the receiver drops them once its small
// queue is full.
//
// Each is acknowledged, and each acknowledgement gives a new round trip time (packets merely arriving
// prove nothing: with only our direction blocked the origin keeps repeating itself). None for a while: the path is broken. If TCP still gets through, only
// UDP is blocked: the connection is closed and its players rejoin over TCP, instead of hanging
// until their client gives up. If TCP is dead too the whole line is, and the sessions are kept.
func (c *Client) watch(q *quic.Conn) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	var rtt time.Duration
	heard, tcp := time.Now(), time.Time{} // tcp: when TCP got through during this silence
	for {
		select {
		case <-q.Context().Done():
			return
		case <-t.C:
		}
		if q.SendDatagram(make([]byte, 40)) != nil {
			return
		}
		if n := q.ConnectionStats().LatestRTT; n != rtt {
			rtt, heard, tcp = n, time.Now(), time.Time{}
			continue
		}
		if c.o.Fallback == nil || time.Since(heard) < quiet {
			continue
		}
		if tcp.IsZero() {
			if c.o.Fallback.Reachable(time.Second) {
				tcp = time.Now()
			}
		} else if time.Since(tcp) >= quiet { // a line that just came back would have answered by now
			c.failed(errors.New("transport: UDP is blocked, TCP is not"))
			q.CloseWithError(0, "")
			return
		}
	}
}

// session opens one session over QUIC within Timeout. dead: QUIC itself did not work
// (as opposed to the origin refusing the session).
func (c *Client) session(handshake func(net.Conn) error) (_ net.Conn, dead bool, _ error) {
	ctx, cancel := context.WithTimeout(context.Background(), c.o.Timeout)
	defer cancel()
	l, err := c.link(ctx)
	if err != nil {
		return nil, true, err
	}
	kind := byte(kindSession)
	if c.o.Control {
		kind = kindSessionCtl
	}
	s, err := openStream(l.c, kind)
	if err != nil {
		c.release(l, true)
		return nil, true, err
	}
	// the tunnel handshake is also the proof that this connection still works
	stop := context.AfterFunc(ctx, func() { s.Stream.CancelRead(0) })
	err = handshake(s)
	if !stop() && err == nil {
		err = context.DeadlineExceeded
	}
	if err != nil {
		dead = ctx.Err() != nil || l.c.Context().Err() != nil
		s.Close()
		c.release(l, dead)
		return nil, dead, err
	}
	s.onClose = func() { c.release(l, false) }
	if c.o.Control {
		return &dialedConn{s}, false, nil
	}
	return s, false, nil
}

// dialedConn is a session that can open its control stream.
type dialedConn struct{ *streamConn }

func (d *dialedConn) OpenControl() (net.Conn, error) { return openStream(d.c, kindControl) }

// link returns the connection a new session should use and counts the session on it.
func (c *Client) link(ctx context.Context) (*link, error) {
	if len(c.pool) == 0 {
		q, err := c.connect(ctx)
		return &link{c: q, used: 1, retired: true}, err
	}
	c.mu.Lock()
	sl := c.pool[0]
	for _, x := range c.pool[1:] {
		if x.sessions() < sl.sessions() {
			sl = x
		}
	}
	sl.waiting++
	c.mu.Unlock()
	sl.mu.Lock()
	defer sl.mu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	sl.waiting--
	if sl.l == nil || sl.l.c.Context().Err() != nil {
		c.mu.Unlock()
		q, err := c.connect(ctx)
		c.mu.Lock()
		if err != nil {
			return nil, err
		}
		sl.l = &link{c: q}
	}
	sl.l.used++
	return sl.l, nil
}

// release ends a session's use of its connection. bad: the connection did not work;
// new sessions get another one, those still on it keep it.
func (c *Client) release(l *link, bad bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	l.used--
	if bad {
		l.retired = true
		for _, sl := range c.pool {
			if sl.l == l {
				sl.l = nil
			}
		}
	}
	if l.retired && l.used == 0 {
		// the last bytes and our acknowledgements still go out
		time.AfterFunc(linger, func() { l.c.CloseWithError(0, "") })
	}
}

// failed starts checking for QUIC in the background; until it works again new
// sessions go to the fallback without waiting for it.
func (c *Client) failed(err error) {
	if c.o.Fallback == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.down || c.closed {
		return
	}
	c.down = true
	c.Outages.Add(1)
	c.o.Logger.Warn("QUIC to the origin failed, new sessions use the fallback", "err", err)
	go func() {
		for wait := time.Second; ; wait = min(2*wait, 30*time.Second) {
			time.Sleep(wait)
			ctx, cancel := context.WithTimeout(context.Background(), c.o.Timeout)
			q, err := c.connect(ctx)
			cancel()
			c.mu.Lock()
			if err == nil {
				q.CloseWithError(0, "")
				c.down = false
				c.o.Logger.Info("QUIC to the origin works again")
			}
			done := !c.down || c.closed
			c.mu.Unlock()
			if done {
				return
			}
		}
	}()
}
