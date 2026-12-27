package relay

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"fcns/internal/wire"
)

type prioSession struct {
	token [16]byte
	lost  chan struct{}
	end   func()
	p     *originPrio
}

func prioOrigin(t *testing.T, limit time.Duration) (*Origin, string) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	o := &Origin{PSK: testPSK, Handshake: limit, MaxConns: 8, MaxVersion: wire.Version}
	go o.acceptPrio(ln)
	return o, ln.Addr().String()
}

// openSession does what a tunnel does and reads the token it announced.
func openSession(t *testing.T, o *Origin) *prioSession {
	s := &prioSession{lost: make(chan struct{}), p: &originPrio{}}
	seen := map[any]bool{}
	o.prio.Range(func(k, _ any) bool { seen[k] = true; return true })
	s.end = sync.OnceFunc(o.openPrio(wire.NewWriter(io.Discard, make([]byte, 32)), s.p, func() { close(s.lost) }))
	o.prio.Range(func(k, _ any) bool {
		if !seen[k] {
			s.token = k.([16]byte)
		}
		return true
	})
	t.Cleanup(s.end)
	return s
}

// badProof corrupts what the gateway sends after its hello: its proof of the key.
type badProof struct {
	net.Conn
	writes int
}

func (c *badProof) Write(b []byte) (int, error) {
	if c.writes++; c.writes == 2 {
		b = append([]byte(nil), b...)
		b[0] ^= 1
	}
	return c.Conn.Write(b)
}

// present dials the listener and offers token; it returns the connection and its reader.
func present(t *testing.T, addr string, token []byte, wrap ...func(net.Conn) net.Conn) (net.Conn, *wire.Reader) {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	for _, w := range wrap {
		c = w(c)
	}
	keys, err := wire.ClientHandshakeV(c, testPSK, [16]byte{1}, 10*time.Second, wire.Version)
	if err != nil {
		t.Fatal("handshake:", err)
	}
	c.SetDeadline(time.Now().Add(10 * time.Second))
	wire.NewWriter(c, keys.Send).Send(wire.TPrioOpen, token)
	return c, wire.NewReader(c, keys.Recv)
}

func (s *prioSession) bound(within time.Duration) bool {
	for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if s.p.writer() != nil {
			return true
		}
	}
	return false
}

// refused: the origin closed the connection without sending a frame.
func refused(t *testing.T, c net.Conn, r *wire.Reader) {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	var err error
	if r != nil {
		_, _, err = r.Next()
	} else {
		_, err = c.Read(make([]byte, 1))
	}
	if ne, ok := err.(net.Error); err == nil || ok && ne.Timeout() {
		t.Fatalf("connection not refused: %v", err)
	}
}

// receives: what session s sends arrives on the connection read by r.
func receives(t *testing.T, s *prioSession, r *wire.Reader, mark string) {
	t.Helper()
	if !s.bound(10 * time.Second) {
		t.Fatal("not bound")
	}
	if ok, err := s.p.send(true, []byte(mark)); !ok || err != nil {
		t.Fatalf("send: %v %v", ok, err)
	}
	typ, b, err := r.Next()
	if err != nil || typ != wire.TPrio || string(b[8:]) != mark {
		t.Fatalf("got type %d %q %v, want %q", typ, b, err, mark)
	}
}

// Each connection goes to the session whose token it shows, whatever the order.
func TestPrioTokenBindsItsOwnSession(t *testing.T) {
	o, addr := prioOrigin(t, 30*time.Second)
	a, b := openSession(t, o), openSession(t, o)
	if a.token == b.token {
		t.Fatal("tokens repeat")
	}
	_, rb := present(t, addr, b.token[:])
	_, ra := present(t, addr, a.token[:])
	receives(t, a, ra, "for a")
	receives(t, b, rb, "for b")
}

func TestPrioTokenRefused(t *testing.T) {
	// a token lives for Handshake: long here, so the attempts below cannot outlast it
	o, addr := prioOrigin(t, 30*time.Second)
	s := openSession(t, o)

	// a gateway that does not know the key would give up on the origin's proof; this one goes on anyway
	c, r := present(t, addr, s.token[:], func(c net.Conn) net.Conn { return &badProof{Conn: c} })
	refused(t, c, r)
	other, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if _, err := wire.ClientHandshakeV(other, []byte("another key, 32 bytes long......"), [16]byte{1}, 10*time.Second, wire.Version); err == nil {
		t.Fatal("handshake with a different key succeeded")
	}
	c, r = present(t, addr, make([]byte, 16))
	refused(t, c, r) // unknown token
	c, r = present(t, addr, s.token[:15])
	refused(t, c, r) // short token
	half, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	half.Write([]byte("FC")) // cut in the middle of the handshake
	half.Close()
	if s.bound(100 * time.Millisecond) {
		t.Fatal("a refused attempt bound the session")
	}

	// none of that used the token up; its first good use does
	_, good := present(t, addr, s.token[:])
	receives(t, s, good, "one")
	c, r = present(t, addr, s.token[:])
	refused(t, c, r) // reuse
	receives(t, s, good, "two")

	// a token not used in time, or whose session ended, is worthless
	ended := openSession(t, o)
	ended.end()
	short, shortAddr := prioOrigin(t, 300*time.Millisecond)
	late := openSession(t, short)
	time.Sleep(time.Second)
	c, r = present(t, shortAddr, late.token[:])
	refused(t, c, r)
	for _, tok := range [][16]byte{ended.token} {
		c, r = present(t, addr, tok[:])
		refused(t, c, r)
	}
}

// Losing a bound connection ends the session; ending the session first does not report a loss.
func TestPrioLostOnlyWhenConnectionFailsFirst(t *testing.T) {
	o, addr := prioOrigin(t, 30*time.Second)
	a := openSession(t, o)
	c, r := present(t, addr, a.token[:])
	receives(t, a, r, "x")
	c.Close()
	select {
	case <-a.lost:
	case <-time.After(2 * time.Second):
		t.Fatal("loss not reported")
	}

	b := openSession(t, o)
	_, r = present(t, addr, b.token[:])
	receives(t, b, r, "y")
	b.end()
	if _, _, err := r.Next(); err == nil {
		t.Fatal("connection left open after the session ended")
	}
	select {
	case <-b.lost:
		t.Fatal("loss reported for a normal end")
	case <-time.After(200 * time.Millisecond):
	}
}
