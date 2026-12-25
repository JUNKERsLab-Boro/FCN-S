package transport

import (
	"context"
	"crypto/hkdf"
	"crypto/sha256"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apernet/quic-go"
)

// Server accepts the gateways' QUIC connections and hands out their streams.
type Server struct {
	o    Options
	udp  net.PacketConn
	tr   *quic.Transport
	ln   *quic.Listener
	sess *streamListener
	ctl  *streamListener

	open connSet

	Conns, Refused atomic.Int64 // connections accepted, streams refused
}

// Listen starts a QUIC listener on addr (UDP).
func Listen(addr string, o Options) (*Server, error) {
	if err := o.defaults(); err != nil {
		return nil, err
	}
	tc, err := tlsConfig(o.PSK, "origin", "gateway")
	if err != nil {
		return nil, err
	}
	// After a crash the next process answers packets of connections it does not know with a
	// reset the gateway can verify; without it the players would hang until the idle timeout.
	rk, err := hkdf.Key(sha256.New, o.PSK, nil, "fcns quic stateless reset", 32)
	if err != nil {
		return nil, err
	}
	reset := quic.StatelessResetKey(rk)
	udp, err := net.ListenPacket("udp", addr)
	if err != nil {
		return nil, err
	}
	s := &Server{o: o, udp: udp, tr: &quic.Transport{Conn: udp, StatelessResetKey: &reset}}
	if s.ln, err = s.tr.Listen(tc, o.quicConfig()); err != nil {
		udp.Close()
		return nil, err
	}
	s.sess, s.ctl = newStreamListener(udp.LocalAddr()), newStreamListener(udp.LocalAddr())
	go s.accept()
	return s, nil
}

// Sessions yields the players' session streams, Control the control streams.
func (s *Server) Sessions() net.Listener { return s.sess }
func (s *Server) Control() net.Listener  { return s.ctl }
func (s *Server) Addr() net.Addr         { return s.udp.LocalAddr() }

// Active is the number of open connections.
func (s *Server) Active() int { return s.open.len() }

// Close ends every connection at once; the gateways are told.
func (s *Server) Close() error {
	s.sess.Close()
	s.ctl.Close()
	s.open.close()
	s.ln.Close()
	s.tr.Close()
	return s.udp.Close()
}

func (s *Server) accept() {
	for {
		c, err := s.ln.Accept(context.Background())
		if err != nil {
			return
		}
		s.o.congestion(c)
		s.Conns.Add(1)
		s.open.add(c)
		go func() {
			for {
				st, err := c.AcceptStream(context.Background())
				if err != nil {
					s.o.Logger.Debug("quic connection ended", "peer", c.RemoteAddr().String(), "err", err)
					return
				}
				go s.sort(&streamConn{Stream: st, c: c})
			}
		}()
	}
}

// sort reads what a stream is for.
func (s *Server) sort(c *streamConn) {
	var kind [1]byte
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.ReadFull(c, kind[:]); err != nil {
		c.Close()
		return
	}
	c.SetReadDeadline(time.Time{})
	l := s.sess
	switch kind[0] {
	case kindSession:
	case kindSessionCtl:
		c.control = true
	case kindControl:
		c.SetPriority(controlUrgency, true)
		l = s.ctl
	default:
		s.Refused.Add(1)
		c.Close()
		return
	}
	if !l.offer(c) {
		c.Close()
	}
}

type streamListener struct {
	addr net.Addr
	ch   chan net.Conn
	done chan struct{}
	once sync.Once
}

func newStreamListener(a net.Addr) *streamListener {
	return &streamListener{addr: a, ch: make(chan net.Conn), done: make(chan struct{})}
}

func (l *streamListener) offer(c net.Conn) bool {
	select {
	case l.ch <- c:
		return true
	case <-l.done:
		return false
	}
}

func (l *streamListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *streamListener) Close() error   { l.once.Do(func() { close(l.done) }); return nil }
func (l *streamListener) Addr() net.Addr { return l.addr }

var errNoQUIC = errors.New("transport: QUIC is not reachable")
