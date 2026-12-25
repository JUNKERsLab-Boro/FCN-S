package transport

import (
	"context"
	"crypto/ed25519"
	"crypto/hkdf"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math/big"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/apernet/quic-go"

	"fcns/internal/bbr"
)

// Congestion controllers.
const (
	BBR  = "bbr"
	Reno = "reno"
)

// The first byte of every stream says what it is.
const (
	kindSession     = 1 // a player's session
	kindSessionCtl  = 2 // the same, and the gateway will open a control stream for it
	kindControl     = 3 // a control stream; the token on it names the session
	alpn            = "fcns-quic/1"
	streamWindow    = 1 << 20 // received but unread bytes per stream
	linger          = 2 * time.Second
	controlUrgency  = 1 // RFC 9218; sessions keep the default 3
	keepAlivePeriod = 10 * time.Second
)

// Options are common to both ends.
type Options struct {
	PSK        []byte
	Congestion string        // BBR (default) or Reno, for what this end sends
	Idle       time.Duration // a connection whose peer is silent for this long is gone (default 90 s)
	MaxStreams int           // sessions expected on one connection (default 64); sizes the shared window
	Logger     *slog.Logger
}

func (o *Options) defaults() error {
	if len(o.PSK) < 16 {
		return errors.New("transport: pre-shared key must be at least 16 bytes")
	}
	switch o.Congestion {
	case "":
		o.Congestion = BBR
	case BBR, Reno:
	default:
		return fmt.Errorf("transport: unknown congestion control %q", o.Congestion)
	}
	if o.Idle <= 0 {
		o.Idle = 90 * time.Second
	}
	if o.MaxStreams <= 0 {
		o.MaxStreams = 64
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.DiscardHandler)
	}
	return nil
}

func (o *Options) quicConfig() *quic.Config {
	return &quic.Config{
		EnableDatagrams:      true, // see beat
		HandshakeIdleTimeout: 5 * time.Second,
		MaxIdleTimeout:       o.Idle,
		KeepAlivePeriod:      min(keepAlivePeriod, o.Idle/3),
		MaxIncomingStreams:   int64(2 * o.MaxStreams), // session + control
		// A player that does not read fills its own stream window only: the connection
		// window has room for all of them, so nobody else waits.
		InitialStreamReceiveWindow:     streamWindow / 2,
		MaxStreamReceiveWindow:         streamWindow,
		InitialConnectionReceiveWindow: uint64(o.MaxStreams) * streamWindow,
		MaxConnectionReceiveWindow:     uint64(o.MaxStreams) * streamWindow,
	}
}

func (o *Options) congestion(c *quic.Conn) {
	if o.Congestion == BBR {
		c.SetCongestionControl(bbr.NewBbrSender(bbr.DefaultClock{},
			min(c.InitialPacketSize(), bbr.GetInitialPacketSize(c.RemoteAddr())), bbr.ProfileStandard))
	}
}

// beat makes an origin that crashed and came back answer within a second: its stateless
// reset is only sent for packets of more than 42 bytes, which pings and acknowledgements are not.
// Nobody reads the datagrams; the receiver drops them once its small queue is full.
func beat(c *quic.Conn) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-c.Context().Done():
			return
		case <-t.C:
			if c.SendDatagram(make([]byte, 40)) != nil {
				return
			}
		}
	}
}

// identity derives one side's TLS key from the pre-shared key. Both ends can
// compute both public keys, so each accepts exactly the peer that has the key
// and no certificates need to be handed out.
func identity(psk []byte, side string) (ed25519.PrivateKey, error) {
	seed, err := hkdf.Key(sha256.New, psk, nil, "fcns quic identity "+side, ed25519.SeedSize)
	if err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

func tlsConfig(psk []byte, own, peer string) (*tls.Config, error) {
	key, err := identity(psk, own)
	if err != nil {
		return nil, err
	}
	pk, err := identity(psk, peer)
	if err != nil {
		return nil, err
	}
	want := pk.Public().(ed25519.PublicKey)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), NotBefore: time.Unix(0, 0), NotAfter: time.Unix(1<<32, 0)}
	der, err := x509.CreateCertificate(nil, tmpl, tmpl, key.Public(), key)
	if err != nil {
		return nil, err
	}
	return &tls.Config{
		Certificates:           []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}},
		MinVersion:             tls.VersionTLS13,
		NextProtos:             []string{alpn},
		ClientAuth:             tls.RequireAnyClientCert,
		SessionTicketsDisabled: true,
		InsecureSkipVerify:     true, // no CA: VerifyConnection compares the peer's key instead
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 1 {
				if got, ok := cs.PeerCertificates[0].PublicKey.(ed25519.PublicKey); ok && want.Equal(got) {
					return nil
				}
			}
			return errors.New("transport: the peer does not have our pre-shared key")
		},
	}, nil
}

// streamConn is a QUIC stream as a net.Conn. Unlike a bare stream, Close may be
// called while a Read or Write is blocked, and ends it.
type streamConn struct {
	*quic.Stream
	c       *quic.Conn
	control bool // see ControlWanter
	wmu     sync.Mutex
	closed  atomic.Bool
	onClose func() // may be nil
}

func (s *streamConn) LocalAddr() net.Addr  { return s.c.LocalAddr() }
func (s *streamConn) RemoteAddr() net.Addr { return s.c.RemoteAddr() }
func (s *streamConn) secured()             {}
func (s *streamConn) WantsControl() bool   { return s.control }

func (s *streamConn) Write(p []byte) (int, error) {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.closed.Load() {
		return 0, net.ErrClosed
	}
	return s.Stream.Write(p)
}

func (s *streamConn) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	if s.wmu.TryLock() {
		s.Stream.Close() // what was written still arrives
		s.wmu.Unlock()
	} else {
		s.Stream.CancelWrite(0) // a blocked Write: give up on the rest
	}
	s.Stream.CancelRead(0)
	if s.onClose != nil {
		s.onClose()
	}
	return nil
}

func openStream(c *quic.Conn, kind byte) (*streamConn, error) {
	st, err := c.OpenStream()
	if err != nil {
		return nil, err
	}
	if kind == kindControl {
		st.SetPriority(controlUrgency, true)
	}
	s := &streamConn{Stream: st, c: c}
	if _, err := s.Write([]byte{kind}); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// connSet remembers open connections: closing a quic.Transport alone does not tell the peers.
type connSet struct {
	mu     sync.Mutex
	m      map[*quic.Conn]struct{}
	closed bool
}

func (s *connSet) add(c *quic.Conn) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		c.CloseWithError(0, "")
		return
	}
	if s.m == nil {
		s.m = map[*quic.Conn]struct{}{}
	}
	s.m[c] = struct{}{}
	context.AfterFunc(c.Context(), func() { s.mu.Lock(); delete(s.m, c); s.mu.Unlock() })
}

func (s *connSet) len() int { s.mu.Lock(); defer s.mu.Unlock(); return len(s.m) }

func (s *connSet) close() {
	s.mu.Lock()
	s.closed = true
	all := slices.Collect(maps.Keys(s.m))
	s.mu.Unlock()
	for _, c := range all {
		c.CloseWithError(0, "shutdown")
	}
}
