package transport

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/apernet/quic-go"
)

var psk = []byte("0123456789abcdef0123456789abcdef")

func noHandshake(net.Conn) error { return nil }

// echoHandshake proves that the other end answers.
func echoHandshake(c net.Conn) error {
	if _, err := c.Write([]byte("hi")); err != nil {
		return err
	}
	_, err := io.ReadFull(c, make([]byte, 2))
	return err
}

func server(t *testing.T, addr string) *Server {
	t.Helper()
	s, err := Listen(addr, Options{PSK: psk})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func client(t *testing.T, o ClientOptions) *Client {
	t.Helper()
	if o.PSK == nil {
		o.PSK = psk
	}
	c, err := NewClient(o)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c
}

func echo(l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		go func() { io.Copy(c, c); c.Close() }()
	}
}

func roundTrip(c net.Conn, n int) error {
	want := make([]byte, n)
	rand.Read(want)
	go c.Write(want)
	got := make([]byte, n)
	c.SetReadDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.ReadFull(c, got); err != nil {
		return err
	}
	if !bytes.Equal(got, want) {
		return errors.New("bytes differ")
	}
	return nil
}

func TestSessions(t *testing.T) {
	for name, tc := range map[string]struct {
		conns, wantDials int
		cc               string
	}{"per session": {0, 6, BBR}, "shared": {1, 1, BBR}, "pool": {2, 2, BBR}, "reno": {1, 1, Reno}} {
		t.Run(name, func(t *testing.T) {
			s := server(t, "127.0.0.1:0")
			go echo(s.Sessions())
			c := client(t, ClientOptions{Addr: s.Addr().String(), Conns: tc.conns, Options: Options{PSK: psk, Congestion: tc.cc}})
			var wg sync.WaitGroup
			for range 6 {
				wg.Go(func() {
					x, err := c.Dial(echoHandshake)
					if err != nil {
						t.Error(err)
						return
					}
					defer x.Close()
					if err := roundTrip(x, 2<<20); err != nil {
						t.Error(err)
					}
				})
			}
			wg.Wait()
			if n := c.Dials.Load(); int(n) != tc.wantDials {
				t.Errorf("%d connections, want %d", n, tc.wantDials)
			}
		})
	}
}

func TestKeyMismatchRefused(t *testing.T) {
	s := server(t, "127.0.0.1:0")
	go echo(s.Sessions())
	c := client(t, ClientOptions{Addr: s.Addr().String(), Timeout: time.Second, Options: Options{PSK: []byte("another key of 32 bytes ........")}})
	if x, err := c.Dial(echoHandshake); err == nil {
		x.Close()
		t.Fatal("a gateway with another key got a session")
	}
	if n := s.Conns.Load(); n != 0 {
		t.Fatalf("server accepted %d connections", n)
	}
}

// Whoever cannot prove the key gets no connection, whatever else is right about them:
// no certificate, a foreign one, the other side's own identity sent back, another protocol.
func TestStrangersRefused(t *testing.T) {
	other := []byte("another key of 32 bytes ........")
	conf := func(key []byte, own, peer string, f func(*tls.Config)) *tls.Config {
		c, err := tlsConfig(key, own, peer)
		if err != nil {
			t.Fatal(err)
		}
		if f != nil {
			f(c)
		}
		return c
	}
	anyone := func(c *tls.Config) { c.VerifyConnection = nil }
	for name, tc := range map[string]*tls.Config{
		"no certificate": conf(psk, "gateway", "origin", func(c *tls.Config) { c.Certificates = nil }),
		"foreign key":    conf(other, "gateway", "origin", anyone),
		"reflected role": conf(psk, "origin", "origin", nil),
		"other protocol": conf(psk, "gateway", "origin", func(c *tls.Config) { c.NextProtos = []string{"h3"} }),
	} {
		t.Run("client/"+name, func(t *testing.T) {
			s := server(t, "127.0.0.1:0")
			o := Options{PSK: psk}
			o.defaults()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			if c, err := quic.DialAddr(ctx, s.Addr().String(), tc, o.quicConfig()); err == nil { // TLS 1.3: the client may be done before it is refused
				select {
				case <-c.Context().Done():
				case <-ctx.Done():
					t.Error("not refused")
				}
			}
			if n := s.Conns.Load(); n != 0 {
				t.Errorf("%d connections accepted", n)
			}
		})
	}
	for name, tc := range map[string]*tls.Config{
		"foreign key":    conf(other, "origin", "gateway", anyone),
		"reflected role": conf(psk, "gateway", "gateway", anyone),
	} {
		t.Run("server/"+name, func(t *testing.T) {
			o := Options{PSK: psk}
			o.defaults()
			ln, err := quic.ListenAddr("127.0.0.1:0", tc, o.quicConfig())
			if err != nil {
				t.Fatal(err)
			}
			defer ln.Close()
			if x, err := client(t, ClientOptions{Addr: ln.Addr().String(), Timeout: time.Second}).Dial(noHandshake); err == nil {
				x.Close()
				t.Fatal("the gateway trusts a false origin")
			}
		})
	}
}

// One player who does not read must not stop the others on the same connection.
func TestStalledSessionDoesNotBlockOthers(t *testing.T) {
	s := server(t, "127.0.0.1:0")
	go func() { // sends without end
		for {
			c, err := s.Sessions().Accept()
			if err != nil {
				return
			}
			go func() {
				buf := make([]byte, 64<<10)
				for {
					if _, err := c.Write(buf); err != nil {
						return
					}
				}
			}()
		}
	}()
	c := client(t, ClientOptions{Addr: s.Addr().String(), Conns: 1})
	for range 8 { // these never read
		x, err := c.Dial(noHandshake)
		if err != nil {
			t.Fatal(err)
		}
		defer x.Close()
	}
	time.Sleep(300 * time.Millisecond)
	x, err := c.Dial(noHandshake)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	x.SetReadDeadline(time.Now().Add(20 * time.Second))
	if n, err := io.CopyN(io.Discard, x, 30<<20); err != nil {
		t.Fatalf("got %d bytes: %v", n, err)
	}
}

// Close ends a Write that waits for the peer, and the peer notices.
func TestCloseUnblocks(t *testing.T) {
	s := server(t, "127.0.0.1:0")
	acc := make(chan net.Conn, 1)
	go func() { c, _ := s.Sessions().Accept(); acc <- c }()
	c := client(t, ClientOptions{Addr: s.Addr().String()})
	x, err := c.Dial(noHandshake)
	if err != nil {
		t.Fatal(err)
	}
	peer := <-acc
	done := make(chan error, 1)
	go func() { _, err := x.Write(make([]byte, 8<<20)); done <- err }()
	time.Sleep(200 * time.Millisecond)
	x.Close()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("the write succeeded")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the write still blocks")
	}
	peer.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, err = io.Copy(io.Discard, peer)
	if ne, ok := err.(net.Error); err == nil || ok && ne.Timeout() {
		t.Fatalf("the peer did not see an abort: %v", err)
	}
}

// What was written before Close arrives completely, also right before the
// connection itself goes away.
func TestCloseFlushes(t *testing.T) {
	s := server(t, "127.0.0.1:0")
	acc := make(chan net.Conn, 1)
	go func() { c, _ := s.Sessions().Accept(); acc <- c }()
	c := client(t, ClientOptions{Addr: s.Addr().String()})
	x, err := c.Dial(noHandshake)
	if err != nil {
		t.Fatal(err)
	}
	peer := <-acc
	go func() { x.Write(make([]byte, 5<<20)); x.Close() }()
	peer.SetReadDeadline(time.Now().Add(10 * time.Second))
	if n, err := io.Copy(io.Discard, peer); err != nil || n != 5<<20 {
		t.Fatalf("%d bytes, %v", n, err)
	}
}

func TestFallbackAndRecovery(t *testing.T) {
	tl, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer tl.Close()
	go echo(tl)
	hole, err := net.ListenPacket("udp", "127.0.0.1:0") // takes packets, never answers
	if err != nil {
		t.Fatal(err)
	}
	addr := hole.LocalAddr().String()
	c := client(t, ClientOptions{Addr: addr, Conns: 1, Timeout: 500 * time.Millisecond, Fallback: &TCP{Addr: tl.Addr().String()}})
	dial := func() (bool, time.Duration) {
		t0 := time.Now()
		x, err := c.Dial(echoHandshake)
		if err != nil {
			t.Fatal(err)
		}
		defer x.Close()
		_, tcp := x.(*net.TCPConn)
		return tcp, time.Since(t0)
	}
	if tcp, _ := dial(); !tcp {
		t.Fatal("not on TCP")
	}
	if tcp, d := dial(); !tcp || d > 200*time.Millisecond { // known to be down: no second wait
		t.Fatalf("tcp %v after %v", tcp, d)
	}
	hole.Close()
	s := server(t, addr)
	go echo(s.Sessions())
	for end := time.Now().Add(15 * time.Second); c.Down(); time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("QUIC never tried again")
		}
	}
	if tcp, _ := dial(); tcp {
		t.Fatal("still on TCP")
	}
}

// cable carries UDP between a client and a server until it is cut.
type cable struct {
	net.PacketConn
	cut    atomic.Bool
	oneWay bool // cut only what goes to the server
}

func newCable(t *testing.T, server net.Addr) *cable {
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	w := &cable{PacketConn: pc}
	go func() {
		var client net.Addr
		for buf := make([]byte, 2000); ; {
			n, from, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			to := server
			if from.String() == server.String() {
				to = client
			} else {
				client = from
			}
			if !w.cut.Load() || w.oneWay && from.String() == server.String() {
				pc.WriteTo(buf[:n], to)
			}
		}
	}()
	return w
}

// deadPort is a TCP address that refuses connections until up is called. It stays bound all the
// while: a port that was merely closed may be given to another test, and TCP would seem to work.
func deadPort(t *testing.T) (addr string, up func()) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("127.0.0.1:%d", sa.(*syscall.SockaddrInet4).Port), func() {
		if err := syscall.Listen(fd, 16); err != nil {
			t.Fatal(err)
		}
	}
}

// UDP is cut under a running session. While TCP works the session ends soon and the next one is
// on TCP at once; while TCP is dead too it is an outage, and the session goes on afterwards.
// oneway: only the way to the origin is cut, and the origin keeps repeating what nobody acknowledges.
func TestUDPCut(t *testing.T) {
	for _, mode := range []string{"both", "oneway", "outage"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			outage := mode == "outage"
			s := server(t, "127.0.0.1:0")
			go echo(s.Sessions())
			tl, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer tl.Close()
			go echo(tl)
			tcp, tcpUp := tl.Addr().String(), func() {}
			if outage {
				tcp, tcpUp = deadPort(t)
			}
			w := newCable(t, s.Addr())
			c := client(t, ClientOptions{Addr: w.LocalAddr().String(), Conns: 1, Fallback: &TCP{Addr: tcp}})
			x, err := c.Dial(echoHandshake)
			if err != nil {
				t.Fatal(err)
			}
			defer x.Close()
			if w.oneWay = mode == "oneway"; w.oneWay {
				go x.Write(make([]byte, 64<<20)) // keeps the origin sending
				if _, err := io.ReadFull(x, make([]byte, 1<<20)); err != nil {
					t.Fatal(err)
				}
			}
			w.cut.Store(true)
			if outage {
				time.Sleep(2*quiet + 3*time.Second)
				tcpUp()
				w.cut.Store(false)
				time.Sleep(quiet + 3*time.Second) // long enough for a wrong decision
				if err := roundTrip(x, 1<<20); err != nil {
					t.Fatal("the session did not survive the outage: ", err)
				}
				return
			}
			x.SetReadDeadline(time.Now().Add(2*quiet + 5*time.Second))
			if _, err := io.Copy(io.Discard, x); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("still waiting: %v", err)
			}
			t0 := time.Now()
			y, err := c.Dial(echoHandshake)
			if err != nil {
				t.Fatal(err)
			}
			defer y.Close()
			if _, ok := y.(*net.TCPConn); !ok || time.Since(t0) > 500*time.Millisecond {
				t.Fatalf("%T after %v", y, time.Since(t0))
			}
		})
	}
}

// After the origin restarts, a shared connection is replaced at the next session.
func TestOriginRestart(t *testing.T) {
	s := server(t, "127.0.0.1:0")
	go echo(s.Sessions())
	addr := s.Addr().String()
	c := client(t, ClientOptions{Addr: addr, Conns: 1})
	x, err := c.Dial(echoHandshake)
	if err != nil {
		t.Fatal(err)
	}
	s.Close()
	x.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := x.Read(make([]byte, 1)); err == nil {
		t.Fatal("read succeeded")
	} else if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("the session did not notice the restart")
	}
	x.Close()
	s2 := server(t, addr)
	go echo(s2.Sessions())
	y, err := c.Dial(echoHandshake)
	if err != nil {
		t.Fatal(err)
	}
	defer y.Close()
	if err := roundTrip(y, 1<<20); err != nil {
		t.Fatal(err)
	}
}

// An origin that is killed says nothing. The one started in its place must end the old
// sessions at once, not leave them to the idle timeout.
func TestOriginCrash(t *testing.T) {
	s := server(t, "127.0.0.1:0")
	go echo(s.Sessions())
	addr := s.Addr().String()
	x, err := client(t, ClientOptions{Addr: addr, Conns: 1}).Dial(echoHandshake)
	if err != nil {
		t.Fatal(err)
	}
	s.udp.Close() // nothing gets out any more
	s.Close()
	server(t, addr)
	x.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, err := x.Read(make([]byte, 1)); err == nil || errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the session did not notice the crash: %v", err)
	}
}

func TestIdleConnectionsAreReleased(t *testing.T) {
	s := server(t, "127.0.0.1:0")
	go echo(s.Sessions())
	c := client(t, ClientOptions{Addr: s.Addr().String()})
	x, err := c.Dial(echoHandshake)
	if err != nil {
		t.Fatal(err)
	}
	x.Close()
	for end := time.Now().Add(linger + 3*time.Second); s.Active() != 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("the connection outlives its session")
		}
	}
}
